package storage

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/elliotchance/orderedmap/v2"
	"github.com/takenet/deckard/internal/config"
	"github.com/takenet/deckard/internal/dtime"
	"github.com/takenet/deckard/internal/logger"
	"github.com/takenet/deckard/internal/metrics"
	"github.com/takenet/deckard/internal/project"
	"github.com/takenet/deckard/internal/queue/configuration"
	"github.com/takenet/deckard/internal/queue/message"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.opentelemetry.io/contrib/instrumentation/go.mongodb.org/mongo-driver/v2/mongo/otelmongo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var errStorageUriRequired = errors.New("storage.uri (DECKARD_STORAGE_URI) is required when storage.type is MONGODB")

const (
	mongoReadMaxAttempts    = 3
	mongoReadRetryBaseDelay = 50 * time.Millisecond
	mongoCursorCloseTimeout = 100 * time.Millisecond
)

type MongoCollectionInterface interface {
	UpdateOne(ctx context.Context, filter interface{}, update interface{}, opts ...options.Lister[options.UpdateOneOptions]) (*mongo.UpdateResult, error)
	BulkWrite(ctx context.Context, models []mongo.WriteModel,
		opts ...options.Lister[options.BulkWriteOptions]) (*mongo.BulkWriteResult, error)
	Distinct(ctx context.Context, fieldName string, filter interface{},
		opts ...options.Lister[options.DistinctOptions]) *mongo.DistinctResult
	DeleteMany(ctx context.Context, filter interface{},
		opts ...options.Lister[options.DeleteManyOptions]) (*mongo.DeleteResult, error)
	CountDocuments(ctx context.Context, filter interface{}, opts ...options.Lister[options.CountOptions]) (int64, error)
	Find(ctx context.Context, filter interface{},
		opts ...options.Lister[options.FindOptions]) (cur *mongo.Cursor, err error)
}

// MongoStorage is an implementation of the Storage Interface using MongoDB.
type MongoStorage struct {
	client                        *mongo.Client
	clientPrimaryPreference       *mongo.Client
	messagesCollection            MongoCollectionInterface
	messagesCollectionPrimaryRead MongoCollectionInterface
	queueConfigurationCollection  *mongo.Collection
	cursorReader                  func(context.Context, mongoCursorReader, int64) ([]message.Message, error)
}

var _ Storage = &MongoStorage{}
var deleteChunkSize = 100

func NewMongoStorage(ctx context.Context) (*MongoStorage, error) {
	mongoSecondaryOpts, err := createOptions()
	if err != nil {
		return nil, err
	}

	logger.S(ctx).Info("Connecting to ", mongoSecondaryOpts.Hosts, " MongoDB instance(s).")

	start := dtime.Now()

	mongoSecondaryOpts.SetReadPreference(readpref.SecondaryPreferred())
	clientSecondaryPreference, err := waitForClient(ctx, mongoSecondaryOpts)
	if err != nil {
		return nil, err
	}

	mongoPrimaryOptions, err := createOptions()
	if err != nil {
		return nil, err
	}

	mongoPrimaryOptions.SetReadPreference(readpref.PrimaryPreferred())
	clientPrimaryPreference, err := waitForClient(ctx, mongoPrimaryOptions)
	if err != nil {
		return nil, err
	}

	logger.S(ctx).Debug("Connected to MongoDB storage in ", time.Since(start))

	database := config.MongoDatabase.Get()
	queueCollection := config.MongoCollection.Get()
	queueConfigurationCollection := config.MongoQueueConfigurationCollection.Get()

	storage := NewMongoStorageWithCollections(
		clientSecondaryPreference.Database(database).Collection(queueCollection),
		clientPrimaryPreference.Database(database).Collection(queueCollection),
	)
	storage.client = clientSecondaryPreference
	storage.clientPrimaryPreference = clientPrimaryPreference
	storage.queueConfigurationCollection = clientSecondaryPreference.Database(database).Collection(queueConfigurationCollection)

	return storage, nil
}

// NewMongoStorageWithCollections creates MongoStorage using the supplied message collections.
func NewMongoStorageWithCollections(messagesCollection, messagesCollectionPrimaryRead MongoCollectionInterface) *MongoStorage {
	return &MongoStorage{
		messagesCollection:            messagesCollection,
		messagesCollectionPrimaryRead: messagesCollectionPrimaryRead,
	}
}

func createOptions() (*options.ClientOptions, error) {
	uri := config.StorageUri.Get()
	if uri == "" {
		return nil, errStorageUriRequired
	}

	mongoOpts := options.Client()
	mongoOpts.SetAppName(project.Name)

	// OpenTelemetry APM
	mongoOpts.SetMonitor(otelmongo.NewMonitor())

	mongoOpts.ApplyURI(uri)

	// Local/CI MongoDB instances typically fail fast; a short server selection timeout avoids
	// waiting out the full default (30s) per retry attempt against a host that's simply not up yet.
	if strings.Contains(uri, "localhost") {
		duration := time.Second
		mongoOpts.ServerSelectionTimeout = &duration
	}

	return mongoOpts, nil
}

func waitForClient(ctx context.Context, opts *options.ClientOptions) (*mongo.Client, error) {
	attempts := config.StorageConnectionRetryAttempts.GetInt()
	retryEnabled := config.StorageConnectionRetryEnabled.GetBool()
	retryDelay := config.StorageConnectionRetryDelay.GetDuration()

	if attempts < 1 {
		attempts = 1
	}

	var err error
	var client *mongo.Client

	for i := 1; i <= attempts; i++ {
		attemptCtx := ctx
		var cancel context.CancelFunc
		if opts.ConnectTimeout != nil {
			attemptCtx, cancel = context.WithTimeout(ctx, *opts.ConnectTimeout)
		}

		client, err = createClient(attemptCtx, opts)
		if cancel != nil {
			cancel()
		}

		if err == nil {
			return client, nil
		}

		if !retryEnabled || i == attempts {
			break
		}

		logger.S(ctx).Warnf("Failed to connect to MongoDB (%d/%d attempts). Trying again in %s.", i, attempts, retryDelay)

		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, fmt.Errorf("mongo connection retries canceled: %w", ctx.Err())
		case <-timer.C:
		}
	}

	if err != nil {
		return nil, fmt.Errorf("failed to connect to MongoDB after %d attempt(s): %w", attempts, err)
	}

	return client, nil
}

func createClient(ctx context.Context, opts *options.ClientOptions) (*mongo.Client, error) {
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, fmt.Errorf("error connecting to client: %w", err)
	}

	err = client.Ping(ctx, readpref.SecondaryPreferred())
	if err != nil {
		return nil, fmt.Errorf("error pinging client: %w", err)
	}

	return client, nil
}

func (storage *MongoStorage) EditQueueConfiguration(ctx context.Context, configuration *configuration.QueueConfiguration) error {
	set := bson.M{}

	maxElements := configuration.MaxElements
	if maxElements != 0 {
		if maxElements < 0 {
			maxElements = 0
		}

		set["max_elements"] = maxElements
	}

	if len(set) == 0 {
		return nil
	}

	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "edit_configuration")))
	}()

	_, updateErr := storage.queueConfigurationCollection.UpdateOne(
		ctx,
		bson.M{
			"_id": configuration.Queue,
		},
		bson.M{
			"$set": set,
		},
		options.UpdateOne().SetUpsert(true),
	)

	return updateErr
}

func (storage *MongoStorage) ListQueueConfigurations(ctx context.Context) ([]*configuration.QueueConfiguration, error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "list_configuration")))
	}()

	cursor, err := storage.queueConfigurationCollection.Find(ctx, bson.M{})

	if err != nil {
		return nil, fmt.Errorf("error finding queue configurations: %w", err)
	}

	configurations := make([]*configuration.QueueConfiguration, 0)

	cursorErr := cursor.All(ctx, &configurations)

	if cursorErr != nil {
		return nil, fmt.Errorf("error to fetch cursor: %w", cursorErr)
	}

	return configurations, nil
}

func (storage *MongoStorage) GetQueueConfiguration(ctx context.Context, queue string) (*configuration.QueueConfiguration, error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "find_configuration")))
	}()

	var configuration configuration.QueueConfiguration

	err := storage.queueConfigurationCollection.FindOne(
		ctx,
		bson.M{
			"_id": queue,
		},
	).Decode(&configuration)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}

		return nil, fmt.Errorf("error getting queue configuration: %w", err)
	}

	return &configuration, nil
}

func (storage *MongoStorage) Flush(ctx context.Context) (int64, error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "flush")))
	}()

	result, err := storage.messagesCollection.DeleteMany(ctx, bson.M{})

	if err != nil || result == nil {
		return 0, fmt.Errorf("error deleting storage elements: %w", err)
	}

	deletedMessages := result.DeletedCount

	result, err = storage.queueConfigurationCollection.DeleteMany(ctx, bson.M{})

	if err != nil || result == nil {
		return 0, fmt.Errorf("error deleting queue configurations on storage: %w", err)
	}

	return result.DeletedCount + deletedMessages, nil
}

func (storage *MongoStorage) Count(ctx context.Context, findOpt *FindOptions, countOpt *CountOptions) (int64, error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "count")))
	}()

	mongoFilter, err := getMongoMessage(findOpt)

	if err != nil {
		return 0, err
	}

	logger.S(ctx).Debugw("Storage operation: count operation.", "filter", mongoFilter)

	result, err := storage.messagesCollection.CountDocuments(ctx, mongoFilter, options.Count().SetComment(countOpt.Comment))

	if err != nil {
		return 0, fmt.Errorf("error counting elements in storage: %w", err)
	}

	return result, nil
}

func (storage *MongoStorage) ListQueueNames(ctx context.Context) (queues []string, err error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "list_queue")))
	}()

	return storage.distinct(ctx, "queue")
}

func (storage *MongoStorage) ListQueuePrefixes(ctx context.Context) (queues []string, err error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "list_queue_prefix")))
	}()

	return storage.distinct(ctx, "queue_prefix")
}

func (storage *MongoStorage) distinct(ctx context.Context, field string) (data []string, err error) {
	filter := bson.M{}

	logger.S(ctx).Debugw(fmt.Sprintf("Storage operation: distinct for field '%s'.", field), "filter", filter)

	distinctResult := storage.messagesCollection.Distinct(ctx, field, filter)

	if err := distinctResult.Decode(&data); err != nil {
		return nil, fmt.Errorf("error to fetch distinct elements from storage: %w", err)
	}

	return data, nil
}

// Find returns a cursor with the specified projection for fetching
// all valid messages sorted by its ascending insertion date.
func (storage *MongoStorage) Find(ctx context.Context, opt *FindOptions) ([]message.Message, error) {
	if opt == nil {
		opt = &FindOptions{}
	}

	mongoFilter, err := getMongoMessage(opt)

	if err != nil {
		return nil, err
	}

	mongoSort := getMongoSort(opt.Sort)
	mongoProjection := getMongoProjection(opt.Projection)

	batchSize := int32(opt.Limit)
	if batchSize <= 1 {
		batchSize = 1_000
	} else if batchSize > 10_000 {
		batchSize = 10_000
	}

	findOptions := options.Find().
		SetProjection(mongoProjection).
		SetSort(mongoSort).
		SetLimit(opt.Limit).
		SetBatchSize(batchSize).
		SetComment(opt.Comment)

	logger.S(ctx).Debugw("Storage operation: find operation.",
		"filter", mongoFilter,
		"sort", mongoSort,
		"projection", mongoProjection)

	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "find"), attribute.String("retry", strconv.FormatBool(opt.Retry))))
	}()

	collection := storage.messagesCollection
	if opt.Retry {
		collection = storage.messagesCollectionPrimaryRead
	}

	return retryMongoRead(ctx, func(ctx context.Context) ([]message.Message, error) {
		return findMessages(ctx, collection, mongoFilter, findOptions, opt.Limit, storage.cursorReader)
	})
}

func retryMongoRead(ctx context.Context, read func(context.Context) ([]message.Message, error)) ([]message.Message, error) {
	var lastReadErr error
	for attempt := 1; attempt <= mongoReadMaxAttempts; attempt++ {
		messages, err := readMongoReadAttempt(ctx, attempt, lastReadErr, read)
		if err == nil {
			return messages, nil
		}
		if attempt == mongoReadMaxAttempts || !isTransientMongoReadError(err) {
			return nil, err
		}
		lastReadErr = err
		if err := waitForMongoReadRetry(ctx, attempt, err); err != nil {
			return nil, err
		}
	}

	return nil, errors.New("MongoDB read attempts exhausted")
}

func readMongoReadAttempt(ctx context.Context, attempt int, lastReadErr error, read func(context.Context) ([]message.Message, error)) ([]message.Message, error) {
	readCtx := ctx
	cancelRead := func() {}
	if attempt > 1 {
		if deadline, ok := ReadRetryDeadline(ctx); ok {
			if !time.Now().Before(deadline) {
				return nil, fmt.Errorf("MongoDB retry not started before the ack deadline: %w", lastReadErr)
			}
			readCtx, cancelRead = withReadRetryDeadline(ctx, deadline)
		}
		MarkReadRetryAttempt(ctx)
	}

	messages, readErr := read(readCtx)
	readCtxErr := readCtx.Err()
	cancelRead()

	if ctxErr := ctx.Err(); ctxErr != nil {
		if readErr == nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("MongoDB read retry canceled: %w", errors.Join(ctxErr, readErr))
	}
	if attempt > 1 && readCtxErr != nil {
		if readErr == nil {
			return nil, fmt.Errorf("MongoDB read retry exceeded the ack deadline; discarding results: %w", errors.Join(readCtxErr, lastReadErr))
		}
		return nil, fmt.Errorf("MongoDB read retry exceeded the ack deadline: %w", errors.Join(readCtxErr, lastReadErr, readErr))
	}
	if readErr == nil && attempt > 1 {
		if deadline, ok := ReadRetryDeadline(ctx); ok && !time.Now().Before(deadline) {
			return nil, fmt.Errorf("MongoDB read retry completed after the ack deadline; discarding results: %w", lastReadErr)
		}
	}

	return messages, readErr
}

func isTransientMongoReadError(err error) bool {
	var commandErr mongo.CommandError
	if errors.As(err, &commandErr) && commandErr.IsMaxTimeMSExpiredError() {
		return false
	}

	if mongo.IsNetworkError(err) {
		return true
	}

	var labeledErr mongo.LabeledError
	if errors.As(err, &labeledErr) && labeledErr.HasErrorLabel("RetryableReadError") {
		return true
	}

	var serverErr mongo.ServerError
	if errors.As(err, &serverErr) {
		for _, code := range serverErr.ErrorCodes() {
			if isRetryableMongoReadCode(code) {
				return true
			}
		}
	}

	return mongo.IsTimeout(err)
}

func isRetryableMongoReadCode(code int) bool {
	// See MongoDB's retryable read codes and error-code reference:
	// https://www.mongodb.com/docs/manual/core/retryable-reads/#retryable-read-error-codes
	// https://www.mongodb.com/docs/manual/reference/error-codes/
	switch code {
	case 6, 7, 89, 91, 134, 189, 262, 9001, 10107, 11600, 11602, 13435, 13436:
		return true
	default:
		return false
	}
}

func findMessages(ctx context.Context, collection MongoCollectionInterface, filter bson.M, findOptions options.Lister[options.FindOptions], limit int64, cursorReader func(context.Context, mongoCursorReader, int64) ([]message.Message, error)) ([]message.Message, error) {
	cursor, err := collection.Find(ctx, filter, findOptions)
	if err != nil {
		return nil, fmt.Errorf("error finding storage elements: %w", err)
	}

	if cursorReader != nil {
		return cursorReader(ctx, cursor, limit)
	}

	return readMessagesFromCursor(ctx, cursor, limit)
}

type mongoCursorReader interface {
	Next(context.Context) bool
	Decode(any) error
	Err() error
	Close(context.Context) error
}

func readMessagesFromCursor(ctx context.Context, cursor mongoCursorReader, limit int64) (messages []message.Message, err error) {
	messages = make([]message.Message, 0, limit)
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mongoCursorCloseTimeout)
		defer cancel()
		if closeErr := cursor.Close(closeCtx); closeErr != nil {
			messages = nil
			err = errors.Join(err, fmt.Errorf("error closing cursor: %w", closeErr))
		}
	}()

	for cursor.Next(ctx) {
		var current message.Message
		if decodeErr := cursor.Decode(&current); decodeErr != nil {
			return nil, fmt.Errorf("error to decode cursor: %w", decodeErr)
		}
		messages = append(messages, current)
	}

	if cursorErr := cursor.Err(); cursorErr != nil {
		return nil, fmt.Errorf("error to fetch cursor: %w", cursorErr)
	}

	return messages, nil
}

func waitForMongoReadRetry(ctx context.Context, attempt int, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("MongoDB read retry canceled: %w", errors.Join(ctxErr, err))
	}

	retryDelay := mongoReadRetryBaseDelay*time.Duration(1<<(attempt-1)) +
		time.Duration(rand.Int64N(int64(mongoReadRetryBaseDelay)))
	if deadline, ok := ReadRetryDeadline(ctx); ok && time.Until(deadline) <= retryDelay {
		return err
	}
	logger.S(ctx).Warnf("Transient MongoDB read failure (%d/%d attempts). Retrying in %s: %v",
		attempt, mongoReadMaxAttempts, retryDelay, err)

	timer := time.NewTimer(retryDelay)
	defer timer.Stop()
	return waitForRetryOrContext(ctx, timer.C, err)
}

func waitForRetryOrContext(ctx context.Context, timer <-chan time.Time, err error) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("MongoDB read retry canceled: %w", errors.Join(ctx.Err(), err))
	case <-timer:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("MongoDB read retry canceled: %w", errors.Join(ctxErr, err))
		}
		if deadline, ok := ReadRetryDeadline(ctx); ok && !time.Now().Before(deadline) {
			return err
		}
		return nil
	}
}

func (storage *MongoStorage) Remove(ctx context.Context, queue string, ids ...string) (deleted int64, err error) {
	if len(ids) == 0 {
		return 0, nil
	}

	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "remove")))
	}()

	for i := 0; i < len(ids); i += deleteChunkSize {
		res, err := attemptChunkDeletion(ctx, i, ids, queue, storage)
		if err != nil {
			return deleted, fmt.Errorf("error deleting storage elements: %w, ids = %v", err, ids)
		}

		deleted += res.DeletedCount
	}

	return deleted, nil
}

func attemptChunkDeletion(ctx context.Context, i int, ids []string, queue string, storage *MongoStorage) (*mongo.DeleteResult, error) {
	end := i + deleteChunkSize
	if end > len(ids) {
		end = len(ids)
	}
	chunk := ids[i:end]

	filter := bson.M{
		"queue": queue,
		"id": bson.M{
			"$in": chunk,
		},
	}

	logger.S(ctx).Debugw("Storage operation: delete many operation.", "filter", filter)

	res, err := storage.messagesCollection.DeleteMany(ctx, filter)
	return res, err
}

func (storage *MongoStorage) Insert(ctx context.Context, messages ...*message.Message) (insertedCount int64, modifiedCount int64, err error) {
	updates := make([]mongo.WriteModel, 0, len(messages))

	now := dtime.Now()

	upsert := true
	for _, q := range messages {
		if q.Queue == "" {
			return 0, 0, errors.New("message has a invalid queue")
		}

		if q.ID == "" {
			return 0, 0, errors.New("message has a invalid ID")
		}

		setOnInsert := bson.M{}
		setOnInsert["last_usage"] = now
		setOnInsert["score"] = q.Score

		setFields := bson.M{}

		setFields["expiry_date"] = q.ExpiryDate

		if q.Description != "" {
			setFields["description"] = q.Description
		}

		if q.Metadata != nil {
			setFields["metadata"] = q.Metadata
		}

		if q.Payload != nil {
			setFields["payload"] = q.Payload
		}

		if q.StringPayload != "" {
			setFields["string_payload"] = q.StringPayload
		}

		setFields["queue_prefix"] = q.QueuePrefix

		if q.QueueSuffix != "" {
			setFields["queue_suffix"] = q.QueueSuffix
		}

		updates = append(updates, &mongo.UpdateOneModel{
			Upsert: &upsert,
			Filter: bson.M{
				"id":    q.ID,
				"queue": q.Queue,
			},
			Update: bson.M{
				"$set":         setFields,
				"$setOnInsert": setOnInsert,
			},
		})
	}

	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "insert")))
	}()

	res, err := storage.messagesCollection.BulkWrite(ctx, updates, options.BulkWrite().SetOrdered(false))
	if err != nil {
		return 0, 0, fmt.Errorf("error writing to mongodb storage: %w", err)
	}

	return res.InsertedCount + res.UpsertedCount, res.ModifiedCount, nil
}

// Ack updates the messages on mongostorage with updated status, score and diagnostic information.
func (storage *MongoStorage) Ack(ctx context.Context, message *message.Message) (modifiedCount int64, err error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "ack")))
	}()

	filter := bson.M{
		"id":    message.ID,
		"queue": message.Queue,
	}

	update := bson.M{
		"$set": bson.M{
			"last_usage":                    message.LastUsage,
			"last_score_subtract":           message.LastScoreSubtract,
			"breakpoint":                    message.Breakpoint,
			"score":                         message.Score,
			"lock_ms":                       message.LockMs,
			"diagnostics.consecutive_nacks": 0,
		},
		"$inc": bson.M{
			"usage_count":                  1,
			"total_score_subtract":         message.LastScoreSubtract,
			"diagnostics.acks":             1,
			"diagnostics.consecutive_acks": 1,
		},
	}

	logger.S(ctx).Debugw("Storage operation: update one operation.", "filter", filter, "update", update)

	res, err := storage.messagesCollection.UpdateOne(ctx, filter, update)

	if err != nil {
		return 0, fmt.Errorf("error updating storage element: %w", err)
	}

	return res.ModifiedCount, nil
}

// Nack updates the messages on mongostorage with updated status, score and diagnostic information.
func (storage *MongoStorage) Nack(ctx context.Context, message *message.Message) (modifiedCount int64, err error) {
	now := dtime.Now()
	defer func() {
		metrics.StorageLatency.Record(ctx, dtime.ElapsedTime(now), metric.WithAttributes(attribute.String("op", "nack")))
	}()

	filter := bson.M{
		"id":    message.ID,
		"queue": message.Queue,
	}

	update := bson.M{
		"$set": bson.M{
			"score":                        message.Score,
			"lock_ms":                      message.LockMs,
			"diagnostics.consecutive_acks": 0,
		},
		"$inc": bson.M{
			"diagnostics.nacks":             1,
			"diagnostics.consecutive_nacks": 1,
		},
	}

	logger.S(ctx).Debugw("Storage operation: update one operation.", "filter", filter, "update", update)

	res, err := storage.messagesCollection.UpdateOne(ctx, filter, update)

	if err != nil {
		return 0, fmt.Errorf("error updating storage element: %w", err)
	}

	return res.ModifiedCount, nil
}

func getMongoProjection(projection *map[string]int) *bson.M {
	mongoProjection := bson.M{}

	if projection != nil {
		for key, value := range *projection {
			mongoProjection[key] = value
		}
	}

	return &mongoProjection
}

func getMongoSort(sort *orderedmap.OrderedMap[string, int]) *bson.D {
	mongoSort := bson.D{}

	if sort != nil {
		for _, key := range sort.Keys() {
			value, _ := sort.Get(key)

			mongoSort = append(mongoSort, bson.E{Key: key, Value: value})
		}
	}

	return &mongoSort
}

func getMongoMessage(opt *FindOptions) (bson.M, error) {
	mongoFilter := bson.M{}

	if opt.InternalFilter == nil {
		return mongoFilter, nil
	}

	if opt.InternalFilter.Ids != nil {
		idsLen := len(*opt.InternalFilter.Ids)

		if idsLen != 0 {
			if len(*opt.InternalFilter.Ids) == 1 {
				mongoFilter["id"] = (*opt.InternalFilter.Ids)[0]
			} else {
				mongoFilter["id"] = bson.M{
					"$in": *opt.InternalFilter.Ids,
				}
			}
		}
	}

	if opt.InternalFilter.Queue != "" {
		mongoFilter["queue"] = opt.InternalFilter.Queue
	}

	if opt.InternalFilter.QueuePrefix != "" {
		mongoFilter["queue_prefix"] = opt.InternalFilter.QueuePrefix
	}

	idFilter := bson.M{}

	if opt.InternalFilter.InternalIdBreakpointGt != "" {
		internalIdGt, err := bson.ObjectIDFromHex(opt.InternalFilter.InternalIdBreakpointGt)
		if err != nil {
			return nil, fmt.Errorf("invalid breakpoint to filter: %w", err)
		}
		idFilter["$gt"] = internalIdGt
	}

	if opt.InternalFilter.InternalIdBreakpointLte != "" {
		internalIdLte, err := bson.ObjectIDFromHex(opt.InternalFilter.InternalIdBreakpointLte)
		if err != nil {
			return nil, fmt.Errorf("invalid breakpoint to filter: %w", err)
		}
		idFilter["$lte"] = internalIdLte
	}

	if len(idFilter) > 0 {
		mongoFilter["_id"] = idFilter
	}

	if opt.InternalFilter.ExpiryDate != nil {
		mongoFilter["expiry_date"] = bson.M{
			"$lte": *opt.InternalFilter.ExpiryDate,
		}
	}

	return mongoFilter, nil
}

func (storage *MongoStorage) GetStringInternalId(_ context.Context, message *message.Message) string {
	if message.InternalId == nil {
		return ""
	}

	return message.InternalId.(bson.ObjectID).Hex()
}

func (storage *MongoStorage) Close(ctx context.Context) error {
	var err error
	if storage.client != nil {
		err = storage.client.Disconnect(ctx)
	}

	var secondErr error
	if storage.clientPrimaryPreference != nil {
		secondErr = storage.clientPrimaryPreference.Disconnect(ctx)
	}

	if err != nil {
		return err
	}

	return secondErr
}

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/elliotchance/orderedmap/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/takenet/deckard/internal/config"
	"github.com/takenet/deckard/internal/queue/message"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type failingFindOptionsLister struct{}

func (failingFindOptionsLister) List() []func(*options.FindOptions) error {
	return []func(*options.FindOptions) error{
		func(*options.FindOptions) error {
			return fmt.Errorf("forced options application error")
		},
	}
}

const DEL_MANY = "DeleteMany"
const FIND = "Find"

type MockDetails struct {
	args  []interface{}
	calls int
	err   error
}

type MockCollection struct {
	mockDetails map[string]*MockDetails
}

type retryFindCollection struct {
	MongoCollectionInterface
	errors []error
	calls  int
}

func (col *retryFindCollection) Find(context.Context, interface{}, ...options.Lister[options.FindOptions]) (*mongo.Cursor, error) {
	col.calls++

	if len(col.errors) > 0 {
		err := col.errors[0]
		col.errors = col.errors[1:]
		if err != nil {
			return nil, err
		}
	}

	return mongo.NewCursorFromDocuments(make([]interface{}, 0), nil, nil)
}

type retryCursor struct {
	messages           []message.Message
	err                error
	closeErr           error
	index              int
	closeRemaining     time.Duration
	closeHasDeadline   bool
	closeContextErr    error
	waitForCancel      bool
	closeWaitForCancel bool
	nextCalled         chan struct{}
}

type contextDoneSignal struct {
	context.Context
	called chan struct{}
}

func (ctx contextDoneSignal) Done() <-chan struct{} {
	select {
	case ctx.called <- struct{}{}:
	default:
	}

	return ctx.Context.Done()
}

func (cursor *retryCursor) Next(ctx context.Context) bool {
	if cursor.waitForCancel {
		close(cursor.nextCalled)
		<-ctx.Done()
		cursor.err = ctx.Err()
		return false
	}
	return cursor.index < len(cursor.messages)
}

func (cursor *retryCursor) Decode(result any) error {
	messageResult := result.(*message.Message)
	*messageResult = cursor.messages[cursor.index]
	cursor.index++
	return nil
}

func (cursor *retryCursor) Err() error {
	return cursor.err
}

func (cursor *retryCursor) Close(ctx context.Context) error {
	deadline, hasDeadline := ctx.Deadline()
	cursor.closeHasDeadline = hasDeadline
	if hasDeadline {
		cursor.closeRemaining = time.Until(deadline)
	}
	cursor.closeContextErr = ctx.Err()
	if cursor.closeWaitForCancel {
		<-ctx.Done()
	}
	return cursor.closeErr
}

func newMockCollection() *MockCollection {
	return newMockCollectionErr(nil)
}
func newMockCollectionErr(err error) *MockCollection {
	return &MockCollection{
		mockDetails: map[string]*MockDetails{
			DEL_MANY: {args: []interface{}{},
				calls: 0,
				err:   err,
			},
			FIND: {args: []interface{}{},
				calls: 0,
				err:   err,
			},
		},
	}
}

func (col *MockCollection) UpdateOne(ctx context.Context, filter interface{}, update interface{}, opts ...options.Lister[options.UpdateOneOptions]) (*mongo.UpdateResult, error) {
	return nil, nil
}
func (col *MockCollection) BulkWrite(ctx context.Context, models []mongo.WriteModel,
	opts ...options.Lister[options.BulkWriteOptions]) (*mongo.BulkWriteResult, error) {
	return nil, nil
}
func (col *MockCollection) Distinct(ctx context.Context, fieldName string, filter interface{},
	opts ...options.Lister[options.DistinctOptions]) *mongo.DistinctResult {
	return nil
}
func (col *MockCollection) DeleteMany(ctx context.Context, filter interface{},
	opts ...options.Lister[options.DeleteManyOptions]) (*mongo.DeleteResult, error) {
	details := col.mockDetails[DEL_MANY]
	details.args = append(details.args, filter)
	details.calls++
	return &mongo.DeleteResult{
		DeletedCount: 1,
	}, details.err
}
func (col *MockCollection) CountDocuments(ctx context.Context, filter interface{}, opts ...options.Lister[options.CountOptions]) (int64, error) {
	return 0, nil
}
func (col *MockCollection) Find(ctx context.Context, filter interface{},
	opts ...options.Lister[options.FindOptions]) (cur *mongo.Cursor, err error) {
	details := col.mockDetails[FIND]
	details.args = append(details.args, filter, opts)
	details.calls++
	if details.err != nil {
		return nil, details.err
	}
	return mongo.NewCursorFromDocuments(make([]interface{}, 0), nil, nil)
}

func resolveFindOptions(lister options.Lister[options.FindOptions]) (*options.FindOptions, error) {
	fo := &options.FindOptions{}
	for _, fn := range lister.List() {
		if err := fn(fo); err != nil {
			return nil, err
		}
	}

	return fo, nil
}

func TestMongoStorageIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	config.Configure(true)
	config.StorageUri.Set("mongodb://localhost:27017/unit_test")
	config.MongoDatabase.Set("unit_test")

	storage, err := NewMongoStorage(context.Background())

	require.NoError(t, err)

	suite.Run(t, &StorageTestSuite{
		storage: storage,
	})
}

func TestMongoConnectionWithURIIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	// DECKARD_MONGO_URI resolves to the same config key as DECKARD_STORAGE_URI (StorageUri's alias).
	_ = os.Setenv("DECKARD_MONGO_URI", "mongodb://localhost:27017")

	defer func() { _ = os.Unsetenv("DECKARD_MONGO_URI") }()

	config.Configure(true)

	storage, err := NewMongoStorage(context.Background())
	require.NoError(t, err)

	defer func() { _, _ = storage.Flush(context.Background()) }()

	insert, updated, err := storage.Insert(context.Background(), &message.Message{
		ID:    "123",
		Queue: "queue",
	})

	require.NoError(t, err)
	require.Equal(t, int64(1), insert)
	require.Equal(t, int64(0), updated)
}

func TestNewStorageWithoutServerShouldErrorIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	defer viper.Reset()
	config.StorageConnectionRetryEnabled.Set(false)
	config.StorageUri.Set("mongodb://localhost:41343/unit_test?connectTimeoutMS=200&socketTimeoutMS=200")

	_, err := NewMongoStorage(context.Background())

	require.Error(t, err)
}

func TestNewStorageWithoutURIShouldErrorIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	config.Configure(true)
	config.StorageUri.Set("")

	_, err := NewMongoStorage(context.Background())

	require.ErrorIs(t, err, errStorageUriRequired)
}

func TestGetNilProjectionShouldReturnEmptyBson(t *testing.T) {
	t.Parallel()

	require.Equal(t, bson.M{}, *getMongoProjection(nil))
}

func TestGetEmptyProjectionShouldReturnEmptyBson(t *testing.T) {
	t.Parallel()

	require.Equal(t, bson.M{}, *getMongoProjection(&map[string]int{}))
}

func TestGetProjection(t *testing.T) {
	t.Parallel()

	require.Equal(t, bson.M{
		"a":   1,
		"b":   2,
		"c":   0,
		"etc": 1234,
	}, *getMongoProjection(&map[string]int{
		"a":   1,
		"b":   2,
		"c":   0,
		"etc": 1234,
	}))
}

func TestGetMongoMessageWithQueue(t *testing.T) {
	t.Parallel()

	message, err := getMongoMessage(&FindOptions{
		InternalFilter: &InternalFilter{
			Queue: "queue_test",
		},
	})

	require.NoError(t, err)
	require.Equal(
		t,
		bson.M{
			"queue": "queue_test",
		},
		message,
	)
}

func TestGetMongoMessageWithBreakpointGt(t *testing.T) {
	t.Parallel()

	objectId := bson.NewObjectID()

	message, err := getMongoMessage(&FindOptions{
		InternalFilter: &InternalFilter{
			InternalIdBreakpointGt: objectId.Hex(),
		},
	})

	require.NoError(t, err)
	require.Equal(
		t,
		bson.M{
			"_id": bson.M{
				"$gt": objectId,
			},
		},
		message,
	)
}

func TestGetMongoMessageWithBreakpointLte(t *testing.T) {
	t.Parallel()

	objectId := bson.NewObjectID()

	message, err := getMongoMessage(&FindOptions{
		InternalFilter: &InternalFilter{
			InternalIdBreakpointLte: objectId.Hex(),
		},
	})

	require.NoError(t, err)
	require.Equal(
		t,
		bson.M{
			"_id": bson.M{
				"$lte": objectId,
			},
		},
		message,
	)
}

func TestGetMongoMessageWithBreakpointGtAndLte(t *testing.T) {
	t.Parallel()

	objectId := bson.NewObjectID()
	objectId2 := bson.NewObjectID()

	message, err := getMongoMessage(&FindOptions{
		InternalFilter: &InternalFilter{
			InternalIdBreakpointLte: objectId.Hex(),
			InternalIdBreakpointGt:  objectId2.Hex(),
		},
	})

	require.NoError(t, err)
	require.Equal(
		t,
		bson.M{
			"_id": bson.M{
				"$lte": objectId,
				"$gt":  objectId2,
			},
		},
		message,
	)
}

func TestGetMongoMessageWithOneId(t *testing.T) {
	t.Parallel()

	message, err := getMongoMessage(&FindOptions{
		InternalFilter: &InternalFilter{
			Ids: &[]string{"oneId"},
		},
	})

	require.NoError(t, err)
	require.Equal(
		t,
		bson.M{
			"id": "oneId",
		},
		message,
	)
}

func TestGetMongoMessageWithManyIds(t *testing.T) {
	t.Parallel()

	message, err := getMongoMessage(&FindOptions{
		InternalFilter: &InternalFilter{
			Ids: &[]string{"oneId", "twoId"},
		},
	})

	require.NoError(t, err)
	require.Equal(
		t,
		bson.M{
			"id": bson.M{
				"$in": []string{"oneId", "twoId"},
			},
		},
		message,
	)
}

func TestRemove(t *testing.T) {
	deleteChunkSize = 1
	defer func() {
		deleteChunkSize = 100
	}()

	colMock := newMockCollection()
	storage := &MongoStorage{
		messagesCollection: colMock,
	}

	details := colMock.mockDetails[DEL_MANY]
	queue := "test_queue"
	count, err := storage.Remove(context.Background(), queue, "1", "2")
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	require.Equal(t, 2, details.calls, "should call delete many twice")
	require.Equal(t, []interface{}{bson.M{
		"queue": queue,
		"id": bson.M{
			"$in": []string{"1"},
		},
	},
		bson.M{
			"queue": queue,
			"id": bson.M{
				"$in": []string{"2"},
			},
		}}, details.args)
}

func TestRemoveWithErrors(t *testing.T) {
	colMock := newMockCollectionErr(fmt.Errorf("Mocked error"))
	storage := &MongoStorage{
		messagesCollection: colMock,
	}

	details := colMock.mockDetails[DEL_MANY]
	queue := "test_queue"
	count, err := storage.Remove(context.Background(), queue, "1", "2")
	require.ErrorContains(t, err, "Mocked error")
	require.Equal(t, int64(0), count)
	require.Equal(t, 1, details.calls, "should call delete many once")
	require.Equal(t, []interface{}{bson.M{
		"queue": queue,
		"id": bson.M{
			"$in": []string{"1", "2"},
		},
	}}, details.args)
}

func TestFindWithLimitAndBatchVariations(t *testing.T) {
	lim := int64(1)
	batch := int32(1000)
	testFindBatch(t, &lim, &batch)
	lim = int64(2)
	batch = int32(2)
	testFindBatch(t, &lim, &batch)
	lim = int64(10_000)
	batch = int32(10_000)
	testFindBatch(t, &lim, &batch)
	lim = int64(10_001)
	batch = int32(10_000)
	testFindBatch(t, &lim, &batch)
}

func TestFindRetryPolicy(t *testing.T) {
	tests := []struct {
		name          string
		errors        []error
		expectedCalls int
		expectedError string
	}{
		{
			name:          "retries network errors",
			errors:        []error{networkFindError(), nil},
			expectedCalls: 2,
		},
		{
			name:          "retries server selection timeouts",
			errors:        []error{fmt.Errorf("server selection failed: %w", context.DeadlineExceeded), nil},
			expectedCalls: 2,
		},
		{
			name:          "retries labeled failover errors",
			errors:        []error{mongo.CommandError{Message: "replica set failover", Labels: []string{"RetryableReadError"}}, nil},
			expectedCalls: 2,
		},
		{
			name:          "stops after the attempt limit",
			errors:        []error{networkFindError(), networkFindError(), networkFindError(), networkFindError()},
			expectedCalls: 3,
			expectedError: "broken pipe",
		},
		{
			name:          "does not retry permanent errors",
			errors:        []error{fmt.Errorf("query rejected")},
			expectedCalls: 1,
			expectedError: "query rejected",
		},
		{
			name:          "does not retry max time errors",
			errors:        []error{mongo.CommandError{Code: 50, Name: "MaxTimeMSExpired", Message: "operation exceeded time limit"}},
			expectedCalls: 1,
			expectedError: "operation exceeded time limit",
		},
		{
			name:          "does not retry max time errors with retryable label",
			errors:        []error{mongo.CommandError{Code: 50, Name: "MaxTimeMSExpired", Message: "operation exceeded time limit", Labels: []string{"RetryableReadError"}}},
			expectedCalls: 1,
			expectedError: "operation exceeded time limit",
		},
		{
			name:          "retries unlabeled replica failover codes",
			errors:        []error{mongo.CommandError{Code: 11602, Message: "replica state changed"}, nil},
			expectedCalls: 2,
		},
		{
			name:          "does not retry unauthorized server errors",
			errors:        []error{mongo.CommandError{Code: 13, Message: "unauthorized"}},
			expectedCalls: 1,
			expectedError: "unauthorized",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			colMock := &retryFindCollection{errors: tt.errors}
			storage := &MongoStorage{messagesCollection: colMock}

			messages, err := storage.Find(context.Background(), &FindOptions{Limit: 1})

			if tt.expectedError == "" {
				require.NoError(t, err)
				require.Empty(t, messages)
			} else {
				require.ErrorContains(t, err, tt.expectedError)
				require.Nil(t, messages)
			}
			require.Equal(t, tt.expectedCalls, colMock.calls)
		})
	}
}

func TestRetryableMongoReadErrorCodes(t *testing.T) {
	tests := []struct {
		code      int
		retryable bool
	}{
		{code: 6, retryable: true},
		{code: 7, retryable: true},
		{code: 89, retryable: true},
		{code: 91, retryable: true},
		{code: 134, retryable: true},
		{code: 189, retryable: true},
		{code: 262, retryable: true},
		{code: 9001, retryable: true},
		{code: 10107, retryable: true},
		{code: 11600, retryable: true},
		{code: 11602, retryable: true},
		{code: 13435, retryable: true},
		{code: 13436, retryable: true},
		{code: 2},
		{code: 50},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("code_%d", tt.code), func(t *testing.T) {
			require.Equal(t, tt.retryable, isRetryableMongoReadCode(tt.code))
		})
	}
}

func TestRetryMongoReadMarksRetryAttempt(t *testing.T) {
	ctx := WithReadRetryDeadline(context.Background(), time.Now().Add(time.Second))
	colMock := &retryFindCollection{errors: []error{networkFindError(), nil}}
	storage := &MongoStorage{messagesCollection: colMock}

	_, err := storage.Find(ctx, &FindOptions{Limit: 1})

	require.NoError(t, err)
	require.True(t, ReadRetryAttempted(ctx))
	require.Equal(t, 2, colMock.calls)
}

func TestMongoStorageWithCollectionsClosesWithoutClients(t *testing.T) {
	storage := NewMongoStorageWithCollections(&retryFindCollection{}, &retryFindCollection{})

	require.NoError(t, storage.Close(context.Background()))
}

func TestFindRetriesCursorReadFailureWithoutReturningPartialResults(t *testing.T) {
	cursors := []*retryCursor{
		{messages: []message.Message{{ID: "partial"}}, err: networkFindError()},
		{messages: []message.Message{{ID: "complete"}}},
	}
	secondaryCollection := &retryFindCollection{}
	primaryCollection := &retryFindCollection{}
	storage := &MongoStorage{
		messagesCollection:            secondaryCollection,
		messagesCollectionPrimaryRead: primaryCollection,
		cursorReader: func(ctx context.Context, _ mongoCursorReader, limit int64) ([]message.Message, error) {
			cursor := cursors[primaryCollection.calls-1]
			return readMessagesFromCursor(ctx, cursor, limit)
		},
	}

	messages, err := storage.Find(context.Background(), &FindOptions{Limit: 1, Retry: true})

	require.NoError(t, err)
	require.Equal(t, 0, secondaryCollection.calls)
	require.Equal(t, 2, primaryCollection.calls)
	require.Equal(t, []message.Message{{ID: "complete"}}, messages)
}

func TestReadMessagesFromCursorUsesBoundedCleanupAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	closeErr := errors.New("cursor close failed")
	cursor := &retryCursor{
		closeErr:           closeErr,
		waitForCancel:      true,
		closeWaitForCancel: true,
		nextCalled:         make(chan struct{}),
	}
	result := make(chan struct {
		messages []message.Message
		err      error
	}, 1)

	go func() {
		messages, err := readMessagesFromCursor(ctx, cursor, 1)
		result <- struct {
			messages []message.Message
			err      error
		}{messages: messages, err: err}
	}()

	select {
	case <-cursor.nextCalled:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("cursor iteration did not start")
	}

	select {
	case readResult := <-result:
		require.ErrorIs(t, readResult.err, context.Canceled)
		require.ErrorIs(t, readResult.err, closeErr)
		require.Nil(t, readResult.messages)
	case <-time.After(time.Second):
		t.Fatal("cursor iteration did not stop after cancellation")
	}

	require.True(t, cursor.closeHasDeadline)
	require.NoError(t, cursor.closeContextErr)
	require.Greater(t, cursor.closeRemaining, time.Duration(0))
	require.LessOrEqual(t, cursor.closeRemaining, 100*time.Millisecond)
}

func TestRetryMongoReadStopsAfterCancellationDuringRead(t *testing.T) {
	tests := []struct {
		name              string
		cancelOnAttempt   int
		returnError       bool
		expectedReadCalls int
	}{
		{name: "initial read returns success", cancelOnAttempt: 1, expectedReadCalls: 1},
		{name: "initial read returns transient error", cancelOnAttempt: 1, returnError: true, expectedReadCalls: 1},
		{name: "retry read returns transient error", cancelOnAttempt: 2, returnError: true, expectedReadCalls: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0

			messages, err := retryMongoRead(ctx, func(context.Context) ([]message.Message, error) {
				calls++
				if calls != tt.cancelOnAttempt {
					return nil, networkFindError()
				}
				cancel()
				if tt.returnError {
					return nil, networkFindError()
				}
				return []message.Message{{ID: "late"}}, nil
			})

			require.ErrorIs(t, err, context.Canceled)
			if tt.returnError {
				require.ErrorContains(t, err, "broken pipe")
			}
			require.Nil(t, messages)
			require.Equal(t, tt.expectedReadCalls, calls)
		})
	}
}

func TestWaitForRetryReturnsWhenContextIsCanceled(t *testing.T) {
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := contextDoneSignal{Context: baseCtx, called: make(chan struct{}, 1)}
	result := make(chan error, 1)

	go func() {
		result <- waitForRetryOrContext(ctx, make(chan time.Time), networkFindError())
	}()

	select {
	case <-ctx.called:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("retry wait did not begin")
	}

	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "broken pipe")
	case <-time.After(time.Second):
		t.Fatal("retry wait did not stop after cancellation")
	}
}

func TestRetryMongoReadStopsWhenDelayWouldExceedLease(t *testing.T) {
	ctx := WithReadRetryDeadline(context.Background(), time.Now().Add(10*time.Millisecond))
	calls := 0

	_, err := retryMongoRead(ctx, func(context.Context) ([]message.Message, error) {
		calls++
		return nil, networkFindError()
	})

	require.ErrorContains(t, err, "broken pipe")
	require.Equal(t, 1, calls)
}

func TestRetryMongoReadDiscardsSuccessAfterLeaseExpires(t *testing.T) {
	ctx := WithReadRetryDeadline(context.Background(), time.Now().Add(300*time.Millisecond))
	calls := 0

	_, err := retryMongoRead(ctx, func(readCtx context.Context) ([]message.Message, error) {
		calls++
		if calls == 1 {
			return nil, networkFindError()
		}

		if _, ok := readCtx.Deadline(); ok {
			return nil, fmt.Errorf("retry context unexpectedly has a deadline")
		}
		select {
		case <-readCtx.Done():
		case <-time.After(time.Second):
		}
		return []message.Message{{ID: "123"}}, nil
	})

	require.ErrorContains(t, err, "exceeded the ack deadline")
	require.ErrorContains(t, err, "broken pipe")
	require.Equal(t, 2, calls)
}

func networkFindError() error {
	return mongo.CommandError{Message: "broken pipe", Labels: []string{"NetworkError"}}
}

func TestResolveFindOptionsShouldReturnErrorWhenApplyFails(t *testing.T) {
	t.Parallel()

	_, err := resolveFindOptions(failingFindOptionsLister{})

	require.ErrorContains(t, err, "forced options application error")
}

func testFindBatch(t *testing.T, limit *int64, expectedBatch *int32) {
	colMock := newMockCollection()
	storage := &MongoStorage{
		messagesCollection: colMock,
	}
	expectedQueue := "queue-test"
	expectedSort := orderedmap.NewOrderedMap[string, int]()
	expectedSort.Set("created_at", 1)
	expectedSort.Set("priority", -1)
	expectedProjection := map[string]int{"id": 1, "queue": 1, "_id": 0}
	expectedComment := "testFindBatch"
	messages, err := storage.Find(context.Background(), &FindOptions{
		Limit:          *limit,
		Comment:        expectedComment,
		Sort:           expectedSort,
		Projection:     &expectedProjection,
		InternalFilter: &InternalFilter{Queue: expectedQueue},
	})

	details := colMock.mockDetails[FIND]
	listerOpts, ok := details.args[1].([]options.Lister[options.FindOptions])
	require.Truef(t, ok, "find options should be []options.Lister[options.FindOptions], got %T", details.args[1])

	require.NoError(t, err)
	require.Equal(t, 0, len(messages), "should return no messages")
	require.Equal(t, 1, details.calls, "should call find once")
	require.Equal(t, 1, len(listerOpts), "only one find option was used")

	// Resolve the builder to get concrete FindOptions for assertion
	fo, optionsErr := resolveFindOptions(listerOpts[0])
	require.NoError(t, optionsErr)
	require.Equal(t, bson.M{"queue": expectedQueue}, details.args[0], "find filter should match internal filter")
	require.Equal(t, limit, fo.Limit, fmt.Sprintf("expected limit = %d", *limit))
	require.Equal(t, expectedBatch, fo.BatchSize, fmt.Sprintf("expected batch size = %d", *expectedBatch))
	require.NotNil(t, fo.Projection, "projection should be set")
	switch projection := fo.Projection.(type) {
	case bson.M:
		require.Equal(t, bson.M{"id": 1, "queue": 1, "_id": 0}, projection, "projection passthrough should be preserved")
	case *bson.M:
		require.Equal(t, bson.M{"id": 1, "queue": 1, "_id": 0}, *projection, "projection passthrough should be preserved")
	default:
		require.Failf(t, "unexpected projection type", "got %T", fo.Projection)
	}
	require.NotNil(t, fo.Sort, "sort should be set")
	switch sort := fo.Sort.(type) {
	case bson.D:
		require.Equal(t, bson.D{{Key: "created_at", Value: 1}, {Key: "priority", Value: -1}}, sort, "sort passthrough should be preserved")
	case *bson.D:
		require.Equal(t, bson.D{{Key: "created_at", Value: 1}, {Key: "priority", Value: -1}}, *sort, "sort passthrough should be preserved")
	default:
		require.Failf(t, "unexpected sort type", "got %T", fo.Sort)
	}
	require.NotNil(t, fo.Comment, "comment should be set")
	switch comment := fo.Comment.(type) {
	case string:
		require.Equal(t, expectedComment, comment, "comment passthrough should be preserved")
	case *interface{}:
		require.NotNil(t, comment, "comment interface pointer should not be nil")
		value, ok := (*comment).(string)
		require.True(t, ok, "comment should contain string value")
		require.Equal(t, expectedComment, value, "comment passthrough should be preserved")
	default:
		require.Failf(t, "unexpected comment type", "got %T", fo.Comment)
	}
}

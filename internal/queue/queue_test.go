package queue

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/elliotchance/orderedmap/v2"
	"github.com/stretchr/testify/require"
	"github.com/takenet/deckard/internal/audit"
	"github.com/takenet/deckard/internal/dtime"
	"github.com/takenet/deckard/internal/mocks"
	"github.com/takenet/deckard/internal/queue/cache"
	"github.com/takenet/deckard/internal/queue/configuration"
	"github.com/takenet/deckard/internal/queue/message"
	"github.com/takenet/deckard/internal/queue/score"
	"github.com/takenet/deckard/internal/queue/storage"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/mock/gomock"
)

var ctx = context.Background()

const queueCountComment = "queue.Count"
const hkRemoveExceedingMessages1Comment = "housekeeper.removeExceedingMessagesFromQueue_1"
const hkRemoveExceedingMessages2Comment = "housekeeper.removeExceedingMessagesFromQueue_2"

func TestPull(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("score", 1)

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"123"},
			Queue: "test",
		},
		Limit: int64(1),
	}).Return([]message.Message{
		{
			ID:    "123",
			Queue: "test",
		},
	}, nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(1), nil, nil, int64(0)).Return([]string{"123"}, nil)

	q := NewQueue(nil, mockStorage, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 1, nil, nil, 0)

	require.NoError(t, err)
	require.Len(t, *messages, 1, "expected one message")
	require.Equal(t, (*messages)[0], message.Message{ID: "123", Queue: "test"})
}

func TestPullPassesAckDeadlineAsRetryOnlyStorageLimit(t *testing.T) {
	tests := []struct {
		name          string
		ackDeadlineMs int64
		expectedMs    int64
		readDelay     time.Duration
		firstMissing  bool
	}{
		{name: "default deadline", expectedMs: cache.DefaultTimeoutMs},
		{name: "short deadline", ackDeadlineMs: 1, expectedMs: 1, readDelay: 10 * time.Millisecond},
		{name: "negative deadline", ackDeadlineMs: -1},
		{name: "retry lookup gets the same deadline", ackDeadlineMs: 100, expectedMs: 100, firstMissing: true},
		{name: "short retry lookup succeeds past the lease", ackDeadlineMs: 1, expectedMs: 1, readDelay: 10 * time.Millisecond, firstMissing: true},
		{name: "negative retry lookup still succeeds", ackDeadlineMs: -1, firstMissing: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockStorage := mocks.NewMockStorage(mockCtrl)
			mockCache := mocks.NewMockCache(mockCtrl)
			expectedDeadlineStart := time.Now().Truncate(time.Millisecond).Add(time.Duration(tt.expectedMs) * time.Millisecond)

			mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(1), nil, nil, tt.ackDeadlineMs).
				Return([]string{"123"}, nil)
			findCalls := 1
			if tt.firstMissing {
				findCalls++
			}
			var firstDeadline time.Time
			for call := 1; call <= findCalls; call++ {
				callNumber := call
				mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).DoAndReturn(
					func(ctx context.Context, _ *storage.FindOptions) ([]message.Message, error) {
						deadline, ok := storage.ReadRetryDeadline(ctx)
						require.True(t, ok)
						require.False(t, deadline.Before(expectedDeadlineStart))
						require.False(t, deadline.After(expectedDeadlineStart.Add(time.Second)))
						if callNumber == 1 {
							firstDeadline = deadline
						} else {
							require.Equal(t, firstDeadline, deadline)
						}
						require.NoError(t, ctx.Err())
						if tt.firstMissing && callNumber == 1 {
							return nil, nil
						}
						time.Sleep(tt.readDelay)
						if tt.readDelay > 0 {
							require.False(t, time.Now().Before(deadline))
						}
						require.NoError(t, ctx.Err())
						return []message.Message{{ID: "123", Queue: "test"}}, nil
					},
				)
			}

			q := NewQueue(nil, mockStorage, nil, mockCache)
			messages, err := q.Pull(context.Background(), "test", 1, nil, nil, tt.ackDeadlineMs)

			require.NoError(t, err)
			require.Equal(t, []message.Message{{ID: "123", Queue: "test"}}, *messages)
		})
	}
}

func TestPullBoundsPrimaryLookupAfterRetriedRead(t *testing.T) {
	tests := []struct {
		name             string
		ackDeadlineMs    int64
		firstReadDelay   time.Duration
		followupBehavior string
		expectedError    error
	}{
		{
			name:             "cancels a follow-up that crosses the lease",
			ackDeadlineMs:    500,
			followupBehavior: "wait for cancellation",
			expectedError:    context.Canceled,
		},
		{
			name:             "allows a follow-up that succeeds within the lease",
			ackDeadlineMs:    1_000,
			followupBehavior: "succeed",
		},
		{
			name:             "cancels a follow-up when the lease expired before it started",
			ackDeadlineMs:    500,
			firstReadDelay:   600 * time.Millisecond,
			followupBehavior: "return context error",
			expectedError:    context.Canceled,
		},
		{
			name:             "discards a result returned after the lease",
			ackDeadlineMs:    500,
			followupBehavior: "succeed late",
			expectedError:    context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockStorage := mocks.NewMockStorage(mockCtrl)
			mockCache := mocks.NewMockCache(mockCtrl)

			mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(1), nil, nil, tt.ackDeadlineMs).
				Return([]string{"123"}, nil)
			var firstDeadline time.Time
			mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ *storage.FindOptions) ([]message.Message, error) {
					firstDeadline, _ = storage.ReadRetryDeadline(ctx)
					storage.MarkReadRetryAttempt(ctx)
					time.Sleep(tt.firstReadDelay)
					return nil, nil
				},
			)
			mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ *storage.FindOptions) ([]message.Message, error) {
					deadline, ok := storage.ReadRetryDeadline(ctx)
					require.True(t, ok)
					require.Equal(t, firstDeadline, deadline)

					switch tt.followupBehavior {
					case "wait for cancellation":
						require.NoError(t, ctx.Err())
						select {
						case <-ctx.Done():
							require.False(t, time.Now().Before(deadline))
							return nil, ctx.Err()
						case <-time.After(time.Second):
							return []message.Message{{ID: "123", Queue: "test"}}, nil
						}
					case "return context error":
						require.ErrorIs(t, ctx.Err(), context.Canceled)
						return nil, ctx.Err()
					case "succeed late":
						time.Sleep(time.Duration(tt.ackDeadlineMs+100) * time.Millisecond)
						return []message.Message{{ID: "123", Queue: "test"}}, nil
					default:
						require.NoError(t, ctx.Err())
						return []message.Message{{ID: "123", Queue: "test"}}, nil
					}
				},
			)

			q := NewQueue(nil, mockStorage, nil, mockCache)
			messages, err := q.Pull(context.Background(), "test", 1, nil, nil, tt.ackDeadlineMs)

			if tt.expectedError != nil {
				require.ErrorIs(t, err, tt.expectedError)
				require.Nil(t, messages)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []message.Message{{ID: "123", Queue: "test"}}, *messages)
		})
	}
}

func TestPullDoesNotRemoveOrAuditMessagesWhenLateFollowupReturnsPartialResults(t *testing.T) {
	tests := []struct {
		name     string
		messages []message.Message
	}{
		{name: "empty result"},
		{name: "partial result", messages: []message.Message{{ID: "1", Queue: "test"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockStorage := mocks.NewMockStorage(mockCtrl)
			mockCache := mocks.NewMockCache(mockCtrl)
			mockAuditor := mocks.NewMockAuditor(mockCtrl)

			mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(2), nil, nil, int64(200)).
				Return([]string{"1", "2"}, nil)
			mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ *storage.FindOptions) ([]message.Message, error) {
					storage.MarkReadRetryAttempt(ctx)
					return nil, nil
				},
			)
			mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, *storage.FindOptions) ([]message.Message, error) {
					time.Sleep(300 * time.Millisecond)
					return tt.messages, nil
				},
			)

			q := NewQueue(mockAuditor, mockStorage, nil, mockCache)
			messages, err := q.Pull(context.Background(), "test", 2, nil, nil, 200)

			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Nil(t, messages)
		})
	}
}

type pullRetryMongoCollection struct {
	storage.MongoCollectionInterface
	find func(context.Context) (*mongo.Cursor, error)
}

func (collection *pullRetryMongoCollection) Find(ctx context.Context, _ interface{}, _ ...options.Lister[options.FindOptions]) (*mongo.Cursor, error) {
	return collection.find(ctx)
}

func TestPullBoundsPrimaryReadAfterMongoStorageRetries(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(1), nil, nil, int64(1_000)).
		Return([]string{"123"}, nil)

	startedAt := time.Now()
	secondaryCalls := 0
	secondaryCollection := &pullRetryMongoCollection{
		find: func(context.Context) (*mongo.Cursor, error) {
			secondaryCalls++
			if secondaryCalls == 1 {
				return nil, mongo.CommandError{Code: 11602, Message: "transient replica failover"}
			}
			return mongo.NewCursorFromDocuments([]interface{}{}, nil, nil)
		},
	}
	primaryCalls := 0
	primaryCollection := &pullRetryMongoCollection{
		find: func(ctx context.Context) (*mongo.Cursor, error) {
			primaryCalls++
			deadline, ok := storage.ReadRetryDeadline(ctx)
			require.True(t, ok)
			require.True(t, deadline.After(time.Now()))
			require.LessOrEqual(t, deadline.Sub(startedAt), time.Duration(1_100)*time.Millisecond)
			_, hasContextDeadline := ctx.Deadline()
			require.False(t, hasContextDeadline)

			select {
			case <-ctx.Done():
				require.False(t, time.Now().Before(deadline))
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return nil, fmt.Errorf("primary read was not canceled by the ack lease")
			}
		},
	}
	mongoStorage := storage.NewMongoStorageWithCollections(secondaryCollection, primaryCollection)
	q := NewQueue(nil, mongoStorage, nil, mockCache)

	messages, err := q.Pull(context.Background(), "test", 1, nil, nil, 1_000)

	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, messages)
	require.Equal(t, 2, secondaryCalls)
	require.Equal(t, 1, primaryCalls)
}

func TestPullRetryDeadlineClampsMaximumAckDeadline(t *testing.T) {
	startedAt := time.Now()

	deadline := pullRetryDeadline(startedAt, math.MaxInt64)

	require.True(t, deadline.After(startedAt))
}

func TestPullRetryDeadlineRoundsStartDownToMilliseconds(t *testing.T) {
	startedAt := time.Unix(1, 999_999_999)

	deadline := pullRetryDeadline(startedAt, 100)

	require.Equal(t, startedAt.Truncate(time.Millisecond).Add(100*time.Millisecond), deadline)
}

func TestAckStorageErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Ack(gomock.Any(), &message.Message{
		ID:    "id",
		Queue: "queue",
	}).Return(int64(0), errors.New("ack_error"))
	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(nil, mockStorage, nil, mockCache)

	result, err := q.Ack(ctx, &message.Message{
		ID:    "id",
		Queue: "queue",
	}, "")

	require.Error(t, err)
	require.False(t, result)
}

func TestAckMakeAvailableErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	testTime := time.UnixMilli(1688060713537)
	defer dtime.SetNowProviderValues(testTime)()

	msg := &message.Message{
		ID:        "id",
		Queue:     "queue",
		LastUsage: &testTime,
	}
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Ack(gomock.Any(), msg).Return(int64(1), nil)
	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().MakeAvailable(gomock.Any(), msg).Return(false, errors.New("make available error"))

	q := NewQueue(nil, mockStorage, nil, mockCache)

	result, err := q.Ack(ctx, &message.Message{
		ID:        "id",
		LastUsage: &testTime,
		Queue:     "queue",
	}, "")

	require.Error(t, err)
	require.False(t, result)
}

func TestAckSuccessfulShouldAudit(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	msg := &message.Message{
		ID:    "id",
		Queue: "queue",
	}
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Ack(gomock.Any(), msg).Return(int64(1), nil)
	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().MakeAvailable(gomock.Any(), msg).Return(true, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:                msg.ID,
		Queue:             msg.Queue,
		LastScoreSubtract: msg.LastScoreSubtract,
		Breakpoint:        msg.Breakpoint,
		Signal:            audit.ACK,
		Reason:            "reason",
	})

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Ack(ctx, &message.Message{
		ID:    "id",
		Queue: "queue",
	}, "reason")

	require.NoError(t, err)
	require.True(t, result)
}

func TestAckNilMessage(t *testing.T) {
	t.Parallel()

	q := NewQueue(nil, nil, nil, nil)

	result, err := q.Ack(ctx, nil, "")

	require.NoError(t, err)
	require.False(t, result)
}

func TestAckWithoutQueue(t *testing.T) {
	t.Parallel()

	q := NewQueue(nil, nil, nil, nil)

	result, err := q.Ack(ctx, &message.Message{ID: "1"}, "")

	require.Error(t, err)
	require.False(t, result)
}

func TestAckWithoutId(t *testing.T) {
	t.Parallel()

	q := NewQueue(nil, nil, nil, nil)

	result, err := q.Ack(ctx, &message.Message{Queue: "queue"}, "")

	require.Error(t, err)
	require.False(t, result)
}

func TestNackMakeAvailableErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	msg := &message.Message{
		ID:    "id",
		Queue: "queue",
		Score: score.Min,
	}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Nack(gomock.Any(), msg).Return(int64(1), nil)
	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().MakeAvailable(gomock.Any(), msg).Return(false, errors.New("make available error"))

	q := NewQueue(nil, mockStorage, nil, mockCache)

	result, err := q.Nack(ctx, &message.Message{
		ID:    "id",
		Queue: "queue",
	}, now, "")

	require.Error(t, err)
	require.False(t, result)
}

func TestNackSuccessfulShouldAudit(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	expectCall := &message.Message{
		ID:    "id",
		Queue: "queue",
		Score: score.Min,
	}
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Nack(gomock.Any(), expectCall).Return(int64(1), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().MakeAvailable(gomock.Any(), expectCall).Return(true, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:                expectCall.ID,
		Queue:             expectCall.Queue,
		LastScoreSubtract: expectCall.LastScoreSubtract,
		Breakpoint:        expectCall.Breakpoint,
		Signal:            audit.NACK,
		Reason:            "reason",
	})

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Nack(ctx, &message.Message{
		ID:    "id",
		Queue: "queue",
	}, now, "reason")

	require.NoError(t, err)
	require.True(t, result)
}

func TestNackNilMessage(t *testing.T) {
	t.Parallel()

	q := NewQueue(nil, nil, nil, nil)

	result, err := q.Nack(ctx, nil, time.Now(), "")

	require.NoError(t, err)
	require.False(t, result)
}

func TestNackWithoutQueue(t *testing.T) {
	t.Parallel()

	q := NewQueue(nil, nil, nil, nil)

	result, err := q.Nack(ctx, &message.Message{ID: "1"}, time.Now(), "")

	require.Error(t, err)
	require.False(t, result)
}

func TestNackWithoutId(t *testing.T) {
	t.Parallel()

	q := NewQueue(nil, nil, nil, nil)

	result, err := q.Nack(ctx, &message.Message{Queue: "queue"}, time.Now(), "")

	require.Error(t, err)
	require.False(t, result)
}

func TestPullShouldDeleteNotFoundInStorageAndReturnRemaining(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("score", 1)

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "2", "3"},
			Queue: "test",
		},
		Limit: int64(3),
	}).Return([]message.Message{
		{
			ID:    "1",
			Queue: "test",
		},
	}, nil)
	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"2", "3"},
			Queue: "test",
		},
		Limit: int64(2),
		Retry: true,
	}).Return([]message.Message{}, nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(3), nil, nil, int64(0)).Return([]string{"1", "2", "3"}, nil)
	mockCache.EXPECT().Remove(gomock.Any(), "test", "2", "3").Return(int64(2), nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "2",
		Queue:  "test",
		Signal: audit.MISSING_STORAGE,
	})
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "3",
		Queue:  "test",
		Signal: audit.MISSING_STORAGE,
	})
	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 3, nil, nil, 0)

	require.NoError(t, err)
	require.Len(t, *messages, 1, "expected one message")
	require.Equal(t, (*messages)[0], message.Message{ID: "1", Queue: "test"})
}

func TestPullElementsFromRetryShouldNotAuditMissingElements(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("score", 1)

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "2", "3"},
			Queue: "test",
		},
		Limit: int64(3),
	}).Return(nil, nil)

	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "2", "3"},
			Queue: "test",
		},
		Limit: int64(3),
		Retry: true,
	}).Return([]message.Message{
		{
			ID:    "1",
			Queue: "test",
		}, {
			ID:    "2",
			Queue: "test",
		}, {
			ID:    "3",
			Queue: "test",
		},
	}, nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(3), nil, nil, int64(0)).Return([]string{"1", "2", "3"}, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 3, nil, nil, 0)

	require.NoError(t, err)
	require.Len(t, *messages, 3)
}

func TestPullElementsFromBothFirstTryAndRetryShouldMergeElementsAndKeepScoreOrder(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("score", 1)

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "2", "3"},
			Queue: "test",
		},
		Limit: int64(3),
	}).Return([]message.Message{
		{
			ID:    "2",
			Queue: "test",
			Score: 2,
		},
	}, nil)

	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "3"},
			Queue: "test",
		},
		Limit: int64(2),
		Retry: true,
	}).Return([]message.Message{
		{
			ID:    "1",
			Queue: "test",
			Score: 1,
		}, {
			ID:    "3",
			Queue: "test",
			Score: 3,
		},
	}, nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(3), nil, nil, int64(0)).Return([]string{"1", "2", "3"}, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 3, nil, nil, 0)

	require.NoError(t, err)
	require.Len(t, *messages, 3)

	require.Equal(t, "1", (*messages)[0].ID)
	require.Equal(t, "2", (*messages)[1].ID)
	require.Equal(t, "3", (*messages)[2].ID)
}

func TestPullNothingFoundOnStorage(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("score", 1)

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "2", "3"},
			Queue: "test",
		},
		Limit: int64(3),
	}).Return(nil, nil)

	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Sort: sort,
		InternalFilter: &storage.InternalFilter{
			Ids:   &[]string{"1", "2", "3"},
			Queue: "test",
		},
		Limit: int64(3),
		Retry: true,
	}).Return(nil, nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(3), nil, nil, int64(0)).Return([]string{"1", "2", "3"}, nil)
	mockCache.EXPECT().Remove(gomock.Any(), "test", "1", "2", "3").Return(int64(3), nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "1",
		Queue:  "test",
		Signal: audit.MISSING_STORAGE,
	})
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "2",
		Queue:  "test",
		Signal: audit.MISSING_STORAGE,
	})
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "3",
		Queue:  "test",
		Signal: audit.MISSING_STORAGE,
	})
	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 3, nil, nil, 0)

	require.NoError(t, err)
	require.Nil(t, messages)
}

func TestPullCacheError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(1), nil, nil, int64(0)).Return(nil, errors.New("cache_error"))

	q := NewQueue(nil, nil, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 1, nil, nil, 0)

	require.Error(t, err)
	require.Nil(t, messages)
}

func TestPullCacheNoResults(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().PullMessages(gomock.Any(), "test", int64(1), nil, nil, int64(0)).Return(nil, nil)

	q := NewQueue(nil, nil, nil, mockCache)

	messages, err := q.Pull(ctx, "test", 1, nil, nil, 0)

	require.NoError(t, err)
	require.Nil(t, messages)
}

type isSameEntry struct {
	value audit.Entry
}

func (m isSameEntry) Matches(arg interface{}) bool {
	entry := arg.(audit.Entry)

	if entry.Queue != m.value.Queue {
		return false
	}

	if entry.Signal != m.value.Signal {
		return false
	}

	if entry.ID != m.value.ID {
		return false
	}

	return true
}

func (m isSameEntry) String() string {
	return fmt.Sprintf("%v", m.value)
}

func TestQueueTimeoutError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().TimeoutMessages(gomock.Any(), "queue_test").Return(nil, errors.New("test_error"))

	q := NewQueue(nil, nil, nil, mockCache)

	_, err := q.TimeoutMessages(ctx, "queue_test")

	require.Error(t, err)
}

func TestQueueRemoveShouldRemoveFromCacheAndStorage(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().Remove(gomock.Any(), "queue_test", "1", "2").Return(int64(1), nil)
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Remove(gomock.Any(), "queue_test", "1", "2").Return(int64(2), nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "2",
		Queue:  "queue_test",
		Signal: audit.REMOVE,
		Reason: "",
	})
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "1",
		Queue:  "queue_test",
		Signal: audit.REMOVE,
		Reason: "",
	})

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	cacheRemoved, storageRemoved, err := q.Remove(ctx, "queue_test", "", "1", "2")
	require.NoError(t, err)
	require.Equal(t, int64(1), cacheRemoved)
	require.Equal(t, int64(2), storageRemoved)
}

func TestQueueRemoveCacheError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Remove(gomock.Any(), "queue_test", "1").Return(int64(1), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().Remove(gomock.Any(), "queue_test", "1").Return(int64(0), errors.New("cache_error"))

	q := NewQueue(nil, mockStorage, nil, mockCache)

	cacheRemoved, storageRemoved, err := q.Remove(ctx, "queue_test", "", "1")
	require.Error(t, err)
	require.Equal(t, int64(0), cacheRemoved)
	require.Equal(t, int64(1), storageRemoved)
}

func TestQueueRemoveStorageError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Remove(gomock.Any(), "queue_test", "1").Return(int64(0), errors.New("storage_error"))

	q := NewQueue(nil, mockStorage, nil, nil)

	cacheRemoved, storageRemoved, err := q.Remove(ctx, "queue_test", "", "1")
	require.Error(t, err)
	require.Equal(t, int64(0), cacheRemoved)
	require.Equal(t, int64(0), storageRemoved)
}

func TestQueueRemoveStorageFirstPreventsOrphaning(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Remove(gomock.Any(), "queue_test", "1").Return(int64(0), errors.New("storage_error"))

	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(nil, mockStorage, nil, mockCache)

	cacheRemoved, storageRemoved, err := q.Remove(ctx, "queue_test", "", "1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "storage_error")
	require.Equal(t, int64(0), cacheRemoved)
	require.Equal(t, int64(0), storageRemoved)
}

func TestQueueTimeout(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().TimeoutMessages(gomock.Any(), "queue_test").Return([]string{"1", "2"}, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	mockAuditor.EXPECT().Store(gomock.Any(), isSameEntry{audit.Entry{
		ID:     "1",
		Signal: audit.TIMEOUT,
		Queue:  "queue_test",
	}}).Times(1)
	mockAuditor.EXPECT().Store(gomock.Any(), isSameEntry{audit.Entry{
		ID:     "2",
		Signal: audit.TIMEOUT,
		Queue:  "queue_test",
	}}).Times(1)

	q := NewQueue(mockAuditor, nil, nil, mockCache)

	ids, err := q.TimeoutMessages(ctx, "queue_test")

	require.NoError(t, err)
	require.Equal(t, []string{"1", "2"}, ids)
}

func TestAddMessagesToCacheSameIdInSameRequestShouldSetLastElementScore(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	queueMsg1 := &message.Message{
		ID:        "id",
		Queue:     "queue",
		LastUsage: &now,
		Score:     score.GetScoreByDefaultAlgorithm(),
	}
	queueMsg2 := &message.Message{
		// No last usage
		ID:    "id",
		Queue: "queue",
		Score: score.Min,
	}
	queue2Msg := &message.Message{
		// Different queue with score
		ID:        "id",
		Queue:     "queue2",
		LastUsage: &now,
		Score:     score.GetScoreByDefaultAlgorithm(),
	}

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().Insert(gomock.Any(), "queue", queueMsg1, queueMsg2).Return([]string{"id", "id"}, nil)
	mockCache.EXPECT().Insert(gomock.Any(), "queue2", queue2Msg).Return([]string{"id"}, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "id",
		Queue:  "queue2",
		Signal: audit.INSERT_CACHE,
	})
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:     "id",
		Queue:  "queue",
		Signal: audit.INSERT_CACHE,
	}).MinTimes(2)

	q := NewQueue(mockAuditor, nil, nil, mockCache)

	messages := []*message.Message{queueMsg1, queueMsg2, queue2Msg}
	count, err := q.AddMessagesToCache(ctx, messages...)

	require.NoError(t, err)
	require.Equal(t, int64(3), count)
}

func TestAddMessagesToStorageWithoutEditingQueueConfiguration(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	messages := []*message.Message{{
		ID:        "id",
		Queue:     "queue",
		LastUsage: &now,
	}, {
		// No last usage
		ID:    "id",
		Queue: "queue",
	}, {
		// Different queue with score (should be ignored)
		ID:        "id",
		Queue:     "queue2",
		LastUsage: &now,
		Score:     1234,
	}}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Insert(gomock.Any(), messages).Return(int64(2), int64(0), nil)

	q := NewQueue(nil, mockStorage, nil, nil)

	inserted, updated, err := q.AddMessagesToStorage(ctx, messages...)

	require.NoError(t, err)
	require.Equal(t, int64(2), inserted)
	require.Equal(t, int64(0), updated)
}

func TestAddMessagesError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	errMsg := &message.Message{
		ID:        "id",
		Queue:     "queue",
		LastUsage: &now,
		Score:     score.GetScoreByDefaultAlgorithm(),
	}

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().Insert(gomock.Any(), "queue", errMsg).Return(nil, errors.New("insert error"))

	q := NewQueue(nil, nil, nil, mockCache)

	messages := []*message.Message{errMsg}
	_, err := q.AddMessagesToCache(ctx, messages...)

	require.Error(t, err)
}

func TestRemoveExceedingMessagesQueueZeroMaxElementsShouldDoNothing(t *testing.T) {
	testRemoveExceedingMessagesDoNothing(t, &configuration.QueueConfiguration{MaxElements: 0, Queue: "q1"})
}

func TestRemoveExceedingMessagesQueueNoNameShouldDoNothing(t *testing.T) {
	testRemoveExceedingMessagesDoNothing(t, &configuration.QueueConfiguration{MaxElements: 150, Queue: ""})
}

func testRemoveExceedingMessagesDoNothing(t *testing.T, config *configuration.QueueConfiguration) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(&audit.AuditorImpl{}, mockStorage, NewQueueConfigurationService(ctx, mockStorage), mockCache)

	require.NoError(t, q.removeExceedingMessagesFromQueue(ctx, config))
}

func TestRemoveExceedingMessagesEmptyQueueShouldDoNothing(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)

	queueConfiguration := &configuration.QueueConfiguration{MaxElements: 2, Queue: "q1"}
	mockStorage.EXPECT().Count(gomock.Any(), &storage.FindOptions{InternalFilter: &storage.InternalFilter{Queue: "q1"}, Comment: hkRemoveExceedingMessages1Comment}, &storage.CountOptions{
		Comment: hkRemoveExceedingMessages1Comment,
	}).Return(int64(0), nil)

	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(&audit.AuditorImpl{}, mockStorage, NewQueueConfigurationService(ctx, mockStorage), mockCache)

	require.NoError(t, q.removeExceedingMessagesFromQueue(ctx, queueConfiguration))
}

func TestRemoveExceedingMessagesErrorCountingShouldReturnError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	queueConfiguration := &configuration.QueueConfiguration{MaxElements: 2, Queue: "q1"}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Count(gomock.Any(), &storage.FindOptions{InternalFilter: &storage.InternalFilter{Queue: "q1"},
		Comment: hkRemoveExceedingMessages1Comment}, &storage.CountOptions{
		Comment: hkRemoveExceedingMessages1Comment,
	}).Return(int64(0), fmt.Errorf("anyerr"))

	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(&audit.AuditorImpl{}, mockStorage, NewQueueConfigurationService(ctx, mockStorage), mockCache)

	require.Error(t, q.removeExceedingMessagesFromQueue(ctx, queueConfiguration))
}

func TestRemoveExceedingMessagesShouldRemoveExceedingElements(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)

	maxElements := int64(2)
	count := int64(5)

	queueConfiguration := &configuration.QueueConfiguration{MaxElements: maxElements, Queue: "q1"}

	mockStorage.EXPECT().Count(gomock.Any(), &storage.FindOptions{InternalFilter: &storage.InternalFilter{Queue: "q1"},
		Comment: hkRemoveExceedingMessages1Comment}, &storage.CountOptions{
		Comment: hkRemoveExceedingMessages1Comment,
	}).Return(count, nil)

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("expiry_date", 1)

	mockStorage.EXPECT().Find(gomock.Any(), &storage.FindOptions{
		Limit: count - maxElements,
		InternalFilter: &storage.InternalFilter{
			Queue: "q1",
		},
		Projection: &map[string]int{
			"id":  1,
			"_id": 0,
		},
		Sort:    sort,
		Comment: hkRemoveExceedingMessages2Comment,
	}).Return([]message.Message{{ID: "1"}, {ID: "2"}}, nil)

	mockStorage.EXPECT().Remove(gomock.Any(), "q1", []string{"1", "2"}).Return(int64(2), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().Remove(gomock.Any(), "q1", []string{"1", "2"}).Return(int64(2), nil)

	q := NewQueue(&audit.AuditorImpl{}, mockStorage, NewQueueConfigurationService(ctx, mockStorage), mockCache)

	require.NoError(t, q.removeExceedingMessagesFromQueue(ctx, queueConfiguration))
}

func TestRemoveExceedingMessagesFindErrorShouldRemoveResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)

	maxElements := int64(2)
	count := int64(5)

	queueConfiguration := &configuration.QueueConfiguration{MaxElements: maxElements, Queue: "q1"}

	mockStorage.EXPECT().Count(gomock.Any(), &storage.FindOptions{InternalFilter: &storage.InternalFilter{Queue: "q1"},
		Comment: hkRemoveExceedingMessages1Comment}, &storage.CountOptions{Comment: hkRemoveExceedingMessages1Comment}).Return(count, nil)

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("expiry_date", 1)

	mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("anyerror"))

	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(&audit.AuditorImpl{}, mockStorage, NewQueueConfigurationService(ctx, mockStorage), mockCache)

	require.Error(t, q.removeExceedingMessagesFromQueue(ctx, queueConfiguration))
}

func TestRemoveExceedingMessagesRemoveErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)

	maxElements := int64(2)
	count := int64(5)

	queueConfiguration := &configuration.QueueConfiguration{MaxElements: maxElements, Queue: "q1"}

	mockStorage.EXPECT().Count(gomock.Any(), &storage.FindOptions{InternalFilter: &storage.InternalFilter{Queue: "q1"}, Comment: hkRemoveExceedingMessages1Comment}, &storage.CountOptions{Comment: hkRemoveExceedingMessages1Comment}).Return(count, nil)

	sort := orderedmap.NewOrderedMap[string, int]()
	sort.Set("expiry_date", 1)

	mockStorage.EXPECT().Find(gomock.Any(), gomock.Any()).Return([]message.Message{{ID: "1"}, {ID: "2"}}, nil)
	mockStorage.EXPECT().Remove(gomock.Any(), "q1", []string{"1", "2"}).Return(int64(0), fmt.Errorf("anyerror"))

	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(&audit.AuditorImpl{}, mockStorage, NewQueueConfigurationService(ctx, mockStorage), mockCache)

	require.Error(t, q.removeExceedingMessagesFromQueue(ctx, queueConfiguration))
}

func TestCountShouldCallStorage(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	opts := &storage.FindOptions{Comment: queueCountComment}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Count(ctx, opts, &storage.CountOptions{Comment: queueCountComment}).Return(int64(12), nil)
	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(nil, mockStorage, nil, mockCache)

	result, err := q.Count(ctx, opts)

	require.NoError(t, err)
	require.Equal(t, int64(12), result)
}

func TestNilOptsShouldCreateEmptyOpts(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	opts := &storage.FindOptions{Comment: queueCountComment}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Count(ctx, opts, &storage.CountOptions{Comment: queueCountComment}).Return(int64(12), nil)
	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(nil, mockStorage, nil, mockCache)

	result, err := q.Count(ctx, nil)

	require.NoError(t, err)
	require.Equal(t, int64(12), result)
}

func TestCountStorageErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	opts := &storage.FindOptions{Comment: queueCountComment}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Count(ctx, opts, &storage.CountOptions{Comment: queueCountComment}).Return(int64(0), fmt.Errorf("error"))
	mockCache := mocks.NewMockCache(mockCtrl)

	q := NewQueue(nil, mockStorage, nil, mockCache)

	result, err := q.Count(ctx, nil)

	require.Error(t, err)
	require.Equal(t, int64(0), result)
}

func TestAckWithLockShouldLock(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	msg := &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Ack(gomock.Any(), msg).Return(int64(1), nil)
	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().LockMessage(gomock.Any(), msg, cache.LOCK_ACK).Return(true, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:                msg.ID,
		Queue:             msg.Queue,
		LastScoreSubtract: msg.LastScoreSubtract,
		Breakpoint:        msg.Breakpoint,
		Signal:            audit.ACK,
		Reason:            "reason",
		LockMs:            10,
	})

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Ack(ctx, &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}, "reason")

	require.NoError(t, err)
	require.True(t, result)
}

func TestAckWithLockAndScoreShouldLockWithScore(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	msg := &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
		Score:  1234,
	}
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Ack(gomock.Any(), msg).Return(int64(1), nil)
	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().LockMessage(gomock.Any(), msg, cache.LOCK_ACK).Return(true, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:                msg.ID,
		Queue:             msg.Queue,
		LastScoreSubtract: msg.LastScoreSubtract,
		Breakpoint:        msg.Breakpoint,
		Signal:            audit.ACK,
		Reason:            "reason",
		LockMs:            10,
	})

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Ack(ctx, &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
		Score:  1234,
	}, "reason")

	require.NoError(t, err)
	require.True(t, result)
}

func TestAckWithLockErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	msg := &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}
	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Ack(gomock.Any(), msg).Return(int64(1), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().LockMessage(gomock.Any(), msg, cache.LOCK_ACK).Return(false, fmt.Errorf("error"))

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Ack(ctx, &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}, "reason")

	require.Error(t, err)
	require.False(t, result)
}

func TestNackWithLockShouldLock(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	msg := &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Nack(gomock.Any(), msg).Return(int64(1), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().LockMessage(gomock.Any(), msg, cache.LOCK_NACK).Return(true, nil)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)
	mockAuditor.EXPECT().Store(gomock.Any(), audit.Entry{
		ID:                msg.ID,
		Queue:             msg.Queue,
		LastScoreSubtract: msg.LastScoreSubtract,
		Breakpoint:        msg.Breakpoint,
		Signal:            audit.NACK,
		Reason:            "reason",
		LockMs:            10,
	})

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Nack(ctx, &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}, now, "reason")

	require.NoError(t, err)
	require.True(t, result)
}

func TestNackWithLockErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	msg := &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Nack(gomock.Any(), msg).Return(int64(1), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().LockMessage(gomock.Any(), msg, cache.LOCK_NACK).Return(false, fmt.Errorf("error"))

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Nack(ctx, &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}, now, "reason")

	require.Error(t, err)
	require.False(t, result)
}

func TestNackWithStorageErrorShouldResultError(t *testing.T) {
	t.Parallel()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	now := time.Now()

	msg := &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Nack(gomock.Any(), msg).Return(int64(0), errors.New("error"))

	mockCache := mocks.NewMockCache(mockCtrl)

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	result, err := q.Nack(ctx, &message.Message{
		ID:     "id",
		Queue:  "queue",
		LockMs: 10,
	}, now, "reason")

	require.Error(t, err)
	require.False(t, result)
}

func TestFlush(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStorage := mocks.NewMockStorage(mockCtrl)
	mockStorage.EXPECT().Flush(gomock.Any()).Return(int64(1), nil)

	mockCache := mocks.NewMockCache(mockCtrl)
	mockCache.EXPECT().Flush(gomock.Any()).Return()

	mockAuditor := mocks.NewMockAuditor(mockCtrl)

	q := NewQueue(mockAuditor, mockStorage, nil, mockCache)

	val, err := q.Flush(context.Background())

	require.NoError(t, err)
	require.True(t, val)
}

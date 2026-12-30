package queue

import (
	"time"

	"github.com/takenet/deckard/internal/queue/cache"
)

func pullRetryDeadline(startedAt time.Time, ackDeadlineMs int64) time.Time {
	startedAt = startedAt.Truncate(time.Millisecond)
	if ackDeadlineMs == 0 {
		ackDeadlineMs = cache.DefaultTimeoutMs
	}
	if ackDeadlineMs < 0 {
		return startedAt
	}

	maxDuration := time.Duration(1<<63 - 1)
	maxMilliseconds := int64(maxDuration / time.Millisecond)
	timeout := maxDuration
	if ackDeadlineMs <= maxMilliseconds {
		timeout = time.Duration(ackDeadlineMs) * time.Millisecond
	}

	return startedAt.Add(timeout)
}

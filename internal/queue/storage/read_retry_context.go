package storage

import (
	"context"
	"time"
)

type readRetryDeadlineKey struct{}

// WithReadRetryDeadline limits retry delays, cancels in-flight retries, and leaves the initial read uncanceled.
func WithReadRetryDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, readRetryDeadlineKey{}, deadline)
}

// ReadRetryDeadline returns the retry deadline attached to ctx, if any.
func ReadRetryDeadline(ctx context.Context) (time.Time, bool) {
	deadline, ok := ctx.Value(readRetryDeadlineKey{}).(time.Time)
	return deadline, ok
}

func withReadRetryDeadline(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	retryCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(time.Until(deadline), cancel)
	return retryCtx, func() {
		timer.Stop()
		cancel()
	}
}

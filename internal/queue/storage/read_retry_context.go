package storage

import (
	"context"
	"time"
)

type readRetryContextKey struct{}

// WithReadRetryDeadline attaches a retry limit while leaving the initial read uncanceled.
func WithReadRetryDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, readRetryContextKey{}, &readRetryContext{deadline: deadline})
}

// ReadRetryDeadline returns the retry deadline attached to ctx, if any.
func ReadRetryDeadline(ctx context.Context) (time.Time, bool) {
	retryContext, ok := ctx.Value(readRetryContextKey{}).(*readRetryContext)
	if !ok {
		return time.Time{}, false
	}

	return retryContext.deadline, true
}

// MarkReadRetryAttempt records that a read has started an application-level retry.
func MarkReadRetryAttempt(ctx context.Context) {
	if retryContext, ok := ctx.Value(readRetryContextKey{}).(*readRetryContext); ok {
		retryContext.retryAttempted = true
	}
}

// ReadRetryAttempted reports whether a read started an application-level retry.
func ReadRetryAttempted(ctx context.Context) bool {
	retryContext, ok := ctx.Value(readRetryContextKey{}).(*readRetryContext)
	return ok && retryContext.retryAttempted
}

// WithReadRetryAttemptDeadline cancels a follow-up read when its retry lease expires.
func WithReadRetryAttemptDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ReadRetryDeadline(ctx)
	if !ok {
		return ctx, func() {}
	}
	if !time.Now().Before(deadline) {
		retryCtx, cancel := context.WithCancel(ctx)
		cancel()
		return retryCtx, func() {}
	}

	return withReadRetryDeadline(ctx, deadline)
}

func withReadRetryDeadline(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	retryCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(time.Until(deadline), cancel)
	return retryCtx, func() {
		timer.Stop()
		cancel()
	}
}

type readRetryContext struct {
	deadline       time.Time
	retryAttempted bool
}

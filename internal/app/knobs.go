package app

import (
	"context"
	"time"
)

type (
	stopGraceKey struct{}
	deadlineKey  struct{}
	prePushKey   struct{}
)

// withStopGrace is ctx with the stop grace d; a test shortens it for its own run.
func withStopGrace(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, stopGraceKey{}, d)
}

// stopGraceOf is how long a stopped run has between SIGINT and SIGKILL.
func stopGraceOf(ctx context.Context) time.Duration {
	if d, ok := ctx.Value(stopGraceKey{}).(time.Duration); ok {
		return d
	}
	return defaultStopGrace
}

// deadlineSource bounds a context by a time limit, as context.WithTimeout does.
type deadlineSource func(context.Context, time.Duration) (context.Context, context.CancelFunc)

// withDeadlineSource is ctx whose time limits come from source; a test passes
// one that expires on evidence, since a clock races how fast a child starts.
func withDeadlineSource(ctx context.Context, source deadlineSource) context.Context {
	return context.WithValue(ctx, deadlineKey{}, source)
}

// withLimit is ctx ending with context.DeadlineExceeded once d has passed.
func withLimit(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if source, ok := ctx.Value(deadlineKey{}).(deadlineSource); ok {
		return source(ctx, d)
	}
	return context.WithTimeout(ctx, d)
}

// withPrePushHook is ctx with the probe for whether gate runs inside a pre-push hook.
func withPrePushHook(ctx context.Context, probe func() bool) context.Context {
	return context.WithValue(ctx, prePushKey{}, probe)
}

// inPrePushHook reports whether gate was started by a git pre-push hook,
// unless ctx pins the answer: this repository's suite runs inside its own
// pre-push hook, so a test that depends on the answer pins it.
func inPrePushHook(ctx context.Context) bool {
	if probe, ok := ctx.Value(prePushKey{}).(func() bool); ok {
		return probe()
	}
	return walkForPrePushHook(ctx)
}

package app

import (
	"context"
	"time"
)

type (
	stopGraceKey struct{}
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

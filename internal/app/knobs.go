package app

import (
	"context"
	"time"
)

type (
	stopGraceKey struct{}
	deadlineKey  struct{}
	prePushKey   struct{}
	lockWaitKey  struct{}
	startDirKey  struct{}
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

// withLockWaitHook is ctx whose runs call hook when they first find their
// lock held; a test uses it to know a waiter is blocked.
func withLockWaitHook(ctx context.Context, hook func()) context.Context {
	return context.WithValue(ctx, lockWaitKey{}, hook)
}

func onLockWait(ctx context.Context) {
	if hook, ok := ctx.Value(lockWaitKey{}).(func()); ok {
		hook()
	}
}

// withStartDir is ctx whose runs without -C start in dir rather than the
// working directory of the process, which a parallel test cannot change.
func withStartDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, startDirKey{}, dir)
}

func startDirOf(ctx context.Context) string {
	if dir, ok := ctx.Value(startDirKey{}).(string); ok {
		return dir
	}
	return "."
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

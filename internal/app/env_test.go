package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/go-quicktest/qt"
)

// testEnvs holds what each test changed in the environment gate runs with,
// in order; an entry without "=" removes its key. t.Setenv changes the process
// and so forbids t.Parallel; a test changes its own view here instead.
var testEnvs sync.Map // test name -> changes

// testEnv is the environment of t: the process environment plus what the test changed.
func testEnv(t testing.TB) env.Env {
	t.Helper()
	e := env.Env(os.Environ())
	// A subtest sees what its parents changed, so each name along the path counts.
	var changes []string
	name := t.Name()
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '/' {
			v, _ := testEnvs.Load(name[:i])
			c, _ := v.([]string)
			changes = append(changes, c...)
		}
	}
	for _, c := range changes {
		if strings.Contains(c, "=") {
			e = append(slices.Clone(e), c)
			continue
		}
		var kept env.Env
		for _, kv := range e {
			if !strings.HasPrefix(kv, c+"=") {
				kept = append(kept, kv)
			}
		}
		e = kept
	}
	return e
}

func addChange(t *testing.T, change string) {
	t.Helper()
	v, loaded := testEnvs.Load(t.Name())
	if !loaded {
		t.Cleanup(func() { testEnvs.Delete(t.Name()) })
	}
	prev, _ := v.([]string)
	testEnvs.Store(t.Name(), append(slices.Clone(prev), change))
}

// setenv is t.Setenv for the environment gate reads, which only this test sees.
func setenv(t *testing.T, key, value string) {
	t.Helper()
	addChange(t, key+"="+value)
}

// unsetenv removes key from the environment gate sees in t.
func unsetenv(t *testing.T, key string) {
	t.Helper()
	addChange(t, key)
}

func getenv(t testing.TB, key string) string {
	t.Helper()
	return testEnv(t).Getenv(key)
}

// testGraces and testHooks hold what a test set for its own runs, by test name.
var (
	testGraces sync.Map // test name -> time.Duration
	testHooks  sync.Map // test name -> func() bool
	testReady  sync.Map // test name -> func() bool

	testProbes    sync.Map // test name -> []func(*memProbes)
	testLockWaits sync.Map // test name -> func()
	testStartDirs sync.Map // test name -> string
)

// probeChange changes the memory probes of t's runs, after every earlier
// change of t and its parents.
func probeChange(t *testing.T, change func(*memProbes)) {
	t.Helper()
	v, loaded := testProbes.Load(t.Name())
	if !loaded {
		t.Cleanup(func() { testProbes.Delete(t.Name()) })
	}
	prev, _ := v.([]func(*memProbes))
	testProbes.Store(t.Name(), append(slices.Clone(prev), change))
}

// onLockWaitIn calls hook when a run of t first finds its lock held.
func onLockWaitIn(t *testing.T, hook func()) {
	t.Helper()
	testLockWaits.Store(t.Name(), hook)
	t.Cleanup(func() { testLockWaits.Delete(t.Name()) })
}

// startIn makes the runs of t that name no -C start in dir.
func startIn(t *testing.T, dir string) {
	t.Helper()
	testStartDirs.Store(t.Name(), dir)
	t.Cleanup(func() { testStartDirs.Delete(t.Name()) })
}

// testStopGrace is the grace a test's runs get unless it sets its own: short,
// so a child that ignores SIGINT does not hold a test for the production wait.
const testStopGrace = time.Second

// setStopGrace sets the SIGINT-to-SIGKILL grace of t's runs.
func setStopGrace(t *testing.T, d time.Duration) {
	t.Helper()
	testGraces.Store(t.Name(), d)
	t.Cleanup(func() { testGraces.Delete(t.Name()) })
}

// setPrePushHook pins whether t's runs think they sit in a pre-push hook.
// Unset it is false: this suite runs inside this repository's own hook, and an
// ancestor walk would then isolate every gate a test starts.
func setPrePushHook(t *testing.T, in bool) {
	t.Helper()
	testHooks.Store(t.Name(), func() bool { return in })
	t.Cleanup(func() { testHooks.Delete(t.Name()) })
}

// expireDeadlineWhen makes every time limit of t's runs pass once ready
// reports true, whatever its duration: the child has then provably reached the
// state the test is about, which no duration promises on a loaded host.
func expireDeadlineWhen(t *testing.T, ready func() bool) {
	t.Helper()
	testReady.Store(t.Name(), ready)
	t.Cleanup(func() { testReady.Delete(t.Name()) })
}

// exited is a ready check: the process whose pid the file at path holds has
// been reaped, so whoever waited on it has its status.
func exited(path string) func() bool {
	return func() bool {
		raw, err := os.ReadFile(filepath.Clean(path))
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && convErr == nil && processGone(pid)
	}
}

// evidenceDeadline is a context whose deadline passes when ready says so.
type evidenceDeadline struct {
	context.Context //nolint:containedctx // a Context implementation holds its parent

	done chan struct{}
	mu   sync.Mutex
	err  error
}

func (c *evidenceDeadline) Done() <-chan struct{} { return c.done }

func (c *evidenceDeadline) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *evidenceDeadline) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
		close(c.done)
	}
}

func newEvidenceDeadline(parent context.Context, ready func() bool) (context.Context, context.CancelFunc) {
	c := &evidenceDeadline{Context: parent, done: make(chan struct{})}
	go func() {
		for {
			select {
			case <-parent.Done():
				c.end(parent.Err())
				return
			case <-c.done:
				return
			case <-time.After(2 * time.Millisecond):
			}
			if ready() {
				c.end(context.DeadlineExceeded)
				return
			}
		}
	}()
	return c, func() { c.end(context.Canceled) }
}

// testCtx is t's context carrying its environment, stop grace and hook probe.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx := env.With(t.Context(), testEnv(t))
	_, scan := testOrphanScans.Load(t.Name())
	ctx = withOrphanScan(ctx, scan)
	grace := testStopGrace
	if v, ok := testGraces.Load(t.Name()); ok {
		grace, _ = v.(time.Duration)
	}
	ctx = withStopGrace(ctx, grace)
	name := t.Name()
	var changes []func(*memProbes)
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '/' {
			v, _ := testProbes.Load(name[:i])
			more, _ := v.([]func(*memProbes))
			changes = append(changes, more...)
		}
	}
	if len(changes) > 0 {
		ctx = withMemProbes(ctx, func(p *memProbes) {
			for _, change := range changes {
				change(p)
			}
		})
	}
	if v, ok := testLockWaits.Load(name); ok {
		hook, _ := v.(func())
		ctx = withLockWaitHook(ctx, hook)
	}
	if v, ok := testStartDirs.Load(name); ok {
		dir, _ := v.(string)
		ctx = withStartDir(ctx, dir)
	}
	probe := func() bool { return false }
	if v, ok := testHooks.Load(t.Name()); ok {
		probe, _ = v.(func() bool)
	}
	if v, ok := testReady.Load(t.Name()); ok {
		ready, _ := v.(func() bool)
		ctx = withDeadlineSource(ctx, func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			return newEvidenceDeadline(parent, ready)
		})
	}
	return withPrePushHook(ctx, probe)
}

// pathWith makes PATH one directory holding only the named tools, so a
// convention gate for anything else the host has cannot join the run.
func pathWith(t *testing.T, tools ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range tools {
		path, err := testEnv(t).LookPath(tool)
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.IsNil(os.Symlink(path, filepath.Join(bin, tool))))
	}
	setenv(t, "PATH", bin)
}

// pathWithout drops every PATH directory that holds tool, and skips the test
// where the tools the gates need live beside it.
func pathWithout(t *testing.T, tool string) {
	t.Helper()
	var dirs []string
	for _, d := range filepath.SplitList(getenv(t, "PATH")) {
		if _, err := os.Stat(filepath.Join(d, tool)); err != nil {
			dirs = append(dirs, d)
		}
	}
	setenv(t, "PATH", strings.Join(dirs, string(os.PathListSeparator)))
	if _, err := testEnv(t).LookPath(tool); err == nil {
		t.Skip(tool + " shares a directory with tools the gates need")
	}
}

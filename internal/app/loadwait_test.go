package app

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

func TestOverloaded(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.IsFalse(overloaded(8, 8)))
	qt.Check(t, qt.IsTrue(overloaded(8.1, 8)))
	qt.Check(t, qt.IsFalse(overloaded(99, 0)))
}

func TestRunnableReadsTheTasksRunningNow(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(runnable("128.50 88.00 70.00 2/10298 704124\n", 128.5), 2.0))
	qt.Check(t, qt.Equals(runnable("128.50 88.00 70.00\n", 128.5), 128.5))
	qt.Check(t, qt.Equals(runnable("1 1 1 x/9 7\n", 1), 1.0))
}

func TestBusyShareCountsIOWaitAsIdle(t *testing.T) {
	t.Parallel()
	before := "cpu  100 0 100 700 100 0 0 0 50 0\ncpu0 1 1 1 1\n"
	qt.Check(t, qt.Equals(busyShare(before, "cpu  130 0 110 740 120 0 0 0 80 0\n"), 0.4))
	qt.Check(t, qt.Equals(busyShare(before, before), 0.0))
	qt.Check(t, qt.Equals(busyShare("", ""), 0.0))
}

func TestLoadWaiterWaitsOncePerRun(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	reads := 0
	w := &loadWaiter{
		stderr: &out, poll: time.Millisecond, bound: time.Minute,
		read: func() (float64, int) {
			reads++
			if reads <= 5 {
				return 120, 32
			}
			return 2, 32
		},
	}
	w.wait(testCtx(t))
	after := reads
	// A later gate sees high load again but must not wait or announce.
	w.read = func() (float64, int) { reads++; return 200, 32 }
	w.wait(testCtx(t))
	qt.Check(t, qt.Equals(reads, after))
	qt.Check(t, qt.Equals(strings.Count(out.String(), "gate: waited "), 1))
}

func TestLoadWaiterBoundIsPerRun(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	w := &loadWaiter{
		stderr: &out, poll: time.Millisecond, bound: 30 * time.Millisecond,
		read: func() (float64, int) { return 100, 4 },
	}
	start := time.Now()
	for range 5 {
		w.wait(testCtx(t))
	}
	qt.Check(t, qt.IsTrue(time.Since(start) < 2*time.Second))
	qt.Check(t, qt.Equals(strings.Count(out.String(), "gate: waited "), 1))
}

func TestLoadWaiterCeilingAndBound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, env        string
		configured, want float64
	}{
		{"default", "", 0, 16},
		{"config", "", 32, 32},
		{"env beats config", "50.5", 32, 50.5},
		{"junk env falls back to config", "junk", 32, 32},
		{"junk env falls back to default", "junk", 0, 16},
	} {
		setenv(t, loadMaxEnv, tc.env)
		qt.Check(t, qt.Equals(loadCeiling(testEnv(t), tc.configured, 32), tc.want), qt.Commentf(tc.name))
	}
	for _, tc := range []struct {
		name, env        string
		configured, want time.Duration
	}{
		{"default", "", 0, 2 * time.Minute},
		{"config", "", 30 * time.Minute, 30 * time.Minute},
		{"env beats config", "5m", 30 * time.Minute, 5 * time.Minute},
		{"junk env falls back to config", "soon", 30 * time.Minute, 30 * time.Minute},
		{"zero env falls back to default", "0s", 0, 2 * time.Minute},
	} {
		setenv(t, loadBoundEnv, tc.env)
		qt.Check(t, qt.Equals(loadBound(testEnv(t), tc.configured), tc.want), qt.Commentf(tc.name))
	}
	setenv(t, loadMaxEnv, "")
	setenv(t, loadBoundEnv, "")
	setenv(t, loadWaitOffEnv, "")
	configured := newLoadWaiter(options{env: testEnv(t), maxLoad: 32, maxLoadWait: 30 * time.Minute}, &bytes.Buffer{})
	qt.Check(t, qt.Equals(configured.bound, 30*time.Minute))
	qt.Check(t, qt.Equals(configured.max, 32.0))

	setenv(t, loadMaxEnv, "")
	var out bytes.Buffer
	reads := 0
	w := &loadWaiter{
		stderr: &out, poll: time.Millisecond, bound: time.Minute,
		read: func() (float64, int) { reads++; return 16, 32 },
	}
	w.wait(testCtx(t))
	qt.Check(t, qt.Equals(reads, 1), qt.Commentf("half of 32 cpus busy must not wait"))
}

// The line names the load that held the run and the ceiling, and says when
// the bound ran out and the run went ahead anyway.
func TestLoadWaiterLine(t *testing.T) {
	t.Parallel()
	setenv(t, loadMaxEnv, "")
	for _, tc := range []struct {
		name  string
		after float64
		want  string
	}{
		{"load dropped", 2, "for load (40.0 > 32)\n"},
		{"bound ran out", 40, "for load (40.0 > 32), running anyway\n"},
	} {
		var out bytes.Buffer
		reads := 0
		w := &loadWaiter{
			stderr: &out, poll: time.Millisecond, bound: 50 * time.Millisecond, max: 32,
			read: func() (float64, int) {
				reads++
				if reads <= 3 {
					return 40, 8
				}
				return tc.after, 8
			},
		}
		w.wait(testCtx(t))
		qt.Check(t, qt.IsTrue(strings.HasPrefix(out.String(), "gate: waiting for load (40.0 > 32, up to 50ms)\ngate: waited ")), qt.Commentf("%s: %q", tc.name, out.String()))
		qt.Check(t, qt.Equals(strings.Count(out.String(), "waiting"), 1), qt.Commentf(tc.name))
		qt.Check(t, qt.IsTrue(strings.HasSuffix(out.String(), tc.want)), qt.Commentf("%s: %q", tc.name, out.String()))
	}
}

func TestDefaultJobsFollowsLoad(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(defaultJobs(func() (float64, int) { return 1, 8 }), 0))
	qt.Check(t, qt.Equals(defaultJobs(func() (float64, int) { return 8, 8 }), 0))
	qt.Check(t, qt.Equals(defaultJobs(func() (float64, int) { return 9, 8 }), 4))
	qt.Check(t, qt.Equals(defaultJobs(func() (float64, int) { return 3, 1 }), 1))
}

func TestPoll1ReturnsHowLongItWaited(t *testing.T) {
	t.Parallel()
	reads := 0
	w := &loadWaiter{
		stderr: &bytes.Buffer{}, poll: 5 * time.Millisecond, bound: time.Minute,
		read: func() (float64, int) {
			reads++
			if reads <= 3 {
				return 120, 32
			}
			return 2, 32
		},
	}
	w.wait(testCtx(t))
	qt.Check(t, qt.IsTrue(w.waitedFor() >= 10*time.Millisecond))
	var nilWaiter *loadWaiter
	qt.Check(t, qt.Equals(nilWaiter.waitedFor(), time.Duration(0)))
}

// editOnWait is a stderr that edits the tree when gate reports its load wait
// over, which is before any gate has started.
type editOnWait struct {
	t      *testing.T
	root   string
	edited bool
}

func (w *editOnWait) Write(p []byte) (int, error) {
	if !w.edited && bytes.Contains(p, []byte("gate: waited ")) {
		w.edited = true
		testutil.Write(w.t, w.root, "edited.txt", "x")
	}
	return len(p), nil
}

// The gates run on the tree as the load wait left it, so that is the tree the
// record names.
func TestAnEditDuringTheLoadWaitIsPartOfThePass(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	setenv(t, loadWaitOffEnv, "")
	setenv(t, loadMaxEnv, "0.000001")
	setenv(t, loadBoundEnv, "1s")
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\ttrue\n")
	committedRepo(t, root)

	stderr := &editOnWait{t: t, root: root}
	code := Run(testCtx(t), "v0.0.0-test", []string{"-C", root}, io.Discard, stderr)
	qt.Assert(t, qt.Equals(code, Success))
	if !stderr.edited {
		t.Skip("no load average to wait on here")
	}

	_, errs, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", errs))
}

func TestWaitedNote(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(waitedNote(0), ""))
	qt.Check(t, qt.Equals(waitedNote(12*time.Second), " (waited 12s for load)"))
}

func TestDoubled(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(doubled(time.Minute), "2m"))
	qt.Check(t, qt.Equals(doubled(90*time.Second), "3m"))
	qt.Check(t, qt.Equals(doubled(25*time.Second), "50s"))
}

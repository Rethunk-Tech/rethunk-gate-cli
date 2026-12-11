package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
)

// The tracker's retained line is capped even when the line arrives in many
// writes, while the log (a sibling writer) is untouched by that cap.
func TestLineTrackerBoundsAPartialLineAcrossWrites(t *testing.T) {
	t.Parallel()
	tr := newLineTracker(2)
	chunk := strings.Repeat("x", 1000)
	for range 20 {
		n, err := tr.Write([]byte(chunk))
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.Equals(n, len(chunk)))
	}
	qt.Check(t, qt.Equals(tr.partial.Len(), maxTrackedLine))
	_, _ = tr.Write([]byte("\nnext\n"))
	qt.Check(t, qt.Equals(len(tr.tail()[0]), maxTrackedLine))
	qt.Check(t, qt.Equals(tr.tail()[1], "next"))
	_, _ = tr.Write([]byte("last\n"))
	qt.Check(t, qt.DeepEquals(tr.tail(), []string{"next", "last"}), qt.Commentf("oldest first once the tail is full"))
}

// Statuses that collide with gate's own codes are still just the command's.
func TestWrappedExitCodesCollidingWithGateCodesPassThrough(t *testing.T) {
	t.Parallel()
	for _, want := range []Code{TimedOut, NotFound, Fatal, InvalidUsage, Interrupted} {
		t.Run(fmt.Sprint(int(want)), func(t *testing.T) {
			t.Parallel()
			_, stderr, code := runGateTest(t, "--log", tempLog(t), "sh", "-c", fmt.Sprintf("exit %d", int(want)))
			qt.Check(t, qt.Equals(code, want))
			qt.Check(t, qt.StringContains(stderr, fmt.Sprintf("exit %d", int(want))))
			for _, label := range []string{"timed out", "not found", "interrupted", "cannot execute"} {
				qt.Check(t, qt.Not(qt.StringContains(stderr, label)), qt.Commentf("stderr = %q", stderr))
			}
		})
	}
}

// `gate -- WORD` runs a program of that name, with its arguments and status.
func TestReservedWordEscapesRunThePathProgram(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	setenv(t, "PATH", dir+string(os.PathListSeparator)+getenv(t, "PATH"))
	words := []string{"doctor", "run", "fix", "record", "limits", "quick", "completion", "man", "actions-allowed", "isolate-env"}
	for i, word := range words {
		script := fmt.Sprintf("#!/bin/sh\necho \"fixture-%s $*\"\nexit %d\n", word, 40+i)
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, word), []byte(script), 0o700))) //nolint:gosec // executable fixture
	}
	for i, word := range words {
		log := tempLog(t)
		_, stderr, code := runGateTest(t, "--log", log, "--", word, "a", "--json")
		qt.Check(t, qt.Equals(code, Code(40+i)), qt.Commentf("%s: stderr = %q", word, stderr))
		out, _ := splitLog(t, log)
		qt.Check(t, qt.Equals(out, fmt.Sprintf("fixture-%s a --json\n", word)))
	}
}

// A 137 exit with a new oom_kill in the cgroup is reported as the memory cap.
func TestRunOneMarksAMemoryCapKill(t *testing.T) {
	root := t.TempDir()
	events := filepath.Join(root, "memory.events")
	qt.Assert(t, qt.IsNil(os.WriteFile(events, []byte("oom_kill 0\n"), 0o600)))
	proc := filepath.Join(t.TempDir(), "cgroup")
	qt.Assert(t, qt.IsNil(os.WriteFile(proc, []byte("0::/\n"), 0o600)))
	origProc, origFS, origLimit := procSelfCgroup, cgroupFS, cgroupLimit
	t.Cleanup(func() { procSelfCgroup, cgroupFS, cgroupLimit = origProc, origFS, origLimit })
	procSelfCgroup, cgroupFS = proc, root
	cgroupLimit = func() (uint64, bool) { return 0, false }

	log := tempLog(t)
	script := fmt.Sprintf("echo 'oom_kill 1' > %q; exit 137", events)
	_, stderr, code := runGateTest(t, "--mem", "1G", "--log", log, "sh", "-c", script)
	qt.Check(t, qt.Equals(code, Code(137)))
	qt.Check(t, qt.StringContains(stderr, "killed: memory cap 1G"))
	_, trailer := splitLog(t, log)
	qt.Check(t, qt.StringContains(trailer, "killed: memory cap 1G"))
}

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// A real failure that lands while the user is interrupting must still exit
// 130: fail-fast owns only the cancel it caused itself.
func TestUserInterruptBeatsAFailFastFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	started := filepath.Join(root, "slow-started")
	failed := filepath.Join(root, "fast-failed")
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	// slow outlives fail-fast's SIGINT, which is the window the user's Ctrl-C lands in.
	testutil.Write(t, root, ".gate.toml", "[gates.fast]\nrun = 'while [ ! -f "+started+" ]; do sleep 0.01; done; touch "+failed+"; exit 7'\n\n"+
		"[gates.slow]\nrun = 'trap \"sleep 0.15; exit 0\" INT; touch "+started+"; while :; do sleep 0.01; done'\n")

	cancel, done, _, errBuf := startRun(t, "-C", root, "--timeout", "0", "--fail-fast")
	waitFor(t, failed)
	time.Sleep(20 * time.Millisecond)
	cancel()

	code := <-done
	qt.Check(t, qt.Equals(code, Interrupted), qt.Commentf("stderr = %q", errBuf.String()))
}

// Fail-fast cancels slow first; the user's stop then makes the recorded status
// an interrupt, not a cancellation.
func TestUserStopRecordsInterruptedNotCancelled(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	started := filepath.Join(root, "slow-started")
	failed := filepath.Join(root, "fast-failed")
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.fast]\nrun = 'while [ ! -f "+started+" ]; do sleep 0.01; done; touch "+failed+"; exit 7'\n\n"+
		"[gates.slow]\nrun = 'trap \"sleep 0.15; exit 0\" INT; touch "+started+"; while :; do sleep 0.01; done'\n")
	committedRepo(t, root)

	cancel, done, ndjson, errBuf := startRun(t, "-C", root, "--timeout", "0", "--fail-fast", "--ndjson")
	waitFor(t, failed)
	time.Sleep(20 * time.Millisecond)
	cancel()
	qt.Assert(t, qt.Equals(<-done, Interrupted), qt.Commentf("stderr = %q", errBuf.String()))

	for _, g := range readRecord(t, root).Gates {
		if g.Name == "slow" {
			qt.Check(t, qt.Equals(g.Status, "interrupted"))
		}
	}
	qt.Check(t, qt.Equals(ndjsonStatus(t, ndjson.String(), "slow"), "interrupted"))
}

func ndjsonStatus(t *testing.T, stream, name string) string {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(stream), "\n") {
		var r struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(line), &r)), qt.Commentf("line = %q", line))
		if r.Name == name {
			return r.Status
		}
	}
	t.Fatalf("no ndjson line for %s in %q", name, stream)
	return ""
}

// Fail-fast interrupts the others for a command's own non-allowed failure.
// A skip, an interrupt, a gate that never started, and an allowed failure
// are not that: treating them as a trigger would cancel a run that still
// has no verdict of its own, or one the project asked to keep going.
func TestFailFastTriggerIsACommandsOwnNonAllowedFailure(t *testing.T) {
	t.Parallel()
	failed := gateResult{started: true, code: Code(1)}
	allowedFail := gateResult{started: true, code: Code(1), spec: gateSpec{allowFailure: true}}
	timedOut := gateResult{started: true, timedOut: true, code: TimedOut}
	allowedTimeout := gateResult{started: true, timedOut: true, code: TimedOut, spec: gateSpec{allowFailure: true}}
	notFound := gateResult{started: true, notFound: true, spec: gateSpec{allowFailure: true}}

	qt.Check(t, qt.IsFalse(failFastTrigger(nil)))
	qt.Check(t, qt.IsFalse(failFastTrigger([]gateResult{{}, {skipped: true}, {started: true, interrupted: true}, {started: true}})))
	qt.Check(t, qt.IsTrue(failFastTrigger([]gateResult{failed})))
	qt.Check(t, qt.IsFalse(failFastTrigger([]gateResult{allowedFail, allowedTimeout})))
	qt.Check(t, qt.IsTrue(failFastTrigger([]gateResult{allowedFail, timedOut})))
	qt.Check(t, qt.IsFalse(failFastTrigger([]gateResult{notFound})))

	qt.Check(t, qt.IsFalse(gateResult{spec: gateSpec{allowFailure: true}, skipped: true}.excused()))
	qt.Check(t, qt.IsFalse(gateResult{spec: gateSpec{allowFailure: true}, started: true, interrupted: true}.excused()))
	qt.Check(t, qt.IsFalse(gateResult{spec: gateSpec{allowFailure: true}}.excused()))
	qt.Check(t, qt.IsTrue(allowedFail.excused()))
	qt.Check(t, qt.IsFalse(gateResult{started: true, spec: gateSpec{allowFailure: true}}.excused()))
}

// An interrupt that lands while no gate is running leaves the rest skipped
// with nothing marked interrupted; the run is still not a pass.
func TestInterruptBetweenGatesIsNotAPass(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.g0]\nrun = 'touch "+marker+"'\n")

	ctx, cancel := context.WithCancel(testCtx(t))
	cancel()
	var out, errBuf bytes.Buffer
	code := Run(ctx, "v0.0.0-test", []string{"-C", root}, &out, &errBuf)
	qt.Check(t, qt.IsFalse(exists(marker)))
	qt.Check(t, qt.Equals(code, Interrupted), qt.Commentf("stderr = %q", errBuf.String()))
}

// A gate that failed in the last record and fails again cancels the rest;
// one that passed last time failing does not.
func TestFailedAgainCancelsTheRest(t *testing.T) {
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	for _, failedBefore := range []bool{true, false} {
		root := t.TempDir()
		testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
		// a: red when MODE2 exists (and, for the failed-before case, on the first run).
		// b: on the second run, waits for a's failure then finishes in the control, or blocks forever.
		first := "0"
		if failedBefore {
			first = "1"
		}
		testutil.Write(t, root, ".gate.toml", "[gates.a]\nrun = 'if [ -f MODE2 ]; then touch a-failed; exit 1; fi; exit "+first+"'\n\n"+
			"[gates.b]\nrun = 'if [ -f MODE2 ]; then while [ ! -f a-failed ]; do sleep 0.01; done; "+
			"if [ -f BLOCK ]; then while :; do sleep 0.01; done; fi; touch b-done; fi'\n")
		committedRepo(t, root)
		_, _, first1 := runGateTest(t, "-C", root, "--timeout", "0")
		qt.Assert(t, qt.Equals(first1 != Success, failedBefore))
		testutil.Write(t, root, "MODE2", "")
		if failedBefore {
			testutil.Write(t, root, "BLOCK", "")
		}
		_, errOut, code := runGateTest(t, "-C", root, "--timeout", "0", "--force")
		qt.Check(t, qt.Not(qt.Equals(code, Success)))
		if failedBefore {
			qt.Check(t, qt.StringContains(errOut, "gate: a failed again; cancelled the rest"))
			qt.Check(t, qt.StringContains(errOut, "cancelled  b"))
		} else {
			qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "b-done"))), qt.Commentf("stderr = %q", errOut))
			qt.Check(t, qt.Not(qt.StringContains(errOut, "failed again")))
		}
	}
}

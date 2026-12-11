//go:build unix

package app

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// A runner that cleans up on SIGINT -- Playwright stopping the webServer it
// put in a group of its own -- only gets to if the first signal is not
// SIGKILL.
func TestATimedOutGateRunsItsInterruptHandler(t *testing.T) {
	t.Parallel()
	// The handler forks, and a loaded host can hold that past a short grace:
	// the SIGKILL then lands first and the test reads it as no handler. Gate
	// returns as soon as the group is gone, so a long grace costs nothing.
	setStopGrace(t, time.Minute)
	dir := t.TempDir()
	marker := filepath.Join(dir, "handled")
	trapped := filepath.Join(dir, "trapped")
	// The sleep is in the foreground: sh starts a background job with SIGINT
	// ignored, and one would hold the log pipe open for the whole grace.
	script := "trap 'touch " + marker + "; exit 0' INT; touch " + trapped + "; sleep 10"

	// The limit passes once sh has its trap: a SIGINT that lands first kills
	// sh before it has a handler.
	expireDeadlineWhen(t, func() bool { return exists(trapped) })
	_, _, code := runGateTest(t, "--timeout", "1m", "--log", tempLog(t), "sh", "-c", script)

	qt.Assert(t, qt.Equals(code, TimedOut))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("the SIGINT handler never ran before gate returned"))
}

// SIGINT is a request. Anything in the group that ignores it is SIGKILLed
// once the grace runs out, or the timeout bounds nothing.
func TestAGateIgnoringSigintIsKilledAfterTheGrace(t *testing.T) {
	t.Parallel()
	const stopGrace = 80 * time.Millisecond
	setStopGrace(t, stopGrace)
	pidFile := filepath.Join(t.TempDir(), "pid")
	// sh starts the background sleep with SIGINT ignored, so both the shell
	// and a worker it started refuse it.
	script := "trap '' INT; sleep 30 & echo $! > " + pidFile + "; wait"

	began := time.Now()
	_, _, code := runGateTest(t, "--timeout", "50ms", "--log", tempLog(t), "sh", "-c", script)
	elapsed := time.Since(began)

	qt.Assert(t, qt.Equals(code, TimedOut))
	qt.Check(t, qt.IsTrue(elapsed >= stopGrace), qt.Commentf("killed before the grace ran out: %s", elapsed))
	qt.Check(t, qt.IsTrue(elapsed < stopGrace+3*time.Second), qt.Commentf("the grace did not bound the stop: %s", elapsed))

	data, err := os.ReadFile(filepath.Clean(pidFile))
	qt.Assert(t, qt.IsNil(err), qt.Commentf("the worker never started, so nothing here is proven"))
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	qt.Assert(t, qt.IsNil(err))
	// The orphaned worker is reaped by init, not by gate, so give that a moment.
	deadline := time.Now().Add(2 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			t.Fatalf("worker %d ignored SIGINT and survived the grace", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An install is a gate in every way that matters: bounded, and stopped as a
// group. It has no log of its own, so without a deadline a postinstall that
// never returns leaves gate waiting with nothing to read afterwards; and a
// stop that reaches only the package manager leaves the postinstall child
// running, holding whatever port or lock it took.
func TestAnInstallIsBoundedAndItsWholeGroupStopped(t *testing.T) {
	t.Parallel()
	const stopGrace = 50 * time.Millisecond
	setStopGrace(t, stopGrace)

	pidFile := filepath.Join(t.TempDir(), "pid")
	// The child ignores SIGINT, so only the SIGKILL at the end of the grace
	// can end it -- which is what proves the group was signalled at all.
	installScript(t, "trap '' INT; sleep 30 & echo $! > "+pidFile+"; wait")
	setenv(t, "TMPDIR", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")

	began := time.Now()
	_, stderr, code := runGateTest(t, "-C", root, "--timeout", "50ms")
	elapsed := time.Since(began)

	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "killed on timeout"))
	qt.Check(t, qt.IsTrue(elapsed < stopGrace+5*time.Second), qt.Commentf("the install was not bounded: %s", elapsed))

	data, err := os.ReadFile(filepath.Clean(pidFile))
	qt.Assert(t, qt.IsNil(err), qt.Commentf("the postinstall child never started, so nothing here is proven"))
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	qt.Assert(t, qt.IsNil(err))
	deadline := time.Now().Add(3 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			t.Fatalf("child %d outlived the install stop", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// installScript puts a `bun` first on PATH that runs body instead of
// installing, so a test can drive the install path without a package manager.
func installScript(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" + body + "\n"
	testutil.WriteScript(t, bin, "bun", script)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
}

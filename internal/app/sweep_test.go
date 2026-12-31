//go:build unix

package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// deadPID is a pid no process holds, so a test can make a directory whose
// owner is gone. Probed above the pid counter rather than by reaping a child:
// a reaped pid can be handed straight back to a process another test started.
func deadPID(t *testing.T) int {
	t.Helper()
	for pid := 1 << 22; pid > 1<<20; pid /= 2 {
		if !pidAlive(pid) {
			return pid
		}
	}
	t.Skip("no free pid to stand for a dead run")
	return 0
}

// aged backdates a directory so the sweep's age rule sees it as old.
func aged(t *testing.T, path string, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age)
	qt.Assert(t, qt.IsNil(os.Chtimes(path, old, old)))
}

// Every gate in a run shares one temp directory this run owns, and that
// directory is gone when the run ends: a killed step's go-build tree and
// fixture directories go with it instead of accumulating in /var/tmp.
func TestRunGivesChildrenAPrivateTempDirAndRemovesIt(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	setenv(t, "GATE_TMPDIR", base)
	setenv(t, "TMPDIR", t.TempDir())
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "--log", log, "sh", "-c", `echo "$TMPDIR"; echo "$GOTMPDIR"`)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	output, _ := splitLog(t, log)
	dirs := strings.Fields(output)
	qt.Assert(t, qt.HasLen(dirs, 2), qt.Commentf("log = %q", output))
	qt.Check(t, qt.Equals(dirs[0], dirs[1]), qt.Commentf("TMPDIR and GOTMPDIR differ: %q", dirs))
	dir := dirs[0]
	qt.Check(t, qt.Equals(filepath.Dir(dir), base), qt.Commentf("temp dir %q is not under %q", dir, base))
	qt.Check(t, qt.IsTrue(strings.HasPrefix(filepath.Base(dir), runTempPrefix)),
		qt.Commentf("temp dir %q does not carry %q", dir, runTempPrefix))
	// a ':' reads as a transport prefix to skopeo, brackets as a glob class
	qt.Check(t, qt.IsFalse(strings.ContainsAny(filepath.Base(dir), ":[]")), qt.Commentf("temp dir %q", dir))
	qt.Check(t, qt.IsFalse(exists(dir)), qt.Commentf("the run left its temp dir behind: %q", dir))
}

func TestInstallTempDirRemovedOnFailure(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := t.TempDir()
	bin := t.TempDir()
	output := filepath.Join(t.TempDir(), "install-temp")
	setenv(t, "GATE_TMPDIR", base)
	setenv(t, "TMPDIR", t.TempDir())
	setenv(t, "PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	setenv(t, "INSTALL_TEMP_OUTPUT", output)
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(root, "bun.lock"), nil, 0o600)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(root, "Makefile"), []byte("test:\n\ttrue\n"), 0o600)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(bin, "bun"), []byte("#!/bin/sh\nprintf '%s\\n%s\\n' \"$TMPDIR\" \"$GOTMPDIR\" > \"$INSTALL_TEMP_OUTPUT\"\nmkdir \"$TMPDIR/fixture\"\nexit 7\n"), 0o700)))

	_, stderr, code := runGateTest(t, "-C", root, "--trust")
	qt.Assert(t, qt.Equals(code, Code(7)), qt.Commentf("stderr = %q", stderr))
	data, err := os.ReadFile(output)
	qt.Assert(t, qt.IsNil(err))
	dirs := strings.Fields(string(data))
	qt.Assert(t, qt.HasLen(dirs, 2))
	qt.Check(t, qt.Equals(dirs[0], dirs[1]))
	qt.Check(t, qt.Equals(filepath.Dir(dirs[0]), base))
	qt.Check(t, qt.IsTrue(strings.HasPrefix(filepath.Base(dirs[0]), tempSlotPrefix)))
	qt.Check(t, qt.IsFalse(exists(dirs[0])))
}

// A step killed by its own timeout cannot remove what it was writing, so the
// run removes it: the litter this whole layout exists to collect is exactly
// what a killed or timed-out step leaves behind.
func TestATimedOutStepsTempDirIsRemovedToo(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	setenv(t, "GATE_TMPDIR", base)
	setenv(t, "TMPDIR", t.TempDir())
	log := tempLog(t)

	// The child reports its own temp dir, then writes into it and hangs so
	// the limit kills it mid-write.
	_, stderr, code := runGateTest(t, "--log", log, "--timeout", "150ms",
		"sh", "-c", `echo "$TMPDIR"; mkdir -p "$TMPDIR/left-behind"; sleep 10`)
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("stderr = %q", stderr))

	output, _ := splitLog(t, log)
	dir := strings.TrimSpace(output)
	qt.Assert(t, qt.Not(qt.Equals(dir, "")), qt.Commentf("log = %q", output))
	qt.Check(t, qt.IsFalse(exists(dir)), qt.Commentf("the timed-out step's temp dir survived: %q", dir))
	checkEmptyDir(t, base)
}

// The same when gate itself is signalled, which is the other way a run ends
// early with a child that never finished.
func TestAnInterruptedRunsTempDirIsRemoved(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	setenv(t, "GATE_TMPDIR", base)
	setenv(t, "TMPDIR", t.TempDir())
	log := tempLog(t)
	started := filepath.Join(t.TempDir(), "started")

	ctx, cancel := context.WithCancel(testCtx(t))
	done := make(chan Code, 1)
	go func() {
		var out, errBuf bytes.Buffer
		done <- Run(ctx, "v0.0.0-test", []string{
			"--timeout", "0", "--log", log,
			// Renamed into place, so the file never exists still empty.
			"sh", "-c", "echo \"$TMPDIR\" > " + started + ".new && mv " + started + ".new " + started + "; sleep 10",
		}, &out, &errBuf)
	}()

	waitFor(t, started)
	body, err := os.ReadFile(filepath.Clean(started))
	qt.Assert(t, qt.IsNil(err))
	dir := strings.TrimSpace(string(body))
	cancel()

	qt.Assert(t, qt.Equals(<-done, Interrupted))
	qt.Check(t, qt.IsFalse(exists(filepath.Clean(dir))),
		qt.Commentf("an interrupted run left %q behind", dir))
}

// A run killed outright can never remove its own directory, so the next run
// does -- but only when the pid in the name is gone. A live pid's directory is
// a run in flight, whatever its age says.
func TestSweepRemovesADeadRunsTempDirAndKeepsALiveOne(t *testing.T) {
	base := t.TempDir()
	dead := filepath.Join(base, runTempPrefix+strconv.FormatInt(int64(deadPID(t)), 36)+"-123")
	live := filepath.Join(base, runTempPrefix+strconv.FormatInt(int64(os.Getpid()), 36)+"-124")
	// A dead pid's directory inside the hour is left alone: another core's
	// sweep may be looking at a pid that has not been reaped yet.
	recent := filepath.Join(base, runTempPrefix+strconv.FormatInt(int64(deadPID(t)), 36)+"-125")
	staleBuild := filepath.Join(base, goBuildPrefix+"12345")
	freshBuild := filepath.Join(base, goBuildPrefix+"67890")
	for _, dir := range []string{dead, live, recent, staleBuild, freshBuild} {
		qt.Assert(t, qt.IsNil(os.Mkdir(dir, 0o700)))
	}
	aged(t, dead, orphanRunAge+time.Minute)
	aged(t, live, orphanRunAge+time.Minute)
	aged(t, staleBuild, orphanBuildAge+time.Minute)

	runs, builds := sweepTemp(base)
	qt.Check(t, qt.Equals(runs, 1), qt.Commentf("the dead run's directory survived"))
	qt.Check(t, qt.Equals(builds, 1), qt.Commentf("the stale go-build directory survived"))
	qt.Check(t, qt.IsFalse(exists(dead)))
	qt.Check(t, qt.IsTrue(exists(live)), qt.Commentf("a live run's temp dir was removed"))
	qt.Check(t, qt.IsTrue(exists(recent)), qt.Commentf("a directory inside the hour was removed"))
	qt.Check(t, qt.IsFalse(exists(staleBuild)))
	qt.Check(t, qt.IsTrue(exists(freshBuild)), qt.Commentf("a go-build dir inside the day was removed"))
}

func TestSweepRespectsPIDNamespaces(t *testing.T) {
	ns := namespaceTag()
	if ns == "unknown" {
		t.Skip("pid namespace unavailable")
	}
	other := "0"
	if other == ns {
		other = "1"
	}
	for _, prefix := range []string{runTempPrefix, isolatedHomePrefix} {
		t.Run(prefix, func(t *testing.T) {
			base := t.TempDir()
			pid := strconv.FormatInt(int64(deadPID(t)), 36)
			ours := filepath.Join(base, prefix+pid+"-"+ns+"-1")
			foreign := filepath.Join(base, prefix+pid+"-"+other+"-2")
			unknown := filepath.Join(base, prefix+pid+"-unknown-3")
			for _, dir := range []string{ours, foreign, unknown} {
				qt.Assert(t, qt.IsNil(os.Mkdir(dir, 0o700)))
				aged(t, dir, orphanRunAge+time.Minute)
			}
			if prefix == runTempPrefix {
				sweepTemp(base)
			} else {
				sweepHomes(base)
			}
			qt.Check(t, qt.IsFalse(exists(ours)))
			qt.Check(t, qt.IsTrue(exists(foreign)))
			qt.Check(t, qt.IsTrue(exists(unknown)))
		})
	}
}

// A sweep that removed nothing says nothing: the line was on every run, and
// 491 of those in a log are noise.
func TestSweepReportsItsCounts(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	setenv(t, "GATE_TMPDIR", base)
	setenv(t, "TMPDIR", t.TempDir())
	setenv(t, "XDG_CACHE_HOME", t.TempDir())

	var out strings.Builder
	reportSweep(testEnv(t), &out, false)
	qt.Check(t, qt.Equals(out.String(), ""))

	stale := filepath.Join(base, "go-build123")
	qt.Assert(t, qt.IsNil(os.Mkdir(stale, 0o750)))
	old := time.Now().Add(-48 * time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(stale, old, old)))
	reportSweep(testEnv(t), &out, false)
	qt.Check(t, qt.StringContains(out.String(), "1 go-build dir(s)"), qt.Commentf("line = %q", out.String()))
	qt.Check(t, qt.StringContains(out.String(), "1 days"), qt.Commentf("line = %q", out.String()))

	// --quiet's contract is that a passing run prints nothing at all, even
	// when the sweep removed something.
	out.Reset()
	qt.Assert(t, qt.IsNil(os.Mkdir(stale, 0o750)))
	aged(t, stale, 48*time.Hour)
	reportSweep(testEnv(t), &out, true)
	qt.Check(t, qt.Equals(out.String(), ""))
	_, err := os.Stat(stale)
	qt.Check(t, qt.IsTrue(os.IsNotExist(err)), qt.Commentf("--quiet kept the sweep from removing"))
}

// The log and lock walk and the result prune are paced: the first sweep does
// both and stamps them, and a sweep inside the interval walks nothing.
func TestSweepPrunesResultsAndLocksOnceThenPaces(t *testing.T) {
	t.Parallel()
	setenv(t, "GATE_TMPDIR", t.TempDir())
	setenv(t, "TMPDIR", t.TempDir())
	setenv(t, "XDG_CACHE_HOME", t.TempDir())
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	qt.Assert(t, qt.IsNil(os.MkdirAll(logDir(testEnv(t)), 0o750)))
	state, err := stored.StateDir(testEnv(t))
	qt.Assert(t, qt.IsNil(err))
	results := filepath.Join(state, "gate", "results")
	qt.Assert(t, qt.IsNil(os.MkdirAll(results, 0o750)))
	locks, err := lockDir(testEnv(t))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.MkdirAll(locks, 0o750)))
	record := filepath.Join(results, "gone.json")
	lock := filepath.Join(locks, "idle.lock")
	seed := func() {
		qt.Assert(t, qt.IsNil(os.WriteFile(record, []byte(`{"root":"/nonexistent/gate-sweep-test"}`), 0o600)))
		aged(t, record, 2*resultMaxAge)
		qt.Assert(t, qt.IsNil(os.WriteFile(lock, nil, 0o600)))
		aged(t, lock, 2*pruneAge)
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	seed()
	_, _, _, _, removedLocks := sweepOrphans(testEnv(t)) //nolint:dogsled // only the lock count is under test
	qt.Check(t, qt.Equals(removedLocks, 1))
	qt.Check(t, qt.IsFalse(exists(record)), qt.Commentf("the sweep left an old record of a gone root"))
	qt.Check(t, qt.IsFalse(exists(lock)))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(logDir(testEnv(t)), ".pruned"))))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(logDir(testEnv(t)), ".pruned-results"))))

	seed()
	_, _, _, _, removedLocks = sweepOrphans(testEnv(t)) //nolint:dogsled // only the lock count is under test
	qt.Check(t, qt.Equals(removedLocks, 0))
	qt.Check(t, qt.IsTrue(exists(record)), qt.Commentf("the results prune ran again inside its interval"))
	qt.Check(t, qt.IsTrue(exists(lock)), qt.Commentf("the lock walk ran again inside its interval"))
}

// A killed run never removes its throwaway HOME, so the sweep does, once it
// is older than an hour.
func TestSweepRemovesStaleIsolatedHomes(t *testing.T) {
	base := t.TempDir()
	stale := filepath.Join(base, isolatedHomePrefix+strconv.FormatInt(int64(deadPID(t)), 36)+"-1")
	fresh := filepath.Join(base, isolatedHomePrefix+strconv.FormatInt(int64(deadPID(t)), 36)+"-2")
	other := filepath.Join(base, "keep")
	for _, dir := range []string{stale, fresh, other} {
		qt.Assert(t, qt.IsNil(os.Mkdir(dir, 0o700)))
	}
	aged(t, stale, orphanRunAge+time.Minute)
	aged(t, other, orphanRunAge+time.Minute)

	qt.Check(t, qt.Equals(sweepHomes(base), 1))
	qt.Check(t, qt.IsFalse(exists(stale)))
	qt.Check(t, qt.IsTrue(exists(fresh)))
	qt.Check(t, qt.IsTrue(exists(other)))
}

// A home named for a live pid belongs to a run still going, however old.
func TestSweepKeepsOldHomeOfLivePid(t *testing.T) {
	base := t.TempDir()
	live := filepath.Join(base, isolatedHomePrefix+strconv.FormatInt(int64(os.Getpid()), 36)+"-7")
	qt.Assert(t, qt.IsNil(os.Mkdir(live, 0o700)))
	aged(t, live, 2*orphanRunAge)

	qt.Check(t, qt.Equals(sweepHomes(base), 0))
	qt.Check(t, qt.IsTrue(exists(live)))
}

// The module cache is written read-only, and RemoveAll cannot empty a
// directory without u+w, so a plain removal left every such home behind.
func TestSweepAndRunEndRemoveReadOnlyTrees(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, isolatedHomePrefix+strconv.FormatInt(int64(deadPID(t)), 36)+"-1")
	mod := filepath.Join(home, "go", "pkg", "mod", "x@v1")
	qt.Assert(t, qt.IsNil(os.MkdirAll(mod, 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(mod, "f"), nil, 0o600)))
	qt.Assert(t, qt.IsNil(os.Chmod(mod, 0o400)))
	aged(t, home, orphanRunAge+time.Minute)
	qt.Check(t, qt.Equals(sweepHomes(base), 1))
	qt.Check(t, qt.IsFalse(exists(home)))

	setenv(t, "GATE_TMPDIR", base)
	setenv(t, "TMPDIR", t.TempDir())
	_, stderr, code := runGateTest(t, "--log", tempLog(t), "sh", "-c", `mkdir -p "$TMPDIR/ro" && touch "$TMPDIR/ro/f" && chmod 555 "$TMPDIR/ro"`)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	checkEmptyDir(t, base)
}

// Only the names the Go tool makes (go-build and digits) are its work dirs; a
// directory that merely starts with go-build is someone else's.
func TestSweepKeepsGoBuildNamedDirsThatAreNotGoWorkDirs(t *testing.T) {
	base := t.TempDir()
	notes := filepath.Join(base, "go-build-notes")
	work := filepath.Join(base, goBuildPrefix+"123")
	for _, dir := range []string{notes, work} {
		qt.Assert(t, qt.IsNil(os.Mkdir(dir, 0o700)))
		aged(t, dir, orphanBuildAge+time.Minute)
	}
	_, builds := sweepTemp(base)
	qt.Check(t, qt.Equals(builds, 1))
	qt.Check(t, qt.IsTrue(exists(notes)))
	qt.Check(t, qt.IsFalse(exists(work)))
}

// A go-build dir of a build in flight (under a day) and a gr- dir with no
// readable pid are both left alone, however far past an hour the latter is.
func TestSweepKeepsRecentGoBuildAndPidlessRunDirs(t *testing.T) {
	base := t.TempDir()
	recentBuild := filepath.Join(base, goBuildPrefix+"42")
	pidless := filepath.Join(base, runTempPrefix+"notapid-x")
	// A dead pid followed by a word is somebody's directory, not gate's.
	named := filepath.Join(base, runTempPrefix+strconv.FormatInt(int64(deadPID(t)), 36)+"-backup")
	for _, dir := range []string{recentBuild, pidless, named} {
		qt.Assert(t, qt.IsNil(os.Mkdir(dir, 0o700)))
	}
	aged(t, recentBuild, 2*time.Hour)
	aged(t, pidless, orphanRunAge+time.Minute)
	aged(t, named, orphanRunAge+time.Minute)
	runs, builds := sweepTemp(base)
	qt.Check(t, qt.Equals(runs+builds, 0))
	qt.Check(t, qt.IsTrue(exists(recentBuild)))
	qt.Check(t, qt.IsTrue(exists(pidless)))
	qt.Check(t, qt.IsTrue(exists(named)))
}

// A run's temp dir is deleted by a child that outlives it, so this waits.
func checkEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	for deadline := time.Now().Add(10 * time.Second); err == nil && len(entries) > 0 && time.Now().Before(deadline); entries, err = os.ReadDir(dir) {
		time.Sleep(10 * time.Millisecond)
	}
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.HasLen(entries, 0), qt.Commentf("left in %s: %v", dir, entries))
}

// The dead-run /proc pass runs once per orphanScanEvery, so a bare run's own
// start does not pay it every time; an aged stamp makes it due again.
func TestOrphanScanIsPacedByAStamp(t *testing.T) {
	t.Parallel()
	setenv(t, "TMPDIR", t.TempDir())
	e := testEnv(t)

	qt.Check(t, qt.IsTrue(orphanScanDue(e)))
	qt.Check(t, qt.IsFalse(orphanScanDue(e)))
	aged(t, filepath.Join(logDir(e), ".pruned-orphans"), 2*orphanScanEvery)
	qt.Check(t, qt.IsTrue(orphanScanDue(e)))
}

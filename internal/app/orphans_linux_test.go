//go:build linux

package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// A child that called setsid left the gate's process group, so only its
// environment ties it to the run. It must not outlive a passing gate.
func TestGateKillsASetsidChildItLeftBehind(t *testing.T) {
	setOrphanScan(t)
	root := t.TempDir()
	pidFile := filepath.Join(root, "pid")
	script := "setsid sleep 300 >/dev/null 2>&1 & echo $! > " + pidFile
	runPassed(t, root, "--", "sh", "-c", script)

	raw, err := os.ReadFile(filepath.Clean(pidFile))
	qt.Assert(t, qt.IsNil(err))
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	qt.Assert(t, qt.IsNil(err))
	// A killed process is a zombie until its new parent reaps it.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("setsid child %d is still running after the gate passed", pid)
	_ = os.Remove(pidFile)
}

// An install is stopped as a gate is, so what it detached goes with it too.
func TestInstallKillsASetsidChildItLeftBehind(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	// bun is also what runs a canon gate on a host that has one; only the
	// install leaves the child, so the pid file names the install's.
	installScript(t, "[ \"$1\" = install ] || exit 0; setsid sleep 300 >/dev/null 2>&1 & echo $! > "+pidFile)
	root := t.TempDir()
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	runPassed(t, root)

	gone := exited(pidFile)
	for deadline := time.Now().Add(5 * time.Second); !gone() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	qt.Check(t, qt.IsTrue(gone()), qt.Commentf("the install's setsid child is still running after the run"))
}

// A browser overwrites its environment and leaves the process group, so its
// profile argument is what ties it to the run, pass or fail. The bare temp
// path in another process's arguments does not.
func TestGateKillsABrowserWithItsProfileInTheRunsTempDir(t *testing.T) {
	setOrphanScan(t)
	root := t.TempDir()
	browser, editor := filepath.Join(root, "browser"), filepath.Join(root, "editor")
	// Chromium's own rewritten form: the whole command line in one string.
	rewritten, fifo := filepath.Join(root, "rewritten"), filepath.Join(root, "fifo")
	qt.Assert(t, qt.IsNil(syscall.Mkfifo(fifo, 0o600)))
	// env -i and setsid, as argv0 the argument under test; the script waits
	// for the exec so the run cannot end before the argument is there.
	start := func(arg, pidFile string) string {
		return `env -i setsid bash -c 'exec -a "$1" sleep 300' _ "` + arg + `" >/dev/null 2>&1 & echo $! > ` + pidFile +
			`; until [ "$(cat /proc/$!/comm)" = sleep ]; do sleep 0.01; done; `
	}
	// cat with no arguments, held open by a fifo, keeps a one-string cmdline.
	script := start("--user-data-dir=$TMPDIR/profile", browser) +
		`env -i setsid bash -c 'exec -a "$1" cat' _ "chrome --headless --user-data-dir=$TMPDIR/p2 about:blank" <>"` + fifo +
		`" >/dev/null 2>&1 & echo $! > ` + rewritten + `; until [ "$(cat /proc/$!/comm)" = cat ]; do sleep 0.01; done; ` +
		start("$TMPDIR/notes", editor) + "exit 3"
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Clean(editor))
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	_, stderr, code := runGateTest(t, "-C", root, "--", "sh", "-c", script)
	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))

	for _, pidFile := range []string{browser, rewritten} {
		gone := exited(pidFile)
		for deadline := time.Now().Add(5 * time.Second); !gone() && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		qt.Check(t, qt.IsTrue(gone()), qt.Commentf("the stand-in browser is still running: %s", pidFile))
	}
	qt.Check(t, qt.IsFalse(exited(editor)()), qt.Commentf("a process naming only a temp path was killed"))
}

// A process that started before the gate's command cannot be its descendant,
// even when its environment carries the run's entry.
func TestKillOrphansSkipsProcessesOlderThanTheCommand(t *testing.T) {
	t.Parallel()
	entry := "GATE_TEST_ORPHAN=" + t.Name()
	pid, done := startSleeper(t, entry)

	start := processStart(pid)
	qt.Assert(t, qt.Not(qt.Equals(start, uint64(0))))

	killOrphans(entry, start+1000)
	select {
	case <-done:
		t.Fatal("a process older than the command was killed")
	case <-time.After(100 * time.Millisecond):
	}
	killOrphans(entry, start)
	select {
	case <-done:
	case <-time.After(hangGuard):
		t.Fatal("a process as new as the command, carrying the entry, survived")
	}
}

// A child whose gate was SIGKILLed carries the dead gate's pid and is killed
// by the next sweep; one whose gate is alive is left alone.
func TestKillDeadRunOrphansKillsOnlyDeadOwners(t *testing.T) {
	t.Parallel()
	dead := deadPID(t)
	orphan, orphanDone := startSleeper(t, activeRunVar+"="+strconv.Itoa(dead)+" /tmp/x.log")
	live, liveDone := startSleeper(t, activeRunVar+"="+strconv.Itoa(os.Getpid())+" /tmp/x.log")

	killDeadRunOrphansIn([]string{procDir(orphan), procDir(live)})
	select {
	case <-orphanDone:
	case <-time.After(hangGuard):
		t.Fatal("a child of a dead gate survived the sweep")
	}
	select {
	case <-liveDone:
		t.Fatal("a child of a live gate was killed")
	case <-time.After(100 * time.Millisecond):
	}
}

// hangGuard only bounds a wait on a kill that is certain to land; it is sized
// for a starved machine, never the expected latency.
const hangGuard = 2 * time.Minute

// startSleeper runs a sleep carrying env entries and returns its pid and a
// channel closed when it exits. Sweep tests hand killDeadRunOrphansIn only
// these processes' /proc dirs, so they never sweep the host.
func startSleeper(t *testing.T, entries ...string) (int, chan struct{}) {
	t.Helper()
	cmd := exec.CommandContext(testCtx(t), "sleep", "300")
	cmd.Env = append(os.Environ(), entries...)
	qt.Assert(t, qt.IsNil(cmd.Start()))
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	return cmd.Process.Pid, done
}

func TestPruneKeepsLogNamedByLiveRun(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.log")
	old := filepath.Join(dir, "old.log")
	for i, path := range []string{live, old} {
		qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("x"), 0o600)))
		mod := time.Now().Add(-2*liveLogAge + time.Duration(i)*time.Second)
		qt.Assert(t, qt.IsNil(os.Chtimes(path, mod, mod)))
	}
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, "new.log"), []byte("x"), 0o600)))
	entry, _ := activeRunEnv(live)
	startSleeper(t, entry)

	qt.Check(t, qt.Equals(pruneLogsBeyond(dir, 1), 1))
	qt.Check(t, qt.IsTrue(exists(live)))
	qt.Check(t, qt.IsFalse(exists(old)))
}

func procDir(pid int) string { return filepath.Join("/proc", strconv.Itoa(pid)) }

// The owner pid is only meaningful in the namespace its gate recorded: a
// process whose entry names another namespace is not an orphan of anything
// this sweeper can see, however free that pid is here.
func TestKillDeadRunOrphansSkipsAnOwnerFromAnotherPIDNamespace(t *testing.T) {
	t.Parallel()
	dead := deadPID(t)
	entry := activeRunVar + "=" + strconv.Itoa(dead) + " /tmp/x.log"
	foreign, foreignDone := startSleeper(t, entry, activeRunNSVar+"=pid:[1]")
	ours, oursDone := startSleeper(t, entry, activeRunNSVar+"="+pidNamespace())

	killDeadRunOrphansIn([]string{procDir(foreign), procDir(ours)})
	select {
	case <-oursDone:
	case <-time.After(hangGuard):
		t.Fatal("a child whose dead owner is in this namespace survived")
	}
	select {
	case <-foreignDone:
		t.Fatal("a child of a gate in another pid namespace was killed")
	case <-time.After(100 * time.Millisecond):
	}
}

// A gate in another pid namespace has a pid that means nothing to the sweeper,
// so its children are not orphans however free that number is here.
func TestKillDeadRunOrphansSkipsOtherPIDNamespaces(t *testing.T) {
	t.Parallel()
	unshare := needUserPIDNS(t)
	dead := deadPID(t)
	entry := activeRunVar + "=" + strconv.Itoa(dead) + " /tmp/" + t.Name() + ".log"
	cmd := exec.CommandContext(testCtx(t), "unshare", append(unshare, "env", entry, "sleep", "300")...)
	// Only the process in the new namespace carries a run entry: unshare
	// itself is in this namespace and would be swept as an orphan. A
	// namespace record inherited from an enclosing gate would make the
	// process look like this namespace's orphan.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, activeRunVar+"=") || strings.HasPrefix(kv, activeRunNSVar+"=")
	})
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	qt.Assert(t, qt.IsNil(cmd.Start()))
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	// Sweep only once the namespaced process is visible with its entry, so a
	// slow start cannot turn the check into one against nothing.
	for deadline := time.Now().Add(10 * time.Second); foreignEntryDir(entry) == ""; time.Sleep(20 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("the namespaced process exited before the sweep: %v, output %q", waitErr, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no process in another pid namespace carries %q after 10s, output %q", entry, out.String())
		}
	}

	killDeadRunOrphansIn([]string{foreignEntryDir(entry)})
	select {
	case <-done:
		t.Fatalf("a process in another pid namespace was killed: %v, output %q", waitErr, out.String())
	case <-time.After(200 * time.Millisecond):
	}
}

// A gate in this namespace that was SIGKILLed leaves children that unshared a
// pid namespace: they are still its orphans, found by the namespace the gate
// recorded rather than the child's own.
func TestKillDeadRunOrphansKillsANamespacedChildOfADeadOwner(t *testing.T) {
	t.Parallel()
	unshare := needUserPIDNS(t)
	dead := deadPID(t)
	entry := activeRunVar + "=" + strconv.Itoa(dead) + " /tmp/" + t.Name() + ".log"
	ns := activeRunNSVar + "=" + pidNamespace()
	cmd := exec.CommandContext(testCtx(t), "unshare", append(unshare, "env", entry, ns, "sleep", "300")...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, activeRunVar+"=") || strings.HasPrefix(kv, activeRunNSVar+"=")
	})
	qt.Assert(t, qt.IsNil(cmd.Start()))
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	var dir string
	for deadline := time.Now().Add(10 * time.Second); dir == ""; time.Sleep(20 * time.Millisecond) {
		if dir = foreignEntryDir(entry); dir == "" && time.Now().After(deadline) {
			t.Fatal("the namespaced process never became visible")
		}
	}

	killDeadRunOrphansIn([]string{dir})
	select {
	case <-done:
	case <-time.After(hangGuard):
		t.Fatal("a namespaced child of a dead gate survived the sweep")
	}
}

// foreignEntryDir is the /proc dir of a process outside this pid namespace
// with entry in its environment, "" when there is none. Callers put t.Name()
// in the entry: parallel tests share deadPID, so a bare shared entry would
// match another test's process.
func foreignEntryDir(entry string) string {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, dir := range dirs {
		if inOurPIDNamespace(dir) {
			continue
		}
		env, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "environ")))
		if err == nil && bytes.Contains(env, []byte(entry)) {
			return dir
		}
	}
	return ""
}

// needUserPIDNS returns the unshare flags that start a command in a pid
// namespace of its own, and skips the test where the host forbids one.
func needUserPIDNS(t *testing.T) []string {
	t.Helper()
	unshare := []string{"--user", "--map-root-user", "--pid", "--fork", "--kill-child", "--mount-proc"}
	if err := exec.CommandContext(testCtx(t), "unshare", append(unshare, "true")...).Run(); err != nil {
		t.Skipf("no unprivileged pid namespaces: %v", err)
	}
	return unshare
}

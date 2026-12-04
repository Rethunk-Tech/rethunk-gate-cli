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
	"testing"
	"time"

	"github.com/go-quicktest/qt"
)

// A child that called setsid left the gate's process group, so only its
// environment ties it to the run. It must not outlive a passing gate.
func TestGateKillsASetsidChildItLeftBehind(t *testing.T) {
	root := t.TempDir()
	pidFile := filepath.Join(root, "pid")
	script := "setsid sleep 300 >/dev/null 2>&1 & echo $! > " + pidFile
	_, stderr, code := runGateTest(t, "-C", root, "--", "sh", "-c", script)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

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

// A process that started before the gate's command cannot be its descendant,
// even when its environment carries the run's entry.
func TestKillOrphansSkipsProcessesOlderThanTheCommand(t *testing.T) {
	entry := "GATE_TEST_ORPHAN=" + t.Name()
	cmd := exec.CommandContext(testCtx(t), "sleep", "300")
	cmd.Env = append(os.Environ(), entry)
	qt.Assert(t, qt.IsNil(cmd.Start()))
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })

	start := processStart(cmd.Process.Pid)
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
	case <-time.After(5 * time.Second):
		t.Fatal("a process as new as the command, carrying the entry, survived")
	}
}

// A child whose gate was SIGKILLed carries the dead gate's pid and is killed
// by the next sweep; one whose gate is alive is left alone.
func TestKillDeadRunOrphansKillsOnlyDeadOwners(t *testing.T) {
	dead := exec.CommandContext(testCtx(t), "true")
	qt.Assert(t, qt.IsNil(dead.Run()))
	start := func(owner int) chan struct{} {
		cmd := exec.CommandContext(testCtx(t), "sleep", "300")
		cmd.Env = append(os.Environ(), activeRunVar+"="+strconv.Itoa(owner)+" /tmp/x.log")
		qt.Assert(t, qt.IsNil(cmd.Start()))
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
		return done
	}
	orphanDone := start(dead.ProcessState.Pid())
	liveDone := start(os.Getpid())

	killDeadRunOrphans()
	select {
	case <-orphanDone:
	case <-time.After(5 * time.Second):
		t.Fatal("a child of a dead gate survived the sweep")
	}
	select {
	case <-liveDone:
		t.Fatal("a child of a live gate was killed")
	case <-time.After(100 * time.Millisecond):
	}
}

// A gate in another pid namespace has a pid that means nothing to the sweeper,
// so its children are not orphans however free that number is here.
func TestKillDeadRunOrphansSkipsOtherPIDNamespaces(t *testing.T) {
	unshare := []string{"--user", "--map-root-user", "--pid", "--fork", "--kill-child", "--mount-proc"}
	if err := exec.CommandContext(testCtx(t), "unshare", append(unshare, "true")...).Run(); err != nil { //nolint:gosec // fixed argv
		t.Skipf("no unprivileged pid namespaces: %v", err)
	}
	dead := exec.CommandContext(testCtx(t), "true")
	qt.Assert(t, qt.IsNil(dead.Run()))
	entry := activeRunVar + "=" + strconv.Itoa(dead.ProcessState.Pid()) + " /tmp/x.log"
	cmd := exec.CommandContext(testCtx(t), "unshare", append(unshare, "env", entry, "sleep", "300")...) //nolint:gosec // fixed argv
	// Only the process in the new namespace carries a run entry: unshare
	// itself is in this namespace and would be swept as an orphan.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, activeRunVar+"=") })
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	qt.Assert(t, qt.IsNil(cmd.Start()))
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	// Sweep only once the namespaced process is visible with its entry, so a
	// slow start cannot turn the check into one against nothing.
	for deadline := time.Now().Add(10 * time.Second); !foreignEntryVisible(entry); time.Sleep(20 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("the namespaced process exited before the sweep: %v, output %q", waitErr, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no process in another pid namespace carries %q after 10s, output %q", entry, out.String())
		}
	}

	killDeadRunOrphans()
	select {
	case <-done:
		t.Fatalf("a process in another pid namespace was killed: %v, output %q", waitErr, out.String())
	case <-time.After(200 * time.Millisecond):
	}
}

// foreignEntryVisible reports whether a process outside this pid namespace has
// entry in its environment.
func foreignEntryVisible(entry string) bool {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, dir := range dirs {
		if inOurPIDNamespace(dir) {
			continue
		}
		env, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "environ")))
		if err == nil && bytes.Contains(env, []byte(entry)) {
			return true
		}
	}
	return false
}

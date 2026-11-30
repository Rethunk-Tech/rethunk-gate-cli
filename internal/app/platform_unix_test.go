//go:build unix

package app

import (
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestPinTempDirUsesTheRunsOwnDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	setenv(t, "GATE_LOG_BASE", "")
	setenv(t, "TMPDIR", "/caller")
	env := pinTempDir(testEnv(t), dir, []string{"TMPDIR=/caller"})
	if !slices.Equal(env, []string{"TMPDIR=/caller", "GATE_LOG_BASE=/caller", "GATE_PINNED_TMPDIR=" + dir, "TMPDIR=" + dir, "GOTMPDIR=" + dir}) {
		t.Fatalf("pinTempDir = %q", env)
	}
}

func TestPinTempDirIsANoOpWithoutADirectory(t *testing.T) {
	env := pinTempDir(testEnv(t), "", []string{"TMPDIR=/caller"})
	if !slices.Equal(env, []string{"TMPDIR=/caller"}) {
		t.Fatalf("pinTempDir = %q", env)
	}
}

// childTempDir still names the base the per-run directory is made under, and
// GATE_TMPDIR still chooses it.
func TestChildTempDirHonoursGateTmpdir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	setenv(t, "GATE_TMPDIR", dir)
	if got := childTempDir(testEnv(t)); got != dir {
		t.Fatalf("childTempDir = %q, want %q", got, dir)
	}
	setenv(t, "GATE_TMPDIR", "")
	if got := childTempDir(testEnv(t)); got != "/var/tmp" {
		t.Fatalf("childTempDir = %q, want /var/tmp", got)
	}
}

// A nested gate's log directory must not follow the TMPDIR the outer gate
// pinned for it, which is deleted when the outer run ends.
func TestLogDirPrefersTheRealBaseOverAPinnedTmpdir(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	setenv(t, "GATE_LOG_BASE", "")
	setenv(t, "TMPDIR", "/caller")
	for _, kv := range pinTempDir(testEnv(t), outer, nil) {
		k, v, _ := strings.Cut(kv, "=")
		setenv(t, k, v)
	}
	if got := logDir(testEnv(t)); got != "/caller/gate" {
		t.Fatalf("nested logDir = %q, want /caller/gate", got)
	}
	// A child that sets its own TMPDIR gets it, not the outer base.
	setenv(t, "TMPDIR", "/own")
	if got := logDir(testEnv(t)); got != "/own/gate" {
		t.Fatalf("logDir under an own TMPDIR = %q, want /own/gate", got)
	}
}

// processGone reports whether no process has this pid.
func processGone(pid int) bool { return syscall.Kill(pid, 0) != nil }

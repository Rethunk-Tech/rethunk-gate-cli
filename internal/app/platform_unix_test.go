//go:build unix

package app

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	// Children run elsewhere, so a relative base must reach them absolute.
	setenv(t, "GATE_TMPDIR", "rel")
	if got := childTempDir(testEnv(t)); !filepath.IsAbs(got) {
		t.Fatalf("childTempDir = %q, want an absolute path", got)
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

// A log directory another user created first is refused, not adopted: gate
// would otherwise write its logs into a directory that user controls.
func TestLogDirOwnedByAnotherUserIsRefused(t *testing.T) {
	orig := getuid
	t.Cleanup(func() { getuid = orig })
	dir := t.TempDir()
	if err := prepareLogDir(dir); err != nil {
		t.Fatalf("own directory refused: %v", err)
	}
	getuid = func() int { return os.Getuid() + 1 }
	err := prepareLogDir(dir)
	if err == nil || !strings.Contains(err.Error(), "is not owned by uid") {
		t.Fatalf("prepareLogDir = %v, want an ownership refusal", err)
	}
}

// Another user's log directory at the shared name would refuse this run, so it
// moves to a per-user name; this user's own directory keeps the shared one.
func TestUserLogDirStepsAroundAnotherUsersDir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "gate"), 0o700); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	if got, want := userLogDir(base, uid), filepath.Join(base, "gate"); got != want {
		t.Fatalf("own dir: userLogDir = %q, want %q", got, want)
	}
	other := uid + 1
	if got, want := userLogDir(base, other), filepath.Join(base, "gate-"+strconv.Itoa(other)); got != want {
		t.Fatalf("another user's dir: userLogDir = %q, want %q", got, want)
	}
}

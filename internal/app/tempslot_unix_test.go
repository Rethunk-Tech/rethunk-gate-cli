//go:build unix

package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"
)

// The Go test cache keys on TMPDIR, so a project's runs must get one path, and
// a run in flight must not share it.
func TestRunTempIsStablePerProject(t *testing.T) {
	t.Parallel()
	setenv(t, "GATE_TMPDIR", t.TempDir())
	e := testEnv(t)

	first, release := newRunTemp(e, "/p")
	second, releaseSecond := newRunTemp(e, "/p")
	qt.Check(t, qt.Not(qt.Equals(second, first)))
	releaseSecond()
	qt.Check(t, qt.IsTrue(exists(first)))
	release()
	qt.Check(t, qt.IsFalse(exists(first)))

	// What a killed run left in the slot is gone before the next run starts.
	left := filepath.Join(first, "left")
	qt.Assert(t, qt.IsNil(os.MkdirAll(left, 0o700)))
	again, release := newRunTemp(e, "/p")
	defer release()
	qt.Check(t, qt.Equals(again, first))
	qt.Check(t, qt.IsFalse(exists(left)))
}

// The run's exit does not wait for the deletion, and what the child never got
// to is swept by the next run, however young.
func TestDiscardedRunTemp(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	setenv(t, "GATE_TMPDIR", base)
	e := testEnv(t)

	dir, release := newRunTemp(e, "/p")
	ro := filepath.Join(dir, "mod")
	qt.Assert(t, qt.IsNil(os.MkdirAll(ro, 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(ro, "f"), nil, 0o400)))
	qt.Assert(t, qt.IsNil(os.Chmod(ro, 0o500)))
	release()
	qt.Check(t, qt.IsFalse(exists(dir)))
	checkEmptyDir(t, base)

	dead := dir + trashMark + "dead"
	busy := dir + trashMark + "busy"
	qt.Assert(t, qt.IsNil(os.Mkdir(dead, 0o700)))
	qt.Assert(t, qt.IsNil(os.Mkdir(busy, 0o700)))
	f, err := os.Open(busy)
	qt.Assert(t, qt.IsNil(err))
	defer func() { _ = f.Close() }()
	locked, err := tryLock(f)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(locked))
	runs, _ := sweepTemp(base)
	qt.Check(t, qt.Equals(runs, 1))
	qt.Check(t, qt.IsFalse(exists(dead)))
	qt.Check(t, qt.IsTrue(exists(busy)))
}

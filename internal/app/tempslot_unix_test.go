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

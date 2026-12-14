package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// A full pass is kept under its tree id with each gate's ran_at, and a write
// drops what is older than a day.
func TestPassIsKeptByTreeAndPruned(t *testing.T) {
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.a]\nrun = 'true'\n")
	committedRepo(t, root)
	_, _, code := runGateTest(t, "-C", root, "--timeout", "0")
	qt.Assert(t, qt.Equals(code, Success))

	rec := readRecord(t, root)
	dir, ok := treePassDir(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(ok))
	got, ok := readTreePass(dir, rec.Tree)
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.IsFalse(got.Gates[0].RanAt.IsZero()))

	old := filepath.Join(dir, "old.json")
	qt.Assert(t, qt.IsNil(os.WriteFile(old, []byte("{}"), 0o600)))
	qt.Assert(t, qt.IsNil(os.Chtimes(old, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour))))
	qt.Assert(t, qt.IsNil(writeTreePass(testCtx(t), root, got, time.Now())))
	_, err := os.Stat(old)
	qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
	_, ok = readTreePass(dir, rec.Tree)
	qt.Check(t, qt.IsTrue(ok))
}

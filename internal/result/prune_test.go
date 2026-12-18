package result

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"

	"github.com/go-quicktest/qt"
)

// stateSubdir points the state directory at a temp one and returns its
// results or repos subdirectory.
func stateSubdir(t *testing.T, sub string) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv(StateDirEnv, state)
	dir := filepath.Join(state, "gate", sub)
	qt.Assert(t, qt.IsNil(os.MkdirAll(dir, 0o700)))
	return dir
}

// agedRecord writes a record naming root and backdates it by age.
func agedRecord(t *testing.T, dir, name, root string, age time.Duration) {
	t.Helper()
	path := filepath.Join(dir, name)
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(`{"root":"`+root+`"}`), 0o600)))
	old := time.Now().Add(-age)
	qt.Assert(t, qt.IsNil(os.Chtimes(path, old, old)))
}

// assertSurvivors checks each name in want is present exactly when wanted.
func assertSurvivors(t *testing.T, dir string, want map[string]bool) {
	t.Helper()
	for name, present := range want {
		_, err := os.Stat(filepath.Join(dir, name))
		qt.Check(t, qt.Equals(err == nil, present), qt.Commentf("%s", name))
	}
}

type countReader struct {
	*strings.Reader
	read int
}

func (r *countReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}

func TestPruneReadsOnlyTheRecordRootHeader(t *testing.T) {
	t.Parallel()
	body := `{"schema":3,"root":"/gone","gates":[` + strings.Repeat(`{"name":"gate","status":"ok"},`, 500) + `{}]}`
	reader := &countReader{Reader: strings.NewReader(body)}
	root, err := readRecordRoot(reader)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(root, "/gone"))
	qt.Check(t, qt.IsTrue(reader.read < len(body)))
}

func TestPruneRemovesOldRecordsOfGoneRoots(t *testing.T) {
	dir := stateSubdir(t, "results")
	live := t.TempDir()
	agedRecord(t, dir, "gone.json", "/nonexistent/x", 2*time.Hour)
	agedRecord(t, dir, "gone.durations.json", "", 2*time.Hour)
	agedRecord(t, dir, "gone.fuzz.tsv", "", 2*time.Hour)
	agedRecord(t, dir, "young.json", "/nonexistent/y", 0)
	agedRecord(t, dir, "live.json", live, 2*time.Hour)
	locked := filepath.Join(t.TempDir(), "locked")
	qt.Assert(t, qt.IsNil(os.Mkdir(locked, 0o700)))
	agedRecord(t, dir, "unreadable.json", filepath.Join(locked, "repo"), 2*time.Hour)
	qt.Assert(t, qt.IsNil(os.Chmod(locked, 0)))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // let TempDir cleanup remove it
	if _, err := os.Stat(filepath.Join(locked, "repo")); !os.IsPermission(err) {
		t.Skip("stat under a mode 000 directory does not fail (running as root)")
	}

	qt.Check(t, qt.Equals(Prune(env.Env(os.Environ()), time.Hour), 1))
	assertSurvivors(t, dir, map[string]bool{"gone.json": false, "gone.durations.json": false, "gone.fuzz.tsv": false, "young.json": true, "live.json": true, "unreadable.json": true})
}

// A repo pass names the worktree that wrote it, and goes with that worktree
// under the same age rule as a result record.
func TestPruneWalksRepoPasses(t *testing.T) {
	dir := stateSubdir(t, "repos")
	live := t.TempDir()
	agedRecord(t, dir, "gone.json", "/nonexistent/x", 2*time.Hour)
	agedRecord(t, dir, "young.json", "/nonexistent/y", 0)
	agedRecord(t, dir, "live.json", live, 2*time.Hour)
	goneTrees := filepath.Join(dir, "gone.trees")
	qt.Assert(t, qt.IsNil(os.Mkdir(goneTrees, 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(goneTrees, "tree.json"), []byte("{}"), 0o600)))
	orphanTrees := filepath.Join(dir, "orphan.trees")
	qt.Assert(t, qt.IsNil(os.Mkdir(orphanTrees, 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(orphanTrees, "tree.json"), []byte("{}"), 0o600)))

	qt.Check(t, qt.Equals(Prune(env.Env(os.Environ()), time.Hour), 1))
	assertSurvivors(t, dir, map[string]bool{"gone.json": false, "young.json": true, "live.json": true})
	_, err := os.Stat(goneTrees)
	qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
	_, err = os.Stat(orphanTrees)
	qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
}

// Records of gone roots beyond the cap go oldest first even inside the age; a
// live root's record is never counted.
func TestPruneCapsRecordsOfGoneRoots(t *testing.T) {
	dir := stateSubdir(t, "results")
	live := t.TempDir()
	for i := range 8 {
		agedRecord(t, dir, fmt.Sprintf("g%d.json", i), "/nonexistent/x", time.Duration(i+1)*time.Minute)
	}
	agedRecord(t, dir, "live.json", live, 1000*time.Hour)

	qt.Check(t, qt.Equals(pruneDir(dir, 30*24*time.Hour, 5), 3))
	assertSurvivors(t, dir, map[string]bool{"g0.json": true, "g4.json": true, "g5.json": false, "g7.json": false, "live.json": true})
}

package env

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// A git hook's variables name the repository being gated and must reach gate's
// reads: a commit of named paths is staged in an index of its own.
func TestGitKeepsOnlyTheGatedRepositorysBinding(t *testing.T) {
	t.Parallel()
	root, other := t.TempDir(), t.TempDir()
	testutil.Git(t, root, "init", "--quiet")
	testutil.Git(t, other, "init", "--quiet")
	testutil.Git(t, root, "commit", "--quiet", "--allow-empty", "-m", "a")
	linked := filepath.Join(t.TempDir(), "linked")
	testutil.Git(t, root, "worktree", "add", "--quiet", "--detach", linked)
	gitDir := filepath.Join(root, ".git")
	linkedDir := filepath.Join(gitDir, "worktrees", "linked")

	for _, tc := range []struct {
		name, dir string
		vars      []string
		kept      bool
	}{
		{"commit of paths", root, []string{"GIT_INDEX_FILE=" + filepath.Join(gitDir, "next-index-1.lock")}, true},
		{"linked worktree hook", linked, []string{"GIT_DIR=" + linkedDir, "GIT_INDEX_FILE=" + filepath.Join(linkedDir, "index")}, true},
		{"another repository", other, []string{"GIT_DIR=" + gitDir, "GIT_INDEX_FILE=" + filepath.Join(gitDir, "index")}, false},
		{"another index", other, []string{"GIT_INDEX_FILE=" + filepath.Join(gitDir, "index")}, false},
	} {
		got := Env(tc.vars).Git(tc.dir, "")
		for _, kv := range tc.vars {
			qt.Check(t, qt.Equals(slices.Contains(got, kv), tc.kept), qt.Commentf("%s: %s", tc.name, kv))
		}
	}
}

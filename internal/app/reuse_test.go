package app

import (
	"cmp"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// gitIn runs git in dir under a config that cannot reach the developer's own.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(testCtx(t), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...) //nolint:gosec // fixed git operations on a test repository
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// reuseRepo is unchangedSkipRepo plus a second worktree of it at the same HEAD.
func reuseRepo(t *testing.T) (root, other, marker string) {
	t.Helper()
	root, marker = unchangedSkipRepo(t)
	other = filepath.Join(t.TempDir(), "other")
	gitIn(t, root, "worktree", "add", "--quiet", "--detach", other)
	return root, other, marker
}

// A clean pass in one worktree stands in for the same HEAD in another, even
// once the worktree that ran it is gone, and becomes that root's own record.
func TestCleanPassIsReusedAcrossWorktrees(t *testing.T) {
	t.Parallel()
	root, other, marker := reuseRepo(t)
	head := gitIn(t, root, "rev-parse", "HEAD")
	_, stderr, code := runGateTest(t, "-C", other)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	from := stored.Canonical(other)
	gitIn(t, root, "worktree", "remove", "--force", other)

	stdout, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "gate: reused the pass from "+from+" for "+head[:7]+"\n"))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 1), qt.Commentf("the reused pass ran again"))

	rec := readRecord(t, root)
	qt.Check(t, qt.Equals(rec.Root, stored.Canonical(root)))
	qt.Check(t, qt.Equals(rec.Head, head))
	_, stderr, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	stdout, _, _ = runGateTest(t, "-C", root)
	qt.Check(t, qt.StringContains(stdout, "gate: ok (unchanged since "))
}

func TestPassFromAnotherWorktreeIsNotReused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		first []string
		// before runs between the run in the other worktree and the root's.
		before func(t *testing.T, other, root string)
		second []string
	}{
		{name: "dirty tree", before: func(t *testing.T, _, root string) {
			qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(root, "new.txt"), []byte("x"), 0o600)))
		}},
		{name: "another head", before: func(t *testing.T, _, root string) {
			gitIn(t, root, "commit", "--quiet", "--allow-empty", "-m", "second")
		}},
		{name: "build env differs", before: func(t *testing.T, _, _ string) {
			setenv(t, "GOFLAGS", "-tags=other")
		}},
		{name: "partial pass", first: []string{"run", "g0"}},
		{name: "failed pass", before: func(t *testing.T, other, _ string) {
			path, ok := repoPassPath(testCtx(t), other)
			qt.Assert(t, qt.IsTrue(ok))
			rec, err := readRecordAt(path)
			qt.Assert(t, qt.IsNil(err))
			rec.Exit = 1
			qt.Assert(t, qt.IsNil(writeRecordAt(path, rec)))
		}},
		{name: "stale schema", before: func(t *testing.T, other, _ string) {
			path, ok := repoPassPath(testCtx(t), other)
			qt.Assert(t, qt.IsTrue(ok))
			rec, err := readRecordAt(path)
			qt.Assert(t, qt.IsNil(err))
			rec.Schema = recordSchema - 1
			qt.Assert(t, qt.IsNil(writeRecordAt(path, rec)))
		}},
		{name: "force", second: []string{"--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, other, marker := reuseRepo(t)
			runGateTest(t, append([]string{"-C", other}, tc.first...)...)
			if tc.before != nil {
				tc.before(t, other, root)
			}
			before := markerHits(t, marker, "ran")
			stdout, stderr, _ := runGateTest(t, append([]string{"-C", root}, tc.second...)...)
			qt.Check(t, qt.IsFalse(strings.Contains(stdout, "reused the pass")), qt.Commentf("stdout = %q", stdout))
			qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), before+1), qt.Commentf("stderr = %q", stderr))
		})
	}
}

// The landing shape: main has the duration history that derives its limits,
// the branch's new worktree has none and an install dir git ignores, and main
// fast-forwards to the worktree's HEAD once the worktree is gone.
func TestWorktreePassIsReusedByMainAfterAFastForward(t *testing.T) {
	t.Parallel()
	root, marker := unchangedSkipRepo(t)
	testutil.Write(t, root, ".gitignore", "node_modules/\n")
	gitIn(t, root, "add", ".gitignore")
	gitIn(t, root, "commit", "--quiet", "-m", "ignore installs")
	testutil.Write(t, root, "node_modules/pkg/index.js", "main\n")
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	slow := map[string]int64{}
	for _, g := range readRecord(t, root).Gates {
		slow[cmp.Or(g.Name, g.Display)] = 10 * 60 * 1000
	}
	for range minTimeoutSamples {
		qt.Assert(t, qt.IsNil(stored.AppendDurations(testEnv(t), root, slow)))
	}

	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, root, "worktree", "add", "--quiet", "-b", "feature", other)
	testutil.Write(t, other, "node_modules/pkg/index.js", "worktree\n")
	testutil.Write(t, other, "feature.txt", "x\n")
	gitIn(t, other, "add", "feature.txt")
	gitIn(t, other, "commit", "--quiet", "-m", "feature")
	_, stderr, code = runGateTest(t, "-C", other)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	from := stored.Canonical(other)
	gitIn(t, root, "worktree", "remove", "--force", other)
	gitIn(t, root, "merge", "--quiet", "--ff-only", "feature")

	before := markerHits(t, marker, "ran")
	stdout, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "gate: reused the pass from "+from), qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), before), qt.Commentf("the worktree's pass ran again"))
}

// A pass of uncommitted work is never shared: a dirty run writes no repository
// pass, and one that somehow holds the dirty flag is not stood on.
func TestDirtyPassIsNeitherWrittenNorReused(t *testing.T) {
	t.Parallel()
	t.Run("not written", func(t *testing.T) {
		t.Parallel()
		root, other, _ := reuseRepo(t)
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(other, "new.txt"), []byte("x"), 0o600)))
		_, stderr, code := runGateTest(t, "-C", other)
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
		path, ok := repoPassPath(testCtx(t), root)
		qt.Assert(t, qt.IsTrue(ok))
		_, err := os.Stat(path)
		qt.Check(t, qt.IsTrue(os.IsNotExist(err)))
	})
	t.Run("not reused", func(t *testing.T) {
		t.Parallel()
		root, other, marker := reuseRepo(t)
		_, stderr, code := runGateTest(t, "-C", other)
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
		path, ok := repoPassPath(testCtx(t), other)
		qt.Assert(t, qt.IsTrue(ok))
		rec, err := readRecordAt(path)
		qt.Assert(t, qt.IsNil(err))
		rec.Dirty = true
		qt.Assert(t, qt.IsNil(writeRecordAt(path, rec)))
		before := markerHits(t, marker, "ran")
		stdout, stderr, _ := runGateTest(t, "-C", root)
		qt.Check(t, qt.IsFalse(strings.Contains(stdout, "reused the pass")), qt.Commentf("stdout = %q", stdout))
		qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), before+1), qt.Commentf("stderr = %q", stderr))
	})
}

// --json and --list say when a bare run would reuse a pass.
func TestListingReportsAReusablePass(t *testing.T) {
	t.Parallel()
	root, other, _ := reuseRepo(t)
	head := gitIn(t, root, "rev-parse", "HEAD")
	stdout, _, _ := runGateTest(t, "-C", root, "--json")
	qt.Check(t, qt.Not(qt.StringContains(stdout, `"reuse"`)))

	_, stderr, code := runGateTest(t, "-C", other)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	from := stored.Canonical(other)

	stdout, _, _ = runGateTest(t, "-C", root, "--json")
	var got struct {
		Reuse struct {
			Head string `json:"head"`
			From string `json:"from"`
		} `json:"reuse"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Equals(got.Reuse.Head, head))
	qt.Check(t, qt.Equals(got.Reuse.From, from))
	stdout, _, _ = runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(stdout, "a bare run would reuse the pass from "+from+"\n"))
	_, err := loadRecord(testEnv(t), stored.Canonical(root))
	qt.Check(t, qt.IsNotNil(err), qt.Commentf("the listing wrote a record"))
}

package result

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"

	"github.com/go-quicktest/qt"
)

// A project below the git top still reads the rest of the worktree: a sibling
// workspace package, a go.work replace, a lint config at the top. A change
// there changes the gate's result, so it must move the hash too.
func TestReadTreeHashesTheWholeWorktreeForAProjectBelowTheTop(t *testing.T) {
	t.Parallel()
	repo, _ := committedFixture(t, map[string]string{"svc/keep": "a\n", "shared/lib": "a\n"})
	root := filepath.Join(repo, "svc")
	testutil.Write(t, repo, "svc/inside", "x\n")

	state := ReadTree(t.Context(), root)
	qt.Assert(t, qt.IsTrue(state.OK), qt.Commentf("a root below the top left the tree unreadable"))
	qt.Check(t, qt.IsTrue(state.Dirty))

	testutil.Write(t, repo, "svc/inside", "y\n")
	inside := ReadTree(t.Context(), root)
	qt.Check(t, qt.Not(qt.Equals(inside.Status, state.Status)), qt.Commentf("content inside the project did not move the hash"))

	testutil.Write(t, repo, "shared/lib", "b\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), root).Status, inside.Status)), qt.Commentf("a tracked file outside the project did not move the hash"))
}

// A repository must not get to name a program this read runs. .gitattributes
// binds a filter and a textconv driver to a path, and git config names what
// each one executes.
func TestReadTreeRunsNothingTheRepositoryConfigured(t *testing.T) {
	t.Parallel()
	root, git := committedFixture(t, map[string]string{".gitattributes": "*.dat filter=evil diff=evil\n", "a.dat": "a\n"})
	marker := filepath.Join(t.TempDir(), "ran")
	git("config", "filter.evil.clean", "touch -- "+marker+"; cat")
	git("config", "filter.evil.smudge", "cat")
	git("config", "diff.evil.textconv", "touch -- "+marker+"; cat")
	hook := filepath.Join(t.TempDir(), "fsmonitor")
	hook = testutil.WriteScript(t, filepath.Dir(hook), filepath.Base(hook), "#!/bin/sh\ntouch -- "+marker+"\n")
	git("config", "core.fsmonitor", hook)
	testutil.Write(t, root, "a.dat", "b\n")

	state := ReadTree(t.Context(), root)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Check(t, qt.IsTrue(state.Dirty))
	_, err := os.Stat(marker)
	qt.Assert(t, qt.IsTrue(os.IsNotExist(err)), qt.Commentf("a filter, textconv or fsmonitor named by the repository ran"))
}

// git diff-files is silent about skip-worktree and assume-unchanged, so a
// local edit of either would otherwise keep the status hash of a clean tree
// and skipUnchanged would replay a stale pass.
func TestReadTreeHashesSkipWorktreeAndAssumeUnchanged(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"skip": "a\n", "assume": "a\n"})
	git("update-index", "--skip-worktree", "skip")
	git("update-index", "--assume-unchanged", "assume")

	clean := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(clean.OK))
	qt.Check(t, qt.IsFalse(clean.Dirty))

	testutil.Write(t, repo, "skip", "b\n")
	skipped := ReadTree(t.Context(), repo)
	qt.Check(t, qt.Not(qt.Equals(skipped.Status, clean.Status)), qt.Commentf("a skip-worktree edit did not move the hash"))
	qt.Check(t, qt.IsTrue(skipped.Dirty), qt.Commentf("a skip-worktree edit left dirty false"))

	testutil.Write(t, repo, "skip", "a\n")
	testutil.Write(t, repo, "assume", "b\n")
	assumed := ReadTree(t.Context(), repo)
	qt.Check(t, qt.Not(qt.Equals(assumed.Status, clean.Status)), qt.Commentf("an assume-unchanged edit did not move the hash"))
	qt.Check(t, qt.IsTrue(assumed.Dirty), qt.Commentf("an assume-unchanged edit left dirty false"))
}

func TestReadTreeHashesMissingFlaggedPaths(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--skip-worktree", "--assume-unchanged"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()
			repo, git := committedFixture(t, map[string]string{"a.txt": "a\n"})
			git("update-index", flag, "a.txt")
			before := readTreeOK(t, repo)
			qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(repo, "a.txt"))))
			missing := readTreeOK(t, repo)
			qt.Check(t, qt.Not(qt.Equals(missing.Status, before.Status)))
			qt.Check(t, qt.Equals(readTreeOK(t, repo).Status, missing.Status))
		})
	}
}

// A flagged symlink compares by the blob id of its target text, and a flagged
// gitlink by its checked-out head and tree: neither makes a clean tree dirty,
// and a retargeted link or a moved or edited submodule does.
func TestReadTreeFlaggedSymlinkAndGitlink(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	git := gitFixture(t, repo)
	testutil.Write(t, repo, "f", "a\n")
	qt.Assert(t, qt.IsNil(os.Symlink("f", filepath.Join(repo, "link"))))
	git("add", ".")
	git("commit", "--quiet", "-m", "first")
	subDir := filepath.Join(repo, "sub")
	qt.Assert(t, qt.IsNil(os.Mkdir(subDir, 0o750)))
	sub := gitFixture(t, subDir)
	testutil.Write(t, subDir, "x", "a\n")
	sub("add", ".")
	sub("commit", "--quiet", "-m", "first")
	git("update-index", "--add", "--cacheinfo", "160000,"+sub("rev-parse", "HEAD")+",sub")
	git("update-index", "--assume-unchanged", "link", "sub")
	git("commit", "--quiet", "-m", "second")

	got := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(got.OK), qt.Commentf("tree unreadable"))
	qt.Check(t, qt.IsFalse(got.Dirty))

	link := filepath.Join(repo, "link")
	qt.Assert(t, qt.IsNil(os.Remove(link)))
	qt.Assert(t, qt.IsNil(os.Symlink("other", link)))
	qt.Check(t, qt.IsTrue(ReadTree(t.Context(), repo).Dirty), qt.Commentf("a retargeted flagged symlink read clean"))
	qt.Assert(t, qt.IsNil(os.Remove(link)))
	qt.Assert(t, qt.IsNil(os.Symlink("f", link)))
	qt.Assert(t, qt.IsFalse(ReadTree(t.Context(), repo).Dirty))

	testutil.Write(t, subDir, "x", "b\n")
	qt.Check(t, qt.IsTrue(ReadTree(t.Context(), repo).Dirty), qt.Commentf("an edited flagged submodule read clean"))
	sub("commit", "--quiet", "-am", "second")
	qt.Check(t, qt.IsTrue(ReadTree(t.Context(), repo).Dirty), qt.Commentf("a moved flagged submodule read clean"))
}

// A flagged gitlink whose directory is an empty, uninitialised submodule is
// not read as a repository of its own.
func TestReadTreeFlaggedGitlinkWithEmptyDir(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"f": "a\n"})
	git("update-index", "--add", "--cacheinfo", "160000,"+git("rev-parse", "HEAD")+",sub")
	qt.Assert(t, qt.IsNil(os.Mkdir(filepath.Join(repo, "sub"), 0o750)))
	git("update-index", "--assume-unchanged", "sub")
	git("commit", "--quiet", "-m", "second")

	qt.Check(t, qt.IsFalse(readTreeOK(t, repo).Dirty))
}

// A flagged gitlink whose .git is an empty directory is no repository, and
// git resolves it to the parent.
func TestReadTreeFlaggedGitlinkWithEmptyGitDir(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"f": "a\n"})
	git("update-index", "--add", "--cacheinfo", "160000,"+git("rev-parse", "HEAD")+",sub")
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(repo, "sub", ".git"), 0o750)))
	git("update-index", "--assume-unchanged", "sub")
	git("commit", "--quiet", "-m", "second")

	qt.Check(t, qt.IsFalse(readTreeOK(t, repo).Dirty))
}

// A sparse checkout leaves excluded paths skip-worktree and absent from disk;
// the tree is still readable, and a flagged file that is present still counts.
func TestReadTreeReadsASparseCheckout(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"in/f": "a\n", "out/g": "a\n"})
	git("sparse-checkout", "set", "--no-cone", "/in/")

	clean := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(clean.OK))
	qt.Check(t, qt.IsFalse(clean.Dirty))

	testutil.Write(t, repo, "in/f", "b\n")
	qt.Check(t, qt.IsTrue(ReadTree(t.Context(), repo).Dirty))
}

func TestIndexFlagsSelectsSkipWorktreeAndAssumeUnchanged(t *testing.T) {
	t.Parallel()
	in := []byte("H tracked\x00S skip\x00h assume\x00s both\x00C staged\x00")
	qt.Check(t, qt.DeepEquals(indexFlags(in), []string{"skip", "assume", "both"}))
}

func TestHashIndexFlagsQueriesOnlyLiteralFlaggedPaths(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"a[1]": "a\n", "a1": "b\n", "other": "c\n"})
	git("update-index", "--skip-worktree", "--", "a[1]")
	read := gitReader(t.Context(), repo, emptyTrees["sha1"])
	verbose, ok := read(nil, "ls-files", "-v", "-z")
	qt.Assert(t, qt.IsTrue(ok))
	var stage []byte
	flags, ok := hashIndexFlags(repo, verbose, func(stdin []byte, args ...string) ([]byte, bool) {
		out, ok := read(stdin, args...)
		if len(args) > 1 && args[0] == "ls-files" && args[1] == "-s" {
			stage = out
		}
		return out, ok
	})
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.IsFalse(flags.dirty))
	qt.Check(t, qt.Equals(len(stagedIDs(stage)), 1))
	qt.Check(t, qt.Not(qt.Equals(stagedIDs(stage)["a[1]"], "")))
}

// gitFixture returns a runner for fixed git commands in dir, with the
// repository created there and skipping a machine with no usable git rather
// than failing on it.
func gitFixture(t *testing.T, dir string) func(args ...string) string {
	t.Helper()
	testutil.Git(t, dir, "init", "--quiet")
	return func(args ...string) string {
		t.Helper()
		return testutil.Git(t, dir, args...)
	}
}

// The empty tree ReadTree names without asking git is the one git names, in
// both object formats, and a sha256 repository reads like any other.
func TestReadTreeKnowsTheEmptyTreeOfEachObjectFormat(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		repo := t.TempDir()
		testutil.Git(t, repo, "init", "--quiet", "--object-format="+format)
		got, ok := gitTree(t.Context(), repo)
		qt.Assert(t, qt.IsTrue(ok))
		qt.Check(t, qt.Equals(emptyTrees[format], got))

		qt.Check(t, qt.Equals(ReadTree(t.Context(), repo), State{}), qt.Commentf("%s: no commit yet", format))
		testutil.Write(t, repo, "f", "a\n")
		testutil.Git(t, repo, "add", "f")
		testutil.Git(t, repo, "commit", "--quiet", "-m", "first")
		clean := ReadTree(t.Context(), repo)
		qt.Assert(t, qt.IsTrue(clean.OK), qt.Commentf("%s", format))
		qt.Check(t, qt.Equals(clean.Head, testutil.Git(t, repo, "rev-parse", "HEAD")))
		qt.Check(t, qt.IsFalse(clean.Dirty))
	}
}

// A dirty tree's id must be readable through a required filter driver and
// must not write the untracked files into the repository's object database.
func TestTreeIDDirtyWritesNoObjects(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{".gitattributes": "*.dat filter=x\n", "a": "a\n"})
	git("config", "filter.x.clean", "cat")
	git("config", "filter.x.required", "true")
	testutil.Write(t, repo, "secret.dat", "secret\n")
	before := git("count-objects", "-v")

	clean := TreeID(t.Context(), repo, false)
	dirty := TreeID(t.Context(), repo, true)
	qt.Assert(t, qt.Not(qt.Equals(dirty, "")))
	qt.Check(t, qt.Not(qt.Equals(dirty, clean)))
	qt.Check(t, qt.Equals(git("count-objects", "-v"), before))
	qt.Check(t, qt.Equals(TreeID(t.Context(), repo, true), dirty))
}

// A dirty tree's id is the tree a commit of the same content gets: an edit, a
// deletion, an executable, a symlink and an untracked file below the top.
func TestTreeIDDirtyEqualsTheCommittedTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no executable bit or symlinks")
	}
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"edit": "a\n", "gone": "a\n", "sub/keep": "a\n"})
	testutil.Write(t, repo, "edit", "b\n")
	qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(repo, "gone"))))
	testutil.Write(t, repo, "sub/new", "n\n")
	testutil.WriteExecutable(t, repo, "run.sh")
	qt.Assert(t, qt.IsNil(os.Symlink("edit", filepath.Join(repo, "link"))))
	// An untracked repository is added as a gitlink to its HEAD.
	testutil.Write(t, repo, "nested/f", "x\n")
	testutil.CommitAll(t, filepath.Join(repo, "nested"))
	before := git("count-objects", "-v")

	// From below the top, as a project in a subdirectory asks.
	dirty := TreeID(t.Context(), filepath.Join(repo, "sub"), true)
	qt.Assert(t, qt.Not(qt.Equals(dirty, "")))
	qt.Check(t, qt.Equals(git("count-objects", "-v"), before))

	git("add", "-A")
	git("commit", "--quiet", "-m", "second")
	qt.Check(t, qt.Equals(dirty, git("rev-parse", "HEAD^{tree}")))
}

func TestReadTreeHashesTheExecutableBitOfAnUntrackedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no executable bit")
	}
	t.Parallel()
	repo, _ := committedFixture(t, map[string]string{"a": "a\n"})
	testutil.Write(t, repo, "run.sh", "#!/bin/sh\n")
	before := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(before.OK))
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(repo, "run.sh"), 0o755)))
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, before.Status)))
}

// committedFixture is a new repository whose first commit holds files.
func committedFixture(t *testing.T, files map[string]string) (string, func(args ...string) string) {
	t.Helper()
	repo := t.TempDir()
	git := gitFixture(t, repo)
	testutil.WriteTree(t, repo, files)
	git("add", ".")
	git("commit", "--quiet", "-m", "first")
	return repo, git
}

// nestedRepoFixture is a committed repository holding lib, a repository of its
// own with one file and no commit yet.
func nestedRepoFixture(t *testing.T) (repo, lib string, libGit func(args ...string) string) {
	t.Helper()
	repo, _ = committedFixture(t, map[string]string{"f": "a\n"})
	lib = filepath.Join(repo, "lib")
	qt.Assert(t, qt.IsNil(os.MkdirAll(lib, 0o750)))
	libGit = gitFixture(t, lib)
	testutil.Write(t, lib, "in.txt", "a\n")
	return repo, lib, libGit
}

// submoduleFixture is a new repository with a one-commit submodule added at
// sub and nothing committed yet.
func submoduleFixture(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	sub, _ := committedFixture(t, map[string]string{"f": "a\n"})
	repo := t.TempDir()
	git := gitFixture(t, repo)
	git("-c", "protocol.file.allow=always", "submodule", "add", "--quiet", sub, "sub")
	return repo, git
}

// readTreeOK reads repo under a deadline, so a read that recurses fails
// instead of hanging, and requires a readable tree.
func readTreeOK(t *testing.T, repo string) State {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got := ReadTree(ctx, repo)
	qt.Assert(t, qt.IsTrue(got.OK), qt.Commentf("tree unreadable"))
	return got
}

// writeRawRecord puts body where root's result record lives and returns the
// path.
func writeRawRecord(t *testing.T, root, body string) string {
	t.Helper()
	path, err := Path(env.Env(os.Environ()), Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(path), 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(body), 0o600)))
	return path
}

func TestReadTreeDoesNotRunGITExternalDiff(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "note", "a")
	testutil.CommitAll(t, root)
	if err := os.WriteFile(filepath.Join(root, "note"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(t.TempDir(), "ran")
	diff := filepath.Join(t.TempDir(), "external-diff")
	script := "#!/bin/sh\ntouch -- " + marker + "\n"
	testutil.WriteScript(t, filepath.Dir(diff), filepath.Base(diff), script)
	t.Setenv("GIT_EXTERNAL_DIFF", diff)

	state := ReadTree(t.Context(), root)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Check(t, qt.IsTrue(state.Dirty))
	_, err := os.Stat(marker)
	qt.Assert(t, qt.IsTrue(os.IsNotExist(err)), qt.Commentf("GIT_EXTERNAL_DIFF ran"))
}

func TestHashChangedRejectsEscapingPaths(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		path string
		ok   bool
	}{
		{path: "dir/a", ok: true},
		{path: "../secret", ok: false},
		{path: "/etc/passwd", ok: false},
		{path: ".", ok: false},
	} {
		_, ok := hashChanged("", []string{c.path}, func([]byte, ...string) ([]byte, bool) {
			return nil, true
		})
		qt.Check(t, qt.Equals(ok, c.ok), qt.Commentf("path %q", c.path))
	}
}

// One hash-object call for the whole list: a build directory that is not
// gitignored must not cost a git spawn per fifty files.
func TestReadTreeHashesEveryUntrackedFileInOneCall(t *testing.T) {
	repo, _ := committedFixture(t, map[string]string{"keep": "a\n"})
	for i := range 200 {
		testutil.Write(t, repo, filepath.Join("build", strconv.Itoa(i)), "x\n")
	}
	counts := gitShim(t, "--stdin-paths")

	state := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Check(t, qt.IsTrue(state.Dirty))
	qt.Check(t, qt.Equals(counts(), 1), qt.Commentf("one git process for the whole untracked list"))
}

// The bytes of a dirty tree are only needed for a hash, so they must never be
// buffered: one large tracked artifact, modified and unignored, would otherwise
// set the run's memory to the size of its diff.
func TestReadTreeDoesNotBufferFileContent(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 16<<20)
	repo, _ := committedFixture(t, map[string]string{"artifact": string(big)})
	testutil.Write(t, repo, "artifact", string(big)+"y")

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	state := ReadTree(t.Context(), repo)
	runtime.ReadMemStats(&after)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Check(t, qt.IsTrue(state.Dirty))
	grew := after.TotalAlloc - before.TotalAlloc
	qt.Check(t, qt.IsTrue(grew < uint64(len(big))/2), qt.Commentf("read allocated %d bytes for a %d-byte file", grew, len(big)))
}

// gitShim puts a git first on PATH that records its argv and runs the real
// one, and returns how many calls named the given subcommand.
func gitShim(t *testing.T, subcommand string) func() int {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("no git to shim: %v", err)
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + calls + "\nexec " + gitPath + " \"$@\"\n"
	testutil.WriteScript(t, dir, "git", script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		data, _ := os.ReadFile(filepath.Clean(calls))
		n := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			if strings.Contains(line, subcommand) {
				n++
			}
		}
		return n
	}
}

// A path with a newline cannot be a line of a --stdin-paths list, so it goes
// through argv; the exit status still decides, and neither call is skipped.
func TestHashChangedSendsNewlinePathsThroughArgv(t *testing.T) {
	t.Parallel()
	var calls [][]string
	_, ok := hashChanged("", []string{"new\nline", "plain"}, func(_ []byte, args ...string) ([]byte, bool) {
		calls = append(calls, args)
		return []byte("x"), true
	})
	qt.Assert(t, qt.IsTrue(ok))
	qt.Assert(t, qt.HasLen(calls, 2))
	qt.Check(t, qt.DeepEquals(calls[0], []string{"hash-object", "--no-filters", "--stdin-paths"}))
	qt.Check(t, qt.DeepEquals(calls[1], []string{"hash-object", "--no-filters", "--", "new\nline"}))
}

func TestWorktreePathRejectsEscape(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.IsTrue(worktreePath("ok.txt")))
	qt.Check(t, qt.IsTrue(worktreePath("dir/ok.txt")))
	qt.Check(t, qt.IsFalse(worktreePath("/etc/passwd")))
	qt.Check(t, qt.IsFalse(worktreePath("../outside")))
	qt.Check(t, qt.IsFalse(worktreePath("foo/../../etc/passwd")))
	qt.Check(t, qt.IsFalse(worktreePath("")))
	qt.Check(t, qt.IsFalse(worktreePath(".")))
}

func TestStateDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	fallback := filepath.Join(home, ".local", "state")
	abs := t.TempDir()
	for _, c := range []struct {
		xdg  string
		set  bool
		want string
	}{
		{xdg: abs, set: true, want: abs},
		{xdg: "relative", set: true, want: fallback},
		{set: false, want: fallback},
	} {
		if c.set {
			t.Setenv("XDG_STATE_HOME", c.xdg)
		} else {
			t.Setenv("XDG_STATE_HOME", "")
			qt.Assert(t, qt.IsNil(os.Unsetenv("XDG_STATE_HOME")))
		}
		got, err := StateDir(env.Env(os.Environ()))
		qt.Assert(t, qt.IsNil(err), qt.Commentf("xdg=%q set=%v", c.xdg, c.set))
		qt.Check(t, qt.Equals(got, c.want), qt.Commentf("xdg=%q set=%v", c.xdg, c.set))
	}
}

func TestCanonical(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	qt.Assert(t, qt.IsNil(os.Symlink(root, link)))
	missing := filepath.Join(root, "gone")
	for _, c := range []struct {
		in, want string
	}{
		{in: link, want: root},
		{in: missing, want: missing},
	} {
		qt.Check(t, qt.Equals(Canonical(c.in), c.want), qt.Commentf("%s", c.in))
	}
}

func TestLoad(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	_, err := Load(env.Env(os.Environ()), root)
	qt.Assert(t, qt.ErrorIs(err, os.ErrNotExist))

	writeRawRecord(t, root, "{")
	_, err = Load(env.Env(os.Environ()), root)
	qt.Assert(t, qt.IsNotNil(err))

	path := writeRawRecord(t, root, `{"schema":2,"head":"abc","status":"def","partial":true,"exit":1}`)
	got, err := Load(env.Env(os.Environ()), root)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(got, Loaded{Schema: 2, Head: "abc", Status: "def", Partial: true, Exit: 1, Path: path}))
}

func TestVerdict(t *testing.T) {
	t.Parallel()
	ok := State{Head: "h", Status: "s", OK: true}
	for _, tc := range []struct {
		name    string
		schema  int
		head    string
		status  string
		partial bool
		exit    int
		state   State
		fresh   bool
		reason  string
	}{
		{name: "fresh", schema: Schema, head: "h", status: "s", state: ok, fresh: true},
		{name: "unreadable tree", schema: Schema, head: "h", status: "s", state: State{}, reason: "stale"},
		{name: "old schema", schema: Schema - 1, head: "h", status: "s", state: ok, reason: "stale"},
		{name: "moved head", schema: Schema, head: "x", status: "s", state: ok, reason: "stale"},
		{name: "edited tree", schema: Schema, head: "h", status: "x", state: ok, reason: "stale"},
		{name: "stale wins over failed", schema: Schema, head: "x", status: "s", exit: 1, state: ok, reason: "stale"},
		{name: "failed wins over partial", schema: Schema, head: "h", status: "s", exit: 2, partial: true, state: ok, reason: "failed"},
		{name: "partial", schema: Schema, head: "h", status: "s", partial: true, state: ok, reason: "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fresh, reason := Verdict(tc.schema, tc.head, tc.status, tc.partial, tc.exit, tc.state)
			qt.Check(t, qt.Equals(fresh, tc.fresh))
			qt.Check(t, qt.Equals(reason, tc.reason))
		})
	}
}

func TestReadPathsCoversRawRecords(t *testing.T) {
	t.Parallel()
	// A raw record's path follows its header, a deletion has nothing left to
	// hash, and every untracked path is hashed.
	worktree := ":100644 100644 aaa bbb M\x00edit\x00:100644 100644 aaa 000 D\x00gone\x00:000000 100644 000 aaa A\x00added\x00"
	paths, submodules := readPaths([]byte(worktree), []byte("c\x00"))
	qt.Assert(t, qt.DeepEquals(paths, []string{"edit", "added", "c"}))
	qt.Assert(t, qt.HasLen(submodules, 0))
}

func TestAppendDurationsKeepsTheNewest(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	for i := range maxSamples + 3 {
		qt.Assert(t, qt.IsNil(AppendDurations(env.Env(os.Environ()), root, map[string]int64{"test": int64(i)})))
	}
	got := LoadDurations(env.Env(os.Environ()), root)["test"]
	qt.Check(t, qt.HasLen(got, maxSamples))
	qt.Check(t, qt.Equals(got[len(got)-1], int64(maxSamples+2)))
}

// A dirty submodule is one raw diff-files line whose ids do not move as its
// files do, and hash-object cannot hash a directory. Its own tree has to be
// read instead, even where .gitmodules asks git to ignore it.
func TestReadTreeFollowsADirtySubmodule(t *testing.T) {
	t.Parallel()
	repo, git := submoduleFixture(t)
	git("config", "-f", ".gitmodules", "submodule.sub.ignore", "all")
	git("add", ".gitmodules")
	git("commit", "--quiet", "-m", "first")

	testutil.Write(t, repo, "sub/f", "b\n")
	dirty := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(dirty.OK), qt.Commentf("a dirty submodule left the tree unreadable"))
	qt.Check(t, qt.IsTrue(dirty.Dirty))

	testutil.Write(t, repo, "sub/f", "c\n")
	again := ReadTree(t.Context(), repo)
	qt.Check(t, qt.Not(qt.Equals(again.Status, dirty.Status)), qt.Commentf("an edit inside the submodule did not move the hash"))

	testutil.Write(t, repo, "sub/new", "u\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, again.Status)), qt.Commentf("an untracked file inside the submodule did not move the hash"))
}

// submodule.sub.ignore=all hides a staged submodule bump from git's own
// diff-index; the status hash must still move, or skipUnchanged and `gate
// record` report the pass from before the bump.
func TestReadTreeSeesAStagedSubmoduleBumpAndRefusesAnUnreadableOne(t *testing.T) {
	t.Parallel()
	repo, git := submoduleFixture(t)
	git("config", "submodule.sub.ignore", "all")
	git("commit", "--quiet", "-m", "first")
	clean := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(clean.OK))

	inner := gitFixture(t, filepath.Join(repo, "sub"))
	testutil.Write(t, repo, "sub/f", "b\n")
	inner("commit", "--quiet", "-a", "-m", "bump")
	git("add", "sub")
	staged := ReadTree(t.Context(), repo)
	qt.Check(t, qt.Not(qt.Equals(staged.Status, clean.Status)), qt.Commentf("a staged submodule bump left the hash alone"))

	// A submodule the outer read cannot hash makes the whole tree unreadable.
	testutil.Write(t, repo, "sub/secret", "x\n")
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(repo, "sub", "secret"), 0)))
	qt.Check(t, qt.IsTrue(ReadTree(t.Context(), repo).Unreadable), qt.Commentf("an unreadable submodule hashed as empty"))
}

func TestRead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	_, err := Read(env.Env(os.Environ()), root)
	qt.Assert(t, qt.ErrorIs(err, os.ErrNotExist))

	body := []byte(`{"schema":3,"head":"h"}`)
	writeRawRecord(t, root, string(body))
	got, err := Read(env.Env(os.Environ()), root)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(got, body))
}

func TestRecordPathsFailWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	qt.Assert(t, qt.IsNil(os.Unsetenv("HOME")))
	qt.Assert(t, qt.IsNil(os.Unsetenv("XDG_STATE_HOME")))
	root := t.TempDir()
	_, err := Path(env.Env(os.Environ()), root)
	qt.Assert(t, qt.IsNotNil(err))
	_, err = Read(env.Env(os.Environ()), root)
	qt.Assert(t, qt.IsNotNil(err))
	_, err = Load(env.Env(os.Environ()), root)
	qt.Assert(t, qt.IsNotNil(err))
	qt.Check(t, qt.IsNil(LoadDurations(env.Env(os.Environ()), root)))
	qt.Assert(t, qt.IsNotNil(AppendDurations(env.Env(os.Environ()), root, map[string]int64{"g": 1})))
}

func TestLoadDurationsIgnoresUnreadableHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	qt.Check(t, qt.IsNil(LoadDurations(env.Env(os.Environ()), root)))
	qt.Assert(t, qt.IsNil(AppendDurations(env.Env(os.Environ()), root, nil)))
	path, err := Path(env.Env(os.Environ()), Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	dpath := strings.TrimSuffix(path, ".json") + ".durations.json"
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(dpath), 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(dpath, []byte("{"), 0o600)))
	qt.Check(t, qt.IsNil(LoadDurations(env.Env(os.Environ()), root)))
}

func TestAppendDurationsReportsUnwritableState(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	qt.Assert(t, qt.IsNil(os.WriteFile(blocked, []byte("x"), 0o600)))
	t.Setenv("XDG_STATE_HOME", blocked)
	qt.Assert(t, qt.IsNotNil(AppendDurations(env.Env(os.Environ()), t.TempDir(), map[string]int64{"g": 1})))

	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	root := t.TempDir()
	path, err := Path(env.Env(os.Environ()), Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	dpath := strings.TrimSuffix(path, ".json") + ".durations.json"
	qt.Assert(t, qt.IsNil(os.MkdirAll(dpath, 0o700)))
	qt.Assert(t, qt.IsNotNil(AppendDurations(env.Env(os.Environ()), root, map[string]int64{"g": 1})))
}

func TestReadTreeUnreadable(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(ReadTree(t.Context(), t.TempDir()), State{}))
	repo := t.TempDir()
	gitFixture(t, repo)
	qt.Check(t, qt.Equals(ReadTree(t.Context(), repo), State{}))
}

func TestReadTreeUnreadableWhenGitQueryFails(t *testing.T) {
	for _, tc := range []struct {
		fail string
		prep func(*testing.T, string, func(...string) string)
	}{
		{fail: "--show-toplevel"},
		{fail: "diff-index"},
		{fail: "diff-files"},
		{fail: "--others"},
		{fail: "--stdin-paths", prep: func(t *testing.T, repo string, _ func(...string) string) {
			testutil.Write(t, repo, "f", "b\n")
		}},
		{fail: "-v"},
		{fail: "-s", prep: func(_ *testing.T, _ string, git func(...string) string) {
			git("update-index", "--skip-worktree", "f")
		}},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			repo, git := committedFixture(t, map[string]string{"f": "a\n"})
			if tc.prep != nil {
				tc.prep(t, repo, git)
			}
			gitFailOn(t, tc.fail)
			qt.Check(t, qt.IsFalse(ReadTree(t.Context(), repo).OK))
		})
	}
}

func gitFailOn(t *testing.T, fail string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("no git to shim: %v", err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = '" + fail + "' ] && exit 1; done\nexec " + gitPath + " \"$@\"\n"
	testutil.WriteScript(t, dir, "git", script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestReadPathsSkipsMalformedAndNamesSubmodules(t *testing.T) {
	t.Parallel()
	worktree := []byte("\x00:100644 160000 aaa bbb M\x00sub\x00Xbad\x00ignored\x00:100644 100644 a b M\x00nopath")
	paths, submodules := readPaths(worktree, nil)
	qt.Assert(t, qt.DeepEquals(submodules, []string{"sub"}))
	qt.Assert(t, qt.HasLen(paths, 0))
}

func TestStagedIDsSkipsMalformedRecords(t *testing.T) {
	t.Parallel()
	in := []byte("\x00no-space\x00one two\x00one two three\x00aa bb \t\x00100644 abc 0\tpath\x00")
	qt.Check(t, qt.DeepEquals(stagedIDs(in), map[string]string{"path": "abc"}))
}

func TestHashIndexFlagsUnreadableWhenGitFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "skip", "x\n")
	verbose := []byte("S skip\x00")
	_, ok := hashIndexFlags(root, verbose, func([]byte, ...string) ([]byte, bool) {
		return nil, false
	})
	qt.Check(t, qt.IsFalse(ok))
	_, ok = hashIndexFlags(root, verbose, func(_ []byte, args ...string) ([]byte, bool) {
		if len(args) > 0 && args[0] == "hash-object" {
			return nil, false
		}
		return []byte("100644 abc 0\tskip\x00"), true
	})
	qt.Check(t, qt.IsFalse(ok))
	_, ok = hashIndexFlags(root, verbose, func(_ []byte, args ...string) ([]byte, bool) {
		if len(args) > 0 && args[0] == "hash-object" {
			return nil, true
		}
		return []byte("100644 abc 0\tskip\x00"), true
	})
	qt.Check(t, qt.IsFalse(ok))
}

func TestHashChangedReportsGitFailure(t *testing.T) {
	t.Parallel()
	_, ok := hashChanged("", []string{"a"}, func([]byte, ...string) ([]byte, bool) {
		return nil, false
	})
	qt.Check(t, qt.IsFalse(ok))
	_, ok = hashChanged("", []string{"has\nnl"}, func([]byte, ...string) ([]byte, bool) {
		return nil, false
	})
	qt.Check(t, qt.IsFalse(ok))
}

// An untracked nested repository lists as a directory and a dangling symlink
// cannot be opened; neither may make the whole tree unreadable.
func TestReadTreeSurvivesNestedReposAndDanglingSymlinks(t *testing.T) {
	dir, _ := committedFixture(t, map[string]string{"data.txt": "x\n"})
	nested := filepath.Join(dir, "nest")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), "git", "-C", nested, "init", "--quiet").Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	st := ReadTree(t.Context(), dir)
	if !st.OK || !st.Dirty {
		t.Fatalf("ReadTree = %+v, want OK and dirty", st)
	}
	if err := os.Remove(filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if again := ReadTree(t.Context(), dir); again.Status == st.Status {
		t.Fatal("a symlink retargeted without changing the tree hash")
	}
}

func TestReadTreeFollowsAnUntrackedNestedRepo(t *testing.T) {
	t.Parallel()
	repo, lib, libGit := nestedRepoFixture(t)
	libGit("add", "in.txt")
	libGit("commit", "--quiet", "-m", "lib")

	before := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(before.OK))
	testutil.Write(t, lib, "in.txt", "b\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, before.Status)), qt.Commentf("an edit inside the nested repo did not move the hash"))
}

func TestReadTreeIgnoresAStatOnlyChange(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	git := gitFixture(t, repo)
	testutil.Write(t, repo, "f", "a\n")
	testutil.Write(t, repo, "x.sh", "a\n")
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(repo, "x.sh"), 0o755)))
	git("add", "f", "x.sh")
	git("commit", "--quiet", "-m", "first")
	clean := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(clean.OK))

	future := time.Now().Add(time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(filepath.Join(repo, "f"), future, future)))
	qt.Assert(t, qt.IsNil(os.Chtimes(filepath.Join(repo, "x.sh"), future, future)))
	touched := ReadTree(t.Context(), repo)
	qt.Check(t, qt.Equals(touched.Status, clean.Status))
	qt.Check(t, qt.IsFalse(touched.Dirty))

	testutil.Write(t, repo, "f", "b\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, clean.Status)))
}

func TestStateDirIgnoresARelativeStateDirEnv(t *testing.T) {
	t.Parallel()
	lookup := func(k string) string {
		return map[string]string{StateDirEnv: "rel", "XDG_STATE_HOME": "/x"}[k]
	}
	dir, err := StateDirFrom(lookup, "/home/u")
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(dir, "/x"))
}

func TestReadTreeCountsAChmodWithUnchangedBytes(t *testing.T) {
	t.Parallel()
	repo, _ := committedFixture(t, map[string]string{"f": "a\n"})
	clean := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(clean.OK))

	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(repo, "f"), 0o755)))
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, clean.Status)))
}

func TestReadTreeFollowsAnUntrackedNestedRepoWithNoCommit(t *testing.T) {
	t.Parallel()
	repo, lib, _ := nestedRepoFixture(t)

	before := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(before.OK))
	testutil.Write(t, lib, "in.txt", "b\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, before.Status)), qt.Commentf("an edit inside a nested repo with no commit did not move the hash"))

	testutil.Write(t, lib, "secret", "x\n")
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(lib, "secret"), 0)))
	qt.Check(t, qt.IsTrue(ReadTree(t.Context(), repo).Unreadable), qt.Commentf("a nested repo with an unreadable file hashed as empty"))
}

// hash-object --stdin-paths C-unquotes a line that starts with a double quote,
// which would hash a different file than the one named.
func TestReadTreeHashesAFileNamedWithALeadingQuote(t *testing.T) {
	t.Parallel()
	repo, _ := committedFixture(t, map[string]string{"f": "a\n"})
	testutil.Write(t, repo, `"a"`, "one\n")
	testutil.Write(t, repo, "a", "other\n")

	before := ReadTree(t.Context(), repo)
	qt.Assert(t, qt.IsTrue(before.OK))
	testutil.Write(t, repo, `"a"`, "two\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, before.Status)), qt.Commentf("an edit to a file named \"a\" did not move the hash"))
}

func TestReadTreeSeesAnEmptyIntentToAddFile(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"f": "a\n"})
	clean := ReadTree(t.Context(), repo)
	testutil.Write(t, repo, "n", "")
	git("add", "-N", "n")

	empty := ReadTree(t.Context(), repo)
	qt.Check(t, qt.IsTrue(empty.Dirty))
	qt.Check(t, qt.Not(qt.Equals(empty.Status, clean.Status)))
	testutil.Write(t, repo, "n", "x\n")
	qt.Check(t, qt.Not(qt.Equals(ReadTree(t.Context(), repo).Status, empty.Status)))
}

// A flagged gitlink that is a symlink to the repository top is a link, not a
// submodule: reading it as one would recurse.
func TestReadTreeFlaggedGitlinkSymlinkToTop(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"f": "a\n"})
	git("update-index", "--add", "--cacheinfo", "160000,"+git("rev-parse", "HEAD")+",sub")
	qt.Assert(t, qt.IsNil(os.Symlink(".", filepath.Join(repo, "sub"))))
	git("update-index", "--assume-unchanged", "sub")
	git("commit", "--quiet", "-m", "second")

	readTreeOK(t, repo)
}

// A same-size edit whose stat still matches the index entry is caught only by
// git's racy-clean check, which compares entries against the index file's own
// mtime: the scratch copy must keep it.
func TestTreeIDDirtySeesARacilyCleanEdit(t *testing.T) {
	t.Parallel()
	repo, git := committedFixture(t, map[string]string{"edit": "a\n"})
	git("config", "core.trustctime", "false")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	path := filepath.Join(repo, "edit")
	qt.Assert(t, qt.IsNil(os.Chtimes(path, at, at)))
	git("update-index", "--refresh")
	testutil.Write(t, repo, "edit", "b\n")
	qt.Assert(t, qt.IsNil(os.Chtimes(path, at, at)))
	index := filepath.Join(repo, ".git", "index")
	qt.Assert(t, qt.IsNil(os.Chtimes(index, at, at)))

	dirty := TreeID(t.Context(), repo, true)
	git("add", "-A")
	git("commit", "--quiet", "-m", "second")
	qt.Check(t, qt.Equals(dirty, git("rev-parse", "HEAD^{tree}")))
}

// A GIT_DIR naming another repository does not decide what gate records.
func TestReadTreeIgnoresAnotherRepositorysGitDir(t *testing.T) {
	t.Parallel()
	repos := make([]string, 2)
	for i := range repos {
		repos[i] = t.TempDir()
		testutil.Git(t, repos[i], "init", "--quiet")
		testutil.Git(t, repos[i], "commit", "--quiet", "--allow-empty", "-m", strconv.Itoa(i))
	}
	ctx := env.With(t.Context(), append(env.Env(os.Environ()),
		"GIT_DIR="+filepath.Join(repos[1], ".git"), "GIT_WORK_TREE="+repos[1]))
	qt.Check(t, qt.Equals(ReadTree(ctx, repos[0]).Head, testutil.Git(t, repos[0], "rev-parse", "HEAD")))
}

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// emptyTreeStatus is SHA-256 of no bytes: empty porcelain status plus an empty diff.
const emptyTreeStatus = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// TestMain points the three directories a run writes to at scratch copies for
// the whole package: a suite must never write into the operator's own, and
// pinning them here is what lets a test run in parallel -- t.Setenv would
// otherwise be the only way to isolate one, and that forbids t.Parallel.
// CI markers are cleared for the same reason: a suite run in CI must not turn
// on stream mode for tests that assert the default output.
func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

// runSuite owns the scratch directory so a panic during setup, or a SIGINT or
// SIGTERM mid-run (a timeout, a cancelled gate), still removes it: os.Exit in
// TestMain would skip a defer.
func runSuite(m *testing.M) int {
	dir, err := packageScratch(env.Env(os.Environ()), "gate-suite-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig, _ := (<-sigs).(syscall.Signal)
		_ = os.RemoveAll(dir)
		os.Exit(128 + int(sig))
	}()
	// A suite on a loaded host must not sit in the load wait, or have its
	// overlap tests serialised by the load-aware jobs default.
	if err := os.Setenv(loadWaitOffEnv, "1"); err != nil {
		panic(err)
	}
	lockPoll = 10 * time.Millisecond
	loadForJobs = func() (float64, int) { return 0, 1 }
	// Parallel tests running in the package directory would otherwise all
	// queue on one workspace lock; listing this checkout as an enclosing
	// gate's root skips it, as it is when the suite runs under gate. The lock
	// tests clear it themselves.
	if err := os.Setenv(activeRootsVar, lockKey(context.Background(), ".", "")+"\n"+dir); err != nil {
		panic(err)
	}
	// XDG_CACHE_HOME below would move go's default build cache and make
	// every child go command rebuild the standard library cold.
	if os.Getenv("GOCACHE") == "" {
		if out, err := exec.CommandContext(context.Background(), "go", "env", "GOCACHE").Output(); err == nil {
			if err := os.Setenv("GOCACHE", strings.TrimSpace(string(out))); err != nil {
				panic(err)
			}
		}
	}
	if cache, err := os.UserCacheDir(); err == nil && os.Getenv("GOLANGCI_LINT_CACHE") == "" {
		if err := os.Setenv("GOLANGCI_LINT_CACHE", filepath.Join(cache, "golangci-lint")); err != nil {
			panic(err)
		}
	}
	for k, v := range map[string]string{
		"XDG_STATE_HOME":  filepath.Join(dir, "state"),
		"XDG_CONFIG_HOME": filepath.Join(dir, "config"),
		"XDG_CACHE_HOME":  filepath.Join(dir, "cache"),
		"TMPDIR":          filepath.Join(dir, "tmp"),
		// GATE_TMPDIR is where each run makes the temp dir its children
		// share, and what the startup sweep reads. Pointed at the scratch
		// tree so a suite never sweeps the operator's real /var/tmp.
		"GATE_TMPDIR": filepath.Join(dir, "tmp"),
	} {
		if err := os.MkdirAll(v, 0o700); err != nil {
			panic(err)
		}
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	// `canon` on PATH would add a convention gate to every fixture, so a run
	// here would do more than one in CI and depend on a host tool.
	userConfig := filepath.Join(dir, "config", "gate", "config.toml")
	if err := os.MkdirAll(filepath.Dir(userConfig), 0o700); err != nil {
		panic(err)
	}
	if err := os.WriteFile(userConfig, []byte("[detect]\nexclude = [\"canon\"]\n"), 0o600); err != nil {
		panic(err)
	}
	for _, k := range []string{"CI", "GITHUB_ACTIONS", stored.StateDirEnv, partialFileVar} {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	return m.Run()
}

// packageScratch makes a directory under TMPDIR, or /var/tmp when TMPDIR is
// unset. os.MkdirTemp("", ...) would land on /tmp, which is tmpfs here.
func packageScratch(e env.Env, pattern string) (string, error) {
	base := e.Getenv("TMPDIR")
	if base == "" {
		base = "/var/tmp"
	}
	return os.MkdirTemp(base, pattern)
}

// committedRepo is a repository at root with every file committed, under a
// git config that cannot reach the developer's own.
func committedRepo(t *testing.T, root string) {
	t.Helper()
	testutil.CommitAll(t, root)
}

func readRecord(t *testing.T, root string) record {
	t.Helper()
	path, err := stored.Path(testEnv(t), stored.Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	data, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err))
	var rec record
	qt.Assert(t, qt.IsNil(json.Unmarshal(data, &rec)))
	return rec
}

func TestPackageScratchHonoursTMPDIR(t *testing.T) {
	t.Parallel()
	want := t.TempDir()
	setenv(t, "TMPDIR", want)
	dir, err := packageScratch(testEnv(t), "gate-state-")
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	qt.Assert(t, qt.Equals(filepath.Dir(dir), want))
}

func TestPackageScratchAvoidsTmpWhenTMPDIRUnset(t *testing.T) {
	t.Parallel()
	setenv(t, "TMPDIR", "")
	dir, err := packageScratch(testEnv(t), "gate-state-")
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	qt.Assert(t, qt.Equals(filepath.Dir(dir), "/var/tmp"))
}

// Not parallel: it is the one test that reads its whole results directory for
// temp files that should have been renamed away, so it needs a directory no
// concurrent test is writing into.
func TestRunWritesARecordForTheHeadItTested(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "build:\n\ttrue\n\ntest:\n\texit 3\n", "", false)
	committedRepo(t, root)
	head := testutil.Git(t, root, "rev-parse", "HEAD")

	stdout, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(2)))
	qt.Check(t, qt.Not(qt.StringContains(stdout, `"schema"`)), qt.Commentf("the record reached stdout"))

	rec := readRecord(t, root)
	qt.Check(t, qt.Equals(rec.Schema, recordSchema))
	qt.Check(t, qt.Equals(rec.Root, stored.Canonical(root)))
	qt.Check(t, qt.Equals(rec.Head, head))
	qt.Check(t, qt.IsFalse(rec.Dirty))
	qt.Check(t, qt.Equals(rec.Status, emptyTreeStatus))
	qt.Check(t, qt.IsFalse(rec.Partial))
	qt.Check(t, qt.Equals(rec.Exit, 2))
	qt.Check(t, qt.IsTrue(!rec.Finished.Before(rec.Started)))
	qt.Assert(t, qt.HasLen(rec.Gates, 2))
	qt.Check(t, qt.Equals(rec.Gates[0].Name, "build"))
	qt.Check(t, qt.Equals(rec.Gates[0].Status, "ok"))
	qt.Check(t, qt.Equals(rec.Gates[1].Status, "fail"))
	qt.Check(t, qt.Equals(*rec.Gates[1].Code, 2))
	qt.Check(t, qt.IsTrue(rec.Gates[1].Log != ""))

	// A later, narrower run over a dirty tree replaces it and says both.
	testutil.Write(t, root, "untracked", "x")
	_, _, code = runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	rec = readRecord(t, root)
	qt.Check(t, qt.IsTrue(rec.Dirty))
	qt.Check(t, qt.Not(qt.Equals(rec.Status, emptyTreeStatus)))
	qt.Check(t, qt.IsTrue(rec.Partial))
	qt.Check(t, qt.Equals(rec.Exit, 0))
	qt.Check(t, qt.HasLen(rec.Gates, 1))

	leftovers, _ := filepath.Glob(filepath.Join(getenv(t, "XDG_STATE_HOME"), "gate", "results", ".record-*"))
	qt.Check(t, qt.HasLen(leftovers, 0), qt.Commentf("a temp file survived the rename"))
}

// A command the caller named has no project, and outside a repository there is
// no HEAD for a record to be true of.
func TestNoRecordWithoutAProjectHead(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	setenv(t, "XDG_STATE_HOME", state)
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")

	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))
	_, err := os.Stat(filepath.Join(state, "gate"))
	qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
}

// A command the caller named is not a project run, even inside a repository
// that has a HEAD. The record would otherwise claim that command was the gate.
func TestDirectCommandWritesNoRecord(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	setenv(t, "XDG_STATE_HOME", state)
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)

	_, _, code := runGateTest(t, "-C", root, "true")
	qt.Assert(t, qt.Equals(code, Success))
	_, err := os.Stat(filepath.Join(state, "gate"))
	qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
}

// A named command that is the project's whole CI is a full pass: the record is
// fresh, not partial.
func TestNamedWholeCIWritesAFullRecord(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	// Only make on PATH: a convention gate for a tool the host has (canon)
	// would join the bare run and make this a partial pass.
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "check:\n\t@:\n")
	committedRepo(t, root)
	pathWith(t, "make", "git")

	_, stderr, code := runGateTest(t, "-C", root, "make", "check")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("%q", stderr))
	qt.Check(t, qt.IsFalse(readRecord(t, root).Partial))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success))
}

// `make check` that only a catch-all rule answers is not the project's CI, so
// the pass is partial.
func TestNamedAggregateTheProjectLacksWritesAPartialRecord(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\tfalse\n%:\n\ttrue\n")
	committedRepo(t, root)

	_, _, code := runGateTest(t, "-C", root, "make", "check")
	qt.Assert(t, qt.Equals(code, Success))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
}

// Two dirty trees at one HEAD must not share a hash. A clean tree is the hash
// of empty status and an empty diff; an untracked file, and a second content
// for that file, each move it.
func TestTreeHashDistinguishesDirtyTrees(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "README", "x\n")
	committedRepo(t, root)

	clean := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(clean.OK))
	qt.Check(t, qt.Equals(clean.Status, emptyTreeStatus))

	testutil.Write(t, root, "note", "hello\n")
	one := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(one.OK))
	qt.Check(t, qt.IsTrue(one.Dirty))
	qt.Check(t, qt.Equals(one.Head, clean.Head))
	qt.Check(t, qt.Equals(one.Status, specStatus(t, root)))
	qt.Check(t, qt.Not(qt.Equals(one.Status, emptyTreeStatus)))
	idCmd := exec.CommandContext(testCtx(t), "git", "-C", root, "-c", "core.fsmonitor=", "hash-object", "--", "note") //nolint:gosec // fixed git arguments against the temp repo
	idCmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	idOut, err := idCmd.Output()
	qt.Assert(t, qt.IsNil(err))
	absent := exec.CommandContext(testCtx(t), "git", "-C", root, "cat-file", "-e", strings.TrimSpace(string(idOut))) //nolint:gosec // fixed git arguments against the temp repo
	absent.Env = idCmd.Env
	qt.Check(t, qt.IsNotNil(absent.Run()), qt.Commentf("hash-object -w wrote the untracked blob"))

	testutil.Write(t, root, "note", "other\n")
	two := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(two.OK))
	qt.Check(t, qt.Not(qt.Equals(two.Status, one.Status)))

	if err := os.Mkdir(filepath.Join(root, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "sub/a", "a\n")
	dir := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(dir.OK))
	testutil.Write(t, root, "sub/a", "b\n")
	changed := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(changed.OK))
	qt.Check(t, qt.Not(qt.Equals(changed.Status, dir.Status)))
	qt.Check(t, qt.Equals(changed.Status, specStatus(t, root)))
}

// specStatus is the hash a reader recomputes independently: the raw staged
// diff, the raw worktree diff, the untracked list, then hash-object output for
// every file those name. It does not call statusHash or readPaths.
func specStatus(t *testing.T, root string) string {
	t.Helper()
	git := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(testCtx(t), "git", append([]string{"-C", root, "-c", "core.fsmonitor="}, args...)...) //nolint:gosec // test repository commands are fixed git operations
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		out, err := cmd.Output()
		qt.Assert(t, qt.IsNil(err))
		return out
	}
	staged := git("diff-index", "--cached", "--raw", "-z", "HEAD", "--", ".")
	worktree := git("diff-files", "--raw", "-z", "--", ".")
	untracked := git("ls-files", "-z", "--others", "--exclude-standard", "--", ".")
	files := rawPaths(worktree)
	for f := range bytes.SplitSeq(untracked, []byte{0}) {
		if len(f) > 0 {
			files = append(files, string(f))
		}
	}
	var blobs []byte
	if len(files) > 0 {
		blobs = git(append([]string{"hash-object", "--no-filters", "--"}, files...)...)
	}
	sum := sha256.New()
	_, _ = sum.Write(staged)
	_, _ = sum.Write(worktree)
	_, _ = sum.Write(untracked)
	_, _ = sum.Write(blobs)
	return hex.EncodeToString(sum.Sum(nil))
}

// rawPaths is the path at the end of every raw-diff record, and the second
// path too where the record describes a rename or copy.
func rawPaths(raw []byte) []string {
	fields := bytes.Split(raw, []byte{0})
	var paths []string
	for i := 0; i < len(fields); i++ {
		header := fields[i]
		if !bytes.HasPrefix(header, []byte(":")) || i+1 >= len(fields) {
			continue
		}
		i++
		if !bytes.HasSuffix(header, []byte("D")) {
			paths = append(paths, string(fields[i]))
		}
	}
	return paths
}

func assertCurrentTree(t *testing.T, js, head, status string, dirty bool) {
	t.Helper()
	var got struct {
		Current struct {
			Head   string `json:"head"`
			Status string `json:"status"`
			Dirty  bool   `json:"dirty"`
		} `json:"current"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &got)), qt.Commentf("stdout = %q", js))
	qt.Check(t, qt.Equals(got.Current.Head, head))
	qt.Check(t, qt.Equals(got.Current.Status, status))
	qt.Check(t, qt.Equals(got.Current.Dirty, dirty))
}

func assertRecordView(t *testing.T, js string, fresh bool, reason string) {
	t.Helper()
	var got struct {
		Fresh  bool    `json:"fresh"`
		Reason *string `json:"reason"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &got)), qt.Commentf("stdout = %q", js))
	qt.Check(t, qt.Equals(got.Fresh, fresh))
	if reason == "" {
		qt.Check(t, qt.IsNil(got.Reason))
		return
	}
	qt.Assert(t, qt.IsNotNil(got.Reason))
	qt.Check(t, qt.Equals(*got.Reason, reason))
}

func TestRecordReportsAFreshPass(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)
	head := testutil.Git(t, root, "rev-parse", "HEAD")

	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))

	stdout, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Equals(stderr, ""))
	state := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Check(t, qt.Equals(state.Head, head))
	qt.Check(t, qt.StringContains(stdout, state.Head))
	qt.Check(t, qt.StringContains(stdout, state.Status))

	qt.Check(t, qt.Not(qt.StringContains(stdout, "fresh")))

	js, stderr, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	var rec record
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &rec)), qt.Commentf("stdout = %q", js))
	qt.Check(t, qt.Equals(rec.Schema, recordSchema))
	qt.Check(t, qt.Equals(rec.Head, state.Head))
	qt.Check(t, qt.Equals(rec.Status, state.Status))
	qt.Check(t, qt.Equals(rec.Exit, 0))
	qt.Check(t, qt.IsFalse(rec.Dirty))
	assertRecordView(t, js, true, "")
	assertCurrentTree(t, js, state.Head, state.Status, false)
	var view struct {
		Head string `json:"head"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &view)))
	qt.Check(t, qt.Equals(view.Head, state.Head))
}

func TestRecordSaysPartialAfterANamedRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\ttrue\n\ntest:\n\ttest -d .\n")
	committedRepo(t, root)

	_, _, code := runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	rec := readRecord(t, root)
	qt.Assert(t, qt.IsTrue(rec.Partial))
	qt.Assert(t, qt.Equals(rec.Exit, 0))
	state := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Assert(t, qt.Equals(rec.Head, state.Head))
	qt.Assert(t, qt.Equals(rec.Status, state.Status))

	stdout, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.Equals(stderr, "gate: result record partial: only build ran; run `gate`\n"))
	qt.Check(t, qt.StringContains(stdout, "partial  true"))

	js, stderr, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.Equals(stderr, "gate: result record partial: only build ran; run `gate`\n"))
	var got record
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &got)), qt.Commentf("stdout = %q", js))
	qt.Check(t, qt.IsTrue(got.Partial))
	qt.Check(t, qt.Equals(got.Exit, 0))
	assertRecordView(t, js, false, "partial")
}

// A passing partial run proves less than the full pass already on record for
// this tree, so it leaves that record alone.
func TestPartialPassKeepsAFreshFullPassRecord(t *testing.T) {
	t.Parallel()
	root := project(t, "build:\n\ttrue\n\ntest:\n\ttest -d .\n", "", true)

	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))
	// A full pass that holds the named gate answers for it without running.
	stdout, _, code := runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "gate: ok (unchanged since "), qt.Commentf("stdout = %q", stdout))
	_, _, code = runGateTest(t, "-C", root, "--force", "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	rec := readRecord(t, root)
	qt.Check(t, qt.IsFalse(rec.Partial))
	qt.Check(t, qt.HasLen(rec.Gates, 2))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success))
}

// A .env that links to a file above its directory (a monorepo package sharing
// one) is still part of the fingerprint.
func TestDotenvFilesHashesALinkLeavingItsDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pkg := filepath.Join(root, "pkg")
	testutil.Write(t, root, "shared.env", "A=1\n")
	testutil.Write(t, pkg, "keep", "x")
	qt.Assert(t, qt.IsNil(os.Symlink("../shared.env", filepath.Join(pkg, ".env"))))
	got := dotenvFiles(testCtx(t), []gateSpec{{dir: pkg}, {dir: pkg}}, root, nil)
	qt.Check(t, qt.HasLen(got, 1))
}

// A run lists git's ignored files once: a later fingerprint of the same run
// hashes from the listing taken at its start.
func TestDotenvFilesReusesTheRunsIgnoredListing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".gitignore", "pkg/.env\n")
	testutil.Write(t, root, "pkg/keep", "x")
	committedRepo(t, root)

	listing := &ignoredListing{}
	qt.Assert(t, qt.HasLen(dotenvFiles(testCtx(t), nil, root, listing), 0))
	testutil.Write(t, root, "pkg/.env", "A=1\n")
	qt.Check(t, qt.HasLen(dotenvFiles(testCtx(t), nil, root, listing), 0))
	qt.Check(t, qt.HasLen(dotenvFiles(testCtx(t), nil, root, nil), 1))
}

// A carry that read the record before a newer run saved must not overwrite it.
func TestCarryRecordSkipsTheWriteWhenANewerRunSaved(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "build:\n\ttrue\n", "", true)
	_, _, code := runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))

	carried := readRecord(t, root)
	carried.Head = "old"
	newer := carried
	newer.Finished = carried.Finished.Add(time.Second)
	e := env.From(testCtx(t))
	qt.Assert(t, qt.IsNil(writeRecord(e, newer)))

	carryRecord(testCtx(t), e, &carried, stored.ReadTree(testCtx(t), root), true, io.Discard)
	qt.Check(t, qt.Equals(readRecord(t, root).Head, "old"))
	qt.Check(t, qt.IsTrue(readRecord(t, root).Finished.Equal(newer.Finished)))
}

func TestCarryRecordReportsWriteError(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "build:\n\ttrue\n", "", true)
	_, _, code := runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))

	carried := readRecord(t, root)
	carried.Head = "old"
	blocker := filepath.Join(t.TempDir(), "file")
	qt.Assert(t, qt.IsNil(os.WriteFile(blocker, nil, 0o600)))
	setenv(t, "XDG_STATE_HOME", filepath.Join(blocker, "state"))
	var stderr strings.Builder
	carryRecord(testCtx(t), env.From(testCtx(t)), &carried, stored.ReadTree(testCtx(t), root), true, &stderr)
	qt.Check(t, qt.StringContains(stderr.String(), "gate: cannot write the result record:"))
}

// Two named passes over one tree end in one full record, and committing
// that tree carries the record to the new commit.
func TestNamedPassesMergeAndCarryToACommit(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "build:\n\ttrue\n\ntest:\n\ttest -d .\n", "", true)
	testutil.Write(t, root, "new.txt", "x")

	_, _, code := runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Assert(t, qt.IsTrue(readRecord(t, root).Partial))
	_, _, code = runGateTest(t, "-C", root, "run", "test")
	qt.Assert(t, qt.Equals(code, Success))
	rec := readRecord(t, root)
	qt.Check(t, qt.IsFalse(rec.Partial))
	qt.Check(t, qt.HasLen(rec.Gates, 2))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success))

	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "--quiet", "-m", "second")
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success))
	qt.Check(t, qt.Not(qt.Equals(readRecord(t, root).Head, testutil.Git(t, root, "rev-parse", "HEAD"))), qt.Commentf("gate record wrote"))
	// A named run on the committed tree merges into the carried pass.
	_, _, code = runGateTest(t, "-C", root, "--force", "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.IsFalse(readRecord(t, root).Partial))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success))
	stdout, _, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "unchanged since"), qt.Commentf("stdout = %q", stdout))

	// A different tree at the new head is not carried.
	testutil.Write(t, root, "new.txt", "y")
	testutil.Git(t, root, "commit", "--quiet", "-am", "third")
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
}

func TestRecordSaysFailedAfterAFailedRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\texit 3\n")
	committedRepo(t, root)

	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(2)), qt.Commentf("make reports a recipe failure as 2, got %d", code))

	stdout, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Code(2)))
	qt.Check(t, qt.StringContains(stderr, "failed"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "stale")))
	qt.Check(t, qt.StringContains(stdout, "exit"))
	state := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(state.OK))
	qt.Check(t, qt.StringContains(stdout, state.Head))
	qt.Check(t, qt.StringContains(stdout, state.Status))

	// A failing row carries its log path, and named gates get a reuse row.
	qt.Check(t, qt.StringContains(stdout, ".log"), qt.Commentf("stdout = %q", stdout))
	stdout, _, _ = runGateTest(t, "-C", root, "record", "test")
	qt.Check(t, qt.StringContains(stdout, "reuse    no: "), qt.Commentf("stdout = %q", stdout))
	stdout, stderr, code = runGateTest(t, "-C", root, "record", "nosuch")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.Equals(stdout, ""))
	qt.Check(t, qt.StringContains(stderr, "nosuch"))

	js, stderr, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Equals(code, Code(2)))
	qt.Check(t, qt.StringContains(stderr, "failed"))
	assertRecordView(t, js, false, "failed")
}

func TestRecordSaysStaleWhenTheTreeChanges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)

	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))

	testutil.Write(t, root, "note", "x\n")
	stdout, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "stale"))
	qt.Check(t, qt.StringContains(stdout, "head"))

	js, stderr, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "stale"))
	var rec record
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &rec)), qt.Commentf("stdout = %q", js))
	state := stored.ReadTree(testCtx(t), root)
	qt.Check(t, qt.Not(qt.Equals(rec.Status, state.Status)))
	assertRecordView(t, js, false, "stale")
}

// A pass recorded for a dirty tree stays fresh until the tree changes again.
func TestRecordTrustsTheDirtyTreeItRecorded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)
	testutil.Write(t, root, "note", "x\n")

	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))
	_, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
}

func TestRecordStaleWhenHeadOrSchemaDiffer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)
	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))

	rec := readRecord(t, root)
	rec.Head, rec.Tree = "0000000000000000000000000000000000000000", ""
	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
	stdout, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "stale"))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "current")))

	state := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(state.OK))
	js, stderr, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "stale"))
	assertRecordView(t, js, false, "stale")
	assertCurrentTree(t, js, state.Head, state.Status, state.Dirty)
	var view struct {
		Head string `json:"head"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &view)))
	qt.Check(t, qt.Not(qt.Equals(view.Head, state.Head)))

	rec = readRecord(t, root)
	rec.Head = state.Head
	rec.Schema = 1
	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
	js, stderr, code = runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "stale"))
	assertRecordView(t, js, false, "stale")

	rec.Schema = 2
	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
	_, stderr, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "stale"))
}

func TestRecordMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)

	_, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "missing"))

	js, stderr, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.Equals(stderr, "gate: result record missing; run `gate`\n"))
	assertRecordView(t, js, false, "missing")
	qt.Check(t, qt.Not(qt.StringContains(js, `"current"`)))
	var missing struct {
		Schema int `json:"schema"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &missing)))
	qt.Check(t, qt.Equals(missing.Schema, recordSchema))

	after, afterErr, afterCode := runGateTest(t, "-C", root, "record", "--json")
	qt.Check(t, qt.Equals(afterCode, recordNotFresh))
	qt.Check(t, qt.Equals(afterErr, stderr))
	qt.Check(t, qt.Equals(after, js),
		qt.Commentf("record --json must be the same document as --json record"))
}

// A command named directly writes no record, so the reader has nothing to trust.
func TestRecordAfterADirectCommandIsMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)

	_, _, code := runGateTest(t, "-C", root, "true")
	qt.Assert(t, qt.Equals(code, Success))
	_, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
	qt.Check(t, qt.StringContains(stderr, "missing"))
}

func TestRecordHelp(t *testing.T) {
	t.Parallel()
	stdout, _, code := runGateTest(t, "record", "--help")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(stdout, recordHelp))
	qt.Check(t, qt.StringContains(stdout, "schema 3"))
	top, _, topCode := runGateTest(t, "--help")
	qt.Assert(t, qt.Equals(topCode, Success))
	qt.Check(t, qt.StringContains(top, "record"))
}

func TestRecordRefusesAStream(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--ndjson", "record")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "--json record"))

	_, stderr, code = runGateTest(t, "--profile", "record")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "record reads the last one"))
}

// Only the bare word is gate's. A program named record stays reachable.
func TestOnlyBareRecordIsClaimed(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--log", tempLog(t), "record", "--dry-run")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "result record")))

	_, stderr, code = runGateTest(t, "--log", tempLog(t), "--", "record")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "result record")))
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestFailedRerunsOnlyLastFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		makefile string
		setup    func(*testing.T, string)
		wantCode Code
		err      string
		want     []string
		not      []string
	}{
		{
			name:     "missing",
			makefile: "build:\n\ttrue\n\ntest:\n\ttest -d .\n",
			wantCode: InvalidUsage,
			err:      "result record missing",
		},
		{
			name:     "none",
			makefile: "build:\n\ttrue\n\ntest:\n\ttest -d .\n",
			setup: func(t *testing.T, root string) {
				_, _, code := runGateTest(t, "-C", root)
				qt.Assert(t, qt.Equals(code, Success))
			},
			wantCode: InvalidUsage,
			err:      "no failed gates",
		},
		{
			name:     "stale",
			makefile: "build:\n\ttrue\n\ntest:\n\texit 3\n",
			setup: func(t *testing.T, root string) {
				_, _, code := runGateTest(t, "-C", root)
				qt.Assert(t, qt.Equals(code, Code(2)))
				testutil.Write(t, root, "untracked", "x")
			},
			wantCode: Code(2),
			err:      "tree changed since the failed run; running what failed then: test",
			want:     []string{`"name":"test"`},
			not:      []string{`"name":"build"`},
		},
		{
			name:     "stale pass",
			makefile: "build:\n\ttrue\n\ntest:\n\ttest -d .\n",
			setup: func(t *testing.T, root string) {
				_, _, code := runGateTest(t, "-C", root)
				qt.Assert(t, qt.Equals(code, Success))
				testutil.Write(t, root, "untracked", "x")
			},
			wantCode: InvalidUsage,
			err:      "result record stale",
		},
		{
			name:     "fail",
			makefile: "build:\n\ttrue\n\ntest:\n\texit 3\n",
			setup: func(t *testing.T, root string) {
				_, _, code := runGateTest(t, "-C", root)
				qt.Assert(t, qt.Equals(code, Code(2)))
			},
			wantCode: Code(2),
			want:     []string{`"name":"test"`},
			not:      []string{`"name":"build"`},
		},
		{
			name:     "timeout",
			makefile: "build:\n\ttrue\n\ntest:\n\ttest -d .\n",
			setup: func(t *testing.T, root string) {
				_, _, code := runGateTest(t, "-C", root)
				qt.Assert(t, qt.Equals(code, Success))
				rec := readRecord(t, root)
				rec.Gates[1].Status = "timeout"
				qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
			},
			wantCode: Success,
			want:     []string{`"name":"test"`},
			not:      []string{`"name":"build"`},
		},
		{
			name:     "error",
			makefile: "build:\n\ttrue\n\ntest:\n\ttest -d .\n",
			setup: func(t *testing.T, root string) {
				_, _, code := runGateTest(t, "-C", root)
				qt.Assert(t, qt.Equals(code, Success))
				rec := readRecord(t, root)
				rec.Gates[0].Status = "error"
				qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
			},
			wantCode: Success,
			want:     []string{`"name":"build"`},
			not:      []string{`"name":"test"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			setenv(t, "XDG_STATE_HOME", t.TempDir())
			root := project(t, tc.makefile, "", true)
			if tc.setup != nil {
				tc.setup(t, root)
			}
			stdout, stderr, code := runGateTest(t, "-C", root, "--failed", "--ndjson")
			qt.Assert(t, qt.Equals(code, tc.wantCode), qt.Commentf("stderr = %q stdout = %q", stderr, stdout))
			if tc.err != "" {
				qt.Check(t, qt.StringContains(stderr, tc.err))
			}
			for _, s := range tc.want {
				qt.Check(t, qt.StringContains(stdout, s), qt.Commentf("stdout = %q", stdout))
			}
			for _, s := range tc.not {
				qt.Check(t, qt.Not(qt.StringContains(stdout, s)), qt.Commentf("stdout = %q", stdout))
			}
			if tc.wantCode == Code(2) {
				// The rerun merges into the earlier full record of the same tree.
				qt.Check(t, qt.Equals(readRecord(t, root).Exit, 2))
			}
		})
	}
}

// A gate skipped because its need did not pass has no verdict of its own, so
// --failed re-runs it: fixing only the need would otherwise park it forever.
func TestFailedRerunsAGateSkippedByItsNeed(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root, scratch := t.TempDir(), t.TempDir()
	marker, state := filepath.Join(scratch, "smoke-ran"), filepath.Join(scratch, "state")
	qt.Assert(t, qt.IsNil(os.WriteFile(state, []byte("fail"), 0o600)))
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.migrate]\nrun = "+strconvQuote("grep -q ok "+state)+"\n\n[gates.smoke]\nrun = "+strconvQuote("touch "+marker)+"\nneeds = [\"migrate\"]\n")
	committedRepo(t, root)

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(1)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsFalse(exists(marker)), qt.Commentf("smoke ran though its need failed"))

	qt.Assert(t, qt.IsNil(os.WriteFile(state, []byte("ok"), 0o600)))
	_, stderr, code = runGateTest(t, "-C", root, "--failed")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("--failed left the skipped gate unrun: stderr = %q", stderr))
}

// The record is a convenience for other tools, so a run that cannot write one
// still reports the command's own verdict and says what it lost. Here the
// state directory sits under a regular file, which no mkdir can fix.
func TestUnwritableRecordDoesNotMoveTheVerdict(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "file")
	qt.Assert(t, qt.IsNil(os.WriteFile(blocker, nil, 0o600)))
	setenv(t, "XDG_STATE_HOME", filepath.Join(blocker, "state"))

	root := project(t, "", "[gates.x]\nrun = \"exit 3\"\n", true)

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "cannot write the result record"))
}

func TestRecordTextWriteErrorIsFatal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)
	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))

	var stderr bytes.Buffer
	code = runRecord(testCtx(t), &runState{timeout: defaultTimeout}, root, nil, false, errWriter{}, &stderr)
	qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("stderr = %q", stderr.String()))
	qt.Check(t, qt.StringContains(stderr.String(), "cannot write the record"))
}

func unchangedSkipRepo(t *testing.T) (root, marker string) {
	t.Helper()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	marker = filepath.Join(t.TempDir(), "ran")
	root = project(t, "",
		"[gates.g0]\nrun = "+strconvQuote("echo ran >> "+marker)+"\n\n[gates.e2e]\nrun = "+strconvQuote("echo e2e >> "+marker)+"\n", true)
	return root, marker
}

func strconvQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func markerHits(t *testing.T, marker, word string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(marker))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), word)
}

func TestUnchangedTreeSkip(t *testing.T) {
	t.Parallel()
	root, marker := unchangedSkipRepo(t)
	runPassed(t, root)
	qt.Assert(t, qt.Equals(markerHits(t, marker, "ran"), 1))

	stdout := runPassed(t, root)
	qt.Check(t, qt.StringContains(stdout, "gate: ok (unchanged since "))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 1), qt.Commentf("a fresh pass ran again"))
}

func runPassed(t *testing.T, root string, args ...string) string {
	t.Helper()
	stdout, stderr, code := runGateTest(t, append([]string{"-C", root}, args...)...)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	return stdout
}

func mutateRecord(t *testing.T, root string, mutate func(*record)) {
	t.Helper()
	rec := readRecord(t, root)
	mutate(&rec)
	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
}

// mutateRepoPass is mutateRecord for the repository's shared clean pass.
func mutateRepoPass(t *testing.T, root string, mutate func(*record)) {
	t.Helper()
	path, ok := repoPassPath(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(ok))
	rec, err := readRecordAt(path)
	qt.Assert(t, qt.IsNil(err))
	mutate(&rec)
	qt.Assert(t, qt.IsNil(writeRecordAt(path, rec)))
}

func TestWriteRecordAtIfChangedUsesCompactJSONAndKeepsSamePass(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record.json")
	rec := record{Schema: recordSchema, Head: "head", Fingerprint: "fingerprint"}
	qt.Assert(t, qt.IsNil(writeRecordAt(path, rec)))
	body := []byte(testutil.Read(t, path))
	qt.Check(t, qt.StringContains(string(body), `{"schema":`))
	qt.Check(t, qt.Not(qt.StringContains(string(body), `"schema": `)))

	stamp := time.Unix(1, 0)
	qt.Assert(t, qt.IsNil(os.Chtimes(path, stamp, stamp)))
	qt.Assert(t, qt.IsNil(writeRecordAtIfChanged(path, rec)))
	info, err := os.Stat(path)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(info.ModTime(), stamp))

	rec.Fingerprint = "changed"
	qt.Assert(t, qt.IsNil(writeRecordAtIfChanged(path, rec)))
	body = []byte(testutil.Read(t, path))
	qt.Check(t, qt.StringContains(string(body), `"fingerprint":"changed"`))
}

func commitAll(t *testing.T, root, msg string) {
	t.Helper()
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "--quiet", "-m", msg)
}

// Every way a second run must not replay the first. A different --timeout is a
// different run: a pass stored under the default says nothing about what another
// limit would have done. NDJSON consumers need their lines, not the
// "unchanged" text line. --force-cache is not a row: it sets TURBO_FORCE in
// every gate's env, so the fingerprint already differs.
func TestUnchangedTreeReruns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, root string)
		second []string
		word   string
		hits   int
	}{
		{name: "timeout differs", second: []string{"--timeout", "10m"}, word: "ran", hits: 2},
		{name: "edited", mutate: func(t *testing.T, root string) { testutil.Write(t, root, "dirty", "x") }, word: "ran", hits: 2},
		{name: "head moves", mutate: func(t *testing.T, root string) {
			testutil.Write(t, root, "Makefile", "help:\n\t@echo moved\n")
			commitAll(t, root, "move")
		}, word: "ran", hits: 2},
		{name: "aged", mutate: func(t *testing.T, root string) {
			mutateRecord(t, root, func(r *record) { r.Finished = time.Now().Add(-11 * time.Minute) })
		}, word: "ran", hits: 2},
		{name: "record from the future", mutate: func(t *testing.T, root string) {
			mutateRecord(t, root, func(r *record) { r.Finished = time.Now().Add(2 * time.Hour) })
		}, word: "ran", hits: 2},
		{name: "force", second: []string{"--force"}, word: "ran", hits: 2},
		{name: "ndjson", second: []string{"--ndjson"}, word: "ran", hits: 2},
		{name: "e2e", second: []string{"--e2e"}, word: "e2e", hits: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, marker := unchangedSkipRepo(t)
			runPassed(t, root)
			if tc.mutate != nil {
				tc.mutate(t, root)
			}
			stdout := runPassed(t, root, tc.second...)
			qt.Check(t, qt.Not(qt.StringContains(stdout, "unchanged since")), qt.Commentf("stdout = %q", stdout))
			qt.Check(t, qt.Equals(markerHits(t, marker, tc.word), tc.hits), qt.Commentf("the second run was skipped"))
		})
	}
}

func TestUnchangedTreePartialAndFailedRun(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.g0]\nrun = "+strconvQuote("echo ran >> "+marker)+"\n\n[gates.g1]\nrun = \"exit 3\"\nneeds = [\"g0\"]\n")
	// g1 waits for g0, so cancelling the rest when g1 fails again never stops g0 before it writes the marker.
	committedRepo(t, root)

	runPassed(t, root, "run", "g0")
	qt.Assert(t, qt.Equals(markerHits(t, marker, "ran"), 1))

	runPassed(t, root, "run", "g0")
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 2), qt.Commentf("a partial record was skipped"))

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	failedHits := markerHits(t, marker, "ran")

	_, stderr, code = runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), failedHits+1), qt.Commentf("a failed record was skipped"))
}

func TestRecordTextPadsToTheLongestGateName(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	rec := record{Gates: []result{{Name: "typecheck-extra", Status: "ok"}, {Name: "lint", Status: "ok"}}}
	qt.Assert(t, qt.IsNil(writeRecordText(&out, rec)))
	qt.Check(t, qt.StringContains(out.String(), "typecheck-extra ok\n"))
	qt.Check(t, qt.StringContains(out.String(), "lint            ok\n"))
	qt.Check(t, qt.StringContains(out.String(), "schema          0\n"))
}

func TestRecordCorruptIsFatal(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	committedRepo(t, root)
	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))
	path, err := stored.Path(testEnv(t), stored.Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("{not json"), 0o600)))

	_, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Fatal))
	qt.Check(t, qt.StringContains(stderr, "cannot read the result record"))
}

func TestLastFailedNameRerunsInterruptedAndNotFound(t *testing.T) {
	for _, status := range []string{"fail", "timeout", "error", "cancelled", "interrupted", "not-found"} {
		qt.Check(t, qt.Equals(lastFailedName(result{Name: "g", Status: status}), "g"), qt.Commentf("%s", status))
	}
	qt.Check(t, qt.Equals(lastFailedName(result{Name: "g", Status: "ok"}), ""))
	// A gate parked behind a failure in its group or by fail-fast was never judged.
	qt.Check(t, qt.Equals(lastFailedName(result{Name: "g", Status: "skipped", Reason: "an earlier gate failed"}), "g"))
	qt.Check(t, qt.Equals(lastFailedName(result{Name: "g", Status: "skipped", Reason: "the run was interrupted"}), ""))
}

// A record with failures the run's selection leaves out is not "no failed gates".
func TestFailedNamesGatesTheSelectionDropped(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "build:\n\ttrue\n\ntest:\n\ttest -d .\n", "", true)
	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))
	rec := readRecord(t, root)
	rec.Gates[1].Status = "timeout"
	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), rec)))
	_, stderr, code := runGateTest(t, "-C", root, "--failed", "quick")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "the failed gates (test) are not in this run"))
}

// A configured gate the wrapped aggregate never runs makes the pass partial:
// the bare gate set would have failed on it.
func TestNamedWholeCIWithAConfigGateWritesAPartialRecord(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "check:\n\t@:\n", "[gates.extra]\nrun = \"false\"\n", true)
	pathWith(t, "make", "git")

	_, stderr, code := runGateTest(t, "-C", root, "make", "check")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("%q", stderr))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
}

// --failed keeps the needs of a failed gate, so a gate on a shared build never
// runs against a build that was not made.
func TestFailedRerunsTheNeedsOfAFailedGate(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root, scratch := t.TempDir(), t.TempDir()
	out, dep, state := filepath.Join(scratch, "out.txt"), filepath.Join(scratch, "dep.txt"), filepath.Join(scratch, "state")
	qt.Assert(t, qt.IsNil(os.WriteFile(state, []byte("fail"), 0o600)))
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.deps]\nrun = "+strconvQuote("touch "+dep)+"\n\n[gates.build]\nrun = "+strconvQuote("test -f "+dep+" && touch "+out)+"\nneeds = [\"deps\"]\n\n[gates.check]\nrun = "+strconvQuote("test -f "+out+" && grep -q ok "+state)+"\nneeds = [\"build\"]\n")
	committedRepo(t, root)

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(1)), qt.Commentf("stderr = %q", stderr))
	qt.Assert(t, qt.IsNil(os.Remove(out)))
	qt.Assert(t, qt.IsNil(os.Remove(dep)))
	qt.Assert(t, qt.IsNil(os.WriteFile(state, []byte("ok"), 0o600)))

	_, stderr, code = runGateTest(t, "-C", root, "--failed")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: also running build, deps"), qt.Commentf("stderr = %q", stderr))
}

// A failing partial run on the tree a full pass covered replaces that pass:
// keeping it would leave `gate record` vouching for a tree that just failed.
func TestFailingPartialRunReplacesAFreshFullPass(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root, scratch := t.TempDir(), t.TempDir()
	state := filepath.Join(scratch, "state")
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.check]\nrun = "+strconvQuote("grep -q ok "+state)+"\n")
	committedRepo(t, root)

	qt.Assert(t, qt.IsNil(os.WriteFile(state, []byte("ok"), 0o600)))
	_, _, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Assert(t, qt.Equals(code, Success))

	qt.Assert(t, qt.IsNil(os.WriteFile(state, []byte("bad"), 0o600)))
	_, _, code = runGateTest(t, "-C", root, "--force", "run", "check")
	qt.Assert(t, qt.Equals(code, Code(1)))
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
}

// A bare run whose skip check refused the stored pass for a changed tree
// starts from what that check read, and its record still names the tree.
func TestRunAfterARefusedSkipReadsTheTreeOnce(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\ttrue\n")
	committedRepo(t, root)
	runPassed(t, root)
	testutil.Write(t, root, "new.txt", "x")

	git, err := exec.LookPath("git")
	qt.Assert(t, qt.IsNil(err))
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "git-calls")
	testutil.WriteScript(t, bin, "git", fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", calls, git))
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	stdout := runPassed(t, root)
	qt.Assert(t, qt.Not(qt.StringContains(stdout, "unchanged since")))
	data, err := os.ReadFile(filepath.Clean(calls))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(strings.Count(string(data), "diff-index --cached"), 1), qt.Commentf("git calls:\n%s", data))

	_, stderr, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
}

func TestRecordIsStaleWhenAGateEditsTheTree(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "src.txt", "good")
	testutil.Write(t, root, "Makefile", "test:\n\tgrep -q good src.txt && printf bad > src.txt\n")
	committedRepo(t, root)

	runPassed(t, root)

	js, _, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	var got struct {
		Fresh bool `json:"fresh"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(js), &got)), qt.Commentf("stdout = %q", js))
	qt.Check(t, qt.IsFalse(got.Fresh))
}

// A gates table with no run in the project's .gate.toml that names no gate
// configures nothing, so a typo is refused rather than ignored.
func TestProjectGateTableNamingNoGateIsRefused(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, ".gate.toml", "[gates.tset]\ntimeout = \"30m\"\n")
	committedRepo(t, root)
	_, stderr, code := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "gates.tset has no run and names no gate here"), qt.Commentf("stderr = %q", stderr))
}

// Only the project's own .gate.toml is held to naming a gate: user-level
// config spans projects, and a role is a valid name even where this project
// has no gate for it.
func TestGateTablesThatNameNoGateAreAcceptedWhereTheyAreMeantToBe(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	cfgHome := t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", cfgHome)
	testutil.Write(t, cfgHome, "gate/config.toml", "[gates.tset]\ntimeout = \"30m\"\n")
	for name, project := range map[string]string{
		"user-level table":         "",
		"role without a gate here": "[gates.vuln]\ntimeout = \"30m\"\n",
	} {
		root := t.TempDir()
		if project != "" {
			testutil.Write(t, root, ".gate.toml", project)
		}
		testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
		committedRepo(t, root)
		_, stderr, code := runGateTest(t, "-C", root, "--list")
		qt.Check(t, qt.Equals(code, Success), qt.Commentf("%s: stderr = %q", name, stderr))
	}
}

// gatesFingerprint is the exact hash gateFingerprints returns.
func gatesFingerprint(ctx context.Context, opts options) string {
	exact, _ := gateFingerprints(ctx, opts)
	return exact
}

// gate record reads: after a commit of the gated tree it reports the carried
// record as fresh but leaves the stored file untouched.
func TestRecordCommandDoesNotRewriteTheRecord(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := project(t, "build:\n\ttrue\n", "", true)
	_, _, code := runGateTest(t, "-C", root, "run", "build")
	qt.Assert(t, qt.Equals(code, Success))
	testutil.Git(t, root, "commit", "--quiet", "--allow-empty", "-m", "same tree")

	path, err := stored.Path(env.From(testCtx(t)), stored.Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	before, err := os.ReadFile(path) //nolint:gosec // the record path the test just derived
	qt.Assert(t, qt.IsNil(err))
	infoBefore, err := os.Stat(path)
	qt.Assert(t, qt.IsNil(err))

	_, stderr, _ := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Not(qt.StringContains(stderr, "stale")))
	after, err := os.ReadFile(path) //nolint:gosec // the record path the test just derived
	qt.Assert(t, qt.IsNil(err))
	infoAfter, err := os.Stat(path)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(after, before))
	qt.Check(t, qt.IsTrue(infoAfter.ModTime().Equal(infoBefore.ModTime())))
}

// A pass that skipped a role for want of a tool does not mark the merged
// record holed once a later pass, with the tool present, runs that role.
func TestMergeRecordDropsAnEarlierPassHole(t *testing.T) {
	t.Parallel()
	base := record{Schema: recordSchema, Root: "/r", Head: "h", Status: "s"}
	old := base
	old.Holes, old.Gates = true, []result{{Name: "lint", Status: "ok"}}
	rec := base
	rec.Gates = []result{{Name: "test", Status: "ok"}}
	got, merged := mergeRecord(old, rec, []string{"lint", "test"}, false)
	qt.Assert(t, qt.IsTrue(merged))
	qt.Check(t, qt.IsFalse(got.Holes))
	qt.Check(t, qt.IsFalse(got.Partial))
}

//go:build unix

package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func lockTestRepo(t *testing.T, run string) string {
	t.Helper()
	setenv(t, activeRootsVar, "")
	root := project(t, "", "[gates.g0]\nrun = "+strconvQuote(run)+"\n", true)
	return root
}

func holdLock(t *testing.T, ctx context.Context, dir string) (release func()) {
	t.Helper()
	release, ok := acquireWorkspaceLock(ctx, dir, "", &bytes.Buffer{})
	qt.Assert(t, qt.IsTrue(ok))
	return release
}

// heldWorktree adds a second worktree of root and takes the repository's lock
// from root, which is the one a gate in that worktree has to wait for.
func heldWorktree(t *testing.T, root string) (other string, release func()) {
	t.Helper()
	other = filepath.Join(t.TempDir(), "other")
	testutil.Git(t, root, "worktree", "add", "--quiet", "--detach", other)
	release, ok := acquireWorkspaceLock(testCtx(t), root, "repo", &bytes.Buffer{})
	qt.Assert(t, qt.IsTrue(ok))
	return other, release
}

// runWithin20s runs gate with a deadline, for a test that holds a lock the
// run must not wait on.
func runWithin20s(t *testing.T, args ...string) (Code, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(testCtx(t), 20*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	code := Run(ctx, "v", args, &bytes.Buffer{}, &stderr)
	return code, stderr.String()
}

func TestConcurrentRunsSerializeAndShareTheResult(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	release := filepath.Join(t.TempDir(), "release")
	root := lockTestRepo(t, "echo ran >> "+marker+"; while [ ! -f "+release+" ]; do sleep 0.01; done")

	var wg sync.WaitGroup
	var firstCode Code
	wg.Go(func() { _, _, firstCode = runGateTest(t, "-C", root) })
	waitFor(t, marker)
	// The holder lets go once the second run has reported it is blocked.
	onLockWaitIn(t, func() { _ = os.WriteFile(release, []byte("x"), 0o600) })
	stdout, stderr, code := runGateTest(t, "-C", root)
	wg.Wait()

	qt.Check(t, qt.Equals(firstCode, Success))
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "for "+lockHolder(t, root)))
	qt.Check(t, qt.StringContains(stdout, "gate: ok (unchanged since "))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 1))
}

func TestForceStillWaitsForTheLock(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	release := holdLock(t, testCtx(t), root)

	done := make(chan Code, 1)
	go func() {
		done <- Run(testCtx(t), "v", []string{"-C", root, "--force"}, &bytes.Buffer{}, &bytes.Buffer{})
	}()
	select {
	case <-done:
		t.Fatal("--force ran while the lock was held")
	case <-time.After(150 * time.Millisecond):
	}
	release()
	qt.Check(t, qt.Equals(<-done, Success))
}

func TestWorktreeScopeKeepsWorktreesApart(t *testing.T) {
	t.Parallel()
	setenv(t, activeRootsVar, "")
	root := project(t, "", "[lock]\nscope = \"worktree\"\n\n[gates.g0]\nrun = \"true\"\n", true)
	other := filepath.Join(t.TempDir(), "wt")
	testutil.Git(t, root, "worktree", "add", "--quiet", "--detach", other)
	release, ok := acquireWorkspaceLock(testCtx(t), root, "worktree", &bytes.Buffer{})
	qt.Assert(t, qt.IsTrue(ok))
	defer release()

	code, stderr := runWithin20s(t, "-C", other)
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsFalse(strings.Contains(stderr, "for another gate")))
}

// Two full runs in two worktrees of one repository take turns: the second
// reports whose run it waited for, and its gate starts only after the first
// one's finished.
func TestFullRunsInTwoWorktreesTakeTurns(t *testing.T) {
	t.Parallel()
	events := filepath.Join(t.TempDir(), "events")
	release := filepath.Join(t.TempDir(), "release")
	root := lockTestRepo(t, "echo start >> "+events+"; while [ ! -f "+release+" ]; do sleep 0.01; done; echo end >> "+events)
	other := filepath.Join(t.TempDir(), "other")
	testutil.Git(t, root, "worktree", "add", "--quiet", "--detach", other)
	blocked := make(chan struct{})
	onLockWaitIn(t, func() { close(blocked) })

	var wg sync.WaitGroup
	var firstCode Code
	wg.Go(func() { _, _, firstCode = runGateTest(t, "-C", root) })
	waitFor(t, events)
	var stderr string
	var code Code
	// --force: the second run would otherwise reuse the first one's pass.
	wg.Go(func() { _, stderr, code = runGateTest(t, "-C", other, "--force") })
	<-blocked
	qt.Assert(t, qt.IsNil(os.WriteFile(release, []byte("x"), 0o600)))
	wg.Wait()

	qt.Check(t, qt.Equals(firstCode, Success))
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Matches(stderr, `(?s).*gate: waiting for `+regexp.QuoteMeta(lockHolder(t, root))+`\n.*`))
	qt.Check(t, qt.Matches(stderr, `(?s).*gate: waited \d+s for `+regexp.QuoteMeta(lockHolder(t, root))+`\n.*`))
	data, err := os.ReadFile(events) //nolint:gosec // the test's own file
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(data), "start\nend\nstart\nend\n"), qt.Commentf("the two runs' gates overlapped"))
}

func TestNoLockSkipsTheLock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, env string
		args      []string
	}{
		{"flag", "", []string{"--no-lock"}},
		{"env", "1", nil},
		{"wrapped command without [lock] scope", "", []string{"--", "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := lockTestRepo(t, "true")
			setenv(t, noLockEnv, tc.env)
			release := holdLock(t, testCtx(t), root)
			defer release()
			code, stderr := runWithin20s(t, append([]string{"-C", root}, tc.args...)...)
			qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
		})
	}
}

func TestWrappedCommandTakesTheConfiguredRepoLock(t *testing.T) {
	t.Parallel()
	setenv(t, activeRootsVar, "")
	root := project(t, "", "[lock]\nscope = \"repo\"\n", true)
	other, release := heldWorktree(t, root)

	done := make(chan Code, 1)
	go func() {
		done <- Run(testCtx(t), "v", []string{"-C", other, "--", "true"}, &bytes.Buffer{}, &bytes.Buffer{})
	}()
	select {
	case <-done:
		t.Fatal("a wrapped command ran while the repo lock was held")
	case <-time.After(150 * time.Millisecond):
	}
	release()
	qt.Check(t, qt.Equals(<-done, Success))
}

func TestWaitingForTheLockEndsOnInterrupt(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	release := holdLock(t, testCtx(t), root)
	defer release()

	ctx, cancel := context.WithCancel(testCtx(t))
	time.AfterFunc(20*time.Millisecond, cancel)
	code := Run(ctx, "v", []string{"-C", root}, &bytes.Buffer{}, &bytes.Buffer{})
	qt.Check(t, qt.Equals(code, Interrupted))
}

func TestReadOnlyCommandsTakeNoLock(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	release := holdLock(t, testCtx(t), root)
	defer release()

	for _, args := range [][]string{{"--list"}, {"--version"}, {"doctor"}} {
		var stderr bytes.Buffer
		Run(testCtx(t), "v", append([]string{"-C", root}, args...), &bytes.Buffer{}, &stderr)
		qt.Check(t, qt.IsFalse(strings.Contains(stderr.String(), "for another gate")), qt.Commentf("%v", args))
	}
}

func TestActiveRootsOnlyExemptsItsOwnWorkspace(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	release := holdLock(t, testCtx(t), root)
	defer release()

	setenv(t, activeRootsVar, "/somewhere/else")
	ctx, cancel := context.WithTimeout(testCtx(t), 50*time.Millisecond)
	defer cancel()
	_, ok := acquireWorkspaceLock(ctx, root, "", &bytes.Buffer{})
	qt.Check(t, qt.IsFalse(ok), qt.Commentf("an unrelated GATE_ACTIVE_ROOTS skipped the lock"))

	setenv(t, activeRootsVar, lockKey(testCtx(t), root, ""))
	_, ok = acquireWorkspaceLock(testCtx(t), root, "", &bytes.Buffer{})
	qt.Check(t, qt.IsTrue(ok))
}

// A parent gate records its detected project root, which can sit below the
// worktree top or be reached through a symlink, while the lock is keyed on the
// resolved top. Its child must still recognise the lock as its parent's.
// An exempt call returns at once, so the generous timeout only bounds git.
func TestActiveRootsExemptsTheParentBelowTopOrThroughASymlink(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	testutil.Write(t, root, "pkg/Makefile", "help:\n\t@true\n")
	link := filepath.Join(t.TempDir(), "link")
	qt.Assert(t, qt.IsNil(os.Symlink(root, link)))
	release := holdLock(t, testCtx(t), root)
	defer release()

	for _, parent := range []string{filepath.Join(root, "pkg"), link} {
		setenv(t, activeRootsVar, activeRootsValue(testEnv(t), parent))
		ctx, cancel := context.WithTimeout(testCtx(t), 5*time.Second)
		_, ok := acquireWorkspaceLock(ctx, link, "", &bytes.Buffer{})
		cancel()
		qt.Check(t, qt.IsTrue(ok), qt.Commentf("parent root %s", parent))
	}
}

// Under scope "repo" the lock is the repository's, so a parent gate in one
// worktree holds it for a child gate in another; waiting on it deadlocks.
func TestActiveRootsExemptsTheParentsRepoLockFromAnotherWorktree(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	other, release := heldWorktree(t, root)
	defer release()

	setenv(t, activeRootsVar, activeRootsValue(testEnv(t), root))
	ctx, cancel := context.WithTimeout(testCtx(t), 5*time.Second)
	defer cancel()
	_, ok := acquireWorkspaceLock(ctx, other, "repo", &bytes.Buffer{})
	qt.Check(t, qt.IsTrue(ok), qt.Commentf("a child in another worktree waited on its parent's repo lock"))
}

// git older than 2.31 has no --path-format=absolute, so rev-parse fails and
// the lock would otherwise key on the caller's directory instead of the
// worktree top (and --git-common-dir would stay a relative `.git`).
func rejectPathFormat(t *testing.T) {
	t.Helper()
	gitPath, err := testEnv(t).LookPath("git")
	if err != nil {
		t.Skipf("no git to shim: %v", err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"--path-format=absolute\" ]; then\n    exit 129\n  fi\ndone\nexec " + strconvQuote(gitPath) + " \"$@\"\n"
	testutil.WriteScript(t, dir, "git", script)
	setenv(t, "PATH", dir+string(os.PathListSeparator)+getenv(t, "PATH"))
}

// Both scopes of one directory come from a single git spawn, however often
// they are asked for.
func TestLockKeyAsksGitOncePerDirectory(t *testing.T) {
	t.Parallel()
	gitPath, err := testEnv(t).LookPath("git")
	if err != nil {
		t.Skipf("no git to shim: %v", err)
	}
	root := lockTestRepo(t, "true")
	shim := t.TempDir()
	calls := filepath.Join(shim, "calls")
	testutil.WriteScript(t, shim, "git", "#!/bin/sh\necho x >> "+strconvQuote(calls)+"\nexec "+strconvQuote(gitPath)+" \"$@\"\n")
	setenv(t, "PATH", shim+string(os.PathListSeparator)+getenv(t, "PATH"))

	ctx := testCtx(t)
	top, common := lockKey(ctx, root, "worktree"), lockKey(ctx, root, "repo")
	qt.Check(t, qt.Equals(top, lockKey(ctx, root, "worktree")))
	qt.Check(t, qt.Equals(common, filepath.Join(top, ".git")))
	made, err := os.ReadFile(calls) //nolint:gosec // a path this test made
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(made), "x\n"))
}

func TestGitLockPathPreservesRawOutput(t *testing.T) {
	t.Parallel()
	shim := t.TempDir()
	testutil.WriteScript(t, shim, "git", "#!/bin/sh\nprintf '/repo\\n/repo/.git\\n'\n")
	setenv(t, "PATH", shim+string(os.PathListSeparator)+getenv(t, "PATH"))

	out, ok := gitLockPath(testCtx(t), "/repo", "--show-toplevel", "--git-common-dir")
	qt.Check(t, qt.Equals(ok, true))
	qt.Check(t, qt.Equals(out, "/repo\n/repo/.git\n"))
}

func TestLockKeyWithoutPathFormatStillKeysTheWorktree(t *testing.T) {
	t.Parallel()
	rejectPathFormat(t)
	root := lockTestRepo(t, "true")
	sub := filepath.Join(root, "pkg")
	qt.Assert(t, qt.IsNil(os.Mkdir(sub, 0o750)))

	ctx := testCtx(t)
	qt.Check(t, qt.Equals(lockKey(ctx, sub, "worktree"), lockKey(ctx, root, "worktree")),
		qt.Commentf("a subdirectory keyed separately when git lacked --path-format"))
	qt.Check(t, qt.Equals(lockKey(ctx, sub, "repo"), lockKey(ctx, root, "repo")),
		qt.Commentf("repo scope keyed separately when git lacked --path-format"))
}

// A lock nobody holds goes once it is old; a held one stays, however old.
func TestPruneLocksSkipsHeldAndYoung(t *testing.T) {
	dir, err := lockDir(testEnv(t))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.MkdirAll(dir, 0o700)))
	old := time.Now().Add(-2 * pruneAge)
	mk := func(name string, age time.Time) string {
		p := filepath.Join(dir, name)
		qt.Assert(t, qt.IsNil(os.WriteFile(p, nil, 0o600)))
		qt.Assert(t, qt.IsNil(os.Chtimes(p, age, age)))
		return p
	}
	idle, held, young := mk("idle.lock", old), mk("held.lock", old), mk("young.lock", time.Now())
	f, err := os.Open(held) //nolint:gosec // a file this test just made
	qt.Assert(t, qt.IsNil(err))
	defer func() { _ = f.Close() }()
	ok, err := tryLock(f)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(ok))

	qt.Check(t, qt.Equals(pruneLocks(testEnv(t)), 1))
	for p, want := range map[string]bool{idle: false, held: true, young: true} {
		_, err := os.Stat(p)
		qt.Check(t, qt.Equals(err == nil, want), qt.Commentf("%s", p))
	}
}

func TestDueRunsOncePerInterval(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), ".s")
	qt.Check(t, qt.IsTrue(due(stamp, time.Hour)))
	qt.Check(t, qt.IsFalse(due(stamp, time.Hour)))
	past := time.Now().Add(-2 * time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(stamp, past, past)))
	qt.Check(t, qt.IsTrue(due(stamp, time.Hour)))

	// A stamp that is a symlink is never written through.
	victim := filepath.Join(t.TempDir(), "victim")
	qt.Assert(t, qt.IsNil(os.WriteFile(victim, []byte("keep"), 0o600)))
	past = time.Now().Add(-2 * time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(victim, past, past)))
	link := filepath.Join(t.TempDir(), ".s")
	qt.Assert(t, qt.IsNil(os.Symlink(victim, link)))
	qt.Check(t, qt.IsTrue(due(link, time.Hour)))
	data, err := os.ReadFile(victim) //nolint:gosec // the test's own file
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(data), "keep"))
}

// A pruner that opened a lock file another pruner then unlinked must not
// remove the file a run has since created and holds at the same path.
func TestPruneDoesNotRemoveAHeldReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "k.lock")
	qt.Assert(t, qt.IsNil(os.WriteFile(path, nil, 0o600)))
	stale, err := os.Open(path) //nolint:gosec // a file this test just made
	qt.Assert(t, qt.IsNil(err))
	defer func() { _ = stale.Close() }()
	qt.Assert(t, qt.IsNil(os.Remove(path)))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, nil, 0o600)))
	held, err := os.Open(path) //nolint:gosec // a file this test just made
	qt.Assert(t, qt.IsNil(err))
	defer func() { _ = held.Close() }()
	ok, err := tryLock(held)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(ok))

	qt.Check(t, qt.IsFalse(removeIfIdle(stale, path)))
	_, err = os.Stat(path)
	qt.Check(t, qt.IsNil(err), qt.Commentf("the held lock file was unlinked"))
}

// The default scope and "repo" are the repository's: two worktrees of one
// repository share a lock.
func TestRepoScopeSerialisesTwoWorktrees(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	other := filepath.Join(t.TempDir(), "other")
	testutil.Git(t, root, "worktree", "add", "--quiet", "--detach", other)
	for _, scope := range []string{"", "repo"} {
		release, ok := acquireWorkspaceLock(testCtx(t), root, scope, &bytes.Buffer{})
		qt.Assert(t, qt.IsTrue(ok))

		// Keyed first, so the bounded wait below only ever waits on the flock.
		qt.Assert(t, qt.Equals(lockKey(testCtx(t), other, scope), lockKey(testCtx(t), root, scope)))
		ctx, cancel := context.WithTimeout(testCtx(t), 300*time.Millisecond)
		_, ok = acquireWorkspaceLock(ctx, other, scope, &bytes.Buffer{})
		cancel()
		release()
		qt.Check(t, qt.IsFalse(ok), qt.Commentf("scope %q: a second worktree ran under the repo lock", scope))
	}
}

// A waiter that won the flock on a file pruneLocks then unlinked holds a lock
// nobody else sees; it must reopen the path and lock the file there instead.
func TestAcquireReopensALockFileUnlinkedUnderIt(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	path, err := lockPath(testEnv(t), lockKey(testCtx(t), root, ""))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, nil, 0o600)))
	holder, err := os.Open(path) //nolint:gosec // a file this test just made
	qt.Assert(t, qt.IsNil(err))
	defer func() { _ = holder.Close() }()
	locked, err := tryLock(holder)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(locked))

	blocked := make(chan struct{})
	onLockWaitIn(t, func() { close(blocked) })
	type result struct {
		release func()
		ok      bool
	}
	done := make(chan result, 1)
	go func() {
		release, ok := acquireWorkspaceLock(testCtx(t), root, "", &bytes.Buffer{})
		done <- result{release, ok}
	}()
	// The waiter reports itself blocked once it has opened the old file and
	// failed to lock it; only then is the unlink what it must notice.
	<-blocked
	qt.Assert(t, qt.IsNil(os.Remove(path)))
	_ = holder.Close()

	res := <-done
	qt.Assert(t, qt.IsTrue(res.ok))
	defer res.release()
	data, err := os.ReadFile(path) //nolint:gosec // the lock path
	qt.Assert(t, qt.IsNil(err), qt.Commentf("the winner holds an unlinked file"))
	qt.Check(t, qt.StringContains(string(data), strconv.Itoa(os.Getpid())))
}

// A lock directory that cannot be made, or a lock file that cannot be opened,
// skips the lock: the run proceeds and never claims a wait.
func TestAcquireSkipsTheLockWhenItsDirectoryIsUnusable(t *testing.T) {
	t.Parallel()
	root := lockTestRepo(t, "true")
	blocker := filepath.Join(t.TempDir(), "file")
	qt.Assert(t, qt.IsNil(os.WriteFile(blocker, nil, 0o600)))
	key := lockKey(testCtx(t), root, "")

	// MkdirAll fails: the cache directory sits beneath a regular file.
	setenv(t, "XDG_CACHE_HOME", filepath.Join(blocker, "cache"))
	var stderr bytes.Buffer
	release, ok := acquireWorkspaceLock(testCtx(t), root, "", &stderr)
	qt.Assert(t, qt.IsTrue(ok))
	release()

	// OpenFile fails: the lock file's own path is a directory.
	cache := t.TempDir()
	setenv(t, "XDG_CACHE_HOME", cache)
	path, err := lockPath(testEnv(t), key)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.Mkdir(path, 0o700)))
	release, ok = acquireWorkspaceLock(testCtx(t), root, "", &stderr)
	qt.Assert(t, qt.IsTrue(ok))
	release()
	qt.Check(t, qt.Equals(stderr.String(), ""))
}

// lockHolder is how a waiting run names this process holding root's lock.
func lockHolder(t *testing.T, root string) string {
	t.Helper()
	return "another gate in " + lockRepo(lockKey(testCtx(t), root, "")) + " (pid " + strconv.Itoa(os.Getpid()) + ")"
}

// pingWriter signals when written to.
type pingWriter struct{ ch chan struct{} }

func (w pingWriter) Write(p []byte) (int, error) {
	select {
	case w.ch <- struct{}{}:
	default:
	}
	return len(p), nil
}

func TestWaitersAcquireInArrivalOrderAndSkipDeadTickets(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	root := lockTestRepo(t, "true")
	release := holdLock(t, ctx, root)
	// A killed waiter leaves a ticket nobody holds.
	path, err := lockPath(env.From(ctx), lockKey(ctx, root, ""))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(os.MkdirAll(path+".q", 0o700)))
	stale := filepath.Join(path+".q", "00000000000000000001-1")
	qt.Assert(t, qt.IsNil(os.WriteFile(stale, nil, 0o600)))

	got := make(chan int, 3)
	var rels [3]func()
	for i := range 3 {
		w := pingWriter{make(chan struct{}, 1)}
		go func() {
			r, ok := acquireWorkspaceLock(ctx, root, "", w)
			if ok {
				rels[i] = r
				got <- i
			}
		}()
		// The waiting line comes after the ticket is taken.
		<-w.ch
	}
	release()
	for want := range 3 {
		select {
		case i := <-got:
			qt.Assert(t, qt.Equals(i, want))
			rels[i]()
		case <-time.After(20 * time.Second):
			t.Fatal("waiter never acquired")
		}
	}
	_, err = os.Stat(stale)
	qt.Check(t, qt.IsNotNil(err))
}

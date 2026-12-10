package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// lockPoll is how often a waiting run retries; flock itself cannot be
// interrupted by a context. A var so the suite can shorten it.
var lockPoll = 100 * time.Millisecond

// noLockEnv skips the lock, like --no-lock, when set to anything non-empty.
const noLockEnv = "GATE_NO_LOCK"

// onLockWait runs once when a run first finds its lock held; the suite uses
// it to know a waiter is blocked.
var onLockWait = func() {}

// lockKey names what a run is exclusive over: the repository's common git
// dir, so every worktree of one repo shares it, or the git worktree root for
// scope "worktree". Outside git it is dir itself.
func lockKey(ctx context.Context, dir, scope string) string {
	flag := "--git-common-dir"
	if scope == "worktree" {
		flag = "--show-toplevel"
	}
	key := dir
	if out, ok := gitLockPath(ctx, dir, "--path-format=absolute", flag); ok {
		key = out
	} else if out, ok := gitLockPath(ctx, dir, flag); ok {
		// git older than 2.31 has no --path-format; --git-common-dir
		// is then relative to dir, not to this process.
		key = out
		if !filepath.IsAbs(key) {
			key = filepath.Join(dir, key)
		}
	}
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}
	return key
}

func gitLockPath(ctx context.Context, dir string, args ...string) (string, bool) {
	e := env.From(ctx)
	cmd := e.Command(ctx, "git", append([]string{"-C", dir, "rev-parse"}, args...)...)
	cmd.Env = append(e.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

func lockDir(e env.Env) (string, error) {
	base, err := e.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "gate", "locks"), nil
}

func lockPath(e env.Env, key string) (string, error) {
	dir, err := lockDir(e)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".lock"), nil
}

// acquireWorkspaceLock serialises runs on one workspace. The holder's pid and
// start time are written to the file for the waiter's message only; the flock,
// which the kernel drops on death, is what decides who runs. A lock that
// cannot be set up is skipped rather than refusing the run. ok is false only
// when ctx ended while waiting.
func acquireWorkspaceLock(ctx context.Context, dir, scope string, stderr io.Writer) (release func(), ok bool) {
	// An enclosing gate holds its workspace's lock, and this run is one of
	// its children; waiting on it would deadlock. Only the lock that parent
	// holds is exempt: an unrelated workspace still needs its own. A recorded
	// root is the parent's detected project, which may sit below the top or
	// be reached through a symlink, so it is keyed the same way before
	// comparing; under scope "repo" that key is the repository's.
	own := lockKey(ctx, dir, scope)
	if slices.ContainsFunc(activeRoots(env.From(ctx)), func(root string) bool { return lockKey(ctx, root, scope) == own }) {
		return func() {}, true
	}
	path, err := lockPath(env.From(ctx), own)
	if err != nil {
		return func() {}, true
	}
	var f *os.File
	var waitStart time.Time
	holder := ""
open:
	for {
		f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // path is built from the user cache dir and a hash
		if err != nil {
			return func() {}, true
		}
		for {
			locked, err := tryLock(f)
			if err != nil {
				_ = f.Close()
				return func() {}, true
			}
			if locked {
				break
			}
			if waitStart.IsZero() {
				waitStart, holder = time.Now(), holderNote(f)
				fmt.Fprintf(stderr, "gate: waiting for another gate in %s%s\n", lockRepo(own), holder)
				onLockWait()
			}
			select {
			case <-ctx.Done():
				_ = f.Close()
				return nil, false
			case <-time.After(lockPoll):
			}
		}
		// pruneLocks unlinks an unheld file while holding it, so a lock won on
		// an unlinked inode excludes nobody: open the new file instead.
		if linked(f, path) {
			break open
		}
		_ = f.Close()
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprintf("%d %d\n", os.Getpid(), time.Now().Unix())), 0)
	if !waitStart.IsZero() {
		fmt.Fprintf(stderr, "gate: waited %s for another gate in %s%s\n", time.Since(waitStart).Round(time.Second), lockRepo(own), holder)
	}
	return func() { _ = f.Close() }, true
}

// lockRepo names a lock key for a person: the worktree a common dir `.git`
// sits in, else the key itself.
func lockRepo(key string) string {
	if filepath.Base(key) == ".git" {
		return filepath.Dir(key)
	}
	return key
}

// holderNote reads " (pid N)" from the lock file, or nothing.
func holderNote(f *os.File) string {
	buf := make([]byte, 64)
	n, _ := f.ReadAt(buf, 0)
	fields := strings.Fields(string(buf[:n]))
	if len(fields) != 2 {
		return ""
	}
	if _, err := strconv.Atoi(fields[0]); err != nil {
		return ""
	}
	return fmt.Sprintf(" (pid %s)", fields[0])
}

// linked reports whether f is still the file at path.
func linked(f *os.File, path string) bool {
	held, err := f.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(path)
	return err == nil && os.SameFile(held, current)
}

// pruneLocks removes lock files untouched for pruneAge that no run holds, and
// returns how many. A file is unlinked while its flock is held, and a waiter
// that won the same inode sees it is no longer linked and reopens
// (acquireWorkspaceLock), so a removal never lets two runs share a workspace.
func pruneLocks(e env.Env) (removed int) {
	dir, err := lockDir(e)
	if err != nil {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-pruneAge)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		f, err := os.Open(path) //nolint:gosec // a name read from the lock dir
		if err != nil {
			continue
		}
		if removeIfIdle(f, path) {
			removed++
		}
		_ = f.Close()
	}
	return removed
}

// removeIfIdle unlinks path when f, opened from it, can be locked and is still
// the file there. Another pruner may have unlinked f and a run created and
// locked a new file at path since the open; removing that one would let a
// second run in. Holding f's flock keeps any other pruner from unlinking it.
func removeIfIdle(f *os.File, path string) bool {
	locked, _ := tryLock(f)
	return locked && linked(f, path) && os.Remove(path) == nil
}

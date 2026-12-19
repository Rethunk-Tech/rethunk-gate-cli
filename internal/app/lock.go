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
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// lockPoll is how often a waiting run retries; flock itself cannot be
// interrupted by a context. A var so the suite can shorten it.
var lockPoll = 100 * time.Millisecond

// noLockEnv skips the lock, like --no-lock, when on (envOn).
const noLockEnv = "GATE_NO_LOCK"

// lockKey names what a run is exclusive over: the repository's common git
// dir, so every worktree of one repo shares it, or the git worktree root for
// scope "worktree". Outside git it is dir itself.
func lockKey(ctx context.Context, dir, scope string) string {
	e := env.From(ctx)
	memo := strings.Join([]string{dir, e.Getenv("PATH"), e.Getenv("GIT_DIR")}, "\x00")
	cached, _ := lockKeysCache.Load(memo)
	keys, ok := cached.(lockKeys)
	if !ok {
		keys = readLockKeys(ctx, dir)
		// A cancelled read says nothing about the directory.
		if ctx.Err() == nil {
			lockKeysCache.Store(memo, keys)
		}
	}
	if scope == "worktree" {
		return keys.top
	}
	return keys.common
}

// lockKeys is both scopes' keys for one directory.
type lockKeys struct{ top, common string }

// lockKeysCache memoises readLockKeys per directory, PATH and GIT_DIR: a
// listing and a run each ask for both scopes several times.
var lockKeysCache sync.Map

// readLockKeys asks git for the worktree root and the common git dir of dir
// in one spawn.
func readLockKeys(ctx context.Context, dir string) lockKeys {
	top, common := dir, dir
	out, ok := gitLockPath(ctx, dir, "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	paths := strings.Split(out, "\n")
	if ok && len(paths) == 3 && paths[0] != "" && paths[1] != "" && paths[2] == "" {
		top, common = paths[0], paths[1]
	} else if out, ok := gitLockPath(ctx, dir, "--git-common-dir"); ok {
		// git older than 2.31 has no --path-format, and a bare repository
		// no top; --git-common-dir is then relative to dir, not to this
		// process.
		common = strings.TrimSuffix(out, "\n")
		if !filepath.IsAbs(common) {
			common = filepath.Join(dir, common)
		}
		if out, ok := gitLockPath(ctx, dir, "--show-toplevel"); ok {
			top = strings.TrimSuffix(out, "\n")
		}
	}
	return lockKeys{top: resolvedPath(top), common: resolvedPath(common)}
}

func resolvedPath(p string) string {
	if abs, err := filepath.Abs(strings.TrimRight(p, "\r")); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return p
}

func gitLockPath(ctx context.Context, dir string, args ...string) (string, bool) {
	e := env.From(ctx)
	cmd := e.GitCommand(ctx, "", dir, append([]string{"rev-parse"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return string(out), true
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
	q := joinQueue(path)
	if q != nil {
		defer q.leave()
	}
open:
	for {
		f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // path is built from the user cache dir and a hash
		if err != nil {
			return func() {}, true
		}
		for {
			// Only the oldest live ticket may try, so waiters run in
			// arrival order instead of whoever polls first after a release.
			locked := false
			if q == nil || q.myTurn() {
				var err error
				locked, err = tryLock(f)
				if err != nil {
					_ = f.Close()
					return func() {}, true
				}
			}
			if locked {
				break
			}
			if waitStart.IsZero() {
				waitStart, holder = time.Now(), holderNote(f)
				fmt.Fprintf(stderr, "gate: waiting for another gate in %s%s\n", lockRepo(own), holder)
				onLockWait(ctx)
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

// queue is a waiter's place in line: a file in <lock>.q named by arrival time
// and pid, flocked by its owner so a killed waiter's ticket reads as dead.
type queue struct {
	dir, name string
	f         *os.File
}

// joinQueue takes a ticket, or returns nil (no fairness, the lock still
// works) when the queue directory cannot be used.
func joinQueue(lockFile string) *queue {
	dir := lockFile + ".q"
	if os.MkdirAll(dir, 0o700) != nil {
		return nil
	}
	// Lock under a temp name, then rename: the ticket is never visible
	// unlocked, which a peer would take for a dead one.
	tmp := filepath.Join(dir, ".tmp-"+strconv.Itoa(os.Getpid())+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // under the user cache dir
	if err != nil {
		return nil
	}
	if ok, err := tryLock(f); !ok || err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil
	}
	name := fmt.Sprintf("%020d-%d", time.Now().UnixNano(), os.Getpid())
	if os.Rename(tmp, filepath.Join(dir, name)) != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil
	}
	return &queue{dir: dir, name: name, f: f}
}

// myTurn reports whether every older ticket is dead, removing those.
func (q *queue) myTurn() bool {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return true
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for _, n := range names {
		if n == q.name {
			return true
		}
		p := filepath.Join(q.dir, n)
		f, err := os.Open(p) //nolint:gosec // a name read from the queue dir
		if err != nil {
			continue
		}
		dead, _ := tryLock(f)
		if dead {
			_ = os.Remove(p)
		}
		_ = f.Close()
		if !dead {
			return false
		}
	}
	return true
}

func (q *queue) leave() {
	_ = os.Remove(filepath.Join(q.dir, q.name))
	_ = q.f.Close()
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

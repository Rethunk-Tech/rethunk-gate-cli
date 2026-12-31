//go:build unix

package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// trashMark marks a directory its run has finished with. The name keeps the
// prefix it had, so the sweep still sees it.
const trashMark = ".trash-"

// discardScript retries with the tree made writable, for the read-only
// directories of a Go module cache.
const discardScript = `rm -rf -- "$1" 2>/dev/null || { chmod -R u+rwX -- "$1"; rm -rf -- "$1"; }`

// discardDir removes dir without making the caller wait for it.
func discardDir(dir string) {
	f, err := os.Open(filepath.Clean(dir))
	if err != nil {
		_ = removeAllWritable(dir)
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = tryLock(f)
	discardLocked(dir, f)
}

// discardLocked renames dir aside, which frees its path at once, and leaves
// the deletion to a detached child. The child inherits lock, so a sweep leaves
// the directory to it for as long as it lives.
func discardLocked(dir string, lock *os.File) {
	trash := dir + trashMark + strconv.FormatInt(time.Now().UnixNano(), 36)
	if os.Rename(dir, trash) != nil {
		_ = removeAllWritable(dir)
		return
	}
	cmd := exec.Command("/bin/sh", "-c", discardScript, "sh", trash) //nolint:gosec,noctx // a fixed script; the child must outlive the run's context
	// Not this run's environment: the orphan sweeps kill by it. Not empty
	// either, which would make them wait on this process.
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	// Out of the process group a Ctrl-C or a caller's group kill reaches.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{lock}
	// Stdin, stdout and stderr stay nil, which is /dev/null: the caller's
	// pipes close when this process exits.
	if cmd.Start() != nil {
		_ = removeAllWritable(trash)
		return
	}
	_ = cmd.Process.Release()
}

// sweepTrash deletes a discarded directory whose child is gone.
func sweepTrash(dir string) bool {
	if secureLogDir(dir, os.Getuid()) != nil {
		return false
	}
	f, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	locked, err := tryLock(f)
	return locked && err == nil && removeAllWritable(dir) == nil
}

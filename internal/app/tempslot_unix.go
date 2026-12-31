//go:build unix

package app

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// tempSlotPrefix names a project's reusable temp directory. It carries no pid:
// ownership is a flock on the directory itself.
const tempSlotPrefix = "gs-"

// tempSlots bounds how many runs of one project share stable paths; past it a
// run gets a random directory and only loses test-cache reuse.
const tempSlots = 8

// newRunTemp makes this run's temp directory and returns it with its removal.
// The path is the same from one run of root to the next, because `go test`
// keys a cached result on TMPDIR's value. A concurrent run takes the next slot.
func newRunTemp(e env.Env, root string) (string, func()) {
	base := childTempDir(e)
	if base == "" {
		return "", func() {}
	}
	if root != "" {
		sum := sha256.Sum256([]byte(strconv.Itoa(os.Getuid()) + "\x00" + root))
		stem := filepath.Join(base, tempSlotPrefix+hex.EncodeToString(sum[:4])+"-")
		for slot := range tempSlots {
			dir := stem + strconv.Itoa(slot)
			if f, ok := takeSlot(dir); ok {
				return dir, func() {
					discardLocked(dir, f)
					_ = f.Close()
				}
			}
		}
	}
	return randomRunTemp(base)
}

// takeSlot makes dir, locks it and empties it of what a killed run left.
func takeSlot(dir string) (lock *os.File, ok bool) {
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return nil, false
	}
	// Refuses a symlink or another user's directory.
	if secureLogDir(dir, os.Getuid()) != nil {
		return nil, false
	}
	f, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return nil, false
	}
	locked, err := tryLock(f)
	// The last holder may have removed dir between the open and the lock.
	held, herr := f.Stat()
	now, nerr := os.Lstat(dir)
	if !locked || err != nil || herr != nil || nerr != nil || !os.SameFile(held, now) || !emptyDir(dir) {
		_ = f.Close()
		return nil, false
	}
	return f, true
}

func emptyDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	// What a killed run left may still be in use by its browser.
	if len(entries) > 0 {
		killProfileHolders(dir)
	}
	for _, entry := range entries {
		if removeAllWritable(filepath.Join(dir, entry.Name())) != nil {
			return false
		}
	}
	return true
}

// sweepSlot removes a slot no live run holds.
func sweepSlot(dir string) bool {
	f, ok := takeSlot(dir)
	if ok {
		_ = removeAllWritable(dir)
		_ = f.Close()
	}
	return ok
}

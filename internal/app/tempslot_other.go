//go:build !unix

package app

import "github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"

const tempSlotPrefix = "gs-"

// newRunTemp makes this run's temp directory and returns it with its removal.
func newRunTemp(e env.Env, _ string) (string, func()) {
	base := childTempDir(e)
	if base == "" {
		return "", func() {}
	}
	return randomRunTemp(base)
}

func sweepSlot(string) bool { return false }

// Only unix renames a directory aside and deletes it from a child.
const trashMark = ".trash-"

func discardDir(dir string) { _ = removeAllWritable(dir) }

func sweepTrash(dir string) bool { return removeAllWritable(dir) == nil }

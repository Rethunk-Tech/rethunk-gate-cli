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

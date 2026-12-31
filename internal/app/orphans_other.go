//go:build !linux

package app

// killOrphans has nothing to read: only /proc exposes another process's
// environment.
func killOrphans(string, uint64) {}

func killProfileHolders(string) {}

func liveRunLogs() map[string]bool { return nil }

// processStart has no start time to read off Linux.
func processStart(int) uint64 { return 0 }

// killDeadRunOrphans has nothing to read off Linux.
func killDeadRunOrphans() {}

// pidNamespace has no namespace link to read off Linux.
func pidNamespace() string { return "" }

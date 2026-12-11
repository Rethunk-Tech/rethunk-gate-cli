package app

import "context"

type orphanScanKey struct{}

// withOrphanScan is ctx with the /proc scans for leftover processes on or off.
func withOrphanScan(ctx context.Context, on bool) context.Context {
	return context.WithValue(ctx, orphanScanKey{}, on)
}

// orphanScanOf reports whether a run reads /proc for processes to kill: always,
// unless ctx says otherwise. Each scan reads every process on the host, which a
// suite of hundreds of runs with nothing to find has no use for.
func orphanScanOf(ctx context.Context) bool {
	on, set := ctx.Value(orphanScanKey{}).(bool)
	return on || !set
}

// killGateOrphans is killOrphans for a run that scans.
func killGateOrphans(ctx context.Context, entry string, since uint64) {
	if orphanScanOf(ctx) {
		killOrphans(entry, since)
	}
}

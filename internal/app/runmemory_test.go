package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// Not parallel: it swaps the package's cgroup and systemd seams.
func TestRunMemoryReportsTheCapARunWouldGet(t *testing.T) {
	origWrap, origAvail, origLimit, origUsed, origUnit := applyMemoryWrap, systemdAvailable, cgroupLimit, cgroupUsed, startedByUnit
	t.Cleanup(func() {
		applyMemoryWrap, systemdAvailable, cgroupLimit, cgroupUsed, startedByUnit = origWrap, origAvail, origLimit, origUsed, origUnit
	})
	applyMemoryWrap = true
	startedByUnit = func() bool { return false }
	cgroupUsed = func() uint64 { return 3 << 30 }

	// A fresh scope: the whole size, nothing used yet.
	systemdAvailable = func(env.Env) bool { return true }
	cgroupLimit = func() (uint64, bool) { return 0, false }
	limit, used, ok := runMemory("16G", true, env.Env{})
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(limit, uint64(16<<30)))
	qt.Check(t, qt.Equals(used, uint64(0)))

	// Under an enclosing cap gate does not scope below: that cap and its use.
	cgroupLimit = func() (uint64, bool) { return 8 << 30, true }
	limit, used, ok = runMemory("24G", false, env.Env{})
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(limit, uint64(8<<30)))
	qt.Check(t, qt.Equals(used, uint64(3<<30)))

	// No cap at all: nothing to report.
	systemdAvailable = func(env.Env) bool { return false }
	cgroupLimit = func() (uint64, bool) { return 0, false }
	_, _, ok = runMemory("24G", false, env.Env{})
	qt.Check(t, qt.IsFalse(ok))
	_, _, ok = runMemory("0", true, env.Env{})
	qt.Check(t, qt.IsFalse(ok))
}

// Not parallel: it points the cgroup paths at a fake tree.
func TestCgroupUsedReadsTheTightestLevel(t *testing.T) {
	origProc, origFS := procSelfCgroup, cgroupFS
	t.Cleanup(func() { procSelfCgroup, cgroupFS = origProc, origFS })
	fs := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(fs, rel)
		qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(p), 0o750)))
		qt.Assert(t, qt.IsNil(os.WriteFile(p, []byte(body), 0o600)))
	}
	write("user.slice/memory.max", "17179869184\n")
	write("user.slice/memory.current", "5\n")
	write("user.slice/app.scope/memory.max", "8589934592\n")
	write("user.slice/app.scope/memory.current", "1073741824\n")
	write("user.slice/app.scope/leaf/memory.max", "max\n")
	write("user.slice/app.scope/leaf/memory.current", "7\n")
	write("proc", "0::/user.slice/app.scope/leaf\n")
	procSelfCgroup, cgroupFS = filepath.Join(fs, "proc"), fs
	qt.Check(t, qt.Equals(cgroupUsed(), uint64(1<<30)))
}

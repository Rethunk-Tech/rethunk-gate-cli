package app

import (
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestRunMemoryReportsTheCapARunWouldGet(t *testing.T) {
	t.Parallel()
	stubUnit(t, false)
	set := func(systemd bool, limit uint64) {
		probeChange(t, func(p *memProbes) {
			p.wrap = true
			p.used = func() uint64 { return 3 << 30 }
			p.systemd = func(env.Env) bool { return systemd }
			p.limit = func() (uint64, bool) { return limit, limit > 0 }
		})
	}

	// A fresh scope: the whole size, nothing used yet.
	set(true, 0)
	limit, used, ok := runMemory(testCtx(t), "16G", true, env.Env{})
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(limit, uint64(16<<30)))
	qt.Check(t, qt.Equals(used, uint64(0)))

	// Under an enclosing cap gate does not scope below: that cap and its use.
	set(true, 8<<30)
	limit, used, ok = runMemory(testCtx(t), "24G", false, env.Env{})
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(limit, uint64(8<<30)))
	qt.Check(t, qt.Equals(used, uint64(3<<30)))

	// No cap at all: nothing to report.
	set(false, 0)
	_, _, ok = runMemory(testCtx(t), "24G", false, env.Env{})
	qt.Check(t, qt.IsFalse(ok))
	_, _, ok = runMemory(testCtx(t), "0", true, env.Env{})
	qt.Check(t, qt.IsFalse(ok))
}

func TestCgroupUsedReadsTheTightestLevel(t *testing.T) {
	t.Parallel()
	fs := t.TempDir()
	write := func(rel, body string) { testutil.Write(t, fs, rel, body) }
	write("user.slice/memory.max", "17179869184\n")
	write("user.slice/memory.current", "5\n")
	write("user.slice/app.scope/memory.max", "8589934592\n")
	write("user.slice/app.scope/memory.current", "1073741824\n")
	write("user.slice/app.scope/leaf/memory.max", "max\n")
	write("user.slice/app.scope/leaf/memory.current", "7\n")
	write("proc", "0::/user.slice/app.scope/leaf\n")
	probeChange(t, func(p *memProbes) { p.selfPath, p.cgroupFS = filepath.Join(fs, "proc"), fs })
	qt.Check(t, qt.Equals(probes(testCtx(t)).cgroupUsed(), uint64(1<<30)))
}

package app

import (
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// Not parallel: it replaces readCPU.
func TestBudgetFailExcusesABusyOrUnreadableMachine(t *testing.T) {
	root := gateProject(t, "sleep 0.05")
	testutil.Write(t, root, ".gate.toml", "budget = \"1ms\"\nbudget-fail = true\n\n[gates.g0]\nrun = \"sleep 0.05\"\n")
	original := readCPU
	t.Cleanup(func() { readCPU = original })

	for _, c := range []struct {
		otherCores int
		ok         bool
		code       Code
		says       string
	}{
		{0, true, Findings, "FAIL budget: other work used 0.0 cores, under the 4"},
		{5, true, Success, "not failed for the budget: other work used 5.0 cores"},
		{0, false, Success, "could not be read"},
	} {
		var reads int
		readCPU = func() cpuSample {
			reads++
			at := time.Duration(reads) * time.Second
			return cpuSample{at: time.Unix(0, 0).Add(at), machine: time.Duration(c.otherCores) * at, cpus: 32, ok: c.ok}
		}
		_, stderr, code := runGateTest(t, "-C", root, "--force")
		qt.Check(t, qt.Equals(code, c.code), qt.Commentf("stderr = %q", stderr))
		qt.Check(t, qt.StringContains(stderr, "over the 1ms budget"))
		qt.Check(t, qt.StringContains(stderr, c.says))
	}
}

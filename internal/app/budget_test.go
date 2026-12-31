package app

import (
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// Not parallel: it replaces readCPU.
func TestBudgetFailExcusesABusyOrUnreadableMachine(t *testing.T) {
	original := readCPU
	t.Cleanup(func() { readCPU = original })
	// A fresh project per run: a pass is kept on record, and a kept pass is
	// replayed rather than judged.
	budgetProject := func() string {
		root := gateProject(t, "sleep 0.05")
		testutil.Write(t, root, ".gate.toml", "budget = \"1ms\"\nbudget-fail = true\n\n[gates.g0]\nrun = \"sleep 0.05\"\n")
		return root
	}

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
		_, stderr, code := runGateTest(t, "-C", budgetProject())
		qt.Check(t, qt.Equals(code, c.code), qt.Commentf("stderr = %q", stderr))
		qt.Check(t, qt.StringContains(stderr, "over the 1ms budget"))
		qt.Check(t, qt.StringContains(stderr, c.says))
	}

	// A forced run is warned about as over budget, but no other work could
	// excuse it, so it is never judged: it reads no processor time.
	var reads int
	readCPU = func() cpuSample {
		reads++
		return cpuSample{at: time.Unix(0, 0).Add(time.Duration(reads) * time.Second), cpus: 32, ok: true}
	}
	_, stderr, code := runGateTest(t, "-C", budgetProject(), "--force")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "over the 1ms budget"))
	qt.Check(t, qt.Equals(reads, 0), qt.Commentf("a forced run read processor time %d times", reads))
}

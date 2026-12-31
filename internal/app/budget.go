package app

import (
	"fmt"
	"io"
	"time"
)

// cpuSample is the processor time spent so far by the whole machine and by
// gate with the children it has waited for, and when it was read.
type cpuSample struct {
	at           time.Time
	machine, own time.Duration
	cpus         int
	ok           bool
}

// readCPU reads a cpuSample. A test replaces it.
var readCPU = systemCPU

// busyCores is the number of cores other work has to take for an over-budget
// run to be excused: an eighth of the machine, at least one.
func busyCores(cpus int) float64 { return float64(max(1, cpus/8)) }

// judgeBudget is the status of a passing run that went over a budget-fail
// budget: a failure, unless other work was using the machine between from and
// to, or that cannot be told.
func judgeBudget(stderr io.Writer, from, to cpuSample) Code {
	elapsed := to.at.Sub(from.at)
	if !from.ok || !to.ok || elapsed <= 0 {
		fmt.Fprintln(stderr, "gate: not failed for the budget: the machine's processor time could not be read")
		return Success
	}
	other := max(0, float64((to.machine-from.machine)-(to.own-from.own))/float64(elapsed))
	limit := busyCores(to.cpus)
	if other >= limit {
		fmt.Fprintf(stderr, "gate: not failed for the budget: other work used %.1f cores (%g or more excuses it)\n", other, limit)
		return Success
	}
	fmt.Fprintf(stderr, "gate: FAIL budget: other work used %.1f cores, under the %g that would excuse it\n", other, limit)
	return Findings
}

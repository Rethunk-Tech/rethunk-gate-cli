package detect

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// fuzzStartup is what a target costs beyond its -fuzztime until a run has
// measured it: the instrumented build and the worker start.
const fuzzStartup = 3 * time.Second

// fuzzLanes is how many targets fuzzScript runs at once.
const fuzzLanes = 4

// maxFuzzStateBytes is the size past which reading the state rewrites it with
// only each target's latest line.
const maxFuzzStateBytes = 64 << 10

// FuzzStat is a target's last passing fuzz: unix seconds, and wall cost.
type FuzzStat struct {
	At   int64
	Cost time.Duration
}

// LoadFuzzState reads the per-target history fuzzScript appends to path, the
// latest line per target winning. Missing or malformed history is empty: it
// only orders and sizes a rotation.
func LoadFuzzState(path string) map[string]FuzzStat {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil
	}
	got := map[string]FuzzStat{}
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			continue
		}
		at, err1 := strconv.ParseInt(f[1], 10, 64)
		ms, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if prev, ok := got[f[0]]; !ok || at >= prev.At {
			got[f[0]] = FuzzStat{At: at, Cost: time.Duration(ms) * time.Millisecond}
		}
	}
	if len(data) > maxFuzzStateBytes {
		var b strings.Builder
		for _, k := range slices.Sorted(maps.Keys(got)) {
			fmt.Fprintf(&b, "%s\t%d\t%d\n", k, got[k].At, got[k].Cost.Milliseconds())
		}
		_ = stored.WriteAtomic(path, ".fuzz-", []byte(b.String()))
	}
	return got
}

// RotateFuzz narrows a convention fuzz gate to the targets that fit budget,
// least recently fuzzed first, and has the gate record each pass in statePath.
// A target never fuzzed sorts first; a cost is the last measured one, else
// fuzztime plus startup. The budget is total wall time: the projected finish of
// the busiest of the four lanes. At least one target always runs. A budget of zero
// keeps every target and records nothing.
func RotateFuzz(g Gate, budget, fuzztime time.Duration, state map[string]FuzzStat, statePath string) Gate {
	if g.Source != FuzzSource || budget <= 0 {
		return g
	}
	head, targets := g.Argv[:4], slices.Clone(g.Argv[4:])
	slices.SortStableFunc(targets, func(a, b string) int {
		return cmp.Or(cmp.Compare(state[a].At, state[b].At), strings.Compare(a, b))
	})
	// A package's targets run serially in one worker and share its build, so
	// a later target of a package already chosen costs its fuzztime (or its
	// measured cost) on that package's lane, with no startup.
	var lanes [fuzzLanes]time.Duration
	laneOf := map[string]int{}
	n := 0
	for _, t := range targets {
		cost := fuzztime + fuzzStartup
		st, measured := state[t]
		measured = measured && st.Cost > 0
		if measured {
			cost = st.Cost
		}
		dir := fuzzDir(t)
		lane, grouped := laneOf[dir]
		if grouped {
			if !measured {
				cost = fuzztime
			}
		} else {
			// The group goes on the least-loaded lane, as xargs hands it to the
			// first lane to free up; the run ends when the busiest lane does.
			lane = slices.Index(lanes[:], slices.Min(lanes[:]))
		}
		if n > 0 && max(slices.Max(lanes[:]), lanes[lane]+cost) > budget {
			break
		}
		lanes[lane] += cost
		laneOf[dir] = lane
		n++
	}
	out := g
	out.Argv = append(slices.Clone(head), groupFuzzTargets(targets[:n])...)
	out.Env = maps.Clone(g.Env)
	if out.Env == nil {
		out.Env = map[string]string{}
	}
	out.Env["GATE_FUZZ_STATE"] = statePath
	out.Summary = fmt.Sprintf("go test -fuzz (%d targets)", n)
	if n < len(targets) {
		out.Summary = fmt.Sprintf("go test -fuzz (%d/%d targets, rotating)", n, len(targets))
	}
	return out
}

// fuzzDir is the package of a "dir:Target" argument.
func fuzzDir(target string) string {
	dir, _, _ := strings.Cut(target, ":")
	return dir
}

// groupFuzzTargets puts the targets of one package next to each other,
// packages in order of their first target.
func groupFuzzTargets(targets []string) []string {
	var dirs []string
	byDir := map[string][]string{}
	for _, t := range targets {
		d := fuzzDir(t)
		if _, ok := byDir[d]; !ok {
			dirs = append(dirs, d)
		}
		byDir[d] = append(byDir[d], t)
	}
	out := make([]string, 0, len(targets))
	for _, d := range dirs {
		out = append(out, byDir[d]...)
	}
	return out
}

// fuzzCompile is what each target may cost beyond its -fuzztime in a gate
// timeout: the instrumented build, with one worker on a small runner.
const fuzzCompile = 60 * time.Second

// FuzzTimeout is the time the targets need across the four lanes: a package
// is one worker job taking one compile allowance plus each target's fuzztime,
// handed to the first lane to free up. Never under floor.
func FuzzTimeout(targets []string, fuzztime, floor time.Duration) time.Duration {
	var lanes [fuzzLanes]time.Duration
	counts := map[string]int{}
	var dirs []string
	for _, t := range targets {
		d := fuzzDir(t)
		if counts[d] == 0 {
			dirs = append(dirs, d)
		}
		counts[d]++
	}
	for _, d := range dirs {
		lanes[slices.Index(lanes[:], slices.Min(lanes[:]))] += fuzzCompile + time.Duration(counts[d])*fuzztime
	}
	return max(floor, slices.Max(lanes[:]))
}

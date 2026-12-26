package app

import (
	"maps"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
)

// dedupe makes sure nothing one run schedules runs twice. Gates arrive from
// turbo, package scripts, CI steps and .gate.toml, each honest on its own, and
// two of them can name the same work: a CI step and a configured role running
// one script, a coverage or -race run beside the plain one, or an aggregate script
// whose steps are other gates.
//
// Each gate is broken into the steps it runs (detect.Work), and each step
// runs in one gate only:
//
//   - Gates whose steps are the same in the same directory become one, under
//     the more specific name, carrying both sources.
//   - A step some other gate runs with coverage or -race is dropped: that run
//     is the same suite, measured or race-checked.
//   - A step two gates share stays in the one with fewer steps, the most
//     specific statement of it, and leaves the aggregate.
//
// An aggregate is split rather than dropped whole, because it usually runs
// something no other gate covers -- a root tsc, a version check -- and
// dropping it would stop checking that. A gate left with nothing is dropped.
// Every merge, drop and split is a note, so --list hides nothing.
//
// A gate that runs one script file -- a CI step's `bun run gate` reaching
// scripts/gate.sh -- cannot be split, so it is the other way round: each step
// of another gate that the script's own lines run stays in the script, and
// that gate is split or dropped. What the script never names still runs.
//
// A need of a gate that was merged away or dropped moves to the gates running
// its steps. Where that would leave a run that was satisfiable as written
// waiting on itself, in the order serial and include give it, gates are left
// whole instead: they run twice rather than out of order.
func dedupe(gates []gateSpec, serial bool, include []string) ([]gateSpec, []string) {
	sound := func(g []gateSpec) bool {
		if len(include) > 0 {
			g = orderGates(g, include)
		}
		return checkNeedsOrder(g, serial) == nil
	}
	whole := map[int]bool{}
	out, notes := dedupeExcept(gates, whole)
	if sound(out) || !sound(gates) {
		return out, notes
	}
	for {
		next := wholeCandidates(gates, whole)
		for _, i := range next {
			whole[i] = true
			if out, notes = dedupeExcept(gates, whole); sound(out) {
				return out, notes
			}
			delete(whole, i)
		}
		// No one gate is enough; with every gate whole the run is as written.
		whole[next[0]] = true
		if out, notes = dedupeExcept(gates, whole); sound(out) {
			return out, notes
		}
	}
}

// wholeCandidates is the gates not yet left whole, needed ones first.
func wholeCandidates(gates []gateSpec, whole map[int]bool) []int {
	var needed, rest []int
	for i, g := range gates {
		switch {
		case whole[i]:
		case slices.ContainsFunc(gates, func(o gateSpec) bool { return slices.Contains(o.needs, g.role) }):
			needed = append(needed, i)
		default:
			rest = append(rest, i)
		}
	}
	return append(needed, rest...)
}

// dedupeExcept is one pass of dedupe that leaves the gates in whole as they are.
func dedupeExcept(gates []gateSpec, whole map[int]bool) ([]gateSpec, []string) {
	gates = slices.Clone(gates)
	work := make([][]detect.Step, len(gates))
	for i, g := range gates {
		work[i] = detect.Work(g.dir, gateCommand(g))
	}

	alive := make([]bool, len(gates))
	for i := range gates {
		alive[i] = gates[i].role != ""
	}
	pinned := pinDifferentContext(gates, work, alive)
	for i := range whole {
		pinned[i], alive[i] = true, false
	}
	// moved names, for a gate merged away or dropped, the gates now running
	// its steps, so that a need naming it still waits for them.
	moved := map[string][]string{}
	notes := mergeSameWork(gates, work, alive, moved)

	p := dedupePlan{gates: gates, work: work, claims: scriptClaims(gates, work, alive)}
	p.holders = p.stepHolders(alive)

	var out []gateSpec
	for i := range gates {
		if pinned[i] {
			out = append(out, gates[i])
			continue
		}
		if !alive[i] {
			if gates[i].role == "" {
				out = append(out, gates[i])
			}
			continue
		}
		g, keep, covered, note := p.resolve(i)
		if note != "" {
			notes = append(notes, note)
		}
		if keep {
			plain, e2e, ok := splitE2E(g)
			out = append(out, plain)
			if ok {
				out = append(out, e2e)
			}
		} else {
			moved[g.role] = covered
		}
	}
	moveNeeds(out, moved)
	return out, notes
}

// mergeSameWork folds gates whose steps are the same in the same directory
// into the more specific one, clearing alive for the one merged away.
func mergeSameWork(gates []gateSpec, work [][]detect.Step, alive []bool, moved map[string][]string) []string {
	var notes []string
	for i := range gates {
		for j := i + 1; j < len(gates) && alive[i]; j++ {
			if !alive[j] || gates[i].dir != gates[j].dir || !slices.Equal(stepKeys(work[i]), stepKeys(work[j])) {
				continue
			}
			keep, lose := gates[i], gates[j]
			if moreSpecific(lose.role, keep.role) {
				keep, lose = lose, keep
			}
			gates[i], alive[j] = merge(keep, lose), false
			moved[lose.role] = []string{keep.role}
			notes = append(notes, "merged "+lose.role+" into "+keep.role+
				": both run `"+keep.display+"` in the same directory")
		}
	}
	return notes
}

// moveNeeds points every need naming a gate that is no longer scheduled at the
// gates in moved.
func moveNeeds(gates []gateSpec, moved map[string][]string) {
	for _, g := range gates {
		delete(moved, g.role)
	}
	for i, g := range gates {
		var needs []string
		var add func(name string)
		add = func(name string) {
			to, ok := moved[name]
			if !ok {
				needs = detect.AppendUnique(needs, name)
				return
			}
			for _, role := range to {
				add(role)
			}
		}
		for _, name := range g.needs {
			add(name)
		}
		gates[i].needs = needs
	}
}

// pinDifferentContext takes out of the plan every gate that shares its steps
// and directory with a gate under another context, clearing alive for it.
// Merging or splitting those would drop one gate's guard or environment, so
// each runs whole.
func pinDifferentContext(gates []gateSpec, work [][]detect.Step, alive []bool) []bool {
	pinned := make([]bool, len(gates))
	for i := range gates {
		for j := i + 1; j < len(gates); j++ {
			if alive[i] && alive[j] && gates[i].dir == gates[j].dir && slices.Equal(stepKeys(work[i]), stepKeys(work[j])) && differentContext(gates[i], gates[j]) {
				pinned[i], pinned[j] = true, true
			}
		}
	}
	for i, p := range pinned {
		if p {
			alive[i] = false
		}
	}
	return pinned
}

// differentContext reports whether two gates with the same steps still run
// them under different conditions: another requires probe, another dependency
// set, or another value for a shared env key. Folding those would drop a
// gate's guard or its environment and let a bare run pass without running it.
func differentContext(a, b gateSpec) bool {
	if a.requires != b.requires || !slices.Equal(slices.Sorted(slices.Values(a.needs)), slices.Sorted(slices.Values(b.needs))) {
		return true
	}
	for k, v := range a.env {
		if w, ok := b.env[k]; ok && w != v {
			return true
		}
	}
	return false
}

// dedupePlan is what deciding which gate keeps a shared step needs.
type dedupePlan struct {
	gates  []gateSpec
	work   [][]detect.Step
	claims [][]detect.Step
	// holders[dir][key] is every live gate running that step there.
	holders map[string]map[string][]int
}

func (p *dedupePlan) stepHolders(alive []bool) map[string]map[string][]int {
	holders := map[string]map[string][]int{}
	for i := range p.gates {
		if !alive[i] {
			continue
		}
		dir := p.gates[i].dir
		if holders[dir] == nil {
			holders[dir] = map[string][]int{}
		}
		for _, k := range stepKeys(append(slices.Clone(p.work[i]), p.claims[i]...)) {
			holders[dir][k] = append(holders[dir][k], i)
		}
	}
	return holders
}

func (p *dedupePlan) claimed(i int, key string) bool {
	return slices.ContainsFunc(p.claims[i], func(s detect.Step) bool { return s.Key == key })
}

func (p *dedupePlan) size(i int) int { return len(stepKeys(p.work[i])) }

// owner is the gate a shared step stays in: a default run's gate before an
// opt-in e2e one, an unexcused gate before one whose failure is allowed, then
// a script that runs it, then the fewest steps, then the first scheduled.
func (p *dedupePlan) owner(key string, held []int) int {
	return slices.MinFunc(held, func(a, b int) int {
		if p.gates[a].e2e != p.gates[b].e2e {
			if p.gates[a].e2e {
				return 1
			}
			return -1
		}
		if p.gates[a].allowFailure != p.gates[b].allowFailure {
			if p.gates[a].allowFailure {
				return 1
			}
			return -1
		}
		if ca, cb := p.claimed(a, key), p.claimed(b, key); ca != cb {
			if ca {
				return -1
			}
			return 1
		}
		if p.size(a) != p.size(b) {
			return p.size(a) - p.size(b)
		}
		return a - b
	})
}

// coveredBy is the gate that runs step s of gate i instead, or -1 when gate i
// keeps it. instrumented names how, when the other gate runs it with coverage
// or -race.
func (p *dedupePlan) coveredBy(i int, s detect.Step) (by int, instrumented string) {
	byKey := p.holders[p.gates[i].dir]
	for _, k := range slices.Sorted(maps.Keys(byKey)) {
		held := byKey[k]
		if plain, how := (detect.Step{Key: k}).Instrumented(); how != "" && plain == s.Key && !slices.Contains(held, i) {
			if o := p.owner(k, held); !p.excused(i, o) {
				return o, how
			}
			// A run a default run skips, or whose failure the run excuses,
			// does not stand in for one it would neither skip nor excuse:
			// deferring to it is how a suite stops counting at all.
			continue
		}
	}
	if o := p.owner(s.Key, byKey[s.Key]); o != i {
		return o, ""
	}
	return -1, ""
}

// excused reports whether keeping the step in j rather than i would stop it
// counting: j's run is skipped by default, or its failure allowed, and i's is
// neither.
func (p *dedupePlan) excused(i, j int) bool {
	return (p.gates[j].e2e && !p.gates[i].e2e) ||
		(p.gates[j].allowFailure && !p.gates[i].allowFailure)
}

// resolve decides what becomes of gate i: kept whole, dropped, or split to
// the steps no other gate runs. note is empty when nothing changed.
func (p *dedupePlan) resolve(i int) (g gateSpec, keep bool, covered []string, note string) {
	var kept []detect.Step
	var before []string
	var need []string
	instrumented := ""
	for _, s := range p.work[i] {
		by, how := p.coveredBy(i, s)
		switch {
		case by < 0:
			kept = append(kept, s)
			for _, role := range before {
				need = detect.AppendUnique(need, role)
			}
		case !slices.Contains(covered, p.gates[by].role):
			covered = append(covered, p.gates[by].role)
		}
		if by >= 0 {
			role := p.gates[by].role
			before = detect.AppendUnique(before, role)
		}
		if how != "" {
			instrumented = how
		}
	}
	g = p.gates[i]
	switch {
	case len(covered) == 0:
		return g, true, nil, ""
	case len(kept) == 0 && instrumented != "" && len(covered) == 1:
		return g, false, covered, "dropped " + g.role + " (`" + g.display + "`): " + covered[0] + " runs the same suite with " + instrumented
	case len(kept) == 0:
		return g, false, covered, "dropped " + g.role + " (`" + g.display + "`): " + already(covered) + " everything it does"
	}
	texts := make([]string, len(kept))
	for n, s := range kept {
		texts[n] = s.Text
	}
	g.display = strings.Join(texts, " && ")
	g.argv = shellArgv(g.display)
	g.source += ", split"
	if len(need) > 0 {
		g.needs = slices.Clone(g.needs)
		for _, role := range need {
			g.needs = detect.AppendUnique(g.needs, role)
		}
	}
	return g, true, covered, "split " + g.role + " to `" + g.display + "`: " + already(covered) + " the rest"
}

// splitE2E separates a split aggregate's browser steps from the rest, so the
// rest stays in a default run. Only a gate classified e2e by what it runs is
// split: one a config entry marked e2e is skipped whole, as asked.
func splitE2E(g gateSpec) (plain, e2e gateSpec, ok bool) {
	if !g.e2e || !strings.HasSuffix(g.source, ", split") {
		return g, g, false
	}
	var rest, browser []string
	for _, s := range detect.Work(g.dir, g.display) {
		if detect.IsE2E(g.dir, "", shellArgv(s.Text)) {
			browser = append(browser, s.Text)
		} else {
			rest = append(rest, s.Text)
		}
	}
	if len(rest) == 0 || len(browser) == 0 {
		return g, g, false
	}
	plain, e2e = g, g
	plain.display, plain.e2e = strings.Join(rest, " && "), false
	plain.argv = shellArgv(plain.display)
	e2e.role += ":e2e"
	e2e.display = strings.Join(browser, " && ")
	e2e.argv = shellArgv(e2e.display)
	return plain, e2e, true
}

// scriptClaims is, per gate that runs one script file, the steps of other
// gates in its directory that the script runs. A gate whose own script the
// other already claims is left alone, so two scripts naming each other do not
// drop each other. An e2e or allow-failure script claims nothing: moving a
// step into it would skip or excuse that step.
func scriptClaims(gates []gateSpec, work [][]detect.Step, alive []bool) [][]detect.Step {
	claims := make([][]detect.Step, len(gates))
	for i, g := range gates {
		if !alive[i] || g.e2e || g.allowFailure || len(work[i]) != 1 {
			continue
		}
		lines, ok := detect.ScriptLines(g.dir, work[i][0])
		if !ok {
			continue
		}
		for j := range gates {
			if j == i || !alive[j] || gates[j].dir != g.dir ||
				slices.ContainsFunc(claims[j], func(s detect.Step) bool { return s.Key == work[i][0].Key }) {
				continue
			}
			for _, s := range work[j] {
				if s.Key != work[i][0].Key && detect.Covered(g.dir, s, lines) {
					claims[i] = append(claims[i], s)
				}
			}
		}
	}
	return claims
}

// already names the gates a step moved to, as the subject of "already run".
func already(gates []string) string {
	if len(gates) == 1 {
		return gates[0] + " already runs"
	}
	return strings.Join(gates, ", ") + " already run"
}

// gateCommand is the command line a gate runs, as a shell would read it.
func gateCommand(g gateSpec) string {
	if len(g.argv) == 3 && slices.Equal(shellArgv(g.argv[2]), g.argv) {
		return g.argv[2]
	}
	return strings.Join(g.argv, " ")
}

// stepKeys is a gate's steps as a sorted set, for comparing two gates.
func stepKeys(steps []detect.Step) []string {
	keys := make([]string, len(steps))
	for i, s := range steps {
		keys[i] = s.Key
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// moreSpecific reports whether name a says more than b: test:unit over test.
func moreSpecific(a, b string) bool {
	if na, nb := strings.Count(a, ":"), strings.Count(b, ":"); na != nb {
		return na > nb
	}
	return len(a) > len(b)
}

// merge folds lose into keep: one gate, both origins, and the stricter of
// each setting, so merging never loosens what either declaration asked for.
func merge(keep, lose gateSpec) gateSpec {
	keep.source += "; also " + lose.role + " from " + lose.source
	keep.serial = keep.serial || lose.serial
	keep.needs = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(keep.needs), lose.needs...))))
	keep.e2e = keep.e2e && lose.e2e
	keep.allowFailure = keep.allowFailure && lose.allowFailure
	if !keep.hasTimeout && lose.hasTimeout {
		keep.timeout, keep.hasTimeout = lose.timeout, true
	}
	// An isolation answer is a statement about the command, not a
	// strictness, so a merged gate takes the only one either side made.
	if !keep.hasIsolate && lose.hasIsolate {
		keep.isolate, keep.hasIsolate = lose.isolate, true
	}
	for k, v := range lose.env {
		if _, set := keep.env[k]; !set {
			if keep.env == nil {
				keep.env = map[string]string{}
			} else {
				keep.env = maps.Clone(keep.env)
			}
			keep.env[k] = v
		}
	}
	return keep
}

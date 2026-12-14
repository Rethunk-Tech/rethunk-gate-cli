package app

import (
	"context"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// inertWalk is how many first-parent commits back the base of a reuse is
// looked for.
const inertWalk = 200

// conventionGates ignore the top-level inert list: gitleaks scans from the
// head of its last pass, so reusing it over an advanced head would leave
// commits unscanned, and the others read files no glob can vouch for.
var conventionGates = []string{gitleaksRole, "markdown", "canon", "workflows"}

// inertMatch reports whether the repo-relative slash path p matches the glob,
// where "**" stands for any number of directories.
func inertMatch(glob, p string) bool {
	return matchSegments(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchSegments(pat, parts []string) bool {
	if len(pat) == 0 {
		return len(parts) == 0
	}
	if pat[0] == "**" {
		for skip := range len(parts) + 1 {
			if matchSegments(pat[1:], parts[skip:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	if ok, err := path.Match(pat[0], parts[0]); err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], parts[1:])
}

// firstNotInert is the first changed path no glob covers, or "".
func firstNotInert(globs, changed []string) string {
	for _, p := range changed {
		if !slices.ContainsFunc(globs, func(g string) bool { return inertMatch(g, p) }) {
			return p
		}
	}
	return ""
}

// inertOnlyDirt reports whether the tree is dirty only in paths inert for
// every non-convention gate: the uncommitted tracked changes and untracked
// files, the set planInert reads. Convention gates are left out because their
// lists never cover the top level and they take no part in the decision.
func inertOnlyDirt(ctx context.Context, opts options) bool {
	e := opts.environ()
	tracked, ok1 := gitPaths(ctx, e, opts.root, 0, "diff", "--name-only", "--no-renames", "-z", "HEAD")
	untracked, ok2 := gitPaths(ctx, e, opts.root, 0, "ls-files", "--others", "--exclude-standard", "--full-name", "-z")
	changed := slices.Concat(tracked, untracked)
	if !ok1 || !ok2 || len(changed) == 0 {
		return false
	}
	counted := 0
	for _, g := range opts.gates {
		if slices.Contains(conventionGates, g.role) {
			continue
		}
		counted++
		if len(g.inert) == 0 || firstNotInert(g.inert, changed) != "" {
			return false
		}
	}
	return counted > 0
}

// settleInertDirt makes a record of docs-only dirt stand for HEAD as
// committed, so it matches once the inert files go.
func settleInertDirt(ctx context.Context, opts options, rec *record) {
	if rec.Dirty && inertOnlyDirt(ctx, opts) {
		rec.Dirty, rec.Status = false, stored.CleanStatus()
	}
}

// settleInertState is settleInertDirt for the tree just read: a tree dirty only
// in inert paths reads as HEAD committed, which is what its record stands for.
func settleInertState(ctx context.Context, opts options, state *stored.State) {
	if state.OK && state.Dirty && inertOnlyDirt(ctx, opts) {
		state.Dirty, state.Status = false, stored.CleanStatus()
	}
}

// inertPlan is what a bare run here would take from an ancestor's pass.
type inertPlan struct {
	// base is the ancestor commit whose pass is the base, baseTree its tree.
	base, baseTree string
	// reuse maps a gate's index to its stored result.
	reuse map[int]result
	// why is each gate's verdict by role: "reuse" or the reason it runs.
	why map[string]string
}

// planInert decides which gates a bare run may answer from the nearest
// first-parent ancestor with a stored pass: those that passed there within
// inertMaxAge and whose every changed path since, uncommitted and untracked
// included, is inert for them. portable is the run's fingerprint.
func planInert(ctx context.Context, opts options, portable string) inertPlan {
	opts = opts.withEnv(ctx)
	plan := inertPlan{reuse: map[int]result{}, why: map[string]string{}}
	fail := func(reason string) inertPlan {
		for _, g := range opts.gates {
			plan.why[g.role] = reason
		}
		return plan
	}
	if opts.root == "" || opts.partial || opts.force || opts.e2e || opts.forceCache || opts.quick {
		return inertPlan{}
	}
	dir, ok := treePassDir(ctx, opts.root)
	if !ok {
		return fail("no-base")
	}
	e := opts.environ()
	log, ok := gitPaths(ctx, e, opts.root, '\n', "log", "--first-parent", "-n", strconv.Itoa(inertWalk), "--format=%H %T", "HEAD")
	if !ok {
		return fail("no-base")
	}
	var base record
	for _, line := range log {
		sha, tree, _ := strings.Cut(line, " ")
		if rec, ok := readTreePass(dir, tree); ok {
			base, plan.base, plan.baseTree = rec, sha, tree
			break
		}
	}
	if plan.base == "" {
		return fail("no-base")
	}
	committed, ok1 := gitPaths(ctx, e, opts.root, 0, "diff-tree", "-r", "--name-only", "--no-renames", "-z", plan.baseTree, "HEAD^{tree}")
	tracked, ok2 := gitPaths(ctx, e, opts.root, 0, "diff", "--name-only", "--no-renames", "-z", "HEAD")
	untracked, ok3 := gitPaths(ctx, e, opts.root, 0, "ls-files", "--others", "--exclude-standard", "--full-name", "-z")
	if !ok1 || !ok2 || !ok3 {
		return fail("no-base")
	}
	changed := slices.Concat(committed, tracked, untracked)
	switch {
	case slices.ContainsFunc(changed, func(p string) bool { return path.Base(p) == ".gate.toml" }):
		return fail("config-changed")
	case base.PortableFingerprint == "" || base.PortableFingerprint != portable:
		return fail("fingerprint")
	}
	now := time.Now()
	for i, g := range opts.gates {
		stored := slices.IndexFunc(base.Gates, func(r result) bool { return g.role != "" && r.Name == g.role })
		var sr result
		if stored >= 0 {
			sr = base.Gates[stored]
		}
		switch age := now.Sub(sr.RanAt); {
		case len(g.inert) == 0:
			plan.why[g.role] = "no-inert"
		case stored < 0 || sr.Status != "ok":
			plan.why[g.role] = "failed-at-base"
		case sr.RanAt.IsZero() || age < 0 || age >= inertMaxAge:
			plan.why[g.role] = "expired"
		default:
			if p := firstNotInert(g.inert, changed); p != "" {
				plan.why[g.role] = "not-inert:" + p
				continue
			}
			plan.why[g.role] = "reuse"
			plan.reuse[i] = sr
		}
	}
	return plan
}

// gitPaths runs git in root and splits its output on sep (0 or '\n').
func gitPaths(ctx context.Context, e env.Env, root string, sep byte, args ...string) ([]string, bool) {
	out, err := e.GitCommand(ctx, "", root, args...).Output()
	if err != nil {
		return nil, false
	}
	var lines []string
	for s := range strings.SplitSeq(string(out), string(rune(sep))) {
		if s != "" {
			lines = append(lines, s)
		}
	}
	return lines, true
}

// reusedResult is gate g answered from its stored result sr.
func reusedResult(g gateSpec, sr result, base string) gateResult {
	var elapsed time.Duration
	if sr.Ms != nil {
		elapsed = time.Duration(*sr.Ms) * time.Millisecond
	}
	return gateResult{
		spec: g, ran: true, started: true, reused: true, reusedFrom: base[:min(7, len(base))],
		code: Success, elapsed: elapsed, logPath: sr.Log, ranAt: sr.RanAt,
	}
}

// verdicts is each gate's answer for a listing: "reuse (inert since SHA)" or
// the reason a run would run it.
func (p inertPlan) verdicts() map[string]string {
	out := make(map[string]string, len(p.why))
	for role, why := range p.why {
		if why == "reuse" {
			why = "reuse since " + p.base[:min(7, len(p.base))]
		}
		out[role] = why
	}
	return out
}

// takePriorRuns reads what earlier runs settle for this one: the gates that
// failed last time, and, when the tree was read, the gates planInert reuses,
// which fill results.
func takePriorRuns(ctx context.Context, opts *options, treeOK bool, portable string, results []gateResult) {
	opts.failedBefore = lastFailedGates(*opts)
	if !treeOK {
		return
	}
	plan := planInert(ctx, *opts, portable)
	for i, sr := range plan.reuse {
		results[i] = reusedResult(opts.gates[i], sr, plan.base)
	}
	if len(plan.reuse) > 0 {
		opts.inertBase = plan.baseTree
	}
}

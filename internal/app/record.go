package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// recordSchema is bumped on any change a reader must know about. See
// docs/USAGE.md, Result record.
const recordSchema = stored.Schema

// recordNotFresh is the exit for a missing record or one that is not true of
// this tree. A fresh record whose run failed returns that run's own exit.
const recordNotFresh Code = 1

// recordHelp must not outgrow the top-level help. A subcommand whose help
// outgrows the tool's own stops being read.
const recordHelp = `usage: gate [-C <path>] [--json] record [GATE...]

Prints the last result record for this project. Exits 0 only when that
record is schema 3, names the current HEAD and this tree's status hash,
the run exited 0, and partial is false. A missing record, a stale tree, a
partial run, or a failed run exits non-zero.

gate --json record prints the record as JSON with fresh and reason
(missing, stale, partial, failed, or null) and current (head, status,
dirty) for the tree just read. That line stays on stderr.

It also prints reuse: whether a run of the named gates here (all of them
when none are named) would answer from that stored pass instead of
running, decided by the same check a bare run's skip takes. reusable is
false with the reason why not: missing, unreadable, stale, partial, failed,
expired, not a bare run, forced, gates, fingerprint, dirty, no gates, no
project, or detection. In text mode, naming gates prints that verdict as a
reuse row, and a name that is not a gate here exits 129.

It never runs a gate. The only write is a stored pass borrowed from
another worktree, and only a run adopts one: a read carries it in memory
and leaves the file alone.

Full reference: docs/USAGE.md
`

// record is the last run's outcome for one project root, kept so a tool that
// did not start the run -- a dashboard, an agent picking up work -- can tell
// whether the tree in front of it has passed. It is only true of the commit
// and status it names; a reader compares head and status before trusting it.
type record struct {
	Schema int    `json:"schema"`
	Root   string `json:"root"`
	Head   string `json:"head"`
	Dirty  bool   `json:"dirty"`
	Status string `json:"status"`

	// Partial marks a `gate run <names>` run: only the named gates ran, so a
	// pass here is not the project's whole gate passing.
	Partial bool `json:"partial"`
	// Holes is a check a gate skipped, or a role left out for want of a tool:
	// a merge of named runs stays partial while any run had one.
	Holes bool `json:"holes,omitempty"`
	// Tree is the work tree's git tree id at the start of the run, so a commit
	// of exactly that tree can carry the record to its own head.
	Tree string `json:"tree,omitempty"`
	// Inputs is the hash of the linked folders .gate.toml names, at the start.
	Inputs   string    `json:"inputs,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Exit     int       `json:"exit"`

	// Fingerprint hashes each gate's argv, dir, env, timeout and
	// allow-failure, so a changed command (in an ignored .gate.toml or the
	// user config) or a different limit is not mistaken for the same run.
	Fingerprint string `json:"fingerprint,omitempty"`
	// PortableFingerprint is Fingerprint with the root's path taken out, so
	// another worktree of the repository can tell this pass is its own.
	PortableFingerprint string `json:"portable_fingerprint,omitempty"`

	// LoadWaitMs is how long the run waited for the machine to quiet down
	// before its first gate; the budget judges wall time minus this.
	LoadWaitMs int64 `json:"load_wait_ms,omitempty"`

	// Version (the gitleaks binary's) and GitleaksCfg say what the gitleaks gate in Gates ran under,
	// so a later run scans only the commits since Head when both still hold.
	Version string `json:"version,omitempty"`

	// Base is the tree of the ancestor pass some gates in Gates were reused
	// from (those marked reused).
	Base        string `json:"base,omitempty"`
	GitleaksCfg string `json:"gitleaks_cfg,omitempty"`

	// Gates are the same objects --ndjson emits, in declaration order.
	Gates []result `json:"gates"`
}

// writeRecord replaces root's record atomically: a reader polling the file
// sees the previous run or this one, never half of either.
func writeRecord(e env.Env, rec record) error {
	path, err := stored.Path(e, rec.Root)
	if err != nil {
		return err
	}
	return writeRecordAt(path, rec)
}

func writeRecordAt(path string, rec record) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return stored.WriteAtomic(path, ".record-", append(data, '\n'))
}

func writeRecordAtIfChanged(path string, rec record) error {
	old, err := readRecordAt(path)
	if err == nil && old.Schema == rec.Schema && old.Head == rec.Head && old.Fingerprint == rec.Fingerprint &&
		old.Exit == 0 && !old.Partial {
		return nil
	}
	return writeRecordAt(path, rec)
}

func decodeRecord(data []byte) (record, error) {
	var rec record
	err := json.Unmarshal(data, &rec)
	return rec, err
}

// loadRecord reads the record written for root, keyed the same way writeRecord
// keys it.
func loadRecord(e env.Env, root string) (record, error) {
	data, err := stored.Read(e, root)
	if err != nil {
		return record{}, err
	}
	return decodeRecord(data)
}

func writeRecordText(w io.Writer, rec record) error {
	// The key column is as wide as the longest gate name, and never narrower
	// than the longest header ("finished").
	pad := 9
	for _, g := range rec.Gates {
		pad = max(pad, len(cmp.Or(g.Name, g.Display))+1)
	}
	write := func(format string, args ...any) error {
		format = strings.Replace(format, "%-9s", "%-"+strconv.Itoa(pad)+"s", 1)
		_, err := fmt.Fprintf(w, format, args...)
		return err
	}
	if err := write("%-9s%d\n", "schema", rec.Schema); err != nil {
		return err
	}
	if err := write("%-9s%s\n", "root", rec.Root); err != nil {
		return err
	}
	if err := write("%-9s%s\n", "head", rec.Head); err != nil {
		return err
	}
	if err := write("%-9s%t\n", "dirty", rec.Dirty); err != nil {
		return err
	}
	if err := write("%-9s%s\n", "status", rec.Status); err != nil {
		return err
	}
	if err := write("%-9s%t\n", "partial", rec.Partial); err != nil {
		return err
	}
	if err := write("%-9s%d\n", "exit", rec.Exit); err != nil {
		return err
	}
	if err := write("%-9s%s\n", "started", rec.Started.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := write("%-9s%s\n", "finished", rec.Finished.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	for _, g := range rec.Gates {
		name := g.Name
		if name == "" {
			name = g.Display
		}
		row := g.Status
		if g.Status != "ok" {
			if g.Reason != "" {
				row += "  " + g.Reason
			}
			if g.Ms != nil {
				row += "  " + (time.Duration(*g.Ms) * time.Millisecond).String()
			}
			if g.Log != "" {
				row += "  " + g.Log
			}
		}
		if err := write("%-9s%s\n", name, row); err != nil {
			return err
		}
	}
	return nil
}

// currentTree is the tree stored.ReadTree just returned, beside the stored record
// so a reader can see which head the verdict compared.
type currentTree struct {
	Head   string `json:"head"`
	Status string `json:"status"`
	Dirty  bool   `json:"dirty"`
}

// recordReuse is the read-only answer to "would a run of these gates here
// answer from the stored pass?". It is decided by findReuse, the same check a
// bare run's skip takes, so the two can never disagree.
type recordReuse struct {
	Reusable bool `json:"reusable"`
	// Reason is null exactly when Reusable: the same spelling the freshness
	// verdict uses, so a reader can test one field per question.
	Reason any `json:"reason"`
	// Gates is each gate with inert globs: "reuse since SHA" or why a run
	// would run it. Present only when some gate has them.
	Gates map[string]string `json:"gates,omitempty"`
}

// writeRecordView prints the stored record plus whether it is fresh. A nil
// record is a missing file: only fresh and reason, so a zero record is not
// invented. reason is null when the record is fresh. current is the tree
// the verdict used, and it is not stored. reuse is the verdict for the gate
// set the caller asked about, and it is not stored either.
func writeRecordView(w io.Writer, rec *record, state stored.State, fresh bool, reason string, reuse recordReuse) error {
	var reasonVal any
	if reason != "" {
		reasonVal = reason
	}
	if rec == nil {
		return writeJSON(w, struct {
			Schema int         `json:"schema"`
			Fresh  bool        `json:"fresh"`
			Reason any         `json:"reason"`
			Reuse  recordReuse `json:"reuse"`
		}{recordSchema, fresh, reasonVal, reuse})
	}
	return writeJSON(w, struct {
		record
		Fresh   bool        `json:"fresh"`
		Reason  any         `json:"reason"`
		Current currentTree `json:"current"`
		Reuse   recordReuse `json:"reuse"`
	}{
		record:  *rec,
		Fresh:   fresh,
		Reason:  reasonVal,
		Current: currentTree{Head: state.Head, Status: state.Status, Dirty: state.Dirty},
		Reuse:   reuse,
	})
}

// reuseVerdict is reuse of the gate set named on the command line, if any.
func reuseVerdict(reusable bool, why string, gates map[string]string) recordReuse {
	if reusable {
		return recordReuse{Reusable: true, Gates: gates}
	}
	return recordReuse{Reason: why, Gates: gates}
}

// onRequestOnly is whether a bare run leaves g out: e2e and fuzz gates run
// only when asked for.
// judged is the gates a bare run judges, as dropE2E leaves them.
func (o options) judged() []gateSpec {
	return slices.DeleteFunc(slices.Clone(o.gates), o.leavesOut)
}

// recordReuseFor answers the reuse question for dir by building the same gate
// list a run would, then asking the same checks a run's skip does. It never
// writes: a pass borrowed from another worktree is carried in memory only, as
// `gate record` always has.
//
// With no roles it is findReuse, the skip a bare run takes. With roles it is
// the same checks narrowed to the set named: that stored record must name this
// tree, have exited 0, carry exactly those gates, all ok, and hash to the same
// fingerprint a run of them computes now.
func recordReuseFor(ctx context.Context, run *runState, dir string, roles []string, tree *stored.State, stderr io.Writer) (bool, string, map[string]string) {
	fresh := func() *runState {
		return &runState{
			opts:       options{env: env.From(ctx), memory: defaultMemory, outcome: &runOutcome{}, forceCache: run.opts.forceCache, tree: tree},
			timeout:    run.timeout,
			timeoutSet: run.timeoutSet,
			budget:     defaultBudget,
		}
	}
	st := fresh()
	// A bare read asks detection quietly: this report is read by tools on
	// projects gate may not gate at all, and "no gates detected" for every
	// such checkout would be noise on a report that has its own answer.
	log := stderr
	if len(roles) == 0 {
		log = io.Discard
	}
	project, _, code, ok := st.detectGates(ctx, dir, roles, log)
	if !ok {
		if code == InvalidUsage {
			// A name that does not exist here, or a config error: the caller's
			// invocation is the problem, and stderr already says which.
			return false, "no gates", nil
		}
		return false, "detection", nil
	}
	// A run settles each gate's timeout before it decides on reuse, and the
	// fingerprint hashes that limit: without this step every answer would be
	// "fingerprint".
	st.prepareGates(ctx, &project, roles)
	opts := st.opts
	if len(roles) == 0 {
		opts.gates = opts.judged()
		if len(opts.gates) == 0 {
			return false, "no gates", nil
		}
		_, why := findReuse(ctx, project.Root, opts, false, io.Discard)
		_, portable := gateFingerprints(ctx, opts)
		inert := map[string]string{}
		for role, v := range planInert(ctx, opts, portable).verdicts() {
			if i := slices.IndexFunc(opts.gates, func(g gateSpec) bool { return g.role == role }); i >= 0 && len(opts.gates[i].inert) > 0 {
				inert[role] = v
			}
		}
		return why == "", why, inert
	}
	if len(opts.gates) == 0 {
		return false, "gates", nil
	}
	full := fresh()
	full.detected, full.detectedCfg, full.hasDetected = st.detected, st.detectedCfg, st.hasDetected
	_, why := coveringPass(ctx, full, dir, project.Root, opts, roles)
	return why == "", why, nil
}

// namedReuseRow is the text form's reuse row for the named gates, empty when
// none are named. ok is false for a name that is not a gate here, which
// recordReuseFor reports as "no gates" after detection said so on stderr.
func namedReuseRow(ctx context.Context, run *runState, dir string, roles []string, tree *stored.State, stderr io.Writer) (row string, ok bool) {
	if len(roles) == 0 {
		return "", true
	}
	reusable, why, _ := recordReuseFor(ctx, run, dir, roles, tree, stderr)
	switch {
	case reusable:
		return "yes", true
	case why == "no gates":
		return "", false
	}
	return "no: " + why, true
}

// coveringPass is the stored pass a run of the named roles answers from: one
// over exactly opts.gates, else a full bare run holding each of them. Then the
// fingerprint to trust is the whole run's, and covering the asked-for gates
// is what makes that pass this set's answer. full is a run state to detect
// the bare set with; why is empty exactly when a pass was found.
func coveringPass(ctx context.Context, full *runState, dir, root string, opts options, roles []string) (record, string) {
	rec, why := requestedPass(ctx, root, opts, roles)
	if why != "gates" {
		return rec, why
	}
	// The same project and configuration when full already detected it, built
	// for no names this time.
	var fullProj detect.Project
	var ok bool
	if full.hasDetected {
		full.opts.gates, full.opts.optIn, full.opts.failed = nil, nil, false
		fullProj, _, ok = full.buildGates(ctx, full.detected, full.detectedCfg, nil, io.Discard)
	} else {
		fullProj, _, _, ok = full.detectGates(ctx, dir, nil, io.Discard)
	}
	if !ok {
		return record{}, "gates"
	}
	full.prepareGates(ctx, &fullProj, nil)
	fullOpts := full.opts
	fullOpts.gates = fullOpts.judged()
	return requestedPass(ctx, root, fullOpts, roles)
}

// skipNamed answers a named run from a stored pass that covers it, as
// skipUnchanged does for a bare one. false means the caller must run.
func (st *runState) skipNamed(ctx context.Context, dir, root string, roles []string, stdout io.Writer) bool {
	opts := st.opts.withEnv(ctx)
	if root == "" || opts.force || opts.ndjson || opts.e2e || opts.forceCache || opts.failed || opts.quick || opts.wantsRun() {
		return false
	}
	full := *st
	full.opts.gates, full.opts.optIn = nil, nil
	rec, why := coveringPass(ctx, &full, dir, root, opts, roles)
	if why != "" {
		return false
	}
	opts.outcome.markReused(passReuse{rec: rec, from: stored.Canonical(root)})
	if !opts.quiet {
		fmt.Fprintf(stdout, "gate: ok (unchanged since %s)\n", rec.Finished.Local().Format("15:04:05"))
	}
	return true
}

// wantsRun reports a flag asking for what only a run produces: its log, its
// profile, or gates one at a time. quick sets serial itself.
func (o options) wantsRun() bool {
	return o.logPath != "" || o.profile || (o.serial && !o.quick)
}

// readTree is root's tree state: the one the caller handed in, else git's.
func (o options) readTree(ctx context.Context, root string) stored.State {
	if o.tree != nil {
		return *o.tree
	}
	return stored.ReadTree(ctx, root)
}

// requestedPass is the reuse verdict for a named gate set: the stored record
// names this tree, exited 0, holds every asked-for gate as ok, carries exactly
// the gates a run of those names would, and hashes to what those gates hash to
// now. Each of those is the check findReuse takes, narrowed to the set named;
// findReuse itself only answers for the whole set a bare run would judge.
func requestedPass(ctx context.Context, root string, opts options, roles []string) (record, string) {
	opts = opts.withEnv(ctx)
	state := opts.readTree(ctx, root)
	rec, err := loadCarried(ctx, opts.environ(), root, state)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return record{}, "missing"
	case err != nil:
		return record{}, "unreadable"
	}
	// A named set may sit whole in a partial record, so partial refuses nothing here.
	if _, reason := stored.Verdict(rec.Schema, rec.Head, rec.Status, false, rec.Exit, state); reason != "" {
		return record{}, reason
	}
	for _, role := range roles {
		i := slices.IndexFunc(rec.Gates, func(g result) bool { return g.Name == role })
		switch {
		case i < 0:
			return record{}, "gates"
		case rec.Gates[i].Status != "ok":
			return record{}, "failed"
		}
	}
	if why := standsInWhy(rec, opts.gates); why != "" {
		return record{}, why
	}
	if exact, _ := gateFingerprints(ctx, opts); rec.Fingerprint != exact {
		return record{}, "fingerprint"
	}
	return rec, ""
}

// inputsVerdict is Verdict, stale when a linked folder changed since the run.
func inputsVerdict(ctx context.Context, root string, rec record, state stored.State) (bool, string) {
	if rec.Inputs != stored.LinkedInputs(ctx, root) {
		return false, "stale"
	}
	return stored.Verdict(rec.Schema, rec.Head, rec.Status, rec.Partial, rec.Exit, state)
}

// runRecord prints the last result for the project at dir. The exit is 0 only
// when that record is fresh for the current tree and the run itself exited 0.
// A partial run is printed, then refused: head and status can match a subset.
// run carries the parsed flags that feed the fingerprint (--timeout,
// --force-cache), so the verdict is for the run those flags describe.
// roles narrows the reuse verdict to a requested gate set; none means every
// gate a bare run would judge.
func runRecord(ctx context.Context, run *runState, dir string, roles []string, asJSON bool, stdout, stderr io.Writer) Code {
	// The record is keyed by the root alone, which needs no detection.
	root, err := detect.ProjectRoot(dir)
	if err != nil {
		fmt.Fprintf(stderr, "gate: cannot inspect this directory: %v\n", err)
		return Fatal
	}
	rec, err := loadRecord(env.From(ctx), root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if asJSON {
				reusable, why, gates := recordReuseFor(ctx, run, dir, roles, nil, stderr)
				if err := writeRecordView(stdout, nil, stored.State{}, false, "missing", reuseVerdict(reusable, why, gates)); err != nil {
					fmt.Fprintf(stderr, "gate: cannot write the record: %v\n", err)
					return Fatal
				}
			}
			fmt.Fprintln(stderr, "gate: result record missing; run `gate`")
			return recordNotFresh
		}
		fmt.Fprintf(stderr, "gate: cannot read the result record: %v\n", err)
		return Fatal
	}
	state := stored.ReadTree(ctx, root)
	if state.Dirty {
		st := &runState{opts: options{env: env.From(ctx), memory: defaultMemory, outcome: &runOutcome{}, forceCache: run.opts.forceCache}, timeout: run.timeout, timeoutSet: run.timeoutSet, budget: defaultBudget}
		if project, _, _, ok := st.detectGates(ctx, dir, nil, io.Discard); ok {
			st.prepareGates(ctx, &project, nil)
			settleInertState(ctx, st.opts, &state)
		}
	}
	carryRecord(ctx, env.From(ctx), &rec, state, false, io.Discard)
	fresh, reason := inputsVerdict(ctx, root, rec, state)
	if asJSON {
		reusable, why, gates := recordReuseFor(ctx, run, dir, roles, &state, stderr)
		if err := writeRecordView(stdout, &rec, state, fresh, reason, reuseVerdict(reusable, why, gates)); err != nil {
			fmt.Fprintf(stderr, "gate: cannot write the record: %v\n", err)
			return Fatal
		}
	} else {
		row, ok := namedReuseRow(ctx, run, dir, roles, &state, stderr)
		if !ok {
			return InvalidUsage
		}
		err := writeRecordText(stdout, rec)
		if err == nil && row != "" {
			_, err = fmt.Fprintf(stdout, "%-9s%s\n", "reuse", row)
		}
		if err != nil {
			fmt.Fprintf(stderr, "gate: cannot write the record: %v\n", err)
			return Fatal
		}
	}
	switch reason {
	case "stale":
		fmt.Fprintln(stderr, "gate: result record stale; run `gate`")
		return recordNotFresh
	case "failed":
		fmt.Fprintln(stderr, "gate: result record failed; run `gate --failed`")
		return Code(rec.Exit)
	case "partial":
		if rec.Holes {
			fmt.Fprintln(stderr, "gate: result record partial: a check was skipped or a tool was missing; `gate` names it")
			return recordNotFresh
		}
		names := make([]string, 0, len(rec.Gates))
		for _, g := range rec.Gates {
			names = append(names, cmp.Or(g.Name, g.Display))
		}
		fmt.Fprintf(stderr, "gate: result record partial: only %s ran; run `gate`\n", strings.Join(names, ", "))
		return recordNotFresh
	}
	return Success
}

// unchangedAge is how long a fresh pass still stands in for a new run.
const unchangedAge = 10 * time.Minute

// passReuse is a stored pass a bare run would answer from.
type passReuse struct {
	rec record
	// from is the root whose pass it is: this root's own, or another worktree's.
	from string
	// borrowed marks another worktree's pass, which a run adopts as this
	// root's record; an own pass is already one.
	borrowed bool
	// exact and status are this tree's, for the adopted record.
	exact, status string
}

// treeRead is the tree and fingerprints the skip check read, kept so the run
// that follows a refused skip does not read them again.
type treeRead struct {
	state           stored.State
	exact, portable string
	read            bool
}

// findReuse decides whether a bare run here would answer from a stored pass: this
// root's own, else a clean pass of the same HEAD from another worktree of the
// repository. persist lets a carried own record be written back; a listing
// passes false and so writes nothing. why is empty exactly when a pass was
// found, and otherwise names the one check that refused it, so a read-only
// caller can say why a run is needed.
func findReuse(ctx context.Context, root string, opts options, persist bool, stderr io.Writer) (passReuse, string) {
	opts = opts.withEnv(ctx)
	switch {
	case root == "":
		return passReuse{}, "no project"
	case opts.force:
		return passReuse{}, "forced"
	case opts.ndjson || opts.e2e || opts.forceCache || opts.partial || opts.wantsRun():
		return passReuse{}, "not a bare run"
	}
	canon := stored.Canonical(root)
	var state stored.State
	var exact, portable string
	read := sync.OnceFunc(func() {
		var tw sync.WaitGroup
		tw.Go(func() { state = opts.readTree(ctx, root) })
		// A copy: the tree read beside it reads opts.
		linked := opts
		linked.inputsHash = stored.LinkedInputs(ctx, root)
		exact, portable = gateFingerprints(ctx, linked)
		tw.Wait()
		state.Inputs = linked.inputsHash
		settleInertState(ctx, linked, &state)
		if opts.seen != nil {
			*opts.seen = treeRead{state: state, exact: exact, portable: portable, read: true}
		}
	})
	why := "missing"
	rec, err := loadRecord(opts.environ(), root)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		why = "unreadable"
	case rec.Root != canon:
		why = "missing"
	default:
		if reason := standsInWhy(rec, opts.gates); reason != "" {
			why = reason
			break
		}
		read()
		carryRecord(ctx, opts.environ(), &rec, state, persist, stderr)
		fresh, reason := stored.Verdict(rec.Schema, rec.Head, rec.Status, rec.Partial, rec.Exit, state)
		switch {
		case !fresh:
			why = reason
		case rec.Fingerprint != exact:
			why = "fingerprint"
		default:
			return passReuse{rec: rec, from: canon}, ""
		}
	}
	path, ok := repoPassPath(ctx, root)
	if !ok {
		return passReuse{}, why
	}
	rec, err = readRecordAt(path)
	if err != nil || rec.Root == canon || standsInWhy(rec, opts.gates) != "" {
		return passReuse{}, why
	}
	read()
	switch {
	case !state.OK:
		return passReuse{}, "stale"
	case state.Dirty || rec.Dirty:
		return passReuse{}, "dirty"
	case rec.Head != state.Head || rec.Schema != recordSchema:
		return passReuse{}, "stale"
	case rec.Partial:
		return passReuse{}, "partial"
	case rec.Exit != 0:
		return passReuse{}, "failed"
	case rec.PortableFingerprint == "" || rec.PortableFingerprint != portable:
		return passReuse{}, "fingerprint"
	}
	return passReuse{rec: rec, from: rec.Root, borrowed: true, exact: exact, status: state.Status}, ""
}

// skipUnchanged reports a stored pass that is still true of this tree, so a
// bare gate does not run again; a borrowed pass becomes this root's record.
// false means the caller must run.
func skipUnchanged(ctx context.Context, root string, opts options, stdout, stderr io.Writer) bool {
	opts = opts.withEnv(ctx)
	r, why := findReuse(ctx, root, opts, true, stderr)
	if why != "" {
		return false
	}
	if !r.borrowed {
		opts.outcome.markReused(r)
		if !opts.quiet {
			fmt.Fprintf(stdout, "gate: ok (unchanged since %s)\n", r.rec.Finished.Local().Format("15:04:05"))
		}
		return true
	}
	rec := r.rec
	rec.Root, rec.Status, rec.Fingerprint = stored.Canonical(root), r.status, r.exact
	if writeRecord(opts.environ(), rec) != nil {
		return false
	}
	opts.outcome.markReused(r)
	if !opts.quiet {
		fmt.Fprintf(stdout, "gate: reused the pass from %s for %s\n", r.from, rec.Head[:min(7, len(rec.Head))])
	}
	return true
}

// standsInWhy is whether a pass is recent enough, and of the same gates, to
// stand in for a new run, with the reason when it is not: "expired" for a pass
// that is too old (or whose finish time is ahead of now), "gates" for one of a
// different gate list, "" when it can stand in. A finish time ahead of now
// means the clock stepped back since the run; the pass's age is unknowable, so
// it cannot. Checked before the tree is read: neither it nor the gate list
// needs it.
func standsInWhy(rec record, gates []gateSpec) string {
	age := time.Since(rec.Finished)
	if rec.Finished.IsZero() || age < 0 || age >= unchangedAge {
		return "expired"
	}
	if !sameRunGates(gates, rec.Gates) {
		return "gates"
	}
	return ""
}

// repoPassPath is where the newest clean full pass of root's project, from
// any worktree of its repository, is kept: keyed by the common git dir and
// the project's place in the worktree, under the state dir, so a pass
// outlives the worktree that ran it.
func repoPassPath(ctx context.Context, root string) (string, bool) {
	rel, err := filepath.Rel(lockKey(ctx, root, "worktree"), stored.Canonical(root))
	if err != nil {
		return "", false
	}
	dir, err := stored.StateDir(env.From(ctx))
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256([]byte(lockKey(ctx, root, "repo") + "\x00" + filepath.ToSlash(rel)))
	return filepath.Join(dir, "gate", "repos", hex.EncodeToString(sum[:])+".json"), true
}

func readRecordAt(path string) (record, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a path repoPassPath built under the state dir
	if err != nil {
		return record{}, err
	}
	return decodeRecord(data)
}

func sameRunGates(gates []gateSpec, stored []result) bool {
	if len(gates) != len(stored) {
		return false
	}
	for i, g := range gates {
		if g.role != stored[i].Name {
			return false
		}
	}
	return true
}

// fingerprintEnvPrefixes and fingerprintEnv list the variables that change
// what a build or test produces; documented in docs/USAGE.md.
var (
	fingerprintEnvPrefixes = []string{"CARGO_"}
	fingerprintEnv         = []string{
		"GOFLAGS", "CGO_ENABLED", "GOOS", "GOARCH", "GOEXPERIMENT", "GOTOOLCHAIN",
		"GOWORK", "GOENV", "MAKEFLAGS", "NODE_ENV", "NODE_OPTIONS", "RUSTFLAGS", "CC", "CXX",
	}
)

// toolVersionArgv maps a gate's program to the command that prints the version
// of the toolchain it runs on.
var toolVersionArgv = map[string][]string{
	"go": {"go", "version"}, "bun": {"bun", "--version"}, "bunx": {"bun", "--version"},
	"node": {"node", "--version"}, "npm": {"node", "--version"}, "npx": {"node", "--version"},
	"pnpm": {"node", "--version"}, "yarn": {"node", "--version"},
	"cargo": {"rustc", "--version"}, "rustc": {"rustc", "--version"},
	"uv": {"uv", "--version"}, "uvx": {"uv", "--version"},
	"python": {"python", "--version"}, "python3": {"python3", "--version"},
}

var (
	toolVersionMu    sync.Mutex
	toolVersionCache = map[string]string{}
)

var toolVersionTimeout = 5 * time.Second

// toolchainVersions returns the version output of each toolchain the gates
// invoke, probed once per process.
func toolchainVersions(ctx context.Context, gates []gateSpec) map[string]string {
	probes := map[string][]string{}
	for _, g := range gates {
		if len(g.argv) == 0 {
			continue
		}
		if argv, ok := toolVersionArgv[filepath.Base(g.argv[0])]; ok {
			probes[argv[0]] = argv
		}
	}
	// Distinct toolchains answer side by side; the mutex guards only the cache,
	// never a running probe.
	out := map[string]string{}
	var outMu sync.Mutex
	var wg sync.WaitGroup
	for name, argv := range probes {
		wg.Go(func() {
			toolVersionMu.Lock()
			v, seen := toolVersionCache[name]
			toolVersionMu.Unlock()
			if !seen {
				probeCtx, cancel := context.WithTimeout(ctx, toolVersionTimeout)
				defer cancel()
				cmd := env.From(ctx).Command(probeCtx, argv[0], argv[1:]...)
				cmd.WaitDelay = 100 * time.Millisecond // Bound CombinedOutput if a probe leaves descendants holding its pipes.
				b, _ := cmd.CombinedOutput()
				if probeCtx.Err() != nil {
					v = ""
				} else {
					v = strings.TrimSpace(string(b))
				}
				toolVersionMu.Lock()
				toolVersionCache[name] = v
				toolVersionMu.Unlock()
			}
			outMu.Lock()
			out[name] = v
			outMu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// gateBinaries is the file each gate's program resolves to, with its size and
// modification time: detection resolves a linter to its path, and an in-place
// upgrade keeps that path while changing what the gate reports. A program
// inside the root (node_modules/.bin) is stamped by its content instead: each
// worktree installs its own copy, whose time never matches another's.
func gateBinaries(e env.Env, root string, gates []gateSpec) map[string]string {
	out := map[string]string{}
	if root != "" {
		root = stored.Canonical(root) + string(filepath.Separator)
	}
	for _, g := range gates {
		if len(g.argv) == 0 {
			continue
		}
		name := g.argv[0]
		if !filepath.IsAbs(name) && strings.ContainsRune(name, filepath.Separator) {
			name = filepath.Join(g.dir, name)
		}
		path, err := e.LookPath(name)
		if err != nil {
			continue
		}
		path = stored.Canonical(path)
		if root != "" && strings.HasPrefix(path, root) {
			if b, err := os.ReadFile(path); err == nil { //nolint:gosec // the program this gate runs
				out[g.argv[0]] = fmt.Sprintf("%s %x", path, sha256.Sum256(b))
				continue
			}
		}
		if info, err := os.Stat(path); err == nil {
			out[g.argv[0]] = fmt.Sprintf("%s %d %d", path, info.Size(), info.ModTime().UnixNano())
		}
	}
	return out
}

// dotenvLimit bounds how much of one .env file the fingerprint reads.
const dotenvLimit = 1 << 20

// fingerprintedFile reports whether a file name carries state a gate reads but
// the tree hash cannot see when git ignores it: Bun, Vite and Next load .env*,
// and go itself honours a go.work that Go's docs advise not committing.
func fingerprintedFile(name string) bool {
	return strings.HasPrefix(name, ".env") || name == "go.work" || name == "go.work.sum"
}

// ignoredListing is a run's one reading of the files git ignores beneath its
// root: the run fingerprints itself at its start and again when a named pass
// completes a full record, and both describe what the run started on. A nil
// listing reads every time.
type ignoredListing struct {
	once sync.Once
	out  string
}

func (l *ignoredListing) read(ctx context.Context, root string) string {
	list := func() string {
		// --directory keeps an ignored node_modules one entry instead of a walk.
		b, _ := env.From(ctx).GitCommand(ctx, "", root, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory").Output()
		return string(b)
	}
	if l == nil {
		return list()
	}
	l.once.Do(func() { l.out = list() })
	return l.out
}

// dotenvFiles hashes those files in the project root, in each directory a gate
// runs in, and wherever git reports an ignored one beneath the root (a gate
// that cd's into a package loads that package's .env). Only regular files are
// read, so a FIFO cannot block the run.
func dotenvFiles(ctx context.Context, gates []gateSpec, root string, listing *ignoredListing) map[string]string {
	paths := map[string]bool{}
	dirs := map[string]bool{root: true}
	for _, g := range gates {
		dirs[g.dir] = true
	}
	for d := range dirs {
		if d == "" {
			continue
		}
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if fingerprintedFile(e.Name()) {
				paths[filepath.Join(d, e.Name())] = true
			}
		}
	}
	if root != "" {
		for rel := range strings.SplitSeq(listing.read(ctx, root), "\x00") {
			if rel != "" && !strings.HasSuffix(rel, "/") && fingerprintedFile(filepath.Base(rel)) {
				paths[filepath.Join(root, rel)] = true
			}
		}
	}
	out := map[string]string{}
	for path := range paths {
		// A link leaving its directory fails inside the root, so it is
		// resolved first and its target opened in the target's own directory.
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		if sum, ok := hashRegularFile(target); ok {
			out[path] = sum
		}
	}
	return out
}

// hashRegularFile hashes the head of a regular file, opened inside its own
// directory so the name cannot be swapped for a FIFO mid-read.
func hashRegularFile(path string) (string, bool) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", false
	}
	defer func() { _ = dir.Close() }()
	name := filepath.Base(path)
	info, err := dir.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	f, err := dir.Open(name)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	_, _ = io.Copy(h, io.LimitReader(f, dotenvLimit))
	_ = f.Close()
	return hex.EncodeToString(h.Sum(nil)), true
}

// manifestToolchains are the programs a project's manifests say it builds
// with, whatever wrapper (make, sh, bun run) the gate's argv names.
var manifestToolchains = map[string]string{
	"go.mod": "go", "Cargo.toml": "cargo", "package.json": "node", "pyproject.toml": "uv",
}

// manifestSpecs are gates standing in for the toolchains root's manifests name,
// so their versions join the fingerprint.
func manifestSpecs(root string) []gateSpec {
	var specs []gateSpec
	for manifest, tool := range manifestToolchains {
		if root != "" && detect.Exists(filepath.Join(root, manifest)) {
			specs = append(specs, gateSpec{argv: []string{tool}})
		}
	}
	return specs
}

func buildEnv(e env.Env) map[string]string {
	out := map[string]string{}
	for _, kv := range e {
		k, v, _ := strings.Cut(kv, "=")
		if slices.Contains(fingerprintEnv, k) || slices.ContainsFunc(fingerprintEnvPrefixes, func(p string) bool { return strings.HasPrefix(k, p) }) {
			out[k] = v
		}
	}
	return out
}

// gateFingerprints hashes everything that decides what each gate runs, and
// what it runs with: the toolchain versions, each gate's own binary, the
// .env files it loads, the build-affecting environment, and the limit the run
// holds each gate to. The portable hash is the same with every
// occurrence of the root's path replaced by a NUL (which JSON never writes
// raw), so two worktrees of one repository with the same inputs agree.
func gateFingerprints(ctx context.Context, opts options) (exact, portable string) {
	opts = opts.withEnv(ctx)
	gates := opts.gates
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, g := range gates {
		// A limit derived from the gate's own history follows the machine's
		// load, not anything the caller asked for, so it is left out: hashing
		// it would stop a fresh pass ever standing in for a new run. So is the
		// default a root without that history falls back to, or a new
		// worktree's pass could never stand in for its main checkout. The same
		// holds for the fuzz gate's rotation, whose limit follows how many
		// targets this run's slice holds.
		timeout := ""
		machineChosen := g.derivedTimeout || (!g.hasTimeout && !opts.timeoutSet && g.timeout == defaultTimeout)
		if !machineChosen && g.fingerprintArgv == nil {
			timeout = describeTimeout(g.timeout)
		}
		argv := g.argv
		if g.fingerprintArgv != nil {
			argv = g.fingerprintArgv
		}
		// Neither the fuzz split nor --force changes what a gate checks, so a forced pass answers an unforced query.
		env := g.env
		_, fuzz := env[fuzzParallelEnv]
		_, forced := env[forceEnv]
		if fuzz || forced {
			env = maps.Clone(env)
			delete(env, fuzzParallelEnv)
			delete(env, forceEnv)
			if forced {
				delete(env, "TURBO_FORCE")
				delete(env, "NX_SKIP_NX_CACHE")
			}
			if len(env) == 0 {
				env = nil // an emptied map encodes as {}, an unset one as null
			}
		}
		// Marshalling a map sorts its keys, so the hash is stable.
		_ = enc.Encode(struct {
			Argv         []string          `json:"argv"`
			Dir          string            `json:"dir"`
			Env          map[string]string `json:"env"`
			AllowFailure bool              `json:"allow_failure"`
			Timeout      string            `json:"timeout,omitempty"`
			Isolated     bool              `json:"isolated"`
			Requires     string            `json:"requires,omitempty"`
		}{argv, g.dir, env, g.allowFailure, timeout, isolateAware(opts, g), g.requires})
	}
	// The version probes and the ignored listing are the slow reads; they run
	// side by side and are encoded in the fixed order below.
	var versions, dotenvs map[string]string
	var wg sync.WaitGroup
	wg.Go(func() { versions = toolchainVersions(ctx, append(slices.Clone(gates), manifestSpecs(opts.root)...)) })
	wg.Go(func() { dotenvs = dotenvFiles(ctx, gates, opts.root, opts.ignored) })
	wg.Wait()
	_ = enc.Encode(versions)
	_ = enc.Encode(gateBinaries(opts.environ(), opts.root, gates))
	_ = enc.Encode(dotenvs)
	_ = enc.Encode(buildEnv(opts.environ()))
	_ = enc.Encode(opts.memory)
	// Without the key nothing is encoded, so earlier records stay valid.
	if opts.inputsHash == "" && opts.root != "" {
		opts.inputsHash = stored.LinkedInputs(ctx, opts.root)
	}
	if opts.inputsHash != "" {
		_ = enc.Encode(opts.inputsHash)
	}
	sum := sha256.Sum256(buf.Bytes())
	exact = hex.EncodeToString(sum[:])
	if opts.root == "" {
		return exact, ""
	}
	quoted, _ := json.Marshal(opts.root)
	sum = sha256.Sum256(bytes.ReplaceAll(buf.Bytes(), quoted[1:len(quoted)-1], []byte{0}))
	return exact, hex.EncodeToString(sum[:])
}

func lastFailedName(g result) string {
	switch {
	case failedStatus(g.Status), g.Status == "cancelled":
		return g.Name
	case g.Status == "skipped":
		// A gate parked behind a need that did not pass was never judged;
		// re-running only the need would park it again.
		// The same holds for one skipped behind a failure in its serial group
		// or by fail-fast.
		if g.Reason == "an earlier gate failed" || (strings.HasPrefix(g.Reason, "needs ") && strings.HasSuffix(g.Reason, ", which did not pass")) {
			return g.Name
		}
	}
	return ""
}

// selectFailed keeps only the detected gates whose last record status was
// fail, timeout, error, cancelled, interrupted, or not-found, plus those skipped because a need did
// not pass or an earlier gate failed. A record of another tree still names
// them, and they all run: it cannot say which of them the edits fixed. A
// missing record, and a last run with none of those statuses, are a no-op:
// 129, with the reason on stderr.
func selectFailed(ctx context.Context, root string, opts *options, stderr io.Writer) Code {
	*opts = opts.withEnv(ctx)
	state := stored.ReadTree(ctx, root)
	rec, err := loadCarried(ctx, opts.environ(), root, state)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "gate: result record missing; run `gate`")
			return InvalidUsage
		}
		fmt.Fprintf(stderr, "gate: cannot read the result record: %v\n", err)
		return Fatal
	}
	var names []string
	want := map[string]struct{}{}
	if rec.Schema == recordSchema {
		for _, g := range rec.Gates {
			if name := lastFailedName(g); name != "" {
				names = append(names, name)
				want[name] = struct{}{}
			}
		}
	}
	if _, reason := stored.Verdict(rec.Schema, rec.Head, rec.Status, rec.Partial, rec.Exit, state); reason == "stale" {
		// A pass of another tree does not say this one has nothing failing.
		if len(names) == 0 {
			fmt.Fprintln(stderr, "gate: result record stale; run `gate`")
			return InvalidUsage
		}
		fmt.Fprintf(stderr, "gate: tree changed since the failed run; running what failed then: %s\n", strings.Join(names, ", "))
	}
	if len(want) == 0 {
		fmt.Fprintln(stderr, "gate: no failed gates")
		return InvalidUsage
	}
	// A kept gate reads what its needs build, so they run again with it.
	var pulled []string
	for changed := true; changed; {
		changed = false
		for _, g := range opts.gates {
			if _, ok := want[g.role]; !ok {
				continue
			}
			for _, n := range g.needs {
				if _, ok := want[n]; !ok {
					want[n], changed = struct{}{}, true
					pulled = append(pulled, n)
				}
			}
		}
	}
	if len(pulled) > 0 {
		fmt.Fprintf(stderr, "gate: also running %s\n", strings.Join(pulled, ", "))
	}
	opts.gates = slices.DeleteFunc(opts.gates, func(g gateSpec) bool {
		_, ok := want[g.role]
		return !ok
	})
	if len(opts.gates) == 0 {
		fmt.Fprintf(stderr, "gate: the failed gates (%s) are not in this run\n", strings.Join(names, ", "))
		return InvalidUsage
	}
	return Success
}

// mergeRecord folds a named run into the record of the same tree: the union
// of gates, a gate run again replacing its earlier entry. It stays partial
// until the union covers every role a bare run would run. ok is false for a
// different tree or schema, which keeps the new record alone.
func mergeRecord(old, rec record, roles []string, holes bool) (record, bool) {
	if len(roles) == 0 || old.Schema != recordSchema || old.Root != rec.Root || old.Head != rec.Head || old.Status != rec.Status || old.Inputs != rec.Inputs {
		return rec, false
	}
	replaced := map[string]bool{}
	for _, g := range rec.Gates {
		if g.Name != "" {
			replaced[g.Name] = true
		}
	}
	var gates []result
	exit := rec.Exit
	for _, g := range old.Gates {
		if replaced[g.Name] {
			continue
		}
		if exit == 0 && lastFailedName(g) != "" {
			exit = old.Exit
		}
		gates = append(gates, g)
	}
	rec.Gates = append(gates, rec.Gates...)
	if !replaced[gitleaksRole] {
		rec.Version, rec.GitleaksCfg = old.Version, old.GitleaksCfg
	}
	// In a bare run's order, or the completed record would not read as the
	// gate list the next bare run compares it with.
	at := func(g result) int {
		if i := slices.Index(roles, g.Name); i >= 0 {
			return i
		}
		return len(roles)
	}
	slices.SortStableFunc(rec.Gates, func(a, b result) int { return at(a) - at(b) })
	// Holes are this run's: a tool missing from an earlier pass and present now leaves none.
	rec.Exit, rec.Started, rec.Holes = exit, old.Started, rec.Holes || holes
	have := map[string]bool{}
	for _, g := range rec.Gates {
		have[g.Name] = true
	}
	rec.Partial = rec.Holes || slices.ContainsFunc(roles, func(r string) bool { return !have[r] })
	return rec, true
}

// loadCarried is root's stored record as it reads for state: carried in memory
// to state's head when state is a clean checkout of the tree the run gated.
func loadCarried(ctx context.Context, e env.Env, root string, state stored.State) (record, error) {
	rec, err := loadRecord(e, root)
	if err == nil {
		carryRecord(ctx, e, &rec, state, false, io.Discard)
	}
	return rec, err
}

// carryRecord moves rec to state's head when state is a clean checkout of the
// very tree the run gated, as after committing it. Only a run persists the
// move (persist); a read such as `gate record` carries in memory and leaves the
// file alone.
func carryRecord(ctx context.Context, e env.Env, rec *record, state stored.State, persist bool, stderr io.Writer) {
	if !stored.Carries(ctx, rec.Root, stored.Loaded{Schema: rec.Schema, Head: rec.Head, Status: rec.Status, Tree: rec.Tree}, state) {
		return
	}
	rec.Head, rec.Status, rec.Dirty = state.Head, state.Status, false
	if !persist {
		return
	}
	// A gate that saved since this record was read is newer: keep it.
	if cur, err := loadRecord(e, rec.Root); err == nil && !cur.Finished.Equal(rec.Finished) {
		return
	}
	if err := writeRecord(e, *rec); err != nil {
		fmt.Fprintf(stderr, "gate: cannot write the result record: %v\n", err)
	}
}

// lastFailedGates names the gates whose status in this root's last record was
// a failure (lastFailedName). The record is read as written: a retry's tree
// differs from the failed one, so it is not matched on tree.
func lastFailedGates(opts options) map[string]struct{} {
	if opts.root == "" || opts.partial {
		return nil
	}
	rec, err := loadRecord(opts.environ(), opts.root)
	if err != nil || rec.Schema != recordSchema {
		return nil
	}
	failed := map[string]struct{}{}
	for _, g := range rec.Gates {
		if name := lastFailedName(g); name != "" {
			failed[name] = struct{}{}
		}
	}
	return failed
}

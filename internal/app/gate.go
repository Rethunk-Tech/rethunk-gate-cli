package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// activeRootsVar names the project roots gate is already running gates for,
// so a project gate that itself runs gate is caught instead of looping.
// Newline-separated: it cannot appear in a Windows path and is far rarer than
// the list separator in a POSIX one. See AGENTS.md, Recursion.
const activeRootsVar = env.ActiveRootsVar

// activeRunVar carries "<pid> <log path>" of the gate that set it, so the
// refusal can name what to wait on. The path is last: it may hold spaces.
const activeRunVar = "GATE_ACTIVE_RUN"

// activeRunNSVar carries the pid namespace of that gate, the only place its
// pid means anything.
const activeRunNSVar = "GATE_ACTIVE_RUN_NS"

func activeRun(e env.Env) (pid, log string, ok bool) {
	return strings.Cut(e.Getenv(activeRunVar), " ")
}

// activeRoots reports the projects an enclosing gate is already running.
func activeRoots(e env.Env) []string {
	value := e.Getenv(activeRootsVar)
	if value == "" {
		return nil
	}
	return strings.Split(value, "\n")
}

// pinTempDir appends this run's private temp directory, when there is one,
// after the inherited environment so it wins; a gate's own env is appended
// later still, and activeRootsVar is appended last so neither config nor CI
// can displace it.
//
// A run holds it alone, so whatever a killed or timed-out step leaves in it --
// go-build trees, fixture directories -- is this run's to delete in one go. GOCACHE is untouched, so a warm build stays warm.
func pinTempDir(e env.Env, dir string, childEnv []string) []string {
	if dir == "" {
		return childEnv
	}
	return append(append(childEnv, pinLogBase(e, dir)...), "TMPDIR="+dir, "GOTMPDIR="+dir)
}

func activeRootsValue(e env.Env, dirs ...string) string {
	roots := activeRoots(e)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		roots = detect.AppendUnique(roots, absPath(dir))
	}
	return strings.Join(roots, "\n")
}

// childEnviron drops env.RepoBound: a step that runs git in a directory of its
// own would otherwise act on the hook's repository instead.
func childEnviron(e env.Env) []string {
	out := make([]string, 0, len(e))
	for _, kv := range e {
		k, _, _ := strings.Cut(kv, "=")
		if env.RepoBound[k] || strings.HasPrefix(k, "GIT_PUSH_OPTION_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// markRoot returns the child environment with dir added to the active roots.
// os/exec keeps the last of duplicate keys, so appending is enough.
func markRoot(e env.Env, dirs ...string) []string {
	return append(childEnviron(e), activeRootsVar+"="+activeRootsValue(e, dirs...))
}

// childPWD names the child's own directory: os/exec only sets PWD when Env is nil,
// and Go's test cache keys on the PWD a test reads through os.Getwd, so an inherited
// one misses the cache whenever gate started from somewhere else.
func childPWD(env []string, dir string) []string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return env
	}
	return append(env, "PWD="+abs)
}

// quickRaceExit drops the second a race-built binary sleeps at exit, which a test
// that re-executes its own binary pays per call. A GORACE the caller set stands.
func quickRaceExit(e env.Env, childEnv []string) []string {
	if _, set := e.Lookup("GORACE"); set {
		return childEnv
	}
	return append(childEnv, "GORACE=atexit_sleep_ms=0")
}

// environ is the environment of the run; an options built without one reads the process's.
func (o options) environ() env.Env {
	if o.env != nil {
		return o.env
	}
	return env.Env(os.Environ())
}

// withEnv is o with ctx's environment where o carries none.
func (o options) withEnv(ctx context.Context) options {
	if o.env == nil {
		o.env = env.From(ctx)
	}
	return o
}

// options is one resolved invocation of gate.
type options struct {
	// inputsHash is stored.LinkedInputs when already read; empty reads it.
	inputsHash string
	// env is what this run reads and its children inherit.
	env env.Env
	// timeoutSet is whether --timeout set the limit, which then beats a gate's own key.
	timeoutSet bool
	tail       int
	logPath    string
	quiet      bool
	serial     bool
	list       bool
	// jsonList prints the listing as JSON instead of as text. Output only:
	// it changes nothing about detection, scheduling or the exit status.
	jsonList bool

	// ndjson streams one JSON line per gate as that gate finishes. Output
	// only, like jsonList, and for the same reason: what a run does must not
	// depend on who is reading it.
	ndjson bool

	// actions is GITHUB_ACTIONS=true. Report-only: a failed or timed-out
	// gate then prints one workflow command. Off under --json/--ndjson.
	actions bool

	// stream prints every output line live, prefixed with the gate's name.
	// Display only; streamOut is the serialised stdout runGates sets from it.
	stream    bool
	streamOut *lockedWriter

	// profile prints what the run cost after it finishes: wall time against
	// summed gate time, and the slowest gates first. Output only, like the
	// two above: it goes to stderr, so the machine shapes on stdout are
	// untouched.
	profile bool

	// forceCache re-runs a gate that turbo, `go test`, or make could
	// otherwise answer from cache. See cache.go, applyForceCache.
	forceCache bool
	// trust lets a bare or role run install and gate a repo that has no
	// .gate.toml and whose origin is not a trusted org. See trust.go.
	trust bool
	// noLoadWait skips the wait for a quiet machine before each gate.
	noLoadWait bool
	// noLock skips the repository lock a bare or role run takes. See lock.go.
	noLock bool
	// maxLoad and maxLoadWait are the config's max-load and max-load-wait;
	// zero takes the default. See loadwait.go.
	maxLoad     float64
	maxLoadWait time.Duration

	// isolate gives every gate a throwaway HOME and no global git config,
	// so a push catches what CI rejects instead of passing on what this
	// machine happens to provide. Set by --isolate, or by the pre-push hook
	// this run is inside. --no-isolate is the escape hatch. See isolate.go.
	isolate bool
	gates   []gateSpec

	// reuse is the stored pass a bare run would answer from, set only for a
	// listing so it can say so; see findReuse.
	reuse *passReuse
	// seen is what a bare run's skip check read of the tree, while nothing
	// that could change it has run since; nil otherwise.
	seen *treeRead

	// outcome collects what this invocation did for --result.
	outcome *runOutcome

	// e2e asks for the e2e gates a default run skips. skipE2E is the
	// resolved answer -- a gate named with `run` is never skipped -- and
	// skippedE2E counts what it left out, for the summary line.
	e2e        bool
	skipE2E    bool
	skippedE2E int
	// optIn holds the e2e and fuzz gates this run left out: a test target one
	// of them runs is reached, so it is not named as unreached.
	optIn []gateSpec

	// fuzz asks for the fuzz gate a local run skips; skipFuzz is the resolved
	// answer and skippedFuzz what it left out.
	fuzz        bool
	skipFuzz    bool
	skippedFuzz int

	// skipLocal is set in CI for a run that named no gate: it leaves out the
	// gates configured ci = false, and skippedLocal counts them.
	skipLocal    bool
	skippedLocal int

	// skippedTools names the roles left out for want of a tool; the record is
	// partial while there are any.
	skippedTools []string

	// memExplicit is a memory cap the caller asked for, by flag or .gate.toml.
	memExplicit bool

	// unreachedTests names test-like scripts and targets no gate runs, so a
	// full pass does not read as having tested them.
	unreachedTests []string

	// partialFile is where a gate reports a check it skipped; partialWhy is
	// what it wrote, read after the gates finish.
	partialFile string
	partialWhy  []string

	// skipped is the gates --skip left out, for a listing to name.
	skipped []gateSpec

	// ignored is the run's one listing of git-ignored files, shared by each
	// fingerprint it takes.
	ignored *ignoredListing

	// failed re-runs only the gates whose last record status was fail,
	// timeout, or error. Detection still runs; this only narrows selection.
	failed bool

	// force runs even when a stored result is still fresh for this tree.
	force bool

	// budget is the wall time a passing run may take before gate warns;
	// zero means no warning.
	budget time.Duration
	// budgetFail makes going over budget fail the run.
	budgetFail bool

	// jobs caps how many gates run at once. Zero means no cap: every group
	// that schedule made concurrent still starts together. Serial groups
	// and turbo/serial edges keep their own order; this only bounds what
	// would otherwise overlap.
	jobs int

	// failFast interrupts every still-running gate when the first
	// non-allowed failure lands, across groups. Default off: a failure
	// stops only its own group. The flag and top-level fail-fast = true
	// are the same statement; the flag wins when both are present.
	failFast bool

	// failedBefore names the gates that failed in this root's last record.
	// One of them failing again cancels the rest, as fail-fast does.
	failedBefore map[string]struct{}

	// inertBase is the tree of the stored pass some gates were reused from;
	// inertWhy is each gate's reuse verdict, for a listing.
	inertBase string
	inertWhy  map[string]string

	// goTestCache (top-level go-test-cache = true) skips skipGoTestCache, so
	// Go's test-result cache stays on.
	goTestCache bool

	// memory is the systemd MemoryMax the whole run runs under. Empty or "0"
	// means no wrap. The default is 24G; --mem and [limits] memory override.
	memory string

	// oomBase is the cgroup's oom_kill count when the run started: the count
	// is lifetime, so only a rise is this run's kill.
	oomBase uint64

	// quick is `gate quick`: the default quick gates, scoped to files changed vs HEAD.
	// quickAll drops the path scoping.
	quick    bool
	quickAll bool

	// root is the detected project root, empty for a command the caller
	// named, which has no project to keep a result record for. partial says
	// the caller named a subset of its gates.
	root    string
	partial bool
	// fullRoles is every role a bare run here would run, and fullHoles
	// whether one is skipped for want of a tool; set only for a named or
	// --failed run, whose record merges into the same tree's.
	fullRoles []string
	fullHoles bool
	// fullGates are those roles' gates: a merged record that completes the
	// pass is fingerprinted over them, as a bare run would be.
	fullGates []gateSpec
	// tree is the tree state a reuse query's caller already read, so the
	// reuse checks do not ask git for it again; nil reads it.
	tree *stored.State

	// tempDir is this run's private TMPDIR and GOTMPDIR, empty when no base
	// was available to make one under. runGates fills it in and removes it.
	tempDir string
}

// gateSpec is one command to run. argv is executed directly, without a shell,
// unless the spec came from a config `run`, which is a shell string by
// definition.
type gateSpec struct {
	argv    []string
	display string

	// inert are the path globs whose change leaves a stored pass of this gate
	// standing; hasInert is a list the gate's own table set.
	inert    []string
	hasInert bool

	// fingerprintArgv stands in for argv in the record fingerprint, where
	// argv changes from run to run without the work changing (the rotating
	// fuzz subset).
	fingerprintArgv []string

	// serial sequences this gate against the other serial ones. Nothing else
	// sequences a gate -- gates run concurrently unless --serial or this
	// gate's own config entry asks for order.
	serial bool

	// needs names the gates (by role) that must pass before this one
	// starts. A named subset pulls unmet needs into the run; a name
	// this run still does not carry (an e2e gate a default run skips)
	// is ignored.
	needs []string

	// dir is where this gate runs. Set per gate rather than by chdir: gates
	// run concurrently, and the working directory is process-global, so one
	// chdir would apply to every gate in flight.
	dir string

	// root is the detected project. GATE_ACTIVE_ROOTS records this even when
	// dir is a subdirectory, because the child's Detect walks up to it.
	root string

	// timeout bounds this gate alone. It sits here rather than on options
	// so per-project configuration can set it per gate without the runner
	// changing shape. Zero means no limit, which is why hasTimeout is
	// separate: a gate that set nothing takes the default, and a gate that
	// set 0 runs unbounded.
	timeout    time.Duration
	hasTimeout bool
	// derivedTimeout marks a limit deriveTimeout chose; the step line names
	// it because it is not the 60s the docs promise.
	derivedTimeout bool

	// env carries per-gate environment variables from configuration,
	// appended after the process environment so the gate wins. Values are
	// literal: no expansion happens here, so what runs is what the file
	// said. GATE_ACTIVE_ROOTS is rewritten after these entries.
	env map[string]string

	// allowFailure keeps this gate's failure out of the aggregate status
	// and lets a serial group run on past it. Only the aggregate is
	// excused: the gate's own verdict is still reported everywhere a
	// verdict goes -- the FAIL line, the NDJSON status word, the log
	// trailer -- so allowing is never hiding.
	allowFailure bool

	// requires is a probe run before the gate; a non-zero exit skips the
	// gate and makes the run partial.
	requires string

	// hasDir records that dir came from configuration rather than the
	// default. The listing prints a configured directory and stays quiet
	// about the default, which every detected gate shares.
	hasDir bool

	// role is the gate's name -- build, test, and so on -- for detected and
	// configured gates, and empty for a command the caller named. It is what
	// configuration is looked up by.
	role string

	// source says why this gate is here: the manifest it was detected from,
	// the config file that supplied or overrode it, or both. --list exists to
	// answer that question, so a gate that loses its source silently undoes
	// the point of it.
	source string

	// shadowed lists competing declarations this gate outranks, carried from
	// detection so listing needs no second lookup.
	shadowed []string

	// e2e marks a browser end-to-end suite, which a default run skips.
	e2e bool

	// localOnly marks a gate configured ci = false, which a run in CI skips.
	localOnly bool

	// fuzz marks the convention fuzz gate, which a local run skips.
	fuzz bool

	// isolate overrides the run's isolation for this gate where the file
	// said so. hasIsolate is what makes a deliberate `isolate = false`
	// differ from a gate that never mentioned it.
	isolate    bool
	hasIsolate bool
}

// short is display with the command's directory removed, for the one-line
// verdict. Detection puts the RESOLVED path in argv -- node_modules/.bin/tsc
// rather than tsc -- which is load-bearing for execution and pure noise on a
// line whose whole job is to be short: a project-local tool otherwise spends
// 100+ characters naming a directory the reader already knows.
//
// Only an absolute argv[0] is trimmed, which leaves shell gates alone: their
// argv is `sh -c <string>` while display is the string itself. The full path
// stays in --list and in the log trailer, where the question is what exactly
// ran.
func (s gateSpec) short() string {
	// The prefix test is what keeps this honest for a gate whose display is
	// not its argv at all: the shell gate shows a summary, and trimming a
	// path that is not there would print the binary's name twice.
	if len(s.argv) == 0 || !filepath.IsAbs(s.argv[0]) || !strings.HasPrefix(s.display, s.argv[0]) {
		return oneLine(s.display)
	}
	return oneLine(filepath.Base(s.argv[0]) + strings.TrimPrefix(s.display, s.argv[0]))
}

// label names a gate in one-line summaries: its command, unless that is a
// shell string too long to scan, where the role reads better.
func (s gateSpec) label() string {
	const maxLabel = 60
	if short := s.short(); s.role == "" || len(short) <= maxLabel {
		return short
	}
	return s.role
}

// verdictName leads a verdict line with the gate's name when it has one the
// command does not already say, so a SKIP line, which has no trailer, maps back
// to `gate run NAME`. display is label() on an ok line, where a long command
// gives way to the log path, and short() everywhere else.
func (s gateSpec) verdictName(display string) string {
	if s.role == "" || s.role == display {
		return display
	}
	return s.role + "  " + display
}

// oneLine collapses every run of whitespace to one space. A config `run` is a
// shell string and may span lines; it reaches one-line places -- a verdict
// header, a stream prefix -- so a multi-line command there would turn one
// reported gate into several unreadable ones.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// gateResult is everything one gate produced. Running fills these in; nothing
// is printed until every gate is done, so concurrent execution still reports
// in the order the gates were named rather than the order they finished.
type gateResult struct {
	spec     gateSpec
	code     Code
	elapsed  time.Duration
	logPath  string
	tracker  *lineTracker
	cache    cacheVerdict
	notFound bool
	cause    string // why a gate that never ran could not start
	timedOut bool
	fatalErr error

	// skipped marks a gate that never started, because one before it in its
	// group failed or because the run was interrupted. It is reported rather
	// than dropped: a gate missing from the output reads as "not failing"
	// rather than "not run", which is the reading doctor's own
	// ci-no-final-gate check exists to condemn.
	skipped    bool
	skipReason string
	// unmet marks a skip that fails nothing and stops no serial group, but
	// the run is partial: a `requires` probe, or the command exiting CommandSkip.
	unmet bool

	// interrupted marks a gate stopped because gate itself was signalled. It
	// is not a failure and must never be reported as one -- the same
	// distinction a timeout gets, for the same reason.
	interrupted bool
	// cancelled is an interrupt that --fail-fast caused, reported as
	// cancelled rather than as the user-signal INTERRUPTED line.
	cancelled bool

	// ranAt is when the command started; reused is a gate answered from a
	// stored pass, carrying that pass's ranAt, log and timing.
	ranAt      time.Time
	reused     bool
	reusedFrom string // the base commit's short sha

	// started records that gate reached the exec, so a gate that produced a
	// verdict of its own -- including "could not run" -- is told apart from
	// one whose log could not even be created and never had a command.
	started bool

	// ran records that this gate reached runOne at all, which is what tells
	// a gate the scheduler never reached from one that produced a result. A
	// gate's display is not that marker: an empty argv has an empty display
	// and is still a gate that ran.
	ran bool

	// logCut records that the command exited but something it started still
	// held the log pipe, so the copy was stopped before end of file. The
	// verdict is the command's own and stays untouched; note says the log
	// ends at the last byte that arrived.
	logCut bool
	note   string

	// oom is a SIGKILL the memory cap caused (exit 137 and the cgroup's
	// oom_kill count rose during the run). The verdict names the cap instead of a bare 137.
	oom    bool
	memory string
}

// gateOutcome is what happened to one gate.
type gateOutcome int

const (
	// outcomeRan is a command that produced a status of its own. That status
	// is in gateResult.code and passes through untouched.
	outcomeRan gateOutcome = iota
	outcomeNotFound
	outcomeTimedOut
	outcomeInterrupted
	// outcomeNoRun is a gate that never reached its command, because the log
	// it would have written to could not be created.
	outcomeNoRun
	outcomeSkipped
)

// outcome resolves what happened to this gate. The reported verdict and the
// log's trailer both read their order from here, so the exit status gate
// leaves and the trailer inside the log can never tell different stories
// about the same run.
//
// The precedence: what happened to the command outranks what happened to
// gate's own log. The command's status is the verdict (AGENTS.md, The one
// invariant), so a log that could not be finished is reported beside that
// verdict, never in place of it. It decides the status only where the
// command's own verdict was success, and it is the whole report only where
// the command never ran at all.
func (r gateResult) outcome() gateOutcome {
	switch {
	case r.skipped:
		return outcomeSkipped
	case !r.started:
		return outcomeNoRun
	case r.interrupted:
		return outcomeInterrupted
	case r.timedOut:
		return outcomeTimedOut
	case r.notFound:
		return outcomeNotFound
	}
	return outcomeRan
}

// excused reports whether this gate failed in a way the project allowed.
//
// Only a command's own verdict can be excused: a gate that never started,
// one the run interrupted, or one that was skipped has no verdict to excuse.
// Gate's own log failure is still said out loud either way -- allow-failure
// excuses the command, not the guarantee that its output survived.
func (r gateResult) excused() bool {
	if !r.spec.allowFailure {
		return false
	}
	switch r.outcome() {
	case outcomeRan:
		return r.code != Success
	case outcomeNotFound, outcomeTimedOut:
		return true
	case outcomeNoRun, outcomeInterrupted, outcomeSkipped:
		return false
	}
	return false
}

// writePartialWhy names the checks gates skipped without failing.
func writePartialWhy(w io.Writer, opts options) {
	if len(opts.partialWhy) > 0 && !opts.quiet {
		fmt.Fprintf(w, "gate: partial pass, %s\n", strings.Join(opts.partialWhy, "; "))
	}
}

// newPartialFile creates the run's partial-pass file inside dir (the run's
// temp dir, which the next run sweeps), or in e's temp dir when dir is empty.
func newPartialFile(e env.Env, dir string) string {
	if dir == "" {
		dir = e.TempDir()
	}
	f, err := os.CreateTemp(dir, "gate-partial-*")
	if err != nil {
		return ""
	}
	_ = f.Close()
	return f.Name()
}

// readPartialWhy is what gates wrote to the run's partial file, a line each.
func readPartialWhy(path string) []string {
	file, err := os.Open(path) //nolint:gosec // gate's own temp file
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()

	const maxBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(file, maxBytes))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	cut := len(data) == maxBytes
	if len(lines) > 50 {
		lines = lines[:50]
		cut = true
	}
	if cut {
		lines = append(lines, "list was cut")
	}
	return lines
}

// runGates runs every gate and returns the aggregate status.
//
// The verdict is always a command's own exit status, never a reading of its
// output. With one gate that means the status passes through untouched; with
// several, the first failure in the order they were named wins, which is
// deterministic and explainable in a way "whichever failed first in wall
// clock" would not be. A gate the project marked allow-failure never moves
// the aggregate, whatever its own verdict was.
func runGates(ctx context.Context, opts options, stdout, stderr io.Writer) Code {
	opts = opts.withEnv(ctx)
	// The sweep of what killed runs left is independent of everything read
	// before the first gate, so it runs beside those reads; its line is held
	// and printed at the join, where it always was in the output.
	var (
		before    sync.WaitGroup
		sweepLine bytes.Buffer
	)
	sweepEnv, quiet := opts.environ(), opts.quiet
	before.Go(func() { sweepDeadRuns(ctx, sweepEnv, &sweepLine, quiet) })
	defer before.Wait()
	opts.oomBase = cgroupOOMCount(ctx)
	if opts.partialFile = newPartialFile(opts.environ(), opts.tempDir); opts.partialFile != "" {
		defer func() { _ = os.Remove(opts.partialFile) }()
	}
	opts.ignored = &ignoredListing{}
	results := make([]gateResult, len(opts.gates))
	if opts.stream {
		opts.streamOut = &lockedWriter{w: stdout}
	}
	stream := newResultStream(stdout, stderr, opts.ndjson)

	started := time.Now()
	// Read before the first gate starts: a gate that edits the tree must read
	// as stale afterwards, not as the state the run began on. The fingerprint
	// is read with it, so both describe what the run started on.
	var start struct {
		tree                  stored.State
		fingerprint, portable string
	}
	// The load wait comes first: an edit made while the run sat waiting is
	// part of what the gates run on, so the record must name it.
	loads := newLoadWaiter(opts, stderr)
	loads.wait(ctx)
	var atStart cpuSample
	if opts.budgetFail && opts.budget > 0 && !opts.force {
		atStart = readCPU()
	}
	if opts.root != "" {
		at, waited := opts, loads.slept()
		before.Go(func() { start.tree, start.fingerprint, start.portable = readStart(ctx, at, waited) })
	}
	before.Wait()
	_, _ = stderr.Write(sweepLine.Bytes())
	announceMemoryCap(ctx, stderr, opts)
	takePriorRuns(ctx, &opts, start.tree.OK, start.portable, results)
	sc := groupRun{stderr: stderr, userStopped: func() bool { return ctx.Err() != nil }, loads: loads, opts: opts, results: results, stream: stream, needed: resolveNeeds(opts.gates), done: make([]chan struct{}, len(opts.gates))}
	for i := range sc.done {
		sc.done[i] = make(chan struct{})
	}
	if opts.jobs > 0 {
		sc.slots = make(chan struct{}, opts.jobs)
	}
	runCtx := ctx
	if opts.cancelsRest() {
		var stopFast context.CancelFunc
		runCtx, stopFast = context.WithCancel(ctx)
		sc.stopFast = stopFast
		defer stopFast()
	}
	var wg sync.WaitGroup
	for _, group := range schedule(opts.gates, opts.serial) {
		wg.Go(func() { sc.run(runCtx, group) })
	}
	wg.Wait()

	// A stopped chain or group leaves zero-valued results behind for the gates
	// it never reached. They are named as skipped rather than dropped: the
	// caller asked for these gates, and silence about one is indistinguishable
	// from it having passed.
	reason := "an earlier gate failed"
	if ctx.Err() != nil {
		reason = "the run was interrupted"
	}
	unreached := false
	for i := range results {
		// ran, not a non-empty display: an empty argv is a legitimate gate
		// whose display is the empty string, and reading that as "never
		// reached" turned its verdict into a skip of a gate that never
		// existed. Silence about a gate is indistinguishable from a pass;
		// inventing a skip for one that ran is worse.
		if !results[i].ran && !results[i].skipped {
			results[i] = gateResult{spec: opts.gates[i], skipped: true, skipReason: reason}
			stream.emit(results[i])
			unreached = true
		}
	}
	// Measured around the gates, not the report: the profile answers what
	// the run cost, and printing the answer is not part of it.
	wall := time.Since(started)

	// ctx is the caller's, so an error here is a signal the user sent. A
	// fail-fast cancel only cancels runCtx, and must not mask that signal.
	userStop := ctx.Err() != nil
	// A stop that landed between gates interrupts none of them, and the
	// gates it kept from starting are only skips, which never fail a run.
	stopped := unreached
	for i := range results {
		if results[i].interrupted {
			stopped = true
			if userStop {
				results[i].cancelled = false
			}
		}
	}
	opts.outcome.recordRun(start.tree, results)
	opts.partialWhy = append(readPartialWhy(opts.partialFile), unmetWhy(results)...)
	code := report(results, opts, stdout, stderr)
	if userStop && stopped {
		code = Interrupted
	}
	if len(opts.skippedTools) > 0 && !opts.quiet {
		fmt.Fprintf(stdout, "gate: partial pass, %s skipped for a missing tool\n", strings.Join(opts.skippedTools, ", "))
	}
	writePartialWhy(stdout, opts)
	writeOptInNotes(stdout, opts)
	if opts.profile {
		writeProfile(stderr, results, wall)
	}
	writeStepSummary(opts.environ(), results, stderr)
	writeOOMNote(ctx, stderr, opts)
	waited := sc.loads.waitedFor()
	code = overBudget(stderr, opts, results, wall-waited, waited, atStart, code)
	if opts.root != "" {
		if start.tree.OK {
			saveRecord(ctx, stderr, opts, results, start.tree, start.fingerprint, start.portable, started, wall, waited, code)
		} else if start.tree.Unreadable {
			warnUnreadableTree(stderr, opts)
		}
	}
	return code
}

// overBudget reports a passing run that took longer than its budget and
// returns the run's status: a slow pass is still a pass unless the project
// asked for budget-fail.
func overBudget(stderr io.Writer, opts options, results []gateResult, busy, waited time.Duration, atStart cpuSample, code Code) Code {
	if code != Success || opts.budget <= 0 || busy <= opts.budget {
		return code
	}
	_, _, slowest := profile(results)
	fmt.Fprintf(stderr, "gate: wall %s is over the %s budget; slowest %s%s\n",
		busy.Round(time.Millisecond), opts.budget, slowest, waitedNote(waited))
	// A forced run does far more than an ordinary one on purpose, so it is
	// reported over budget but never failed for it.
	if opts.budgetFail && !opts.force {
		return judgeBudget(stderr, atStart, readCPU())
	}
	return code
}

// readStart is the tree and fingerprints a run starts on. What the skip check
// read moments ago stands unless the run waited for load since.
func readStart(ctx context.Context, opts options, waited bool) (tree stored.State, exact, portable string) {
	if seen := opts.seen; seen != nil && seen.read && !waited {
		tree = seen.state
		if tree.OK {
			tree.Tree = stored.TreeID(ctx, opts.root, tree.Dirty)
		}
		return tree, seen.exact, seen.portable
	}
	var tw sync.WaitGroup
	tw.Go(func() { tree = readTreeWithID(ctx, opts.root) })
	opts.inputsHash = stored.LinkedInputs(ctx, opts.root)
	exact, portable = gateFingerprints(ctx, opts)
	tw.Wait()
	tree.Inputs = opts.inputsHash
	return tree, exact, portable
}

// readTreeWithID is the tree state with its git tree id, which the record
// keeps so a commit of this tree can inherit the pass.
func readTreeWithID(ctx context.Context, root string) stored.State {
	state := stored.ReadTree(ctx, root)
	if state.OK {
		state.Tree = stored.TreeID(ctx, root, state.Dirty)
	}
	return state
}

func warnUnreadableTree(stderr io.Writer, opts options) {
	if !opts.quiet {
		fmt.Fprintln(stderr, "gate: the working tree could not be read; no result record was saved")
	}
}

// saveRecord writes the run's result record. Reported, never fatal: the
// record is a convenience for other tools, and the run's own status is the
// verdict.
func saveRecord(ctx context.Context, stderr io.Writer, opts options, results []gateResult, state stored.State, fingerprint, portable string, started time.Time, wall, waited time.Duration, code Code) {
	opts = opts.withEnv(ctx)
	rec := record{
		Schema: recordSchema, Root: stored.Canonical(opts.root), Head: state.Head, Dirty: state.Dirty, Status: state.Status,
		Partial: opts.partial || len(opts.partialWhy) > 0, Started: started, Finished: started.Add(wall), Exit: int(code),
		Fingerprint: fingerprint, PortableFingerprint: portable, LoadWaitMs: waited.Milliseconds(),
		Gates: make([]result, 0, len(results)), Tree: state.Tree, Inputs: state.Inputs,
		Holes:   len(opts.partialWhy) > 0 || len(opts.skippedTools) > 0,
		Version: gitleaksVersion(ctx, opts.environ()), GitleaksCfg: gitleaksFingerprint(opts.root), Base: opts.inertBase,
	}
	for _, res := range results {
		rec.Gates = append(rec.Gates, toResult(res))
	}
	settleInertDirt(ctx, opts, &rec)
	// Read as carried: after a commit of the gated tree the stored pass is still
	// this tree's, and a named run merges into it instead of replacing it.
	old, err := loadCarried(ctx, opts.environ(), rec.Root, state)
	fullPass := false
	if err == nil {
		fullPass, _ = stored.Verdict(old.Schema, old.Head, old.Status, old.Partial, old.Exit, state)
		fullPass = fullPass && old.Inputs == rec.Inputs
	}
	if err == nil && rec.Partial {
		var merged bool
		if rec, merged = mergeRecord(old, rec, opts.fullRoles, opts.fullHoles); merged && !rec.Partial && opts.fullGates != nil {
			full := opts
			full.gates = opts.fullGates
			// As the run started, not as the folders read now.
			full.inputsHash = state.Inputs
			rec.Fingerprint, rec.PortableFingerprint = gateFingerprints(ctx, full)
		}
	}
	// A passing partial run (`gate quick`, `gate run x`) proves less than a
	// whole-project pass of this very tree and must not replace it, or the
	// next bare gate reruns everything.
	if !rec.Partial || rec.Exit != 0 || !fullPass {
		if err := writeRecord(opts.environ(), rec); err != nil {
			fmt.Fprintf(stderr, "gate: cannot write the result record: %v\n", err)
		}
	}
	if !rec.Partial && rec.Exit == 0 {
		if err := writeTreePass(ctx, opts.root, rec, time.Now()); err != nil {
			fmt.Fprintf(stderr, "gate: cannot write the tree pass: %v\n", err)
		}
	}
	// Another worktree of the repository at this HEAD may stand on this pass.
	if !rec.Partial && !rec.Dirty && rec.Exit == 0 {
		if path, ok := repoPassPath(ctx, opts.root); ok {
			if err := writeRecordAtIfChanged(path, rec); err != nil {
				fmt.Fprintf(stderr, "gate: cannot write the repository's pass: %v\n", err)
			}
		}
	}
	// Cached passes are skipped: their speed says nothing about a cold run.
	passed := map[string]int64{}
	for _, res := range results {
		if res.outcome() == outcomeRan && !res.reused && res.code == Success && res.cache.label() == "" {
			passed[res.spec.durationKey()] = res.elapsed.Milliseconds()
		}
	}
	if err := stored.AppendDurations(opts.environ(), opts.root, passed); err != nil {
		fmt.Fprintf(stderr, "gate: cannot write the duration history: %v\n", err)
	}
}

// groupRun is what running one schedule group needs from the run around it.
type groupRun struct {
	// userStopped reports a stop that reached the caller's context, where
	// runCtx also ends for fail-fast.
	userStopped func() bool
	opts        options
	results     []gateResult
	// done[i] closes when gate i has a final result or will never get one;
	// needed[i] lists the gates i waits on.
	done     []chan struct{}
	needed   [][]int
	slots    chan struct{}
	loads    *loadWaiter
	stream   *resultStream
	stopFast context.CancelFunc
	stderr   io.Writer
}

// cancelRest stops every running gate after gate i's failure when fail-fast is
// on, or when i failed in the last record too.
func (g *groupRun) cancelRest(i int, res gateResult) {
	role := g.opts.gates[i].role
	_, again := g.opts.failedBefore[role]
	switch {
	case g.opts.failFast:
	case again && !res.interrupted:
		fmt.Fprintf(g.stderr, "gate: %s failed again; cancelled the rest\n", role)
	default:
		return
	}
	g.stopFast()
}

// cancelsRest reports whether a failure can cancel the other running gates.
func (o options) cancelsRest() bool { return o.failFast || len(o.failedBefore) > 0 }

// run executes a group's gates in declaration order. Explicit serial settings
// or --serial sequence a group; otherwise groups run concurrently, with needs
// dependencies awaited separately. A failure stops the rest of its group.
func (g *groupRun) run(ctx context.Context, group []int) {
	closed := map[int]bool{}
	defer func() {
		for _, i := range group {
			if !closed[i] {
				close(g.done[i])
			}
		}
	}()
	for _, i := range group {
		if g.results[i].reused {
			close(g.done[i])
			closed[i] = true
			g.stream.emit(g.results[i])
			continue
		}
		if reason := g.awaitNeeds(ctx, i); reason != "" {
			if ctx.Err() != nil {
				return
			}
			g.results[i] = gateResult{spec: g.opts.gates[i], skipped: true, skipReason: reason}
			g.stream.emit(g.results[i])
			close(g.done[i])
			closed[i] = true
			continue
		}
		// A cancelled run starts nothing further. Leaving these
		// zero-valued reports them as skipped, rather than
		// as failures from an exec that was never going to happen.
		if ctx.Err() != nil {
			return
		}
		if !acquireJob(ctx, g.slots) {
			return
		}
		g.loads.wait(ctx)
		g.results[i] = runOne(ctx, g.opts.gates[i], g.opts)
		if g.userStopped() {
			g.results[i].cancelled = false
		}
		releaseJob(g.slots)
		close(g.done[i])
		closed[i] = true
		// Emitted here rather than after the wait: the stream's
		// value is that a gate's outcome is readable while the slow
		// one beside it is still running.
		g.stream.emit(g.results[i])
		// A gate that never reached its command carries the zero
		// Code, which is Success. Only a gate that started has a
		// verdict to read, so the chain stops on either -- unless
		// the project allowed this failure, in which case the
		// group runs on past it.
		res := g.results[i]
		if res.unmet {
			continue
		}
		if !res.started || (res.code != Success && !res.excused()) {
			if g.stopFast != nil && res.started {
				g.cancelRest(i, res)
			}
			return
		}
	}
}

// awaitNeeds blocks until every gate i needs has finished. It returns why i
// must not run, or "" when every need passed (or the run was cancelled, which
// the caller sees on ctx).
func (g *groupRun) awaitNeeds(ctx context.Context, i int) string {
	for _, j := range g.needed[i] {
		select {
		case <-g.done[j]:
		case <-ctx.Done():
			return ""
		}
		res := g.results[j]
		if !res.started || (res.code != Success && !res.excused()) {
			return "needs " + g.opts.gates[j].role + ", which did not pass"
		}
	}
	return ""
}

// resolveNeeds maps each gate's needs to indexes. A name that no gate in this
// run carries is dropped, as is a gate naming itself.
func resolveNeeds(gates []gateSpec) [][]int {
	out := make([][]int, len(gates))
	for i, g := range gates {
		for _, name := range g.needs {
			for j, other := range gates {
				if j != i && other.role == name {
					out[i] = append(out[i], j)
				}
			}
		}
	}
	return out
}

// checkNeedsOrder refuses a run in which waiting could never end: a gate
// waits on one that sits behind it in a serial chain, directly or through
// other gates. Names the cycle's gates.
func checkNeedsOrder(gates []gateSpec, serial bool) error {
	needed := resolveNeeds(gates)
	after := make([][]int, len(gates)) // after[j]: gates that cannot start before j ends
	indegree := make([]int, len(gates))
	edge := func(from, to int) {
		after[from] = append(after[from], to)
		indegree[to]++
	}
	for i, ns := range needed {
		for _, j := range ns {
			edge(j, i)
		}
	}
	for _, group := range schedule(gates, serial) {
		for k := 1; k < len(group); k++ {
			edge(group[k-1], group[k])
		}
	}
	var queue []int
	for i, d := range indegree {
		if d == 0 {
			queue = append(queue, i)
		}
	}
	seen := 0
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		seen++
		for _, k := range after[i] {
			if indegree[k]--; indegree[k] == 0 {
				queue = append(queue, k)
			}
		}
	}
	if seen == len(gates) {
		return nil
	}
	var stuck []string
	for i, d := range indegree {
		if d > 0 {
			stuck = append(stuck, gates[i].role)
		}
	}
	return fmt.Errorf("needs cannot be satisfied: %s wait on each other, counting serial order", strings.Join(stuck, ", "))
}

// schedule returns index groups: gates within a group run in sequence, and
// groups run concurrently. Every gate is its own group unless it was marked
// serial, and the serial ones share a single group. A whole-run --serial puts
// every gate in that one group, which is why a group and --serial are the same
// code path rather than two that have to agree.
//
// Concurrency is the default because it is markedly faster; only the
// project knows when a gate depends on another's result. See AGENTS.md,
// Concurrency.
//
// The chain keeps the position of its first gate, so --list reads in the order
// the gates were declared rather than sorting the serial ones to the end.
func schedule(gates []gateSpec, serial bool) [][]int {
	out := make([][]int, 0, len(gates))
	chain := -1
	for i, g := range gates {
		if !serial && !g.serial {
			out = append(out, []int{i})
			continue
		}
		if chain < 0 {
			chain = len(out)
			out = append(out, nil)
		}
		out[chain] = append(out[chain], i)
	}
	return out
}

// leavesOut reports whether this run skips g for what it is: an e2e or fuzz
// gate nobody asked for, or a ci = false gate in CI.
func (o options) leavesOut(g gateSpec) bool {
	return (g.e2e && o.skipE2E) || (g.fuzz && o.skipFuzz) || (g.localOnly && o.skipLocal)
}

// writeOptInNotes names the opt-in gates a run left out.
func writeOptInNotes(w io.Writer, opts options) {
	if opts.quiet {
		return
	}
	if opts.skippedE2E > 0 {
		fmt.Fprintf(w, "gate: %d e2e gate(s) skipped; `gate --e2e` runs them\n", opts.skippedE2E)
	}
	if len(opts.unreachedTests) > 0 {
		fmt.Fprintf(w, "gate: not run, no gate reaches them: %s (name one in CI or .gate.toml to run it)\n", strings.Join(opts.unreachedTests, ", "))
	}
	if opts.skippedFuzz > 0 {
		fmt.Fprintln(w, "gate: fuzz gate skipped; `gate --fuzz` runs it (a pre-push hook and CI always do)")
	}
	if opts.skippedLocal > 0 {
		fmt.Fprintf(w, "gate: %d gate(s) skipped in CI (ci = false in .gate.toml)\n", opts.skippedLocal)
	}
}

// acquireJob takes one slot from a --jobs cap. A nil channel is no cap.
// False means the run was cancelled while waiting, so this gate must not
// start -- the same skip path a cancelled ctx hits before exec.
func acquireJob(ctx context.Context, slots chan struct{}) bool {
	if slots == nil {
		return true
	}
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func releaseJob(slots chan struct{}) {
	if slots != nil {
		<-slots
	}
}

// writeProfile names what a run cost: wall time against summed gate time,
// and the slowest gates first.
//
// stderr only, so the machine shapes on stdout -- --ndjson's stream above
// all -- are untouched, and arrival order there is unchanged: this reads the
// finished results after the fact rather than the stream as it happens. A
// gate that never ran has no time to report and is left out of both the sum
// and the ranking, for the same reason it carries no ms in the stream.
func writeProfile(w io.Writer, results []gateResult, wall time.Duration) {
	sum, ran, slowest := profile(results)
	overlap := 1.0
	if wall > 0 {
		overlap = float64(sum) / float64(wall)
	}
	fmt.Fprintf(w, "gate: profile wall %s sum %s (%.1fx overlap) across %d gate(s)\n",
		wall.Round(time.Millisecond), sum.Round(time.Millisecond), overlap, ran)
	if ran > 0 {
		fmt.Fprintf(w, "gate: slowest %s\n", slowest)
	}
}

// profile sums the time of every gate that ran and names the three slowest,
// slowest first, as "name 1.2s, name 300ms".
func profile(results []gateResult) (sum time.Duration, count int, slowest string) {
	type slow struct {
		name    string
		elapsed time.Duration
	}
	var ran []slow
	for _, res := range results {
		if res.skipped || !res.started {
			continue
		}
		sum += res.elapsed
		ran = append(ran, slow{res.spec.label(), res.elapsed})
	}
	slices.SortFunc(ran, func(a, b slow) int {
		return cmp.Compare(b.elapsed, a.elapsed)
	})

	const top = 3
	parts := make([]string, 0, min(top, len(ran)))
	for _, s := range ran[:min(top, len(ran))] {
		parts = append(parts, fmt.Sprintf("%s %s", s.name, s.elapsed.Round(time.Millisecond)))
	}
	return sum, len(ran), strings.Join(parts, ", ")
}

// failFastTrigger reports whether some gate produced a non-allowed verdict
// of its own. Those are what --fail-fast interrupts the others for; a run
// that was only signalled has none, and Interrupted must stay the aggregate.
func failFastTrigger(results []gateResult) bool {
	for _, r := range results {
		if !r.started || r.interrupted || r.skipped {
			continue
		}
		if r.code != Success && !r.excused() {
			return true
		}
	}
	return false
}

// report prints the declaration-ordered final report; results may have streamed
// as gates finished. It returns the aggregate status.
func report(results []gateResult, opts options, stdout, stderr io.Writer) Code {
	aggregate := Success
	// Streamed output was already shown line by line; quoting it again is noise.
	quote := writeFailureRegion
	if opts.stream {
		quote = func(io.Writer, *lineTracker) {}
	}
	// The first gate a limit killed, for the remedy printed once at the end.
	// A run where three gates overran has one thing to say, not three.
	killed, killedAfter, sawTimeout := "", time.Duration(0), false
	// Fail-fast interrupts are collateral of a command's own failure.
	// They must not become the aggregate -- that verdict is the first
	// non-allowed failure -- the way a user signal's Interrupted must.
	ignoreInterrupt := opts.cancelsRest() && failFastTrigger(results)
	// A green multi-gate run is one line: the per-gate list is as long as the
	// logs it stands for, and `gate record` still has it.
	collapse := !opts.quiet && len(results) > 1 && allPassed(results)
	if collapse {
		opts.quiet = true
	}
	for _, res := range results {
		code := reportOutcome(res, opts, quote, stdout, stderr)
		if res.outcome() == outcomeTimedOut && !sawTimeout {
			killed, killedAfter, sawTimeout = res.spec.role, res.spec.timeout, true
		}

		// Said out loud whatever else happened to this gate: losing a log is
		// the one failure nobody would otherwise notice. Per the precedence
		// on gateResult.outcome it fails a run that would have passed, and
		// leaves a verdict the command itself produced alone.
		if res.fatalErr != nil {
			fmt.Fprintf(stderr, "gate: %v\n", res.fatalErr)
			// A lost log is not the command's verdict, so it is never excused.
			if code == Success || res.excused() {
				code = Fatal
			}
		}
		if res.note != "" {
			// Neither the gate's verdict nor the run's: the command passed
			// and its log simply ends early, which a reader of the log would
			// otherwise have no way to tell from a command that printed less.
			fmt.Fprintf(stderr, "gate: %s\n", res.note)
		}
		// An allowed gate never moves the aggregate: the project said this
		// failure is not a verdict on the run. Everything else about it is
		// still reported above, so allowing is never hiding.
		if aggregate == Success && (res.fatalErr != nil || !res.excused()) {
			if ignoreInterrupt && res.outcome() == outcomeInterrupted {
				continue
			}
			aggregate = code
		}
		if line := actionsError(res, opts.actions, opts.ndjson || opts.jsonList); line != "" {
			fmt.Fprint(stderr, line)
		}
	}
	if sawTimeout {
		writeTimeoutRemedy(stderr, killed, killedAfter, opts.timeoutSet)
	}
	writeFailedSteps(stderr, results)
	if collapse && aggregate == Success {
		longest := runSpan(results, opts.serial)
		fmt.Fprintf(stdout, "gate: ok  %d gates  %s  logs %s\n",
			len(results), longest.Round(time.Millisecond), filepath.Dir(results[0].logPath))
	}
	return aggregate
}

// runSpan is how long the gates took: the slowest when they ran concurrently,
// the sum when one ran after another.
func runSpan(results []gateResult, serial bool) time.Duration {
	var span time.Duration
	for _, res := range results {
		if serial {
			span += res.elapsed
		} else {
			span = max(span, res.elapsed)
		}
	}
	return span
}

// allPassed reports whether every gate ran and exited 0 with a log, the only
// run whose per-gate lines carry nothing a reader needs.
func allPassed(results []gateResult) bool {
	for _, res := range results {
		if res.outcome() != outcomeRan || res.reused || res.code != Success || res.fatalErr != nil || res.note != "" || res.logPath == "" {
			return false
		}
	}
	return true
}

// writeFailedSteps names each failure last, so tail of the report is enough
// to see what failed and which log holds it.
func writeFailedSteps(w io.Writer, results []gateResult) {
	for _, res := range results {
		name, log := failedStep(res)
		if name == "" {
			continue
		}
		word := "failed"
		if res.excused() {
			word = "failed (allowed)"
		}
		fmt.Fprintf(w, "gate: %s: %s -> %s\n", word, name, log)
	}
}

func failedStep(res gateResult) (name, log string) {
	switch res.outcome() {
	case outcomeRan:
		if res.code == Success {
			return "", ""
		}
	case outcomeTimedOut, outcomeNotFound, outcomeNoRun:
	case outcomeInterrupted, outcomeSkipped:
		return "", ""
	}
	if res.logPath == "" {
		return "", ""
	}
	name = res.spec.short()
	if name == "" {
		name = res.spec.role
	}
	if res.spec.role != "" {
		name += " (gate run " + res.spec.role + ")"
	}
	return name, res.logPath
}

// reportOutcome prints one gate's outcome and returns the status it carries.
func reportOutcome(res gateResult, opts options, quote func(io.Writer, *lineTracker), stdout, stderr io.Writer) Code {
	switch res.outcome() {
	case outcomeSkipped:
		// Never affects the aggregate: a skip is not a verdict, and
		// inventing one would be the lie this reports to avoid. It
		// goes to stderr because it only ever accompanies a failure
		// or a partial pass.
		if res.started {
			fmt.Fprintf(stderr, "gate: SKIP  %s  (%s)\n", res.spec.verdictName(res.spec.short()), res.skipReason)
		} else {
			fmt.Fprintf(stderr, "gate: SKIP  %s  (not run: %s)\n", res.spec.verdictName(res.spec.short()), res.skipReason)
		}
	case outcomeNoRun:
		// No command, so no verdict to pass through: gate's own failure,
		// printed by the caller, is the whole report.
		return Fatal
	case outcomeInterrupted:
		// Stopped, not judged -- the same distinction a timeout gets. The
		// status reported is the signal that reached gate, never the
		// signal gate sent the child, which would name gate's own
		// mechanism as the cause. fail-fast's own stop is cancelled.
		word := "INTERRUPTED"
		if res.cancelled {
			word = "cancelled"
		}
		fmt.Fprintf(stderr, "gate: %s  %s  (stopped, not failed)\n", word, res.spec.verdictName(res.spec.short()))
		quote(stderr, res.tracker)
		fmt.Fprintf(stderr, "gate: partial log  %s\n", res.logPath)
		return Interrupted
	case outcomeTimedOut:
		allowed := ""
		if res.excused() {
			allowed = "; allowed"
		}
		fmt.Fprintf(stderr, "gate: TIMEOUT after %s  %s  (killed, not failed%s)\n",
			res.spec.timeout, res.spec.verdictName(res.spec.short()), allowed)
		writeLastOutput(stderr, res.tracker)
		quote(stderr, res.tracker)
		fmt.Fprintf(stderr, "gate: partial log  %s\n", res.logPath)
		return TimedOut
	case outcomeNotFound:
		allowed := ""
		if res.excused() {
			allowed = " (allowed)"
		}
		cause := ""
		if res.cause != "" {
			cause = ": " + res.cause
		}
		fmt.Fprintf(stderr, "gate: cannot run %q%s%s\n", res.spec.short(), cause, allowed)
		return NotFound
	case outcomeRan:
		reportRan(res, opts, quote, stdout, stderr)
		return res.code
	}
	return Success
}

func reportRan(res gateResult, opts options, quote func(io.Writer, *lineTracker), stdout, stderr io.Writer) {
	if res.reused {
		if !opts.quiet {
			fmt.Fprintf(stdout, "gate: reused  %s  (inert since %s)\n", res.spec.verdictName(res.spec.label()), res.reusedFrom)
		}
		return
	}
	if res.code == Success {
		if !opts.quiet {
			cached := ""
			if label := res.cache.label(); label != "" {
				cached = "  (" + label + ")"
			}
			if res.spec.derivedTimeout {
				cached += "  (timeout " + res.spec.timeout.String() + ")"
			}
			fmt.Fprintf(stdout, "gate: ok  %s  %s  %s%s\n",
				res.spec.verdictName(res.spec.label()), res.elapsed.Round(time.Millisecond), res.logPath, cached)
		}
		return
	}
	allowed := ""
	if res.excused() {
		allowed = " (allowed)"
	}
	if res.oom {
		fmt.Fprintf(stderr, "gate: FAIL%s %s  %s  %s  %s\n",
			allowed, "killed: memory cap "+res.memory, res.spec.verdictName(res.spec.short()), res.elapsed.Round(time.Millisecond), res.logPath)
		quote(stderr, res.tracker)
		return
	}
	fmt.Fprintf(stderr, "gate: FAIL%s exit %d  %s  %s  %s\n",
		allowed, int(res.code), res.spec.verdictName(res.spec.short()), res.elapsed.Round(time.Millisecond), res.logPath)
	quote(stderr, res.tracker)
}

// writeTimeoutRemedy names the fix for a gate the limit killed.
//
// The default is aggressive on purpose and kills the occasional working gate,
// so this is a line a real user reaches regularly,
// and one that says "killed, not failed" without saying what to do about it
// leaves them to find the per-gate key in the documentation or not at all.
//
// A gate with a role has a home in .gate.toml, which is where a project's one
// genuinely slow gate belongs; a command the caller named has none, so only
// the flag applies to it.
func writeTimeoutRemedy(w io.Writer, role string, limit time.Duration, flagSet bool) {
	if role == "" {
		fmt.Fprintf(w, "gate: raise it with --timeout %s, or --timeout 0 to run with no limit\n", doubled(limit))
		return
	}
	if flagSet {
		fmt.Fprintln(w, "gate: raise it with a larger --timeout (it overrides a gate's own timeout key), or --timeout 0 to run with no limit")
		return
	}
	// A suggested --timeout gets passed on every later run and overrides the
	// p95-based limit of gates that need none, so the advice stays per gate.
	fmt.Fprintf(w, "gate: raise it for that gate alone: .gate.toml [gates.%s] timeout = %q\n", tomlKey(role), doubled(limit))
}

// tomlKey is name as a table key: bare when TOML allows it, else quoted.
func tomlKey(name string) string {
	if name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == "" {
		return name
	}
	return strconv.Quote(name)
}

// doubled is twice limit, rounded up to a whole second, in the config grammar.
func doubled(limit time.Duration) string {
	secs := int64((2*limit + time.Second - 1) / time.Second)
	if secs%60 == 0 {
		return fmt.Sprintf("%dm", secs/60)
	}
	return fmt.Sprintf("%ds", secs)
}

// stopGrace is how long a timed-out or interrupted gate has between SIGINT
// and SIGKILL to its process group; stopGraceOf lets a test shorten it.
const defaultStopGrace = 5 * time.Second

// armStop makes cmd stop as a gate does, before it starts: the whole process
// group, not just the child, since a test runner that spawned workers would
// otherwise leave them behind holding a port; SIGINT first, and a child that
// ignores it still gets reaped rather than hanging the run it was supposed to
// bound. finish, called once Wait has returned, reports whether a stop was
// delivered. Wait returning means the command is gone, not its group: a
// worker that ignored SIGINT, or is still handling it, gets the rest of the
// grace.
func armStop(ctx context.Context, cmd *exec.Cmd) (finish func() bool) {
	setProcessGroup(cmd)
	var killBy time.Time
	cmd.Cancel = func() error {
		// A stop that arrives once the command is reaped stopped nothing, and
		// exec would report the context's error over the command's status.
		if cmd.Process != nil && errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
			return os.ErrProcessDone
		}
		killBy = time.Now().Add(stopGraceOf(ctx))
		return interruptProcessGroup(cmd)
	}
	cmd.WaitDelay = stopGraceOf(ctx)
	return func() bool {
		if killBy.IsZero() {
			return false
		}
		killProcessGroupBy(cmd, killBy)
		return true
	}
}

// activeRunEnv is the entry that marks a child as this gate's, and the
// environment pairs that carry it. what follows the pid, a gate's log path,
// and makes the entry one run's alone.
func activeRunEnv(what string) (entry string, pairs []string) {
	entry = activeRunVar + "=" + strconv.Itoa(os.Getpid()) + " " + what
	pairs = []string{entry}
	if ns := pidNamespace(); ns != "" {
		pairs = append(pairs, activeRunNSVar+"="+ns)
	}
	return entry, pairs
}

// isolatedHomeBase is where a throwaway HOME is made: on disk, as a runner's
// /home/runner is, and outside the temp and runtime directories that tests of
// sandboxing code refuse a HOME or workdir in. The temp dir is the fallback.
func isolatedHomeBase(e env.Env) string {
	if cache, err := e.UserCacheDir(); err == nil {
		base := filepath.Join(cache, "gate", "homes")
		if os.MkdirAll(base, 0o700) == nil {
			return base
		}
	}
	return cmp.Or(childTempDir(e), e.TempDir())
}

// homeCaches are the caller's cache folders a throwaway HOME links back to:
// a project's scripts/actionlint keeps its checksummed download under
// $HOME/.cache, and a sandbox without network cannot fetch it again.
var homeCaches = []string{"actionlint"}

// linkHomeCaches links each of homeCaches into home's .cache. A link, not a
// copy: removeAllWritable deletes the link and leaves its target alone.
func linkHomeCaches(e env.Env, home string) {
	cache, err := e.UserCacheDir()
	if err != nil {
		return
	}
	for _, name := range homeCaches {
		src := filepath.Join(cache, name)
		if info, err := os.Stat(src); err != nil || !info.IsDir() {
			continue
		}
		dst := filepath.Join(home, ".cache", name)
		if os.MkdirAll(filepath.Dir(dst), 0o700) == nil {
			_ = os.Symlink(src, dst)
		}
	}
}

// unmetWhy names the gates an unmet `requires` skipped.
func unmetWhy(results []gateResult) (why []string) {
	for _, res := range results {
		if res.unmet {
			why = append(why, res.spec.short()+" skipped: "+res.skipReason)
		}
	}
	return why
}

// probeRequires runs a gate's `requires` probe the way its command would run:
// same shell, directory, environment and time limit. Its output is dropped.
// It returns why the gate must not run, or "" when the probe exited 0.
func probeRequires(ctx context.Context, spec gateSpec, opts options, home string) string {
	if spec.requires == "" {
		return ""
	}
	if spec.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = withLimit(ctx, spec.timeout)
		defer cancel()
	}
	argv := shellArgv(spec.requires)
	cmd := opts.environ().Command(ctx, argv[0], argv[1:]...)
	finishStop := armStop(ctx, cmd)
	cmd.Dir = spec.dir
	cmd.Env = childPWD(pinTempDir(opts.environ(), opts.tempDir, childEnviron(opts.environ())), spec.dir)
	for k, v := range spec.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, activeRootsVar+"="+activeRootsValue(opts.environ(), spec.root, spec.dir))
	if home != "" {
		cmd.Env = isolatedEnv(cmd.Env, home)
	}
	err := cmd.Run()
	finishStop()
	if err == nil {
		return ""
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return fmt.Sprintf("requires `%s` exited %d", spec.requires, exit.ExitCode())
	}
	return fmt.Sprintf("requires `%s`: %v", spec.requires, err)
}

// fuzzShell is sh -c on Linux. On Windows the fuzz script goes on stdin:
// CreateProcess quotes -c, and msys sh then treats a lone apostrophe as a quote.
func fuzzShell(spec gateSpec) (name string, args []string, stdin io.Reader) {
	if spec.fuzz && runtime.GOOS == "windows" && len(spec.argv) >= 4 && spec.argv[1] == "-c" {
		return spec.argv[0], []string{"-s"}, strings.NewReader(detect.StdinScript(spec.argv))
	}
	return spec.argv[0], spec.argv[1:], nil
}

// setWaitOutcome is how the command ended: timeout and interrupt outrank
// the wait status, then not-found, then the exit code, including CommandSkip.
func setWaitOutcome(res *gateResult, runErr error, runCtx context.Context, spec gateSpec, opts options, stopped bool) {
	switch {
	case stopped && spec.timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded):
		// Checked before the exit status, because the kill makes a timed-out
		// gate look signalled. It was not: it was stopped, and saying so is
		// the difference between "your tests are broken" and "your tests are
		// slower than the limit".
		res.timedOut = true
		res.code = TimedOut
	case stopped && errors.Is(runCtx.Err(), context.Canceled):
		// Checked before the exit status for the same reason a timeout is:
		// the kill makes an interrupted gate look signalled, and it was not
		// -- it was stopped.
		res.interrupted = true
		res.cancelled = opts.cancelsRest()
		res.code = Interrupted
	case runErr != nil && (isNotFound(runErr) || isUnexecutable(runErr)):
		res.notFound = true
		res.cause = startFailure(runErr)
		res.code = NotFound
	default:
		res.code = resolveCode(runErr)
	}
	if res.code == CommandSkip && !res.timedOut && !res.interrupted && !res.notFound {
		// The command judged itself out of this tree; that is not a pass,
		// and not a failure of the run.
		res.skipped = true
		res.unmet = true
		res.skipReason = "command skip"
	}
}

// runOne runs a single gate, sending every byte it writes to a log file and
// keeping only a bounded summary in memory.
func runOne(ctx context.Context, spec gateSpec, opts options) gateResult {
	opts = opts.withEnv(ctx)
	spec = scanSinceLastPass(ctx, spec, opts)
	res := gateResult{spec: spec, logPath: opts.logPath, ran: true, ranAt: time.Now()}

	// The throwaway HOME is made once per gate rather than once per run, so a
	// gate that writes into its HOME cannot reach the next one. Made before
	// the log so a failure here leaves no empty log file behind.
	isolated := isolateAware(opts, spec)
	home := ""
	if isolated {
		dir, err := os.MkdirTemp(isolatedHomeBase(opts.environ()), runDirPrefix(isolatedHomePrefix))
		if err != nil {
			res.fatalErr = fmt.Errorf("cannot create an isolated HOME: %w", err)
			return res
		}
		home = dir
		defer discardDir(home)
		linkHomeCaches(opts.environ(), home)
	}

	// Before the log is opened: the log holds the command's bytes and the
	// trailer, and a gate that never ran has neither.
	if reason := probeRequires(ctx, spec, opts, home); reason != "" {
		// An interrupted probe judged nothing: the gate is unreached.
		return gateResult{spec: spec, ran: ctx.Err() == nil, skipped: ctx.Err() == nil, unmet: ctx.Err() == nil, skipReason: reason}
	}

	file, err := openLog(opts.environ(), &res, spec)
	if err != nil {
		res.fatalErr = err
		return res
	}
	logFile := wrapLog(file)

	res.tracker = newLineTracker(opts.tail)
	cache := &cacheScanner{}

	runCtx := ctx
	if spec.timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = withLimit(ctx, spec.timeout)
		defer cancel()
		res.tracker.cutoff, _ = runCtx.Deadline()
	}

	argv0, argvRest, fuzzStdin := fuzzShell(spec)
	cmd := opts.environ().Command(runCtx, argv0, argvRest...)
	finishStop := armStop(ctx, cmd)
	cmd.Dir = spec.dir
	cmd.Env = childPWD(quickRaceExit(opts.environ(), pinTempDir(opts.environ(), opts.tempDir, childEnviron(opts.environ()))), spec.dir)
	// Appended after the process environment, so the gate wins over an
	// inherited value the way a prefix on the command line would. os/exec
	// keeps the last of duplicate keys, which is what makes appending an
	// override rather than a second value. GATE_ACTIVE_ROOTS is rewritten
	// after that loop: CI-derived env can carry the name, and leaving the
	// last write to spec.env would reopen detection.
	for k, v := range spec.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = childGoCache(cmd.Env, opts)
	runEntry, runPairs := activeRunEnv(res.logPath)
	cmd.Env = append(append(cmd.Env, activeRootsVar+"="+activeRootsValue(opts.environ(), spec.root, spec.dir)), runPairs...)
	if isolated {
		cmd.Env = isolatedEnv(cmd.Env, home)
	}
	if opts.partialFile != "" {
		cmd.Env = append(cmd.Env, partialFileVar+"="+opts.partialFile)
	}
	cmd.Stdin = fuzzStdin
	// One writer for both streams, so interleaving in the log matches what a
	// terminal would have shown. Splitting them would reorder the very lines
	// a failure is read from.
	logSink := &lenientWriter{w: logFile}
	writers := []io.Writer{logSink, res.tracker, cache}
	var live *prefixWriter
	if opts.streamOut != nil {
		name := spec.role
		if name == "" {
			name = spec.short()
		}
		live = newPrefixWriter(opts.streamOut, name)
		writers = append(writers, live)
	}
	sink := io.MultiWriter(writers...)
	// gate owns the pipe, because exec reports a writer that outlived the
	// command (ErrWaitDelay) only when the command succeeded, and a failing
	// command's log would end early without a word.
	pr, pw, pipeErr := makePipe()
	if pipeErr != nil {
		res.fatalErr = fmt.Errorf("cannot make a pipe for the command's output: %w", pipeErr)
		finishUnstartedLog(logFile, &res)
		return res
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(sink, pr)
	}()

	started := time.Now()
	runErr := cmd.Start()
	_ = pw.Close()
	// A deadline that passes after the command exited, during the wait for
	// its pipes, stopped nothing: only a delivered stop (or a context that
	// was already done at start) makes the status the gate's own.
	stopped := runErr != nil && runCtx.Err() != nil && errors.Is(runErr, runCtx.Err())
	var childStart uint64
	if runErr == nil {
		childStart = processStart(cmd.Process.Pid)
		runErr = cmd.Wait()
	}
	res.elapsed = time.Since(started)
	// The group kill closes the pipe, so it comes before the wait on the pipe.
	if finishStop() {
		stopped = true
	}
	// A process the command started may still hold the pipe: it gets the
	// grace to finish writing, and a log it did not finish is reported cut
	// whatever the command's own status was.
	select {
	case <-copied:
	case <-time.After(stopGraceOf(ctx)):
		_ = pr.Close()
		<-copied
		res.logCut = true
	}
	_ = pr.Close()
	res.started = true
	killGateOrphans(ctx, runEntry, childStart)

	// Whether the command left a partial last line has to be read before
	// close finalises it, so the trailer below starts on a line of its own
	// without inventing a newline the command did not write.
	danglingLine := res.tracker.pending()
	res.tracker.close()
	cache.close()
	if live != nil {
		live.close()
	}
	res.cache = cache.verdict()

	setWaitOutcome(&res, runErr, runCtx, spec, opts, stopped)
	if memoryKillLabel(int(res.code), cgroupOOMCount(ctx) > opts.oomBase, opts.memory) != "" {
		res.oom = true
		res.memory = capInForce(ctx, opts.memory)
	}

	// A log that records output but not outcome answers the wrong question
	// when it is read later. The trailer is the only thing gate writes into
	// a log, it is one line, and it comes after every byte the command
	// wrote -- so nothing is displaced and the log still starts with exactly
	// what the command produced.
	if logSink.err != nil {
		res.fatalErr = fmt.Errorf("log %s may be incomplete: %w", res.logPath, logSink.err)
	}
	if res.logCut {
		// Reported, never a verdict and never a code: the command's own
		// status passed through above, and this only says why the log is
		// shorter than the command that wrote it.
		res.note = fmt.Sprintf("log %s ends early: a process the command started still held its output", res.logPath)
	}
	if err := writeTrailer(logFile, res, danglingLine); err != nil && res.fatalErr == nil {
		res.fatalErr = fmt.Errorf("log %s may be incomplete: %w", res.logPath, err)
	}

	// The complete log is the guarantee this tool rests on, so a failure to
	// finish writing it is said out loud rather than discarded in a defer.
	// It reports beside a verdict the command produced and never replaces
	// one, so a gate that failed still reports its own status; where the
	// command passed there is no verdict to displace, and the run comes back
	// Fatal because a log nobody can read is not a pass. See AGENTS.md, "A
	// log close error is reported, not deferred away".
	if err := logFile.Close(); err != nil && res.fatalErr == nil {
		res.fatalErr = fmt.Errorf("log %s may be incomplete: %w", res.logPath, err)
	}

	return res
}

// finishUnstartedLog gives a log opened for a command that never ran the same
// trailer and close reporting as one that did.
func finishUnstartedLog(logFile io.WriteCloser, res *gateResult) {
	res.code = Fatal
	if err := writeTrailer(logFile, *res, false); err != nil {
		res.fatalErr = fmt.Errorf("%w; log %s may be incomplete: %w", res.fatalErr, res.logPath, err)
	}
	if err := logFile.Close(); err != nil {
		res.fatalErr = fmt.Errorf("%w; log %s may be incomplete: %w", res.fatalErr, res.logPath, err)
	}
}

// Seams for tests that need the log or the pipe to fail.
var (
	wrapLog  = func(f *os.File) io.WriteCloser { return f }
	makePipe = os.Pipe
)

// lenientWriter remembers the first write error and keeps accepting bytes.
// io.MultiWriter stops at the first failing writer, which would stop the copy
// feeding the command's pipe: the command would die of SIGPIPE and the tracker
// would never see its output, so a full disk would change the verdict.
type lenientWriter struct {
	w   io.Writer
	err error
}

func (l *lenientWriter) Write(p []byte) (int, error) {
	if l.err == nil {
		if _, err := l.w.Write(p); err != nil {
			l.err = err
		}
	}
	return len(p), nil
}

// openLog creates the file this gate's output goes to, and records its path.
//
// Both branches create it 0600 rather than os.Create's 0666-minus-umask: a log
// holds whatever the command printed, which can include tokens and connection
// strings.
func openLog(e env.Env, res *gateResult, spec gateSpec) (*os.File, error) {
	if res.logPath != "" {
		// A path the caller chose with --log: create it, but do not impose
		// gate's own privacy on a location it does not own.
		if err := os.MkdirAll(filepath.Dir(res.logPath), 0o755); err != nil {
			return nil, fmt.Errorf("cannot create log directory: %w", err)
		}
		f, err := openLogFile(res.logPath)
		if err != nil {
			return nil, fmt.Errorf("cannot create log %s: %w", res.logPath, err)
		}
		return f, nil
	}

	// gate's own directory is private. An existing path that is a symlink is
	// refused rather than followed: MkdirAll and Stat would otherwise chmod
	// and write through a planted link in a shared 1777 parent.
	dir := logDir(e)
	if err := prepareLogDir(dir); err != nil {
		return nil, fmt.Errorf("cannot create log directory: %w", err)
	}
	// CreateTemp settles the collision two gates with the same slug would
	// otherwise have, and creates 0600 by definition.
	f, err := os.CreateTemp(dir, slug(spec.argv)+"-*.log")
	if err != nil {
		return nil, fmt.Errorf("cannot create log in %s: %w", dir, err)
	}
	res.logPath = f.Name()
	return f, nil
}

// pruneAge is how long a log stays: a failure looked into the next day still
// has its output. A busy host can write a huge number of logs within that age,
// so age alone does not bound the directory; maxLogs does. Logs are small,
// so the cap sits where a busy host's day of them still fits under it.
const pruneAge = 24 * time.Hour

// maxLogs caps the logs kept. The newest are kept; the excess goes only when
// older than liveLogAge, since a log written to within that window may belong
// to a run in flight in another session.
const (
	maxLogs    = 20000
	liveLogAge = time.Hour
)

func prepareLogDir(dir string) error {
	return prepareLogDirAs(dir, os.Getuid())
}

// prepareLogDirAs is prepareLogDir for the user uid, which must own the
// directory; a test stands for another user with it.
func prepareLogDirAs(dir string, uid int) error {
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return secureLogDir(dir, uid)
}

// pruneLogs removes gate's own logs once they are older than pruneAge, and
// returns how many it removed.
//
// Only ever gate's own directory. A directory --log named is the caller's,
// and gate does not delete files it did not place there.
func pruneLogs(dir string) (removed int) { return pruneLogsBeyond(dir, maxLogs) }

// pruneLogsBeyond is pruneLogs with the count cap named.
func pruneLogsBeyond(dir string, limit int) (removed int) {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	type logFile struct {
		name string
		mod  time.Time
	}
	var kept []logFile
	now := time.Now()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		// A removal that fails is not worth a word: housekeeping must never
		// fail a run that passed, and the next sweep tries again.
		if now.Sub(info.ModTime()) >= pruneAge {
			if os.Remove(filepath.Join(dir, e.Name())) == nil {
				removed++
			}
			continue
		}
		kept = append(kept, logFile{e.Name(), info.ModTime()})
	}
	if len(kept) > limit {
		slices.SortFunc(kept, func(a, b logFile) int { return b.mod.Compare(a.mod) })
		live := liveRunLogs()
		for _, f := range kept[limit:] {
			path := filepath.Join(dir, f.name)
			if now.Sub(f.mod) >= liveLogAge && !live[path] && os.Remove(path) == nil {
				removed++
			}
		}
	}
	return removed
}

// trailerPrefix marks gate's own line in a log. Distinctive enough that a
// reader, or a grep, can tell it from anything the command printed.
const trailerPrefix = "[gate]"

func writeTrailer(w io.Writer, res gateResult, danglingLine bool) error {
	lead := ""
	if danglingLine {
		lead = "\n"
	}
	// The same precedence the reported verdict uses, read from the same
	// place, so the log cannot name one thing and the exit status another.
	word := fmt.Sprintf("exit %d", int(res.code))
	if res.oom {
		word = "killed: memory cap " + res.memory
	}
	switch res.outcome() {
	case outcomeInterrupted:
		word = "interrupted"
	case outcomeTimedOut:
		word = "killed on timeout"
	case outcomeNotFound:
		word = "could not run"
	case outcomeRan, outcomeNoRun, outcomeSkipped:
	}
	_, err := fmt.Fprintf(w, "%s%s %s in %s -- %s\n",
		lead, trailerPrefix, word, res.elapsed.Round(time.Millisecond), oneLine(res.spec.display))
	return err
}

// writeLastOutput says where a killed command had got to: how long it had
// been quiet when its limit passed, and the last thing it said.
func writeLastOutput(w io.Writer, tracker *lineTracker) {
	switch {
	case tracker == nil:
	case tracker.lastAt.IsZero():
		fmt.Fprintln(w, "gate: the command printed nothing")
	default:
		end := tracker.cutoff
		if end.IsZero() {
			end = time.Now()
		}
		last := "(blank lines only)"
		if len(tracker.last) > 0 {
			last = string(tracker.last)
		}
		fmt.Fprintf(w, "gate: last output %s before the kill: %s\n", end.Sub(tracker.lastAt).Round(time.Millisecond), last)
	}
}

// writeFailureRegion quotes the part of the output worth reading. It is a
// display decision only: the complete output is already on disk, and the exit
// status has already decided the verdict, so quoting too little here can cost
// a second look at the log but can never turn a failure into a pass.
func writeFailureRegion(w io.Writer, tracker *lineTracker) {
	if tracker == nil {
		return
	}
	tail := tracker.tail()
	if len(tail) == 0 {
		// "no output" and "none kept" are different facts, and only one of
		// them is true under --tail 0. The log is complete either way, so
		// saying the wrong one sends the reader looking for a log they have
		// been told is empty.
		if tracker.saw {
			fmt.Fprintln(w, "--- output not quoted (--tail 0) ---")
		} else {
			fmt.Fprintln(w, "--- no output ---")
		}
		return
	}
	if marks := tracker.marksAbove(); len(marks) > 0 {
		fmt.Fprintln(w, "--- failure markers above the tail (log line: text) ---")
		for _, m := range marks {
			fmt.Fprintf(w, "%d: %s\n", m.n, m.text)
		}
	}
	fmt.Fprintf(w, "--- last %d line(s) ---\n", len(tail))
	for _, line := range tail {
		fmt.Fprintln(w, line)
	}
}

// resolveCode turns exec's error into the status the caller should see. A
// command that ran and failed reports its own code; one killed by a signal
// has no code of its own, so it reports the shell's 128+signal.
func resolveCode(err error) Code {
	if err == nil {
		return Success
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if signal, ok := terminatingSignal(exitErr); ok {
			return Signaled(signal)
		}
		return Code(exitErr.ExitCode())
	}
	if isNotFound(err) {
		return NotFound
	}
	return Fatal
}

// isUnexecutable is a command that exists but the kernel will not run: no
// execute bit (EACCES) or no interpreter line (ENOEXEC).
func isUnexecutable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOEXEC)
}

// startFailure is the reason without exec's own prefix, which repeats the
// command the line already names.
func startFailure(err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err.Error()
	}
	if ee, ok := errors.AsType[*exec.Error](err); ok {
		return ee.Err.Error()
	}
	return err.Error()
}

func isNotFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

// slug reduces a command line to something safe and recognisable in a
// filename, so a directory of logs can be read without opening them.
//
// The command's directory is dropped first. A resolved path eats the whole
// budget below before reaching the command: tsc and biome in one project
// produced two logs named after the same 40 characters of parent directory,
// differing only by sequence number, which is precisely the case this
// function exists to prevent.
func slug(argv []string) string {
	if len(argv) > 0 {
		argv = append([]string{filepath.Base(argv[0])}, argv[1:]...)
	}

	// Every run of anything else collapses to one dash, so the result is
	// pure ASCII and the budget below cannot cut a rune in half. Capping
	// before the trim is what keeps a long command from ending in a dash.
	out := slugSeparator.ReplaceAllString(strings.Join(argv, "-"), "-")
	if len(out) > slugBudget {
		out = out[:slugBudget]
	}
	out = strings.Trim(out, "-")
	if out == "" {
		return "gate"
	}
	return out
}

// slugSeparator matches what a log filename must not carry. The dash it is
// replaced with is the only punctuation a slug keeps.
var slugSeparator = regexp.MustCompile("[^a-zA-Z0-9]+")

// slugBudget bounds the name so the sequence number CreateTemp appends stays
// visible, and so a directory of logs lists in one column.
const slugBudget = 48

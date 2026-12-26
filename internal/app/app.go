// Package app is gate's command surface, kept out of main so tests can call
// Run directly with buffers instead of building and exec'ing a binary.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// defaultTail is how many trailing lines a failure quotes. Enough to carry a
// test runner's summary and the assertion above it, short enough that reading
// it is not the thing this tool exists to avoid.
const defaultTail = 40

// defaultTimeout bounds a gate with too few recorded runs to derive its own.
// A timeout reports 124 and says "killed", never "failed"; --timeout raises it
// for a whole run, and a gate that is genuinely slower says so itself with
// `timeout` in .gate.toml.
const defaultTimeout = time.Minute

// defaultBudget and e2eBudget are the fleet's local gate budgets: a run
// without browser e2e finishes in 30s warm, and one with it in under two
// minutes. Past them gate warns and still passes; CI runs everything anyway.
const (
	defaultBudget = 30 * time.Second
	e2eBudget     = 2 * time.Minute
)

var reservedWords = []struct {
	name                                  string
	peelJSON, refuseRun, flagOnly, inHelp bool
}{
	{name: "run", peelJSON: true, inHelp: true},
	{name: "quick", peelJSON: true, inHelp: true},
	{name: "doctor", peelJSON: true, inHelp: true},
	{name: "fix", peelJSON: true, inHelp: true},
	{name: "record", peelJSON: true, inHelp: true},
	{name: "limits", peelJSON: true, inHelp: true},
	{name: "completion", refuseRun: true, inHelp: true},
	{name: "man", refuseRun: true, inHelp: true},
	{name: "isolate-env", refuseRun: true},
	{name: "actions-allowed"},
	{name: "list", flagOnly: true},
	{name: "help", flagOnly: true},
	{name: "version", flagOnly: true},
}

func reservedWord(name string) (peelJSON, refuseRun, flagOnly bool) {
	for _, word := range reservedWords {
		if word.name == name {
			return word.peelJSON, word.refuseRun, word.flagOnly
		}
	}
	return false, false, false
}

func peelsJSON(name string) bool {
	peel, _, _ := reservedWord(name)
	return peel
}

var gateHelp = func() string {
	var names []string
	for _, word := range reservedWords {
		if word.inHelp {
			names = append(names, word.name)
		}
	}
	help := strings.Replace(gateHelpText, "{roles}", strings.Join(detect.Roles(), ", "), 1)
	help = strings.Replace(help, "{quick}", quickRoleWords(defaultQuickGates), 1)
	return strings.Replace(help, "{reserved}", strings.Join(names[:len(names)-1], ", ")+" or\n"+names[len(names)-1], 1)
}()

const gateHelpText = `usage: gate [-C <path>] [flags] [<command> [args...]]
       gate [-C <path>] [flags] run <name>...
       gate [-C <path>] [flags] quick [--all]
       gate [-C <path>] [--json] doctor
       gate [-C <path>] [--json] fix [--dry-run]
       gate [-C <path>] [--json] record [GATE...]
       gate [-C <path>] [--json] limits

gate runs a project's gates, keeps their complete output in a log, and prints
one line. The command's exit status is the verdict, passed through unchanged --
unlike a pipe through tail, which replaces it with its own. Exit 77 (automake
SKIP) is the exception: that gate is recorded skipped, the pass is partial, and
the run still exits 0, so a later bare gate does not reuse it as a full pass.

With no command, gate detects the project's gates and runs them, except
browser e2e suites, which are opt-in: --e2e adds them, and 'gate run <name>'
runs one by name.

Commands:
  <command>     run that command as a gate
  run NAME...   run the named gates: {roles}, and any others .gate.toml declares
  quick         {quick}, files changed vs HEAD
                (--all for the whole project; skips test, build, knip, vuln, e2e)
  doctor        report what is cheap to fix here (read-only)
  fix           apply doctor findings that name a closed mechanical remedy
  record        print the last result record, and whether it is still true
  limits        print the memory cap, cgroup ceilings and scope a run would take

Global flags (before everything else):
  -C <path>     run as if gate had been started in <path>

Flags:
  --serial      run every gate in order and stop at the first failure
                (gates run concurrently unless this, or .gate.toml, says not to)
  --fail-fast   interrupt every still-running gate when one fails
                (default off; allow-failure does not trigger it;
                .gate.toml: fail-fast = true; this flag wins)
  -j, --jobs N  run at most N gates at once (GATE_JOBS; default: no cap, or
                nproc/2 when 1-minute loadavg exceeds nproc; N>=1;
                .gate.toml: jobs = N; this flag wins)
  --skip NAME   leave the named gate out of a bare run (repeatable); the pass
                is partial, and an unknown name exits 129
  --failed      re-run only the gates that failed, timed out, errored, were cancelled or interrupted, or
                were not found last time
                (reads this root's result record; a stale record runs what it recorded as
                failed; missing, or no failed gate: exit 129)
  --e2e         also run the e2e gates a default run skips
  --fuzz        also run the fuzz gate a local run skips (GATE_FUZZ=1; a pre-push hook
                and CI always run it)
  --force       run even when a fresh result record would skip; each gate
                gets GATE_FORCE=1 so one with its own skip runs too
  --list        print the gates that would run, and run nothing
                (e2e gates are shown, marked skipped unless --e2e; a gate
                repeating another's work is merged, dropped or split, noted)
  --json        the same listing as JSON, for a program to read
                (with doctor, fix, record, or limits, that report as JSON)
  --ndjson      stream one JSON line per gate as it finishes, and run them
  --stream      print each gate's output live, prefixed [name] (default in CI:
                CI set and not false/0, or GITHUB_ACTIONS=true); logs unchanged
  --no-stream   never stream, even in CI (streaming is off under --json/--ndjson)
  --profile     after the run, print wall time, summed gate time, and slowest gates
  --budget D    warn when a passing run takes longer than D (default 30s, 0
                disables; 2m when e2e gates run; .gate.toml: budget = "15s")
  --force-cache re-run turbo, go test, and make targets rather than serve them
                from their own cache (also sets TURBO_FORCE=1, GOFLAGS=-count=1,
                MAKEFLAGS=-B, including inside a shell-string run gate)
  --trust       run a bare or role gate in a repo that has no .gate.toml and
                whose origin is not a trusted org (installs run dependency
                scripts); orgs: trusted-orgs in ~/.config/gate/config.toml
  --no-load-wait  run gates without first waiting (up to 2m, then running
                anyway) while the 1-minute loadavg exceeds 3x the CPU count,
                then one "waited for load" line (also GATE_NO_LOAD_WAIT=1;
                max-load / max-load-wait in ~/.config/gate/config.toml, or
                GATE_MAX_LOAD / GATE_MAX_LOAD_WAIT, change the two)
  --no-lock     do not wait for another bare or role gate in this repository
                (any worktree) to finish first (also GATE_NO_LOCK=1)
  --isolate     give every gate a throwaway HOME, no global git config, and no
                XDG directories, as CI has; on by itself inside a pre-push hook
                (also .gate.toml: isolate = false for one gate)
  --no-isolate  never isolate, even inside a pre-push hook
  --timeout D   kill a gate that runs longer than D (default 1m, 0 disables;
                .gate.toml can set it per gate, and this beats that)
  --mem SIZE    cap the whole run at SIZE (default 24G, swap 0, 0 disables;
                .gate.toml: [limits] memory = "16G"; unused where
                systemd-run --user is not available)
  --tail N      trailing lines to quote on failure (default 40)
  --log PATH    write this one file instead of the default location
                (refused when several gates run; set TMPDIR for those)
  --result FILE write one JSON object about this invocation to FILE, on every
                exit path: code, root, head, tree, error, each gate's status
                (docs/USAGE.md)
  -q, --quiet   print nothing when the gates pass
  --version     print the version, the built-in defaults and any flags given, then exit
  -h, --help    show this help and exit

On GitHub Actions (GITHUB_ACTIONS=true), a gate that does not pass also
prints one ::error workflow command from its name, status, code and log
path. Off under --json and --ndjson.

The first non-flag argument begins the command, and everything after it --
including its own flags -- belongs to the command. 'gate test' runs the
program, not the gate; 'gate run test' runs the gate. Use -- when the
command's first token would otherwise look like a flag to gate, or when you
mean a program named {reserved}: 'gate -- run x' runs a program called run.

Run 'gate doctor --help' for what doctor checks, 'gate fix --help' for apply,
'gate quick --help' for the fast post-edit run.
Full reference: docs/USAGE.md
`

const runHelp = `usage: gate [flags] run NAME...

Runs the named gates of this project (see gate --list). Flags go before run:
gate --serial run lint test. A program named run is gate -- run.
`

// doctorHelp must not outgrow the top-level help. A subcommand whose help
// outgrows the tool's own stops being read.
const doctorHelp = `usage: gate [-C <path>] [--json] doctor

Reports things about this project that are cheap to detect and worth fixing:
missing vulnerability gates, CI gaps, superseded tooling and stale action
pins.

Checks: no-ci, go-no-govulncheck, python-no-audit, rust-no-clippy, bun-no-audit,
go-test-no-race, ci-govulncheck-off, ci-python-audit-off, ci-clippy-off,
ci-bun-audit-off, ci-no-final-gate, corepack-with-setup-bun, npx-in-bun-workspace,
dependabot-npm-in-bun, actions-floating-ref, actions-stale-ref, superseded-tooling,
missing-gate-*, next-build-typecheck-race, result-not-fresh.

Read-only. It never edits the repository and never runs a gate, and it exits 0
whether or not it found anything -- advice that failed the build would stop
being advice.

Every finding carries what, why and fix. The why is the evidence behind it: a
check that cannot say why it fires is a preference.

Full reference: docs/USAGE.md
`

// declaresShellcheck reports whether the project itself declares a gate that
// runs shellcheck, under any name but the convention's own.
//
// Read from the command rather than the name, because the name is exactly
// what a project choosing its own spelling has already changed.
func declaresShellcheck(g gateSpec) bool {
	return g.role != "shell" && strings.Contains(g.display, "shellcheck")
}

// isConventionShellGate reports whether this is the inferred shell gate, as
// against one a project declared under that name itself.
func isConventionShellGate(g gateSpec) bool {
	return g.role == "shell" && strings.HasPrefix(g.source, "convention:")
}

// declaresCanonVerify reports whether the project itself declares a gate that
// runs `canon verify`, under any name but the convention's own. Same reason
// as declaresShellcheck: Rethunk-Tech/canon already runs it, and a second
// copy would be the same check twice.
func declaresCanonVerify(g gateSpec) bool {
	return g.role != "canon" && strings.Contains(gateCommand(g), "canon verify")
}

func isConventionCanonGate(g gateSpec) bool {
	return g.role == "canon" && strings.HasPrefix(g.source, "convention:")
}

// runState is what gate's own flags set and the rest of Run still reads.
type runState struct {
	wholeCI     string // root of the project whose whole CI the named command is
	opts        options
	timeout     time.Duration
	timeoutSet  bool
	budget      time.Duration
	budgetSet   bool
	jobsSet     bool
	failFastSet bool
	memSet      bool
	showVersion bool
	refuseFix   bool
	forceStream bool
	noStream    bool
	isolate     bool
	noIsolate   bool
	skip        []string // --skip NAME
	prePush     func() bool
	// What scopeFirst read, so a wrapped command does not read it again.
	wrapped    config.Config
	hasWrapped bool
	resultPath string // --result FILE
	dir        string // -C, for a relative --result
	// What detectGates read, before any role narrowed it: fullSet builds the
	// bare run's gates from it instead of detecting the project again.
	detected    detect.Project
	detectedCfg config.Config
	hasDetected bool
}

// durationFlag adapts a duration setter to flag.Func.
func durationFlag(set func(time.Duration)) func(string) error {
	return func(value string) error {
		d, err := config.ParseTimeout(value)
		if err != nil {
			return err
		}
		set(d)
		return nil
	}
}

func (st *runState) defineFlags(flags *flag.FlagSet) {
	opts := &st.opts
	flags.BoolVar(&opts.quiet, "q", false, "")
	flags.BoolVar(&opts.quiet, "quiet", false, "")
	flags.BoolVar(&opts.serial, "serial", false, "")
	flags.BoolVar(&opts.failFast, "fail-fast", false, "")
	flags.BoolVar(&opts.list, "list", false, "")
	flags.BoolVar(&opts.jsonList, "json", false, "")
	flags.BoolVar(&opts.ndjson, "ndjson", false, "")
	flags.BoolVar(&st.forceStream, "stream", false, "")
	flags.BoolVar(&st.noStream, "no-stream", false, "")
	flags.BoolVar(&opts.profile, "profile", false, "")
	flags.BoolVar(&opts.forceCache, "force-cache", false, "")
	flags.BoolVar(&opts.noLoadWait, "no-load-wait", false, "")
	flags.BoolVar(&opts.noLock, "no-lock", false, "")
	flags.BoolVar(&st.isolate, "isolate", false, "")
	flags.BoolVar(&st.noIsolate, "no-isolate", false, "")
	flags.BoolVar(&opts.failed, "failed", false, "")
	flags.BoolVar(&opts.e2e, "e2e", false, "")
	flags.BoolVar(&opts.fuzz, "fuzz", false, "")
	flags.BoolVar(&opts.force, "force", false, "")
	flags.BoolVar(&opts.trust, "trust", false, "")
	flags.BoolVar(&st.showVersion, "version", false, "")
	// Recognised so `gate --fix` is not "unrecognized". Refused later: a
	// global flag would look like a silent rewrite of doctor, which this
	// verb exists to keep from happening.
	flags.BoolVar(&st.refuseFix, "fix", false, "")
	flags.Func("skip", "", func(value string) error {
		if value == "" {
			return errors.New("wants a gate name")
		}
		st.skip = append(st.skip, value)
		return nil
	})
	flags.StringVar(&opts.logPath, "log", "", "")
	flags.StringVar(&st.resultPath, "result", "", "")
	// Func rather than IntVar and DurationVar, so a refusal names what the
	// flag takes. "invalid value for -timeout" is a worse message on the one
	// path a caller only reaches by getting something wrong.
	flags.Func("tail", "", func(value string) error {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("wants a non-negative number, got %q", value)
		}
		opts.tail = n
		return nil
	})
	flags.Func("timeout", "", durationFlag(func(d time.Duration) { st.timeout, st.timeoutSet = d, true }))
	flags.Func("budget", "", durationFlag(func(d time.Duration) { st.budget, st.budgetSet = d, true }))
	flags.Func("mem", "", func(value string) error {
		s, err := config.ParseMemory(value)
		if err != nil {
			return err
		}
		opts.memory, st.memSet, opts.memExplicit = s, true, true
		return nil
	})
	setJobs := func(value string) error {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return fmt.Errorf("wants an integer >= 1, got %q", value)
		}
		opts.jobs, st.jobsSet = n, true
		return nil
	}
	flags.Func("jobs", "", setJobs)
	flags.Func("j", "", setJobs)
}

// parseFlags returns the arguments left after gate's own flags. ok is false
// when the run is over, with code as its status.
func (st *runState) parseFlags(ctx context.Context, args []string, stdout, stderr io.Writer) (rest []string, code Code, ok bool) {
	flags := flag.NewFlagSet("gate", flag.ContinueOnError)
	var flagOut bytes.Buffer
	flags.SetOutput(&flagOut)
	// flag would print the usage itself, to the same writer as the error. Help
	// asked for is not a refusal and belongs on stdout, so both are printed
	// here instead.
	flags.Usage = func() {}
	st.defineFlags(flags)

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, gateHelp)
			return nil, Success, false
		}
		fmt.Fprintf(stderr, "gate: %s\n", flagRefusal(err, flags))
		fmt.Fprintln(stderr, "gate: run 'gate --help' for usage")
		return nil, InvalidUsage, false
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "fail-fast" {
			st.failFastSet = true
		}
	})
	// The hook is read only when neither flag spoke: a run that asked for a
	// shape gets it, and every other run stays as warm as the caller's shell.
	st.prePush = sync.OnceValue(func() bool { return inPrePushHook(ctx) })
	st.opts.isolate = resolveIsolate(st.isolate, st.noIsolate, st.prePush)
	return flags.Args(), Success, true
}

// finalizeFlags refuses contradictory flags and resolves the ones that depend
// on others. ok is false when the run is over.
func (st *runState) finalizeFlags(stderr io.Writer) (code Code, ok bool) {
	opts := &st.opts
	listing := opts.jsonList || opts.list
	// --json and --list run nothing, so asking for both leaves the consumer
	// an empty stream it cannot tell from a project with no gates.
	if opts.ndjson && listing {
		fmt.Fprintln(stderr, "gate: --ndjson reports a run; --json and --list run nothing")
		return InvalidUsage, false
	}
	if st.isolate && st.noIsolate {
		fmt.Fprintln(stderr, "gate: --isolate and --no-isolate contradict each other")
		return InvalidUsage, false
	}
	if st.forceStream && st.noStream {
		fmt.Fprintln(stderr, "gate: --stream and --no-stream contradict each other")
		return InvalidUsage, false
	}
	// A profile needs a run to measure. The listings run nothing, so there
	// is no wall time and no slowest gate to name.
	if opts.profile && listing {
		fmt.Fprintln(stderr, "gate: --profile reports a run; --json and --list run nothing")
		return InvalidUsage, false
	}
	// stdout carries the stream alone. A human ok line in the middle of it is
	// a parse error for the consumer that asked for the machine shape, and
	// failures still narrate on stderr either way.
	if opts.ndjson {
		opts.quiet = true
	}
	opts.stream = resolveStream(st.forceStream, st.noStream, opts.ndjson || opts.jsonList, opts.environ().Getenv)
	opts.actions = opts.environ().Getenv("GITHUB_ACTIONS") == "true"

	if st.refuseFix {
		fmt.Fprintln(stderr, "gate: --fix is not a flag; run `gate fix`")
		return InvalidUsage, false
	}
	if !st.jobsSet {
		if v := opts.environ().Getenv("GATE_JOBS"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				fmt.Fprintf(stderr, "gate: GATE_JOBS wants an integer >= 1, got %q\n", v)
				return InvalidUsage, false
			}
			opts.jobs, st.jobsSet = n, true
		}
	}
	if envOn(opts.environ().Getenv, "GATE_FUZZ") {
		opts.fuzz = true
	}
	return Success, true
}

// runVerb handles reservedWords; handled is false when args name no verb.
func (st *runState) runVerb(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) (code Code, handled bool) {
	opts := st.opts
	// --ndjson and --profile describe a run, and a verb is not one.
	refuse := func(ndjson []string, profile string) bool {
		if opts.ndjson {
			for _, line := range ndjson {
				fmt.Fprintln(stderr, "gate: "+line)
			}
			return true
		}
		if opts.profile {
			fmt.Fprintln(stderr, "gate: "+profile)
			return true
		}
		return false
	}
	refuseNotRun := func(verb string) bool {
		return refuse([]string{"--ndjson streams a run; " + verb + " is not a run"}, "--profile reports a run; "+verb+" is not a run")
	}
	word := args[0]
	_, refuseRun, flagOnly := reservedWord(word)
	if refuseRun && (word != "isolate-env" || len(args) == 1) && refuseNotRun(word) {
		return InvalidUsage, true
	}
	switch {
	case word == "completion":
		return runCompletion(args[1:], stdout, stderr), true
	case word == "man":
		return runMan(args[1:], stdout, stderr), true
	case word == "isolate-env" && len(args) == 1:
		return runIsolateEnv(st.opts.environ(), stdout, stderr), true
	case word == "actions-allowed":
		return runActionsAllowed(ctx, dir, args[1:], stdout, stderr), true
	case word == "doctor" && len(args) == 1:
		// --ndjson streams what a run did, and doctor runs nothing. --json
		// is served: findings are a list with a stable schema, and a sweep
		// that has to grep them out of prose is the failure the machine shape
		// exists to prevent.
		if refuse([]string{
			"--ndjson streams a run; doctor runs nothing",
			"run `gate --json doctor` for the report a program can read",
		}, "--profile reports a run; doctor runs nothing") {
			return InvalidUsage, true
		}
		return runDoctor(ctx, dir, opts.jsonList, opts.forceCache, stdout, stderr), true
	case word == "doctor" && len(args) == 2 && (args[1] == "-h" || args[1] == "--help"):
		// Only these two spellings are gate's; `gate doctor <anything else>`
		// still means the program named doctor, reachable as `gate -- doctor` too.
		fmt.Fprint(stdout, doctorHelp)
		return Success, true
	case word == "fix":
		// fix takes its own flags (`--dry-run`), so the word is claimed the way
		// `run` is: everything after it belongs to fix, and a program named fix
		// is `gate -- fix`.
		if refuse([]string{
			"--ndjson streams a run; fix is not a run",
			"run `gate --json fix` for the report a program can read",
		}, "--profile reports a run; fix is not a run") {
			return InvalidUsage, true
		}
		return runFix(ctx, dir, args[1:], opts.jsonList, stdout, stderr), true
	case word == "record", word == "limits":
		return st.reportVerb(ctx, dir, args, stdout, stderr)
	case word == "quick" && len(args) == 2 && (args[1] == "-h" || args[1] == "--help"):
		fmt.Fprint(stdout, quickHelp)
		return Success, true
	case (word == "doctor" || word == "isolate-env") && len(args) > 1:
		fmt.Fprintln(stderr, verbFlagRefusal(args[1], word))
		fmt.Fprintf(stderr, "gate: a program named %s is `gate -- %s`\n", word, word)
		return InvalidUsage, true
	case len(args) == 1 && flagOnly:
		fmt.Fprintf(stderr, "gate: %s is a flag: gate --%s\n", word, word)
		fmt.Fprintf(stderr, "gate: a program named %s is `gate -- %s`\n", word, word)
		return InvalidUsage, true
	}
	return Success, false
}

// reportVerb serves `record` and `limits`: both read a project and print a
// report, running nothing. They share the refusals a reporting verb earns --
// --ndjson and --profile describe a run -- and differ only in what they print.
func (st *runState) reportVerb(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) (Code, bool) {
	word := args[0]
	read := map[string][3]string{
		"record": {"record reads the last one", "for the record a program can read", recordHelp},
		"limits": {"limits runs nothing", "for the report a program can read", limitsHelp},
	}[word]
	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		fmt.Fprint(stdout, read[2])
		return Success, true
	}
	// Only these spellings are gate's; anything else after the word means the
	// program of that name, reachable as `gate -- limits` too.
	if len(args) > 1 && word == "limits" {
		fmt.Fprintln(stderr, verbFlagRefusal(args[1], word))
		fmt.Fprintf(stderr, "gate: a program named %s is `gate -- %s`\n", word, word)
		return InvalidUsage, true
	}
	switch {
	case st.opts.ndjson:
		fmt.Fprintln(stderr, "gate: --ndjson streams a run; "+read[0])
		fmt.Fprintln(stderr, "gate: run `gate --json "+word+"` "+read[1])
		return InvalidUsage, true
	case st.opts.profile:
		fmt.Fprintln(stderr, "gate: --profile reports a run; "+read[0])
		return InvalidUsage, true
	}
	if word == "limits" {
		return runLimits(ctx, st, dir, st.opts.jsonList, stdout, stderr), true
	}
	// A flag after the verb is the one mistake to name: it was meant to go
	// before it, and run as a gate name it would silently not count.
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") {
			fmt.Fprintln(stderr, verbFlagRefusal(a, word))
			return InvalidUsage, true
		}
	}
	return runRecord(ctx, st, dir, args[1:], st.opts.jsonList, stdout, stderr), true
}

// verbFlagRefusal is the first line said for `gate <verb> <arg>`. isolate-env
// has no help of its own, so moving -h before it would print the general one.
func verbFlagRefusal(arg, verb string) string {
	if verb == "isolate-env" && (arg == "-h" || arg == "--help") {
		return "gate: isolate-env takes no arguments: it prints the cache variables --isolate passes through, as JSON"
	}
	if strings.HasPrefix(arg, "-") && arg != "-C" {
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch {
		case name == "fix":
			return "gate: --fix is not a flag; run `gate fix`"
		case !definedFlag(name):
			return "gate: " + arg + " is not a flag gate defines; `gate --help` lists them"
		}
	}
	return "gate: flags go before the verb: gate " + verbFlagRemedy(arg, verb)
}

// definedFlag reports whether gate has a flag of that name; -h and --help are
// answered by the flag package itself.
func definedFlag(name string) bool {
	if name == "h" || name == "help" {
		return true
	}
	flags := flag.NewFlagSet("gate", flag.ContinueOnError)
	(&runState{}).defineFlags(flags)
	return flags.Lookup(name) != nil
}

// flagRefusal rewrites the flag package's error the way gate spells flags:
// two dashes for a long one, the value said once, a pointer to what was meant.
func flagRefusal(err error, flags *flag.FlagSet) string {
	dashed := func(name string) string {
		if len(name) == 1 {
			return "-" + name
		}
		return "--" + name
	}
	msg := err.Error()
	if name, ok := strings.CutPrefix(msg, "flag provided but not defined: -"); ok {
		switch name {
		case "C":
			return "-C goes before every other flag: gate -C <path> [flags] ..."
		case "dry-run":
			return "unknown flag --dry-run; --list prints what would run and runs nothing"
		case "only":
			return "unknown flag --only; `gate run NAME...` runs the named gates"
		}
		var names []string
		flags.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
		out := "unknown flag " + dashed(name)
		if near := nearest(name, names); near != "" {
			out += "; did you mean " + dashed(near) + "?"
		}
		return out
	}
	if rest, ok := strings.CutPrefix(msg, "invalid value "); ok {
		if _, after, ok := strings.Cut(rest, " for flag -"); ok {
			if name, why, ok := strings.Cut(after, ": "); ok {
				return dashed(name) + ": " + why
			}
		}
	}
	if name, ok := strings.CutPrefix(msg, "flag needs an argument: -"); ok {
		return dashed(name) + " needs a value"
	}
	return msg
}

// nearest is the candidate within edit distance 2 of name (case aside), or ""
// when none is.
func nearest(name string, candidates []string) string {
	best, bestD := "", 3
	for _, c := range candidates {
		if len(c) < 2 {
			continue
		}
		if d := editDistance(strings.ToLower(name), strings.ToLower(c)); d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// inHook is the memoised pre-push probe; a state that never parsed flags
// (doctor's) asks directly.
func (st *runState) inHook(ctx context.Context) bool {
	if st.prePush != nil {
		return st.prePush()
	}
	return inPrePushHook(ctx)
}

// writeVersionJSON is --version for a program: the build, and the defaults
// the text form's second line names.
func writeVersionJSON(stdout, stderr io.Writer, e env.Env, ldflags string, timeout, budget time.Duration, memory, waits string) Code {
	if !memoryOn(memory) {
		memory = "off"
	}
	doc := map[string]any{
		"schema":  1,
		"version": resolveVersion(ldflags),
		"go":      runtime.Version(),
		"os_arch": runtime.GOOS + "/" + runtime.GOARCH,
		"defaults": map[string]any{
			"timeout":   describeTimeout(timeout),
			"budget":    describeTimeout(budget),
			"memory":    memory,
			"waits":     waits,
			"logs":      logDir(e),
			"keep_days": int(pruneAge.Hours() / 24),
		},
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		fmt.Fprintf(stderr, "gate: cannot write the version: %v\n", err)
		return Fatal
	}
	return Success
}

// verbFlagRemedy is the command line that fixes `gate <verb> <arg>`: the
// typed flag moves before the verb, anything else is a path for -C.
func verbFlagRemedy(arg, verb string) string {
	if strings.HasPrefix(arg, "-") && arg != "-C" {
		return arg + " " + verb
	}
	return "-C <path> " + verb
}

// splitRun separates the gate names after `run` from a command to wrap.
//
// `run` is how a gate is named, and the only word gate claims that takes
// arguments: `gate test` is /usr/bin/test, `gate run test` is the gate.
// See AGENTS.md, The words gate claims.
func (st *runState) splitRun(args []string, explicit bool, stdout, stderr io.Writer) (command, roles []string, code Code, ok bool) {
	command = args
	if !explicit && len(command) > 0 && command[0] == "quick" {
		if !st.parseQuick(command[1:], stderr) {
			return nil, nil, InvalidUsage, false
		}
		return nil, defaultQuickGates, Success, true
	}
	if !explicit && len(command) > 0 && command[0] == "run" {
		roles, command = command[1:], nil
		if len(roles) == 0 {
			fmt.Fprintln(stderr, "gate: run wants at least one gate name, e.g. `gate run lint test`")
			fmt.Fprintln(stderr, "gate: run `gate --list` for what this project has, or bare `gate` to run all of it")
			return nil, nil, InvalidUsage, false
		}
		for _, r := range roles {
			switch {
			case r == "-h" || r == "--help":
				fmt.Fprint(stdout, runHelp)
				return nil, nil, Success, false
			case r == "--failed":
				fmt.Fprintln(stderr, "gate: run gate --failed (it selects the gates itself)")
				return nil, nil, InvalidUsage, false
			case strings.HasPrefix(r, "-"):
				fmt.Fprintf(stderr, "gate: flags go before run (gate %s run NAME)\n", r)
				return nil, nil, InvalidUsage, false
			}
		}
	}
	if len(command) > 0 && command[0] == "" {
		fmt.Fprintln(stderr, "gate: empty command; name a program, e.g. `gate go test ./...`")
		return nil, nil, InvalidUsage, false
	}
	if len(st.skip) > 0 && (len(roles) > 0 || len(command) > 0 || st.opts.failed) {
		fmt.Fprintln(stderr, "gate: --skip trims a bare run; `gate run` already names the gates it runs")
		return nil, nil, InvalidUsage, false
	}
	if st.opts.failed && len(roles) > 0 {
		fmt.Fprintln(stderr, "gate: --failed selects from the last run; `gate run` names gates itself")
		return nil, nil, InvalidUsage, false
	}
	if st.opts.failed && len(command) > 0 {
		fmt.Fprintln(stderr, "gate: --failed re-runs project gates; a named command is not a last run")
		return nil, nil, InvalidUsage, false
	}
	return command, roles, Success, true
}

// parseQuick reads quick's only argument, --all. ok is false after a refusal.
func (st *runState) parseQuick(args []string, stderr io.Writer) (ok bool) {
	for _, a := range args {
		if a == "--all" {
			st.opts.quickAll = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			fmt.Fprintln(stderr, verbFlagRefusal(a, "quick"))
			if !definedFlag(strings.TrimLeft(a, "-")) {
				fmt.Fprintln(stderr, "gate: did you mean --all?")
			}
		}
		fmt.Fprintln(stderr, "gate: quick takes no arguments besides --all; `gate run` names gates")
		fmt.Fprintln(stderr, "gate: a program named quick is `gate -- quick`")
		return false
	}
	st.opts.quick = true
	st.opts.serial = true
	return true
}

// printVersion answers --version, as JSON when --json came with it.
func (st *runState) printVersion(version string, stdout, stderr io.Writer) Code {
	user, _ := config.LoadUser(st.opts.environ())
	waits := describeWaits(st.opts, user)
	if st.opts.jsonList {
		return writeVersionJSON(stdout, stderr, st.opts.environ(), version, st.timeout, st.budget, st.opts.memory, waits)
	}
	writeVersion(stdout, st.opts.environ(), version, st.timeout, st.budget, st.opts.memory, waits)
	return Success
}

// Run parses gate's own arguments and runs the gates that follow them.
func Run(ctx context.Context, version string, args []string, stdout, stderr io.Writer) Code {
	st := &runState{opts: options{env: env.From(ctx), tail: defaultTail, memory: defaultMemory, outcome: &runOutcome{}}, timeout: defaultTimeout, budget: defaultBudget}
	// stderr is copied so --result can carry the message of a run that
	// stopped before any gate; the copy changes nothing the caller sees.
	var captured bytes.Buffer
	code := st.run(ctx, version, args, stdout, io.MultiWriter(stderr, &captured))
	// The signal that reached gate (the context's cause), not the one gate
	// sent the child: the latter would name gate's own mechanism.
	if sig, ok := errors.AsType[SignalCause](context.Cause(ctx)); ok {
		code = Signaled(int(sig))
	}
	st.writeResult(ctx, code, captured.String(), stderr)
	return code
}

func (st *runState) run(ctx context.Context, version string, args []string, stdout, stderr io.Writer) Code {
	dir, args, ok := parseChdir(args, startDirOf(ctx), stderr)
	if !ok {
		return InvalidUsage
	}
	st.dir = dir
	argv := args
	if !enterable(dir, stderr) {
		return Fatal
	}

	args, code, ok := st.parseFlags(ctx, args, stdout, stderr)
	if !ok {
		return code
	}
	opts := &st.opts

	// Everything after a `--` is the caller's, including a word gate would
	// otherwise claim -- `gate -- run x` runs a program called run. flag
	// consumes the terminator without reporting it, so it is recovered from
	// where parsing stopped: the token before the first argument left over.
	// Scanning for it beforehand would mean knowing which flags take values,
	// which is the parser this replaced.
	explicit := len(args) < len(argv) && argv[len(argv)-len(args)-1] == "--"
	// --json is global, so `gate doctor --json` is the same listing as
	// `gate --json doctor`. Only the words gate claims are scanned: a
	// wrapped command keeps its own flags, and `gate -- doctor --json`
	// still runs a program called doctor.
	if !explicit && len(args) > 0 && peelsJSON(args[0]) {
		args = peelJSON(args, &opts.jsonList)
	}

	// Resolved after the flag loop rather than inside it, so
	// `gate --timeout 5m --version` reports 5m instead of the default it
	// would have printed had it exited on sight.
	if st.showVersion {
		return st.printVersion(version, stdout, stderr)
	}
	if code, ok := st.finalizeFlags(stderr); !ok {
		return code
	}
	if !explicit && len(args) > 0 {
		if code, handled := st.runVerb(ctx, dir, args, stdout, stderr); handled {
			return code
		}
	}

	command, roles, code, ok := st.splitRun(args, explicit, stdout, stderr)
	if !ok {
		return code
	}
	st.scopeFirst(ctx, dir)
	if len(command) > 0 {
		st.wholeCI = wholeCIRoot(ctx, dir, command)
		opts.gates = append(opts.gates, gateSpec{
			argv:    command,
			display: strings.Join(command, " "),
			dir:     dir,
		})
	}
	// With nothing named, gate reads the project instead. Detection never
	// runs anything, and what it chose is printable with --list, because a
	// detector you cannot inspect is one you end up fighting.
	var project detect.Project
	var configured config.Config
	detected := len(opts.gates) == 0 || len(roles) > 0
	if detected {
		project, configured, code, ok = st.detectGates(ctx, dir, roles, stderr)
		if !ok {
			return code
		}
	} else {
		// Only the lock scope applies to a named command; the listing of
		// config files and the gates stay those of a detected run.
		wrapped := st.wrappedConfig(dir)
		configured.LockScope = wrapped.LockScope
		st.applyLimits(wrapped)
	}

	st.prepareGates(ctx, &project, roles)
	if err := checkNeedsOrder(opts.gates, opts.serial); err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return InvalidUsage
	}

	st.listReuse(ctx, project, command, roles)
	if code, done := writeRequestedListing(ctx, stdout, stderr, project, configured, *opts); done {
		return code
	}
	if detected && !opts.trust && !trusted(ctx, project.Root, configured) {
		fmt.Fprintf(stderr, "gate: %s has no .gate.toml and an origin outside the trusted orgs; installs run its dependency scripts. Rerun with --trust to proceed\n", project.Root)
		return InvalidUsage
	}
	if code, ok := st.dropE2E(project, stderr); !ok {
		return code
	}

	// A wrapped command is a focused run and must not queue behind a full
	// gate; it takes the lock only where .gate.toml sets [lock] scope,
	// which is a project saying its runs share a resource.
	lock := (detected || configured.LockScope != "") && !st.opts.noLock && !envOn(st.opts.environ().Getenv, noLockEnv)
	release, code, done := st.lockAndSkip(ctx, dir, project, configured, lock, len(command) == 0 && len(roles) == 0, roles, stdout, stderr)
	if done {
		return code
	}
	defer release()

	if code, ok := st.announceAndCheckLog(dir, project, stderr); !ok {
		return code
	}

	// One temp directory per run, installs included, removed however the run
	// ends: a killed step cannot clean up, so where its children were pointed
	// is the only place their leftovers land.
	*opts = opts.withEnv(ctx)
	opts.tempDir = newRunTemp(opts.environ())
	defer func() { _ = removeAllWritable(opts.tempDir) }() // "" removes nothing
	if code := st.install(ctx, project, configured.InstallPre, stderr); code != Success {
		return code
	}
	st.setBudget(project, configured, roles)
	st.fullSet(ctx, len(roles) > 0)
	return runGates(ctx, *opts, stdout, stderr)
}

// scopeFirst re-execs a run under its memory scope. The size is final once
// the flags and the root's [limits] are read, which takes no detection, so the
// exec comes before detection, the lock, the installs and the temp dir: exec
// skips defers, so anything made first would be redone by the child and the
// parent's temp dir leaked. A listing runs nothing and opens no scope.
func (st *runState) scopeFirst(ctx context.Context, dir string) {
	if st.opts.list || st.opts.jsonList {
		return
	}
	limits := st.wrappedConfig(dir)
	size := st.opts.memory
	if limits.HasMemory && !st.memSet {
		size = limits.Memory
	}
	scopeRun(ctx, size, st.memSet || limits.HasMemory, st.opts.environ())
}

// listReuse tells a bare listing which stored pass a run would answer from.
func (st *runState) listReuse(ctx context.Context, project detect.Project, command, roles []string) {
	opts := &st.opts
	if (!opts.jsonList && !opts.list) || len(command) > 0 || len(roles) > 0 || opts.failed {
		return
	}
	// The gates a run would judge, as dropE2E leaves them after the listing.
	ropts := *opts
	ropts.gates = opts.judged()
	if r, why := findReuse(ctx, project.Root, ropts, false, io.Discard); why == "" {
		opts.reuse = &r
	}
	_, portable := gateFingerprints(ctx, ropts)
	opts.inertWhy = planInert(ctx, ropts, portable).verdicts()
}

// lockAndSkip takes the workspace lock when lock is set, then answers from
// the stored result when a bare run's tree is unchanged since the pass. done
// means the run ends with code and the lock is already released.
func (st *runState) lockAndSkip(ctx context.Context, dir string, project detect.Project, cfg config.Config, lock, bare bool, roles []string, stdout, stderr io.Writer) (release func(), code Code, done bool) {
	lockDir := project.Root
	if lockDir == "" {
		lockDir = dir
	}
	release, ok := func() {}, true
	if lock {
		release, ok = acquireWorkspaceLock(ctx, lockDir, cfg.LockScope, stderr)
	}
	if !ok {
		return nil, Interrupted, true
	}
	if bare {
		st.opts.seen = &treeRead{}
	}
	if (bare && !st.opts.failed && skipUnchanged(ctx, project.Root, st.opts, stdout, stderr)) ||
		(len(roles) > 0 && st.skipNamed(ctx, dir, project.Root, roles, stdout)) {
		release()
		return nil, Success, true
	}
	return release, Success, false
}

// prepareGates settles each gate's timeout and cache behaviour, and finds the
// CI gaps the gates leave.
func (st *runState) prepareGates(ctx context.Context, project *detect.Project, roles []string) {
	opts := &st.opts
	if opts.root == "" {
		opts.root = project.Root
	}
	// The flag is the most local statement of intent, so it beats a gate's own
	// key; a gate that names none takes the default.
	opts.timeoutSet = st.timeoutSet
	for i := range opts.gates {
		if st.timeoutSet || !opts.gates[i].hasTimeout {
			opts.gates[i].timeout = st.timeout
		}
	}
	if !st.timeoutSet && st.timeout == defaultTimeout && opts.root != "" {
		history := stored.LoadDurations(opts.environ(), opts.root)
		load, cpus := systemLoad()
		for i := range opts.gates {
			g := &opts.gates[i]
			if g.hasTimeout {
				continue
			}
			if d := deriveTimeout(history[g.durationKey()], load, cpus); d != defaultTimeout {
				g.timeout, g.derivedTimeout = d, true
			}
		}
	}

	// Applied before --list/--json so both answer the question they exist
	// to answer -- what will actually run -- rather than the command as
	// detection found it before forcing rewrote it.
	if opts.forceCache {
		for i := range opts.gates {
			applyForceCache(opts.environ(), &opts.gates[i])
		}
	}
	// A gate that skips itself on its own record (a browser stage keyed on what changed) reads this to run anyway.
	if opts.force {
		for i := range opts.gates {
			if opts.gates[i].env == nil {
				opts.gates[i].env = map[string]string{}
			}
			opts.gates[i].env[forceEnv] = "1"
			// Tools with their own result cache: turbo and Nx replay otherwise.
			opts.gates[i].env["TURBO_FORCE"] = "true"
			opts.gates[i].env["NX_SKIP_NX_CACHE"] = "true"
		}
	}

	if project.Root != "" && len(roles) == 0 && !opts.failed && len(opts.gates) > 0 {
		texts := make([]string, len(opts.gates))
		for i, g := range opts.gates {
			texts[i] = g.display + "\n" + detect.GateCommandText(project.Root, g.dir, g.argv, g.source)
		}
		project.Warnings = detect.CIGaps(ctx, project.Root, texts)
	}
}

// forceEnv tells a gate that skips itself on its own record to run anyway.
const forceEnv = "GATE_FORCE"

// announceAndCheckLog prints what the gates disagree about and refuses a
// single --log for several gates. ok is false when the run is over.
func (st *runState) announceAndCheckLog(dir string, project detect.Project, stderr io.Writer) (code Code, ok bool) {
	opts := &st.opts
	// Two manifests declaring the same role differently is reported, never
	// resolved quietly: choosing silently between two stated intents is the
	// one behaviour that would make this untrustworthy.
	writeShadowWarnings(stderr, opts.gates)
	for _, warning := range project.Warnings {
		fmt.Fprintf(stderr, "gate: warning: %s\n", warning)
	}
	if opts.logPath != "" && !filepath.IsAbs(opts.logPath) {
		opts.logPath = filepath.Join(dir, opts.logPath)
	}
	if len(opts.gates) > 1 && opts.logPath != "" {
		// One path cannot hold several gates' logs, and silently sharing it
		// would destroy the output of every gate but the last.
		fmt.Fprintln(stderr, "gate: --log names a single file; this run has several gates, so set TMPDIR to choose where their logs go")
		return InvalidUsage, false
	}
	return Success, true
}

// wholeCIRoot is the project root when command is its whole CI. Detection
// never sees .gate.toml gates, which a bare run would also run or override, so
// any of them makes the pass partial.
func wholeCIRoot(ctx context.Context, dir string, command []string) string {
	root, ok := detect.WholeCIRoot(ctx, dir, command)
	if !ok {
		return ""
	}
	if cfg, err := config.Load(env.From(ctx), root); err != nil || len(cfg.Gates) > 0 {
		return ""
	}
	return root
}

// wrappedConfig is the .gate.toml of the project root above dir, for a run
// that names its command and so never detects one. A missing or unreadable
// file leaves the defaults; a bad one is reported by the runs that detect.
func (st *runState) wrappedConfig(dir string) config.Config {
	if st.hasWrapped {
		return st.wrapped
	}
	st.hasWrapped = true
	root, err := detect.ProjectRoot(dir)
	if err != nil {
		return st.wrapped
	}
	if cfg, err := config.Load(st.opts.environ(), root); err == nil {
		st.wrapped = cfg
	}
	return st.wrapped
}

// setBudget records the project root and the wall-time budget for the run.
func (st *runState) setBudget(project detect.Project, configured config.Config, roles []string) {
	opts := &st.opts
	named := len(roles) > 0
	if opts.quick {
		roles = quickRoles(configured)
	}
	opts.root, opts.partial = project.Root, named || opts.failed || len(st.skip) > 0
	// A role left empty for want of a tool was never judged, so the pass is
	// not the project's whole gate passing.
	// A run that selects roles never judged the others, so it does not
	// report them missing.
	for _, sk := range project.Skipped {
		if (len(roles) == 0 || slices.Contains(roles, sk.Role)) && configured.Gates[sk.Role].Run == "" {
			opts.skippedTools = append(opts.skippedTools, sk.Role)
		}
	}
	if len(opts.skippedTools) > 0 {
		opts.partial = true
	}
	if !named {
		for _, name := range project.Unreached {
			if !slices.ContainsFunc(slices.Concat(opts.gates, opts.optIn), func(g gateSpec) bool { return strings.Contains(strings.Join(g.argv, " "), name) }) {
				opts.unreachedTests = append(opts.unreachedTests, name)
			}
		}
	}
	// A named command that is the project's whole CI is a full pass, so it
	// keeps the record a bare run does.
	if st.wholeCI != "" {
		opts.root, opts.partial = st.wholeCI, false
	}
	// A budget is the project's local gate, so a command the caller named
	// has none.
	if opts.root == "" {
		return
	}
	opts.budget = st.budget
	// 2m is the default when e2e actually runs, not a ceiling. --budget
	// and a file's budget are the same statement of intent they are
	// without e2e, including 0 to silence the warning.
	if !st.budgetSet && !configured.HasBudget && slices.ContainsFunc(opts.gates, func(g gateSpec) bool { return g.e2e }) {
		opts.budget = e2eBudget
	}
}

// writeRequestedListing answers --json and --list, which run nothing. done is
// false when neither was asked for.
func writeRequestedListing(ctx context.Context, stdout, stderr io.Writer, project detect.Project, configured config.Config, opts options) (code Code, done bool) {
	// JSON first: both flags name the same listing, and a consumer that asked
	// for the machine shape must not be handed the human one.
	if opts.jsonList {
		if err := writeListingJSON(ctx, stdout, project, configured.Files, opts); err != nil {
			fmt.Fprintf(stderr, "gate: cannot write the listing: %v\n", err)
			return Fatal, true
		}
		return Success, true
	}
	if opts.list {
		writeListing(stdout, project, configured.Files, opts)
		return Success, true
	}
	return Success, false
}

// fullSet reads what a bare run here would run into opts.fullRoles, so a
// named run's record can tell when it has become the whole pass.
func (st *runState) fullSet(ctx context.Context, named bool) {
	if !st.opts.partial || st.opts.root == "" || (!named && !st.opts.failed) || st.opts.quick || !st.hasDetected {
		return
	}
	full := *st
	full.opts.gates, full.opts.optIn, full.opts.failed = nil, nil, false
	cfg := st.detectedCfg
	project, _, ok := full.buildGates(ctx, st.detected, cfg, nil, io.Discard)
	if !ok {
		return
	}
	if _, ok := full.dropE2E(project, io.Discard); !ok {
		return
	}
	for i := range full.opts.gates {
		if st.timeoutSet || !full.opts.gates[i].hasTimeout {
			full.opts.gates[i].timeout = st.timeout
		}
	}
	st.opts.fullGates = full.opts.gates
	for _, g := range full.opts.gates {
		if g.role != "" {
			st.opts.fullRoles = append(st.opts.fullRoles, g.role)
		}
	}
	for _, sk := range project.Skipped {
		st.opts.fullHoles = st.opts.fullHoles || cfg.Gates[sk.Role].Run == ""
	}
}

// dropE2E removes the e2e gates a default run skips, and refuses a run left
// with no gate at all. ok is false when the run is over.
func (st *runState) dropE2E(project detect.Project, stderr io.Writer) (code Code, ok bool) {
	opts := &st.opts
	// Removed after the listings so the listings still name every e2e gate.
	var skipped []gateSpec
	if opts.skipE2E {
		skipped = slices.DeleteFunc(slices.Clone(opts.gates), func(g gateSpec) bool { return !g.e2e })
		opts.gates = slices.DeleteFunc(opts.gates, func(g gateSpec) bool { return g.e2e })
		opts.skippedE2E = len(skipped)
	}
	if opts.skipFuzz {
		for _, g := range opts.gates {
			if g.fuzz {
				skipped = append(skipped, g)
				opts.skippedFuzz++
			}
		}
		opts.gates = slices.DeleteFunc(opts.gates, func(g gateSpec) bool { return g.fuzz })
	}
	if opts.skipLocal {
		opts.skippedLocal = countGates(opts.gates, func(g gateSpec) bool { return g.localOnly })
		opts.gates = slices.DeleteFunc(opts.gates, func(g gateSpec) bool { return g.localOnly })
		if len(opts.gates) == 0 && opts.skippedLocal > 0 && len(skipped) == 0 {
			fmt.Fprintf(stderr, "gate: every gate in %s is ci = false, which a run in CI skips\n", project.Root)
			return InvalidUsage, false
		}
	}
	opts.optIn = skipped
	if len(opts.gates) == 0 && len(skipped) > 0 {
		why := "e2e or fuzz, which runs only on request"
		if opts.skippedLocal > 0 {
			why = "e2e, fuzz or ci = false, which a run in CI skips or runs only on request"
		}
		fmt.Fprintf(stderr, "gate: every gate in %s is %s\n", project.Root, why)
		fmt.Fprintln(stderr, "gate: run `gate --e2e` or `gate --fuzz`, or `gate run <name>` for one")
		return InvalidUsage, false
	}
	if len(opts.gates) == 0 {
		// Detection always resolves a root -- the working directory itself
		// when no manifest is found above it -- so there is no second
		// "nothing was given" case to report here.
		fmt.Fprintf(stderr, "gate: no gates detected in %s\n", project.Root)
		writeNotes(stderr, project)
		fmt.Fprintln(stderr, "gate: name a command to run one anyway, or --help for the flags")
		return InvalidUsage, false
	}
	return Success, true
}

// markFuzz flags the convention fuzz gate, and keeps its whole target list
// for the fingerprint where a config entry has not replaced its command.
func markFuzz(spec *gateSpec, g detect.Gate, full []string) {
	spec.fuzz = detect.IsFuzzGate(g)
	if spec.fuzz && slices.Equal(spec.argv, g.Argv) {
		spec.fingerprintArgv = full
	}
}

// detectGates reads the project and the configuration found from its root
// into st.opts.gates. ok is false when the run is over, with code as its status.
func (st *runState) detectGates(ctx context.Context, dir string, roles []string, stderr io.Writer) (project detect.Project, cfg config.Config, code Code, ok bool) {
	proj, err := detect.Detect(ctx, dir)
	if err != nil {
		fmt.Fprintf(stderr, "gate: cannot inspect this directory: %v\n", err)
		return project, cfg, Fatal, false
	}
	// A project gate that runs gate re-enters detection, finds the same
	// gates, and runs them again. gate's own test gate is `make test`,
	// which runs a suite that calls Run, so the loop is reachable here and
	// does not terminate. Only detection is refused: wrapping a command is
	// not recursion.
	if slices.Contains(activeRoots(st.opts.environ()), proj.Root) {
		fmt.Fprintf(stderr, "gate: refusing to detect gates in %s\n", proj.Root)
		fmt.Fprintln(stderr, "gate: a gate from that project is already running, so this would not terminate")
		if pid, log, ok := activeRun(st.opts.environ()); ok {
			fmt.Fprintf(stderr, "gate: running as pid %s, log %s\n", pid, log)
		}
		fmt.Fprintln(stderr, "gate: name the command instead, e.g. `gate go test ./...`, or pick one of these gates:")
		// Detection is refused for the run, not for this listing: it is what
		// `gate --list` would print, which that command cannot print from here.
		if cfg, err = config.Load(st.opts.environ(), proj.Root); err == nil {
			if project, _, ok = st.buildGates(ctx, proj, cfg, roles, io.Discard); ok {
				writeListing(stderr, project, cfg.Files, st.opts)
			}
		}
		return project, cfg, Fatal, false
	}

	// Configuration is found from the DETECTED root, which is what makes
	// `gate -C <elsewhere>` pick up that project's config for free.
	cfg, err = config.Load(st.opts.environ(), proj.Root)
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return project, cfg, InvalidUsage, false
	}
	if st.opts.quick {
		roles = quickRoles(cfg)
	}
	st.detected, st.detectedCfg, st.hasDetected = proj, cfg, true
	project, code, ok = st.buildGates(ctx, proj, cfg, roles, stderr)
	if ok && st.opts.quick {
		had := len(st.opts.gates)
		if had == 0 && !st.opts.list && !st.opts.jsonList {
			fmt.Fprintf(stderr, "gate: no %s gate here\n", quickRoleWords(quickRoles(cfg)))
			return project, cfg, Success, false
		}
		// The version probe runs the project's own golangci-lint, so it waits for
		// the trust the run itself requires and never serves a listing.
		probe := !st.opts.list && !st.opts.jsonList && (st.opts.trust || trusted(ctx, project.Root, cfg))
		st.opts.gates = applyQuick(ctx, st.opts.gates, cfg, project.Root, st.opts.quickAll, probe, stderr)
		if had > 0 && len(st.opts.gates) == 0 {
			fmt.Fprintln(stderr, "gate: nothing changed vs HEAD that a quick gate covers")
			return project, cfg, Success, false
		}
	}
	return project, cfg, code, ok
}

// selectedGates is the gates of g a run selecting include asked for: g itself,
// or for a CI-run package the role parts among them, each still running in the
// package's directory. The package gate is named for the directory, which no
// role matches.
func selectedGates(pkg detect.Gate, include []string) []detect.Gate {
	if len(include) == 0 || slices.Contains(include, pkg.Name) {
		return []detect.Gate{pkg}
	}
	var out []detect.Gate
	for _, part := range pkg.Parts {
		if slices.Contains(include, part.Name) {
			part.Dir, part.Source = pkg.Dir, pkg.Source
			out = append(out, part)
		}
	}
	return out
}

// addDetected turns one detected gate into a spec and schedules it; false
// means the error was printed.
func (st *runState) addDetected(g detect.Gate, cfg config.Config, root string, stderr io.Writer) bool {
	full := g.Argv
	g, err := rotateFuzz(g, cfg, root, st.opts.jobs, st.opts.environ())
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return false
	}
	spec, err := detectedSpec(g, cfg, root)
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return false
	}
	markFuzz(&spec, g, full)
	st.opts.gates = append(st.opts.gates, spec)
	return true
}

// buildGates turns a detected project and its configuration into the gate
// list, with every note, override and merge applied. It is what a run and
// doctor's warnings array share, so both answer "which gates does this
// project have" from one place.
func (st *runState) buildGates(ctx context.Context, proj detect.Project, cfg config.Config, roles []string, stderr io.Writer) (project detect.Project, code Code, ok bool) {
	opts := &st.opts
	project = proj
	if err := errors.Join(unknownNeeds(cfg, proj), unknownGateTables(cfg, proj)); err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return project, InvalidUsage, false
	}
	// A config `run` fills a role detection left empty for want of a
	// tool, so the note saying that role is skipped would contradict the
	// gate --list prints for it.
	project.Notes = slices.DeleteFunc(slices.Clone(proj.Notes), func(note string) bool {
		return slices.ContainsFunc(proj.Skipped, func(s detect.Skip) bool {
			return s.Note == note && cfg.Gates[s.Role].Run != ""
		})
	})
	// A nested package detect.exclude leaves out runs no gate at all, so a
	// role it could not fill was never this run's to judge: keeping the skip
	// would make an excluded directory's missing tool a partial pass.
	project.Skipped = slices.DeleteFunc(slices.Clone(proj.Skipped), func(s detect.Skip) bool {
		return s.Gate != "" && cfg.Excluded(s.Gate)
	})
	include := roles
	if len(roles) > 0 {
		include = expandNeeds(roles, cfg)
	}
	for _, g := range proj.Gates {
		g, note, left := leftOutNote(cfg, proj.Root, g)
		project.Notes = appendNote(project.Notes, note)
		if left {
			project.Installs = slices.DeleteFunc(slices.Clone(project.Installs), func(in detect.Install) bool { return in.Dir == g.Dir })
			continue
		}
		for _, g := range selectedGates(g, include) {
			if !st.addDetected(g, cfg, proj.Root, stderr) {
				return project, InvalidUsage, false
			}
		}
	}

	extra, err := configOnlyGates(cfg, opts.gates, include, proj.Root)
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return project, InvalidUsage, false
	}
	opts.gates = append(opts.gates, extra...)

	// The project's own declaration always wins. Everywhere else that is
	// decided by role name, which is enough while a project uses the
	// role's name -- but two repositories in this fleet declare their
	// shellcheck under a name of their own, and got the convention as
	// well: the same tool twice, running concurrently, disagreeing about
	// which scripts each covers.
	//
	// Silent, like every other convention that loses to a declaration
	// (docs/USAGE.md). `gate run shell` still reaches the convention gate:
	// a name asked for outright is not a tie to break.
	if len(roles) == 0 && slices.ContainsFunc(opts.gates, declaresShellcheck) {
		opts.gates = slices.DeleteFunc(opts.gates, isConventionShellGate)
	}
	// A project that calls its formatter fmt has declared one; the convention's
	// format would be the same check twice.
	if len(roles) == 0 && slices.ContainsFunc(opts.gates, func(g gateSpec) bool { return g.role == "fmt" }) {
		opts.gates = slices.DeleteFunc(opts.gates, func(g gateSpec) bool {
			return g.role == "format" && strings.HasPrefix(g.source, "convention:")
		})
	}
	if len(roles) == 0 && slices.ContainsFunc(opts.gates, declaresCanonVerify) {
		opts.gates = slices.DeleteFunc(opts.gates, isConventionCanonGate)
	}
	st.applyConfig(ctx, cfg, roles)

	// Never fall through to a program of that name. The caller is least
	// sure what this project has in exactly the case where the fallback
	// would fire, which is where running /usr/bin/test would be worst.
	//
	// Every name asked for has to resolve, not just one of them: running
	// the subset that happened to match would report a pass for gates that
	// never ran, which is the one answer this tool must never give.
	if !opts.quick && !refuseMissingRoles(stderr, roles, project, cfg, opts.gates) {
		return project, InvalidUsage, false
	}

	if len(st.skip) > 0 && !st.applySkip(&project, stderr) {
		return project, InvalidUsage, false
	}

	// After the names asked for are checked, so `gate run test test:unit`
	// finds both before they become one.
	var merged []string
	opts.gates, merged = dedupe(opts.gates, opts.serial, include)
	project.Notes = append(project.Notes, merged...)
	if len(roles) > 0 {
		opts.gates = orderGates(opts.gates, include)
		if pulled := pulledNeeds(opts.gates, roles); len(pulled) > 0 {
			fmt.Fprintf(stderr, "gate: also running %s\n", strings.Join(pulled, ", "))
		}
	}

	if opts.failed {
		if code := selectFailed(ctx, proj.Root, opts, stderr); code != Success {
			return project, code, false
		}
	}
	return project, Success, true
}

// applyConfig classifies the gates as e2e and takes the run-wide settings the
// file states that no flag overrode.
func (st *runState) applyConfig(ctx context.Context, cfg config.Config, roles []string) {
	opts := &st.opts
	// Only gates the project has are classified: a command the caller
	// named is run because it was asked for, whatever it is.
	for i := range opts.gates {
		g := &opts.gates[i]
		if c, ok := cfg.Gates[g.role]; ok && c.HasE2E {
			g.e2e = c.E2E
		} else {
			g.e2e = detect.IsE2E(g.dir, g.role, g.argv)
		}
		if c, ok := cfg.Gates[g.role]; ok && c.HasCI {
			g.localOnly = !c.CI
		}
		if !g.hasInert && !slices.Contains(conventionGates, g.role) {
			g.inert = cfg.Inert
		}
	}
	// A name asked for outright is run whatever it is. --failed is the
	// same: the last run already chose those gates, including e2e.
	opts.skipE2E = !opts.e2e && len(roles) == 0 && !opts.failed
	opts.skipLocal = len(roles) == 0 && !opts.failed && ciEnv(opts.environ().Getenv)
	// Fuzz is opt-in locally, but a pre-push hook and CI run it.
	opts.skipFuzz = !opts.fuzz && len(roles) == 0 && !opts.failed && !ciEnv(opts.environ().Getenv) && !st.inHook(ctx)
	if cfg.HasBudget && !st.budgetSet {
		st.budget = cfg.Budget
	}
	if cfg.HasJobs && !st.jobsSet {
		opts.jobs = cfg.Jobs
	} else if !st.jobsSet {
		opts.jobs = defaultJobs(loadForJobs)
	}
	if cfg.HasFailFast && !st.failFastSet {
		opts.failFast = cfg.FailFast
	}
	opts.goTestCache = cfg.GoTestCache
	st.applyLimits(cfg)
}

// applyLimits takes [limits] memory unless --mem was given, and the load
// wait's max-load and max-load-wait.
func (st *runState) applyLimits(cfg config.Config) {
	if cfg.HasMemory && !st.memSet {
		st.opts.memory = cfg.Memory
	}
	st.opts.memExplicit = st.memSet || cfg.HasMemory
	st.opts.maxLoad, st.opts.maxLoadWait = cfg.MaxLoad, cfg.MaxLoadWait
}

// refuseMissingRoles prints the refusal for a name asked for that resolved to
// no gate; ok is true when every name did.
func refuseMissingRoles(stderr io.Writer, roles []string, project detect.Project, cfg config.Config, gates []gateSpec) (ok bool) {
	missing := missingRoles(roles, gates)
	if len(missing) == 0 {
		return true
	}
	fmt.Fprintf(stderr, "gate: no %s gate detected in %s\n", strings.Join(missing, ", "), project.Root)
	fmt.Fprintln(stderr, roleHint(missing, roles, project, cfg))
	writeNotes(stderr, project)
	fmt.Fprintf(stderr, "gate: run `gate --list` for what is here, or `gate -- %s` for a program by that name\n", missing[0])
	return false
}

// roleHint says what the mistyped names probably meant: the closest gate name
// for the first miss, else every name here; a comma in an argument gets the
// separator named.
func roleHint(missing, asked []string, proj detect.Project, cfg config.Config) string {
	names := slices.Sorted(maps.Keys(cfg.Gates))
	for _, g := range proj.Gates {
		for _, n := range append([]string{g.Name}, partNames(g)...) {
			if n != "" && !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	hint := "gate: gates here: " + strings.Join(names, ", ")
	if near := nearest(missing[0], names); near != "" {
		hint = "gate: did you mean " + near + "?"
	}
	if slices.ContainsFunc(asked, func(a string) bool { return strings.Contains(a, ",") }) {
		hint += " (gate names are space-separated: gate run lint test)"
	}
	return hint
}

func partNames(g detect.Gate) []string {
	var out []string
	for _, p := range g.Parts {
		out = append(out, p.Name)
	}
	return out
}

// applySkip removes the --skip gates from a bare run. A name no gate has, or
// a kept gate that needs a skipped one, is refused: the run would otherwise
// pass without the work the caller thinks it covered.
func (st *runState) applySkip(project *detect.Project, stderr io.Writer) bool {
	opts := &st.opts
	var names []string
	for _, g := range opts.gates {
		if g.role != "" {
			names = append(names, g.role)
		}
	}
	for _, name := range st.skip {
		if !slices.Contains(names, name) {
			fmt.Fprintf(stderr, "gate: --skip %s: no %s gate here; gates: %s\n", name, name, strings.Join(names, ", "))
			return false
		}
	}
	for _, g := range opts.gates {
		if slices.Contains(st.skip, g.role) {
			continue
		}
		for _, n := range g.needs {
			if slices.Contains(st.skip, n) {
				fmt.Fprintf(stderr, "gate: %s needs %s, which --skip leaves out\n", g.role, n)
				return false
			}
		}
	}
	opts.skipped = slices.DeleteFunc(slices.Clone(opts.gates), func(g gateSpec) bool { return !slices.Contains(st.skip, g.role) })
	opts.gates = slices.DeleteFunc(opts.gates, func(g gateSpec) bool { return slices.Contains(st.skip, g.role) })
	project.Notes = append(project.Notes, "skipped by --skip: "+strings.Join(slices.Compact(slices.Sorted(slices.Values(st.skip))), ", ")+" (a partial pass)")
	return true
}

func missingRoles(roles []string, gates []gateSpec) []string {
	var missing []string
	for _, name := range roles {
		if !slices.ContainsFunc(gates, func(g gateSpec) bool { return g.role == name }) {
			missing = append(missing, name)
		}
	}
	return missing
}

// excludeFile names a config file in a note: the project file by its bare
// name, the user file by its path.
func excludeFile(path string) string {
	if filepath.Base(path) == config.ProjectFile {
		return config.ProjectFile
	}
	return path
}

// toolConventionGate names the convention gates that run one tool under the
// tool's own name rather than a role.
func toolConventionGate(name string) bool {
	return name == "canon" || name == "gitleaks" || name == "deptry"
}

func appendNote(notes []string, note string) []string {
	if note == "" || slices.Contains(notes, note) {
		return notes
	}
	return append(notes, note)
}

// leftOutNote says why a detected gate is not run, or runs only in part, and
// whether it is left out; the gate comes back without the parts a configured
// gate entering its directory already runs. The note is empty when there is
// nothing true to say: "CI runs X/" is claimed only for a directory a
// workflow names.
func leftOutNote(cfg config.Config, root string, g detect.Gate) (detect.Gate, string, bool) {
	// Directory-named gates and the tool-named convention gates: everything
	// else is a role, turned off by configuring it rather than by detect.exclude.
	if by := cfg.ExcludedBy(g.Name); by != "" && (g.Dir != "" || toolConventionGate(g.Name)) {
		file := "detect.exclude in " + excludeFile(by)
		switch {
		case g.Dir == "":
			return g, g.Name + ", but " + file + " leaves it out", true
		case strings.HasPrefix(g.Source, "CI working-directory "):
			return g, "CI runs " + strings.TrimSuffix(g.Name, "-vuln") + "/, but " + file + " leaves it out", true
		case strings.HasPrefix(g.Source, "nested project "):
			return g, "nested project " + strings.TrimSuffix(g.Name, "-vuln") + "/, but " + file + " leaves it out", true
		}
		return g, "", true
	}
	by, text := configEnters(cfg, root, g)
	if by == "" {
		return g, "", false
	}
	kept, roles := detect.WithoutTools(g, text)
	switch {
	case len(kept.Parts) == len(g.Parts) && len(roles) > 0:
		return g, "", false
	case len(roles) > 0:
		return kept, g.Name + "/ is entered by " + by + ", which never runs " + strings.Join(roles, ", ") + "; those run as the " + g.Name + " gate", false
	}
	what := "nested project "
	if strings.HasPrefix(g.Source, "CI working-directory ") {
		what = "CI runs "
	}
	return g, what + g.Name + "/, and " + by + " already enters it; not gated twice", true
}

// detectedSpec builds the gate detection found, with the configuration's
// overrides applied.
func detectedSpec(g detect.Gate, cfg config.Config, root string) (gateSpec, error) {
	spec := gateSpec{
		argv:     g.Argv,
		display:  g.Display(),
		role:     g.Name,
		source:   g.Source,
		shadowed: g.Shadowed,
		serial:   g.Serial,
		needs:    slices.Clone(g.Needs),
		env:      maps.Clone(g.Env),
		// The project's own commands only work at its root, which
		// is not necessarily where the caller stood.
		dir:  root,
		root: root,
	}
	if g.Dir != "" {
		spec.dir, spec.hasDir = g.Dir, true
	}
	if g.Timeout > 0 {
		spec.timeout, spec.hasTimeout = g.Timeout, true
	}
	// Config overrides a detected gate; it never removes one, and the
	// detected source stays on the line so --list still says where
	// the gate came from as well as what changed it.
	c, ok := cfg.Gates[g.Name]
	if !ok {
		return spec, nil
	}
	if c.Run != "" {
		spec.argv, spec.display = shellArgv(c.Run), c.Run
		// A configured command is written from the root, like
		// every other one in the file; only `dir` moves it.
		spec.dir, spec.hasDir = root, false
		// A config `run` is a third declaration, and the most
		// local one, so it settles a disagreement between the
		// other two rather than muting the report of it. The
		// resolution is visible in --list as this gate's source.
		spec.shadowed = nil
	}
	// Only where the file actually said so: an absent key must
	// not silently undo an order detection found for a reason.
	if c.HasSerial {
		spec.serial = c.Serial
	}
	if c.Needs != nil {
		spec.needs = slices.Clone(c.Needs)
	}
	// Same rule for the same reason: an absent key inherits, and
	// a deliberate 0 disables the limit for this gate only.
	if c.HasTimeout {
		spec.timeout, spec.hasTimeout = c.Timeout, true
	}
	// The rest of the per-gate surface follows the same rule --
	// set only where the file said so, so one gate's settings
	// never leak onto another.
	if c.HasEnv {
		if spec.env == nil {
			spec.env = map[string]string{}
		}
		maps.Copy(spec.env, c.Env)
	}
	if err := applyDirAndAllow(&spec, g.Name, c, root); err != nil {
		return spec, err
	}
	spec.source = g.Source + ", overridden by " + c.Source
	return spec, nil
}

// applyDirAndAllow sets the keys both kinds of configured gate share.
func applyDirAndAllow(spec *gateSpec, name string, c config.Gate, root string) error {
	if c.HasDir {
		resolved, err := resolveGateDir(c.Dir, root)
		if err != nil {
			return fmt.Errorf("gates.%s.dir %q: %w", name, c.Dir, err)
		}
		spec.dir, spec.hasDir = resolved, true
	}
	if c.HasAllowFailure {
		spec.allowFailure = c.AllowFailure
	}
	if c.HasInert {
		spec.inert, spec.hasInert = c.Inert, true
	}
	if c.HasIsolate {
		spec.isolate, spec.hasIsolate = c.Isolate, true
	}
	if c.Requires != "" {
		spec.requires = c.Requires
	}
	return nil
}

// expandNeeds returns the named gates plus every gate they need, transitively,
// in dependency order: a need before the gates that wait on it, original
// relative order otherwise.
func expandNeeds(named []string, cfg config.Config) (order []string) {
	if len(named) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(named)+len(cfg.Gates))
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		for _, n := range cfg.Gates[name].Needs {
			visit(n)
		}
		order = append(order, name)
	}
	for _, name := range named {
		visit(name)
	}
	return order
}

// orderGates sorts gates to match names, which is the dependency order
// expandNeeds produced. Names that did not become a gate are skipped.
func orderGates(gates []gateSpec, names []string) []gateSpec {
	rank := make(map[string]int, len(names))
	for i, name := range names {
		rank[name] = i
	}
	out := slices.Clone(gates)
	slices.SortStableFunc(out, func(a, b gateSpec) int {
		return rank[a.role] - rank[b.role]
	})
	return out
}

// pulledNeeds names the gates a subset run added because a named gate needs
// them, in the order they will run.
func pulledNeeds(gates []gateSpec, named []string) []string {
	asked := make(map[string]bool, len(named))
	for _, name := range named {
		asked[name] = true
	}
	var extra []string
	for _, g := range gates {
		if g.role != "" && !asked[g.role] {
			extra = append(extra, g.role)
		}
	}
	return extra
}

// unknownNeeds refuses a needs entry that names no gate this project has,
// configured or detected: a misspelt name would otherwise let the gate run
// unordered, which is the failure needs exists to prevent.
func unknownNeeds(cfg config.Config, proj detect.Project) error {
	var bad []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		for _, need := range cfg.Gates[name].Needs {
			_, configured := cfg.Gates[need]
			if !configured && !slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool { return g.Name == need }) {
				bad = append(bad, fmt.Sprintf("gates.%s.needs names %q, which is no gate here", name, need))
			}
		}
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "\n"))
	}
	return nil
}

// unknownGateTables refuses a gates.<name> table in the project's .gate.toml
// that has no run and names no role or detected gate: it would otherwise
// configure nothing and say nothing. User-level config spans projects, so it
// may name gates this one lacks.
func unknownGateTables(cfg config.Config, proj detect.Project) error {
	var bad []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		c := cfg.Gates[name]
		if c.Run != "" || filepath.Base(c.Source) != config.ProjectFile || detect.IsRole(name) ||
			slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool { return g.Name == name }) {
			continue
		}
		bad = append(bad, fmt.Sprintf("gates.%s has no run and names no gate here", name))
	}
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "\n"))
	}
	return nil
}

// configOnlyGates returns the gates configuration declares and detection
// could not infer -- an e2e suite, a migration check. Added in name order so a
// run is reproducible. These are selectable by name like any other gate, which
// is the whole point of `gate run`: a gate only config knows about was
// otherwise reachable only by running every gate in the project.
//
// The test is what detection actually produced, not whether the name
// is a role: detection emits names that are not roles, and adding a
// second gate for one of those would run it twice and make `gate run
// <name>` ambiguous. A name detection did produce was already
// overridden when it was built.
func configOnlyGates(cfg config.Config, detected []gateSpec, roles []string, root string) ([]gateSpec, error) {
	var extra []gateSpec
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		c := cfg.Gates[name]
		if c.Run == "" || slices.ContainsFunc(detected, func(g gateSpec) bool { return g.role == name }) {
			continue
		}
		if len(roles) > 0 && !slices.Contains(roles, name) {
			continue
		}
		spec := gateSpec{
			argv:       shellArgv(c.Run),
			display:    c.Run,
			serial:     c.Serial,
			needs:      slices.Clone(c.Needs),
			timeout:    c.Timeout,
			hasTimeout: c.HasTimeout,
			env:        maps.Clone(c.Env),
			role:       name,
			source:     c.Source + " gates." + name,
			dir:        root,
			root:       root,
		}
		if err := applyDirAndAllow(&spec, name, c, root); err != nil {
			return nil, err
		}
		extra = append(extra, spec)
	}
	return extra, nil
}

// noInstallEnv skips the frozen install for a run: for a caller that made one
// pass in a session already install the workspace, and does not want every
// later pass paying for the same sync. gate never sets it for its own children.
const noInstallEnv = "GATE_NO_INSTALL"

// install is frozenInstall for this run. An install may write to the tree, so
// one that ran drops what the skip check read of it.
func (st *runState) install(ctx context.Context, project detect.Project, pre string, stderr io.Writer) Code {
	if pre != "" {
		project.Installs = append([]detect.Install{{Dir: project.Root, Argv: []string{"sh", "-c", pre}}}, project.Installs...)
	}
	if len(project.Installs) > 0 && !installsOff(ctx) {
		st.opts.seen = nil
	}
	return frozenInstall(ctx, project, st.timeout, st.opts.tail, st.opts.tempDir, stderr)
}

func installsOff(ctx context.Context) bool {
	return envOn(env.From(ctx).Getenv, noInstallEnv)
}

// frozenInstall runs the project's installs once each, before any gate,
// and fails the run when one fails: a lockfile out of step with its
// manifest is a failure CI reports too, and gates run over a stale
// node_modules or .venv pass code CI rejects. Output is quoted only on
// failure, on stderr, so stdout stays the gates' own (NDJSON included).
//
// GATE_NO_INSTALL=1 skips it, saying so once on stderr, so a caller can run
// the first pass of a session and skip the rest.
//
// An install is a gate in every way that matters here: it gets its own
// process group so a stop reaches the postinstall scripts the package manager
// started, and it is bounded by the run's timeout, because a stalled
// `bun install` otherwise hangs gate with no log and no limit.
func frozenInstall(ctx context.Context, project detect.Project, timeout time.Duration, tail int, tempDir string, stderr io.Writer) Code {
	if len(project.Installs) == 0 {
		return Success
	}
	if installsOff(ctx) {
		fmt.Fprintf(stderr, "gate: installs skipped (%s)\n", noInstallEnv)
		return Success
	}
	for _, install := range project.Installs {
		display := strings.Join(install.Argv, " ")
		fmt.Fprintf(stderr, "gate: install: %s (in %s)\n", display, install.Dir)
		runCtx := ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			runCtx, cancel = withLimit(ctx, timeout)
			defer cancel()
		}
		code, stopped := runInstall(runCtx, install, project.Root, tail, tempDir, stderr)
		switch {
		case code == Success:
			continue
		case stopped && errors.Is(runCtx.Err(), context.DeadlineExceeded):
			fmt.Fprintf(stderr, "gate: FAIL install: %s (killed on timeout after %s); no gate was run\n", display, timeout)
			fmt.Fprintln(stderr, "gate: raise it with --timeout 5m, or --timeout 0 to run with no limit")
			return TimedOut
		}
		fmt.Fprintf(stderr, "gate: FAIL install: %s (exit %d); no gate was run\n", display, code)
		return code
	}
	return Success
}

// runInstall runs one install, quoting its output on stderr only where it
// failed, and returns its status and whether a stop signal ended it.
func runInstall(ctx context.Context, install detect.Install, root string, tail int, tempDir string, stderr io.Writer) (code Code, stopped bool) {
	cmd := env.From(ctx).Command(ctx, install.Argv[0], install.Argv[1:]...)
	finishStop := armStop(ctx, cmd)
	cmd.Dir = install.Dir
	// An install has no log to name; its directory keeps the entry its own.
	runEntry, runPairs := activeRunEnv("(install in " + install.Dir + ")")
	cmd.Env = append(pinTempDir(env.From(ctx), tempDir, markRoot(env.From(ctx), root)), runPairs...)
	tracker := newLineTracker(tail)
	cmd.Stdout = tracker
	cmd.Stderr = tracker
	err := cmd.Start()
	var childStart uint64
	if err == nil {
		childStart = processStart(cmd.Process.Pid)
		err = cmd.Wait()
	}
	stopped = finishStop() || (err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()))
	killOrphans(runEntry, childStart)
	// exec returns ErrWaitDelay only for a command that exited 0 while a
	// process it started still held the output.
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return Success, stopped
	}
	writeFailureRegion(stderr, tracker)
	return resolveCode(err), stopped
}

// configEnters names the first configured gate that already works in a detected
// CI package's directory, by a `run` that changes into it or a `dir` set to
// it, with the commands of every such gate, or returns "". The package gate
// beside it would run the same build in the same directory at the same time.
// A configured gate of the package's own
// name overrides it instead, so it is not counted here.
func configEnters(cfg config.Config, root string, g detect.Gate) (by, text string) {
	if g.Dir == "" || cfg.Gates[g.Name].Run != "" {
		return "", ""
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		c := cfg.Gates[name]
		if name == g.Name || c.Run == "" {
			continue
		}
		dir := c.Dir
		if c.HasDir && !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		if detect.Enters(c.Run, g.Name) || (c.HasDir && filepath.Clean(dir) == g.Dir) {
			if by == "" {
				by = c.Source + " gates." + name
			}
			text += "\n" + c.Run
		}
	}
	return by, text
}

// peelJSON lifts --json from after a reserved word so `gate doctor --json`
// is the same document as `gate --json doctor`. A wrapped command keeps its
// own flags: this runs only when the first leftover word is one gate claims.
func peelJSON(args []string, jsonList *bool) []string {
	out := []string{args[0]}
	for _, a := range args[1:] {
		switch a {
		case "--json", "-json":
			*jsonList = true
		default:
			out = append(out, a)
		}
	}
	return out
}

// resolveGateDir turns a gate's configured directory into the absolute path
// that gate will run in. Relative paths resolve against the project root --
// the same base a detected gate runs at -- so the file says where the gate
// belongs rather than where the caller happened to stand.
//
// A missing or non-directory value refuses the run: falling back to the
// project root would run the gate somewhere its author did not choose, and
// say nothing about it.
func resolveGateDir(value, root string) (string, error) {
	if !filepath.IsAbs(value) {
		value = filepath.Join(root, value)
	}
	info, err := os.Stat(value)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory")
	}
	return value, nil
}

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
)

// jsonSchema is the --json document envelope for listing, doctor, and fix.
// Bumped when a reader must distinguish shapes. --ndjson lines are the same
// objects a result record stores per gate, so they stay unversioned here.
const jsonSchema = 1

// listing is the machine-readable form of what writeListing prints. It exists
// because a consumer that has to column-parse the text layout is broken by any
// cosmetic change to it, and the text is written for a person.
//
// A field the text form omits is absent here rather than present and empty:
// the two listings state the same facts, and `"root": ""` would be a claim
// about a project that a wrapped command does not have. Collections are the
// exception -- they are always present, so "none" never has to be told apart
// from "not reported".
type listing struct {
	Schema    int          `json:"schema"`
	Root      string       `json:"root,omitempty"`
	Workspace string       `json:"workspace,omitempty"`
	Gates     []listedGate `json:"gates"`
	Config    []string     `json:"config"`

	// Notes is the record of what detection deliberately did not turn into a
	// gate. A machine consumer needs it for the same reason a person does:
	// silence there reads as "nothing to say" rather than "a decision was
	// made".
	Notes []string `json:"notes"`

	// Warnings are tools CI runs that no gate does.
	Warnings []string `json:"warnings"`

	// Reuse is present only when a bare run would answer from a stored pass
	// instead of running: Head is the commit it stands for, From the root
	// whose pass it is.
	Reuse *listedReuse `json:"reuse,omitempty"`

	// Memory is the cap a run would sit under, in bytes, with what is
	// already used under it and the headroom left. Absent when no cap
	// would apply.
	Memory *listedMemory `json:"memory,omitempty"`
}

type listedMemory struct {
	Cap      uint64 `json:"cap"`
	Used     uint64 `json:"used"`
	Headroom uint64 `json:"headroom"`
}

type listedReuse struct {
	Head string `json:"head"`
	From string `json:"from"`
}

// listedGate is one gate as it will actually run.
type listedGate struct {
	// Name is the role, absent for a command the caller named.
	Name string `json:"name,omitempty"`

	// Argv is the RESOLVED command -- node_modules/.bin/tsc rather than tsc
	// -- which is what execution uses and what a consumer has to reproduce.
	Argv []string `json:"argv"`

	// Display is the string written for a person: the command, or the gate's
	// own summary where the command is too long to read on one line. Argv is
	// always the whole of what runs, so a consumer reproducing the gate uses
	// that and never this.
	Display string `json:"display"`

	// Source is why this gate is here, surviving the config merge. A command
	// the caller named came from nowhere but the command line, so it has
	// none.
	Source string `json:"source,omitempty"`

	// Shadows lists competing declarations this gate outranks.
	Shadows []string `json:"shadows"`

	// Dir is where this gate runs when configuration moved it off the
	// default. Absent where the gate runs at the project root like every
	// other detected gate, so a listing without it reads as it always did.
	Dir string `json:"dir,omitempty"`

	// Env names the gate's configured environment variables. Values are
	// omitted: a listing is often captured in CI logs, and the values can
	// be tokens. Absent where the gate inherits the process environment
	// unchanged.
	Env map[string]string `json:"env,omitempty"`

	// AllowFailure marks a gate whose failure does not fail the run.
	// Absent where a failure fails like any other, so the common case is
	// unchanged.
	AllowFailure bool `json:"allow_failure,omitempty"`

	// Timeout is this gate's own limit when configuration set one, spelled
	// the way --version spells it. Absent where the gate never set a key,
	// even if --timeout applied to the whole run.
	Timeout string `json:"timeout,omitempty"`

	// E2E marks a browser e2e suite. Skipped says this invocation would
	// not run it: a default run leaves e2e out unless --e2e or `run` asks.
	// Both are absent for every other gate.
	E2E     bool `json:"e2e,omitempty"`
	Fuzz    bool `json:"fuzz,omitempty"`
	Skipped bool `json:"skipped,omitempty"`
	// SkippedBy names the flag when --skip is why, absent for e2e and fuzz.
	SkippedBy string `json:"skipped_by,omitempty"`

	// Requires is the probe that must exit 0 for the gate to run; a gate
	// whose probe fails is skipped and leaves the pass partial.
	Requires string `json:"requires,omitempty"`

	// Inert is what a bare run here would do with this gate's stored pass of
	// an ancestor commit: "reuse since SHA", or why it would run. Present
	// only for a gate with inert globs.
	Inert string `json:"inert,omitempty"`

	// LocalOnly marks a gate configured ci = false, which a run in CI skips.
	LocalOnly bool `json:"local_only,omitempty"`

	// Group is the scheduling group. Gates sharing a group run one after
	// another; groups run concurrently.
	Group int `json:"group"`

	// Serial marks a gate the file asked to sequence with other serial
	// ones. Absent where the gate never set the key, including a run
	// under --serial: that flag is not spec.serial.
	Serial bool `json:"serial,omitempty"`

	// Needs lists the gates this one waits on, as configured.
	Needs []string `json:"needs,omitempty"`
}

// writeListingJSON prints the same facts writeListing does, in a shape a
// program can read. Output only: it never changes detection, scheduling or
// the exit status.
func writeListingJSON(ctx context.Context, w io.Writer, project detect.Project, files []string, opts options) error {
	out := listing{
		Schema:   jsonSchema,
		Root:     project.Root,
		Gates:    make([]listedGate, 0, len(opts.gates)),
		Config:   array(files),
		Notes:    array(project.Notes),
		Warnings: array(project.Warnings),
	}
	if opts.reuse != nil {
		out.Reuse = &listedReuse{Head: opts.reuse.rec.Head, From: opts.reuse.from}
	}
	if limit, used, ok := runMemory(ctx, opts.memory, opts.memExplicit, opts.environ()); ok {
		out.Memory = &listedMemory{Cap: limit, Used: used, Headroom: limit - min(used, limit)}
	}
	// Same rule the text listing follows: a workspace equal to the root is
	// the root said twice, and reporting it would invite a consumer to treat
	// every project as a workspace member.
	if project.Workspace != project.Root {
		out.Workspace = project.Workspace
	}
	for group, indexes := range schedule(opts.gates, opts.serial) {
		for _, i := range indexes {
			spec := opts.gates[i]
			out.Gates = append(out.Gates, listedGate{
				Name:         spec.role,
				Argv:         array(spec.argv),
				Display:      spec.display,
				Source:       spec.source,
				Shadows:      array(spec.shadowed),
				Dir:          spec.listDir(),
				Env:          listedEnv(spec.env),
				AllowFailure: spec.allowFailure,
				Timeout:      spec.listTimeout(),
				E2E:          spec.e2e,
				Fuzz:         spec.fuzz,
				Requires:     spec.requires,
				Inert:        listedInert(opts, spec),
				LocalOnly:    spec.localOnly,
				Skipped:      opts.leavesOut(spec),
				Group:        group,
				Serial:       spec.serial,
				Needs:        spec.needs,
			})
		}
	}
	// A gate --skip left out has no group: it is in no schedule.
	for _, spec := range opts.skipped {
		out.Gates = append(out.Gates, listedGate{
			Name: spec.role, Argv: array(spec.argv), Display: spec.display, Source: spec.source,
			Shadows: array(spec.shadowed), Skipped: true, SkippedBy: "--skip", Group: -1,
		})
	}
	return writeJSON(w, out)
}

// writeJSON prints v as the indented JSON every --json report uses.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// array keeps an empty list an empty list. A nil slice marshals to null, and
// no consumer should have to tell "no notes" from "notes absent".
func array(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// writeListing prints what gate would run and why, and runs nothing.
//
// This is the trust escape hatch for detection. A tool that picks commands on
// your behalf and cannot show its working is one you end up fighting, so every
// gate is printed with the manifest it came from, whatever it outranked, and
// how it will be scheduled.
func writeListing(w io.Writer, project detect.Project, files []string, opts options) {
	if project.Root != "" {
		fmt.Fprintf(w, "project  %s\n", project.Root)
		if project.Workspace != "" && project.Workspace != project.Root {
			fmt.Fprintf(w, "workspace %s\n", project.Workspace)
		}
	}

	if len(opts.gates) == 0 {
		fmt.Fprintln(w, "no gates detected")
		writeNotes(w, project)
		return
	}

	groups := schedule(opts.gates, opts.serial)
	fmt.Fprintf(w, "%d gate(s), %d group(s)", len(opts.gates), len(groups))
	switch {
	case opts.serial:
		fmt.Fprint(w, " -- serial: one after another, stopping at the first failure")
	case len(groups) == len(opts.gates):
		fmt.Fprint(w, " -- all concurrent")
	default:
		fmt.Fprint(w, " -- groups run concurrently, gates marked serial in order")
	}
	if n := skippedE2E(opts); n > 0 {
		fmt.Fprintf(w, "; %d e2e skipped by default (gate --e2e runs them)", n)
	}
	if n := skippedFuzz(opts); n > 0 {
		fmt.Fprint(w, "; fuzz skipped by default (gate --fuzz runs it)")
	}
	if n := countGates(opts.gates, func(g gateSpec) bool { return g.localOnly && opts.skipLocal }); n > 0 {
		fmt.Fprintf(w, "; %d skipped in CI (ci = false)", n)
	}
	fmt.Fprintln(w)
	if opts.reuse != nil {
		fmt.Fprintf(w, "a bare run would reuse the pass from %s\n", opts.reuse.from)
	}

	for _, group := range groups {
		for n, i := range group {
			lead := "  "
			if n > 0 {
				lead = "  then "
			}
			writeListedGate(w, lead, opts.gates[i], listedInert(opts, opts.gates[i]), opts.skipE2E, opts.skipFuzz)
		}
	}

	for _, spec := range opts.skipped {
		fmt.Fprintf(w, "  %-10s %s\n        skipped by --skip\n", spec.role, firstLine(spec.display))
	}

	for _, f := range files {
		fmt.Fprintf(w, "config %s\n", f)
	}
	writeNotes(w, project)
}

// writeListedGate prints one gate: a role with where it came from and every
// setting that differs from the default, or a bare command.
// listedInert is the reuse verdict a listing shows for spec, empty for a gate
// with no inert globs.
func listedInert(opts options, spec gateSpec) string {
	if len(spec.inert) == 0 {
		return ""
	}
	return opts.inertWhy[spec.role]
}

func writeListedGate(w io.Writer, lead string, spec gateSpec, inert string, skipE2E, skipFuzz bool) {
	if spec.role == "" {
		fmt.Fprintf(w, "%s%s\n", lead, firstLine(spec.display))
		return
	}
	fmt.Fprintf(w, "%s%-10s %s\n", lead, spec.role, firstLine(spec.display))
	fmt.Fprintf(w, "        from %s\n", spec.source)
	// A gate showing a summary still has to show its working
	// here: --list is the surface that answers "what exactly
	// runs", and a detector you cannot inspect is one you end up
	// fighting.
	//
	// Not for a shell gate, whose argv is the display with `sh -c`
	// in front of it. Printing that restates the line above with a
	// prefix, which is noise on every project that configures a
	// gate -- and noise is how a listing stops being read.
	argv := strings.Join(spec.argv, " ")
	if argv != spec.display && !slices.Equal(spec.argv, shellArgv(spec.display)) {
		fmt.Fprintf(w, "        runs %s\n", firstLine(argv))
	}
	for _, shadowed := range spec.shadowed {
		fmt.Fprintf(w, "        shadows %s\n", shadowed)
	}
	// Configuration beyond run, printed where it differs from
	// the default. A gate without any of these prints exactly
	// what it always did. serial is a flag with no value, like
	// allow-failure: grouping already shows order among more
	// than one, but a lone serial gate has no then line.
	if dir := spec.listDir(); dir != "" {
		fmt.Fprintf(w, "        dir %s\n", dir)
	}
	if len(spec.env) > 0 {
		fmt.Fprintf(w, "        env %s\n", formatEnv(spec.env))
	}
	if spec.allowFailure {
		fmt.Fprintf(w, "        allow-failure\n")
	}
	if spec.serial {
		fmt.Fprintf(w, "        serial\n")
	}
	if len(spec.needs) > 0 {
		fmt.Fprintf(w, "        needs %s\n", strings.Join(spec.needs, ", "))
	}
	if timeout := spec.listTimeout(); timeout != "" {
		fmt.Fprintf(w, "        timeout %s\n", timeout)
	}
	if spec.requires != "" {
		fmt.Fprintf(w, "        requires %s\n", firstLine(spec.requires))
	}
	if inert != "" {
		fmt.Fprintf(w, "        inert %s\n", inert)
	}
	switch {
	case spec.localOnly:
		fmt.Fprintf(w, "        ci = false, skipped in CI\n")
	case spec.e2e && skipE2E:
		fmt.Fprintf(w, "        e2e, skipped by default\n")
	case spec.e2e:
		fmt.Fprintf(w, "        e2e\n")
	case spec.fuzz && skipFuzz:
		fmt.Fprintf(w, "        fuzz, skipped by default\n")
	}
}

// firstLine is the text's first line, with how many more there are, so a
// multi-line run string keeps one row in the listing. --json keeps all of it.
func firstLine(text string) string {
	text = strings.TrimRight(text, "\n")
	first, rest, multi := strings.Cut(text, "\n")
	if !multi {
		return text
	}
	return first + " (+" + strconv.Itoa(strings.Count(rest, "\n")+1) + " lines)"
}

func countGates(gates []gateSpec, match func(gateSpec) bool) int {
	n := 0
	for _, g := range gates {
		if match(g) {
			n++
		}
	}
	return n
}

// skippedFuzz counts the fuzz gates this invocation leaves out.
func skippedFuzz(opts options) int {
	if !opts.skipFuzz {
		return 0
	}
	return countGates(opts.gates, func(g gateSpec) bool { return g.fuzz })
}

// skippedE2E counts the e2e gates this invocation leaves out.
func skippedE2E(opts options) int {
	if !opts.skipE2E {
		return 0
	}
	return countGates(opts.gates, func(g gateSpec) bool { return g.e2e })
}

// listDir reports a configured gate directory for the listing, and nothing
// for the default: every detected gate runs at the project root, and
// repeating that on each line is noise on the way to the lines that differ.
func (s gateSpec) listDir() string {
	if !s.hasDir {
		return ""
	}
	return s.dir
}

// listTimeout reports a configured per-gate limit, including a deliberate
// 0. The run default stays off this line: printing it would put timeout on
// every listing. A --timeout flag that beat the file still prints here,
// because the file set a key and the value is whatever will actually run.
func (s gateSpec) listTimeout() string {
	if !s.hasTimeout {
		return ""
	}
	return describeTimeout(s.timeout)
}

// formatEnv renders configured variable names in a stable order, so two runs
// print the same line. Map iteration is not ordered, which a listing must be.
// Values stay off the line: --list is copied into CI logs.
func formatEnv(env map[string]string) string {
	return strings.Join(slices.Sorted(maps.Keys(env)), " ")
}

// listedEnv is the JSON form of formatEnv: keys present, values empty.
func listedEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for k := range env {
		out[k] = ""
	}
	return out
}

// writeNotes prints what detection found but deliberately did not turn into a
// gate. Silence there would read as "nothing to say" rather than "a decision
// was made".
func writeNotes(w io.Writer, project detect.Project) {
	for _, note := range project.Notes {
		fmt.Fprintf(w, "note: %s\n", note)
	}
	for _, warning := range project.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
}

// writeShadowWarnings surfaces conflicting declarations at run time, so a
// disagreement is visible without having to ask for --list first.
func writeShadowWarnings(w io.Writer, gates []gateSpec) {
	conflicts := 0
	for _, g := range gates {
		for _, shadowed := range g.shadowed {
			conflicts++
			fmt.Fprintf(w, "gate: %s is declared twice -- running %s (%s), ignoring %s\n",
				g.role, g.display, g.source, shadowed)
		}
	}
	if conflicts == 0 {
		return
	}
	// Once per run, not once per conflict. This fires on every invocation
	// forever until someone acts, and a warning that cannot be finished is
	// how output starts being skipped -- so it has to say what finishing
	// looks like, without doubling its own volume to do it.
	fmt.Fprintln(w, "gate: remove one of the declarations, or set gates.<role>.run in .gate.toml to settle it")
}

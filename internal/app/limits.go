package app

import (
	"context"
	"fmt"
	"io"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// limitsHelp must not outgrow the top-level help. A subcommand whose help
// outgrows the tool's own stops being read.
const limitsHelp = `usage: gate [-C <path>] [--json] limits

Prints the limits a run in this checkout would sit under: the memory cap
user config and .gate.toml resolve to (with --mem beating both), the
enclosing cgroup's cpu and pids ceilings, whether gate will open a
systemd scope of its own, and the state directory it reads.

scope is create when a scope will be opened (so the run is capped at
memory_max), inherit when the enclosing cgroup's cap is the one that
applies, and none when nothing caps the run. memory_max is 0 when no
cap is in force.

Read-only: it runs nothing, opens nothing and writes nothing. It exists
so a caller that schedules work around gate can ask the same code the
run asks.

gate --json limits prints the same facts as one object.

Full reference: docs/USAGE.md
`

// limitsReport is the machine-readable form of what runLimits prints. Every
// field comes from the code a run uses to decide the same thing, so the report
// cannot drift from the run.
type limitsReport struct {
	Schema int `json:"schema"`

	// Root is the detected project the configuration was read from.
	Root string `json:"root,omitempty"`

	// MemoryMax is the cap actually in force, spelled as systemd wants it.
	// "0" is no cap: either none was configured, or the scope that would
	// have applied it cannot be created and nothing encloses the run.
	MemoryMax string `json:"memory_max"`
	// CPUQuota and TasksMax are the enclosing cgroup's tightest ceilings, in
	// systemd's spelling. Absent where the cgroup sets none.
	CPUQuota string `json:"cpu_quota,omitempty"`
	TasksMax string `json:"tasks_max,omitempty"`

	// Scope is "create" (gate opens a systemd scope), "inherit" (the
	// enclosing cgroup covers the run) or "none" (nothing caps it).
	Scope string `json:"scope"`
	// Reason says why, in the same voice a run's stderr note uses.
	Reason string `json:"reason"`

	// StateDir is where records, duration history and repository passes are
	// kept: $GATE_STATE_DIR when absolute, else $XDG_STATE_HOME, else
	// ~/.local/state.
	StateDir string `json:"state_dir"`
}

// limitsFor is the report for the checkout at root, with want as the resolved
// memory setting ("0" for none) and explicit whether a flag or a config file
// asked for it, which is what decides an upgrade of an enclosing cap.
func limitsFor(ctx context.Context, root, want string, explicit bool, e env.Env) (limitsReport, error) {
	scope, reason := limitsScope(ctx, want, explicit, e)
	p := probes(ctx)
	limit, capped := p.cgroupLimit()
	memMax := "0"
	switch {
	case scope == "create":
		memMax = want
	case capped && limit > 0:
		memMax = formatSize(limit)
	}
	cpu, pids := p.cgroupQuota()
	stateDir, err := stored.StateDir(env.From(ctx))
	if err != nil {
		return limitsReport{}, err
	}
	return limitsReport{
		Schema:    jsonSchema,
		Root:      root,
		MemoryMax: memMax,
		CPUQuota:  cpu,
		TasksMax:  pids,
		Scope:     scope,
		Reason:    reason,
		StateDir:  stateDir,
	}, nil
}

// limitsScope is the scope policy a run of size would take, with the reason.
// It answers the same question shouldScopeRun does, in the same order, so the
// two cannot disagree; the cases that stop a scope are named rather than left
// to silence.
func limitsScope(ctx context.Context, size string, explicit bool, e env.Env) (scope, reason string) {
	p := probes(ctx)
	limit, capped := p.cgroupLimit()
	if !memoryOn(size) {
		if capped && limit > 0 {
			return "inherit", "memory cap disabled; an enclosing " + formatSize(limit) + " cap still applies"
		}
		return "none", "memory cap disabled"
	}
	if !p.wrap {
		return "none", "a scope is disabled in this build"
	}
	if p.startedByUnit() {
		return "inherit", "started by a systemd unit, whose own limits apply"
	}
	if !p.systemdAvailable(e) {
		return "none", "systemd-run --user is unavailable, so no scope can be created"
	}
	if shouldScopeRun(ctx, size, explicit, e) {
		return "create", "a systemd scope caps this run at " + size
	}
	if limit == 0 {
		return "inherit", "no cgroup memory controller is visible"
	}
	if want, err := config.ParseSizeBytes(size); err == nil && want < limit {
		return "inherit", "already under another gate's " + formatSize(limit) + " cap; the default " + size + " adds no scope"
	}
	return "inherit", "an enclosing " + formatSize(limit) + " cap is lower than " + size
}

func writeLimitsJSON(w io.Writer, report limitsReport) error {
	return writeJSON(w, report)
}

func writeLimitsText(w io.Writer, report limitsReport) error {
	rows := [][2]string{
		{"schema", fmt.Sprint(report.Schema)},
		{"root", report.Root},
		{"memory", report.MemoryMax},
		{"cpu", report.CPUQuota},
		{"tasks", report.TasksMax},
		{"scope", report.Scope},
		{"reason", report.Reason},
		{"state", report.StateDir},
	}
	for _, row := range rows {
		if row[1] == "" {
			continue
		}
		if _, err := fmt.Fprintf(w, "%-9s%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return nil
}

// runLimits prints the limits a run here would sit under. Only the root and
// its [limits] name the cap (--mem, already in st, beats them), so nothing is
// detected.
func runLimits(ctx context.Context, st *runState, dir string, asJSON bool, stdout, stderr io.Writer) Code {
	root, err := detect.ProjectRoot(dir)
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return Fatal
	}
	cfg, err := config.Load(st.opts.environ(), root)
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return InvalidUsage
	}
	st.applyLimits(cfg)
	report, err := limitsFor(ctx, root, st.opts.memory, st.opts.memExplicit, st.opts.environ())
	if err != nil {
		fmt.Fprintf(stderr, "gate: cannot resolve the state directory: %v\n", err)
		return Fatal
	}
	write := writeLimitsText
	if asJSON {
		write = writeLimitsJSON
	}
	if err := write(stdout, report); err != nil {
		fmt.Fprintf(stderr, "gate: cannot write the report: %v\n", err)
		return Fatal
	}
	return Success
}

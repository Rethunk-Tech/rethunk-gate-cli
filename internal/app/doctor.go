package app

import (
	"context"
	"fmt"
	"io"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/doctor"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// doctorReport is the machine-readable form of what runDoctor prints. It
// exists for the same reason the gate listing's does: a fleet sweep otherwise
// has to grep findings out of a layout written for a person, and that layout
// is free to change.
type doctorReport struct {
	Schema   int               `json:"schema"`
	Findings []reportedFinding `json:"findings"`

	// Warnings are tools CI runs that no gate does: the same strings a
	// no-run `gate --json` listing reports. Always present, so none is
	// [] rather than null.
	Warnings []string `json:"warnings"`
}

// reportedFinding is one finding. Every field the text report shows, plus the
// absolute path -- the short Where is for reading, and a consumer acting on a
// finding has to resolve the file.
type reportedFinding struct {
	Check string `json:"check"`

	// Warn separates something that will bite from advice that merely
	// improves things. Always present: a consumer filtering on severity must
	// not have to read its absence as one of the two.
	Warn  bool   `json:"warn"`
	Where string `json:"where,omitempty"`
	Path  string `json:"path,omitempty"`
	What  string `json:"what"`
	Why   string `json:"why"`
	Fix   string `json:"fix"`
}

func toReported(f doctor.Finding) reportedFinding {
	return reportedFinding{
		Check: f.Check, Warn: f.Warn, Where: f.Where, Path: f.Path,
		What: f.What, Why: f.Why, Fix: f.Fix,
	}
}

// writeDoctorJSON prints the same facts runDoctor does, in a shape a program
// can read. Output only, and read-only like everything else doctor does.
func writeDoctorJSON(w io.Writer, findings []doctor.Finding, warnings []string) error {
	out := doctorReport{
		Schema:   jsonSchema,
		Findings: make([]reportedFinding, 0, len(findings)),
		Warnings: array(warnings),
	}
	for _, f := range findings {
		out.Findings = append(out.Findings, toReported(f))
	}
	return writeJSON(w, out)
}

// listingWarnings is the warnings array a no-run `gate --json` prints for a
// project and configuration the caller has already read. Those strings are
// decided after config and dedupe, which is the listing, so this builds the
// same gate list a listing does -- from the project in hand, never by
// re-entering Run, which would detect the project a second time and refuse
// outright inside a project gate.
func listingWarnings(ctx context.Context, proj detect.Project, cfg config.Config, forceCache bool) []string {
	st := runState{opts: options{tail: defaultTail, forceCache: forceCache}}
	if _, _, ok := st.buildGates(ctx, proj, cfg, nil, io.Discard); !ok {
		return nil
	}
	if proj.Root == "" || len(st.opts.gates) == 0 {
		return nil
	}
	texts := make([]string, len(st.opts.gates))
	for i, g := range st.opts.gates {
		texts[i] = g.display + "\n" + detect.GateCommandText(proj.Root, g.dir, g.argv, g.source)
	}
	return detect.CIGaps(ctx, proj.Root, texts)
}

// runDoctor prints what could be improved here and changes nothing.
//
// It exits 0 whether or not it found anything. Findings are advice, and an
// advisory command that failed the build would turn every suggestion into a
// blocker -- which is how advice stops being read.
func runDoctor(ctx context.Context, dir string, asJSON, forceCache bool, stdout, stderr io.Writer) Code {
	proj, err := detect.Detect(ctx, dir)
	if err != nil {
		fmt.Fprintf(stderr, "gate: cannot inspect this directory: %v\n", err)
		return InvalidUsage
	}
	cfg, err := config.Load(env.From(ctx), proj.Root)
	if err != nil {
		fmt.Fprintf(stderr, "gate: %v\n", err)
		return InvalidUsage
	}
	ctx = resolveKnownGood(ctx, dir)
	findings := doctor.RunProject(ctx, proj, cfg)

	if asJSON {
		warnings := listingWarnings(ctx, proj, cfg, forceCache)
		if err := writeDoctorJSON(stdout, findings, warnings); err != nil {
			fmt.Fprintf(stderr, "gate: cannot write the report: %v\n", err)
			return Fatal
		}
		return Success
	}

	if len(findings) == 0 {
		fmt.Fprintln(stdout, "gate doctor: nothing to suggest")
		return Success
	}

	fmt.Fprintf(stdout, "gate doctor: %d finding(s), most costly first\n", len(findings))
	for _, f := range findings {
		writeFinding(stdout, f)
	}
	return Success
}

func writeFinding(w io.Writer, f doctor.Finding) {
	where := f.Where
	if where != "" {
		where = "  " + where
	}
	severity := "advice"
	if f.Warn {
		severity = "warn"
	}
	fmt.Fprintf(w, "\n[%s] %s%s\n", severity, f.Check, where)
	fmt.Fprintf(w, "  what  %s\n", f.What)
	fmt.Fprintf(w, "  why   %s\n", f.Why)
	fmt.Fprintf(w, "  fix   %s\n", f.Fix)
}

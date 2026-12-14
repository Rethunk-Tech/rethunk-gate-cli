package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// result is one gate's outcome, written as a single JSON line the moment that
// gate finishes.
//
// A stream rather than one document at the end because that is the shape a
// concurrent run has: a ten-minute gate must not hold back the verdict on a
// two-second one, and a caller sweeping a fleet wants the failure named as it
// happens. The order is arrival order, which is the only order a stream can
// honestly claim -- the text report on stderr is still declaration order, and
// the two are deliberately allowed to disagree.
//
// The same rule the listing follows: a scalar with nothing to say is absent
// rather than empty, and argv is always present so a consumer can iterate
// without a nil check.
type result struct {
	// Name is the role, absent for a command the caller named.
	Name    string   `json:"name,omitempty"`
	Argv    []string `json:"argv"`
	Display string   `json:"display"`

	// Status is what happened: ok, fail, timeout, interrupted, cancelled,
	// not-found, error, or skipped. It is a word rather than a code because the codes
	// collide by design -- a command exiting 124 is not a timeout -- and a
	// consumer must never have to guess which of the two it is holding.
	Status string `json:"status"`

	// Code is what this gate contributes to gate's exit status, and Ms how
	// long it took. Pointers because 0 is a real value for both: a gate that
	// never ran has no verdict, and reporting it as `"code": 0` would claim
	// the pass this whole tool exists not to invent.
	Code *int   `json:"code,omitempty"`
	Ms   *int64 `json:"ms,omitempty"`

	// Log is where the complete output is. Absent for a gate that never got
	// one, which is the only case where there is nothing to read.
	Log string `json:"log,omitempty"`

	// Reason says why, for the outcomes where the status alone is not the
	// whole story: what a skipped gate was waiting on, what limit a timeout
	// passed.
	Reason string `json:"reason,omitempty"`

	// Allowed marks a failure the project excused: the gate did fail -- the
	// status word above still says so -- but the aggregate exit status
	// ignored it. Absent rather than false where nothing was excused, so a
	// line without it reads exactly as it always did.
	Allowed bool `json:"allowed,omitempty"`

	// Error is gate's own failure -- a log it could not finish -- reported
	// beside the command's verdict rather than in place of it.
	Error string `json:"error,omitempty"`

	// Cache is what this gate's own output said about being served from a
	// cache: "cached" for entirely, "N/M cached" for partly, absent where
	// nothing was detected -- which covers both a gate that ran fresh and
	// one whose output this build of gate does not recognise. It never
	// changes Status or Code; see cache.go for why the exit status is
	// always the verdict.
	Cache string `json:"cache,omitempty"`

	// Dir and Timeout are the listing's configured values, so a consumer
	// of the stream can reproduce where the gate ran and under which
	// limit. Absent where the listing would omit them; Timeout is "off"
	// for a deliberate 0, not omitted.
	Dir     string `json:"dir,omitempty"`
	Timeout string `json:"timeout,omitempty"`

	// RanAt is when the gate's command actually ran; a reused gate keeps the
	// time of the run it was copied from, so chained reuse never refreshes it.
	RanAt time.Time `json:"ran_at,omitzero"`
	// Reused marks a gate answered from an ancestor's stored pass.
	Reused bool `json:"reused,omitempty"`

	// Summary is the bounded output tail on a failed current-run stream line.
	Summary []string `json:"summary,omitempty"`
}

// resultStream writes one JSON line per gate. Gates finish concurrently, so
// the mutex is what stops two of them interleaving into a line nothing can
// parse.
type resultStream struct {
	mu   sync.Mutex
	enc  *json.Encoder
	errw io.Writer
}

// newResultStream returns a stream writing to w, or nil when the caller did
// not ask for one. A nil stream emits nothing, so the run path calls emit
// unconditionally instead of testing a flag at every site.
func newResultStream(w, errw io.Writer, wanted bool) *resultStream {
	if !wanted {
		return nil
	}
	return &resultStream{enc: json.NewEncoder(w), errw: errw}
}

// emit writes one gate's line. An encode error is reported on stderr under
// the same mutex so concurrent gates cannot interleave it into a parseable
// stream line; it never changes the command's verdict.
func (s *resultStream) emit(res gateResult) {
	if s == nil {
		return
	}
	rec := toResult(res)
	if rec.Status != "ok" && rec.Status != "skipped" && res.tracker != nil {
		rec.Summary = res.tracker.tail()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Encode ends every value with a newline, which is the whole of NDJSON.
	if err := s.enc.Encode(rec); err != nil {
		fmt.Fprintf(s.errw, "gate: writing --ndjson: %v\n", err)
	}
}

// toResult is one gate's outcome as a stream line or a record entry. The
// status and code come from the same gateResult.outcome the text report and
// the log trailer read, so none of them can tell a different story about one
// run.
func toResult(res gateResult) result {
	rec := result{
		Name:    res.spec.role,
		Argv:    array(res.spec.argv),
		Display: res.spec.display,
		Log:     res.logPath,
		Status:  "ok",
		RanAt:   res.ranAt,
		Reused:  res.reused,
	}
	code := int(Success)
	switch res.outcome() {
	case outcomeSkipped:
		rec.Status, rec.Reason = "skipped", res.skipReason
	case outcomeNoRun:
		rec.Status, code = "error", int(Fatal)
	case outcomeInterrupted:
		rec.Status, code = "interrupted", int(Interrupted)
		if res.cancelled {
			rec.Status = "cancelled"
		}
	case outcomeTimedOut:
		rec.Status, code = "timeout", int(TimedOut)
		rec.Reason = "exceeded " + res.spec.timeout.String()
	case outcomeNotFound:
		rec.Status, code = "not-found", int(NotFound)
	case outcomeRan:
		if code = int(res.code); res.code != Success {
			rec.Status = "fail"
		}
	}
	// The precedence gateResult.outcome documents: a log gate could not
	// finish fails a run that would have passed, and leaves a verdict the
	// command itself produced alone.
	if res.fatalErr != nil {
		rec.Error = res.fatalErr.Error()
		if code == int(Success) {
			code = int(Fatal)
			rec.Status = "error"
		}
	}
	if !res.skipped {
		ms := res.elapsed.Milliseconds()
		rec.Code, rec.Ms = &code, &ms
	}
	// The status word still names what happened to the gate -- fail stays
	// fail -- and this says the run ignored it. A consumer computing an
	// aggregate from the stream must read this the way report does, or it
	// will disagree with gate's own exit status about an allowed run.
	if res.excused() {
		rec.Allowed = true
	}
	rec.Cache = res.cache.label()
	rec.Dir = res.spec.listDir()
	rec.Timeout = res.spec.listTimeout()
	return rec
}

// failedStatus reports whether a status word means the gate was judged and did
// not pass. cancelled is not one: fail-fast stopped that gate before a verdict.
func failedStatus(status string) bool {
	switch status {
	case "fail", "timeout", "error", "not-found", "interrupted":
		return true
	}
	return false
}

// actionsError is the GitHub Actions workflow command for one gate that did
// not pass (failedStatus). It is built only from the same metadata toResult already
// holds -- name, status, code, log path -- never from the child's output.
// Off outside GitHub Actions and under the machine shapes, whose stdout is
// a document a workflow command would corrupt.
func actionsError(res gateResult, github, machine bool) string {
	if !github || machine {
		return ""
	}
	rec := toResult(res)
	if !failedStatus(rec.Status) {
		return ""
	}
	name := rec.Name
	if name == "" {
		name = rec.Display
	}
	code := 0
	if rec.Code != nil {
		code = *rec.Code
	}
	return fmt.Sprintf("::error title=%s::%s %d log: %s\n",
		actionsProperty("gate "+name), rec.Status, code, actionsData(rec.Log))
}

// stepSummary is the markdown GitHub Actions shows on the run page: one row
// per gate, then the slowest gates. It holds only metadata toResult already
// has, never the child's output.
func stepSummary(results []gateResult) string {
	var b strings.Builder
	b.WriteString("| gate | status | time | cache |\n| --- | --- | --- | --- |\n")
	cell := strings.NewReplacer("|", `\|`, "\n", " ").Replace
	for _, res := range results {
		rec := toResult(res)
		name := cmp.Or(rec.Name, rec.Display)
		elapsed := "-"
		if rec.Ms != nil {
			elapsed = (time.Duration(*rec.Ms) * time.Millisecond).String()
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", cell(name), rec.Status, elapsed, cell(rec.Cache))
	}
	if _, ran, slowest := profile(results); ran > 0 {
		fmt.Fprintf(&b, "\nSlowest: %s\n", slowest)
	}
	return b.String()
}

// writeStepSummary appends stepSummary to the file GITHUB_STEP_SUMMARY names.
// A write that fails is said on stderr and is never a verdict.
func writeStepSummary(e env.Env, results []gateResult, stderr io.Writer) {
	path := e.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" || len(results) == 0 {
		return
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = io.WriteString(f, "\n"+stepSummary(results))
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		fmt.Fprintf(stderr, "gate: cannot write the step summary: %v\n", err)
	}
}

// actionsData escapes a workflow command's message the way GitHub reads it.
func actionsData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// actionsProperty also escapes what ends a property value.
func actionsProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// runResultSchema is bumped on any change a --result reader must know about.
const runResultSchema = 1

// runOutcome is what one invocation did, gathered for --result. The stored
// record is not it: that is the last run's, and may belong to an older one.
type runOutcome struct {
	head, tree string
	results    []gateResult
	reused     *passReuse
}

// recordRun keeps the tree a run started on and its gates' results. Safe on
// nil so runGates calls it whether or not --result was asked for.
func (o *runOutcome) recordRun(tree stored.State, results []gateResult) {
	if o == nil {
		return
	}
	o.head, o.tree, o.results = tree.Head, tree.Tree, results
}

// markReused notes the stored pass this invocation answered from. Nil-safe.
func (o *runOutcome) markReused(r passReuse) {
	if o != nil {
		o.reused = &r
	}
}

// runResultGate is one gate in a --result file.
type runResultGate struct {
	Name   string `json:"name,omitempty"`
	Status string `json:"status"`
	Code   *int   `json:"code,omitempty"`
	Log    string `json:"log,omitempty"`
}

// runResult is the single JSON object --result writes for one invocation.
// Scalars with nothing to say are absent; gates is always a list.
type runResult struct {
	Schema int             `json:"schema"`
	Code   int             `json:"code"`
	Root   string          `json:"root,omitempty"`
	Head   string          `json:"head,omitempty"`
	Tree   string          `json:"tree,omitempty"`
	Error  string          `json:"error,omitempty"`
	Gates  []runResultGate `json:"gates"`
}

// runResultStatus maps a stream status word onto the four --result states a
// reader needs; a reused pass is marked by the caller.
func runResultStatus(status string) string {
	switch {
	case status == "ok":
		return "passed"
	case !failedStatus(status):
		return status
	}
	return "failed"
}

func runResultGates(rs []result, reused bool) []runResultGate {
	gates := make([]runResultGate, 0, len(rs))
	for _, r := range rs {
		status := runResultStatus(r.Status)
		if reused {
			status = "reused"
		}
		gates = append(gates, runResultGate{Name: r.Name, Status: status, Code: r.Code, Log: r.Log})
	}
	return gates
}

// stderrError is the message a run that stopped before any gate left on
// stderr, without the "gate: " prefix every line carries.
func stderrError(stderr string) string {
	var lines []string
	for line := range strings.SplitSeq(strings.TrimSpace(stderr), "\n") {
		if line = strings.TrimSpace(strings.TrimPrefix(line, "gate: ")); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "; ")
}

// writeResult writes the --result file for this invocation, whichever way it
// ended. A write failure is reported on stderr and never changes the status.
func (st *runState) writeResult(ctx context.Context, code Code, captured string, stderr io.Writer) {
	if st.resultPath == "" {
		return
	}
	out, root := st.opts.outcome, st.opts.root
	res := runResult{Schema: runResultSchema, Code: int(code), Gates: []runResultGate{}}
	if root != "" {
		res.Root = stored.Canonical(root)
	}
	switch {
	case out.reused != nil:
		res.Head, res.Tree = out.reused.rec.Head, out.reused.rec.Tree
		res.Gates = runResultGates(out.reused.rec.Gates, true)
	case out.results != nil:
		res.Head, res.Tree = out.head, out.tree
		rs := make([]result, len(out.results))
		for i, g := range out.results {
			rs[i] = toResult(g)
		}
		res.Gates = runResultGates(rs, false)
	default:
		if root != "" {
			if tree := readTreeWithID(ctx, root); tree.OK {
				res.Head, res.Tree = tree.Head, tree.Tree
			}
		}
		if code != Success {
			res.Error = stderrError(captured)
		}
	}
	data, err := json.Marshal(res)
	if err == nil {
		path := st.resultPath
		if !filepath.IsAbs(path) {
			path = filepath.Join(st.dir, path)
		}
		err = stored.WriteAtomic(path, ".result-", append(data, '\n'))
	}
	if err != nil {
		fmt.Fprintf(stderr, "gate: cannot write --result: %v\n", err)
	}
}

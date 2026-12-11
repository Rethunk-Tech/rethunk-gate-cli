// Package fix applies doctor findings whose Check names a closed mechanical
// remedy. Doctor stays read-only; a separate verb is what keeps advice from
// becoming a silent rewrite.
package fix

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/doctor"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/fsutil"
	"github.com/pelletier/go-toml/v2"
)

// Outcomes a program reads off gate --json fix. Applied and dry-run mean the
// applier proved a post-state; skipped means it refused to guess.
const (
	Applied = "applied"
	Skipped = "skipped"
	DryRun  = "dry-run"
)

// Result is one finding after an apply attempt.
type Result struct {
	Finding doctor.Finding
	Outcome string
	// Reason is why a finding was skipped, or what a dry-run would change.
	Reason string
}

// skipReasons are checks whose Fix is real advice and not a repo splice.
var skipReasons = map[string]string{
	"go-no-govulncheck":  "go install is machine-wide, not a repo edit",
	"python-no-audit":    "the remedy is not a one-line repo edit",
	"rust-no-clippy":     "the remedy is not a one-line repo edit",
	"no-ci":              "adding a workflow needs a template choice",
	"ci-no-final-gate":   "an aggregating job is a design, not a splice",
	"superseded-tooling": "Fix and Path do not uniquely name a file move",
	"result-not-fresh":   "running gate is not a repo edit",
	"go-test-no-race":    "Fix names a test target or a workflow step, not one splice",
}

// All applies each finding in order against the tree as it stands. A write
// error stops the rest; earlier writes stay, matching a human fixing one
// finding at a time.
func All(findings []doctor.Finding, dryRun bool) ([]Result, error) {
	out := make([]Result, 0, len(findings))
	for _, f := range findings {
		r, err := Apply(f, dryRun)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Apply tries one finding. It never invents a path the finding did not name
// (creating the .gate.toml that Fix already names is that file, not a guess).
func Apply(f doctor.Finding, dryRun bool) (Result, error) {
	if reason, ok := unappliable(f.Check); ok {
		return Result{Finding: f, Outcome: Skipped, Reason: reason}, nil
	}
	if f.Path == "" {
		return Result{Finding: f, Outcome: Skipped, Reason: "finding names no path"}, nil
	}
	switch f.Check {
	case "next-build-typecheck-race":
		return applySerialTOML(f, dryRun)
	case "bun-no-audit":
		return applyBunAudit(f, dryRun)
	case "ci-govulncheck-off":
		return applyWorkflow(f, dryRun, enableWorkflowInput(f.Path, "gh-actions/setup-go", "run-govulncheck"))
	case "ci-python-audit-off":
		return applyWorkflow(f, dryRun, enableWorkflowInput(f.Path, "gh-actions/setup-python", "run-audit"))
	case "ci-clippy-off":
		return applyWorkflow(f, dryRun, enableWorkflowInput(f.Path, "gh-actions/setup-rust", "run-clippy"))
	case "ci-bun-audit-off":
		return applyWorkflow(f, dryRun, enableWorkflowInput(f.Path, "gh-actions/setup-bun", "run-audit"))
	case "corepack-with-setup-bun":
		root := filepath.Dir(filepath.Dir(filepath.Dir(f.Path)))
		return applyWorkflow(f, dryRun, func(body string) (string, string) { return dropCorepack(body, root) })
	case "dependabot-npm-in-bun":
		return applyWorkflow(f, dryRun, dependabotToBun(filepath.Dir(filepath.Dir(f.Path))))
	case "npx-in-bun-workspace":
		return applyWorkflow(f, dryRun, replaceNpx(f.Path))
	case "actions-floating-ref", "actions-stale-ref":
		return applyWorkflow(f, dryRun, pinSharedAction(f))
	default:
		return Result{Finding: f, Outcome: Skipped, Reason: "no mechanical applier"}, nil
	}
}

func unappliable(check string) (string, bool) {
	if reason, ok := skipReasons[check]; ok {
		return reason, true
	}
	if strings.HasPrefix(check, "missing-gate-") {
		return "adding a script is ambiguous", true
	}
	return "", false
}

func skip(f doctor.Finding, reason string) Result {
	return Result{Finding: f, Outcome: Skipped, Reason: reason}
}

func done(f doctor.Finding, dryRun bool) Result {
	if dryRun {
		return Result{Finding: f, Outcome: DryRun, Reason: f.Fix}
	}
	return Result{Finding: f, Outcome: Applied}
}

func applyWorkflow(f doctor.Finding, dryRun bool, edit func(string) (string, string)) (Result, error) {
	return editFile(f, f.Path, dryRun, false, edit)
}

// editFile reads path, applies edit and writes the result unless dryRun. edit
// returns the new body, or a reason to skip. A missing file is an empty body
// when missingOK, else a skip.
func editFile(f doctor.Finding, path string, dryRun, missingOK bool, edit func(string) (string, string)) (Result, error) {
	var body string
	data, err := fsutil.ReadSmall(path)
	switch {
	case err == nil:
		body = string(data)
	case errors.Is(err, os.ErrNotExist) && missingOK:
	case errors.Is(err, os.ErrNotExist):
		return skip(f, "file named by the finding is missing"), nil
	default:
		return Result{}, fmt.Errorf("%s: %w", f.Check, err)
	}
	next, reason := edit(body)
	if reason != "" {
		return skip(f, reason), nil
	}
	if next == body {
		return skip(f, "already in the named post-state"), nil
	}
	if dryRun {
		return done(f, true), nil
	}
	if err := writeFile(path, next); err != nil {
		return Result{}, fmt.Errorf("%s: %w", f.Check, err)
	}
	return done(f, false), nil
}

// gateTOMLEdit guards a .gate.toml edit: a file that does not decode strictly
// is not a mechanical edit.
func gateTOMLEdit(edit func(string) (string, string)) func(string) (string, string) {
	return func(body string) (string, string) {
		if _, ok := decodeGateTOML(body); !ok {
			return "", "existing .gate.toml is not a mechanical edit"
		}
		return edit(body)
	}
}

// writeFile confines the write to the finding's own directory, so a crafted
// path cannot climb out of it.
func writeFile(path, body string) (err error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() {
		if cerr := root.Close(); err == nil {
			err = cerr
		}
	}()
	name := filepath.Base(path)
	mode := os.FileMode(0o644)
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("refusing to write through a symlink")
	default:
		mode = info.Mode().Perm()
	}
	// The body lands in a sibling file first, so a failed write (quota, ENOSPC)
	// never leaves the original truncated.
	tmp := fmt.Sprintf(".%s.gate-%d.tmp", name, os.Getpid())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Chmod(tmp, mode)
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// --- next-build-typecheck-race ---

func applySerialTOML(f doctor.Finding, dryRun bool) (Result, error) {
	path := filepath.Join(filepath.Dir(f.Path), config.ProjectFile)
	return editFile(f, path, dryRun, true, gateTOMLEdit(func(body string) (string, string) {
		next, ok := setSerial(body, []string{"build", "typecheck"})
		if !ok {
			return "", "could not set serial without guessing at TOML"
		}
		return next, ""
	}))
}

func decodeGateTOML(body string) (config.File, bool) {
	var f config.File
	dec := toml.NewDecoder(bytes.NewReader([]byte(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return config.File{}, false
	}
	return f, true
}

func setSerial(body string, names []string) (string, bool) {
	parsed, ok := decodeGateTOML(body)
	if body != "" && !ok {
		return "", false
	}
	out := body
	for _, name := range names {
		next, ok := ensureSerial(out, name, parsed)
		if !ok {
			return "", false
		}
		out = next
	}
	return out, true
}

func ensureSerial(body, name string, parsed config.File) (string, bool) {
	header := "[gates." + name + "]"
	lines := splitLines(body)
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == header {
			if start >= 0 {
				return "", false
			}
			start = i
		}
	}
	if start < 0 {
		g, has := parsed.Gates[name]
		if has && g.Serial != nil && *g.Serial {
			return body, true
		}
		if has {
			return "", false
		}
		return appendSection(body, header+"\nserial = true\n"), true
	}
	end := sectionEnd(lines, start)
	for i := start + 1; i < end; i++ {
		trimmed := strings.TrimSpace(lines[i])
		key, val, ok := cutAssign(trimmed)
		if !ok || key != "serial" {
			continue
		}
		if val == "true" {
			return body, true
		}
		if val != "false" {
			return "", false
		}
		indent := lines[i][:len(lines[i])-len(strings.TrimLeft(lines[i], " \t"))]
		lines[i] = indent + "serial = true"
		return strings.Join(lines, "\n"), true
	}
	insert := make([]string, 0, len(lines)+1)
	insert = append(insert, lines[:start+1]...)
	insert = append(insert, "serial = true")
	insert = append(insert, lines[start+1:]...)
	return strings.Join(insert, "\n"), true
}

func sectionEnd(lines []string, start int) int {
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			return i
		}
	}
	return len(lines)
}

func cutAssign(line string) (key, val string, ok bool) {
	key, val, ok = strings.Cut(line, "=")
	if !ok {
		return "", "", false
	}
	return strings.TrimSpace(key), strings.TrimSpace(val), true
}

func appendSection(body, section string) string {
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return section
	}
	return body + "\n\n" + section
}

func splitLines(body string) []string {
	if body == "" {
		return nil
	}
	return strings.Split(body, "\n")
}

// --- workflow edits ---

func replaceNpx(path string) func(string) (string, string) {
	return func(body string) (string, string) {
		if !detect.HasNpx(body) {
			return body, "named npx invocation not found"
		}
		if json.Valid([]byte(strings.TrimSpace(body))) {
			return replaceNpxInScripts(path, body)
		}
		return detect.ReplaceNpx(body), ""
	}
}

// replaceNpxInScripts splices script values only. Doctor flags npx inside
// scripts, and a whole-file ReplaceAll would rewrite a description that
// mentions the same words.
func replaceNpxInScripts(path, body string) (string, string) {
	pkg, ok := detect.ReadPackageJSON(path)
	if !ok {
		return body, "named npx invocation not found"
	}
	next := body
	changed := false
	for _, name := range slices.Sorted(maps.Keys(pkg.Scripts)) {
		script := pkg.Scripts[name]
		if !detect.HasNpx(script) {
			continue
		}
		replaced := detect.ReplaceNpx(script)
		from, to := strconv.Quote(script), strconv.Quote(replaced)
		if !strings.Contains(next, from) {
			return body, "named npx invocation not found"
		}
		next = strings.ReplaceAll(next, from, to)
		changed = true
	}
	if !changed {
		return body, "named npx invocation not found"
	}
	return next, ""
}

func enableWorkflowInput(path, action, input string) func(string) (string, string) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	return func(body string) (string, string) {
		lines := splitLines(body)
		var uses, withProject []int
		for _, i := range doctor.UsesLines(body, action) {
			uses = append(uses, i)
			if doctor.StepHasProject(lines, i, []string{root}, doctor.SetupMarkers(action)) {
				withProject = append(withProject, i)
			}
		}
		// A step where the action has no project would fail on the input, so it
		// is left alone. The finding's own project root can lie outside the
		// repository root, in which case no step proves a project and every
		// use stays a candidate.
		if len(withProject) > 0 {
			uses = withProject
		}
		if len(uses) == 0 {
			return body, action + " step not found"
		}
		changed := false
		for _, use := range slices.Backward(uses) {
			next, inserted, ok := addWorkflowInput(lines, use, input)
			if !ok {
				return body, action + " step is not a mechanical edit"
			}
			if inserted != nil {
				lines = next
				changed = true
			}
		}
		if !changed {
			return body, ""
		}
		return strings.Join(lines, "\n"), ""
	}
}

// withKey returns the line from its key on, and whether that key is `with:`
// at the step's key column; a step's first key may share the line with its dash.
func withKey(line string, keyColumn int) (string, bool) {
	rest := strings.TrimLeft(line, " ")
	if r, ok := strings.CutPrefix(rest, "- "); ok {
		rest = strings.TrimLeft(r, " ")
	}
	return rest, len(line)-len(rest) == keyColumn && strings.HasPrefix(rest, "with:")
}

func addWorkflowInput(lines []string, usesAt int, input string) ([]string, []string, bool) {
	uses := lines[usesAt]
	if strings.ContainsRune(uses, '\t') {
		return nil, nil, false
	}
	usesIndent := strings.Index(uses, "uses:")
	// A flow-mapping step (`- {uses: x}`) has no line to add a key under.
	if usesIndent < 0 || strings.ContainsAny(uses[:usesIndent], "{,") {
		return nil, nil, false
	}
	quoted := input + `: "true"`
	start, end, ok := doctor.YAMLStep(lines, usesAt)
	if !ok {
		return nil, nil, false
	}
	for j := start; j < end; j++ {
		rest, isWith := withKey(lines[j], usesIndent)
		if !isWith {
			continue
		}
		if strings.TrimSpace(rest) == "with:" {
			if stepHasInput(lines, j+1, usesIndent, input) {
				return lines, nil, true
			}
			if out, next, ok := flipInBlock(lines, j+1, end, usesIndent, input); ok {
				return out, []string{next}, true
			}
			// A key goes in at the column the existing children use, so a file
			// indented by four stays valid; no child to copy means a fresh
			// block, whose own indent is ours to choose.
			key := strings.Repeat(" ", childIndent(lines, j+1, end, usesIndent)) + quoted
			return slices.Insert(slices.Clone(lines), j+1, key), []string{key}, true
		}
		if next, changed, ok := spliceFlowWith(lines[j], input); ok {
			if !changed {
				return lines, nil, true
			}
			out := slices.Clone(lines)
			out[j] = next
			return out, []string{next}, true
		}
		return nil, nil, false
	}
	with := strings.Repeat(" ", usesIndent) + "with:"
	key := strings.Repeat(" ", usesIndent+2) + quoted
	return slices.Insert(slices.Clone(lines), usesAt+1, with, key), []string{with, key}, true
}

// spliceFlowWith inserts input into a single-line flow mapping:
//
//	`with: { cache: true }` becomes `with: { cache: true, run-govulncheck: "true" }`.
//
// It returns the line, whether it changed, and whether the line was provable
// at all. A mapping that already names the key is provable but unchanged,
// which is how the caller tells "done" from "spliced". Anything else --
// unbalanced braces, quoted braces that a naive search would misread, a value
// spanning lines, trailing content past the mapping -- is unprovable, and the
// caller skips the finding rather than guessing at YAML.
func spliceFlowWith(line, input string) (string, bool, bool) {
	_, after, ok := strings.Cut(line, "with:")
	if !ok {
		return "", false, false
	}
	open := strings.Index(after, "{")
	closeBrace := strings.LastIndex(after, "}")
	if open < 0 || closeBrace < open {
		return "", false, false
	}
	// Only whitespace between `with:` and the mapping, and nothing past it:
	// the whole value has to be the one mapping on this one line.
	if strings.TrimSpace(after[:open]) != "" || strings.TrimSpace(after[closeBrace+1:]) != "" {
		return "", false, false
	}
	inner := after[open+1 : closeBrace]
	if strings.ContainsAny(inner, "\"'{}") {
		return "", false, false
	}
	// A mapping entry carries a colon; without one this is not a mapping to
	// splice into, whatever it is.
	if strings.TrimSpace(inner) != "" && !strings.Contains(inner, ":") {
		return "", false, false
	}
	quoted := input + `: "true"`
	if doctor.InputEnabled(inner, input) {
		return line, false, true
	}
	if next, ok := flipInputTrue(line, input); ok {
		return next, true, true
	}
	head := line[:strings.Index(line, "{")+1]
	if strings.TrimSpace(inner) == "" {
		return head + quoted + "}", true, true
	}
	return head + " " + strings.TrimSpace(inner) + ", " + quoted + " }", true, true
}

func stepHasInput(lines []string, start, usesIndent int, input string) bool {
	end := start
	for end < len(lines) && (strings.TrimSpace(lines[end]) == "" || detect.Indent(lines[end]) > usesIndent) {
		end++
	}
	return doctor.InputEnabled(strings.Join(lines[start:end], "\n"), input)
}

// childIndent is the column of the first child under a step's with:, or the
// default two columns in when there is none to copy.
func childIndent(lines []string, from, end, usesIndent int) int {
	for k := from; k < end; k++ {
		if !detect.IsBlankOrComment(lines[k]) {
			if detect.Indent(lines[k]) <= usesIndent {
				break
			}
			return detect.Indent(lines[k])
		}
	}
	return usesIndent + 2
}

// flipInBlock flips the first non-comment line in lines[from:end] that sets
// input, returning the edited copy and the new line.
func flipInBlock(lines []string, from, end, usesIndent int, input string) ([]string, string, bool) {
	for k := from; k < end && detect.Indent(lines[k]) > usesIndent; k++ {
		if detect.IsCommentLine(lines[k]) {
			continue
		}
		if next, ok := flipInputTrue(lines[k], input); ok {
			out := slices.Clone(lines)
			out[k] = next
			return out, next, true
		}
	}
	return nil, "", false
}

// flipInputTrue sets an input that is present but not true to "true", at the
// line that carries it, so a second key never lands beside it.
func flipInputTrue(line, input string) (string, bool) {
	re := doctor.InputPattern(input)
	if !re.MatchString(line) {
		return line, false
	}
	return re.ReplaceAllString(line, `${1}"true"`), true
}

// dropCorepack removes the corepack enable step from the jobs doctor flags,
// so a pnpm or yarn job in the same file keeps its shim.
func dropCorepack(body string, roots ...string) (string, string) {
	lines := splitLines(body)
	var drop [][2]int
	for _, job := range doctor.JobRanges(lines) {
		if !doctor.CorepackFightsBunJob(strings.Join(lines[job[0]:job[1]], "\n"), roots...) {
			continue
		}
		for i := job[0]; i < job[1]; i++ {
			if !isCorepackEnable(lines[i]) {
				continue
			}
			start, end, ok := doctor.YAMLStep(lines, i)
			if !ok {
				return body, "corepack enable is not a step that can be dropped"
			}
			drop = append(drop, [2]int{start, end})
		}
	}
	if len(drop) == 0 {
		return body, "corepack enable step not found"
	}
	keep := make([]bool, len(lines))
	for i := range keep {
		keep[i] = true
	}
	for _, d := range drop {
		for i := d[0]; i < d[1]; i++ {
			keep[i] = false
		}
	}
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		if keep[i] {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n"), ""
}

func isCorepackEnable(line string) bool {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "- ")
	key, val, ok := strings.Cut(trimmed, ":")
	if !ok || strings.TrimSpace(key) != "run" {
		return false
	}
	return detect.YAMLScalar(strings.TrimSpace(val)) == "corepack enable"
}

func pinSharedAction(f doctor.Finding) func(string) (string, string) {
	old := namedActionRef(f.What)
	tag := tagFromFix(f.Fix)
	goodTag, sha := f.PinTag, f.PinSHA
	return func(body string) (string, string) {
		if old == "" || tag == "" {
			return body, "finding does not name the ref to pin"
		}
		if tag != goodTag || sha == "" {
			return body, "cannot resolve the commit SHA of " + tag + " (offline); a bare tag would fail the SHA-pin rule"
		}
		lines := splitLines(body)
		changed := false
		for _, u := range detect.ScanUses(body) {
			if !strings.Contains(u.Ref, "Rethunk-Tech/gh-actions") {
				continue
			}
			i := u.Line - 1
			line := lines[i]
			next, ok := rewriteRef(line, old, sha, tag)
			if !ok {
				continue
			}
			if next != line {
				lines[i] = next
				changed = true
			}
		}
		if !changed {
			return body, "named shared-action ref not found"
		}
		return strings.Join(lines, "\n"), ""
	}
}

func namedActionRef(what string) string {
	const moving = "shared action pinned to a moving ref ("
	if strings.HasPrefix(what, moving) && strings.HasSuffix(what, ")") {
		return strings.TrimSuffix(strings.TrimPrefix(what, moving), ")")
	}
	const pinned = "shared action pinned to "
	if after, ok := strings.CutPrefix(what, pinned); ok {
		return after
	}
	return ""
}

func tagFromFix(fix string) string {
	for w := range strings.FieldsSeq(fix) {
		w = strings.Trim(w, ",.")
		if _, _, ok := doctor.ParseTag(w); ok {
			return w
		}
	}
	return ""
}

// rewriteRef pins the shared action at oldRef to sha, naming tag in a trailing
// comment, which is how the fleet pins and what canon verifies.
func rewriteRef(line, oldRef, sha, tag string) (string, bool) {
	needle := "@" + oldRef
	at := strings.Index(line, needle)
	if at < 0 {
		return line, false
	}
	end := at + len(needle)
	if end < len(line) && !refBoundary(line[end]) {
		return line, false
	}
	// A quoted ref closes before the comment goes in.
	closing := ""
	if end < len(line) && (line[end] == '"' || line[end] == '\'') {
		closing = line[end : end+1]
		end++
	}
	rest := line[end:]
	// A flow mapping closes before the comment too.
	flow := ""
	if strings.HasPrefix(rest, "}") || strings.HasPrefix(rest, ",") {
		flow, rest = rest, ""
		if hash := strings.Index(flow, "#"); hash >= 0 {
			flow, rest = strings.TrimRight(flow[:hash], " \t"), " "+flow[hash:]
		}
	}
	trimmed := strings.TrimLeft(rest, " \t")
	if strings.HasPrefix(trimmed, "#") {
		comment := strings.TrimSpace(trimmed[1:])
		word, more, _ := strings.Cut(comment, " ")
		if _, _, ok := doctor.ParseTag(word); ok && more == "" {
			rest = ""
		}
	}
	return line[:at] + "@" + sha + closing + flow + " # " + tag + rest, true
}

func refBoundary(c byte) bool {
	return strings.IndexByte(" \t#\"'},", c) >= 0
}

// dependabotToBun rewrites only the ecosystem lines doctor flagged, so an npm
// entry over a real npm project in the same file is left alone.
func dependabotToBun(root string) func(string) (string, string) {
	return func(body string) (string, string) {
		lines := strings.Split(body, "\n")
		for _, i := range doctor.DependabotNpmInBun(root, body) {
			lines[i] = strings.Replace(lines[i], "npm", "bun", 1)
		}
		return strings.Join(lines, "\n"), ""
	}
}

// --- bun-no-audit ---

func bunAuditCommand() string { return "bun " + detect.AuditBunScript }

func bunAuditGate() string { return "\n[gates.vuln]\nrun = \"" + bunAuditCommand() + "\"\n" }

func applyBunAudit(f doctor.Finding, dryRun bool) (Result, error) {
	path := filepath.Join(filepath.Dir(f.Path), config.ProjectFile)
	bunAuditRun := bunAuditCommand()
	return editFile(f, path, dryRun, true, gateTOMLEdit(func(body string) (string, string) {
		if !detect.Exists(detect.AuditBunScript) {
			return "", "the audit-bun script is not at " + detect.AuditBunScript
		}
		if g, ok := decodedVuln(body); ok {
			if g.Run == bunAuditRun {
				return body, ""
			}
			return "", "existing [gates.vuln] runs a different command"
		}
		if body == "" {
			return strings.TrimPrefix(bunAuditGate(), "\n"), ""
		}
		return body + bunAuditGate(), ""
	}))
}

func decodedVuln(body string) (config.FileGate, bool) {
	cfg, _ := decodeGateTOML(body)
	g, ok := cfg.Gates["vuln"]
	return g, ok
}

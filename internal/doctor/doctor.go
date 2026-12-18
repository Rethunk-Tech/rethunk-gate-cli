// Package doctor reports things about a project that are cheap to detect and
// worth fixing. It reads; it never writes, and it never runs a gate.
//
// Every check here earned its place from a measurement across the fleet this
// was built for, and each one says so. A check that cannot explain why it
// fires becomes a lint rule people learn to skip.
package doctor

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/fsutil"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// Finding is one thing worth doing.
type Finding struct {
	// Warn marks something that will bite, or already is, as against advice
	// that merely improves things. Two states, so a bool says it.
	Warn bool

	// Check is a stable slug, so a finding can be talked about.
	Check string

	// Where is the file or directory the finding is about, when there is
	// one: relative to the repository, which is how a person reads it.
	Where string

	// Path is the same file, absolute. The same split the gate listing makes
	// between a display and a resolved argv: the short form is for reading,
	// and the full one is what a program has to resolve.
	Path string

	// What states the problem in one line.
	What string

	// Why gives the evidence. A finding without one is a preference.
	Why string

	// Fix is the concrete next action.
	Fix string

	// PinTag and PinSHA are the known-good tag and its commit as the run
	// resolved them, on the shared-action pin findings; PinSHA is empty
	// offline, which fix refuses to pin with.
	PinTag, PinSHA string
}

type knownGoodKey struct{}

type knownGood struct{ tag, sha string }

// WithKnownGood is ctx carrying the shared-actions tag pins are measured
// against, and the commit it resolves to ("" when that could not be
// resolved). Doctor itself never reaches the network: a project's health must
// not depend on a remote being reachable, so with none resolved it measures
// against the newest tag the repository's own workflows pin.
func WithKnownGood(ctx context.Context, tag, sha string) context.Context {
	return context.WithValue(ctx, knownGoodKey{}, knownGood{tag, sha})
}

// KnownGood is the tag and commit WithKnownGood put on ctx, or empty ones.
func KnownGood(ctx context.Context) (tag, sha string) {
	kg, _ := ctx.Value(knownGoodKey{}).(knownGood)
	return kg.tag, kg.sha
}

// Run inspects dir and returns findings, most costly first. It executes
// nothing.
func Run(ctx context.Context, dir string) ([]Finding, error) {
	proj, err := detect.Detect(ctx, dir)
	if err != nil {
		return nil, err
	}
	// Loaded once, here, rather than by each check that needs it: two checks
	// read it, and a project's configuration cannot change between them. An
	// unreadable file is refused -- the same as a run -- so findings are not
	// computed as if no config existed, and --json doctor does not emit an
	// empty warnings list for a listing that also failed to load it.
	cfg, err := config.Load(env.From(ctx), proj.Root)
	if err != nil {
		return nil, err
	}
	return RunProject(ctx, proj, cfg), nil
}

// RunProject is Run over a project and configuration the caller already read.
// A caller that has them -- gate's own listing, which needs the same project
// for the warnings array beside these findings -- reads them once and passes
// them here, rather than detecting and loading a second time.
func RunProject(ctx context.Context, proj detect.Project, cfg config.Config) []Finding {
	root := proj.Root

	// Checks name an absolute path; this is the one place that turns it into
	// something to print, so every Where in one report shares one base. The
	// base is the repository rather than the package because a workspace
	// member's findings mix the two -- its own package.json and the
	// repository's workflows -- and a path whose base the reader has to guess
	// at is not evidence.
	base := root
	if repo, ok := repoRoot(root); ok {
		base = repo
	}

	var findings []Finding
	pinTag, pinSHA := KnownGood(ctx)
	add := func(f Finding) {
		if f.Check == "actions-floating-ref" || f.Check == "actions-stale-ref" {
			f.PinTag, f.PinSHA = pinTag, pinSHA
		}
		f.Path = f.Where
		if rel, err := filepath.Rel(base, f.Where); err == nil && !strings.HasPrefix(rel, "..") {
			f.Where = rel
		}
		findings = append(findings, f)
	}

	reads := &fileReads{m: map[string]string{}}
	checkSupersededTooling(root, add)
	checkGoVuln(root, proj, cfg, add)
	checkPythonAudit(root, proj, cfg, add)
	checkRustClippy(root, proj, cfg, add)
	checkBunAudit(root, proj, cfg, add)
	checkGoRace(root, proj, cfg, reads, add)
	checkNoCI(proj, cfg, reads, add)
	checkWorkflows(ctx, proj, reads, add)
	checkDependabot(proj, add)
	checkNpxInPackageScripts(root, proj, add)
	checkDeclaredGates(root, proj, add)
	checkNextBuildRace(root, proj, cfg, add)
	checkResultRecord(ctx, root, add)

	// Stable order: worse first, then by check name so two runs agree.
	slices.SortStableFunc(findings, func(a, b Finding) int {
		if a.Warn != b.Warn {
			if a.Warn {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Check, b.Check)
	})
	return findings
}

// checkResultRecord flags a stored result that is not fresh for this tree:
// wrong schema, stale, partial, or failed. A missing file stays quiet. A
// clone that has never run gate has nothing to be stale about, and flagging
// it would fire on every one. A leftover schema from before a bump is not
// fresh; ignoring an unknown number would hide that.
func checkResultRecord(ctx context.Context, root string, add func(Finding)) {
	loaded, err := result.Load(env.From(ctx), root)
	if err != nil {
		return
	}
	state := result.ReadTree(ctx, root)
	// A clean commit of exactly the tree the run saw is what gate record carries the record to;
	// doctor stays read-only and judges it as carried.
	if result.Carries(ctx, root, loaded, state) {
		loaded.Head, loaded.Status = state.Head, state.Status
	}
	fresh, reason := result.Verdict(loaded.Schema, loaded.Head, loaded.Status, loaded.Partial, loaded.Exit, state)
	if fresh {
		return
	}
	add(Finding{
		Check: "result-not-fresh",
		Where: loaded.Path,
		What:  "the last result is no longer fresh",
		Why:   resultWhy(reason),
		Fix:   "run gate",
	})
}

func resultWhy(reason string) string {
	switch reason {
	case "failed":
		return "the stored run exited non-zero, so this tree has not passed"
	case "partial":
		return "only the named gates ran, so this is not a pass of the whole project"
	default:
		return "head or status no longer matches this tree, so the stored pass is about another tree"
	}
}

// readFile is a convenience that treats an unreadable file as absent, since
// every check here is best-effort by design.
// fileReads memoises one RunProject's reads of workflow files, which several
// checks scan. A nil one reads straight through.
type fileReads struct {
	m         map[string]string
	workflows map[string][]string
}

func (r *fileReads) read(path string) string {
	if r == nil {
		return readFile(path)
	}
	if body, ok := r.m[path]; ok {
		return body
	}
	body := readFile(path)
	r.m[path] = body
	return body
}

func (r *fileReads) workflowFiles(dir string) []string {
	if r == nil {
		return detect.WorkflowFiles(dir)
	}
	if files, ok := r.workflows[dir]; ok {
		return files
	}
	files := detect.WorkflowFiles(dir)
	if r.workflows == nil {
		r.workflows = make(map[string][]string)
	}
	r.workflows[dir] = files
	return files
}

func readFile(path string) string {
	data, err := fsutil.ReadSmall(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// hasConfiguredGate reports whether .gate.toml declares a gate of its own. A
// config entry with no `run` only modifies a gate detection found, so on its
// own it produces nothing to run.
func hasConfiguredGate(cfg config.Config) bool {
	for _, g := range cfg.Gates {
		if g.Run != "" {
			return true
		}
	}
	return false
}

// checkSupersededTooling flags tools the fleet has already moved off.
//
// The direction is set by usage, not taste: the newer tool leads in
// each pair. These flag the stragglers, never the leaders.
func checkSupersededTooling(root string, add func(Finding)) {
	pkg := readFile(filepath.Join(root, "package.json"))
	pyproject := readFile(filepath.Join(root, "pyproject.toml"))

	type replacement struct {
		old, new, where, haystack, why string
	}
	for _, r := range []replacement{
		{
			"eslint", "biome", "package.json", pkg,
			"the fleet ran biome 1,912 times against eslint's 111 over 7 days",
		},
		{
			"mypy", "pyrefly", "pyproject.toml", pyproject,
			"the fleet ran pyrefly 99 times against mypy's 4 over 7 days",
		},
		{
			"black", "ruff format", "pyproject.toml", pyproject,
			"the fleet ran ruff 340 times against black's 21 over 7 days",
		},
	} {
		if r.haystack == "" || !wholeWord(r.old).MatchString(r.haystack) {
			continue
		}
		if strings.Contains(r.haystack, r.new) {
			continue // already migrated; the mention is likely a leftover
		}
		add(Finding{
			Check: "superseded-tooling",
			Where: filepath.Join(root, r.where),
			What:  r.old + " is still in use here",
			Why:   r.why + ", so this project is the straggler rather than the norm",
			Fix:   "move to " + r.new,
		})
	}
}

// wholeWord matches word where it is not part of a longer identifier, so
// "blacklist" is not "black"; a hyphen still joins words, so eslint-config-next
// is eslint.
var wholeWordPatterns = map[string]*regexp.Regexp{
	"eslint": regexp.MustCompile(`(?:^|[^A-Za-z0-9_])eslint(?:[^A-Za-z0-9_]|$)`),
	"mypy":   regexp.MustCompile(`(?:^|[^A-Za-z0-9_])mypy(?:[^A-Za-z0-9_]|$)`),
	"black":  regexp.MustCompile(`(?:^|[^A-Za-z0-9_])black(?:[^A-Za-z0-9_]|$)`),
}

func wholeWord(word string) *regexp.Regexp {
	if re := wholeWordPatterns[word]; re != nil {
		return re
	}
	return regexp.MustCompile(`(?:^|[^A-Za-z0-9_])` + regexp.QuoteMeta(word) + `(?:[^A-Za-z0-9_]|$)`)
}

// checkGoVuln covers both halves of the govulncheck gap: not installed
// locally, and not switched on in CI.
func checkGoVuln(root string, proj detect.Project, cfg config.Config, add func(Finding)) {
	if !detect.Exists(filepath.Join(root, "go.mod")) {
		return
	}
	if !hasNamedGate(proj, cfg, "vuln") {
		add(Finding{
			Warn:  true,
			Check: "go-no-govulncheck",
			Where: filepath.Join(root, "go.mod"),
			What:  "no govulncheck gate runs for this Go module",
			Why:   "the shared setup-go action ships govulncheck opt-in and OFF, so nothing else is checking",
			Fix:   "go install golang.org/x/vuln/cmd/govulncheck@latest",
		})
	}
}

func hasNamedGate(proj detect.Project, cfg config.Config, name string) bool {
	if slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool {
		return g.Name == name
	}) {
		return true
	}
	g, ok := cfg.Gates[name]
	return ok && g.Run != ""
}

// checkPythonAudit flags a pyproject without a vuln gate. uv.lock already
// supplies that gate, so the local finding stays quiet there; CI is the
// remaining half.
func checkPythonAudit(root string, proj detect.Project, cfg config.Config, add func(Finding)) {
	if !detect.Exists(filepath.Join(root, "pyproject.toml")) {
		return
	}
	if hasNamedGate(proj, cfg, "vuln") {
		return
	}
	add(Finding{
		Warn:  true,
		Check: "python-no-audit",
		Where: filepath.Join(root, "pyproject.toml"),
		What:  "no uv audit gate runs for this Python project",
		Why:   "the shared setup-python action ships run-audit opt-in and OFF, so nothing else is checking",
		Fix:   "add a vuln gate that runs uv audit, or uv lock so the convention can",
	})
}

func hasCargoClippy(proj detect.Project, cfg config.Config) bool {
	if slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool {
		return cargoClippyArgv(g.Argv)
	}) {
		return true
	}
	for _, g := range cfg.Gates {
		if strings.Contains(g.Run, "clippy") && strings.Contains(g.Run, "cargo") {
			return true
		}
	}
	return false
}

func cargoClippyArgv(argv []string) bool {
	if len(argv) < 2 || filepath.Base(argv[0]) != "cargo" {
		return false
	}
	return slices.Contains(argv[1:], "clippy")
}

// checkRustClippy looks at argv, not the vuln role: cargo audit already
// occupies vuln, and clippy is the lint command.
func checkRustClippy(root string, proj detect.Project, cfg config.Config, add func(Finding)) {
	if !detect.Exists(filepath.Join(root, "Cargo.toml")) {
		return
	}
	if hasCargoClippy(proj, cfg) {
		return
	}
	add(Finding{
		Warn:  true,
		Check: "rust-no-clippy",
		Where: filepath.Join(root, "Cargo.toml"),
		What:  "no cargo clippy gate runs for this crate",
		Why:   "the shared setup-rust action ships run-clippy opt-in and OFF, so a missing clippy component is silent",
		Fix:   "rustup component add clippy, or add a lint gate that runs cargo clippy",
	})
}

func hasBunAudit(proj detect.Project, cfg config.Config) bool {
	if hasNamedGate(proj, cfg, "vuln") {
		return true
	}
	if slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool {
		return slices.ContainsFunc(g.Argv, func(a string) bool { return strings.Contains(a, "audit-bun") })
	}) {
		return true
	}
	for _, g := range cfg.Gates {
		if strings.Contains(g.Run, "audit-bun") {
			return true
		}
	}
	return false
}

// checkBunAudit needs a bun lockfile, not a package.json: packageRunner
// defaults to bun without one, and that is not this gap.
func checkBunAudit(root string, proj detect.Project, cfg config.Config, add func(Finding)) {
	if !detect.IsBunWorkspace(root) {
		return
	}
	if hasBunAudit(proj, cfg) {
		return
	}
	lock := ""
	for _, l := range detect.NodeLockfiles(root) {
		if l.Manager == "bun" {
			lock = l.File
			break
		}
	}
	add(Finding{
		Warn:  true,
		Check: "bun-no-audit",
		Where: filepath.Join(root, lock),
		What:  "no audit-bun gate runs for this bun workspace",
		Why:   "the shared setup-bun action ships run-audit opt-in and OFF, and detection found no bun to run the audit convention with",
		Fix:   `add [gates.vuln] run = "bun ` + detect.AuditBunScript + `" to .gate.toml`,
	})
}

// raceMarker is `-race` as its own word, or the shared setup-go action's
// run-test-race input switched on.
var raceInput = regexp.MustCompile(`(?m)run-test-race:\s*["']?true\b`)

// gateFiles are the files that define what a gate runs. They are read as text:
// doctor executes nothing, so a make target's body is only visible this way.
var gateFiles = []string{
	"Makefile", "makefile", "GNUmakefile", "Taskfile.yml", "Taskfile.yaml",
	"justfile", "Justfile", ".gate.toml", "azure-pipelines.yml",
}

func definesGoTest(body string, declaresGate bool) bool {
	return body != "" && (declaresGate || strings.Contains(body, "go test"))
}

// checkGoRace reports a Go module whose gate definitions never pass -race.
// Comment lines are dropped, so a note about -race is not mistaken for a step
// that runs it. The repository root is read as well as the module, since CI
// and the Makefile usually live there.
func checkGoRace(root string, proj detect.Project, cfg config.Config, reads *fileReads, add func(Finding)) {
	if !detect.Exists(filepath.Join(root, "go.mod")) {
		return
	}
	// A convention gate does not satisfy -race. A declared gate whose argv
	// contains -race does. Otherwise the gate files decide, and a module with
	// none of them is the convention command, which passes -race.
	if slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool {
		return !strings.HasPrefix(g.Source, "convention:") && slices.Contains(g.Argv, "-race")
	}) {
		return
	}
	dirs := []string{root}
	if repo, ok := repoRoot(root); ok && repo != root {
		dirs = append(dirs, repo)
	}
	var text strings.Builder
	defined := false
	rel := ""
	if len(dirs) > 1 {
		r, _ := filepath.Rel(dirs[1], root)
		rel = filepath.ToSlash(r)
	}
	nested := false
	take := func(body string, declaresGate bool) {
		// A repo-root definition that never names a nested module leaves that
		// module to the convention command, which passes -race. A file that
		// neither runs go test nor declares the test gate (a workflow that only
		// runs gate) leaves the convention in charge too.
		if definesGoTest(body, declaresGate) && (!nested || strings.Contains(body, rel)) {
			defined = true
		}
		text.WriteString(body)
		text.WriteByte('\n')
	}
	_, declaresTest := cfg.Gates["test"]
	for i, dir := range dirs {
		nested = i > 0
		for _, name := range gateFiles {
			// A .gate.toml that declares no test gate leaves the convention
			// `go test -race` running, so it defines nothing here.
			if name == ".gate.toml" && !declaresTest {
				text.WriteString(reads.read(filepath.Join(dir, name)))
				text.WriteByte('\n')
				continue
			}
			take(reads.read(filepath.Join(dir, name)), name == ".gate.toml")
		}
		take(packageScripts(dir), false)
		for _, f := range reads.workflowFiles(dir) {
			take(reads.read(f), false)
		}
		entries, _ := os.ReadDir(filepath.Join(dir, ".azuredevops", "pipelines"))
		for _, e := range entries {
			if !e.IsDir() && detect.IsYAML(e.Name()) {
				take(readFile(filepath.Join(dir, ".azuredevops", "pipelines", e.Name())), false)
			}
		}
	}
	var gate strings.Builder
	for line := range strings.SplitSeq(text.String(), "\n") {
		if !detect.IsCommentLine(line) {
			gate.WriteString(line)
			gate.WriteByte('\n')
		}
	}
	if detect.HasRaceFlag(gate.String()) || raceInput.MatchString(gate.String()) || !defined {
		return
	}
	add(Finding{
		Warn:  true,
		Check: "go-test-no-race",
		Where: filepath.Join(root, "go.mod"),
		What:  "no gate definition runs go test -race for this Go module",
		Why:   "a plain go test passes data races that the shared setup-go run-test-race step and `go test -race` fail in CI",
		Fix:   "run `go test -race ./...` in the test target, or set run-test-race: \"true\" on the setup-go step",
	})
}

// packageScripts joins a package.json's script bodies, leaving out its
// dependency names and description.
func packageScripts(dir string) string {
	pkg, ok := detect.ReadPackageJSON(filepath.Join(dir, "package.json"))
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, v := range pkg.Scripts {
		b.WriteString(v)
		b.WriteByte('\n')
	}
	return b.String()
}

// checkNoCI reports a repository with no workflows at all.
//
// Without it doctor inverts: it has plenty to say about CI that exists and is
// imperfect, and nothing at all about CI that does not exist, because every
// workflow check gives up on the missing directory. That is the reading
// ci-no-final-gate exists to condemn -- absence read as health -- applied to
// the whole directory rather than one job.
func checkNoCI(proj detect.Project, cfg config.Config, reads *fileReads, add func(Finding)) {
	// Nothing to run means nothing to run in CI. A repository with no gates
	// is a document or asset repository as far as gate can tell, and telling
	// it to add a workflow would be advice with no content. Measured: this is
	// what separates the briefs and PDF repositories in this fleet from the
	// ones that really are missing CI -- including one whose only gate is
	// `make lint`, which is exactly the case worth flagging.
	// Configured gates count as much as detected ones. Measured: three
	// repositories in this fleet declare their only gate in .gate.toml -- a
	// doc-audit, a dotnet restore -- and reading detection alone called each
	// of them an asset repository with nothing to run.
	if len(proj.Gates) == 0 && !hasConfiguredGate(cfg) {
		return
	}
	repo, ok := repoRoot(proj.Root)
	if !ok {
		return
	}
	// Judged from the repository, not the package. Most package.json files in
	// this fleet sit under a workspace root -- 71 against 32 lockfiles -- and
	// a member never has a .github of its own, so judging from proj.Root would
	// fire on the majority shape.
	// Azure DevOps repositories run CI from pipeline YAML, not .github.
	if len(reads.workflowFiles(repo)) > 0 {
		return
	}
	for _, ci := range []string{
		filepath.Join(".azuredevops", "pipelines"),
		"azure-pipelines.yml",
	} {
		if detect.Exists(filepath.Join(repo, ci)) {
			return
		}
	}
	add(Finding{
		Warn:  true,
		Check: "no-ci",
		Where: filepath.Join(repo, ".github", "workflows"),
		What:  "this repository has no CI workflows at all",
		Why:   "9 of 95 repositories in this fleet have gates to run and no workflow to run them in, and every other CI check here gives up on the missing directory -- so the repository with the least CI is the one doctor says least about",
		Fix:   "add a workflow; Rethunk-Tech/gh-actions covers Go, Bun and Node setup",
	})
}

// repoRoot walks up for the directory holding .git. It is a stat, never a
// command: doctor executes nothing. .git is a file rather than a directory in
// a worktree, so its kind is not checked.
func repoRoot(dir string) (string, bool) {
	for {
		if detect.Exists(filepath.Join(dir, ".git")) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// checkWorkflows reads .github/workflows for the CI gaps that recur here.
//
// Judged from the repository, the same way checkNoCI is, so this file gives one
// answer to "where do this repo's workflows live". A workspace member has no
// .github of its own, so judging from proj.Root would report every CI gap from
// the repository root and none of them from a member directory.
func checkWorkflows(ctx context.Context, proj detect.Project, reads *fileReads, add func(Finding)) {
	// Outside a repository there is nothing to walk up to, and the project
	// directory is the only root there is.
	root, ok := repoRoot(proj.Root)
	if !ok {
		root = proj.Root
	}

	// govulncheck is judged across the whole repository, not per file. A
	// release workflow that omits it while CI enables it is not a gap, and
	// flagging every such file would be the kind of noise that teaches
	// people to skip the output.
	tools := []*setupTool{
		{
			action: "gh-actions/setup-go", markers: setupMarkers["gh-actions/setup-go"],
			input: "run-govulncheck", check: "ci-govulncheck-off", short: "setup-go",
			effect: "checks for known vulnerabilities",
			enabled: func(body string) bool {
				return InputEnabled(body, "run-govulncheck") || runsCommand(body, "govulncheck")
			},
		},
		{
			action: "gh-actions/setup-python", markers: setupMarkers["gh-actions/setup-python"],
			input: "run-audit", check: "ci-python-audit-off", short: "setup-python",
			effect: "runs uv audit",
			enabled: func(body string) bool {
				return stepMentionsInput(body, "gh-actions/setup-python", "run-audit") || runsCommand(body, "uv audit")
			},
		},
		{
			action: "gh-actions/setup-rust", markers: setupMarkers["gh-actions/setup-rust"],
			input: "run-clippy", check: "ci-clippy-off", short: "setup-rust",
			effect: "runs clippy",
			enabled: func(body string) bool {
				return InputEnabled(body, "run-clippy") || runsCommand(body, "cargo clippy")
			},
		},
		{
			action: "gh-actions/setup-bun", markers: setupMarkers["gh-actions/setup-bun"],
			input: "run-audit", check: "ci-bun-audit-off", short: "setup-bun",
			effect: "runs audit-bun",
			enabled: func(body string) bool {
				return stepMentionsInput(body, "gh-actions/setup-bun", "run-audit") || runsCommand(body, "bun audit", "audit-bun")
			},
		},
	}

	// A file a workflow could not be read past is judged on what was read.
	uses, _ := detect.WorkflowUsesRead(root, func(path string) ([]byte, error) {
		body := reads.read(path)
		if body == "" {
			return nil, os.ErrNotExist
		}
		return []byte(body), nil
	})
	good := pinTarget(ctx, uses)
	for _, path := range reads.workflowFiles(root) {
		body := reads.read(path)
		if body == "" {
			continue
		}
		for _, t := range tools {
			t.observe(body, path, []string{root, proj.Root})
		}
		checkWorkflowFile(body, path, root, proj, add)
	}
	checkActionPins(root, uses, good, add)
	for _, t := range tools {
		t.report(add)
	}
}

// setupTool tracks one shared setup action across a repository's workflows:
// whether any of them sets it up for a project that has the markers, and
// whether any enables the opt-in input.
type setupTool struct {
	action, input, check, short, effect string
	markers                             []string
	enabled                             func(body string) bool

	used, on   bool
	where      string
	whereGates bool
}

// runsCommand is whether a workflow has a run step invoking one of cmds, or
// running gate itself, which carries the project's own lint and audit gates.
func runsCommand(body string, cmds ...string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if detect.IsCommentLine(line) || strings.Contains(line, "uses:") {
			continue
		}
		if ciRunsGate.MatchString(line) {
			return true
		}
		for _, c := range cmds {
			if strings.Contains(line, c) {
				return true
			}
		}
	}
	return false
}

var ciRunsGate = regexp.MustCompile(`^(- )?run:\s*gate(\s|$)`)

// runsOnChanges is whether a workflow runs on push or pull requests rather than
// only on a schedule or by hand.
func runsOnChanges(body string) bool {
	return detect.TriggersOnPush(strings.Split(body, "\n"))
}

func (t *setupTool) observe(body, path string, bases []string) {
	if !strings.Contains(body, t.action) || !stepHasProject(body, t.action, bases, t.markers) {
		return
	}
	t.used = true
	// The fix lands where CI gates changes, not in a scheduled audit that
	// happened to sort first.
	if gating := runsOnChanges(body); t.where == "" || gating && !t.whereGates {
		t.where, t.whereGates = path, gating
	}
	if t.enabled(body) {
		t.on = true
	}
}

func (t *setupTool) report(add func(Finding)) {
	if !t.used || t.on {
		return
	}
	add(Finding{
		Warn:  true,
		Check: t.check,
		Where: t.where,
		What:  "no workflow enables " + t.input + " on " + t.short,
		Why:   "that input defaults to false, so CI never " + t.effect + " anywhere in this repo",
		Fix:   "set " + t.input + `: "true" on the ` + t.short + " step",
	})
}

// corepackFightsBun is whether one job installs bun and then enables corepack
// for a project that is not yarn or pnpm: those need corepack's shims, which
// bun does not provide.
func corepackFightsBun(body string, roots ...string) bool {
	return slices.ContainsFunc(workflowJobs(body), func(job string) bool { return CorepackFightsBunJob(job, roots...) })
}

// CorepackFightsBunJob is corepackFightsBun's judgement of one job's text, so
// the applier drops the step only from the jobs doctor flagged.
func CorepackFightsBunJob(job string, roots ...string) bool {
	if !strings.Contains(job, "setup-bun") || !strings.Contains(job, "corepack enable") {
		return false
	}
	return !strings.Contains(job, "yarn") && !strings.Contains(job, "pnpm") && !usesYarnOrPnpm(roots)
}

// usesYarnOrPnpm is whether a project root carries a yarn or pnpm lockfile or
// pins one in package.json's packageManager.
func usesYarnOrPnpm(roots []string) bool {
	for _, root := range roots {
		if slices.ContainsFunc(detect.NodeLockfiles(root), func(l detect.NodeLock) bool { return l.Manager == "yarn" || l.Manager == "pnpm" }) {
			return true
		}
		if pkg, ok := detect.ReadPackageJSON(filepath.Join(root, "package.json")); ok &&
			(strings.HasPrefix(pkg.PackageManager, "yarn@") || strings.HasPrefix(pkg.PackageManager, "pnpm@")) {
			return true
		}
	}
	return false
}

// JobRanges is the half-open line range of each job under jobs:, keyed at the
// indent of the first entry so a four-space file splits like a two-space one.
// A file with no jobs: key is one range.
func JobRanges(lines []string) [][2]int {
	var out [][2]int
	inJobs, indent, start := false, -1, -1
	closeJob := func(end int) {
		if start >= 0 {
			out = append(out, [2]int{start, end})
		}
		start = -1
	}
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "jobs:"):
			inJobs, indent = true, -1
		case !inJobs || detect.IsBlankOrComment(line):
		case line[0] != ' ':
			closeJob(i)
			inJobs = false
		default:
			ind := detect.Indent(line)
			if indent < 0 {
				indent = ind
			}
			if ind == indent {
				closeJob(i)
				start = i
			}
		}
	}
	closeJob(len(lines))
	if len(out) == 0 {
		return [][2]int{{0, len(lines)}}
	}
	return out
}

// workflowJobs splits a workflow into its jobs' text.
func workflowJobs(body string) []string {
	lines := strings.Split(body, "\n")
	var jobs []string
	for _, r := range JobRanges(lines) {
		jobs = append(jobs, strings.Join(lines[r[0]:r[1]], "\n"))
	}
	return jobs
}

// checkActionPins reports the shared-action pins that move or are behind, in
// the workflows and in the local composite actions they call.
func checkActionPins(root string, uses []detect.Use, good string, add func(Finding)) {
	type pin struct{ file, ref, version string }
	counts := map[pin]int{}
	var order []pin
	for _, ref := range actionRefs(uses) {
		k := pin{ref.file, ref.ref, ref.version()}
		if counts[k] == 0 {
			order = append(order, k)
		}
		counts[k]++
	}
	// One finding per ref in a file, whatever the number of uses: fix rewrites
	// every line in one go, so a finding per line would report the rest as
	// not found.
	for _, k := range order {
		path := filepath.Join(root, filepath.FromSlash(k.file))
		count := strconv.Itoa(counts[k]) + " use(s); "
		if floatingRef(k.ref) {
			add(Finding{
				Check: "actions-floating-ref",
				Where: path,
				What:  "shared action pinned to a moving ref (" + k.ref + ")",
				Why:   count + "a moving ref changes what CI runs without any commit here recording it",
				Fix:   pinRemedy(good),
			})
			continue
		}
		if olderThan(k.version, good) {
			add(Finding{
				Check: "actions-stale-ref",
				Where: path,
				What:  "shared action pinned to " + k.ref,
				Why:   count + "that pin is " + k.version + " and the newest known is " + good + "; newer tags are not flagged, so this really is behind",
				Fix:   "bump to " + good + " or newer",
			})
		}
	}
}

// checkWorkflowFile reports the gaps one workflow file has on its own.
func checkWorkflowFile(body, path, root string, proj detect.Project, add func(Finding)) {
	if corepackFightsBun(body, root, proj.Root) {
		add(Finding{
			Warn:  true,
			Check: "corepack-with-setup-bun",
			Where: path,
			What:  "corepack enable runs alongside setup-bun",
			Why:   "corepack manages npm/yarn/pnpm shims and fights the bun toolchain this workflow already installed",
			Fix:   "drop the corepack enable step",
		})
	}

	if usesMatrix(body) && gatesPullRequests(body) && !hasAggregatingGate(body) {
		add(Finding{
			Warn:  true,
			Check: "ci-no-final-gate",
			Where: path,
			What:  "independent checks with no single aggregating job",
			Why:   "branch protection can only require named jobs, so a matrix leg that never ran reads as 'not failing' rather than 'not run'",
			Fix:   "add one job with `if: always()` that needs the others and fails unless every result is success",
		})
	}

	// The lockfile is the repository's in a workspace and the package's in
	// a standalone project living in a subdirectory; either one makes bunx
	// the right tool for this workflow.
	if detect.HasNpx(body) && (detect.IsBunWorkspace(root) || detect.IsBunWorkspace(proj.Root)) {
		add(Finding{
			Warn:  true,
			Check: "npx-in-bun-workspace",
			Where: path,
			What:  "npx runs inside a bun workspace",
			Why:   "npx can strand a package-lock.json, which Next then takes as the Turbopack root",
			Fix:   "use bunx",
		})
	}
}

// stepHasProject is true when a step that uses action runs where one of the
// marker files lives: its own working-directory under each base, or the base
// itself. The audit and lint inputs these checks recommend fail with "No
// pyproject.toml found" in a workflow that sets the toolchain up only to run
// a tool (uvx, bunx), so a repo without that project has no gap to report.
func stepHasProject(body, action string, bases, markers []string) bool {
	lines := strings.Split(body, "\n")
	for _, i := range UsesLines(body, action) {
		if StepHasProject(lines, i, bases, markers) {
			return true
		}
	}
	return false
}

// setupMarkers are the files that make a setup action's project exist.
var setupMarkers = map[string][]string{
	"gh-actions/setup-go":     {"go.mod", "go.work"},
	"gh-actions/setup-python": {"pyproject.toml", "uv.lock", "requirements.txt"},
	"gh-actions/setup-rust":   {"Cargo.toml"},
	"gh-actions/setup-bun":    {"bun.lock", "bun.lockb", "package.json"},
}

// SetupMarkers is the marker files for a shared setup action.
func SetupMarkers(action string) []string { return setupMarkers[action] }

// StepHasProject is stepHasProject for the one step whose uses: is on line i.
func StepHasProject(lines []string, i int, bases, markers []string) bool {
	wd := ""
	if start, end, ok := YAMLStep(lines, i); ok {
		for _, l := range lines[start:end] {
			if strings.HasPrefix(strings.TrimSpace(l), "working-directory:") {
				wd = yamlScalar(l, "working-directory:")
			}
		}
	}
	for _, base := range bases {
		for _, m := range markers {
			if detect.Exists(filepath.Join(base, wd, m)) {
				return true
			}
		}
	}
	return false
}

// stepMentionsInput is true when a step that uses action enables input.
// run-audit is shared by setup-python and setup-bun, so a file-wide search
// would let one action satisfy the other.
func stepMentionsInput(body, action, input string) bool {
	lines := strings.Split(body, "\n")
	for _, i := range UsesLines(body, action) {
		start, end, ok := YAMLStep(lines, i)
		if !ok {
			start, end = i, i+1
		}
		if InputEnabled(strings.Join(lines[start:end], "\n"), input) {
			return true
		}
	}
	return false
}

// InputPattern matches `input: value` in a workflow line: group 1 is the key
// and its colon, group 2 the unquoted value. fix rewrites through the same
// pattern doctor reads with.
var (
	inputPatternsMu sync.RWMutex
	inputPatterns   = map[string]*regexp.Regexp{}
)

func InputPattern(input string) *regexp.Regexp {
	inputPatternsMu.RLock()
	re := inputPatterns[input]
	inputPatternsMu.RUnlock()
	if re != nil {
		return re
	}
	re = regexp.MustCompile(`(\b` + regexp.QuoteMeta(input) + `:\s*)["']?([^\s"',}#]*)["']?`)
	inputPatternsMu.Lock()
	if cached := inputPatterns[input]; cached != nil {
		re = cached
	} else {
		inputPatterns[input] = re
	}
	inputPatternsMu.Unlock()
	return re
}

// InputEnabled is whether text sets input to anything but false. A mention in
// a comment, or an explicit false, does not enable it.
func InputEnabled(text, input string) bool {
	re := InputPattern(input)
	for line := range strings.SplitSeq(text, "\n") {
		if detect.IsCommentLine(line) {
			continue
		}
		if m := re.FindStringSubmatch(line); m != nil && m[2] != "false" {
			return true
		}
	}
	return false
}

// UsesLines is the zero-based index of each live `uses:` line naming action.
// A comment, a name: or run: line, or block-scalar text that merely mentions
// the action is not a step.
func UsesLines(body, action string) []int {
	var at []int
	for _, u := range detect.ScanUses(body) {
		if strings.Contains(u.Ref, action) {
			at = append(at, u.Line-1)
		}
	}
	return at
}

// YAMLStep is the line range of the workflow step containing line i.
func YAMLStep(lines []string, i int) (start, end int, ok bool) {
	start = i
	var di int
	// A dash deeper than line i is a nested list or a block scalar line, not
	// the step's own.
	lineIndent := detect.Indent(lines[i])
	for start >= 0 {
		if ind, isDash := yamlDash(lines[start]); isDash && ind <= lineIndent {
			di = ind
			break
		}
		start--
	}
	if start < 0 {
		return 0, 0, false
	}
	end = start + 1
	for end < len(lines) {
		line := lines[end]
		if detect.IsBlankOrComment(line) {
			end++
			continue
		}
		if ind, isDash := yamlDash(line); isDash && ind <= di {
			break
		}
		if detect.Indent(line) <= di {
			break
		}
		end++
	}
	return start, end, true
}

func yamlDash(line string) (int, bool) {
	s := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(s, "- ") && s != "-" {
		return 0, false
	}
	return len(line) - len(s), true
}

// actionRef is one Rethunk-Tech/gh-actions use: the ref exactly as written,
// and the version hint from the trailing YAML comment beside it when there is
// one. They are kept apart so a finding can quote a clean ref while judging
// staleness from the hint.
type actionRef struct{ file, ref, hint string }

// version is what staleness is judged from. A tag pin speaks for itself; a sha
// pin says nothing about its own age, so the "# vN.N" comment beside it is the
// only version there is.
//
// A sha with no such comment therefore judges as the empty string, which
// ParseTag rejects, and is silent. That is the decision: the sha alone is not
// evidence of anything, and guessing would flag the strictest pin available as
// a problem.
func (r actionRef) version() string {
	if IsSHA(r.ref) {
		return r.hint
	}
	return r.ref
}

// actionRefs pulls the @ref off every Rethunk-Tech/gh-actions use. The ref ends
// at the first whitespace or "#" so a finding names the pin rather than the
// sentence beside it -- ParseTag's Sscanf skips leading space rather than
// rejecting it, so an uncut "v1.2 # pinned deliberately" would be judged as
// v1.2 and then quoted back, comment and all.
//
// Most uses of these actions are sha pins carrying their version only in that
// comment, so the hint is the only thing most pins can be judged by.
func actionRefs(uses []detect.Use) []actionRef {
	var refs []actionRef
	for _, u := range uses {
		action, ref, ok := strings.Cut(u.Ref, "@")
		if ok && ref != "" && strings.Contains(action, "Rethunk-Tech/gh-actions") {
			refs = append(refs, actionRef{file: u.File, ref: ref, hint: versionHint(u.Comment)})
		}
	}
	return refs
}

// versionHint reads the first tag-shaped word out of a trailing YAML comment,
// the shape `# v1.7` that the pinning tooling writes.
func versionHint(comment string) string {
	_, after, ok := strings.Cut(comment, "#")
	if !ok {
		return ""
	}
	for word := range strings.FieldsSeq(after) {
		if _, _, ok := ParseTag(word); ok {
			return word
		}
	}
	return ""
}

// IsSHA reports whether a ref is a commit sha rather than a tag, so that an
// abbreviated pin is judged by its version comment the same way a full one is.
//
// The length bound is not what keeps a tag out: every tag in this fleet starts
// with "v", which is not a hex digit, so the prefix decides it. The bound only
// says what shape of sha to accept -- git abbreviates to 7 or more, and a full
// sha is 40. Below 7 a ref is too short to be an abbreviation git would print.
func IsSHA(ref string) bool {
	if len(ref) < 7 || len(ref) > 40 {
		return false
	}
	for _, c := range ref {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// floatingRef is a branch name or a bare major tag (v1), which the shared
// repo moves with each release.
func floatingRef(ref string) bool {
	return slices.Contains([]string{"main", "master", "HEAD"}, ref) || majorOnly.MatchString(ref)
}

var majorOnly = regexp.MustCompile(`^v\d+$`)

// pinTarget is the tag a caller resolved, or else the newest one any of the
// repository's workflows pins: a pin behind its own siblings is stale whether
// or not a newer release exists.
func pinTarget(ctx context.Context, uses []detect.Use) string {
	if tag, _ := KnownGood(ctx); tag != "" {
		return tag
	}
	newest := ""
	for _, ref := range actionRefs(uses) {
		if v := ref.version(); newest == "" || olderThan(newest, v) {
			if _, _, ok := ParseTag(v); ok {
				newest = v
			}
		}
	}
	return newest
}

func pinRemedy(good string) string {
	if good == "" {
		return "pin to the commit SHA of the newest shared-actions release tag, with the tag in a trailing comment"
	}
	return "pin to the commit SHA of tag " + good + ", with the tag in a trailing comment"
}

// olderThan compares vMAJOR.MINOR tags numerically. Anything it cannot parse
// -- a commit sha, an unusual scheme -- is left alone rather than guessed at.
func olderThan(ref, good string) bool { return CompareTags(ref, good) < 0 }

// CompareTags orders two vMAJOR.MINOR tags: -1, 0 or 1. A side that does not
// parse compares as equal to everything, so it is never called older or newer.
func CompareTags(a, b string) int {
	am, an, ok := ParseTag(a)
	if !ok {
		return 0
	}
	bm, bn, ok := ParseTag(b)
	if !ok {
		return 0
	}
	if am != bm {
		return cmp.Compare(am, bm)
	}
	return cmp.Compare(an, bn)
}

// ParseTag reads a leading vMAJOR.MINOR. Anything after the minor is ignored,
// so v1.2.3 and v1.2-rc1 both compare as 1.2; a ref with no such prefix at all
// -- a commit sha, a moving ref -- fails to parse and is left alone.
func ParseTag(ref string) (major, minor int, ok bool) {
	_, err := fmt.Sscanf(ref, "v%d.%d", &major, &minor)
	return major, minor, err == nil
}

func usesMatrix(body string) bool {
	return strings.Contains(body, "strategy:") && strings.Contains(body, "matrix:")
}

// gatesPullRequests reports whether branch protection could require this
// workflow's jobs. A tag, schedule or dispatch workflow never runs on a pull
// request, so an aggregating job there would guard nothing.
func gatesPullRequests(body string) bool {
	matched, hasOn := detect.TriggersOnPullRequest(strings.Split(body, "\n"))
	return matched || !hasOn
}

func hasAggregatingGate(body string) bool {
	return strings.Contains(body, "if: always()") && strings.Contains(body, "needs:")
}

// checkNpxInPackageScripts extends npx-in-bun-workspace to the project's own
// scripts. `bun run <script>` executes the string, so an npx inside it
// strands the same package-lock.json a workflow npx would -- and the fix is
// the same splice, which is why this reuses the check name rather than
// inventing one.
//
// Only scripts are read, not the whole file: a description mentioning npx is
// prose, not an invocation, and flagging it would teach people to skip the
// output the same way a stale pin they cannot act on would.
func checkNpxInPackageScripts(root string, proj detect.Project, add func(Finding)) {
	pkg, ok := detect.ReadPackageJSON(filepath.Join(root, "package.json"))
	if !ok {
		return
	}
	invokes := false
	for _, script := range pkg.Scripts {
		if detect.HasNpx(script) {
			invokes = true
			break
		}
	}
	if !invokes {
		return
	}
	// The lockfile is the repository's in a workspace and the package's in a
	// standalone project, the same split the workflow check makes: either one
	// makes bunx the right tool for these scripts.
	if !detect.IsBunWorkspace(root) {
		repo, ok := repoRoot(proj.Root)
		if !ok || !detect.IsBunWorkspace(repo) {
			return
		}
	}
	add(Finding{
		Warn:  true,
		Check: "npx-in-bun-workspace",
		Where: filepath.Join(root, "package.json"),
		What:  "npx runs inside a bun workspace",
		Why:   "npx can strand a package-lock.json, which Next then takes as the Turbopack root",
		Fix:   "use bunx",
	})
}

// checkDeclaredGates reports roles a project simply has no check for.
func checkDeclaredGates(root string, proj detect.Project, add func(Finding)) {
	if !detect.Exists(filepath.Join(root, "package.json")) {
		return
	}
	for _, missing := range []struct{ name, why string }{
		{"test", "16 of 71 package.json files in the fleet declare no test script"},
		{"typecheck", "19 of 71 declare no typecheck, and TypeScript errors otherwise surface only at build"},
	} {
		if slices.ContainsFunc(proj.Gates, func(g detect.Gate) bool { return g.Name == missing.name }) {
			continue
		}
		add(Finding{
			Check: "missing-gate-" + missing.name,
			Where: filepath.Join(root, "package.json"),
			What:  "no " + missing.name + " gate is declared or inferable",
			Why:   missing.why,
			Fix:   "add a " + missing.name + " script",
		})
	}
}

// checkNextBuildRace fires where a Next project would run build and typecheck
// at the same time.
//
// Both write .next in the project root, so run concurrently they interleave
// in one directory and fail in ways that read as a broken build rather than a
// broken schedule. Nothing detection can see says so: concurrency is the
// right default and an order is a property of the project, not of the
// commands (AGENTS.md, Concurrency). So this is advice, not inference -- gate
// still runs them concurrently until the project says otherwise.
//
// The evidence is what the fleet already does: serial is the most-used key in
// its .gate.toml files by a wide margin, and every use of it is a project
// that found this the hard way first.
func checkNextBuildRace(root string, proj detect.Project, cfg config.Config, add func(Finding)) {
	pkg := readFile(filepath.Join(root, "package.json"))
	// The quoted key, not the bare word: next-themes, nextra and eslint-config-next
	// are all dependencies of projects that are not Next projects.
	if !strings.Contains(pkg, `"next":`) {
		return
	}

	// Config as well as detection, because either can supply the order: turbo
	// dependsOn reaches Gate.Serial, and .gate.toml says it outright.
	ordered := map[string]bool{}
	for _, g := range proj.Gates {
		ordered[g.Name] = g.Serial
	}
	for name, c := range cfg.Gates {
		// A config entry with no `run` only modifies a gate detection found:
		// on its own it produces nothing, so it must not register a gate that
		// will never be scheduled.
		if _, found := ordered[name]; !found && c.Run == "" {
			continue
		}
		if c.HasSerial {
			ordered[name] = c.Serial
			continue
		}
		if _, found := ordered[name]; !found {
			ordered[name] = false
		}
	}

	for _, name := range []string{"build", "typecheck"} {
		if _, ok := ordered[name]; !ok {
			return // only one of the pair exists, so there is nothing to race
		}
	}
	if ordered["build"] && ordered["typecheck"] {
		return
	}
	add(Finding{
		Check: "next-build-typecheck-race",
		Where: filepath.Join(root, "package.json"),
		What:  "build and typecheck run concurrently, and both write .next",
		Why:   "both write .next in this project root, so overlapping them races over one directory and surfaces as a build failure rather than a scheduling one",
		Fix:   "set serial = true on gates.build and gates.typecheck in .gate.toml",
	})
}

// checkDependabot flags an npm Dependabot entry over a directory only a bun
// lockfile manages. CI never runs Dependabot, so this surfaces nowhere else
// until the scheduled job goes red.
func checkDependabot(proj detect.Project, add func(Finding)) {
	root, ok := repoRoot(proj.Root)
	if !ok {
		root = proj.Root
	}
	for _, name := range []string{"dependabot.yml", "dependabot.yaml"} {
		path := filepath.Join(root, ".github", name)
		if len(DependabotNpmInBun(root, readFile(path))) == 0 {
			continue
		}
		add(Finding{
			Warn:  true,
			Check: "dependabot-npm-in-bun",
			Where: path,
			What:  "Dependabot updates a bun-managed directory as npm",
			Why:   "Dependabot's npm_and_yarn job refuses a directory whose only lockfile is bun's, so every scheduled update run fails while CI stays green",
			Fix:   "set package-ecosystem: bun on that entry",
		})
	}
}

// DependabotNpmInBun returns the indexes of the package-ecosystem lines in a
// dependabot.yml body that name npm for a directory under root whose only
// lockfile is bun's. Doctor and fix share it so the applier rewrites exactly
// the lines the finding was about.
func DependabotNpmInBun(root, body string) []int {
	lines := strings.Split(body, "\n")
	var out []int
	for _, e := range dependabotEntries(lines) {
		if e.ecosystem < 0 || yamlScalar(lines[e.ecosystem], "package-ecosystem:") != "npm" {
			continue
		}
		if slices.ContainsFunc(e.dirs, func(d string) bool { return bunOnly(filepath.Join(root, strings.TrimPrefix(d, "/"))) }) {
			out = append(out, e.ecosystem)
		}
	}
	return out
}

func bunOnly(dir string) bool {
	locks := detect.NodeLockfiles(dir)
	return len(locks) > 0 && !slices.ContainsFunc(locks, func(l detect.NodeLock) bool { return l.Manager != "bun" })
}

type dependabotEntry struct {
	ecosystem int
	dirs      []string
}

// dependabotEntries splits the updates list by its item indentation. Glob
// entries under directories are kept verbatim and simply match no directory.
func dependabotEntries(lines []string) []dependabotEntry {
	var entries []dependabotEntry
	itemIndent, listIndent := -1, -1
	inUpdates := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if detect.IsBlankOrComment(line) {
			continue
		}
		indent := detect.Indent(line)
		if indent == 0 {
			inUpdates = strings.HasPrefix(trimmed, "updates:")
			itemIndent = -1
			continue
		}
		if !inUpdates {
			continue
		}
		if itemIndent < 0 && strings.HasPrefix(trimmed, "- ") {
			itemIndent = indent
		}
		if indent == itemIndent && strings.HasPrefix(trimmed, "- ") {
			entries = append(entries, dependabotEntry{ecosystem: -1})
			listIndent = -1
		}
		if len(entries) == 0 {
			continue
		}
		e := &entries[len(entries)-1]
		key := strings.TrimPrefix(trimmed, "- ")
		switch {
		case listIndent >= 0 && indent > listIndent && strings.HasPrefix(trimmed, "- "):
			e.dirs = append(e.dirs, yamlScalar(key, ""))
			continue
		case strings.HasPrefix(key, "package-ecosystem:"):
			e.ecosystem = i
		case strings.HasPrefix(key, "directory:"):
			e.dirs = append(e.dirs, yamlScalar(key, "directory:"))
		case strings.HasPrefix(key, "directories:"):
			listIndent = indent
			continue
		}
		listIndent = -1
	}
	return entries
}

// yamlScalar is the value after key on one line, unquoted, comment dropped.
func yamlScalar(line, key string) string {
	v := strings.TrimSpace(line)
	return detect.YAMLScalar(strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(v, "- "), key)))
}

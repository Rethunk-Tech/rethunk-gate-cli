package detect

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// ciStep is one workflow step whose whole command is `<runner> run <script>`.
type ciStep struct {
	script string
	// filter is the workspace package a `bun run --filter <pkg> <script>` step runs in.
	filter string
	run    string
	where  string
	env    map[string]string
	// blocked says why the step cannot run outside CI, or is empty.
	blocked string
}

var (
	scriptStep = regexp.MustCompile(`^(?:` + strings.Join(packageRunners, "|") + `) run ([A-Za-z0-9_:.@/-]+)$`)
	// A workspace package's script: `bun run --filter '@app/mobile' check`.
	filteredScriptStep = regexp.MustCompile(`^bun run --filter[= ]'?([^' ]+)'? ([A-Za-z0-9_:.@/-]+)$`)
	yamlKey            = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	pushEvents         = []string{"push", "pull_request", "pull_request_target", "merge_group"}
	// A job that brings up a database or a stack first runs its later steps
	// against it, and nothing on this machine is guaranteed to be listening.
	startsServices = regexp.MustCompile(`supabase start|docker(?:-| )compose up|docker run`)
)

// ciScriptGates adds a gate for each package script a push or pull-request
// workflow runs that no detected gate already covers: a `bun run knip` step,
// or the tasks a declined `ci` aggregate runs beyond the roles. Without them a
// green gate says nothing about half of what CI checks.
//
// They run serial, behind the build gate, because that is what CI does: steps
// in a job run in order on a built tree, and a search index or an e2e suite
// reads that build. Go's convention build is the exception: `go build -o /dev/null ./...`
// discards what it compiles, so no step can read it and it stays concurrent.
// A step whose job starts services, or that CI hands `${{ }}` values, is
// named in a note instead.
func ciScriptGates(proj *Project) {
	steps := ciScriptSteps(proj.Root)
	if len(steps) == 0 {
		return
	}
	pkg, ok := ReadPackageJSON(filepath.Join(proj.Root, "package.json"))
	if !ok {
		return
	}
	ws := proj.workspaceOrRoot()
	b := &ciGateBuilder{proj: proj, pkg: pkg, runner: packageRunner(ws), blocked: map[string]string{}}
	if _, ok := turboFile(ws); ok {
		b.turbo = resolve(ws, proj, "turbo")
	}

	for _, st := range steps {
		if st.filter != "" {
			if b.runner[0] == "bun" {
				// The root gate of the same name runs the root's script, a
				// different command, so the package's run is a gate of its own.
				name := st.script
				if slices.Contains(declaredNames, name) || b.have(name) {
					name = st.script + ":" + st.filter
				}
				b.add(name, append(slices.Clone(b.runner), "--filter", st.filter, st.script), st, "")
			}
			continue
		}
		b.expand(st.script, st, nil)
	}
	b.finish()
}

// ciGateBuilder collects the gates CI steps add to a project.
type ciGateBuilder struct {
	proj    *Project
	pkg     PackageJSON
	runner  []string
	turbo   string
	added   []Gate
	blocked map[string]string
}

func (b *ciGateBuilder) have(name string) bool {
	match := func(g Gate) bool { return g.Name == name }
	return slices.ContainsFunc(b.proj.Gates, match) || slices.ContainsFunc(b.added, match)
}

func (b *ciGateBuilder) applyEnv(name string, env map[string]string) {
	apply := func(gates []Gate) {
		for i := range gates {
			if gates[i].Name != name {
				continue
			}
			if gates[i].Env == nil {
				gates[i].Env = maps.Clone(env)
				continue
			}
			for k, v := range env {
				if _, set := gates[i].Env[k]; !set {
					gates[i].Env[k] = v
				}
			}
		}
	}
	apply(b.proj.Gates)
	apply(b.added)
}

func (b *ciGateBuilder) add(name string, argv []string, st ciStep, via string) {
	if slices.Contains(declaredNames, name) || b.have(name) {
		if st.blocked == "" {
			b.applyEnv(name, st.env)
		}
		return
	}
	if st.blocked != "" {
		if _, seen := b.blocked[name]; !seen {
			b.blocked[name] = "CI step `" + st.run + "` (" + st.where + ") is not run: " + st.blocked
		}
		return
	}
	b.added = append(b.added, Gate{
		Name:     name,
		Argv:     argv,
		Source:   "CI step `" + st.run + "` (" + st.where + ")" + via,
		Serial:   true,
		Declared: true,
		Env:      st.env,
	})
}

func (b *ciGateBuilder) expand(script string, st ciStep, seen []string) {
	body, ok := b.pkg.Scripts[script]
	if !ok || slices.Contains(seen, script) {
		return
	}
	// An aggregate gate declined is one whose roles are already gates;
	// what it runs beyond them is what is left to cover.
	rest, earlier, whole := aggregateRest(body)
	if !slices.Contains(aggregateNames, script) || b.have(script) || whole {
		via := ""
		if len(seen) > 0 {
			via = ", " + packageSource + script
		}
		b.add(script, append(slices.Clone(b.runner), script), st, via)
		return
	}
	seen = append(seen, script)
	if len(rest) > 0 {
		b.add(script, []string{"sh", "-c", strings.Join(rest, " && ")}, st, ", "+packageSource+script)
		for i := range b.added {
			if b.added[i].Name == script {
				b.added[i].Needs = b.knownNeeds(earlier)
				break
			}
		}
	}
	segs, _ := andChain(body)
	for _, seg := range segs {
		c, ok := parseRun(seg)
		if !ok {
			continue
		}
		b.addTasks(c, st)
		if name := c.scriptName(); name != "" {
			b.expand(name, st, seen)
		}
	}
}

// aggregateRest is what an aggregate script runs that is not another script
// or a turbo task: those parts are gates of their own, since nothing else
// covers them. whole is true when the body is that one command, so the script
// itself is the gate.
func aggregateRest(body string) (rest, earlier []string, whole bool) {
	segs, ok := andChain(body)
	if !ok {
		return []string{body}, nil, true
	}
	var before []string
	for _, seg := range segs {
		if c, ok := parseRun(seg); ok && (c.scriptName() != "" || c.tasks() != nil) {
			if name := c.scriptName(); name != "" {
				before = AppendUnique(before, name)
			}
			for _, task := range c.tasks() {
				before = AppendUnique(before, strings.TrimPrefix(task, "//#"))
			}
			continue
		}
		rest = append(rest, seg)
		for _, name := range before {
			earlier = AppendUnique(earlier, name)
		}
	}
	return rest, earlier, len(segs) == 1 && len(rest) == 1
}

// existingNeeds keeps the names in earlier that are already gates, so a
// leftover does not wait on a turbo task no gate runs.
func existingNeeds(gates []Gate, earlier []string) []string {
	var out []string
	for _, name := range earlier {
		if slices.ContainsFunc(gates, func(g Gate) bool { return g.Name == name }) {
			out = AppendUnique(out, name)
		}
	}
	return out
}

func (b *ciGateBuilder) knownNeeds(earlier []string) []string {
	var out []string
	for _, name := range earlier {
		if b.have(name) {
			out = AppendUnique(out, name)
		}
	}
	return out
}

// AppendUnique appends v to s unless s already holds it.
func AppendUnique(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

func (b *ciGateBuilder) addTasks(c runCall, st ciStep) {
	for _, task := range c.tasks() {
		name := strings.TrimPrefix(task, "//#")
		if b.turbo != "" {
			b.add(name, []string{b.turbo, "run", task}, st, ", turbo task "+task)
		} else if _, ok := b.pkg.Scripts[name]; ok {
			b.add(name, append(slices.Clone(b.runner), name), st, ", "+packageSource+name)
		}
	}
}

// finish adds the collected gates, behind a serial build, and notes the
// blocked ones nothing else covers.
func (b *ciGateBuilder) finish() {
	proj := b.proj
	if len(b.added) > 0 {
		for i := range proj.Gates {
			if proj.Gates[i].Name == "build" && (proj.Gates[i].Declared || !slices.Equal(proj.Gates[i].Argv, goConventionBuild)) {
				proj.Gates[i].Serial = true
			}
		}
		proj.Gates = append(proj.Gates, b.added...)
	}
	var notes []string
	for name, note := range b.blocked {
		if !b.have(name) {
			notes = append(notes, note)
		}
	}
	slices.Sort(notes)
	proj.Notes = append(proj.Notes, notes...)
}

// ciScriptSteps reads every push or pull-request workflow for steps that run
// one package script at the repository root. Textual, like every other
// manifest read here: indentation is all a workflow's structure needs.
func ciScriptSteps(root string) []ciStep {
	files := WorkflowFiles(root)
	var steps []ciStep
	for _, file := range files {
		data, err := readSmall(file)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		if !triggersOnPush(lines) {
			continue
		}
		jobs, ok := topLevel(lines, "jobs")
		if !ok {
			continue
		}
		// Workflow-level env and defaults apply to every job beneath them.
		var env map[string]string
		if i, ok := topLevel(lines, "env"); ok {
			env = mapping(lines, i)
		}
		if i, ok := topLevel(lines, "defaults"); ok && strings.Contains(strings.Join(lines[i:blockEnd(lines, i)], "\n"), "working-directory:") {
			continue
		}
		for name, job := range children(lines, jobs) {
			steps = append(steps, jobSteps(lines, job, filepath.Base(file)+" job "+name, env)...)
		}
	}
	return append(steps, azureScriptSteps(root)...)
}

var azureStepKey = regexp.MustCompile(`^(\s*(?:-\s+)?)(?:script|bash):`)

// azureScriptSteps reads the `script:` and `bash:` steps of every Azure
// pipeline that runs on a push, by renaming those keys to the `run:` the
// workflow reader understands.
func azureScriptSteps(root string) []ciStep {
	var steps []ciStep
	for _, file := range azurePipelineFiles(root) {
		data, err := readSmall(file)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		if !azureTriggersOnPush(lines) {
			continue
		}
		for i, line := range lines {
			if strings.TrimSpace(line) != "steps:" {
				continue
			}
			end := i + 1
			for ; end < len(lines); end++ {
				l := lines[end]
				if IsBlankOrComment(l) || Indent(l) > Indent(line) || (Indent(l) == Indent(line) && strings.HasPrefix(l[Indent(l):], "- ")) {
					continue
				}
				break
			}
			for _, item := range listItems(lines, i, end) {
				step := slices.Clone(lines[item[0]:item[1]])
				for k := range step {
					step[k] = azureStepKey.ReplaceAllString(step[k], "${1}run:")
					step[k] = strings.Replace(step[k], "workingDirectory:", "working-directory:", 1)
				}
				if st, ok := scriptStepOf(step, filepath.Base(file)+" steps", "", nil); ok {
					steps = append(steps, st)
				}
			}
		}
	}
	return steps
}

// azureTriggersOnPush reports whether a pipeline runs on a push. Azure
// triggers on every push to every branch unless `trigger: none` says not to.
func azureTriggersOnPush(lines []string) bool {
	i, ok := topLevel(lines, "trigger")
	if !ok {
		return true
	}
	if _, rest, _ := strings.Cut(lines[i], ":"); unquote(stripComment(strings.TrimSpace(rest))) == "none" {
		return false
	}
	for _, line := range lines[i+1:] {
		if IsBlankOrComment(line) {
			continue
		}
		return strings.TrimSpace(line) != "- none"
	}
	return true
}

// triggersOnPush reports whether a workflow runs on push or pull request, the
// events a local gate stands in for. A manual Lighthouse run or a nightly job
// is not what a push is judged by.
func triggersOnPush(lines []string) bool {
	matched, _ := triggersOn(lines, pushEvents)
	return matched
}

// TriggersOnPush is triggersOnPush for callers outside detection.
func TriggersOnPush(lines []string) bool { return triggersOnPush(lines) }

var pullRequestEvents = []string{"pull_request", "pull_request_target", "merge_group"}

// TriggersOnPullRequest reports whether a workflow runs on a pull request or
// merge group, and whether it declares its events at all.
func TriggersOnPullRequest(lines []string) (matched, hasOn bool) {
	return triggersOn(lines, pullRequestEvents)
}

// triggersOn parses the `on:` block for both questions: whether any of events
// fires the workflow, and whether there is an `on:` key at all.
func triggersOn(lines, events []string) (matched, hasOn bool) {
	inline := regexp.MustCompile(`\b(` + strings.Join(events, "|") + `)\b`)
	i, ok := topLevel(lines, "on")
	if !ok {
		i, ok = topLevel(lines, `"on"`)
	}
	if !ok {
		i, ok = topLevel(lines, `'on'`)
	}
	if !ok {
		return false, false
	}
	if _, rest, _ := strings.Cut(lines[i], ":"); inline.MatchString(stripComment(rest)) {
		return true, true
	}
	keys := maps.Collect(children(lines, i))
	for key, j := range keys {
		if key == "push" && tagOnly(lines, j) && !hasKey(keys, pullRequestEvents[:2]...) {
			continue
		}
		if slices.Contains(events, key) {
			return true, true
		}
	}
	// The block sequence form: `on:` then `- push`.
	for _, line := range lines[i+1:] {
		if IsBlankOrComment(line) {
			continue
		}
		event, item := strings.CutPrefix(strings.TrimSpace(line), "- ")
		if !item {
			break
		}
		if slices.Contains(events, unquote(stripComment(event))) {
			return true, true
		}
	}
	return false, true
}

func hasKey(keys map[string]int, names ...string) bool {
	for _, n := range names {
		if _, ok := keys[n]; ok {
			return true
		}
	}
	return false
}

// tagOnly reports whether the push mapping on line j filters by tags and has
// no branch filter: a release workflow, not what a push is judged by.
func tagOnly(lines []string, j int) bool {
	var tags, branches bool
	for key := range children(lines, j) {
		switch key {
		case "tags", "tags-ignore":
			tags = true
		case "branches", "branches-ignore":
			branches = true
		}
	}
	return tags && !branches
}

// jobSteps returns the script steps of the job whose key sits on line job.
func jobSteps(lines []string, job int, where string, workflowEnv map[string]string) []ciStep {
	env := maps.Clone(workflowEnv)
	if env == nil {
		env = map[string]string{}
	}
	blocked, stepsAt := "", -1
	for key, i := range children(lines, job) {
		switch key {
		case "services":
			blocked = "its job starts service containers"
		case "env":
			maps.Copy(env, mapping(lines, i))
		case "steps":
			stepsAt = i
		case "defaults":
			// A job-wide working-directory is a subdirectory package, which
			// ciPackageGates covers.
			if strings.Contains(strings.Join(lines[i:blockEnd(lines, i)], "\n"), "working-directory:") {
				return nil
			}
		}
	}
	if stepsAt < 0 {
		return nil
	}
	end := blockEnd(lines, stepsAt)
	if blocked == "" && startsServices.MatchString(strings.Join(lines[job:blockEnd(lines, job)], "\n")) {
		blocked = "its job starts services first"
	}

	var out []ciStep
	for _, item := range listItems(lines, stepsAt, end) {
		if st, ok := scriptStepOf(lines[item[0]:item[1]], where, blocked, env); ok {
			out = append(out, st)
		}
	}
	return out
}

// scriptStepOf reads one step of a job, or reports that it runs no package
// script at the root.
func scriptStepOf(lines []string, where, blocked string, jobEnv map[string]string) (ciStep, bool) {
	step := slices.Clone(lines)
	step[0] = strings.Replace(step[0], "- ", "  ", 1)
	if strings.TrimSpace(step[0]) == "-" {
		step[0] = ""
	}
	st := ciStep{where: where, blocked: blocked, env: map[string]string{}}
	skip := false
	for key, i := range children(append([]string{""}, step...), 0) {
		_, value, _ := strings.Cut(step[i-1], ":")
		switch key {
		case "run":
			st.run = stripComment(unquote(strings.TrimSpace(value)))
			// A block scalar's lines are its command; more than one is a
			// shell script, which the anchored step patterns never match.
			if strings.HasPrefix(st.run, "|") || strings.HasPrefix(st.run, ">") {
				var body []string
				for _, line := range step[i:blockEnd(step, i-1)] {
					if !IsBlankOrComment(line) {
						body = append(body, strings.TrimSpace(line))
					}
				}
				st.run = strings.Join(body, "\n")
			}
		case "working-directory":
			skip = true
		case "env":
			maps.Copy(st.env, mapping(step, i-1))
		}
	}
	if skip {
		return st, false
	}
	if m := scriptStep.FindStringSubmatch(strings.Join(yarnRun(strings.Fields(st.run)), " ")); m != nil {
		st.script = m[1]
	} else if m := filteredScriptStep.FindStringSubmatch(st.run); m != nil {
		st.filter, st.script = m[1], m[2]
	} else {
		return st, false
	}
	for k, v := range jobEnv {
		if _, set := st.env[k]; !set {
			st.env[k] = v
		}
	}
	for _, v := range st.env {
		if strings.Contains(v, "${{") && st.blocked == "" {
			st.blocked = "CI supplies it ${{ }} values"
		}
	}
	// The runner sets CI on every step. Playwright's usual
	// reuseExistingServer: !process.env.CI otherwise tests whatever app
	// already holds the port -- another project's dev server passing
	// this project's e2e suite.
	if _, set := st.env["CI"]; !set {
		st.env["CI"] = "true"
	}
	return st, true
}

// workingDirectories lists every working-directory value in a workflow, on a
// step or in a defaults block, wherever the key sits.
func workingDirectories(workflow string) []string {
	var dirs []string
	for line := range strings.SplitSeq(workflow, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		value, ok := strings.CutPrefix(line, "working-directory:")
		if !ok {
			// Azure Pipelines' spelling of the same key.
			value, ok = strings.CutPrefix(line, "workingDirectory:")
		}
		if ok {
			dirs = append(dirs, unquote(stripComment(strings.TrimSpace(value))))
		}
	}
	return dirs
}

// topLevel finds `key:` at column zero.
func topLevel(lines []string, key string) (int, bool) {
	for i, line := range lines {
		if strings.HasPrefix(line, key+":") {
			return i, true
		}
	}
	return 0, false
}

// Indent is the count of leading spaces on a YAML line.
func Indent(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// YAMLStep is the line range of the workflow step containing line i.
func YAMLStep(lines []string, i int) (start, end int, ok bool) {
	start = i
	var di int
	// A deeper dash belongs to a nested list or block scalar.
	lineIndent := Indent(lines[i])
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
		if IsBlankOrComment(line) {
			end++
			continue
		}
		if ind, isDash := yamlDash(line); isDash && ind <= di {
			break
		}
		if Indent(line) <= di {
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

// IsBlankOrComment reports whether a line is empty or only a comment.
func IsBlankOrComment(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.HasPrefix(t, "#")
}

// IsCommentLine reports whether a line is only a YAML or shell comment.
func IsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

// blockEnd is the index just past everything nested under the key on line i.
func blockEnd(lines []string, i int) int {
	base := Indent(lines[i])
	j := i + 1
	for ; j < len(lines); j++ {
		if !IsBlankOrComment(lines[j]) && Indent(lines[j]) <= base {
			break
		}
	}
	return j
}

// entries yields the index of each line in (i, end) that sits at the block's
// own depth, the indent of its first non-blank line.
func entries(lines []string, i, end int) func(func(int) bool) {
	return func(yield func(int) bool) {
		depth := -1
		for j := i + 1; j < end; j++ {
			if IsBlankOrComment(lines[j]) {
				continue
			}
			if depth < 0 {
				depth = Indent(lines[j])
			}
			if Indent(lines[j]) == depth && !yield(j) {
				return
			}
		}
	}
}

// children maps each key directly under line i to its line, in the order a
// range over the returned function visits them.
func children(lines []string, i int) func(func(string, int) bool) {
	return func(yield func(string, int) bool) {
		for j := range entries(lines, i, blockEnd(lines, i)) {
			key, _, ok := strings.Cut(strings.TrimSpace(lines[j]), ":")
			key = unquote(key)
			if ok && yamlKey.MatchString(key) && !yield(key, j) {
				return
			}
		}
	}
}

// listItems returns the [start, end) line range of each `- ` item under line
// i, ending at end.
func listItems(lines []string, i, end int) [][2]int {
	var items [][2]int
	for j := range entries(lines, i, end) {
		if _, ok := yamlDash(lines[j]); ok {
			if n := len(items); n > 0 {
				items[n-1][1] = j
			}
			items = append(items, [2]int{j, end})
		}
	}
	return items
}

// mapping reads the flat `KEY: value` block under line i.
func mapping(lines []string, i int) map[string]string {
	m := map[string]string{}
	for key, j := range children(lines, i) {
		if key == env.ActiveRootsVar {
			continue
		}
		_, value, _ := strings.Cut(lines[j], ":")
		m[key] = unquote(stripComment(strings.TrimSpace(value)))
	}
	return m
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
		if j := strings.IndexByte(v[1:], v[0]); j >= 0 {
			return v[1 : j+1]
		}
	}
	return v
}

// YAMLScalar is a scalar's value with its quotes and trailing comment removed.
func YAMLScalar(v string) string { return unquote(stripComment(v)) }

func stripComment(v string) string {
	if strings.HasPrefix(v, `"`) || strings.HasPrefix(v, "'") {
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

// IsYAML reports whether name is a .yml or .yaml file name.
func IsYAML(name string) bool {
	return strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")
}

// azurePipelines is where Azure DevOps reads a repository's pipelines.
var azurePipelines = filepath.Join(".azuredevops", "pipelines")

// azurePipelineFiles are the paths of root's Azure Pipelines YAML files, sorted.
func azurePipelineFiles(root string) []string {
	entries, _ := os.ReadDir(filepath.Join(root, azurePipelines))
	var files []string
	for _, e := range entries {
		if !e.IsDir() && IsYAML(e.Name()) {
			files = append(files, filepath.Join(root, azurePipelines, e.Name()))
		}
	}
	return files
}

// ciFiles are the files whose steps say what CI runs and where: GitHub
// workflows, then Azure pipelines.
func ciFiles(root string) []string {
	return append(WorkflowFiles(root), azurePipelineFiles(root)...)
}

// WorkflowFiles are the paths of root's .github/workflows YAML files, sorted.
func WorkflowFiles(root string) []string {
	entries, _ := os.ReadDir(filepath.Join(root, ".github", "workflows"))
	var files []string
	for _, e := range entries {
		if !e.IsDir() && IsYAML(e.Name()) {
			files = append(files, filepath.Join(root, ".github", "workflows", e.Name()))
		}
	}
	return files
}

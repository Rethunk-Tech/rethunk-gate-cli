package detect

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// ciTool is a command CI is known to run whose absence from every gate is
// worth saying. The list is fixed on purpose: a command outside it, a project's
// own script included, is ignored, so an arbitrary `run:` line can never raise
// a false alarm.
type ciTool struct {
	name string
	re   *regexp.Regexp
	// coveredBy names other tools whose presence in a gate also covers this
	// one: golangci-lint runs go vet.
	coveredBy []string

	// toolchain is the shadowed-toolchain gate (go, python, rust, dotnet)
	// whose CI presence this command shows.
	toolchain string

	// quiet keeps the tool out of CIGaps: it says which toolchain CI runs,
	// but a project's own `uv run` or `cargo build` is not a gap to name.
	quiet bool
}

var ciTools = []ciTool{
	{name: "go test", re: regexp.MustCompile(`\bgo test\b`), toolchain: "go"},
	{name: "go vet", re: regexp.MustCompile(`\bgo vet\b`), coveredBy: []string{"golangci-lint"}, toolchain: "go"},
	{name: "go build", re: regexp.MustCompile(`\bgo build\b`), toolchain: "go"},
	{name: "go mod tidy", re: regexp.MustCompile(`\bgo mod tidy\b`), toolchain: "go"},
	{name: "go mod verify", re: regexp.MustCompile(`\bgo mod verify\b`)},
	{name: "golangci-lint", re: regexp.MustCompile(`\bgolangci-lint\b`), toolchain: "go"},
	{name: "govulncheck", re: regexp.MustCompile(`\bgovulncheck\b`), toolchain: "go"},
	{name: "gorelease", re: regexp.MustCompile(`\bgorelease\b`), toolchain: "go"},
	{name: "pytest", re: regexp.MustCompile(`\bpytest\b`), toolchain: "python"},
	{name: "ruff", re: regexp.MustCompile(`\bruff\b`), toolchain: "python"},
	{name: "pyrefly", re: regexp.MustCompile(`\bpyrefly\b`), toolchain: "python"},
	{name: "mypy", re: regexp.MustCompile(`\bmypy\b`)},
	{name: "bun test", re: regexp.MustCompile(`\bbun test\b`)},
	{name: "vitest", re: regexp.MustCompile(`\bvitest\b`)},
	{name: "knip", re: regexp.MustCompile(`\bknip\b`)},
	{name: "biome", re: regexp.MustCompile(`\bbiome\b`)},
	{name: "tsc", re: regexp.MustCompile(`\btsc\b`)},
	{name: "cargo test", re: regexp.MustCompile(`\bcargo test\b`), toolchain: "rust"},
	{name: "cargo clippy", re: regexp.MustCompile(`\bcargo clippy\b`), toolchain: "rust"},
	{name: "dotnet build", re: regexp.MustCompile(`\bdotnet build\b`), toolchain: "dotnet"},
	{name: "dotnet test", re: regexp.MustCompile(`\bdotnet test\b`), toolchain: "dotnet"},
	{name: "vsce", re: regexp.MustCompile(`\bvsce\b`)},
	{name: "osv-scanner", re: regexp.MustCompile(`\bosv-scanner\b`)},
	{name: "actionlint", re: regexp.MustCompile(`\bactionlint\b`)},
	{name: "markdownlint-cli2", re: regexp.MustCompile(`\bmarkdownlint-cli2\b`)},
	{name: "shellcheck", re: regexp.MustCompile(`\bshellcheck\b`)},
	// Two words, so `uv run` and `cargo test` do not count as the audit.
	{name: "uv audit", re: regexp.MustCompile(`\buv audit\b`)},
	{name: "cargo audit", re: regexp.MustCompile(`\bcargo audit\b`), toolchain: "rust"},

	// Only a toolchain's evidence, never a gap.
	{name: "uv run", re: regexp.MustCompile(`\buv run\b`), toolchain: "python", quiet: true},
	{name: "cargo build", re: regexp.MustCompile(`\bcargo build\b`), toolchain: "rust", quiet: true},
}

// raceFlag marks a CI `go test` that runs under the race detector, which a gate
// running a plain `go test` does not cover.
var raceFlag = regexp.MustCompile(`(^|\s)-race(=true)?(\s|$)`)

// HasRaceFlag reports whether text carries `-race` as its own word.
func HasRaceFlag(text string) bool { return raceFlag.MatchString(text) }

// ciInvocation is one known tool CI runs, and where.
type ciInvocation struct {
	tool    string
	race    bool
	quiet   bool
	chain   string // the tool's toolchain, empty where it names none
	command string
	file    string
	line    int
}

var runKey = regexp.MustCompile(`^(\s*)(?:-\s+)?run:\s*(.*)$`)

// azureRunKey is an Azure Pipelines shell step. The dash is part of the
// indent so the sibling keys that follow a block (displayName, which often
// names tools) are not read as its body. Only in a pipeline file: a GitHub
// `script:` is an action input holding JavaScript.
var azureRunKey = regexp.MustCompile(`^(\s*(?:-\s+)?)(?:script|bash):\s*(.*)$`)

// shellSeparators split one `run:` line into the commands it chains.
var shellSeparators = regexp.MustCompile(`&&|\|\||;|\|`)

// ciInvocations reads the `run:` steps of every workflow under root, textually, like
// every other manifest read here, and returns the known tools they invoke.
func ciInvocations(ctx context.Context, root string) []ciInvocation {
	var steps []ciInvocation
	eachCIRunLine(ctx, root, func(file string, number int, line string) {
		steps = append(steps, invocationsIn(line, file, number)...)
	})
	return steps
}

// runKeyFor is the pattern that opens a shell step in the CI file at rel.
func runKeyFor(rel string) *regexp.Regexp {
	if strings.HasPrefix(rel, filepath.ToSlash(azurePipelines)+"/") {
		return azureRunKey
	}
	return runKey
}

// eachCIRunLine calls visit with every line of shell a workflow's `run:` step
// holds, and where it sits. A block scalar yields its body lines; a one-line
// step yields its command.
func eachCIRunLine(ctx context.Context, root string, visit func(file string, number int, line string)) {
	files := ciFiles(root)
	for _, file := range files {
		rel, _ := filepath.Rel(root, file)
		rel = filepath.ToSlash(rel)
		runKey := runKeyFor(rel)
		// Read and split rather than scan: a generated or minified workflow
		// can carry one line past bufio.Scanner's cap, and a truncated scan
		// loses every `run:` after it without saying so -- exactly where
		// doctor's authority rests on having read the file.
		data, err := readSmall(file)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for i := 0; i < len(lines); i++ {
			m := runKey.FindStringSubmatch(lines[i])
			if m == nil {
				for _, command := range sharedActionCommands(ctx, root, lines, i) {
					visit(rel, i+1, command)
				}
				continue
			}
			// The key's own column: a `- run:` item's siblings sit at the
			// key, not at the dash.
			keyIndent := len(lines[i]) - len(strings.TrimLeft(lines[i], " \t-"))
			body := stripComment(strings.TrimSpace(m[2]))
			dead := stepNeverRuns(ctx, root, lines, i)
			visit := visit
			if dead {
				visit = func(string, int, string) {}
			}
			if strings.HasPrefix(body, "|") || strings.HasPrefix(body, ">") {
				for j := i + 1; j < len(lines); j++ {
					if strings.TrimSpace(lines[j]) != "" && Indent(lines[j]) <= keyIndent {
						break
					}
					visit(rel, j+1, lines[j])
					i = j
				}
				continue
			}
			visit(rel, i+1, unquote(body))
		}
	}
}

// actionInput is one gate input of a shared setup action: the command its step
// runs, and whether the step runs when the caller leaves the input unset.
type actionInput struct {
	name    string
	command string
	on      bool
}

// sharedActionInputs are the gates the fleet's shared setup actions run inside
// themselves, which no `run:` line of the calling workflow shows.
var sharedActionInputs = map[string][]actionInput{
	"setup-go": {
		{name: "run-test", command: "go test ./..."},
		{name: "run-test-race", command: "go test -race ./..."},
		{name: "run-windows-compile", command: "GOOS=windows go test -exec=true ./...", on: true},
		{name: "run-lint", command: "golangci-lint run"},
		{name: "run-fmt", command: "golangci-lint fmt --diff"},
		{name: "run-govulncheck", command: "govulncheck ./...", on: true},
		{name: "run-gorelease", command: "gorelease"},
	},
	"setup-python": {
		{name: "run-ruff", command: "ruff check"},
		{name: "run-ruff-format", command: "ruff format --check"},
		{name: "run-audit", command: "uv audit --locked"},
		{name: "run-test", command: "uv run pytest"},
	},
	"setup-rust": {
		{name: "run-clippy", command: "cargo clippy --locked --all-targets -- -D warnings"},
		{name: "run-fmt", command: "cargo fmt --all -- --check"},
		{name: "run-test", command: "cargo test --locked --all-targets"},
		{name: "run-audit", command: "cargo audit"},
	},
	"setup-bun": {
		{name: "run-test", command: "bun test"},
	},
}

var (
	sharedActionUse = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*["']?(?i:Rethunk-Tech/gh-actions)/(setup-[a-z]+)@`)
	actionInputKey  = regexp.MustCompile(`^\s*([a-z-]+):\s*(.*)$`)
)

// sharedActionCommands returns the commands the shared setup action lines[i]
// uses runs for the inputs its step sets, or leaves at a default that is on.
// An input set to anything but "false" counts: an expression runs somewhere.
func sharedActionCommands(ctx context.Context, root string, lines []string, i int) []string {
	m := sharedActionUse.FindStringSubmatch(lines[i])
	if m == nil || stepNeverRuns(ctx, root, lines, i) {
		return nil
	}
	isItem := func(j int) bool { return strings.HasPrefix(strings.TrimSpace(lines[j]), "- ") }
	keys := Indent(lines[i])
	if isItem(i) {
		keys += 2
	}
	start := i
	for start > 0 && !isItem(start) {
		start--
	}
	set := map[string]string{}
	for j := start + 1; j < len(lines); j++ {
		if IsBlankOrComment(lines[j]) {
			continue
		}
		if Indent(lines[j]) < keys {
			break
		}
		if in := actionInputKey.FindStringSubmatch(lines[j]); in != nil && Indent(lines[j]) > keys {
			set[in[1]] = unquote(stripComment(strings.TrimSpace(in[2])))
		}
	}
	// The action's default-on gates skip a caller with no module where
	// go-version-file points, such as a job that only installs Go tools.
	versionFile := set["go-version-file"]
	if versionFile == "" {
		versionFile = "go.mod"
	}
	module := Exists(filepath.Join(root, filepath.FromSlash(path.Dir(versionFile)), "go.mod"))
	var commands []string
	for _, in := range sharedActionInputs[m[1]] {
		value, given := set[in.name]
		if (given && value != "false") || (!given && in.on && module) {
			commands = append(commands, in.command)
		}
	}
	return commands
}

// invocationsIn returns the known tools one line of shell invokes.
func invocationsIn(line, file string, number int) []ciInvocation {
	if strings.Contains(line, "${{") || IsCommentLine(line) {
		return nil
	}
	var steps []ciInvocation
	for _, command := range shellSeparators.Split(line, -1) {
		command = strings.TrimSpace(command)
		if command == "" || strings.HasPrefix(command, "echo ") || strings.HasPrefix(command, "printf ") {
			continue
		}
		for _, tool := range ciTools {
			if tool.re.MatchString(command) {
				steps = append(steps, ciInvocation{
					tool: tool.name, quiet: tool.quiet, chain: tool.toolchain, race: tool.name == "go test" && raceFlag.MatchString(command),
					command: command, file: file, line: number,
				})
			}
		}
	}
	return steps
}

// makeInvocation matches `make <target>` inside a command, including a chain
// of them under sh -c.
var makeInvocation = regexp.MustCompile(`\bmake\s+(?:-\S+\s+)*([a-zA-Z][a-zA-Z0-9_-]*)`)

// GateCommandText is everything a gate runs that can be read without running
// it, for CIGaps: its command, its source, the recipes of every make target it
// names, read from the Makefile in dir (root when dir is empty), and the lines
// of the script it runs.
func GateCommandText(root, dir string, argv []string, source string) string {
	where := root
	if dir != "" {
		where = dir
		if !filepath.IsAbs(dir) {
			where = filepath.Join(root, dir)
		}
	}
	var text strings.Builder
	text.WriteString(gateText(where, Gate{Argv: argv, Source: source}))
	for _, m := range makeInvocation.FindAllStringSubmatch(shellJoin(argv), -1) {
		text.WriteString("\n" + makeRecipes(where, m[1]))
	}
	command := shellJoin(argv)
	if len(argv) == 3 && argv[0] == "sh" && argv[1] == "-c" {
		command = argv[2]
	}
	if lines, ok := ScriptLines(where, Step{Text: command}); ok {
		for _, line := range lines {
			text.WriteString("\n" + strings.Join(line, " "))
		}
	}
	return text.String()
}

// CIGaps names each known tool a workflow runs that none of the gates does,
// as one warning per tool at its first occurrence. gateTexts is the text of
// every gate that will run (GateCommandText for each). A tool counts as run
// when its name appears in any of them, so a gate that wraps it in a script
// the gate can read is credited, and one it cannot read (a turbo task, where
// the workspace packages' scripts are the readable part) is credited through
// those scripts. A tool nothing mentions is the finding.
func CIGaps(ctx context.Context, root string, gateTexts []string) []string {
	steps := ciInvocations(ctx, root)
	if len(steps) == 0 {
		return nil
	}
	text := strings.Join(gateTexts, "\n")
	if slices.ContainsFunc(gateTexts, func(t string) bool { return strings.Contains(t, "turbo") }) {
		text += "\n" + workspaceScripts(root)
	}
	var warnings []string
	seen := map[string]bool{}
	for _, step := range steps {
		if step.quiet {
			continue
		}
		key := step.tool
		if step.race {
			key += " -race"
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if gateCovers(step, text) {
			continue
		}
		what := step.tool
		if step.race {
			what += " -race"
		}
		warnings = append(warnings, fmt.Sprintf("CI runs `%s` (%s:%d), but no gate runs %s", step.command, step.file, step.line, what))
	}
	return warnings
}

// gateCovers reports whether text, every gate's readable command, runs the
// tool step names.
func gateCovers(step ciInvocation, text string) bool {
	for _, tool := range ciTools {
		if tool.name != step.tool {
			continue
		}
		if step.race && !runsRaced(tool.re, text) {
			return false
		}
		if tool.re.MatchString(text) {
			return true
		}
		for _, other := range tool.coveredBy {
			if strings.Contains(text, other) {
				return true
			}
		}
	}
	return false
}

// workspaceScripts is the text of the root package.json and of every package
// matching its workspaces globs (or pnpm-workspace.yaml's), for a turbo gate
// whose real commands live in the packages. A package.json outside the globs
// is not part of the turbo graph and earns no credit.
func workspaceScripts(root string) string {
	files := []string{filepath.Join(root, "package.json")}
	globs := workspaceGlobs(root)
	if len(globs) > 0 {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() || p == root {
				return nil //nolint:nilerr // an unreadable directory is simply not credited
			}
			// The only names a workspace glob cannot mean: packages/build is a package.
			if d.Name() == "node_modules" || d.Name() == ".git" {
				return filepath.SkipDir
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if !workspaceReachable(globs, rel) {
				return filepath.SkipDir
			}
			if workspaceMatch(globs, rel) {
				files = append(files, filepath.Join(p, "package.json"))
			}
			return nil
		})
	}
	var b strings.Builder
	for _, f := range files {
		if data, err := readSmall(f); err == nil {
			b.Write(data)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// workspaceMatch reports whether dir is in the workspace: some positive glob
// matches it and no `!` glob does.
func workspaceMatch(globs []string, dir string) bool {
	in := false
	for _, g := range globs {
		neg := strings.HasPrefix(g, "!")
		g = strings.Trim(strings.TrimPrefix(g, "!"), "/")
		g = strings.TrimPrefix(g, "./")
		if (neg || !in) && globSegments(strings.Split(g, "/"), strings.Split(dir, "/")) {
			in = !neg
		}
	}
	return in
}

// workspaceReachable reports whether dir or a directory below it could match a
// positive glob, so the walk never descends a tree no workspace names.
func workspaceReachable(globs []string, dir string) bool {
	for _, g := range globs {
		if !strings.HasPrefix(g, "!") && globPrefix(strings.Split(strings.TrimPrefix(strings.Trim(g, "/"), "./"), "/"), strings.Split(dir, "/")) {
			return true
		}
	}
	return false
}

// globPrefix reports whether parts can begin a path that pat matches.
func globPrefix(pat, parts []string) bool {
	switch {
	case len(parts) == 0:
		return true
	case len(pat) == 0:
		return false
	case pat[0] == "**":
		return true
	}
	ok, _ := path.Match(pat[0], parts[0])
	return ok && globPrefix(pat[1:], parts[1:])
}

// globSegments matches path segments against pattern segments, `**` standing
// for any number of directories (none included).
func globSegments(pat, parts []string) bool {
	if len(pat) == 0 {
		return len(parts) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(parts); i++ {
			if globSegments(pat[1:], parts[i:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	ok, _ := path.Match(pat[0], parts[0])
	return ok && globSegments(pat[1:], parts[1:])
}

// workspaceGlobs reads the workspace patterns, `!` exclusions included, from package.json
// (an array or {packages: [...]}) and pnpm-workspace.yaml's packages list.
func workspaceGlobs(root string) []string {
	var globs []string
	if data, err := readSmall(filepath.Join(root, "package.json")); err == nil {
		var pkg struct {
			Workspaces json.RawMessage `json:"workspaces"`
		}
		var list []string
		var obj struct {
			Packages []string `json:"packages"`
		}
		if json.Unmarshal(data, &pkg) == nil {
			if json.Unmarshal(pkg.Workspaces, &list) == nil {
				globs = append(globs, list...)
			} else if json.Unmarshal(pkg.Workspaces, &obj) == nil {
				globs = append(globs, obj.Packages...)
			}
		}
	}
	if data, err := readSmall(filepath.Join(root, "pnpm-workspace.yaml")); err == nil {
		inPackages := false
		for line := range strings.SplitSeq(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "packages:"):
				inPackages = true
			case inPackages && strings.HasPrefix(trimmed, "- "):
				globs = append(globs, strings.Trim(strings.TrimSpace(trimmed[2:]), `"'`))
			case inPackages && !IsBlankOrComment(trimmed):
				inPackages = false
			}
		}
	}
	return globs
}

// runsRaced reports whether one command in text matches tool and carries
// -race: the flag on an unrelated command does not make a plain `go test`
// race-checked.
func runsRaced(tool *regexp.Regexp, text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		for _, command := range shellSeparators.Split(line, -1) {
			if tool.MatchString(command) && raceFlag.MatchString(command) {
				return true
			}
		}
	}
	return false
}

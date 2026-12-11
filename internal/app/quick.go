package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

var defaultQuickGates = []string{"format", "lint", "typecheck", "shell", "workflows", "markdown"}

const quickHelp = `usage: gate [-C <path>] [flags] quick [--all]

Runs format (write mode where the formatter has one), lint, typecheck, shell,
workflows and markdown, in that order, scoped to files changed vs HEAD (staged,
unstaged, untracked). Skips test, build, knip, vuln and e2e.

--all runs those gates over the whole project. .gate.toml [quick] gates names
a different set. Same one-line verdict and log as a normal run.

Full reference: docs/USAGE.md
`

// quickRoles is the roles a quick run selects. A format role also selects a
// gate named fmt, the fleet's more common spelling.
func quickRoles(cfg config.Config) []string {
	roles := slices.Clone(defaultQuickGates)
	if cfg.HasQuick {
		roles = slices.Clone(cfg.Quick)
	}
	if i := slices.Index(roles, "format"); i >= 0 && !slices.Contains(roles, "fmt") {
		roles = slices.Insert(roles, i+1, "fmt")
	}
	return roles
}

// quickRoleWords is "format, lint or typecheck" for the roles a quick run
// selects, leaving out fmt, which is only format's other spelling.
func quickRoleWords(roles []string) string {
	words := slices.DeleteFunc(slices.Clone(roles), func(r string) bool { return r == "fmt" })
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " or " + words[len(words)-1]
}

// ensureQuickFormat adds a format gate derived from the lint gate. probe
// allows running the project's golangci-lint to learn its version.
func ensureQuickFormat(e env.Env, probe bool, gates []gateSpec) []gateSpec {
	for i := range gates {
		if gates[i].role == "format" {
			gates[i].argv = writeModeArgv(gates[i].argv)
			gates[i].display = strings.Join(gates[i].argv, " ")
			return gates
		}
	}
	for i, g := range gates {
		if g.role != "lint" {
			continue
		}
		argv, ok := formatFromLint(e, probe, g.argv)
		if !ok {
			continue
		}
		format := g
		format.role = "format"
		format.argv = argv
		format.display = strings.Join(argv, " ")
		// Directly before lint, so lint's needs stay ahead of both.
		return slices.Insert(gates, i, format)
	}
	return gates
}

func formatFromLint(e env.Env, probe bool, argv []string) ([]string, bool) {
	switch {
	case argvHas(argv, "biome"), argvHas(argv, "ruff"), argvHas(argv, "gofmt"):
		return writeModeArgv(argv), true
	case argvHas(argv, "golangci-lint"):
		// v2 formats with the formatters the project configured (gofumpt,
		// goimports); v1 has no fmt, so plain gofmt is all there is.
		if i := slices.Index(argv, "run"); i > 0 && probe && golangciV2(e, argv[:i]) {
			return append(slices.Clone(argv[:i]), "fmt", "."), true
		}
		return []string{"gofmt", "-w", "."}, true
	}
	return nil, false
}

// golangciV2 reports whether the golangci-lint that prefix invokes is v2.
var golangciV2 = func(e env.Env, prefix []string) bool {
	out, err := e.Command(context.Background(), prefix[0], append(slices.Clone(prefix[1:]), "--version")...).Output()
	return err == nil && strings.Contains(string(out), "version 2.")
}

func writeModeArgv(argv []string) []string {
	out := slices.Clone(argv)
	switch {
	case argvHas(out, "biome"):
		if !slices.Contains(out, "--write") {
			out = insertAfter(out, []string{"check", "format", "ci"}, "--write")
		}
	case argvHas(out, "ruff") && slices.Contains(out, "check"):
		out[slices.Index(out, "check")] = "format"
	case argvHas(out, "ruff") && slices.Contains(out, "format"):
		out = slices.DeleteFunc(out, func(s string) bool { return s == "--check" || s == "--diff" })
	case argvHas(out, "dotnet") && slices.Contains(out, "format"):
		out = slices.DeleteFunc(out, func(s string) bool { return s == "--verify-no-changes" })
	case argvHas(out, "gofmt"):
		if !slices.Contains(out, "-w") {
			out = slices.Insert(out, 1, "-w")
		}
	case argvHas(out, "golangci-lint") && slices.Contains(out, "fmt"):
		out = slices.DeleteFunc(out, func(s string) bool { return s == "--diff" })
	case argvHas(out, "cargo") && slices.Contains(out, "fmt"):
		out = slices.DeleteFunc(out, func(s string) bool { return s == "--check" })
	}
	return out
}

func scopeQuick(gates []gateSpec, files []string, all bool) []gateSpec {
	if all {
		return gates
	}
	var out []gateSpec
	for _, g := range gates {
		scoped, skip := scopeGate(g, files)
		if skip {
			continue
		}
		out = append(out, scoped)
	}
	return out
}

func scopeGate(g gateSpec, files []string) (gateSpec, bool) {
	// Changed files are named from the project root; a gate that runs in a
	// subdirectory sees only the ones under it, named from there.
	if g.hasDir && g.root != "" && g.dir != g.root {
		files = filesUnder(g.root, g.dir, files)
		if len(files) == 0 {
			return g, true
		}
	}
	switch quickTool(g.argv) {
	case "biome":
		matched := filterExt(files, biomeExt)
		if len(matched) == 0 {
			return g, true
		}
		g.argv = scopedArgv(g.argv, "--no-errors-on-unmatched", matched)
	case "ruff":
		matched := filterExt(files, []string{".py", ".pyi"})
		if len(matched) == 0 {
			return g, true
		}
		g.argv = scopedArgv(g.argv, "--force-exclude", matched)
	case "gofmt":
		matched := filterExt(files, []string{".go"})
		if len(matched) == 0 {
			return g, true
		}
		g.argv = replacePathArgs(g.argv, matched)
	case "golangci":
		matched := filterExt(files, []string{".go"})
		if len(matched) == 0 {
			return g, true
		}
		if slices.Contains(g.argv, "fmt") {
			g.argv = replacePathArgs(g.argv, matched)
		} else if !slices.Contains(g.argv, "--new-from-rev=HEAD") {
			g.argv = insertAfter(g.argv, []string{"run"}, "--new-from-rev=HEAD")
		}
	case "cargofmt":
		// cargo fmt takes no paths; only whether any Rust changed.
		if len(filterExt(files, []string{".rs"})) == 0 {
			return g, true
		}
		return g, false
	case "dotnet":
		return scopeDotnet(g, files)
	case "tsc":
		// A type check has no input in a change that touches no TS, JS or JSON
		// (tsconfig is JSON); anything else it reads stays whole-project.
		return g, len(filterExt(files, []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".json", ".jsonc"})) == 0
	case "shellcheck":
		return scopeShellcheck(g, files)
	case "workflows":
		return g, !slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(f, ".github/workflows/") })
	case "markdown":
		return scopeMarkdown(g, files)
	default:
		// go vet, and anything else the tool cannot take paths for
		// stay whole-project.
		return g, false
	}
	g.display = strings.Join(g.argv, " ")
	return g, false
}

// scopeDotnet skips dotnet format unless a file it reads changed; --include
// narrows what it touches to the changed sources.
func scopeDotnet(g gateSpec, files []string) (gateSpec, bool) {
	inputs := []string{".cs", ".fs", ".vb", ".csproj", ".fsproj", ".vbproj", ".editorconfig"}
	if len(filterExt(files, inputs)) == 0 {
		return g, true
	}
	if matched := filterExt(files, []string{".cs", ".fs", ".vb"}); len(matched) > 0 && !slices.Contains(g.argv, "--include") {
		g.argv = append(slices.Clone(g.argv), append([]string{"--include"}, matched...)...)
		g.display = strings.Join(g.argv, " ")
	}
	return g, false
}

// scopeShellcheck keeps the changed scripts among those named after `--`.
func scopeShellcheck(g gateSpec, files []string) (gateSpec, bool) {
	i := slices.Index(g.argv, "--")
	if i < 0 {
		return g, false
	}
	var matched []string
	for _, f := range g.argv[i+1:] {
		if slices.Contains(files, filepath.ToSlash(filepath.Clean(f))) {
			matched = append(matched, f)
		}
	}
	if len(matched) == 0 {
		return g, true
	}
	g.argv = append(slices.Clone(g.argv[:i+1]), matched...)
	g.display = strings.Join(g.argv, " ")
	return g, false
}

// scopeMarkdown swaps the all-files glob for the changed .md files. A config
// that sets globs runs bare and keeps its own selection.
func scopeMarkdown(g gateSpec, files []string) (gateSpec, bool) {
	matched := filterExt(files, []string{".md"})
	if len(matched) == 0 {
		return g, true
	}
	if i := slices.Index(g.argv, "**/*.md"); i >= 0 {
		g.argv = slices.Concat(g.argv[:i:i], matched, g.argv[i+1:])
		g.display = strings.Join(g.argv, " ")
	}
	return g, false
}

var biomeExt = []string{
	".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts",
	".json", ".jsonc", ".css", ".html", ".vue", ".svelte",
}

func quickTool(argv []string) string {
	switch {
	case argvHas(argv, "biome"):
		return "biome"
	case argvHas(argv, "ruff"):
		return "ruff"
	case argvHas(argv, "gofmt"):
		return "gofmt"
	case argvHas(argv, "golangci-lint"):
		return "golangci"
	case argvHas(argv, "cargo") && slices.Contains(argv, "fmt"):
		return "cargofmt"
	case argvHas(argv, "tsc"):
		return "tsc"
	case argvHas(argv, "dotnet") && slices.Contains(argv, "format"):
		return "dotnet"
	case argvHas(argv, "shellcheck"):
		return "shellcheck"
	case len(argv) > 1 && argv[1] == "actions-allowed":
		return "workflows"
	case argvHas(argv, "markdownlint-cli2"):
		return "markdown"
	case argvHas(argv, "vet"):
		return "vet"
	}
	return ""
}

func argvHas(argv []string, name string) bool {
	for _, a := range argv {
		if strings.TrimSuffix(filepath.Base(a), ".exe") == name {
			return true
		}
	}
	return false
}

func insertAfter(argv, markers []string, flag string) []string {
	for i, a := range argv {
		if slices.Contains(markers, a) {
			return slices.Insert(argv, i+1, flag)
		}
	}
	if len(argv) > 0 {
		return slices.Insert(argv, 1, flag)
	}
	return append(argv, flag)
}

func replacePathArgs(argv, files []string) []string {
	out := slices.Clone(argv)
	if n := len(out); n > 0 {
		switch out[n-1] {
		case ".", "./...":
			out = out[:n-1]
		}
	}
	for _, f := range files {
		if strings.HasPrefix(f, "-") {
			f = "./" + f
		}
		out = append(out, f)
	}
	return out
}

// filesUnder is the changed files (named from root) that sit inside dir,
// named relative to it.
func filesUnder(root, dir string, files []string) []string {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	var out []string
	for _, f := range files {
		rel, err := filepath.Rel(dir, filepath.Join(root, filepath.FromSlash(f)))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}

// scopedArgv is argv narrowed to files, with flag so the tool honours its own
// excludes for a file named on the command line.
func scopedArgv(argv []string, flag string, files []string) []string {
	out := replacePathArgs(argv, nil)
	out = detect.AppendUnique(out, flag)
	return replacePathArgs(out, files)
}

func filterExt(files, exts []string) []string {
	var out []string
	for _, f := range files {
		if slices.Contains(exts, strings.ToLower(filepath.Ext(f))) {
			out = append(out, f)
		}
	}
	return out
}

// gitReason is a failed git command's own first stderr line, which says why
// (not a repository, safe.directory); the bare exit status does not.
func gitReason(err error) error {
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		if why, _, _ := strings.Cut(strings.TrimSpace(string(ee.Stderr)), "\n"); why != "" {
			return errors.New(why)
		}
	}
	return err
}

// initialisedGitlinks is the (path, recorded commit) of every submodule in
// the `ls-files --stage` entries that is checked out under dir.
func initialisedGitlinks(dir string, entries []string) [][2]string {
	var out [][2]string
	for _, entry := range entries {
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) < 2 || fields[0] != "160000" {
			continue
		}
		if detect.Exists(filepath.Join(dir, filepath.FromSlash(path), ".git")) {
			out = append(out, [2]string{path, fields[1]})
		}
	}
	return out
}

func changedFiles(ctx context.Context, root string) ([]string, error) {
	if root == "" {
		return nil, nil
	}
	// diff-index, not diff: git diff refreshes the index under .git/index.lock
	// even with GIT_OPTIONAL_LOCKS=0, so it would block a sibling's commit. The
	// price is that a stat-dirty file with unchanged content is listed too.
	e := env.From(ctx)
	git := func(dir string, args ...string) ([]string, error) {
		cmd := e.Command(ctx, "git", append([]string{
			"-C", dir, "-c", "core.fsmonitor=",
		}, args...)...)
		cmd.Env = e.Git("")
		out, err := cmd.Output()
		if err != nil {
			return nil, gitReason(err)
		}
		var files []string
		for name := range strings.SplitSeq(string(out), "\x00") {
			if name != "" {
				files = append(files, filepath.ToSlash(name))
			}
		}
		return files, nil
	}
	seen := map[string]bool{}
	var files []string
	add := func(prefix string, names []string) {
		for _, f := range names {
			if f = prefix + f; !seen[f] {
				seen[f] = true
				files = append(files, f)
			}
		}
	}
	// base is what dir's changes are measured against: HEAD for the project,
	// the commit the parent records for a submodule, so commits the parent has
	// not picked up yet count as changes.
	var list func(dir, prefix, base string) error
	list = func(dir, prefix, base string) error {
		changed, err := git(dir, "diff-index", "-z", "--name-only", "--diff-filter=d", "--relative", base)
		if err != nil {
			return err
		}
		untracked, err := git(dir, "ls-files", "-z", "--others", "--exclude-standard")
		if err != nil {
			return err
		}
		add(prefix, changed)
		add(prefix, untracked)
		// The superproject sees an edit inside a submodule only as its gitlink.
		gitlinks, err := git(dir, "ls-files", "-z", "--stage")
		if err != nil {
			return err
		}
		for _, sm := range initialisedGitlinks(dir, gitlinks) {
			if err := list(filepath.Join(dir, filepath.FromSlash(sm[0])), prefix+sm[0]+"/", sm[1]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := list(root, "", "HEAD"); err != nil {
		return nil, err
	}
	return files, nil
}

func applyQuick(ctx context.Context, gates []gateSpec, cfg config.Config, root string, all, probe bool, stderr io.Writer) []gateSpec {
	gates = slices.Clone(gates)
	hasFormat := slices.ContainsFunc(gates, func(g gateSpec) bool { return g.role == "format" })
	for i := range gates {
		if gates[i].role == "fmt" && !hasFormat {
			gates[i].role = "format"
		}
		gates[i] = resolveQuickTool(gates[i])
	}
	if slices.Contains(quickRoles(cfg), "format") {
		gates = ensureQuickFormat(env.From(ctx), probe, gates)
	}
	var files []string
	if !all {
		var err error
		if files, err = changedFiles(ctx, root); err != nil {
			fmt.Fprintf(stderr, "gate: cannot list changed files (%v); running the full set\n", err)
			all = true
		}
	}
	return scopeQuick(gates, files, all)
}

// resolveQuickTool replaces a gate that runs a scopable tool through a
// package script or an `sh -c` string with the tool's own argv, so scoping and
// write mode see it. Anything it cannot read as one plain command is left as
// it is.
func resolveQuickTool(g gateSpec) gateSpec {
	tokens, viaScript := quickTokens(g)
	var env map[string]string
	for len(tokens) > 1 && assignment.MatchString(tokens[0]) {
		k, v, _ := strings.Cut(tokens[0], "=")
		if env == nil {
			env = maps.Clone(g.env)
			if env == nil {
				env = map[string]string{}
			}
		}
		env[k] = v
		tokens = tokens[1:]
	}
	switch quickTool(tokens) {
	case "biome", "ruff", "gofmt", "golangci", "cargofmt", "tsc":
	default:
		return g
	}
	// A package script runs with node_modules/.bin on PATH; its runner keeps that.
	if viaScript && (tokens[0] == "biome" || tokens[0] == "tsc") {
		if bin, ok := turboBin(g.argv[0], tokens[0]); ok {
			tokens = append([]string{bin}, tokens[1:]...)
		} else {
			tokens = append(slices.Clone(scriptExec[g.argv[0]]), tokens...)
		}
	}
	g.argv = tokens
	g.display = strings.Join(tokens, " ")
	if env != nil {
		g.env = env
	}
	return g
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

var scriptExec = map[string][]string{
	"bun": {"bun", "run"}, "npm": {"npm", "exec", "--"}, "pnpm": {"pnpm", "exec"}, "yarn": {"yarn"},
}

// turboBin is the tool's binary beside turbo's, where turbo runs the script
// directly and no package runner is there to put node_modules/.bin on PATH.
func turboBin(runner, tool string) (string, bool) {
	if filepath.Base(runner) != "turbo" || filepath.Dir(runner) == "." {
		return "", false
	}
	return filepath.Join(filepath.Dir(runner), tool), true
}

// quickTokens is the command a gate's `sh -c` string or package script body
// spells, when that is one plain command.
func quickTokens(g gateSpec) (tokens []string, viaScript bool) {
	if len(g.argv) == 3 && g.argv[0] == "sh" && g.argv[1] == "-c" {
		return plainCommand(g.argv[2]), false
	}
	var script string
	switch {
	case len(g.argv) == 3 && g.argv[1] == "run" && filepath.Base(g.argv[0]) == "turbo":
		script = g.argv[2]
	case len(g.argv) == 2 && g.argv[0] == "make":
		steps, ok := detect.MakeSteps(g.dir, g.argv[1])
		if !ok || len(steps) != 1 {
			return nil, false
		}
		return plainCommand(steps[0]), false
	case len(g.argv) == 3 && g.argv[1] == "run" && slices.Contains([]string{"bun", "npm", "pnpm", "yarn"}, g.argv[0]):
		script = g.argv[2]
	case len(g.argv) == 2 && g.argv[0] == "yarn":
		script = g.argv[1]
	default:
		return nil, false
	}
	pkg, ok := detect.ReadPackageJSON(filepath.Join(g.dir, "package.json"))
	if !ok {
		return nil, false
	}
	return plainCommand(pkg.Scripts[script]), true
}

// plainCommand splits a command with no shell syntax, or returns nil.
func plainCommand(s string) []string {
	f := strings.Fields(s)
	if len(f) == 0 || strings.ContainsAny(s, "&|;<>$`\\\"'(){}*?[]!#") {
		return nil
	}
	// Leading VAR=value words are environment, but a command is still needed after them.
	if i := slices.IndexFunc(f, func(w string) bool { return !assignment.MatchString(w) }); i < 0 {
		return nil
	}
	return f
}

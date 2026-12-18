package detect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// declaredNames are the roles worth looking for in a project's own manifests.
//
// "ci" is deliberately absent. A project writing `make ci` means "run the
// whole pipeline", which is the gates gate is already scheduling -- claiming
// it would run every one of them twice. The convention ladder's workflow
// linter is a different thing entirely and is named "workflows" for that
// reason.
var declaredNames = []string{"build", "typecheck", "lint", "test", "vuln"}

// aggregateNames are the names a project declares to mean "all of the above",
// in the order one is chosen when a project writes several. Every manifest
// reader collects them like any other declaration; Detect picks one and
// decides whether it runs, saying so out loud either way.
//
// More than "ci" because the fleet does not agree on the word: `verify` and `check` are as common, and a repository whose
// only aggregate was `check` had gate running one half of `check: lint` and
// silently skipping the other -- a pass covering something nothing ran.
//
// "all" is deliberately absent. By convention it is the default build target,
// not a verification pipeline, so a project with no recognised roles would
// have gate run a build and call it the whole check.
var aggregateNames = []string{"ci", "check", "verify", "validate"}

// collectedNames is what a manifest reader looks for. declaredNames stays the
// roles alone: the aggregate is not one, never reaches gateOrder, and is
// pulled back out by Detect once the rest of the project is known.
var collectedNames = append(slices.Clone(declaredNames), aggregateNames...)

// Source prefixes, so the shadow rule in Detect can tell a turbo task from
// the package script it orchestrates without re-deriving either string.
const (
	turboSource   = "turbo.json task "
	packageSource = "package.json scripts."
)

// Detect is the only caller of these readers. Readers that need project state
// receive Detect's project; readers that only inspect files take the minimal
// paths they need.

// makeRuleHead reads one Makefile line that is not a recipe as a rule head,
// `targets: prerequisites [; recipe]`. Targets are read textually rather than
// by asking make: this must never run anything, and `make -p` would evaluate
// the file. An assignment (`FOO:=bar`, `FOO::=bar`), a comment and a line with
// no colon are no rule.
func makeRuleHead(line string) (targets []string, prereqs string, ok bool) {
	head, rest, found := strings.Cut(line, ":")
	if !found || strings.ContainsAny(head, "=#$") || strings.TrimSpace(head) == "" {
		return nil, "", false
	}
	rest = strings.TrimPrefix(rest, ":")
	if strings.HasPrefix(rest, "=") {
		return nil, "", false
	}
	prereqs, _, _ = strings.Cut(rest, ";")
	return strings.Fields(head), prereqs, true
}

// makefileName is the file make reads for root: GNUmakefile, then makefile,
// then Makefile, which is make's own precedence.
func makefileName(root string) (string, bool) {
	for _, name := range []string{"GNUmakefile", "makefile", "Makefile"} {
		if Exists(filepath.Join(root, name)) {
			return name, true
		}
	}
	return "", false
}

// makefileGates reads targets a project declares in its makefile.
//
// These outrank everything else. A makefile target that exists is a deliberate
// wrapper -- rgit's own `make test` adds coverage flags the bare `go test`
// convention would miss -- so honouring it is the difference between running
// the project's pipeline and running one that merely resembles it.
func makefileGates(ctx context.Context, root string) []Gate {
	declared := makefileTargets(ctx, root)
	var gates []Gate
	for _, name := range collectedNames {
		if !declared[name] {
			continue
		}
		gates = append(gates, Gate{
			Name:     name,
			Argv:     []string{"make", name},
			Source:   "Makefile target " + name,
			Declared: true,
		})
	}
	plain, browser := fallbackTests(ctx, root, false, nil)
	return append(gates, fallbackTestGates("Makefile targets ", plain, browser, func(n string) string {
		return "make " + shellJoin([]string{n})
	})...)
}

// fallbackTests are the test-like scripts (fromPackage) or Makefile targets
// that stand in for the test role when the project declares no plain `test`
// anywhere, split into the ones a default run takes and the browser, watch or
// update ones it must not. With a plain test they stay unreached and noted.
func fallbackTests(ctx context.Context, root string, fromPackage bool, runner []string) (plain, browser []string) {
	pkg, _ := readPackage(ctx, filepath.Join(root, "package.json"))
	targets := makefileTargets(ctx, root)
	if _, ok := pkg.Scripts["test"]; ok || targets["test"] {
		return nil, nil
	}
	for _, n := range unreachedTests(ctx, root) {
		// A script wins over a same-named target, so a Makefile never repeats it.
		if _, isScript := pkg.Scripts[n]; isScript != fromPackage {
			continue
		}
		var away bool
		if fromPackage {
			away = IsE2E(root, n, append(slices.Clone(runner), n))
		} else {
			_, recipes := makeClosureContext(ctx, root, n)
			away = runsE2E(recipes, pkg.Scripts, nil)
		}
		if away || slices.ContainsFunc(nameWords(n), func(w string) bool { return slices.Contains(nonDefaultTestWords, w) }) {
			browser = append(browser, n)
		} else {
			plain = append(plain, n)
		}
	}
	return plain, browser
}

// nonDefaultTestWords mark a test-like name that needs a browser, a watcher or
// a snapshot rewrite, none of which belongs in a default run.
var nonDefaultTestWords = []string{"e2e", "integration", "browser", "playwright", "watch", "update"}

// nameWords splits a script or target name into its lowercase words.
func nameWords(name string) []string {
	return strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// fallbackTestGates is the test gate over plain and a test:e2e gate over
// browser, each running its names in order. cmd renders one name's command.
func fallbackTestGates(what string, plain, browser []string, cmd func(string) string) []Gate {
	var gates []Gate
	for _, set := range []struct {
		name  string
		names []string
	}{{"test", plain}, {"test:e2e", browser}} {
		if len(set.names) == 0 {
			continue
		}
		cmds := make([]string, len(set.names))
		for i, n := range set.names {
			cmds[i] = cmd(n)
		}
		gates = append(gates, fallbackTestGate(set.name, what, set.names, cmds))
	}
	return gates
}

func fallbackTestGate(name, what string, names, cmds []string) Gate {
	g := Gate{Name: name, Source: what + strings.Join(names, ", ") + " (no plain test)", Declared: true}
	if len(cmds) == 1 {
		g.Argv = strings.Fields(cmds[0])
		return g
	}
	g.Summary = strings.Join(cmds, " && ")
	g.Argv = []string{"sh", "-c", g.Summary}
	return g
}

// makefileTargets are the targets the Makefile at root declares.
func makefileTargets(ctx context.Context, root string) map[string]bool {
	m, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo)
	if m == nil {
		return readMakefileTargets(root)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, hit := m.makes[root]; hit {
		return t
	}
	t := readMakefileTargets(root)
	m.makes[root] = t
	return t
}

func readMakefileTargets(root string) map[string]bool {
	declared := map[string]bool{}
	name, ok := makefileName(root)
	if !ok {
		return declared
	}
	data, err := readSmall(filepath.Join(root, name))
	if err != nil {
		return declared
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(string(data), "\\\n", " "), "\n") {
		if strings.HasPrefix(line, "\t") {
			continue
		}
		targets, _, _ := makeRuleHead(line)
		for _, t := range targets {
			declared[t] = true
		}
	}
	return declared
}

// unreachedTests are the package scripts and Makefile targets at root that are
// named like tests but are not a role, so no gate runs them: a full pass
// would otherwise say nothing about them. A script a role's own script
// mentions is reached through it.
func unreachedTests(ctx context.Context, root string) []string {
	var names []string
	var reached strings.Builder
	pkg, _ := readPackage(ctx, filepath.Join(root, "package.json"))
	for name, body := range pkg.Scripts {
		if slices.Contains(collectedNames, name) {
			reached.WriteString(body + "\n")
		}
	}
	for name := range pkg.Scripts {
		names = append(names, name)
	}
	for name := range makefileTargets(ctx, root) {
		names = append(names, name)
		if slices.Contains(collectedNames, name) {
			targets, recipes := makeClosureContext(ctx, root, name)
			reached.WriteString(strings.Join(targets, "\n") + "\n" + recipes + "\n")
		}
	}
	var out []string
	for _, name := range names {
		if slices.ContainsFunc(nameWords(name), func(w string) bool { return w == "test" || w == "tests" }) && !slices.Contains(collectedNames, name) &&
			name != "pretest" && name != "posttest" && !strings.Contains(reached.String(), name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

type PackageJSON struct {
	Scripts      map[string]string `json:"scripts"`
	Dependencies map[string]string `json:"dependencies"`
	DevDeps      map[string]string `json:"devDependencies"`
	Workspaces   json.RawMessage   `json:"workspaces"`
	// PackageManager is corepack's "name@version" pin.
	PackageManager string `json:"packageManager"`
}

func (p PackageJSON) hasWorkspaces() bool {
	return len(p.Workspaces) > 0 && string(p.Workspaces) != "null"
}

// ReadPackageJSON parses the package.json at path.
func ReadPackageJSON(path string) (PackageJSON, bool) { return readPackageFile(path) }

// readPackage is ReadPackageJSON through the per-Detect memo, so the many
// readers of one manifest in a detection parse it once.
func readPackage(ctx context.Context, path string) (PackageJSON, bool) {
	m, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo)
	if m == nil {
		return readPackageFile(path)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, hit := m.pkgs[path]; hit {
		return r.pkg, r.ok
	}
	pkg, ok := readPackageFile(path)
	m.pkgs[path] = pkgResult{pkg, ok}
	return pkg, ok
}

type (
	manifestMemoKey struct{}
	// manifestMemo holds one Detect's parsed package.json files and Makefile
	// targets. A caller must not modify what it gets back.
	manifestMemo struct {
		mu         sync.Mutex
		pkgs       map[string]pkgResult
		makes      map[string]map[string]bool
		parseGraph func(string) (makeGraph, bool)
		graphs     map[string]makeGraphResult
		hashes     map[string]bool
		turbos     map[string]turboResult
		cargos     map[string]cargoResult
		ciDirs     map[string][]string
	}
	pkgResult struct {
		pkg PackageJSON
		ok  bool
	}
)

func readPackageFile(path string) (PackageJSON, bool) {
	data, err := readSmall(path)
	if err != nil {
		return PackageJSON{}, false
	}
	var pkg PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return PackageJSON{}, false
	}
	return pkg, true
}

// packageJSONGates reads the scripts a project declares.
func packageJSONGates(ctx context.Context, root, workspace string) []Gate {
	pkg, ok := readPackage(ctx, filepath.Join(root, "package.json"))
	if !ok {
		return nil
	}
	runner := packageRunner(workspace)
	var gates []Gate
	for _, name := range collectedNames {
		body, ok := pkg.Scripts[name]
		if !ok {
			continue
		}
		// The source carries the script body, not just its name. Comparing
		// two competing declarations means comparing what they do, and
		// "package.json scripts.test" alone does not say that -- the runner
		// invocation is identical whatever the script contains.
		gates = append(gates, Gate{
			Name:     name,
			Argv:     append(append([]string{}, runner...), name),
			Source:   packageSource + name + " (" + body + ")",
			Declared: true,
		})
	}
	plain, browser := fallbackTests(ctx, root, true, runner)
	return append(gates, fallbackTestGates("package.json scripts ", plain, browser, func(n string) string {
		return shellJoin(append(slices.Clone(runner), n))
	})...)
}

// packageRunner picks the package manager from the lockfile beside the
// workspace root (nodeManagers order). The fleet is lopsided -- 32 bun.lock
// against 4 package-lock.json and 2 yarn.lock -- so bun remains the default
// when no lockfile names another manager.
func packageRunner(workspace string) []string {
	if m, ok := nodeManagerFor(workspace); ok {
		return m.run
	}
	return nodeManagers[0].run
}

// frozenInstall is the install that brings node_modules in line with the
// lockfile in workspace without rewriting it, or nil where there is no
// lockfile. Same manager as packageRunner. uv.lock is not one of these: a
// Node lockfile still chooses this install, and uvInstall runs beside it.
func frozenInstall(workspace string) []string {
	m, ok := nodeManagerFor(workspace)
	if !ok {
		return nil
	}
	if m.name == "yarn" && yarnBerry(workspace) {
		// Berry has no --frozen-lockfile; on Yarn 4 the old flag also
		// migrates the project and writes .yarnrc.yml into the tree.
		return []string{"yarn", "install", "--immutable"}
	}
	return m.install
}

// yarnBerry reports whether workspace uses Yarn 2 or newer, by its
// packageManager pin, a .yarnrc.yml, or a vendored .yarn/releases.
func yarnBerry(workspace string) bool {
	if Exists(filepath.Join(workspace, ".yarnrc.yml")) || Exists(filepath.Join(workspace, ".yarn", "releases")) {
		return true
	}
	pkg, _ := ReadPackageJSON(filepath.Join(workspace, "package.json"))
	ver, ok := strings.CutPrefix(pkg.PackageManager, "yarn@")
	if !ok {
		return false
	}
	major, _, _ := strings.Cut(ver, ".")
	n, err := strconv.Atoi(major)
	return err == nil && n >= 2
}

// uvInstall is the locked sync that brings .venv in line with uv.lock in
// dir, or nil where there is none. It does not rewrite the lockfile.
// A Node lockfile in the same tree still owns frozenInstall; both run.
func uvInstall(dir string) []string {
	if !Exists(filepath.Join(dir, "uv.lock")) {
		return nil
	}
	return []string{"uv", "sync", "--locked"}
}

// Skip is a role the ladder deliberately left without a gate because the tool
// that would run it is absent. It carries the role so the note is made only
// where nothing else claimed that role -- a project whose Makefile or
// .gate.toml supplies the gate is not missing it, and listing the gate beside
// a note that it was skipped states both halves of a contradiction.
//
// Gate names the nested package's gate the role was found under, empty for the
// root. Merge drops a nested package's skip when detect.exclude leaves that
// gate out: the run never meant to judge it, so it is not a gap.
type Skip struct {
	Role string
	Note string
	Gate string
}

// conventionGates is the fallback ladder, used only for roles the project
// declares nothing for. Every choice below is ordered by what the fleet
// actually ran over seven days, not by preference.
//
// The second return is the gaps: roles this ladder would have filled and could
// not. They are reported by Detect rather than here, because whether the role
// ended up filled by a declaration is not known until every source has been
// collected.
func conventionGates(ctx context.Context, root string, proj *Project) ([]Gate, []Skip) {
	var gates []Gate
	var skipped []Skip
	for _, ladder := range []func() ([]Gate, []Skip){
		func() ([]Gate, []Skip) { return goConventionGates(ctx, root, proj) },
		func() ([]Gate, []Skip) { return rustConventionGates(ctx, root, proj) },
		func() ([]Gate, []Skip) { return dotnetConventionGates(root, proj) },
		func() ([]Gate, []Skip) { return pythonConventionGates(root, proj) },
		func() ([]Gate, []Skip) { return nodeConventionGates(ctx, root, proj) },
		func() ([]Gate, []Skip) { return workflowConventionGates(root, proj) },
		func() ([]Gate, []Skip) { return markdownConventionGates(ctx, root, proj) },
		func() ([]Gate, []Skip) { return shellConventionGates(ctx, root, proj) },
		func() ([]Gate, []Skip) { return canonConventionGates(ctx, root, proj) },
		func() ([]Gate, []Skip) { return gitleaksConventionGates(root, proj) },
	} {
		g, sk := ladder()
		gates, skipped = append(gates, g...), append(skipped, sk...)
	}

	if Exists(filepath.Join(root, "supabase")) {
		// Deliberately no gate. Supabase commands show up often in this
		// fleet, but none of them is an unambiguous pass/fail check of the
		// working tree, and inventing one would report a verdict nobody
		// asked for.
		proj.Notes = append(proj.Notes, "supabase/ present, but no unambiguous pass/fail gate exists for it; not run")
	}

	return gates, skipped
}

// goConventionBuild compiles every package and writes nothing: without -o a
// module whose only package is main leaves a binary in the tree.
var goConventionBuild = []string{"go", "build", "-o", "/dev/null", "./..."}

func goConventionGates(ctx context.Context, root string, proj *Project) (gates []Gate, skipped []Skip) {
	if Exists(filepath.Join(root, "go.mod")) {
		// A Makefile build target outranks this gate, so the listing that would
		// decide it is skipped.
		if !makefileTargets(ctx, root)["build"] && !goTestsCompileEverything(ctx, root) {
			gates = append(gates, Gate{Name: "build", Argv: slices.Clone(goConventionBuild), Source: "convention: go"})
		}
		gates = append(gates,
			// -race because that is what the fleet's CI runs: the shared setup-go
			// action's run-test-race step and most workflows call
			// `go test -race ./...`, and a plain run passes data races CI fails.
			Gate{Name: "test", Argv: []string{"go", "test", "-race", "./..."}, Source: "convention: go"},
		)
		gates = append(gates, fuzzGates(root)...)
		// golangci-lint subsumes go vet, so it wins where
		// it is installed and vet is the fallback rather than both running.
		// A tool go.mod declares is the version the project pinned, so it
		// outranks whatever copy PATH holds.
		tools := goModTools(root)
		var prebuild, needs []string
		for _, name := range []string{"golangci-lint", "govulncheck"} {
			if pkg, ok := tools[name]; ok {
				prebuild = append(prebuild, pkg)
			}
		}
		if len(prebuild) > 0 {
			// Built once first: two `go tool` gates starting together would
			// each compile the dependencies they share.
			needs = []string{"tools"}
			gates = append(gates, Gate{Name: "tools", Argv: append([]string{"go", "build", "-o", "/dev/null"}, prebuild...), Source: "convention: go"})
		}
		if _, ok := tools["golangci-lint"]; ok {
			gates = append(gates, Gate{Name: "lint", Argv: []string{"go", "tool", "golangci-lint", "run", "--allow-parallel-runners", "./..."}, Source: "convention: go", Needs: needs})
		} else if bin := resolve(root, proj, "golangci-lint"); bin != "" {
			// --allow-parallel-runners: golangci-lint takes a global file lock
			// and a second instance exits "parallel golangci-lint is running"
			// rather than waiting. gate runs concurrently by default and is
			// the fleet-sweep wrapper, so the convention command failing
			// because another repo's lint holds the lock is a false failure
			// of this project's lint. Every Makefile in this fleet that
			// wraps golangci already passes the flag; the convention was
			// the one path that did not.
			gates = append(gates, Gate{Name: "lint", Argv: []string{bin, "run", "--allow-parallel-runners", "./..."}, Source: "convention: go"})
		} else {
			gates = append(gates, Gate{Name: "lint", Argv: []string{"go", "vet", "./..."}, Source: "convention: go"})
		}
		// On by default. The fleet's shared setup-go action ships
		// govulncheck opt-in and OFF, so running it here surfaces a
		// vulnerability earlier than CI currently would.
		if _, ok := tools["govulncheck"]; ok {
			gates = append(gates, Gate{Name: "vuln", Argv: []string{"go", "tool", "govulncheck", "./..."}, Source: "convention: go", Needs: needs})
		} else if bin := resolve(root, proj, "govulncheck"); bin != "" {
			gates = append(gates, Gate{Name: "vuln", Argv: []string{bin, "./..."}, Source: "convention: go"})
		} else {
			skipped = append(skipped, Skip{Role: "vuln", Note: "govulncheck not installed; skipping the vuln gate (go install golang.org/x/vuln/cmd/govulncheck@latest)"})
		}
	}
	return gates, skipped
}

// goModTools reads the `tool` directives of root's go.mod, keyed by the name
// `go tool` runs each under: the last element of its package path.
func goModTools(root string) map[string]string {
	data, err := readSmall(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil
	}
	tools := map[string]string{}
	block := false
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(line)
		switch {
		case block && len(fields) == 1 && fields[0] == ")":
			block = false
		case block && len(fields) == 1:
			tools[path.Base(fields[0])] = fields[0]
		case len(fields) == 2 && fields[0] == "tool" && fields[1] == "(":
			block = true
		case len(fields) == 2 && fields[0] == "tool":
			tools[path.Base(fields[1])] = fields[1]
		}
	}
	return tools
}

func rustConventionGates(ctx context.Context, root string, proj *Project) (gates []Gate, skipped []Skip) {
	if Exists(filepath.Join(root, "Cargo.toml")) {
		// Bare cargo commands in a workspace cover only its default-members;
		// the flag is added only where a [workspace] exists, since a package
		// without one rejects it.
		ws, all := cargoWorkspaceFlagsContext(ctx, root)
		gates = append(gates,
			Gate{Name: "build", Argv: append([]string{"cargo", "build"}, ws...), Source: "convention: rust"},
			Gate{Name: "test", Argv: append([]string{"cargo", "test"}, ws...), Source: "convention: rust"},
		)
		// No typecheck gate, and there must not be one: `cargo build` type-checks
		// as it compiles, so the only candidate is `cargo check`, which compiles
		// the crate a second time for an answer build already gave.
		//
		// cargo is a toolchain entry point like go and uv rather than a
		// node_modules/.bin resident, and its subcommands are reachable only as
		// `cargo <name>`. So these probe for the subcommand's binary and run the
		// entry point: the resolved-path rule exists because a tool off PATH
		// would exit 127, and a cargo subcommand off PATH cannot be run at all.
		if resolve(root, proj, "cargo-clippy") != "" {
			gates = append(gates, Gate{Name: "lint", Argv: append([]string{"cargo", "clippy"}, ws...), Source: "convention: rust"})
		} else {
			// No fallback, unlike go vet. Rust's toolchain ships nothing that
			// judges correctness beyond the compiler: `cargo check` is the
			// compiler again, and rustfmt judges formatting, so either one as a
			// lint gate would report something other than a lint result.
			skipped = append(skipped, Skip{Role: "lint", Note: "clippy not installed; skipping the lint gate (rustup component add clippy)"})
		}
		// rustfmt ships with the toolchain but is reached as `cargo fmt`, so the
		// subcommand's binary is what is probed, as for clippy.
		if resolve(root, proj, "cargo-fmt") != "" {
			gates = append(gates, Gate{Name: "format", Argv: append([]string{"cargo", "fmt", "--check"}, all...), Source: "convention: rust"})
		} else {
			skipped = append(skipped, Skip{Role: "format", Note: "rustfmt not installed; skipping the format gate (rustup component add rustfmt)"})
		}
		// cargo audit reads Cargo.lock and fails without one, and a workspace
		// member has none of its own: the workspace root's gate audits it.
		if resolve(root, proj, "cargo-audit") != "" && Exists(filepath.Join(root, "Cargo.lock")) {
			gates = append(gates, Gate{Name: "vuln", Argv: []string{"cargo", "audit"}, Source: "convention: rust"})
		} else if resolve(root, proj, "cargo-audit") != "" {
			skipped = append(skipped, Skip{Role: "vuln", Note: "no Cargo.lock here; skipping the vuln gate (a workspace member is audited from the workspace root)"})
		} else {
			skipped = append(skipped, Skip{Role: "vuln", Note: "cargo-audit not installed; skipping the vuln gate (cargo install cargo-audit)"})
		}
	}
	return gates, skipped
}

// cargoWorkspaceFlags are the flags that widen a command to every member of
// the workspace at root: --workspace for build, test and clippy, --all for fmt.
func cargoWorkspaceFlagsContext(ctx context.Context, root string) (ws, all []string) {
	if !cargoManifestFor(ctx, root).workspace {
		return nil, nil
	}
	return []string{"--workspace"}, []string{"--all"}
}

func dotnetConventionGates(root string, proj *Project) (gates []Gate, skipped []Skip) {
	if target, ok := dotnetTarget(root); ok {
		if resolve(root, proj, "dotnet") == "" {
			skipped = append(skipped, Skip{Role: "build", Note: "dotnet not installed; skipping the build gate (install the .NET SDK)"})
			skipped = append(skipped, Skip{Role: "format", Note: "dotnet not installed; skipping the format gate (install the .NET SDK)"})
			if hasDotnetTest(root) {
				skipped = append(skipped, Skip{Role: "test", Note: "dotnet not installed; skipping the test gate (install the .NET SDK)"})
			}
		} else {
			// One serial group, build first: test needs the build's artifact,
			// and format loads and writes obj/ for every project, so running
			// it beside the build would race that. No --no-restore: `gate run
			// format` alone has no build to have restored first.
			gates = append(gates,
				Gate{
					Name: "build", Argv: []string{"dotnet", "build", target, "-c", "Release"},
					Source: "convention: dotnet", Serial: true,
				},
				Gate{
					Name: "format", Argv: []string{"dotnet", "format", target, "--verify-no-changes"},
					Source: "convention: dotnet", Serial: true,
				},
			)
			if hasDotnetTest(root) {
				gates = append(gates, Gate{
					Name: "test", Argv: dotnetTestArgv(root, target),
					Source: "convention: dotnet", Serial: true,
				})
			}
		}
	}
	return gates, skipped
}

func pythonConventionGates(root string, proj *Project) (gates []Gate, skipped []Skip) {
	if Exists(filepath.Join(root, "pyproject.toml")) {
		manifests := pythonManifestReader{root: root, files: map[string]pythonManifestResult{}}
		pyproject, pyprojectOK := manifests.read("pyproject.toml")
		// Deliberately unprobed. `uv run` provisions the environment from the
		// project's own declarations before executing, so a declared pytest or
		// ruff that is not on disk yet exists by the time the gate runs.
		// Probing first would refuse a gate that works.
		//
		// The test gate still needs pytest declared somewhere: pytest exits 5
		// when it collects nothing, so a project with no tests (a fixture, a
		// lint-only tool) would fail a gate it never asked for.
		if declaresPytest(root, pyproject, pyprojectOK) {
			gates = append(gates, Gate{Name: "test", Argv: []string{"uv", "run", "pytest"}, Source: "convention: python"})
		} else {
			skipped = append(skipped, Skip{Role: "test", Note: "pytest not declared and no tests/ or conftest.py; skipping the test gate"})
		}
		gates = append(gates, Gate{Name: "lint", Argv: []string{"uv", "run", "ruff", "check", "."}, Source: "convention: python"})
		// ruff declared means its formatter is the project's, and the lint
		// gate above already assumes ruff; `--check` reports, never rewrites.
		if declaresRuff(pyproject, pyprojectOK) {
			gates = append(gates, Gate{Name: "format", Argv: []string{"uv", "run", "ruff", "format", "--check", "."}, Source: "convention: python"})
		}
		// Declared only: deptry's scan root and first-party names are the
		// project's own configuration, and `.` is the tool's documented default.
		if pyprojectOK && strings.Contains(string(pyproject), "deptry") {
			gates = append(gates, Gate{Name: "deptry", Argv: []string{"uv", "run", "deptry", "."}, Source: "convention: python"})
		}
		// pyrefly against mypy: the fleet has already moved,
		// so the newer checker leads and mypy is the fallback.
		//
		// This one is probed, because choosing between the two requires it --
		// and a probe that decides a gate exists has to name the file that
		// runs. resolve also reaches node_modules/.bin and a parent
		// workspace's .venv, neither of which `uv run` from this directory
		// would select, so a checker found in one of those and invoked by
		// bare name is detected as present and exits 127.
		//
		// The resolved path still goes through `uv run`, which accepts an
		// absolute path and sets VIRTUAL_ENV for it: run bare, a type checker
		// resolves imports against the system interpreter and reports errors
		// that are not in the code, and gate passes that status through as
		// the verdict.
		//
		// A checker the project declares is run by bare name instead: uv
		// provisions the locked version, where the host's binary by absolute
		// path would type-check a fresh clone with whatever version is installed.
		if bin := pythonTool(proj, "pyrefly", &manifests); bin != "" {
			gates = append(gates, Gate{Name: "typecheck", Argv: []string{"uv", "run", bin, "check"}, Source: "convention: python"})
		} else if bin := pythonTool(proj, "mypy", &manifests); bin != "" {
			gates = append(gates, Gate{Name: "typecheck", Argv: []string{"uv", "run", bin, "."}, Source: "convention: python (pyrefly absent)"})
		}
		// uv audits the lockfile, not the environment, so it sees a pinned
		// dependency that is merely declared -- an optional extra nobody has
		// installed still gets reported. pip-audit reads the installed
		// environment instead and called a project clean that had 16
		// advisories in its lock, which is the wrong direction for a gate to
		// be wrong in. No lockfile means nothing to audit without resolving
		// over the network, so that is a note rather than a silent skip.
		//
		// The preview flag only silences a warning about the subcommand being
		// experimental. An unrecognised feature name is itself a warning and
		// not an error, so this keeps working if uv stabilises audit and drops
		// the name.
		if Exists(filepath.Join(root, "uv.lock")) {
			gates = append(gates, Gate{
				Name: "vuln", Argv: []string{"uv", "audit", "--preview-features", "audit-command"},
				Source: "convention: python",
			})
		} else {
			skipped = append(skipped, Skip{Role: "vuln", Note: "no uv.lock; skipping the vuln gate (uv lock)"})
		}
	}
	return gates, skipped
}

func nodeConventionGates(ctx context.Context, root string, proj *Project) (gates []Gate, skipped []Skip) {
	if pkg, ok := readPackage(ctx, filepath.Join(root, "package.json")); ok {
		// The RESOLVED path, not the bare name: biome and tsc usually live in
		// node_modules/.bin and are absent from PATH, so a bare name would be
		// found by detection and then fail to execute.
		//
		// A declared tool is predicted even when node_modules has not been
		// installed yet: gate runs the frozen install before any gate, so on a
		// fresh clone the binary exists by the time the gate does, and
		// detecting only what is already on disk made the typecheck vanish
		// from exactly the checkout CI starts from.
		if bin := nodeTool(root, proj, pkg, "biome", "@biomejs/biome"); bin != "" {
			gates = append(gates, Gate{Name: "lint", Argv: []string{bin, "check", "."}, Source: "convention: node"})
		}
		// Without a tsconfig.json tsc has no project to check and exits
		// printing its usage, so a package with no TypeScript -- a Go module
		// that carries a package.json for its workspace -- has no typecheck.
		if bin := nodeTool(root, proj, pkg, "tsc", "typescript"); bin != "" && Exists(filepath.Join(root, "tsconfig.json")) {
			// Bare tsc loads tsconfig.json. A solution-style file
			// (files: [] plus references) typechecked without -b exits 0
			// having checked nothing -- a pass covering work that never
			// ran. -b is only that case: without references it is not
			// required, and on its own it writes a .tsbuildinfo nothing
			// reuses unless the project already set incremental.
			argv := []string{bin, "--noEmit"}
			if tsconfigHasProjectReferences(root) {
				argv = []string{bin, "-b", "--noEmit"}
			}
			gate := Gate{Name: "typecheck", Argv: argv, Source: "convention: node"}
			// A sibling tsconfig.<name>.json is its own program (an extension
			// or a test tree) that the root config's include list does not
			// reach, so a reference-free root leaves it unchecked.
			if extra := siblingTsconfigs(root); len(extra) > 0 && !tsconfigHasProjectReferences(root) {
				commands := []string{shellJoin(argv)}
				for _, name := range extra {
					commands = append(commands, shellJoin([]string{bin, "--noEmit", "-p", name}))
				}
				gate.Summary = strings.Join(commands, " && ")
				gate.Argv = []string{"sh", "-c", gate.Summary}
			}
			gates = append(gates, gate)
		}
		// knip finds the dead code lint cannot. A package script of that name
		// or a collected script that runs it is already a gate, so this is only
		// for a project that declares the tool and never wrote the script.
		if !slices.ContainsFunc(collectedNames, func(name string) bool { return strings.Contains(pkg.Scripts[name], "knip") }) {
			// Declared, not merely on PATH: a knip installed globally says
			// nothing about whether this project is configured for it.
			_, inDeps := pkg.Dependencies["knip"]
			_, inDev := pkg.DevDeps["knip"]
			if bin := nodeTool(root, proj, pkg, "knip", "knip"); bin != "" && (inDeps || inDev) {
				gates = append(gates, Gate{Name: "knip", Argv: []string{bin}, Source: "convention: node"})
			}
		}
		// bun test needs no script: it finds *.test.* files itself.
		if _, scripted := pkg.Scripts["test"]; !scripted && IsBunWorkspace(proj.workspaceOrRoot()) && hasBunTests(root) {
			gates = append(gates, Gate{Name: "test", Argv: []string{"bun", "test"}, Source: "convention: node (bun test)"})
		}
	}
	gates = append(gates, bunAuditGate(root, proj)...)
	return gates, skipped
}

// bunAuditGate audits a bun workspace from its lockfile. audit-bun fails only
// on advisories whose fix has shipped and honours .bun-audit-ignore; plain
// `bun audit` fails on every advisory, including ones with no patched release,
// so it is the fallback where audit-bun is not checked out.
func bunAuditGate(root string, proj *Project) []Gate {
	if !IsBunWorkspace(root) {
		return nil
	}
	bin := resolve(root, proj, "bun")
	switch {
	case bin == "":
		return nil
	case Exists(AuditBunScript):
		return []Gate{{Name: "vuln", Argv: []string{bin, AuditBunScript}, Source: "convention: bun (audit-bun)"}}
	}
	return []Gate{{Name: "vuln", Argv: []string{bin, "audit"}, Source: "convention: bun (bun audit)"}}
}

// AuditBunScript is the fleet's audit-bun, checked out beside the other
// Rethunk repositories. Doctor and fix name the same path; tests point it
// elsewhere.
var AuditBunScript = "/usr/local/src/com.github/Rethunk-Tech/gh-actions/audit-bun/audit.ts"

func workflowConventionGates(root string, proj *Project) (gates []Gate, skipped []Skip) {
	// actionlint runs on a different toolchain from everything above, so it
	// overlaps cleanly with whatever else the project has.
	if len(WorkflowFiles(root)) > 0 {
		bin := resolve(root, proj, "actionlint")
		// The project's own wrapper pins the version CI runs; PATH's may differ.
		pinned := filepath.Join(root, "scripts", "actionlint")
		if info, err := os.Stat(pinned); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			bin = pinned
		}
		if bin != "" {
			gates = append(gates, Gate{
				// "workflows", not "ci": this lints the workflow files, which
				// is not what a project means by a ci target.
				Name: "workflows", Argv: []string{selfPath(), "actions-allowed", bin},
				Summary: "actionlint + allowed actions",
				Source:  "convention: .github/workflows",
			})
		} else {
			skipped = append(skipped, Skip{Role: "workflows", Note: "actionlint not installed; skipping the workflows gate (brew install actionlint)"})
		}
	}
	return gates, skipped
}

// markdownConventionGates runs markdownlint-cli2 where its config file exists.
// A config that sets `globs` is run bare, since command-line globs would widen
// what it narrows; one without them gets the `**/*.md` CI passes, because the
// bare tool prints usage and exits 2. A package script that already runs the
// tool is that project's own gate.
func markdownConventionGates(ctx context.Context, root string, proj *Project) (gates []Gate, skipped []Skip) {
	configs, _ := filepath.Glob(filepath.Join(root, ".markdownlint-cli2.*"))
	if len(configs) == 0 {
		return nil, nil
	}
	if pkg, ok := readPackage(ctx, filepath.Join(root, "package.json")); ok {
		for _, script := range pkg.Scripts {
			if strings.Contains(script, "markdownlint-cli2") {
				return nil, nil
			}
		}
	}
	bin := resolve(root, proj, "markdownlint-cli2")
	if bin == "" {
		return nil, []Skip{{Role: "markdown", Note: "markdownlint-cli2 not installed; skipping the markdown gate (bun add -g markdownlint-cli2)"}}
	}
	argv := []string{bin, "**/*.md", "#node_modules"}
	for _, c := range configs {
		if body, err := readSmall(c); err == nil && strings.Contains(string(body), "globs") {
			argv = argv[:1]
		}
	}
	return []Gate{{Name: "markdown", Argv: argv, Source: "convention: .markdownlint-cli2 config"}}, nil
}

func shellConventionGates(ctx context.Context, root string, proj *Project) (gates []Gate, skipped []Skip) {
	// A nested package keeps only its declared roles and format, never shell.
	if ctx.Value(nestedPackageKey{}) != nil {
		return nil, nil
	}
	// Shell scripts belong to no toolchain, so nothing above ever claims
	// them, and a repository would otherwise have to declare a shellcheck gate by
	// hand to get its scripts read at all.
	scripts, cut := shellScriptList(ctx, root)
	if cut {
		skipped = append(skipped, Skip{Role: "shell", Note: "the file walk was cut short (no git; too many files or too slow); skipping the shell gate"})
	}
	if len(scripts) > 0 {
		if bin := resolve(root, proj, "shellcheck"); bin != "" {
			gates = append(gates, Gate{
				// -x: without it every `source "$dir/lib.sh"` is an SC1091 info
				// finding, which exits 1 and fails the gate on correct code.
				Name: "shell", Argv: append([]string{bin, "-x", "--"}, scripts...),
				Source:  "convention: shell scripts",
				Summary: fmt.Sprintf("shellcheck (%d script%s)", len(scripts), plural(len(scripts))),
			})
		} else {
			skipped = append(skipped, Skip{Role: "shell", Note: "shellcheck not installed; skipping the shell gate (brew install shellcheck)"})
		}
	}
	return gates, skipped
}

// canonConventionGates runs `canon verify .` wherever the binary is on PATH.
// Absent is silence, not a note: unlike actionlint or govulncheck, most
// machines will not have this tool, and a skip note on every one of them
// would be noise nobody acts on.
//
// A project that already runs `canon verify` under a name of its own
// (Rethunk-Tech/canon does) must not get a second copy. Detection never
// reads .gate.toml; that half is the merge in app.
func canonConventionGates(ctx context.Context, root string, proj *Project) ([]Gate, []Skip) {
	if projectDeclaresCanonVerify(ctx, root) {
		return nil, nil
	}
	if bin := resolve(root, proj, "canon"); bin != "" {
		return []Gate{{
			Name:   "canon",
			Argv:   []string{bin, "verify", "."},
			Source: "convention: canon",
		}}, nil
	}
	return nil, nil
}

// gitleaksConventionGates scans the repository's history for secrets where
// the project carries a .gitleaks.toml and the binary is on PATH. Absent is
// silence, as for canon: a CI runner without it scans the pushed range itself.
func gitleaksConventionGates(root string, proj *Project) ([]Gate, []Skip) {
	if !Exists(filepath.Join(root, ".gitleaks.toml")) {
		return nil, nil
	}
	if bin := resolve(root, proj, "gitleaks"); bin != "" {
		return []Gate{{
			Name:   "gitleaks",
			Argv:   []string{bin, "git", "--redact", "--no-banner", "--log-level", "warn"},
			Source: "convention: .gitleaks.toml",
		}}, nil
	}
	return nil, nil
}

func projectDeclaresCanonVerify(ctx context.Context, root string) bool {
	if name, ok := makefileName(root); ok {
		data, err := readSmall(filepath.Join(root, name))
		if err == nil && strings.Contains(string(data), "canon verify") {
			return true
		}
	}
	if pkg, ok := readPackage(ctx, filepath.Join(root, "package.json")); ok {
		for _, script := range pkg.Scripts {
			if strings.Contains(script, "canon verify") {
				return true
			}
		}
	}
	return false
}

// dotnetTarget is the solution or single project `dotnet build` and
// `dotnet test` should be pointed at: a *.sln/*.slnx at the repository
// root, or failing that exactly one *.csproj/*.fsproj at the root or one
// directory below it. Deeper trees are reached through the solution; a
// second sibling project without one is not a guess this convention can make.
func dotnetTarget(root string) (string, bool) {
	entries, _ := os.ReadDir(root)
	var solutions, projs, dirs []string
	for _, ent := range entries {
		name := ent.Name()
		switch filepath.Ext(name) {
		case ".sln", ".slnx":
			solutions = append(solutions, name)
		case ".csproj", ".fsproj":
			projs = append(projs, name)
		}
		// Glob's "*" matched a directory or symlink as readily as a file.
		if ent.IsDir() || ent.Type()&os.ModeSymlink != 0 {
			dirs = append(dirs, name)
		}
	}
	if len(solutions) > 0 {
		slices.Sort(solutions)
		return solutions[0], true
	}
	for _, dir := range dirs {
		sub, _ := os.ReadDir(filepath.Join(root, dir))
		for _, ent := range sub {
			if ext := filepath.Ext(ent.Name()); ext == ".csproj" || ext == ".fsproj" {
				projs = append(projs, filepath.Join(dir, ent.Name()))
			}
		}
	}
	if len(projs) != 1 {
		return "", false
	}
	return projs[0], true
}

// dotnetTestArgv is the `dotnet test` command line. Under the Microsoft.Testing.Platform runner (global.json
// "test": {"runner": ...}) the target is a flag, `--solution` or `--project`; the VSTest runner takes it positionally.
func dotnetTestArgv(root, target string) []string {
	argv := []string{"dotnet", "test"}
	if dotnetUsesTestingPlatform(root) {
		flag := "--project"
		if ext := filepath.Ext(target); ext == ".sln" || ext == ".slnx" {
			flag = "--solution"
		}
		argv = append(argv, flag, target)
	} else {
		argv = append(argv, target)
	}
	return append(argv, "-c", "Release", "--no-build")
}

// dotnetUsesTestingPlatform reports whether root's global.json selects the Microsoft.Testing.Platform test runner.
func dotnetUsesTestingPlatform(root string) bool {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	b, err := dir.ReadFile("global.json")
	if err != nil {
		return false
	}
	var cfg struct {
		Test struct {
			Runner string `json:"runner"`
		} `json:"test"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return false
	}
	return strings.EqualFold(cfg.Test.Runner, "Microsoft.Testing.Platform")
}

// hasDotnetTest reports a test project under root: a *.Tests.csproj, or a
// csproj/fsproj that references Microsoft.NET.Test.Sdk. bin/ and obj/ are
// skipped so a copied-in publish output is not read as the project.
func hasDotnetTest(root string) bool {
	r, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer func() { _ = r.Close() }()
	fsys := r.FS()
	found := false
	_ = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return err
		}
		if d.IsDir() {
			if path != "." && (d.Name() == "bin" || d.Name() == "obj" || skippedDir(d.Name())) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".csproj") && !strings.HasSuffix(name, ".fsproj") {
			return nil
		}
		if strings.HasSuffix(name, ".Tests.csproj") {
			found = true
			return fs.SkipAll
		}
		data, err := readSmallFS(fsys, path)
		if err == nil && strings.Contains(string(data), "Microsoft.NET.Test.Sdk") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// scriptDirsSkipped are the directories the no-git walk stays out of: their
// files are not the project's. Vendored and generated trees hold thousands of
// scripts, and a gate that failed on a dependency's installer would be
// reporting on code the project cannot change.
var scriptDirsSkipped = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "vendor": true,
	"target": true, "dist": true, "build": true, ".next": true, ".turbo": true,
}

// shellScripts lists the project's own .sh files, relative to root and sorted
// so two runs produce the same command.
//
// git is asked first, because "the project's own scripts" is a question git
// already answers exactly: the files it tracks, plus the untracked ones it
// does not ignore. Walking the tree alone linted whatever happened to be on
// disk -- one repository in this fleet failed its shell gate on a script
// inside a directory its .gitignore excludes wholesale, with nothing in it
// tracked, while both of its real scripts passed.
//
// This is the one place detection runs a program, and the bounds are what
// make it safe: a fixed argv that no project can influence, core.fsmonitor
// disabled so a repository cannot name a program for git to run, and a
// deadline so a wedged git cannot hang a gate. Not a repository, no git, or
// any error at all falls back to the walk.
//
// Paths are relative because the whole list is the gate's argv. The summary
// on screen is a count; --list prints the command in full.
func shellScripts(ctx context.Context, root string) []string {
	scripts, _ := shellScriptList(ctx, root)
	return scripts
}

// shellScriptList is shellScripts that also reports a listing cut short.
func shellScriptList(ctx context.Context, root string) (scripts []string, cut bool) {
	r := listProject(ctx, root)
	// git already left out what the project ignores, so a build/ it lists is
	// the project's own; installed code can still be tracked.
	return slices.DeleteFunc(slices.Clone(r.files), func(name string) bool {
		return !strings.HasSuffix(name, ".sh") || slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return vendoredDirs[part] }) ||
			!Exists(filepath.Join(root, filepath.FromSlash(name)))
	}), r.cut
}

// vendoredDirs hold code the project installed and cannot change.
var vendoredDirs = map[string]bool{".git": true, "node_modules": true, ".venv": true, "vendor": true}

// skippedDir reports a directory no manifest or test file is looked for
// under: vendored code, test fixtures, or hidden directories.
func skippedDir(name string) bool {
	return vendoredDirs[name] || name == "testdata" || strings.HasPrefix(name, ".")
}

// projectFiles lists the project's files under root, slash-separated and
// sorted: what git tracks or would track, else a walk that skips
// scriptDirsSkipped. Callers filter: the argv stays a constant, which is what
// makes running git here safe. A name git lists may be deleted from the
// worktree but not yet staged, so each caller checks Exists on the files it
// keeps; stat-ing every listed file first costs more than the filtering.
func projectFiles(ctx context.Context, root string) []string {
	return listProject(ctx, root).files
}

// listProject is projectFiles that also reports a walk cut short, whose list
// is empty.
func listProject(ctx context.Context, root string) filesResult {
	list := func() filesResult {
		if files, ok := listGitFiles(ctx, root); ok {
			return filesResult{files: files, ok: true}
		}
		files, cut := walkProject(ctx, root)
		return filesResult{files: files, cut: cut}
	}
	if m, _ := ctx.Value(filesMemoKey{}).(*filesMemo); m != nil {
		return m.get(root, list)
	}
	return list()
}

type (
	filesMemoKey     struct{}
	nestedPackageKey struct{}
)

// filesMemo holds one Detect's git listings, so the shell gate and nested
// discovery over the same root spawn git once.
type filesMemo struct {
	mu sync.Mutex
	m  map[string]filesResult
}

type filesResult struct {
	files []string
	ok    bool
	cut   bool
}

func (m *filesMemo) get(root string, list func() filesResult) filesResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, hit := m.m[root]; hit {
		return r
	}
	r := list()
	m.m[root] = r
	return r
}

func listGitFiles(ctx context.Context, root string) ([]string, bool) {
	ctx, cancel := context.WithTimeout(ctx, gitDeadline)
	defer cancel()
	e := env.From(ctx)
	cmd := e.GitCommand(ctx, "", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false
	}
	if err := cmd.Start(); err != nil {
		return nil, false
	}
	var found []string
	reader := bufio.NewReader(stdout)
	for {
		name, err := reader.ReadString('\x00')
		if len(name) > 0 {
			name = strings.TrimSuffix(name, "\x00")
			slash := filepath.ToSlash(name)
			if repoPath(slash) {
				found = append(found, slash)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = cmd.Wait()
			return nil, false
		}
	}
	if err := cmd.Wait(); err != nil {
		return nil, false
	}
	slices.Sort(found)
	return found, true
}

// repoPath reports a git or walk path that stays inside the project. An
// absolute name, a NUL, or a `..` component would otherwise reach shellcheck
// as a file outside the tree -- or, for a name starting with a dash, as a
// flag. `--` in the argv is what stops the flag case; this is the rest.
func repoPath(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) || filepath.IsAbs(name) || filepath.IsAbs(filepath.FromSlash(name)) {
		return false
	}
	clean := path.Clean(name)
	return clean != ".." && !strings.HasPrefix(clean, "../")
}

// gitDeadline bounds the one program detection runs. Detection is meant to be
// invisible against a typical gate, and a git that never returns would
// otherwise hang every run in that repository. A var so a test need not wait it out.
var gitDeadline = 5 * time.Second

// walkProject is the fallback where git cannot answer: a directory that is not
// a repository, or a machine without git. It gives up at gitDeadline or
// walkMaxFiles entries, so a tree that is no project (a home directory)
// cannot hang a run. A cut-short walk returns nothing: a partial list would
// make a gate's argv depend on machine load; the bool reports the cut.
func walkProject(ctx context.Context, root string) (files []string, cut bool) {
	ctx, cancel := context.WithTimeout(ctx, gitDeadline)
	defer cancel()
	var found []string
	limit := walkMaxFiles
	if n, ok := ctx.Value(walkLimitKey{}).(int); ok {
		limit = n
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil || len(found) > limit {
			cut = true
			return fs.SkipAll
		}
		if err != nil {
			return nil //nolint:nilerr // one unreadable directory must not hide the rest
		}
		if d.IsDir() {
			if path != root && scriptDirsSkipped[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if rel, err := filepath.Rel(root, path); err == nil {
			if slash := filepath.ToSlash(rel); repoPath(slash) {
				found = append(found, slash)
			}
		}
		return nil
	})
	if cut {
		return nil, true
	}
	slices.Sort(found)
	return found, false
}

// walkMaxFiles caps the entries a fallback walk collects; a context value of
// walkLimitKey lowers it for one run.
const walkMaxFiles = 200_000

type walkLimitKey struct{}

// plural is the suffix for a count, so a gate reading "1 scripts" does not
// have to be explained away.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// resolve finds a binary, preferring the project's own copy.
//
// This ordering is load-bearing. Measured on the machine this was built for,
// turbo and pyrefly are NOT on PATH -- they live in node_modules/.bin and
// .venv/bin and are normally reached through bunx or uv run. Checking PATH
// alone would conclude the best tools are absent while they are installed.
func resolve(root string, proj *Project, name string) string {
	dirs := []string{
		filepath.Join(root, "node_modules", ".bin"),
		filepath.Join(root, ".venv", "bin"),
	}
	if proj.Workspace != "" && proj.Workspace != root {
		dirs = append(dirs,
			filepath.Join(proj.Workspace, "node_modules", ".bin"),
			filepath.Join(proj.Workspace, ".venv", "bin"),
		)
	}
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	e := proj.env
	if e == nil {
		e = env.Env(os.Environ())
	}
	if path, err := e.LookPath(name); err == nil {
		return path
	}
	return ""
}

type turboTask struct {
	DependsOn []string `json:"dependsOn"`
}

type turboResult struct {
	tasks map[string]turboTask
	ok    bool
}

// turboNames are the files turbo reads its tasks from, in its own order.
var turboNames = []string{"turbo.json", "turbo.jsonc"}

// turboFile is the turbo config in dir.
func turboFile(dir string) (string, bool) {
	for _, name := range turboNames {
		if file := filepath.Join(dir, name); Exists(file) {
			return file, true
		}
	}
	return "", false
}

// stripJSONC drops the comments and trailing commas turbo accepts in either
// file and encoding/json refuses, leaving string contents alone.
func stripJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case c == '"':
			start := i
			for i++; i < len(data) && data[i] != '"'; i++ {
				if data[i] == '\\' {
					i++
				}
			}
			out = append(out, data[start:min(i+1, len(data))]...)
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i+1 < len(data) && data[i+1] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			end := bytes.Index(data[i+2:], []byte("*/"))
			if end < 0 {
				return out
			}
			i += end + 3
		case c == '}' || c == ']':
			if trimmed := bytes.TrimRight(out, " \t\r\n"); bytes.HasSuffix(trimmed, []byte(",")) {
				out = trimmed[:len(trimmed)-1]
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

// readTurboTasks reads turbo's tasks, under either spelling turbo has used.
func readTurboTasks(dir string) (map[string]turboTask, bool) {
	return readTurboTasksFile(dir)
}

func readTurboTasksContext(ctx context.Context, dir string) (map[string]turboTask, bool) {
	if memo, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo); memo != nil {
		memo.mu.Lock()
		defer memo.mu.Unlock()
		if result, ok := memo.turbos[dir]; ok {
			return result.tasks, result.ok
		}
		tasks, ok := readTurboTasksFile(dir)
		if memo.turbos == nil {
			memo.turbos = map[string]turboResult{}
		}
		memo.turbos[dir] = turboResult{tasks: tasks, ok: ok}
		return tasks, ok
	}
	return readTurboTasksFile(dir)
}

func readTurboTasksFile(dir string) (map[string]turboTask, bool) {
	file, ok := turboFile(dir)
	if !ok {
		return nil, false
	}
	data, err := readSmall(file)
	if err != nil {
		return nil, false
	}
	var cfg struct {
		Tasks    map[string]turboTask `json:"tasks"`
		Pipeline map[string]turboTask `json:"pipeline"`
	}
	if err := json.Unmarshal(stripJSONC(data), &cfg); err != nil {
		return nil, false
	}
	if cfg.Tasks == nil {
		return cfg.Pipeline, true
	}
	return cfg.Tasks, true
}

// turboGates delegates to turbo where a project already declares a task graph.
// Turbo does orchestration, caching and concurrency itself, so running a
// second scheduler beside it would duplicate work it already avoids.
func turboGates(ctx context.Context, workspace string, proj *Project) []Gate {
	tasks, ok := readTurboTasksContext(ctx, workspace)
	if !ok {
		return nil
	}
	// Run from inside a workspace member, turbo scopes itself to that package:
	// a task it has no script for is <NONEXISTENT>, and root-only tasks are
	// out of scope. Claiming that role would pass having run nothing, and
	// would keep the package's real gates -- a Go module's go test -- from
	// claiming it.
	var member map[string]string
	scoped := proj.Root != workspace
	if scoped {
		pkg, _ := readPackage(ctx, filepath.Join(proj.Root, "package.json"))
		member = pkg.Scripts
	}

	// A root-only task is declared "//#name" but still answers to
	// `turbo run name`, so it covers the gate exactly as a package task does.
	lookup := func(name string) (turboTask, bool) {
		if scoped {
			t, ok := tasks[name]
			_, has := member[name]
			return t, ok && has
		}
		if t, ok := tasks[name]; ok {
			return t, true
		}
		t, ok := tasks["//#"+name]
		return t, ok
	}

	// The same rule the rest of this file follows: the resolved path, not the
	// bare name. turbo is the example resolve was written for -- it lives in
	// node_modules/.bin and is normally reached through bunx -- so a bare
	// "turbo" is detected here and then exits 127 at run time.
	bin := resolve(workspace, proj, "turbo")
	if bin == "" {
		// A task graph nobody can run is worse than no delegation: without
		// this, turbo outranks the package scripts and every gate fails to
		// execute. Standing aside lets those scripts claim the roles instead.
		proj.Notes = append(proj.Notes,
			"turbo.json found but turbo is not installed; using the package scripts it would have orchestrated")
		return nil
	}

	var gates []Gate
	serial := map[string]bool{}
	for _, name := range collectedNames {
		task, ok := lookup(name)
		if !ok {
			continue
		}
		// A dependsOn edge between two roles is the project saying one gate
		// needs the other's result -- the one thing that has to be sequenced,
		// and stated rather than inferred. "^build" is turbo's topological
		// form: it orders packages within a single run, not these two gates.
		//
		// Roles only. An aggregate depends on everything by definition, and
		// reading its edges would serialise a pair of gates that never needed
		// ordering -- and it does not run at all when those gates exist.
		if IsRole(name) {
			for _, dep := range task.DependsOn {
				if strings.HasPrefix(dep, "^") {
					continue
				}
				dep = strings.TrimPrefix(dep, "//#")
				if dep == name || !IsRole(dep) {
					continue
				}
				if _, ok := lookup(dep); ok {
					serial[name], serial[dep] = true, true
				}
			}
		}
		gates = append(gates, Gate{
			Name:     name,
			Argv:     []string{bin, "run", name},
			Source:   turboSource + name,
			Declared: true,
		})
	}
	for i := range gates {
		gates[i].Serial = serial[gates[i].Name]
	}
	return gates
}

// tsconfigHasProjectReferences reports whether the tsconfig tsc actually
// loads -- tsconfig.json at the project root -- names project references.
// Textual, like declaresPytest: tsconfig is often JSONC, and a parser that
// rejected comments would miss the file the compiler accepts.
func tsconfigHasProjectReferences(root string) bool {
	data, err := readSmall(filepath.Join(root, "tsconfig.json"))
	if err != nil {
		return false
	}
	return strings.Contains(string(data), `"references"`)
}

// declaresRuff is whether pyproject.toml configures ruff or lists it as a dependency.
func declaresRuff(data []byte, ok bool) bool {
	return ok && strings.Contains(string(data), "ruff")
}

// pythonTool is what `uv run` should be given for name: the bare name when
// pyproject.toml or uv.lock declares it, else the resolved path of a tool found
// on disk, else "" when there is none.
func pythonTool(proj *Project, name string, manifests *pythonManifestReader) string {
	for _, file := range []string{"pyproject.toml", "uv.lock"} {
		if data, ok := manifests.read(file); ok && strings.Contains(string(data), name) {
			return name
		}
	}
	return resolve(manifests.root, proj, name)
}

type pythonManifestReader struct {
	root  string
	files map[string]pythonManifestResult
}

type pythonManifestResult struct {
	data []byte
	ok   bool
}

func (m *pythonManifestReader) read(name string) ([]byte, bool) {
	if result, ok := m.files[name]; ok {
		return result.data, result.ok
	}
	data, err := readSmall(filepath.Join(m.root, name))
	result := pythonManifestResult{data: data, ok: err == nil}
	m.files[name] = result
	return result.data, result.ok
}

// declaresPytest reports whether a Python project has asked for pytest: named
// in a manifest (a dependency, a plugin, or its own config table), or given the
// layout pytest discovers. Textual, like every other manifest read here.
func declaresPytest(root string, pyproject []byte, pyprojectOK bool) bool {
	for _, name := range []string{"pytest.ini", "conftest.py", "tests", "test"} {
		if Exists(filepath.Join(root, name)) {
			return true
		}
	}
	if pyprojectOK && strings.Contains(string(pyproject), "pytest") {
		return true
	}
	for _, name := range []string{"setup.cfg", "tox.ini"} {
		if data, err := readSmall(filepath.Join(root, name)); err == nil && strings.Contains(string(data), "pytest") {
			return true
		}
	}
	return false
}

// ciPackageDirs lists the subdirectories the repository's CI workflows run
// commands in, relative to root and sorted.
func ciPackageDirs(root string) []string {
	files := ciFiles(root)
	var dirs []string
	for _, file := range files {
		data, err := readSmall(file)
		if err != nil {
			continue
		}
		for _, dir := range workingDirectories(string(data)) {
			rel := filepath.ToSlash(filepath.Clean(dir))
			if strings.Contains(dir, "${{") || strings.Contains(dir, "$(") || rel == "." || !filepath.IsLocal(rel) || slices.Contains(dirs, rel) {
				continue
			}
			dirs = append(dirs, rel)
		}
	}
	slices.Sort(dirs)
	return dirs
}

func ciPackageDirsContext(ctx context.Context, root string) []string {
	m, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo)
	if m == nil {
		return ciPackageDirs(root)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if dirs, ok := m.ciDirs[root]; ok {
		return dirs
	}
	dirs := ciPackageDirs(root)
	if m.ciDirs == nil {
		m.ciDirs = make(map[string][]string)
	}
	m.ciDirs[root] = dirs
	return dirs
}

// ciPackageGates adds one gate for each package in a subdirectory that no root
// gate reaches: a JavaScript package with its own lockfile that CI runs, or a
// Go module, Python project or Rust crate of its own that CI runs or that sits
// one or two levels down (nested.go). Detection from the root never looks below the root,
// a lockfile makes the package no workspace member, and a nested go.mod is
// outside the root module's ./..., so a Python repository's frontend/ or
// setup tool was checked by CI and not by gate.
//
// A JavaScript package without its own lockfile is skipped: it belongs to a
// workspace, and the workspace's own gates are what cover it. So is a package
// a root gate already enters (a make recipe's `cd frontend`, a package
// script's `--cwd frontend`): gating it again runs the same build twice at
// once, and `next build` refuses to share its directory.
//
// The gate is named for the directory, so a configured gate of that name
// overrides it the way it overrides a role, and runs what gate would detect
// from inside the package, roles only: shell and workflows stay with the
// repository's own gates, which already see every file.
func ciPackageGates(ctx context.Context, proj *Project) {
	for _, rel := range nestedCandidates(ctx, proj.Root) {
		ciPackageGate(ctx, proj, rel)
	}
}

// ciPackageGate gates the package at rel, or notes why it does not. What it
// adds says "CI" only for a directory a workflow names; one found by its
// manifest is a nested project.
func ciPackageGate(ctx context.Context, proj *Project, rel string) {
	notes, gates := len(proj.Notes), len(proj.Gates)
	gateNestedPackage(ctx, proj, rel)
	if slices.Contains(ciPackageDirsContext(ctx, proj.Root), rel) {
		return
	}
	for i := notes; i < len(proj.Notes); i++ {
		proj.Notes[i] = strings.Replace(proj.Notes[i], "CI runs ", "nested project ", 1)
	}
	for i := gates; i < len(proj.Gates); i++ {
		proj.Gates[i].Source = strings.Replace(proj.Gates[i].Source, "CI working-directory ", "nested project ", 1)
	}
}

func gateNestedPackage(ctx context.Context, proj *Project, rel string) {
	dir := filepath.Join(proj.Root, rel)
	if !nestedProject(ctx, proj.Root, dir) {
		return
	}
	name := filepath.ToSlash(rel)
	// A directory named like a role would shadow that role's own gate, so
	// its gate takes another name rather than going unrun.
	gateName := name
	if IsRole(name) || slices.Contains(aggregateNames, name) {
		gateName = name + "-dir"
	}
	entered, enteredBy := enteringText(ctx, proj, name)
	// A Go module is outside the root's ./..., so what a root gate that
	// enters it never runs (CI's golangci-lint, govulncheck) is run beside
	// it. Anything else a root gate enters is its own, whole.
	if entered != "" && !Exists(filepath.Join(dir, "go.mod")) {
		proj.Notes = append(proj.Notes, "CI runs "+name+"/, and "+enteredBy+" already enters it; not gated twice")
		return
	}
	sub, err := detectOne(context.WithValue(ctx, nestedPackageKey{}, true), dir)
	if err != nil {
		return
	}
	sub.Gates = dropRootOwnedRoles(ctx, proj.Root, dir, sub.Gates)
	var parts []Gate
	for _, g := range sub.Gates {
		// The root's audit covers the workspace; a package's own is not CI's run.
		if g.Name == "vuln" && strings.HasPrefix(g.Source, "convention: bun") {
			continue
		}
		if (slices.Contains(declaredNames, g.Name) || g.Name == "format") && (entered == "" || !strings.Contains(entered, enteredKey(g.Argv))) {
			parts = append(parts, g)
		}
	}
	if entered != "" && len(parts) == 0 {
		proj.Notes = append(proj.Notes, "CI runs "+name+"/, and "+enteredBy+" already enters it; not gated twice")
		return
	}
	// A role left empty there for want of a tool was never judged, so the
	// pass is not the whole gate passing.
	for _, sk := range sub.Skipped {
		if slices.Contains(declaredNames, sk.Role) || sk.Role == "format" {
			sk.Gate = gateName
			proj.Skipped = append(proj.Skipped, sk)
			proj.Notes = append(proj.Notes, name+"/: "+sk.Note)
		}
	}
	if len(parts) == 0 {
		proj.Notes = append(proj.Notes, "CI runs "+name+"/, but gate found no gates there; not run")
		return
	}
	if entered != "" {
		proj.Notes = append(proj.Notes, name+"/ is entered by "+enteredBy+", which never runs "+
			strings.Join(roleNames(parts), ", ")+"; those run as the "+name+" gate")
	}
	// A Go module under a JavaScript workspace finds that workspace
	// upward, and the root's install already runs it.
	for _, in := range sub.Installs {
		if in.Dir == dir {
			proj.Installs = append(proj.Installs, in)
		}
	}
	proj.Gates = append(proj.Gates, splitScanGate(gateName, dir, parts)...)
}

// splitScanGate chains a nested project's gates, with the vulnerability scan as
// a gate of its own: it fetches its advisory database, so a caller that runs
// the rest offline can still run it online.
func splitScanGate(name, dir string, parts []Gate) []Gate {
	var rest, scan []Gate
	for _, g := range parts {
		if g.Name == "vuln" {
			scan = append(scan, g)
		} else {
			rest = append(rest, g)
		}
	}
	var gates []Gate
	if len(rest) > 0 {
		gates = append(gates, packageGate(name, dir, rest))
	}
	if len(scan) > 0 {
		gates = append(gates, packageGate(name+"-vuln", dir, scan))
	}
	return gates
}

// enteringText is the text of every root gate that changes into the package
// name, and the source of the first one.
func enteringText(ctx context.Context, proj *Project, name string) (text, by string) {
	var entered strings.Builder
	re := entersPattern(name)
	for _, g := range proj.Gates {
		if t := gateTextContext(ctx, proj.Root, g); re.MatchString(t) {
			entered.WriteString("\n" + t)
			if by == "" {
				by = g.Source
			}
		}
	}
	return entered.String(), by
}

var (
	entersPatternMu sync.Mutex
	entersPatterns  = make(map[string]*regexp.Regexp)
)

func entersPattern(rel string) *regexp.Regexp {
	entersPatternMu.Lock()
	defer entersPatternMu.Unlock()
	if re := entersPatterns[rel]; re != nil {
		return re
	}
	re := regexp.MustCompile(`(?:^|[\s;&|(@+-])(?:cd|-C|--cwd)[\s=]+["']?(?:\./)?` +
		regexp.QuoteMeta(filepath.ToSlash(rel)) + `/?(?:["'\s;&|)]|$)`)
	entersPatterns[rel] = re
	return re
}

// Enters reports whether a shell command changes into rel, a directory
// relative to where the command runs: `cd rel`, `make -C rel`, `bun --cwd rel`.
// Textual, so a command that reaches the directory some other way is missed.
func Enters(command, rel string) bool {
	return entersPattern(rel).MatchString(command)
}

// gateText is everything a root gate runs that can be read without running
// it: its command, a package script's body (which its source carries), and
// for a make target the recipes of every target it depends on.
func gateText(root string, g Gate) string {
	text := g.Source + "\n" + shellJoin(g.Argv)
	if len(g.Argv) == 2 && g.Argv[0] == "make" {
		text += "\n" + makeRecipes(root, g.Argv[1])
	}
	return text
}

func gateTextContext(ctx context.Context, root string, g Gate) string {
	text := g.Source + "\n" + shellJoin(g.Argv)
	if len(g.Argv) == 2 && g.Argv[0] == "make" {
		_, recipes := makeClosureContext(ctx, root, g.Argv[1])
		text += "\n" + recipes
	}
	return text
}

// makeGraph is root's Makefile read textually: each target's prerequisites and
// recipe lines, and the plain `NAME := value` variables. Evaluating the file
// would mean running make.
type makeGraph struct {
	prereqs, recipes map[string][]string
	vars             map[string]string
	conditional      bool
}

type makeGraphResult struct {
	graph makeGraph
	ok    bool
}

var (
	makeVarDef      = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*(?:::|:|\?)?=\s*(.*?)\s*$`)
	makeConditional = regexp.MustCompile(`^\s*(?:ifn?eq|ifn?def|include|-include|sinclude)\b`)
)

func readMakeGraph(root string) (makeGraph, bool) {
	name, ok := makefileName(root)
	if !ok {
		return makeGraph{}, false
	}
	data, err := readSmall(filepath.Join(root, name))
	if err != nil {
		return makeGraph{}, false
	}
	g := makeGraph{prereqs: map[string][]string{}, recipes: map[string][]string{}, vars: map[string]string{}}
	var current []string
	for line := range strings.SplitSeq(strings.ReplaceAll(string(data), "\\\n", " "), "\n") {
		if strings.HasPrefix(line, "\t") {
			for _, t := range current {
				g.recipes[t] = append(g.recipes[t], line)
			}
			continue
		}
		if IsBlankOrComment(line) {
			continue
		}
		if makeConditional.MatchString(line) {
			g.conditional = true
		}
		if m := makeVarDef.FindStringSubmatch(line); m != nil {
			g.vars[m[1]] = m[2]
		}
		targets, deps, ok := makeRuleHead(line)
		if !ok {
			current = nil
			continue
		}
		current = targets
		for _, t := range current {
			g.prereqs[t] = append(g.prereqs[t], strings.Fields(strings.ReplaceAll(deps, "|", " "))...)
		}
	}
	return g, true
}

// makeRecipes returns the recipe lines of target and of every prerequisite it
// reaches in root's Makefile.
func makeRecipes(root, target string) string {
	_, recipes := makeClosure(root, target)
	return recipes
}

// makeClosure is target, every prerequisite it runs first, and all their
// recipes.
func makeClosure(root, target string) (targets []string, recipes string) {
	g, ok := readMakeGraph(root)
	if !ok {
		return nil, ""
	}
	return graphClosure(g, target)
}

func makeClosureContext(ctx context.Context, root, target string) (targets []string, recipes string) {
	parse := readMakeGraph
	memo, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo)
	var g makeGraph
	var ok bool
	if memo == nil {
		g, ok = parse(root)
	} else {
		memo.mu.Lock()
		if memo.graphs == nil {
			memo.graphs = map[string]makeGraphResult{}
		}
		result, hit := memo.graphs[root]
		if !hit {
			if memo.parseGraph != nil {
				parse = memo.parseGraph
			}
			result.graph, result.ok = parse(root)
			memo.graphs[root] = result
		}
		memo.mu.Unlock()
		g, ok = result.graph, result.ok
	}
	if !ok {
		return nil, ""
	}
	return graphClosure(g, target)
}

func graphClosure(g makeGraph, target string) (targets []string, recipes string) {
	var lines []string
	seen := map[string]bool{}
	queue := []string{target}
	for len(queue) > 0 {
		t := queue[0]
		queue = queue[1:]
		if seen[t] {
			continue
		}
		seen[t] = true
		targets = append(targets, t)
		lines = append(lines, g.recipes[t]...)
		queue = append(queue, g.prereqs[t]...)
	}
	return targets, strings.Join(lines, "\n")
}

var makeVarRef = regexp.MustCompile(`\$[({]([A-Za-z_][A-Za-z0-9_]*)[)}]`)

// makeSteps is the commands target's recipe runs, one per line, each as the
// shell would get it from make. It reports false where make would do
// something a textual read cannot follow: a prerequisite (order and
// recursion), a conditional or include, an ignored-error `-` line, a variable
// that is not a plain assignment (`$(MAKE)`, `$(shell ...)`), or no recipe.
// Lines that only print are left out.
func makeSteps(root, target string) ([]string, bool) {
	g, ok := readMakeGraph(root)
	if !ok || g.conditional || len(g.prereqs[target]) > 0 || len(g.recipes[target]) == 0 {
		return nil, false
	}
	var out []string
	for _, line := range g.recipes[target] {
		line = strings.TrimLeft(line, "\t @")
		if line == "" || strings.HasPrefix(line, "-") || strings.HasPrefix(line, "+") {
			return nil, false
		}
		if f := strings.Fields(line); (f[0] == "printf" || f[0] == "echo") && !strings.ContainsAny(line, "&|;<>`") {
			continue
		}
		line = strings.TrimSpace(makeVarRef.ReplaceAllStringFunc(line, func(ref string) string {
			if v, ok := g.vars[ref[2:len(ref)-1]]; ok && !strings.Contains(v, "$") {
				return v
			}
			return ref
		}))
		if strings.Contains(strings.ReplaceAll(line, "$$", ""), "$") {
			return nil, false
		}
		line = strings.ReplaceAll(line, "$$", "$")
		out = append(out, line)
	}
	return out, len(out) > 0
}

// MakeSteps is makeSteps for callers outside the package.
func MakeSteps(root, target string) ([]string, bool) { return makeSteps(root, target) }

// packageGate folds a package's gates into one command. Turbo tasks become a
// single `turbo run`, which keeps turbo's own concurrency and cache; anything
// else runs in order under sh, stopping at the first failure.
func packageGate(name, dir string, parts []Gate) Gate {
	roles := make([]string, len(parts))
	commands := make([]string, len(parts))
	turbo := true
	for i, g := range parts {
		roles[i] = g.Name
		commands[i] = shellJoin(g.Argv)
		turbo = turbo && strings.HasPrefix(g.Source, turboSource) && g.Argv[0] == parts[0].Argv[0]
	}
	g := Gate{
		Name:   name,
		Dir:    dir,
		Parts:  parts,
		Source: "CI working-directory " + name + ": " + strings.Join(roles, ", ") + " as detected there",
	}
	if turbo {
		g.Argv = append([]string{parts[0].Argv[0], "run"}, roles...)
		return g
	}
	g.Summary = strings.Join(commands, " && ")
	g.Argv = []string{"sh", "-c", g.Summary}
	return g
}

// shellSafe is what a word may hold and still reach sh unquoted.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellJoin renders argv as one sh command line: a resolved binary path can
// hold a space, and sh would split it.
func shellJoin(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		if shellSafe.MatchString(a) {
			words[i] = a
		} else {
			words[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(words, " ")
}

// nodeTool is name's resolved path, or where it will be once the frozen
// install has run, when package.json declares dep and an install is due.
func nodeTool(root string, proj *Project, pkg PackageJSON, name, dep string) string {
	if bin := resolve(root, proj, name); bin != "" {
		return bin
	}
	_, inDeps := pkg.Dependencies[dep]
	_, inDev := pkg.DevDeps[dep]
	// The Node install, when there is one, is listed first; a lone uv
	// install never creates node_modules.
	if (inDeps || inDev) && len(proj.Installs) > 0 && proj.Installs[0].Argv[0] != "uv" {
		return filepath.Join(proj.Installs[0].Dir, "node_modules", ".bin", name)
	}
	return ""
}

// siblingTsconfigs are the tsconfig.<name>.json files beside the root
// tsconfig.json, sorted, that are not build configs: `tsconfig.build.json`
// compiles what the root config already checks.
func siblingTsconfigs(root string) []string {
	files, _ := filepath.Glob(filepath.Join(root, "tsconfig.*.json"))
	var names []string
	for _, f := range files {
		name := filepath.Base(f)
		if name != "tsconfig.build.json" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// testExts are the extensions bun test collects test files in.
var testExts = []string{".ts", ".tsx", ".js", ".jsx", ".mjs"}

// bunTestMarkers are the name patterns bun test collects: *.test.*, *.spec.*,
// *_test.* and *_spec.*.
var bunTestMarkers = []string{".test.", ".spec.", "_test.", "_spec."}

// hasBunTests reports whether a file bun test would collect sits in root
// outside the skipped directories.
func hasBunTests(root string) bool {
	found := false
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // one unreadable directory must not hide the rest
		}
		if found {
			return fs.SkipAll
		}
		if d.IsDir() {
			if path != root && skippedDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		found = slices.Contains(testExts, filepath.Ext(name)) &&
			slices.ContainsFunc(bunTestMarkers, func(marker string) bool { return strings.Contains(name, marker) })
		return nil
	})
	return found
}

// toolKey is the part of a gate's command that names what it runs, for asking
// whether some other command already runs it: `go vet` for a go command, the
// tool itself behind `uv run` or `bun run`.
func toolKey(argv []string) string {
	words := slices.Clone(argv)
	if len(words) >= 2 && (words[0] == "uv" || words[0] == "bun") && words[1] == "run" {
		words = words[2:]
	}
	if len(words) == 0 {
		return ""
	}
	key := filepath.Base(words[0])
	if key == "go" && len(words) > 1 {
		key += " " + words[1]
	}
	return key
}

func roleNames(gates []Gate) []string {
	names := make([]string, len(gates))
	for i, g := range gates {
		names[i] = g.Name
	}
	return names
}

// WholeCIRoot reports the project root when argv is that project's whole CI
// run: `<npm|pnpm|bun> run X`, `yarn X` or `make X` with X an aggregate name
// (ci, check, verify, validate) the project's own package.json or Makefile
// defines. Any other command, or an aggregate the project does not define,
// is not a full pass. Nor is one beside which a bare run would still run
// other gates (shell, canon, workflows, roles the aggregate never calls):
// the pass would vouch for checks that never ran.
func WholeCIRoot(ctx context.Context, dir string, argv []string) (string, bool) {
	name, ok := PackageScript(argv)
	if !ok {
		if len(argv) != 2 || argv[0] != "make" {
			return "", false
		}
		name = argv[1]
	}
	if !slices.Contains(aggregateNames, name) {
		return "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	root := locateProject(abs).Root
	var defined bool
	if argv[0] == "make" {
		defined = slices.ContainsFunc(makefileGates(ctx, root), func(g Gate) bool { return g.Name == name })
	} else {
		pkg, ok := readPackage(ctx, filepath.Join(root, "package.json"))
		_, has := pkg.Scripts[name]
		defined = ok && has
	}
	if !defined {
		return root, false
	}
	proj, err := Detect(ctx, root)
	return root, err == nil && !slices.ContainsFunc(proj.Gates, func(g Gate) bool { return g.Name != name })
}

// selfPath is this binary: the workflows gate re-enters gate for the
// allowed-actions half, which has no program of its own.
func selfPath() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return "gate"
}

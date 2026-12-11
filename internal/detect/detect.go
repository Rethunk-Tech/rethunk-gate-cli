// Package detect works out which gates a project has and how to run them.
//
// The shape follows a measurement. Across the fleet it was written for,
// declared gate scripts are the common case, not the gap: of 71 package.json
// files, 55 declare a test script and 52 declare typecheck; 19 of 29 Makefiles
// declare lint. So this is primarily a reader of what a project already says
// about itself, and the built-in tool ladder is only a fallback for the
// minority that declare nothing. Inferring a command when the project already
// declares one would silently bypass the pipeline its authors intended.
package detect

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// Gate is one runnable check.
type Gate struct {
	// Name is the role: build, format, typecheck, lint, knip, workflows, markdown, shell, canon, test, vuln.
	Name string

	// Argv is the command, executed directly rather than through a shell.
	Argv []string

	// Source says where this came from, so --list can be inspected rather
	// than trusted.
	Source string

	// Shadowed lists other DECLARATIONS found for the same role that this
	// one outranks. Never resolved silently -- reported.
	//
	// Conventions never appear here. A convention is something gate inferred,
	// not something the project said, so recording those would fire on nearly
	// every repository and turn a real signal into noise nobody reads.
	Shadowed []string

	// Serial is true when the project declared that this gate depends on
	// another gate's result, so the two cannot overlap. Detection never infers
	// this -- it reads an ordering the project already wrote down.
	Serial bool

	// Needs names the gates a leftover aggregate step waits for: every gate
	// that took a step before it in the `&&` chain. The chain is an order
	// the project wrote; detection does not invent one.
	Needs []string

	// Declared is true when this came from a manifest the project maintains,
	// rather than from the fallback ladder. Only declared gates can shadow.
	Declared bool

	// Summary replaces the joined argv on the one line gate prints, for a
	// gate whose command is not readable at that length. Only the shell gate
	// sets it: shellcheck takes every script as an argument, which measured
	// 3,263 characters on the largest repository in this fleet -- twenty
	// terminal rows for a tool whose whole premise is one line on screen.
	//
	// Argv is untouched, so what runs is unchanged and --json still carries
	// the whole command for a consumer that has to reproduce it.
	Summary string

	// Dir is where this gate runs, when that is not Project.Root. Only a
	// CI-run package in a subdirectory sets it.
	Dir string

	// Parts is, for a CI-run package, the per-role gates it joins into one
	// command, so a run that selects roles can pick the ones it wants.
	Parts []Gate

	// Env is what a CI step sets for the script it runs, carried so the
	// gate runs it the way CI does.
	Env map[string]string

	// Timeout is a default for this gate where the global one cannot fit what
	// it runs; zero keeps the global. A flag or a .gate.toml key still wins.
	Timeout time.Duration
}

// Display is the command as a reader would type it, or the gate's own summary
// where the command is too long to be read at all.
func (g Gate) Display() string {
	if g.Summary != "" {
		return g.Summary
	}
	return strings.Join(g.Argv, " ")
}

// Project is what a directory turned out to be.
type Project struct {
	// env is the environment tools are looked up in; nil means the process's.
	env env.Env

	// Unreached are package scripts and Makefile targets named like tests
	// that no gate runs.
	Unreached []string

	// Root is the nearest directory holding a recognised manifest.
	Root string

	// Workspace is the nearest directory above Root holding a lockfile or
	// turbo.json, when one exists. 71 package.json files against 32 bun.lock
	// in the fleet means most packages are workspace members, so "nearest
	// manifest" and "workspace root" are usually different.
	Workspace string

	// Installs are the installs gate runs once each, before any gate: a Node
	// lockfile's frozen install, then `uv sync --locked` where a uv.lock is
	// present. Gates run against whatever node_modules or .venv holds, and
	// one from an older lockfile typechecks code CI rejects. The workspace's
	// Node install comes first; each CI-run package with its own lockfile
	// adds its own. Empty without a lockfile.
	Installs []Install

	Gates []Gate

	// Notes explain what was found and what was deliberately skipped.
	Notes []string

	// Skipped is every note in Notes that reports a role left empty for want
	// of a tool. Configuration can still fill that role, and detection never
	// reads configuration, so the merge needs the role to withdraw the note.
	Skipped []Skip

	// Warnings are what the caller found wrong with the set of gates after
	// configuration was merged: a tool CI runs that no gate does. Detection
	// never sets them, because the answer needs the final gate list.
	Warnings []string
}

// Install is one frozen install and the directory it runs in.
type Install struct {
	Dir  string
	Argv []string
}

// gateOrder is the order gates run in. Build first because a test that needs
// its artifact must not run before it exists; vuln last because it is advisory
// rather than a compile-time answer.
//
// A role missing from this list never reaches Project.Gates, silently. Adding
// or renaming one means editing here in the same change.
var gateOrder = []string{"build", "tools", "format", "typecheck", "lint", "deptry", "knip", "workflows", "markdown", "shell", "canon", "gitleaks", "test", "test:e2e", "fuzz", "vuln"}

// IsRole reports whether name is one of the gate roles. Role names carry no
// path separator and no leading dash, so an exact match is enough to tell one
// from a command.
func IsRole(name string) bool { return slices.Contains(gateOrder, name) }

// Roles lists every gate role, in the order gates run.
func Roles() []string { return slices.Clone(gateOrder) }

// Detect inspects dir and everything above it, and reports the gates it can
// run. It never executes a program the project chose. The one spawn is git
// ls-files for the shell gate: a fixed argv, with core.fsmonitor emptied so a
// repository cannot name a program for git to run.
func Detect(ctx context.Context, dir string) (Project, error) {
	ctx = context.WithValue(ctx, filesMemoKey{}, &filesMemo{m: map[string]filesResult{}})
	proj, err := detectOne(ctx, dir)
	if err != nil {
		return proj, err
	}
	ciPackageGates(ctx, &proj)
	ciScriptGates(&proj)
	return proj, nil
}

// detectOne is Detect for one project, without the CI-run packages beneath it.
func detectOne(ctx context.Context, dir string) (Project, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Project{}, err
	}

	proj := locateProject(abs)
	proj.env = env.From(ctx)
	proj.Unreached = unreachedTests(proj.Root)
	c := newClaims()

	// Highest precedence first. A Makefile target is a deliberate wrapper --
	// it usually adds flags the bare convention would miss -- so it outranks
	// a package script, and both outrank anything merely inferred.
	for _, g := range makefileGates(proj.Root) {
		c.claim(g)
	}
	// Turbo outranks the package scripts it orchestrates: where a task graph is
	// declared, `turbo run test` is the project's real entry point and already
	// handles caching and cross-package ordering.
	if gates := turboGates(proj.workspaceOrRoot(), &proj); len(gates) > 0 {
		proj.Notes = append(proj.Notes, "turbo.json found; delegating to turbo rather than scheduling its tasks here")
		for _, g := range gates {
			c.claim(g)
		}
	}
	for _, g := range packageJSONGates(proj.Root, proj.workspaceOrRoot()) {
		c.claim(g)
	}
	convention, skipped := conventionGates(ctx, proj.Root, &proj)
	for _, g := range convention {
		c.claim(g)
	}
	// A gate the ladder could not build is said out loud rather than dropped,
	// but only where the role is still empty: a declaration outranks the
	// convention that would have filled it, and a listing that shows the gate
	// beside a note that it was skipped contradicts itself.
	for _, s := range skipped {
		if _, claimed := c.byName[s.Role]; !claimed {
			proj.Notes = append(proj.Notes, s.Note)
			proj.Skipped = append(proj.Skipped, s)
		}
	}

	// One aggregate at most, whichever the project spelled first in
	// aggregateNames. Several are the same thing under several names, and
	// running two of them runs the pipeline twice.
	var aggregate Gate
	var hasAggregate bool
	for _, name := range aggregateNames {
		if g, ok := c.byName[name]; ok && !hasAggregate {
			aggregate, hasAggregate = g, true
		}
		delete(c.byName, name)
	}

	for _, name := range gateOrder {
		if g, ok := c.byName[name]; ok {
			proj.Gates = append(proj.Gates, g)
		}
	}
	for _, chain := range c.shadowOrder {
		if !ciRunsToolchain(ctx, proj.Root, chain) {
			proj.Notes = append(proj.Notes, chain+" gates share roles with another toolchain here, but CI never runs "+chain+"; not run")
			continue
		}
		proj.Gates = append(proj.Gates, shadowedGate(proj.Root, chain, c.shadowed[chain], &proj))
	}
	if hasAggregate {
		addAggregate(&proj, aggregate)
	}
	return proj, nil
}

// ProjectRoot is the project root gate finds above dir, without detecting
// any gates.
func ProjectRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return locateProject(abs).Root, nil
}

// locateProject finds the project root and workspace above abs, and the
// installs their lockfiles call for.
func locateProject(abs string) Project {
	proj := Project{Root: abs}
	if root, ok := findUp(abs, manifestNames); ok {
		proj.Root = root
	} else if root, ok := findUpFunc(abs, hasDotnetManifest); ok {
		proj.Root = root
	}
	if ws, ok := findUp(proj.Root, workspaceNames); ok {
		proj.Workspace = ws
		if argv := frozenInstall(ws); argv != nil {
			proj.Installs = append(proj.Installs, Install{Dir: ws, Argv: argv})
		}
	}
	// A separate walk. uv.lock is not in workspaceNames: findUp returns the
	// first directory holding any listed name, so a closer uv.lock would
	// hide a Node lockfile and its install. Both run when both exist.
	if uvRoot, ok := findUp(proj.Root, uvLockNames); ok {
		if argv := uvInstall(uvRoot); argv != nil {
			proj.Installs = append(proj.Installs, Install{Dir: uvRoot, Argv: argv})
		}
	}
	return proj
}

// gateClaims holds the gates collected so far, one per role.
type gateClaims struct {
	byName map[string]Gate
	// shadowed is the convention gates of one toolchain that lost a role to
	// another source in the same directory: a Go module beside a package.json
	// that declares build, lint and test. Dropping them left CI's go build,
	// vet and race tests unrun.
	shadowed    map[string][]Gate
	shadowOrder []string
}

func newClaims() *gateClaims {
	return &gateClaims{byName: map[string]Gate{}, shadowed: map[string][]Gate{}}
}

func (c *gateClaims) claim(g Gate) {
	existing, taken := c.byName[g.Name]
	if !taken {
		c.byName[g.Name] = g
		return
	}
	if chain, lost := conventionToolchain(g.Source); lost && shadowsAcross(chain, existing.Source) {
		if _, seen := c.shadowed[chain]; !seen {
			c.shadowOrder = append(c.shadowOrder, chain)
		}
		c.shadowed[chain] = append(c.shadowed[chain], g)
	}
	// turbo runs the package script of the same name, so those two are
	// one declaration written in two places rather than two that
	// disagree. Reporting it would fire on the ordinary monorepo shape
	// -- and the fix a shadow warning names, removing one of them,
	// would break the project.
	if strings.HasPrefix(existing.Source, turboSource) && strings.HasPrefix(g.Source, packageSource) {
		return
	}
	// Two declarations for one role. The winner was decided by the
	// order these are collected in, and the loser is recorded rather
	// than dropped: quietly choosing between two stated intents is the
	// one behaviour that would make this untrustable.
	if g.Declared && existing.Display() != g.Display() {
		existing.Shadowed = append(existing.Shadowed, g.Source+": "+g.Display())
		c.byName[g.Name] = existing
	}
}

// addAggregate runs the project's aggregate gate only when declining it would
// leave the project unchecked.
//
// An aggregate target means "run the whole pipeline", and running it beside
// the gates it aggregates runs each of them twice -- which is only true
// when gate claimed those gates. A repository can declare twelve check
// targets under none of the role names, leaving one inferred convention
// gate as everything gate claims; there the aggregate is the only thing
// that runs what the project actually checks, and refusing it leaves the
// repository unchecked. So the refusal is conditional on the duplication
// being real, and the decision is stated either way -- a note that appeared
// in only one case would read as a bug in the other.
//
// The gates it would aggregate are declaredNames, whatever supplied them:
// an inferred `go test` is still the test the project's ci target runs.
// "workflows" is not among them, for the reason declaredNames already
// gives -- linting workflow files is a different thing from a ci target,
// and it was the whole claimed set in the repository measured above.
//
// Appended after gateOrder rather than placed in it, because the aggregate
// is not a role -- it is every role at once, so no position among them is
// the right one.
func addAggregate(proj *Project, aggregate Gate) {
	if g, ok := aggregateOwnGate(proj, aggregate); ok {
		proj.Notes = append(proj.Notes, aggregate.Source+
			" found and run: it runs commands no other gate here does")
		proj.Gates = append(proj.Gates, g)
		return
	}
	if slices.ContainsFunc(proj.Gates, func(g Gate) bool { return slices.Contains(declaredNames, g.Name) }) {
		proj.Notes = append(proj.Notes, aggregate.Source+
			" found but not run: it aggregates the gates gate is already scheduling")
		return
	}
	proj.Notes = append(proj.Notes, aggregate.Source+
		" found and run: gate claimed none of the gates it aggregates, so declining it would leave this project unchecked")
	proj.Gates = append(proj.Gates, aggregate)
}

// aggregateOwnGate is the gate for the parts of a package-script aggregate
// that are not references to other scripts: `check` that is just `astro
// check` is the project's only run of it, whatever roles exist beside it.
func aggregateOwnGate(proj *Project, aggregate Gate) (Gate, bool) {
	if !strings.HasPrefix(aggregate.Source, packageSource) {
		return Gate{}, false
	}
	pkg, ok := ReadPackageJSON(filepath.Join(proj.Root, "package.json"))
	if !ok {
		return Gate{}, false
	}
	rest, earlier, whole := aggregateRest(pkg.Scripts[aggregate.Name])
	switch {
	case whole:
		return aggregate, true
	case len(rest) > 0:
		aggregate.Argv = []string{"sh", "-c", strings.Join(rest, " && ")}
		aggregate.Needs = existingNeeds(proj.Gates, earlier)
		return aggregate, true
	}
	return Gate{}, false
}

func (p Project) workspaceOrRoot() string {
	if p.Workspace != "" {
		return p.Workspace
	}
	return p.Root
}

var manifestNames = []string{"go.mod", "package.json", "pyproject.toml", "Cargo.toml", "Makefile"}

// nodeManager is one Node package manager: the lockfiles that name it and the
// argv that runs a script and installs from the lockfile. The slice order is
// the precedence: bun before yarn, npm, and pnpm, so a stray pnpm-lock.yaml
// beside bun.lock does not steal the runner. Both bun spellings (the text
// bun.lock and the binary bun.lockb) say the same thing; half-recognising a
// project leaves resolve searching the wrong bin directory and a global tool
// winning over the project's own.
type nodeManager struct {
	name    string
	locks   []string
	run     []string
	install []string
}

var nodeManagers = []nodeManager{
	{"bun", []string{"bun.lock", "bun.lockb"}, []string{"bun", "run"}, []string{"bun", "install", "--frozen-lockfile"}},
	{"yarn", []string{"yarn.lock"}, []string{"yarn", "run"}, []string{"yarn", "install", "--frozen-lockfile"}},
	// A shrinkwrap is npm's publishable package-lock.json.
	{"npm", []string{"package-lock.json", "npm-shrinkwrap.json"}, []string{"npm", "run"}, []string{"npm", "ci"}},
	{"pnpm", []string{"pnpm-lock.yaml"}, []string{"pnpm", "run"}, []string{"pnpm", "install", "--frozen-lockfile"}},
}

// NodeLock is a lockfile present in a directory and the manager it names.
type NodeLock struct{ Manager, File string }

// NodeLockfiles lists the Node lockfiles in dir in precedence order, so the
// first is the manager that runs the project. Exported for doctor, which asks
// the same questions about a repository.
func NodeLockfiles(dir string) []NodeLock {
	var out []NodeLock
	for _, m := range nodeManagers {
		for _, name := range m.locks {
			if Exists(filepath.Join(dir, name)) {
				out = append(out, NodeLock{m.name, name})
			}
		}
	}
	return out
}

// nodeManagerFor is the first manager whose lockfile is in dir.
func nodeManagerFor(dir string) (nodeManager, bool) {
	locks := NodeLockfiles(dir)
	if len(locks) == 0 {
		return nodeManager{}, false
	}
	return nodeManagers[slices.IndexFunc(nodeManagers, func(m nodeManager) bool { return m.name == locks[0].Manager })], true
}

// IsBunWorkspace reports whether dir holds a bun lockfile.
func IsBunWorkspace(dir string) bool {
	return slices.ContainsFunc(NodeLockfiles(dir), func(l NodeLock) bool { return l.Manager == "bun" })
}

var workspaceNames = slices.Concat(turboNames, nodeLockNames())

func nodeLockNames() []string {
	var names []string
	for _, m := range nodeManagers {
		names = append(names, m.locks...)
	}
	return names
}

// uvLockNames is the lockfile `uv sync --locked` reads. Kept out of
// workspaceNames so it cannot win the Node workspace walk.
var uvLockNames = []string{"uv.lock"}

// findUp walks from dir upward for the first directory containing any of
// names, stopping at the enclosing repository's root: a submodule without its
// own lockfile must not install, or gate, its superproject.
func findUp(dir string, names []string) (string, bool) {
	return findUpFunc(dir, func(d string) bool {
		return slices.ContainsFunc(names, func(name string) bool { return Exists(filepath.Join(d, name)) })
	})
}

// hasDotnetManifest reports a solution or project file in dir; their names
// vary, so manifestNames cannot list them.
func hasDotnetManifest(dir string) bool {
	for _, pat := range []string{"*.sln", "*.slnx", "*.csproj", "*.fsproj"} {
		if m, _ := filepath.Glob(filepath.Join(dir, pat)); len(m) > 0 {
			return true
		}
	}
	return false
}

func findUpFunc(dir string, found func(string) bool) (string, bool) {
	for {
		if found(dir) {
			return dir, true
		}
		if Exists(filepath.Join(dir, ".git")) {
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// Exists reports whether a path is present.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

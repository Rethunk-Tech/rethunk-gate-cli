package detect

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// detect runs Detect and fails the test if it could not.
func detect(t *testing.T, dir string) Project {
	t.Helper()
	return detectCtx(t.Context(), t, dir)
}

func detectCtx(ctx context.Context, t *testing.T, dir string) Project {
	t.Helper()
	proj, err := Detect(ctx, dir)
	qt.Assert(t, qt.IsNil(err))
	return proj
}

// withEnv is ctx with one more KEY=VALUE for detection's child processes. It
// stands in for t.Setenv, which would forbid t.Parallel.
func withEnv(ctx context.Context, kv string) context.Context {
	return env.With(ctx, append(slices.Clone(env.From(ctx)), kv))
}

// turboProject is a Bun project with turbo installed, holding the two
// manifests given, and returns its directory.
func turboProject(t *testing.T, packageJSON, turboJSON string) string {
	t.Helper()
	dir := t.TempDir()
	testutil.WriteTree(t, dir, map[string]string{
		"package.json": packageJSON,
		"turbo.json":   turboJSON,
		"bun.lock":     "",
	})
	testutil.WriteExecutable(t, dir, "node_modules/.bin/turbo")
	return dir
}

// fakeDotnetCtx is a context whose PATH holds nothing but a dotnet, when
// installed, and whose GIT_DIR names no repository under root, so neither the
// machine's SDK nor an enclosing checkout decides what is detected.
func fakeDotnetCtx(t *testing.T, root string, installed bool) context.Context {
	t.Helper()
	bin := t.TempDir()
	if installed {
		// Windows finds a command by extension and has no /bin/true.
		if runtime.GOOS == "windows" {
			testutil.Write(t, bin, "dotnet.exe", "")
		} else if err := os.Symlink("/bin/true", filepath.Join(bin, "dotnet")); err != nil {
			t.Fatal(err)
		}
	}
	return withEnv(withPath(t, bin), "GIT_DIR="+filepath.Join(root, ".not-a-git-dir"))
}

func withPath(t *testing.T, path string) context.Context {
	return withEnv(t.Context(), "PATH="+path)
}

func gateNamed(t *testing.T, proj Project, name string) Gate {
	t.Helper()
	for _, g := range proj.Gates {
		if g.Name == name {
			return g
		}
	}
	t.Fatalf("no %q gate in %v", name, proj.Gates)
	return Gate{}
}

// hasNote reports whether detection explained something. Notes are how a
// deliberate omission is distinguished from silence, so several tests ask
// this same question.
func hasNote(proj Project, substr string) bool {
	return slices.ContainsFunc(proj.Notes, func(n string) bool {
		return strings.Contains(n, substr)
	})
}

// Rule 1, and the case most likely to regress silently. Most package.json
// files declare a typecheck script, so
// inferring `tsc` while the project declares its own command would bypass the
// intended pipeline in the majority case, not an edge case.
func TestDeclaredScriptBeatsTheInferredCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"typecheck":"tsc -p tsconfig.build.json"}}`)
	testutil.Write(t, dir, "bun.lock", "")
	testutil.WriteExecutable(t, dir, "node_modules/.bin/tsc")

	typecheck := gateNamed(t, detect(t, dir), "typecheck")
	qt.Check(t, qt.Equals(typecheck.Display(), "bun run typecheck"))
	qt.Check(t, qt.StringContains(typecheck.Source, "package.json"))
	// A convention losing to a declaration is the design working, not a
	// disagreement, so it must not be reported as one.
	qt.Check(t, qt.HasLen(typecheck.Shadowed, 0),
		qt.Commentf("a convention was reported as shadowed"))
}

// Rule 2. Measured on the machine this was built for, turbo and pyrefly are
// NOT on PATH -- they live in node_modules/.bin and .venv/bin. Detection that
// only consulted PATH would report the best tools absent while installed, and
// a gate built from the bare name would then fail to execute.
func TestFallbackResolvesProjectLocalBinaryAbsentFromPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"name":"demo"}`)
	testutil.Write(t, dir, "bun.lock", "")
	biome := testutil.WriteExecutable(t, dir, "node_modules/.bin/biome")

	lint := gateNamed(t, detect(t, dir), "lint")
	qt.Check(t, qt.Equals(lint.Argv[0], biome),
		qt.Commentf("a bare name is not on PATH and would fail to execute"))
	// Display() is the string the caller sees in --list and in the verdict, so
	// it has to carry the resolved path too -- argv alone being right would
	// still leave the reader unable to tell which biome ran.
	qt.Check(t, qt.IsTrue(strings.HasPrefix(lint.Display(), biome)),
		qt.Commentf("lint = %q", lint.Display()))
}

// Two manifests declaring the same role differently is the case that must
// never be resolved quietly. Measured: zero repositories in this fleet
// currently have both a Makefile and a package.json, so this is a guard
// against a shape that does not exist yet rather than one seen in the wild.
func TestCompetingDeclarationsAreReportedNotResolvedSilently(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "test:\n\tgo test ./...\n")
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"vitest run"}}`)
	testutil.Write(t, dir, "bun.lock", "")

	test := gateNamed(t, detect(t, dir), "test")
	// The Makefile wins: a target that exists is a deliberate wrapper, and
	// usually adds flags the other declaration would miss.
	qt.Check(t, qt.Equals(test.Display(), "make test"),
		qt.Commentf("Makefile outranks package.json"))
	qt.Assert(t, qt.HasLen(test.Shadowed, 1),
		qt.Commentf("the package.json declaration was not recorded"))
	qt.Check(t, qt.StringContains(test.Shadowed[0], "vitest run"),
		qt.Commentf("the shadow does not name the ignored command"))
}

// turbo orchestrates the package script of the same name, so the two are one
// declaration written twice rather than two that disagree. Measured: this is
// the ordinary monorepo shape -- 12 of the fleet's repositories have both --
// so reporting it would put a warning on every run of each of them, and the
// fix a shadow warning names, removing one declaration, would break them.
func TestTurboDoesNotShadowThePackageScriptItRuns(t *testing.T) {
	t.Parallel()
	dir := turboProject(t, `{"scripts":{"build":"next build"}}`, `{"tasks":{"build":{}}}`)

	build := gateNamed(t, detect(t, dir), "build")
	qt.Check(t, qt.StringContains(build.Display(), "turbo run build"),
		qt.Commentf("turbo did not win the role it orchestrates"))
	qt.Check(t, qt.HasLen(build.Shadowed, 0),
		qt.Commentf("the script turbo runs was reported as a competing declaration: %v", build.Shadowed))
}

// A task that only ever runs at the repository root is declared "//#lint", but
// `turbo run lint` still resolves and caches it. Keying detection on the bare
// name alone left those projects reporting the raw package script, so the gate
// ran uncached beside a warm turbo cache.
func TestTurboRootTaskCoversTheGate(t *testing.T) {
	t.Parallel()
	dir := turboProject(t, `{"scripts":{"lint":"biome check ."}}`, `{"tasks":{"//#lint":{}}}`)

	lint := gateNamed(t, detect(t, dir), "lint")
	qt.Check(t, qt.StringContains(lint.Display(), "turbo run lint"),
		qt.Commentf("a root-only task did not claim the role turbo runs for it"))
}

// A Next project's typecheck runs next typegen and its build clears and rewrites
// .next, so the two race when overlapped. The project already states that edge as
// turbo `dependsOn`, and stating it twice -- once more in .gate.toml -- is the
// duplication this reads away.
func TestTurboDependsOnBetweenRolesSerialisesBoth(t *testing.T) {
	t.Parallel()
	dir := turboProject(t, `{"scripts":{"build":"next build","typecheck":"tsc --noEmit","lint":"biome check ."}}`, `{"tasks":{"build":{},"typecheck":{"dependsOn":["build"]},"lint":{}}}`)

	proj := detect(t, dir)
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "build").Serial),
		qt.Commentf("the depended-on gate must join the ordered group"))
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "typecheck").Serial),
		qt.Commentf("the dependent gate must join the ordered group"))
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "lint").Serial),
		qt.Commentf("a gate in no dependsOn edge must still run concurrently"))
}

// "^build" orders a package against its dependencies inside one turbo run. It
// says nothing about this project's build gate racing its typecheck gate, so
// reading it as an ordering would serialise runs that never needed it.
func TestTurboTopologicalDependsOnDoesNotSerialise(t *testing.T) {
	t.Parallel()
	dir := turboProject(t, `{"scripts":{"build":"tsc","typecheck":"tsc --noEmit"}}`, `{"tasks":{"build":{"dependsOn":["^build"]},"typecheck":{}}}`)

	proj := detect(t, dir)
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "build").Serial),
		qt.Commentf("a topological edge was read as a gate ordering"))
}

// Detection must never execute anything -- it reads manifests and stats
// files. A fixture whose "tools" would fail loudly if run proves it.
func TestDetectRunsNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "test:\n\ttouch "+filepath.Join(dir, "SHOULD-NOT-EXIST")+"\n")

	detect(t, dir)

	_, err := os.Stat(filepath.Join(dir, "SHOULD-NOT-EXIST"))
	qt.Assert(t, qt.IsNotNil(err), qt.Commentf("Detect executed a Makefile target"))
}

// A workspace member is the common shape: most packages sit under a root
// that holds the lockfile.
func TestWorkspaceRootIsFoundAboveThePackage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "bun.lock", "")
	pkg := filepath.Join(root, "packages", "web")
	testutil.Write(t, pkg, "package.json", `{"scripts":{"test":"bun test"}}`)

	proj := detect(t, pkg)
	qt.Check(t, qt.Equals(proj.Root, pkg))
	qt.Check(t, qt.Equals(proj.Workspace, root), qt.Commentf("want the lockfile root"))
	// The local package's script runs, resolved through the workspace's
	// package manager.
	qt.Check(t, qt.Equals(gateNamed(t, proj, "test").Display(), "bun run test"))
}

// Rule 2 again, for the tool it was written about. turbo shipped with a bare
// argv while the rule said otherwise, so every gate in a turbo project was
// detected and then exited 127 -- and both halves have to be asserted,
// because listing the gate is exactly what made the failure look fine.
func TestTurboGatesRunTheResolvedBinary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "turbo.json", `{"tasks":{"test":{},"lint":{}}}`)
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"vitest"}}`)
	testutil.Write(t, dir, "bun.lock", "")
	turbo := testutil.WriteExecutable(t, dir, "node_modules/.bin/turbo")

	test := gateNamed(t, detect(t, dir), "test")
	qt.Check(t, qt.Equals(test.Argv[0], turbo),
		qt.Commentf("a bare name is not on PATH and would exit 127"))
	qt.Check(t, qt.StringContains(test.Source, "turbo.json"))

	// turbo reads comments and trailing commas, under either file name.
	jsonc := t.TempDir()
	testutil.Write(t, jsonc, "turbo.jsonc", "{\n  // why \"lint\" exists\n  \"tasks\": {\"lint\": {\"env\": [\"A//B\",],}, /* later */ },\n}\n")
	testutil.Write(t, jsonc, "package.json", `{"scripts":{"lint":"biome check ."}}`)
	testutil.Write(t, jsonc, "bun.lock", "")
	turbo = testutil.WriteExecutable(t, jsonc, "node_modules/.bin/turbo")
	qt.Check(t, qt.Equals(gateNamed(t, detect(t, jsonc), "lint").Argv[0], turbo))
}

// With no turbo to run, delegating to it would hand every role to a command
// that cannot execute. The package scripts it would have orchestrated are
// still there, so standing aside leaves a project that works.
func TestTurboWithoutTheBinaryFallsBackToPackageScripts(t *testing.T) {
	t.Parallel()
	// PATH is emptied rather than trusted: a developer with
	// turbo installed globally would otherwise see this pass or fail by
	// accident of their machine.
	dir := t.TempDir()
	ctx := withPath(t, filepath.Join(dir, "no-such-bin"))
	testutil.Write(t, dir, "turbo.json", `{"tasks":{"test":{}}}`)
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"vitest"}}`)
	testutil.Write(t, dir, "bun.lock", "")

	proj := detectCtx(ctx, t, dir)
	qt.Check(t, qt.Equals(gateNamed(t, proj, "test").Display(), "bun run test"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "turbo is not installed")),
		qt.Commentf("notes = %v", proj.Notes))
}

// A declaration must outrank the convention for the same role. If vuln were
// missing from declaredNames the govulncheck convention would supply it
// instead -- a convention beating a declaration, the one inversion the
// precedence rule forbids, and an invisible one: Shadowed records competing
// declarations, and a declaration that never becomes a Gate cannot appear.
func TestADeclaredVulnTargetBeatsTheConvention(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	testutil.Write(t, dir, "Makefile", "vuln:\n\tgovulncheck -show verbose ./...\n")

	vuln := gateNamed(t, detect(t, dir), "vuln")
	qt.Check(t, qt.Equals(vuln.Display(), "make vuln"))
	qt.Check(t, qt.IsTrue(vuln.Declared))
}

// A missing tool means the role has no gate only when nothing else supplied
// one. The note and the gate are two answers to the same question, so a
// listing carrying both says the gate exists and was skipped at once. Every
// tier that probes gets the same treatment or the listing is trustworthy in
// one language and not another.
func TestASkippedConventionGateIsNotedOnlyWhereTheRoleIsUnfilled(t *testing.T) {
	t.Parallel()
	// PATH is emptied rather than trusted, so whether the
	// machine running the suite has govulncheck or clippy installed cannot
	// decide which notes this reports.
	ctx := withPath(t, filepath.Join(t.TempDir(), "no-such-bin"))

	for _, tc := range []struct {
		name     string
		manifest [2]string
		target   string
		role     string
		note     string
	}{
		{"go", [2]string{"go.mod", "module demo\n\ngo 1.26\n"}, "vuln", "vuln", "govulncheck not installed"},
		{"rust", [2]string{"Cargo.toml", "[package]\nname = \"demo\"\n"}, "lint", "lint", "rustup component add clippy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			declared := t.TempDir()
			testutil.Write(t, declared, tc.manifest[0], tc.manifest[1])
			testutil.Write(t, declared, "Makefile", tc.target+":\n\ttrue\n")

			proj := detectCtx(ctx, t, declared)
			qt.Check(t, qt.Equals(gateNamed(t, proj, tc.role).Display(), "make "+tc.target))
			qt.Check(t, qt.IsFalse(hasNote(proj, tc.note)),
				qt.Commentf("the %s gate is listed and reported skipped: notes = %v", tc.role, proj.Notes))

			bare := t.TempDir()
			testutil.Write(t, bare, tc.manifest[0], tc.manifest[1])
			qt.Check(t, qt.IsTrue(hasNote(detectCtx(ctx, t, bare), tc.note)),
				qt.Commentf("nothing supplies the %s gate and nothing says so", tc.role))
		})
	}
}

// The Python vuln gate audits the lockfile, so the lockfile is what decides
// whether it exists. Both halves matter: without one, uv would have to resolve
// over the network, and a gate that quietly did that -- or quietly vanished --
// is the failure this note exists to prevent.
func TestThePythonVulnGateFollowsTheLockfile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testutil.Write(t, dir, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, dir, "uv.lock", "version = 1\n")

	vuln := gateNamed(t, detect(t, dir), "vuln")
	// The preview flag is part of the contract, not decoration: without it
	// every run writes a warning about the subcommand being experimental.
	qt.Check(t, qt.Equals(vuln.Display(), "uv audit --preview-features audit-command"))

	bare := t.TempDir()
	testutil.Write(t, bare, "pyproject.toml", "[project]\nname = \"demo\"\n")

	proj := detect(t, bare)
	qt.Check(t, qt.IsFalse(hasGate(proj, "vuln")), qt.Commentf("a vuln gate was claimed with nothing to audit"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "uv.lock")), qt.Commentf("notes = %v", proj.Notes))
}

// cargo audit needs Cargo.lock, so a Cargo.toml without one (a workspace
// member, or a package never built) gets no vuln gate and says why.
func TestTheRustVulnGateFollowsTheLockfile(t *testing.T) {
	t.Parallel()
	audit := "cargo-audit"
	if runtime.GOOS == "windows" {
		audit += ".exe"
	}
	dir := t.TempDir()
	testutil.Write(t, dir, "Cargo.toml", "[package]\nname = \"demo\"\n")
	testutil.WriteExecutable(t, dir, filepath.Join("bin", audit))
	ctx := withPath(t, filepath.Join(dir, "bin"))

	member := detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsFalse(hasGate(member, "vuln")), qt.Commentf("a vuln gate was claimed with no Cargo.lock to audit"))
	qt.Check(t, qt.IsTrue(hasNote(member, "no Cargo.lock")), qt.Commentf("notes = %v", member.Notes))

	testutil.Write(t, dir, "Cargo.lock", "version = 4\n")
	locked := detectCtx(ctx, t, dir)
	qt.Check(t, qt.Equals(gateNamed(t, locked, "vuln").Display(), "cargo audit"))
}

// uv.lock schedules a locked sync and does not take the Node workspace.
// A Node lockfile beside it still owns that install; both are scheduled.
func TestUvLockSchedulesALockedSyncBesideANodeInstall(t *testing.T) {
	t.Parallel()

	both := t.TempDir()
	testutil.Write(t, both, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, both, "uv.lock", "version = 1\n")
	testutil.Write(t, both, "bun.lock", "")
	proj := detect(t, both)
	qt.Check(t, qt.Equals(proj.Workspace, both))
	qt.Check(t, qt.DeepEquals(proj.Installs, []Install{
		{Dir: both, Argv: []string{"bun", "install", "--frozen-lockfile"}},
		{Dir: both, Argv: []string{"uv", "sync", "--locked"}},
	}))

	only := t.TempDir()
	testutil.Write(t, only, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, only, "uv.lock", "version = 1\n")
	proj = detect(t, only)
	qt.Check(t, qt.Equals(proj.Workspace, ""), qt.Commentf("uv.lock became the Node workspace"))
	qt.Check(t, qt.DeepEquals(proj.Installs, []Install{
		{Dir: only, Argv: []string{"uv", "sync", "--locked"}},
	}))
}

// pytest exits 5 when it collects nothing, so a Python project that never
// asked for pytest must not get a test gate that can only fail.
func TestThePythonTestGateNeedsPytestDeclared(t *testing.T) {
	t.Parallel()

	bare := t.TempDir()
	testutil.Write(t, bare, "pyproject.toml", "[project]\nname = \"demo\"\n")
	proj := detect(t, bare)
	qt.Check(t, qt.IsFalse(hasGate(proj, "test")), qt.Commentf("a pytest gate was claimed for a project with no tests"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "pytest not declared")), qt.Commentf("notes = %v", proj.Notes))

	declared := t.TempDir()
	testutil.Write(t, declared, "pyproject.toml", "[dependency-groups]\ndev = [\"pytest>=8\"]\n")
	qt.Check(t, qt.Equals(gateNamed(t, detect(t, declared), "test").Display(), "uv run pytest"))
	qt.Check(t, qt.IsFalse(hasGate(detect(t, declared), "deptry")))
	testutil.Write(t, declared, "pyproject.toml", "[dependency-groups]\ndev = [\"pytest>=8\", \"deptry\"]\n")
	qt.Check(t, qt.Equals(gateNamed(t, detect(t, declared), "deptry").Display(), "uv run deptry ."))

	laidOut := t.TempDir()
	testutil.Write(t, laidOut, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, laidOut, "tests/test_demo.py", "")
	gateNamed(t, detect(t, laidOut), "test")
}

// "ci" meant two different things: the convention ladder's workflow linter,
// and a project's own "run everything" target. Claiming the latter would run
// every gate twice, so it is deliberately not a gate -- and the linter is
// named for what it actually checks.
func TestTheWorkflowLinterIsNamedWorkflowsAndCiIsNotAGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	testutil.Write(t, dir, "Makefile", "ci:\n\t$(MAKE) lint test\n")
	testutil.Write(t, dir, ".github/workflows/ci.yml", "jobs: {}\n")
	testutil.WriteExecutable(t, dir, "node_modules/.bin/actionlint")

	proj := detect(t, dir)
	// The role a project declares is not claimed...
	qt.Check(t, qt.IsFalse(hasGate(proj, "ci")), qt.Commentf("a ci gate was claimed"))
	// ...but the decision is stated rather than left as silence.
	// Both halves: a note about aggregation that never names ci would not be
	// this decision being explained.
	qt.Check(t, qt.IsTrue(hasNote(proj, "aggregates")), qt.Commentf("notes = %v", proj.Notes))
	qt.Check(t, qt.IsTrue(hasNote(proj, aggregateNames[0])), qt.Commentf("notes = %v", proj.Notes))

	// A role missing from gateOrder is dropped silently, so the linter has to
	// be asserted by name.
	linter := gateNamed(t, proj, "workflows")
	qt.Check(t, qt.IsTrue(strings.HasSuffix(linter.Argv[2], "actionlint")),
		qt.Commentf("workflows gate runs %q", linter.Display()))
}

// A gate that cannot run is a note naming its install, never a silent skip.
func TestWorkflowsGateIsSkippedWithoutActionlint(t *testing.T) {
	t.Parallel()
	ctx := withPath(t, t.TempDir())
	dir := t.TempDir()
	testutil.Write(t, dir, ".github/workflows/ci.yml", "jobs: {}\n")

	proj, err := Detect(ctx, dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsFalse(hasGate(proj, "workflows")),
		qt.Commentf("a workflows gate was claimed with no actionlint to run it"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "brew install actionlint")), qt.Commentf("notes = %v", proj.Notes))
	qt.Check(t, qt.IsFalse(hasGate(proj, "gitleaks")))

	// The project's pinned wrapper wins over PATH's actionlint, and a
	// .gitleaks.toml with gitleaks on PATH is a gate.
	if runtime.GOOS == "windows" {
		return
	}
	bin := t.TempDir()
	testutil.WriteExecutable(t, bin, "actionlint")
	gitleaks := testutil.WriteExecutable(t, bin, "gitleaks")
	pinned := testutil.WriteExecutable(t, dir, "scripts/actionlint")
	testutil.Write(t, dir, ".gitleaks.toml", "")
	proj = detectCtx(withPath(t, bin), t, dir)
	qt.Check(t, qt.Equals(gateNamed(t, proj, "workflows").Argv[2], pinned))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "gitleaks").Argv, []string{gitleaks, "git", "--redact", "--no-banner", "--log-level", "warn"}))
}

// Supabase appears often in this fleet but has no unambiguous pass/fail check
// of the working tree, so the decision not to invent one is recorded rather
// than left as silence.
func TestSupabaseIsSkippedWithAStatedReason(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(dir, "supabase"), 0o750)))

	qt.Check(t, qt.IsTrue(hasNote(detect(t, dir), "supabase")),
		qt.Commentf("supabase's omission was not explained"))
}

// Rule 2 for the Python typecheck gate. The probe that decides this gate
// exists and the argv that runs it must name the same file: resolve also
// reaches node_modules/.bin and a parent workspace's .venv, neither of which
// `uv run` from the project directory would select, so a checker found in one
// of those and invoked by bare name lists cleanly and then exits 127. Both
// arms of the pyrefly/mypy ladder carry the rule.
func TestPythonTypecheckGateRunsTheResolvedBinary(t *testing.T) {
	t.Parallel()
	// PATH is emptied rather than trusted: a developer with
	// pyrefly installed globally would otherwise see this pass by accident.
	dir := t.TempDir()
	ctx := withPath(t, filepath.Join(dir, "no-such-bin"))
	testutil.Write(t, dir, "pyproject.toml", "[project]\nname = \"demo\"\n")
	pyrefly := testutil.WriteExecutable(t, dir, ".venv/bin/pyrefly")

	// Stated as membership rather than as an index: the rule is that the file
	// the probe accepted is the file argv names, whatever else wraps it.
	typecheck := gateNamed(t, detectCtx(ctx, t, dir), "typecheck")
	qt.Check(t, qt.IsTrue(slices.Contains(typecheck.Argv, pyrefly)),
		qt.Commentf("typecheck = %q, want the resolved %q", typecheck.Display(), pyrefly))

	fallbackDir := t.TempDir()
	testutil.Write(t, fallbackDir, "pyproject.toml", "[project]\nname = \"demo\"\n")
	mypy := testutil.WriteExecutable(t, fallbackDir, ".venv/bin/mypy")

	fallback := gateNamed(t, detectCtx(ctx, t, fallbackDir), "typecheck")
	qt.Check(t, qt.IsTrue(slices.Contains(fallback.Argv, mypy)),
		qt.Commentf("the mypy fallback kept the bare name: %q", fallback.Display()))
}

// A checker the project declares is run by bare name, so uv provisions the
// locked version in a fresh clone rather than the host's by absolute path.
func TestPythonTypecheckGateUsesTheDeclaredChecker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := withPath(t, filepath.Join(dir, "no-such-bin"))
	testutil.Write(t, dir, "pyproject.toml", "[project]\nname = \"demo\"\n[dependency-groups]\ndev = [\"pyrefly>=1.4.0\"]\n")
	typecheck := gateNamed(t, detectCtx(ctx, t, dir), "typecheck")
	qt.Check(t, qt.DeepEquals(typecheck.Argv, []string{"uv", "run", "pyrefly", "check"}))
}

// The role names are spelled out by hand in more than one place with nothing
// tying them together. A name in declaredNames but missing from gateOrder is
// read out of every manifest and then dropped on the way to Project.Gates,
// with no note and no error -- the one failure mode detection cannot report on
// itself.
//
// Subset, not equality. "workflows" is convention-only: the actionlint gate is
// inferred, never declared, and the manifest readers all iterate declaredNames,
// so a correct repository fails an equality check.
//
// Derived from the vars rather than retyped, because a fourth hand-maintained
// copy of the list is the problem, not the assertion.
func TestDeclaredNamesStayASubsetOfGateOrder(t *testing.T) {
	t.Parallel()
	for _, name := range declaredNames {
		qt.Check(t, qt.IsTrue(slices.Contains(gateOrder, name)),
			qt.Commentf("declaredNames has %q, which gateOrder drops silently", name))
		dir := t.TempDir()
		testutil.Write(t, dir, "package.json", `{"scripts":{"`+name+`":"echo ok"}}`)
		qt.Check(t, qt.IsTrue(packageDeclaresJS(dir)), qt.Commentf("script %q", name))
	}
	qt.Check(t, qt.IsTrue(IsRole("format")), qt.Commentf("nestedRoles adds format, so gateOrder must run it"))

	for _, name := range aggregateNames {
		qt.Check(t, qt.IsFalse(IsRole(name)),
			qt.Commentf("%q is not a role: claiming it runs every gate twice", name))
	}
}

// The Rust tier, with the two probes that decide how much of it exists. A
// Cargo.toml project was reported as one inferred workflow linter and nothing
// else, so its build, test and lint were unrun by the tool asked to gate it.
func TestTheRustConventionTier(t *testing.T) {
	t.Parallel()
	// PATH is set rather than trusted: whether the machine
	// running the suite has clippy or cargo-audit installed must not decide
	// which gates this fixture reports.
	dir := t.TempDir()
	testutil.Write(t, dir, "Cargo.toml", "[package]\nname = \"demo\"\n")
	// This is the one probe that resolves through PATH rather than a stat of
	// node_modules/.bin, and LookPath honours PATHEXT: on Windows a file with
	// no extension is not runnable, so an extensionless fixture reports no
	// clippy and the tier loses its lint gate. Real clippy is cargo-clippy.exe
	// there, which is why only the fixture needed the suffix.
	clippy := "cargo-clippy"
	if runtime.GOOS == "windows" {
		clippy += ".exe"
	}
	testutil.WriteExecutable(t, dir, filepath.Join("bin", clippy))
	ctx := withPath(t, filepath.Join(dir, "bin"))

	proj := detectCtx(ctx, t, dir)
	qt.Check(t, qt.Equals(gateNamed(t, proj, "build").Display(), "cargo build"))
	qt.Check(t, qt.Equals(gateNamed(t, proj, "test").Display(), "cargo test"))
	qt.Check(t, qt.Equals(gateNamed(t, proj, "lint").Display(), "cargo clippy"))
	// `cargo build` type-checks as it compiles, so a typecheck gate here would
	// compile the crate a second time for an answer build already gave.
	qt.Check(t, qt.IsFalse(hasGate(proj, "typecheck")), qt.Commentf("a typecheck gate runs the compiler twice"))
	// The vuln gate follows the tool, and its absence is stated rather than
	// silent -- the same shape govulncheck uses.
	qt.Check(t, qt.IsFalse(hasGate(proj, "vuln")), qt.Commentf("a vuln gate was claimed with no cargo-audit to run it"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "cargo install cargo-audit")),
		qt.Commentf("notes = %v", proj.Notes))

	// Rust ships no vet-equivalent, so an absent clippy leaves a stated gap
	// rather than a lesser linter standing in for one.
	ctx = withPath(t, filepath.Join(dir, "no-such-bin"))
	bare := detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsFalse(hasGate(bare, "lint")), qt.Commentf("a lint gate was claimed with no clippy to run it"))
	qt.Check(t, qt.IsTrue(hasNote(bare, "rustup component add clippy")),
		qt.Commentf("notes = %v", bare.Notes))

	// Precedence is unchanged: a declaration still outranks the tier.
	declared := t.TempDir()
	testutil.Write(t, declared, "Cargo.toml", "[package]\nname = \"demo\"\n")
	testutil.Write(t, declared, "Makefile", "test:\n\tcargo nextest run\n")
	qt.Check(t, qt.Equals(gateNamed(t, detectCtx(ctx, t, declared), "test").Display(), "make test"),
		qt.Commentf("the convention beat the Makefile target it must never shadow"))
}

// Declining the aggregate is right only when gate claimed the gates it
// aggregates. Measured on a repository whose Makefile declares twelve check
// targets under names gate does not read: gate claimed one inferred
// workflow-file linter, refused `make ci` as duplicating work already
// scheduled, and left every check the repository has unrun. The two shapes are
// one test because the rule is the condition between them, and the note has to
// say which one applied.
func TestTheCiAggregateIsDeclinedOnlyWhenItsGatesAreScheduled(t *testing.T) {
	t.Parallel()

	scheduled := t.TempDir()
	testutil.Write(t, scheduled, "Makefile", "ci: lint test\nlint:\n\ttrue\ntest:\n\ttrue\n")

	proj := detect(t, scheduled)
	qt.Check(t, qt.IsFalse(hasGate(proj, aggregateNames[0])), qt.Commentf("ci ran beside the gates it aggregates, so each of them ran twice"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "already scheduling")),
		qt.Commentf("notes = %v", proj.Notes))

	alone := t.TempDir()
	testutil.Write(t, alone, "Makefile", "ci: docs\ndocs:\n\ttrue\nspellcheck:\n\ttrue\n")

	proj = detect(t, alone)
	qt.Check(t, qt.Equals(gateNamed(t, proj, aggregateNames[0]).Display(), "make ci"),
		qt.Commentf("the only check this project declares was refused, leaving it ungated"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "found and run")),
		qt.Commentf("notes = %v", proj.Notes))
}

// The aggregate rule holds for every manifest that can declare it, or it is
// not a rule. turbo.json is the shape most likely to declare a ci task, so a
// reader that stayed silent here would read as an oversight rather than as the
// deliberate decision the Makefile path states out loud.
func TestATurboCiTaskIsReportedRatherThanRun(t *testing.T) {
	t.Parallel()
	dir := turboProject(t, `{"name":"demo"}`, `{"tasks":{"ci":{},"test":{}}}`)

	proj := detect(t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, aggregateNames[0])), qt.Commentf("a ci gate was claimed: it would run every gate twice"))
	qt.Check(t, qt.IsTrue(hasNote(proj, turboSource+aggregateNames[0])),
		qt.Commentf("notes = %v", proj.Notes))
}

// bun writes bun.lock (text) or bun.lockb (binary), and the two are the same
// statement. A root recognised by one spelling and not the other is not found
// as a workspace at all, so resolve never searches the workspace bin directory
// and a global tool wins over the project's own copy -- the substitution
// resolve exists to prevent. Both spellings run the same assertions, because
// the failure is the pair disagreeing.
func TestEitherBunLockfileSpellingMarksTheWorkspace(t *testing.T) {
	t.Parallel()
	for _, lockfile := range nodeManagers[0].locks {
		t.Run(lockfile, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.Write(t, root, lockfile, "")
			biome := testutil.WriteExecutable(t, root, "node_modules/.bin/biome")
			pkg := filepath.Join(root, "packages", "web")
			testutil.Write(t, pkg, "package.json", `{"scripts":{"test":"bun test"}}`)

			proj := detect(t, pkg)
			qt.Check(t, qt.Equals(proj.Workspace, root),
				qt.Commentf("the lockfile root was not found"))
			qt.Check(t, qt.Equals(gateNamed(t, proj, "lint").Argv[0], biome),
				qt.Commentf("the workspace's own biome lost to whatever is on PATH"))
			qt.Check(t, qt.Equals(gateNamed(t, proj, "test").Display(), "bun run test"),
				qt.Commentf("the lockfile did not pick bun as the runner"))
		})
	}
}

// A recognised lockfile picks its own runner. Defaulting a pnpm workspace to
// bun would run the wrong manager against that lockfile. bun.lock is checked
// first, so a workspace that also has pnpm-lock.yaml still runs bun; moving the
// pnpm case above IsBunWorkspace fails the second case.
func TestLockfileSelectsTheRunner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		locks  []string
		member bool // also detect a workspace member below the root
		want   string
	}{
		{"pnpm", []string{"pnpm-lock.yaml"}, true, "pnpm run test"},
		{"bun beats pnpm", []string{"bun.lock", "pnpm-lock.yaml"}, false, "bun run test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, lock := range tc.locks {
				testutil.Write(t, root, lock, "")
			}
			testutil.Write(t, root, "package.json", `{"scripts":{"test":"vitest"}}`)

			proj := detect(t, root)
			qt.Check(t, qt.Equals(gateNamed(t, proj, "test").Display(), tc.want),
				qt.Commentf("the lockfile did not pick the runner"))
			if !tc.member {
				return
			}
			pkg := filepath.Join(root, "packages", "web")
			testutil.Write(t, pkg, "package.json", `{"scripts":{"test":"vitest"}}`)
			member := detect(t, pkg)
			qt.Check(t, qt.Equals(member.Workspace, root),
				qt.Commentf("the lockfile root was not found"))
			qt.Check(t, qt.Equals(gateNamed(t, member, "test").Display(), tc.want),
				qt.Commentf("a workspace member did not inherit the runner"))
		})
	}
}

// Shell scripts belong to no toolchain, so nothing else claims them.
func TestShellScriptsGetAShellGate(t *testing.T) {
	dir := t.TempDir()
	shellcheck := testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", "shellcheck"))
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, "scripts/deploy.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, dir, "build.sh", "#!/bin/sh\ntrue\n")
	// Not the project's own, and a gate failing on a dependency's installer
	// would be reporting on code the project cannot change.
	testutil.Write(t, dir, "node_modules/pkg/install.sh", "#!/bin/sh\ntrue\n")

	proj, err := Detect(t.Context(), dir)
	qt.Assert(t, qt.IsNil(err))
	gate := gateNamed(t, proj, "shell")
	// Relative and sorted, so two runs produce the same command and the line
	// stays readable.
	qt.Check(t, qt.DeepEquals(gate.Argv, []string{shellcheck, "-x", "--", "build.sh", "scripts/deploy.sh"}))
	qt.Check(t, qt.Equals(gate.Source, "convention: shell scripts"))
}

// A script whose name looks like a flag must still be a file. Without `--`,
// shellcheck would treat `-e.sh` as options.
func TestShellcheckTreatsDashNamedScriptsAsFiles(t *testing.T) {
	dir := t.TempDir()
	shellcheck := testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", "shellcheck"))
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, "-e.sh", "#!/bin/sh\ntrue\n")

	proj, err := Detect(t.Context(), dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "shell").Argv, []string{shellcheck, "-x", "--", "-e.sh"}))
}

// A gate that cannot run is a note naming its install, never a lesser check.
func TestShellGateIsSkippedWithoutShellcheck(t *testing.T) {
	t.Parallel()
	ctx := withPath(t, t.TempDir())
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, "scripts/deploy.sh", "#!/bin/sh\ntrue\n")

	proj, err := Detect(ctx, dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsFalse(hasGate(proj, "shell")),
		qt.Commentf("a shell gate was claimed with no shellcheck to run it"))
	qt.Check(t, qt.IsTrue(hasNote(proj, "brew install shellcheck")), qt.Commentf("notes = %v", proj.Notes))
}

// A repository with no scripts of its own gets neither a gate nor a note:
// there is nothing to say, and a note per repository is noise.
func TestNoShellGateWithoutScripts(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", "shellcheck"))
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)

	proj, err := Detect(t.Context(), dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsFalse(hasGate(proj, "shell")))
	qt.Check(t, qt.IsFalse(hasNote(proj, "shellcheck")), qt.Commentf("notes = %v", proj.Notes))
}

// The fleet does not agree on the word. A repository whose only aggregate was
// `check: lint` had gate running that lint and silently skipping the rest of
// what check does -- a pass covering something nothing ran.
func TestAnAggregateNamedCheckIsTreatedLikeCi(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "check: lint\n\ttrue\nlint:\n\ttrue\n")

	proj := detect(t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, "check")),
		qt.Commentf("check ran beside the gate it aggregates"))
	// Stated rather than silent, which is the whole point: the reader can see
	// that check exists and why it is not being run.
	qt.Check(t, qt.IsTrue(hasNote(proj, "Makefile target check")), qt.Commentf("notes = %v", proj.Notes))
}

// Several names for one thing are one thing. Running two of them runs the
// pipeline twice.
func TestOnlyOneAggregateIsEverUsed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "ci:\n\ttrue\ncheck:\n\ttrue\nverify:\n\ttrue\n")

	proj := detect(t, dir)
	var claimed []string
	for _, g := range proj.Gates {
		if g.Name != "canon" { // present only where canon is installed
			claimed = append(claimed, g.Name)
		}
	}
	// Nothing else is declared, so exactly one aggregate runs -- the first
	// spelling in aggregateNames.
	qt.Check(t, qt.DeepEquals(claimed, []string{"ci"}), qt.Commentf("gates = %v", claimed))
}

// `all` is the default build target by convention, not a verification
// pipeline. Treating it as one would have gate run a build and call it the
// whole check.
func TestAllIsNotAnAggregate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "all:\n\ttrue\n")

	proj := detect(t, dir)
	qt.Check(t, qt.IsFalse(slices.ContainsFunc(proj.Gates, func(g Gate) bool {
		return g.Name != "canon" // present only where canon is installed
	})), qt.Commentf("gates = %v", proj.Gates))
	qt.Check(t, qt.IsFalse(hasNote(proj, "all")), qt.Commentf("notes = %v", proj.Notes))
}

// gitRepo makes dir a repository. Only `git init` -- no config is written,
// because ls-files needs no identity and a test that set one could reach the
// developer's global file.
func gitRepo(t *testing.T, dir string) {
	t.Helper()
	testutil.Git(t, dir, "init", "--quiet")
}

// "The project's own scripts" is a question git already answers. Walking the
// tree alone failed one repository's shell gate on a script inside a directory
// its .gitignore excludes wholesale, while both of its real scripts passed.
func TestIgnoredScriptsAreNotTheProjectsOwn(t *testing.T) {
	dir := t.TempDir()
	gitRepo(t, dir)
	testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", "shellcheck"))
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, ".gitignore", "generated/\n")
	testutil.Write(t, dir, "scripts/real.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, dir, "generated/built.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, dir, "vendor/dep/install.sh", "#!/bin/sh\ntrue\n")

	proj, err := Detect(t.Context(), dir)
	qt.Assert(t, qt.IsNil(err))
	gate := gateNamed(t, proj, "shell")
	// Untracked but not ignored still counts: a script written a minute ago
	// is the project's, and waiting for a commit to check it is the wrong
	// moment to start.
	qt.Check(t, qt.DeepEquals(gate.Argv[2:], []string{"--", "scripts/real.sh"}),
		qt.Commentf("argv = %v", gate.Argv))
}

// Not a repository is not an error: the walk is what answers there.
func TestScriptsAreWalkedOutsideARepository(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", "shellcheck"))
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, "scripts/real.sh", "#!/bin/sh\ntrue\n")

	proj, err := Detect(t.Context(), dir)
	qt.Assert(t, qt.IsNil(err))
	gate := gateNamed(t, proj, "shell")
	qt.Check(t, qt.DeepEquals(gate.Argv[2:], []string{"--", "scripts/real.sh"}))
}

// golangci-lint's default is a global file lock: a second instance exits
// "parallel golangci-lint is running" instead of waiting. The convention
// command is what a Go repo with no Makefile lint target actually runs, so
// a fleet sweep of those would fail lint for holding the lock, not for
// findings.
func TestGoLintConventionAllowsParallelRunners(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	name := "golangci-lint"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := testutil.WriteExecutable(t, dir, filepath.Join("bin", name))
	ctx := withPath(t, filepath.Join(dir, "bin"))
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")

	lint := gateNamed(t, detectCtx(ctx, t, dir), "lint")
	qt.Check(t, qt.DeepEquals(lint.Argv, []string{bin, "run", "--allow-parallel-runners", "./..."}),
		qt.Commentf("lint = %v", lint.Argv))
}

// A solution-style tsconfig typechecked without -b exits 0 having checked
// nothing. The convention is the only command those projects run if they
// declared no typecheck script, so --noEmit alone is a green that covered
// no work.
func TestTscConventionUsesBuildModeWhenTsconfigHasReferences(t *testing.T) {
	t.Parallel()
	withRefs := t.TempDir()
	tsc := testutil.WriteExecutable(t, withRefs, filepath.Join("node_modules", ".bin", "tsc"))
	testutil.Write(t, withRefs, "package.json", `{"name":"app"}`)
	testutil.Write(t, withRefs, "tsconfig.json", `{"files":[],"references":[{"path":"./tsconfig.app.json"}]}`)

	typecheck := gateNamed(t, detect(t, withRefs), "typecheck")
	qt.Check(t, qt.DeepEquals(typecheck.Argv, []string{tsc, "-b", "--noEmit"}),
		qt.Commentf("typecheck = %v", typecheck.Argv))

	plain := t.TempDir()
	plainTsc := testutil.WriteExecutable(t, plain, filepath.Join("node_modules", ".bin", "tsc"))
	testutil.Write(t, plain, "package.json", `{"name":"app"}`)
	testutil.Write(t, plain, "tsconfig.json", `{"compilerOptions":{"strict":true}}`)

	plainGate := gateNamed(t, detect(t, plain), "typecheck")
	qt.Check(t, qt.DeepEquals(plainGate.Argv, []string{plainTsc, "--noEmit"}),
		qt.Commentf("-b on a tsconfig with no references: %v", plainGate.Argv))
}

// A Python repository whose CI lints and builds a JavaScript package in a
// subdirectory. Detection stops at the root manifest, so without the CI reader the
// package would be checked by CI and never by gate.
func TestCIRunPackageInASubdirectoryIsOneGate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", `jobs:
  frontend:
    defaults:
      run:
        working-directory: frontend
  other:
    steps:
      - working-directory: "./frontend" # repeated, one gate
      - working-directory: ${{ matrix.dir }}
      - working-directory: ../elsewhere
      - working-directory: member
`)
	front := filepath.Join(root, "frontend")
	testutil.Write(t, front, "package.json", `{"scripts":{"build":"vite build","typecheck":"tsc","lint":"biome ci .","test":"bun test","e2e":"playwright test"}}`)
	testutil.Write(t, front, "bun.lock", "")
	// No lockfile of its own: a workspace member, covered by its workspace.
	testutil.Write(t, root, "member/package.json", `{"scripts":{"test":"bun test"}}`)

	qt.Check(t, qt.DeepEquals(ciPackageDirs(root), []string{"frontend", "member"}))
	proj := detect(t, root)
	g := gateNamed(t, proj, "frontend")
	qt.Check(t, qt.Equals(g.Dir, front))
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"sh", "-c", "bun run build && bun run typecheck && bun run lint && bun run test"}),
		qt.Commentf("roles only, in gate order; e2e is not a role"))
	qt.Check(t, qt.StringContains(g.Source, "CI working-directory frontend"))
	qt.Check(t, qt.IsTrue(slices.ContainsFunc(proj.Installs, func(i Install) bool { return i.Dir == front })),
		qt.Commentf("the package's own lockfile needs its own frozen install"))
	for _, other := range proj.Gates {
		qt.Check(t, qt.Not(qt.Equals(other.Name, "member")), qt.Commentf("a lockfile-less member became a gate"))
	}
	qt.Check(t, qt.Equals(gateNamed(t, proj, "lint").Argv[0], "uv"), qt.Commentf("the root's own gates are unchanged"))
}

func TestCIPackageDirsReadsQuotedAndHashedValues(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", `jobs:
  a:
    steps:
      - working-directory: "my dir" # a space inside quotes stays whole
      - working-directory: pkg#1
      - working-directory: web # trailing comment
`)
	qt.Check(t, qt.DeepEquals(ciPackageDirs(root), []string{"my dir", "pkg#1", "web"}))
}

// A package that delegates to turbo keeps one turbo run, so turbo's own
// concurrency and cache still apply.
func TestCIRunPackageWithTurboIsOneTurboRun(t *testing.T) {
	t.Parallel()
	// PATH is emptied rather than trusted: a runner with a
	// global tsc adds a typecheck role turbo does not declare.
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: web\n")
	web := filepath.Join(root, "web")
	testutil.Write(t, web, "package.json", `{"scripts":{"lint":"biome check .","test":"bun test"}}`)
	testutil.Write(t, web, "bun.lock", "")
	testutil.Write(t, web, "turbo.json", `{"tasks":{"lint":{},"test":{}}}`)
	turbo := testutil.WriteExecutable(t, web, "node_modules/.bin/turbo")

	g := gateNamed(t, detectCtx(ctx, t, root), "web")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{turbo, "run", "lint", "test"}))
}

func TestShellJoinQuotesWhatShWouldSplit(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(shellJoin([]string{"/a b/tsc", "-b", "it's"}), `'/a b/tsc' -b 'it'\''s'`))
}

func TestEntersMatchesOnlyThatDirectory(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string]bool{
		"@cd frontend && bun run build":   true,
		"(cd ./frontend/ && bun run dev)": true,
		"$(MAKE) -C frontend lint":        true,
		"bun --cwd=frontend run build":    true,
		`cd "frontend"; make`:             true,
		"cd frontend-admin && bun test":   false,
		"cd other/frontend && bun test":   false,
		"bun run build":                   false,
	} {
		qt.Check(t, qt.Equals(Enters(cmd, "frontend"), want), qt.Commentf("%q", cmd))
	}
}

func TestEntersReusesPattern(t *testing.T) {
	first := entersPattern("cached-rel")
	for range 10 {
		if got := entersPattern("cached-rel"); got != first {
			t.Fatal("Enters compiled the same rel more than once")
		}
	}
}

// ciPackageRepo is a Python root whose CI builds frontend/, which has its own
// lockfile; makefile is the root Makefile.
func ciPackageRepo(t *testing.T, makefile string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, "Makefile", makefile)
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: frontend\n")
	testutil.Write(t, root, "frontend/package.json", `{"scripts":{"build":"next build"}}`)
	testutil.Write(t, root, "frontend/bun.lock", "")
	return root
}

// The global-ai-alliance shape: a scheduled make target reaches, through its
// prerequisites, a recipe that builds frontend/. A second gate there ran
// `next build` beside it, and next refuses to share its directory.
func TestCIRunPackageReachedByAScheduledMakeTargetIsNotGated(t *testing.T) {
	t.Parallel()
	root := ciPackageRepo(t, "OUT := a:b\n.PHONY: build \\\n  frontend-build\nbuild: backend frontend-build\nbackend:\n\t@echo ok\n\n# a: b\nfrontend-build:\n\t@cd frontend && bun run build\n")
	proj := detect(t, root)
	qt.Check(t, qt.IsFalse(hasGate(proj, "frontend")))
	qt.Check(t, qt.IsTrue(hasNote(proj, "CI runs frontend/, and Makefile target build already enters it")))
	qt.Check(t, qt.IsFalse(slices.ContainsFunc(proj.Installs, func(i Install) bool { return strings.HasSuffix(i.Dir, "frontend") })))
}

// The paper-trail shape: the Makefile enters frontend/ only from a target gate
// does not run, so nothing scheduled covers the package.
func TestCIRunPackageEnteredOnlyByAnUnscheduledTargetKeepsItsGate(t *testing.T) {
	t.Parallel()
	root := ciPackageRepo(t, "verify: verify-frontend\nverify-frontend:\n\tcd frontend && bun run build\n")
	proj := detect(t, root)
	qt.Check(t, qt.Equals(gateNamed(t, proj, "frontend").Dir, filepath.Join(root, "frontend")))
}

func TestCIRunPackageReachedByARootPackageScriptIsNotGated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"build":"bun --cwd web run build"}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: web\n")
	testutil.Write(t, root, "web/package.json", `{"scripts":{"build":"vite build"}}`)
	testutil.Write(t, root, "web/bun.lock", "")
	proj := detect(t, root)
	qt.Check(t, qt.IsFalse(hasGate(proj, "web")))
}

// The paper-trail shape: a Python root whose CI builds and tests a Go module
// with its own go.mod, which the root's gates never reach.
func TestCIRunGoModuleInASubdirectoryIsOneGate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "        working-directory: src/setup\n")
	setup := filepath.Join(root, "src", "setup")
	testutil.Write(t, setup, "go.mod", "module setup\n")
	testutil.Write(t, setup, "Makefile", "test:\n\tgo test -race ./...\n")

	proj := detect(t, root)
	g := gateNamed(t, proj, "src/setup")
	qt.Check(t, qt.Equals(g.Dir, setup))
	qt.Check(t, qt.Equals(g.Argv[0], "sh"))
	qt.Check(t, qt.StringContains(g.Summary, "go build -o /dev/null ./..."))
	qt.Check(t, qt.StringContains(g.Summary, "make test"), qt.Commentf("the module's own Makefile target outranks the convention"))
	qt.Check(t, qt.HasLen(proj.Installs, 0))
}

func TestCIRunGoModuleAMakeTargetEntersIsNotGated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, "Makefile", "test:\n\t$(MAKE) -C src/setup test\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "        working-directory: src/setup\n")
	testutil.Write(t, root, "src/setup/go.mod", "module setup\n")

	proj := detect(t, root)
	// The root recipe only says `-C src/setup test`, so what it runs there is
	// unknown; the module still gets a gate, and the note says why.
	qt.Check(t, qt.IsTrue(hasGate(proj, "src/setup")))
	qt.Check(t, qt.IsTrue(hasNote(proj, "src/setup/ is entered by Makefile target test")))
}

// The majordomo shape: a Go module that is also a script-less workspace member.
// From inside it turbo runs only that package's tasks, all <NONEXISTENT>, so
// those are no roles at all and the module's Go gates claim them.
func TestCIRunGoModuleInsideATurboWorkspaceRunsItsGoGates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"workspaces":["apps/*"],"scripts":{"lint":"biome check ."}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "turbo.json", `{"tasks":{"//#lint":{},"typecheck":{},"test":{}}}`)
	testutil.WriteExecutable(t, root, "node_modules/.bin/turbo")
	testutil.WriteExecutable(t, root, "node_modules/.bin/tsc")
	testutil.Write(t, root, ".github/workflows/ci.yml", "        working-directory: apps/cli\n")
	testutil.Write(t, root, "apps/cli/package.json", `{"name":"@app/cli","private":true}`)
	testutil.Write(t, root, "apps/cli/go.mod", "module cli\n")

	g := gateNamed(t, detectCtx(ctx, t, root), "apps/cli")
	qt.Check(t, qt.StringContains(g.Summary, "go test -race ./..."))
	qt.Check(t, qt.Not(qt.StringContains(g.Summary, "turbo")))
	qt.Check(t, qt.Not(qt.StringContains(g.Summary, "tsc")), qt.Commentf("no tsconfig.json, nothing to typecheck"))
}

// A member package that does have the script keeps turbo's task.
func TestTurboFromAWorkspaceMemberClaimsOnlyItsOwnScripts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"workspaces":["apps/*"]}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "turbo.json", `{"tasks":{"//#lint":{},"test":{},"build":{}}}`)
	turbo := testutil.WriteExecutable(t, root, "node_modules/.bin/turbo")
	testutil.Write(t, root, "apps/web/package.json", `{"scripts":{"test":"vitest run"}}`)

	proj := detectCtx(ctx, t, filepath.Join(root, "apps", "web"))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "test").Argv, []string{turbo, "run", "test"}))
	qt.Check(t, qt.IsFalse((hasGate(proj, "build") || hasGate(proj, "lint"))))
}

// CI runs package scripts no role covers, and the tasks a declined ci
// aggregate runs beyond the roles. Each becomes a gate, serial behind build,
// carrying its step's env; a step that needs CI's services or values is a note.
func TestCIScriptStepsGateWhatNoRoleCovers(t *testing.T) {
	t.Parallel()
	// PATH is emptied rather than trusted: a runner with a
	// global tsc adds a typecheck role this project does not declare.
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"scripts":{
		"build":"vite build","lint":"biome check .","test":"vitest run",
		"ci":"turbo run lint test build validate && bun run pagefind",
		"validate":"tsx v.ts","pagefind":"pagefind","knip":"knip","e2e":"playwright test",
		"db:test":"supabase test db","a11y":"node a11y.mjs","sub":"x","manual":"x"}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "turbo.json", `{"tasks":{"build":{},"lint":{},"test":{},"validate":{}}}`)
	turbo := testutil.WriteExecutable(t, root, "node_modules/.bin/turbo")
	testutil.Write(t, root, ".github/workflows/ci.yml", `name: CI
on:
  push:
    branches: [main]
jobs:
  verify:
    runs-on: ubuntu-latest
    env:
      SHARED: job # overridden below
      GATE_ACTIVE_ROOTS: /tmp/x
    steps:
      - uses: actions/checkout@v4
      - name: Lint
        run: bun run lint
      - run: "bun run knip" # quoted
      - run: bun run ci
      - name: E2E
        run: bun run e2e
        env:
          SHARED: step
          CONFIG: "examples/min.yaml"
      - run: bun run a11y
        env:
          CHROME: ${{ steps.chrome.outputs.path }}
      - run: bun run sub
        working-directory: web
  db:
    services:
      postgres:
        image: postgres
    steps:
      - run: bun run db:test
`)
	testutil.Write(t, root, ".github/workflows/manual.yml", "on: workflow_dispatch\njobs:\n  x:\n    steps:\n      - run: bun run manual\n")

	proj := detectCtx(ctx, t, root)
	var names []string
	for _, g := range proj.Gates {
		if g.Name != "workflows" && g.Name != "canon" { // present only where actionlint / canon is installed
			names = append(names, g.Name)
		}
	}
	qt.Check(t, qt.DeepEquals(names, []string{"build", "lint", "test", "knip", "validate", "pagefind", "e2e"}))
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "build").Serial), qt.Commentf("CI steps run on a built tree"))
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "lint").Serial))

	knip := gateNamed(t, proj, "knip")
	qt.Check(t, qt.DeepEquals(knip.Argv, []string{"bun", "run", "knip"}))
	qt.Check(t, qt.IsTrue(knip.Serial))
	qt.Check(t, qt.DeepEquals(knip.Env, map[string]string{"SHARED": "job", "CI": "true"}))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "validate").Argv, []string{turbo, "run", "validate"}))
	qt.Check(t, qt.StringContains(gateNamed(t, proj, "pagefind").Source, "CI step `bun run ci` (ci.yml job verify), package.json scripts.pagefind"))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "e2e").Env, map[string]string{"SHARED": "step", "CONFIG": "examples/min.yaml", "CI": "true"}))

	qt.Check(t, qt.IsTrue(hasNote(proj, "CI step `bun run a11y` (ci.yml job verify) is not run: CI supplies it ${{ }} values")), qt.Commentf("notes = %v", proj.Notes))
	qt.Check(t, qt.IsTrue(hasNote(proj, "CI step `bun run db:test` (ci.yml job db) is not run: its job starts service containers")), qt.Commentf("notes = %v", proj.Notes))
}

// What an aggregate script runs beyond the gates it names is still CI's job:
// dropping it leaves the local run green without the step, and losing its
// ordering starts it before the gate it followed.
func TestCIAggregateLeftoverRunsAfterTheGatesItFollowed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// The Makefile's ci is the one aggregate detection claims, so the
	// package script CI runs is left to the CI-step reader.
	testutil.Write(t, root, "Makefile", "ci:\n\ttrue\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"lint":"biome check .","verify":"bun run lint && tsc --noEmit"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push]\njobs:\n  a:\n    steps:\n      - run: bun run verify\n")

	verify := gateNamed(t, detect(t, root), "verify")
	qt.Check(t, qt.DeepEquals(verify.Argv, []string{"sh", "-c", "tsc --noEmit"}))
	qt.Check(t, qt.DeepEquals(verify.Needs, []string{"lint"}))
}

// A repository whose CI runs nothing beyond the roles is detected exactly as
// before: no build ordering appears from nowhere.
func TestCIScriptStepsCoveredByRolesChangeNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"build":"tsc","test":"vitest run","ci":"bun run build && bun run test"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push, pull_request]\njobs:\n  a:\n    steps:\n      - run: bun run ci\n      - run: bun run test\n")

	proj := detect(t, root)
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "build").Serial))
	qt.Check(t, qt.IsFalse(slices.ContainsFunc(proj.Gates, func(g Gate) bool { return strings.HasPrefix(g.Source, "CI step") })),
		qt.Commentf("gates = %v", proj.Gates))
}

// Playwright (and any other declared-role CI script) sets CI on the step so
// reuseExistingServer is off. That env has to reach the existing test gate,
// not only extra scripts like knip that detection did not already cover.
func TestCIScriptEnvReachesADeclaredRole(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"test":"playwright test"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push]\njobs:\n  a:\n    steps:\n      - run: bun run test\n")

	env := gateNamed(t, detect(t, root), "test").Env
	qt.Check(t, qt.Equals(env["CI"], "true"), qt.Commentf("env = %v", env))
}

// Workflow-level env and defaults apply to every job the way job-level ones
// do: the script runs with that env, and a workflow-wide working-directory
// moves every step out of the root.
func TestCIScriptStepsReadWorkflowLevelEnvAndDefaults(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"test":"vitest run","knip":"knip","sub":"x"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push]\nenv:\n  NODE_ENV: test\n  SHARED: workflow\njobs:\n  a:\n    env:\n      SHARED: job\n    steps:\n      - run: bun run knip\n")
	testutil.Write(t, root, ".github/workflows/web.yml", "on: [push]\ndefaults:\n  run:\n    working-directory: web\njobs:\n  a:\n    steps:\n      - run: bun run sub\n")

	proj := detect(t, root)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "knip").Env, map[string]string{"NODE_ENV": "test", "SHARED": "job", "CI": "true"}))
	qt.Check(t, qt.IsFalse(hasGate(proj, "sub")), qt.Commentf("gates = %v", proj.Gates))
}

// A block scalar holding one command is that command: `run: |` then
// `bun run knip` is the same step as `run: bun run knip`. Two commands are not
// a script step.
func TestCIScriptStepsReadABlockScalarRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"test":"vitest run","knip":"knip","pagefind":"pagefind","two":"x"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push]\njobs:\n  a:\n    steps:\n      - run: |\n          bun run knip\n      - name: index\n        run: >-\n          bun run pagefind\n        env:\n          A: b\n      - run: |\n          bun run two\n          bun run test\n")

	proj := detect(t, root)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "knip").Argv, []string{"bun", "run", "knip"}))
	qt.Check(t, qt.Equals(gateNamed(t, proj, "pagefind").Env["A"], "b"))
	qt.Check(t, qt.IsFalse(hasGate(proj, "two")), qt.Commentf("gates = %v", proj.Gates))
}

// Go's convention build discards what it compiles, so nothing a CI step runs
// reads it: it stays concurrent beside the CI script gates.
func TestCIScriptStepsLeaveTheGoConventionBuildConcurrent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module example.com/x\n\ngo 1.22\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"gate":"scripts/gate.sh"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push, pull_request]\njobs:\n  a:\n    steps:\n      - run: bun run gate\n")

	proj := detect(t, root)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "build").Argv, []string{"go", "build", "-o", "/dev/null", "./..."}))
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "build").Serial))
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "gate").Serial))
}

// A Go-only submodule inside a superproject ran the superproject's install
// on every gate, and parallel submodule gates raced on that one
// node_modules. The repository root bounds the search, for a Node lockfile
// and for uv.lock.
func TestSubmoduleDoesNotInstallItsSuperproject(t *testing.T) {
	t.Parallel()
	super := t.TempDir()
	testutil.Write(t, super, "package.json", `{}`)
	testutil.Write(t, super, "bun.lock", "")
	testutil.Write(t, super, "uv.lock", "version = 1\n")
	testutil.Write(t, super, "sub/.git", "gitdir: ../.git/modules/sub\n")
	testutil.Write(t, super, "sub/go.mod", "module example.com/sub\n\ngo 1.27\n")

	proj := detect(t, filepath.Join(super, "sub"))
	qt.Check(t, qt.Equals(proj.Root, filepath.Join(super, "sub")))
	qt.Check(t, qt.Equals(proj.Workspace, ""))
	qt.Check(t, qt.HasLen(proj.Installs, 0))
}

// A workspace package's script that CI runs with `bun run --filter` is a gate too:
// majordomo's Expo native-config check failed in CI while the local gate, blind to
// it, stayed green.
func TestCIFilteredWorkspaceScriptIsGated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"workspaces":["apps/*"],"scripts":{"lint":"biome check ."}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "apps/mobile/package.json", `{"name":"@app/mobile","scripts":{"check:native-config":"expo-doctor"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", `on: push
jobs:
  verify:
    steps:
      - name: Mobile native config gate
        run: bun run --filter '@app/mobile' check:native-config
`)

	g := gateNamed(t, detectCtx(ctx, t, root), "check:native-config")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"bun", "run", "--filter", "@app/mobile", "check:native-config"}))
}

// `bun run --filter <pkg> test` runs the package's test, not the root's, so a
// role-named script cannot be dropped as already covered: the root either has
// no test gate to cover it, or has a different one.
func TestCIFilteredWorkspaceRoleScriptIsGated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"workspaces":["apps/*"],"scripts":{"build":"vite build","test":"vitest run"}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "apps/mobile/package.json", `{"name":"mobile","scripts":{"test":"vitest run --root ."}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", `on: push
jobs:
  verify:
    steps:
      - run: bun run --filter mobile test
`)

	proj := detectCtx(ctx, t, root)
	g := gateNamed(t, proj, "test:mobile")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"bun", "run", "--filter", "mobile", "test"}))
	qt.Check(t, qt.IsTrue(hasGate(proj, "test")), qt.Commentf("the root's own test gate is still there"))
}

// A declined aggregate's chain is read by the parser Work uses: a turbo
// segment holding a flag stays one step no gate is named for, a quoted script
// name is the script, and a resolved turbo path is turbo.
func TestCIScriptStepsReadAChainAsWorkDoes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		chain string
		gate  string
		want  []string // argv of the gate, nil for none
	}{
		{"flagged turbo segment", "turbo run lint validate --filter=x", "validate", nil},
		{"quoted script", `bun run "pagefind"`, "pagefind", []string{"bun", "run", "pagefind"}},
		{"resolved turbo path", "./node_modules/.bin/turbo run validate", "validate", []string{"TURBO", "run", "validate"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			ctx := withPath(t, filepath.Join(root, "no-such-bin"))
			testutil.Write(t, root, "package.json", `{"scripts":{"build":"vite build","lint":"biome check .","test":"vitest run",
				"validate":"tsx v.ts","pagefind":"pagefind","ci":"`+strings.ReplaceAll(c.chain, `"`, `\"`)+`"}}`)
			testutil.Write(t, root, "bun.lock", "")
			testutil.Write(t, root, "turbo.json", `{"tasks":{"build":{},"lint":{},"test":{},"validate":{}}}`)
			turbo := testutil.WriteExecutable(t, root, "node_modules/.bin/turbo")
			testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push, pull_request]\njobs:\n  a:\n    steps:\n      - run: bun run ci\n")

			want := slices.Clone(c.want)
			if len(want) > 0 && want[0] == "TURBO" {
				want[0] = turbo
			}
			proj := detectCtx(ctx, t, root)
			i := slices.IndexFunc(proj.Gates, func(g Gate) bool { return g.Name == c.gate })
			if want == nil {
				qt.Assert(t, qt.IsTrue(i < 0), qt.Commentf("gates = %v", proj.Gates))
				return
			}
			qt.Assert(t, qt.IsTrue(i >= 0), qt.Commentf("gates = %v", proj.Gates))
			qt.Check(t, qt.DeepEquals(proj.Gates[i].Argv, want))
		})
	}
}

// A Makefile line is a rule head by one reading, whether the gate list or the
// recipe walker asks: `build lint:` declares both, and an assignment declares
// nothing, however it is spelled.
func TestMakefileRuleHeadsAreReadOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:=bar\nvuln::=x\nbuild lint:\n\tgo build ./...\n")

	var names []string
	for _, g := range makefileGates(t.Context(), root) {
		names = append(names, g.Name)
	}
	qt.Check(t, qt.DeepEquals(names, []string{"build", "lint"}))
	qt.Check(t, qt.Equals(makeRecipes(root, "lint"), "\tgo build ./..."))
	qt.Check(t, qt.Equals(makeRecipes(root, "test"), ""))
}

// A declined aggregate's leftover steps keep the chain's order: they wait
// for every gate that took a step before them, so a reader after build does
// not race the dist build writes.
func TestSplitAggregateLeftoversNeedEarlierChainGates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"scripts":{"X":"tool-x","build":"vite build","ci":"bun run X && bun run build && tool-reader"}}`)
	testutil.Write(t, root, "bun.lock", "")

	proj := detectCtx(ctx, t, root)
	g := gateNamed(t, proj, "ci")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"sh", "-c", "tool-reader"}))
	qt.Check(t, qt.DeepEquals(g.Needs, []string{"build"}))
}

// A declined aggregate whose script pipes is one command: its parts are not
// read, so no gate appears for what they would have run.
func TestCIScriptStepsDoNotExpandPipelines(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := withPath(t, filepath.Join(root, "no-such-bin"))
	testutil.Write(t, root, "package.json", `{"scripts":{"build":"vite build","ci":"vite build | cat && bun run extra","extra":"x"}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: [push, pull_request]\njobs:\n  a:\n    steps:\n      - run: bun run ci\n")

	proj := detectCtx(ctx, t, root)
	qt.Check(t, qt.IsFalse(hasGate(proj, "extra")),
		qt.Commentf("gates = %v", proj.Gates))
}

// A markdownlint-cli2 config is the project saying CI lints its markdown; the
// config carries the globs, so the gate passes none.
func TestMarkdownGateFollowsTheConfig(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		files   map[string]string
		tool    bool
		want    bool
		args    int
		wantNot string
	}{
		{name: "config without globs", files: map[string]string{".markdownlint-cli2.yaml": "{}\n"}, tool: true, want: true, args: 3},
		{name: "jsonc config with globs", files: map[string]string{".markdownlint-cli2.jsonc": `{"globs": ["docs/**/*.md"]}`}, tool: true, want: true, args: 1},
		{name: "no config", files: map[string]string{"README.md": "# x\n"}, tool: true},
		{name: "script already runs it", files: map[string]string{
			".markdownlint-cli2.yaml": "{}\n",
			"package.json":            `{"scripts":{"docs":"markdownlint-cli2"}}`,
		}, tool: true},
		{name: "tool missing", files: map[string]string{".markdownlint-cli2.yaml": "{}\n"}, wantNot: "markdownlint-cli2 not installed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			testutil.WriteTree(t, dir, c.files)
			bin := filepath.Join(dir, "no-such-bin")
			if c.tool {
				// LookPath answers by extension on Windows, so an
				// extensionless fixture names no command there and the gate
				// reports the tool missing; the clippy and golangci-lint
				// fixtures carry the suffix for the same reason.
				name := "markdownlint-cli2"
				if runtime.GOOS == "windows" {
					name += ".exe"
				}
				testutil.WriteExecutable(t, dir, filepath.Join("bin", name))
				bin = filepath.Join(dir, "bin")
			}
			ctx := withPath(t, bin)

			proj := detectCtx(ctx, t, dir)
			got := hasGate(proj, "markdown")
			qt.Check(t, qt.Equals(got, c.want))
			if c.want {
				qt.Check(t, qt.HasLen(gateNamed(t, proj, "markdown").Argv, c.args))
			}
			if c.wantNot != "" {
				qt.Check(t, qt.IsTrue(hasNote(proj, c.wantNot)), qt.Commentf("notes = %v", proj.Notes))
			}
		})
	}
}

// canon verify is a PATH tool with no project file of its own, so it is
// inferred in every repository on a machine that has the binary. Without it,
// only a tracked canon.toml earns a skip note.
func TestCanonVerifyGateWhenCanonIsOnPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "README.md", "demo\n")
	name := "canon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := testutil.WriteExecutable(t, dir, filepath.Join("bin", name))
	ctx := withPath(t, filepath.Join(dir, "bin"))

	g := gateNamed(t, detectCtx(ctx, t, dir), "canon")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{bin, "verify", "."}))
	qt.Check(t, qt.Equals(g.Source, "convention: canon"))
}

// A new checkout has no node_modules yet: the copy its install brings is the
// one to run, or its pass is of another canon than main's.
func TestCanonIsTheDeclaredCopyBeforeTheInstall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"devDependencies":{"@rethunk/canon":"^1.0.0"}}`)
	testutil.Write(t, dir, "bun.lock", "{}\n")
	name := "canon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bins := t.TempDir()
	testutil.WriteExecutable(t, bins, name)
	testutil.WriteExecutable(t, bins, strings.Replace(name, "canon", "bun", 1))

	g := gateNamed(t, detectCtx(withPath(t, bins), t, dir), "canon")
	qt.Check(t, qt.Equals(g.Argv[0], filepath.Join(dir, "node_modules", ".bin", "canon")))
}

func TestCanonVerifyGateIsSilentWhenCanonIsAbsent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "README.md", "demo\n")
	ctx := withPath(t, filepath.Join(dir, "no-such-bin"))

	proj := detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, "canon")), qt.Commentf("gates = %v", proj.Gates))
	qt.Check(t, qt.IsFalse(hasNote(proj, "canon")), qt.Commentf("notes = %v", proj.Notes))

	// Git alone on PATH: the note depends on what the index holds.
	gitBin, err := exec.LookPath("git")
	qt.Assert(t, qt.IsNil(err))
	bin := filepath.Dir(gitBin) // Git for Windows finds its install from its own path, so no link there
	if runtime.GOOS != "windows" {
		bin = t.TempDir()
		qt.Assert(t, qt.IsNil(os.Symlink(gitBin, filepath.Join(bin, "git"))))
	}
	ctx = withPath(t, bin)
	testutil.Write(t, dir, "canon.toml", "")
	testutil.Git(t, dir, "init", "--quiet")
	proj = detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsFalse(hasNote(proj, "canon")), qt.Commentf("untracked: notes = %v", proj.Notes))

	testutil.Git(t, dir, "add", "canon.toml")
	proj = detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, "canon")), qt.Commentf("gates = %v", proj.Gates))
	qt.Check(t, qt.IsTrue(hasNote(proj, "bun add -g @rethunk/canon")), qt.Commentf("notes = %v", proj.Notes))
}

// Rethunk-Tech/canon already runs `canon verify` as one of its own gates.
func TestCanonVerifyGateIsSkippedWhenAMakefileAlreadyRunsIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "test:\n\tgo test ./...\n\tcanon verify .\n")
	name := "canon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	testutil.WriteExecutable(t, dir, filepath.Join("bin", name))
	ctx := withPath(t, filepath.Join(dir, "bin"))

	proj := detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, "canon")), qt.Commentf("gates = %v", proj.Gates))
}

// A check script that is one command of its own (`astro check`) is not an
// aggregate of other gates, so declining it by name lost the only run of it;
// a chain of script references is still declined.
func TestAnAggregateScriptRunningItsOwnCommandIsAGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"build":"astro build","check":"astro check"}}`)
	proj := detect(t, dir)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "check").Argv, []string{"bun", "run", "check"}))

	dir = t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"build":"astro build","lint":"biome check .","check":"bun run lint && bun run build"}}`)
	proj = detect(t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, "check")))

	dir = t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"build":"astro build","lint":"biome check .","check":"bun run lint && astro check"}}`)
	proj = detect(t, dir)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "check").Argv, []string{"sh", "-c", "astro check"}))
}

// A bun workspace is audited from its lockfile: audit-bun where it is checked
// out, plain `bun audit` otherwise.
func TestBunWorkspaceGetsAVulnGate(t *testing.T) {
	dir := t.TempDir()
	bun := testutil.WriteExecutable(t, dir, "node_modules/.bin/bun")
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, "bun.lock", "")

	orig := AuditBunScript
	t.Cleanup(func() { AuditBunScript = orig })
	AuditBunScript = filepath.Join(dir, "missing-audit.ts")
	g := gateNamed(t, detect(t, dir), "vuln")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{bun, "audit"}))

	AuditBunScript = filepath.Join(dir, "audit.ts")
	testutil.Write(t, dir, "audit.ts", "")
	g = gateNamed(t, detect(t, dir), "vuln")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{bun, AuditBunScript}))
}

func TestRuffAndRustfmtAreFormatGates(t *testing.T) {
	dir := t.TempDir()
	testutil.Write(t, dir, "pyproject.toml", "[project]\nname = \"x\"\n\n[tool.ruff]\nline-length = 100\n")
	g := gateNamed(t, detect(t, dir), "format")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"uv", "run", "ruff", "format", "--check", "."}))

	plain := t.TempDir()
	testutil.Write(t, plain, "pyproject.toml", "[project]\nname = \"x\"\n")
	qt.Check(t, qt.IsFalse(slices.ContainsFunc(detect(t, plain).Gates, func(g Gate) bool { return g.Name == "format" })))

	rust := t.TempDir()
	testutil.Write(t, rust, "Cargo.toml", "[package]\nname = \"x\"\nversion = \"0.0.0\"\n")
	testutil.WriteExecutable(t, rust, "node_modules/.bin/cargo-fmt")
	g = gateNamed(t, detect(t, rust), "format")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"cargo", "fmt", "--check"}))
}

func TestCargoWorkspaceGatesCoverEveryMember(t *testing.T) {
	ws := t.TempDir()
	testutil.Write(t, ws, "Cargo.toml", "[workspace]\nmembers = [\"a\", \"b\"]\ndefault-members = [\"a\"]\n")
	testutil.WriteExecutable(t, ws, "node_modules/.bin/cargo-fmt")
	proj := detect(t, ws)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "test").Argv, []string{"cargo", "test", "--workspace"}))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "format").Argv, []string{"cargo", "fmt", "--check", "--all"}))
}

// Yarn berry has no --frozen-lockfile, and Yarn 4 given it migrates the
// project, writing .yarnrc.yml into the tree.
func TestYarnBerryInstallsImmutable(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"classic":       {"yarn.lock": "", "package.json": `{"packageManager":"yarn@1.22.22"}`},
		"pin":           {"yarn.lock": "", "package.json": `{"packageManager":"yarn@4.18.0"}`},
		"yarnrc":        {"yarn.lock": "", ".yarnrc.yml": "nodeLinker: node-modules\n"},
		"releases":      {"yarn.lock": "", ".yarn/releases/yarn-4.js": ""},
		"unpinned yarn": {"yarn.lock": ""},
	} {
		ws := t.TempDir()
		testutil.WriteTree(t, ws, files)
		want := []string{"yarn", "install", "--immutable"}
		if name == "classic" || name == "unpinned yarn" {
			want = []string{"yarn", "install", "--frozen-lockfile"}
		}
		qt.Check(t, qt.DeepEquals(frozenInstall(ws), want), qt.Commentf("%s", name))
	}
}

func TestNestedModulesBeyondTheDepthCapAndRoleNamedDirsAreGated(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module root\n\ngo 1.22\n")
	testutil.Write(t, root, "go.work", "go 1.22\n\nuse (\n\t. // root\n\t./a/b/c\n)\n")
	testutil.Write(t, root, "a/b/c/go.mod", "module deep\n\ngo 1.22\n")
	testutil.Write(t, root, "test/go.mod", "module roledir\n\ngo 1.22\n")
	proj := detect(t, root)
	qt.Check(t, qt.Equals(gateNamed(t, proj, "a/b/c").Dir, filepath.Join(root, "a/b/c")))
	qt.Check(t, qt.Equals(gateNamed(t, proj, "test-dir").Dir, filepath.Join(root, "test")))
}

func TestNestedProjectsKeepFormatAndTheirSkippedRoles(t *testing.T) {
	t.Parallel()
	ctx := withPath(t, t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module root\n\ngo 1.22\n")
	testutil.Write(t, root, "rs/Cargo.toml", "[package]\nname = \"x\"\nversion = \"0.0.0\"\n")
	testutil.WriteExecutable(t, root, "rs/node_modules/.bin/cargo-fmt")
	proj := detectCtx(ctx, t, root)
	qt.Check(t, qt.StringContains(gateNamed(t, proj, "rs").Summary, "cargo fmt --check"))
	qt.Check(t, qt.IsTrue(slices.ContainsFunc(proj.Skipped, func(s Skip) bool { return s.Gate == "rs" && (s.Role == "lint" || s.Role == "vuln") })),
		qt.Commentf("skipped = %v", proj.Skipped))
}

func TestTestLikeScriptsAndTargetsNoGateRunsAreReported(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"test":"bun run test:unit","test:unit":"x","test:all":"y","pretest":"z"}}`)
	testutil.Write(t, root, "Makefile", "tests:\n\tfalse\n")
	qt.Check(t, qt.DeepEquals(detect(t, root).Unreached, []string{"test:all", "tests"}))
}

// A test target the role's own target runs as a prerequisite is reached.
func TestMakefileTestPrerequisitesAreReached(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test: test-unit test-race\n\t@echo done\n\ntest-unit:\n\tgo test ./...\n\ntest-race:\n\tgo test -race ./...\n\ntest-slow:\n\tfalse\n")
	qt.Check(t, qt.DeepEquals(detect(t, root).Unreached, []string{"test-slow"}))
}

func TestNestedProjectNoWorkflowNamedIsNotLabelledCI(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module root\n\ngo 1.22\n")
	testutil.Write(t, root, "sub/go.mod", "module sub\n\ngo 1.22\n")
	qt.Check(t, qt.StringContains(gateNamed(t, detect(t, root), "sub").Source, "nested project sub"))
}

// A nested project's vulnerability scan is its own gate, so a caller can run it
// with a network and the chained rest without one.
func TestNestedProjectVulnIsItsOwnGate(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	govulncheck := "govulncheck"
	if runtime.GOOS == "windows" {
		govulncheck += ".exe"
	}
	testutil.WriteExecutable(t, bin, govulncheck)
	ctx := withPath(t, bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module root\n\ngo 1.22\n")
	testutil.Write(t, root, "sub/go.mod", "module sub\n\ngo 1.22\n")
	proj := detectCtx(ctx, t, root)
	scan := gateNamed(t, proj, "sub-vuln")
	qt.Check(t, qt.StringContains(scan.Summary, "govulncheck"))
	qt.Check(t, qt.StringContains(scan.Source, "nested project sub-vuln"))
	qt.Check(t, qt.Equals(scan.Dir, filepath.Join(root, "sub")))
	qt.Check(t, qt.IsFalse(strings.Contains(gateNamed(t, proj, "sub").Summary, "govulncheck")))
}

func TestTestLikeScriptsRunAsTestWhenNoPlainTestExists(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"test:unit":"x","tests":"y","pretest":"z"}}`)
	proj := detect(t, root)
	g := gateNamed(t, proj, "test")
	qt.Check(t, qt.StringContains(strings.Join(g.Argv, " "), "test:unit"))
	qt.Check(t, qt.StringContains(strings.Join(g.Argv, " "), "tests"))

	root = t.TempDir()
	testutil.Write(t, root, "Makefile", "tests:\n\ttrue\n")
	g = gateNamed(t, detect(t, root), "test")
	qt.Check(t, qt.DeepEquals(g.Argv, []string{"make", "tests"}))
}

// A workflows directory with no YAML has nothing for actionlint to read, and
// actionlint exits 3 on it.
func TestNoWorkflowsGateForADirectoryWithoutYAML(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	testutil.Write(t, dir, ".github/workflows/.gitkeep", "")
	testutil.Write(t, dir, ".github/workflows/ci.yml.disabled", "jobs: {}\n")
	testutil.WriteExecutable(t, dir, "node_modules/.bin/actionlint")

	proj := detect(t, dir)
	qt.Check(t, qt.IsFalse(hasGate(proj, "workflows")))
}

func TestUnreadableDirectoryDoesNotHideTheWalk(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced")
	}
	dir := t.TempDir()
	testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", "shellcheck"))
	testutil.Write(t, dir, "package.json", `{"name":"app"}`)
	testutil.Write(t, dir, "aa/a.sh", "true\n")
	testutil.Write(t, dir, "zz/z.sh", "true\n")
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(dir, "aa"), 0)))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "aa"), 0o700) })
	proj := detect(t, dir)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "shell").Argv[2:], []string{"--", "zz/z.sh"}))
}

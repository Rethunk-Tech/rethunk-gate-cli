package detect

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestManifestMemoReadsOncePerDetect(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "package.json")
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(`{"scripts":{"test":"x"}}`), 0o600)))
	ctx := context.WithValue(t.Context(), manifestMemoKey{}, &manifestMemo{pkgs: map[string]pkgResult{}, makes: map[string]map[string]bool{}})
	first, ok := readPackage(ctx, path)
	qt.Assert(t, qt.IsTrue(ok))
	qt.Assert(t, qt.IsNil(os.Remove(path)))
	second, ok := readPackage(ctx, path)
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(second, first))
	_, ok = readPackage(t.Context(), path)
	qt.Check(t, qt.IsFalse(ok))
}

func TestWorkflowUsesRejectsOversizeAction(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "jobs:\n  test:\n    steps:\n      - uses: ./.github/actions/local\n")
	testutil.Write(t, root, ".github/actions/local/action.yml", strings.Repeat("x", maxProjectFileBytes+1))
	_, err := WorkflowUses(root)
	qt.Check(t, qt.IsNotNil(err))
}

func TestPythonManifestReaderReadsOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "pyproject.toml")
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("[project]\nname = \"demo\"\n"), 0o600)))
	manifests := pythonManifestReader{root: dir, files: map[string]pythonManifestResult{}}
	first, ok := manifests.read("pyproject.toml")
	qt.Assert(t, qt.IsTrue(ok))
	qt.Assert(t, qt.IsNil(os.Remove(path)))
	second, ok := manifests.read("pyproject.toml")
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(second, first))
}

func TestCanonGateStaysWhenTheMakefileDoesNotRunCanonVerify(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "test:\n\tgo test ./...\n")
	name := "canon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	testutil.WriteExecutable(t, dir, "bin/"+name)
	ctx := withPath(t, dir+"/bin")
	qt.Check(t, qt.IsFalse(projectDeclaresCanonVerify(t.Context(), dir)))
	proj := detectCtx(ctx, t, dir)
	qt.Check(t, qt.IsTrue(hasGate(proj, "canon")), qt.Commentf("gates = %v", proj.Gates))
}

func TestBunTestConventionNeedsABunWorkspaceAndRealTestFiles(t *testing.T) {
	t.Parallel()
	npm := t.TempDir()
	testutil.Write(t, npm, "package.json", `{"scripts":{"build":"tsc"}}`)
	testutil.Write(t, npm, "package-lock.json", "{}")
	testutil.Write(t, npm, "src/a.test.ts", "export {}\n")
	for _, g := range detect(t, npm).Gates {
		qt.Check(t, qt.Not(qt.DeepEquals(g.Argv, []string{"bun", "test"})))
	}

	skipped := t.TempDir()
	testutil.Write(t, skipped, "node_modules/dep/a.test.js", "")
	testutil.Write(t, skipped, ".cache/b.test.ts", "")
	qt.Check(t, qt.IsFalse(hasBunTests(skipped)))
	testutil.Write(t, skipped, "src/c.test.ts", "")
	qt.Check(t, qt.IsTrue(hasBunTests(skipped)))
}

// A prerequisite reached twice must not end the walk, and a blank or comment
// line inside a recipe must not end the recipe.
func TestMakeRecipesReachesDiamondPrereqsAndSpansBlankLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "ci: lint test\n\ntest: lint e2e\n\nlint:\n\tgolangci-lint run\n\ne2e:\n\tgo build ./...\n\n\t# browsers\n\tplaywright test\n")
	got := makeRecipes(dir, "ci")
	qt.Check(t, qt.IsTrue(strings.Contains(got, "playwright test")), qt.Commentf("recipes = %q", got))
}

func TestNodeToolWithADeclaredDependencyAndNoInstallIsEmpty(t *testing.T) {
	t.Parallel()
	pkg := PackageJSON{DevDeps: map[string]string{"biome": "1"}}
	proj := &Project{env: env.Env{"PATH=" + t.TempDir()}}
	qt.Check(t, qt.Equals(nodeTool(t.TempDir(), proj, pkg, "biome", "biome"), ""))
}

func TestNodeToolIgnoresALoneUvInstall(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	pkg := PackageJSON{DevDeps: map[string]string{"biome": "1"}}
	proj := &Project{Installs: []Install{{Dir: "/d", Argv: []string{"uv", "sync", "--locked"}}}}
	qt.Check(t, qt.Equals(nodeTool(t.TempDir(), proj, pkg, "biome", "biome"), ""))
	proj.Installs = []Install{{Dir: "/d", Argv: []string{"npm", "ci"}}, proj.Installs[0]}
	qt.Check(t, qt.Equals(nodeTool(t.TempDir(), proj, pkg, "biome", "biome"), filepath.Join("/d", "node_modules", ".bin", "biome")))
}

func TestYarnShorthandIsReadAsYarnRun(t *testing.T) {
	t.Parallel()
	scripts := map[string]string{"ui": "yarn e2e"}
	qt.Check(t, qt.IsTrue(runsE2E("yarn e2e", scripts, nil)))
	qt.Check(t, qt.IsTrue(runsE2E("yarn ui", scripts, nil)))
	qt.Check(t, qt.IsFalse(runsE2E("yarn check", map[string]string{"check": "playwright test"}, nil)))
	qt.Check(t, qt.DeepEquals(yarnRun([]string{"yarn", "lint"}), []string{"yarn", "run", "lint"}))
	qt.Check(t, qt.DeepEquals(yarnRun([]string{"yarn", "install"}), []string{"yarn", "install"}))
}

func TestNpmShrinkwrapIsAnNpmLockfile(t *testing.T) {
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{}`)
	testutil.Write(t, dir, "npm-shrinkwrap.json", `{}`)
	qt.Check(t, qt.DeepEquals(packageRunner(dir), []string{"npm", "run"}))
	qt.Check(t, qt.DeepEquals(frozenInstall(dir), []string{"npm", "ci"}))
	qt.Check(t, qt.Equals(locateProject(dir).Workspace, dir))
}

func TestCargoExcludesIgnoresAPackageExclude(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Cargo.toml", "[workspace]\nmembers = [\"crates/m\"]\nexclude = [\"old\"]\n\n[package]\nname = \"x\"\nexclude = [\"docs\"]\n")
	qt.Check(t, qt.DeepEquals(cargoExcludesContext(t.Context(), dir), []string{"old"}))
	testutil.Write(t, dir, "Cargo.toml", "[workspace]\nmembers = [\"crates/m\"]\n\n[package]\nexclude = [\"docs\"]\n")
	qt.Check(t, qt.HasLen(cargoExcludesContext(t.Context(), dir), 0))
}

func TestWorkspaceManifestMemoReadsParsedManifestsOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "turbo.json", `{"tasks":{"build":{"dependsOn":["lint"]}}}`)
	testutil.Write(t, dir, "Cargo.toml", "[workspace]\nexclude = [\"old\"]\n")
	ctx := context.WithValue(t.Context(), manifestMemoKey{}, &manifestMemo{})

	tasks, ok := readTurboTasksContext(ctx, dir)
	qt.Assert(t, qt.IsTrue(ok))
	qt.Assert(t, qt.Equals(len(tasks), 1))
	qt.Check(t, qt.DeepEquals(cargoExcludesContext(ctx, dir), []string{"old"}))
	qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(dir, "turbo.json"))))
	qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(dir, "Cargo.toml"))))

	cachedTasks, ok := readTurboTasksContext(ctx, dir)
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(cachedTasks, tasks))
	qt.Check(t, qt.DeepEquals(cargoExcludesContext(ctx, dir), []string{"old"}))
	ws, all := cargoWorkspaceFlagsContext(ctx, dir)
	qt.Check(t, qt.DeepEquals(ws, []string{"--workspace"}))
	qt.Check(t, qt.DeepEquals(all, []string{"--all"}))
}

func TestMakeGraphParsedOncePerDetection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\tcd a && go test ./...\n")
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		testutil.Write(t, root, name+"/go.mod", "module example.com/"+name+"\n\ngo 1.24\n")
	}
	for range 2 {
		counts := map[string]int{}
		memo := &manifestMemo{
			pkgs: map[string]pkgResult{}, makes: map[string]map[string]bool{},
			hashes: map[string]bool{}, turbos: map[string]turboResult{}, cargos: map[string]cargoResult{},
			parseGraph: func(dir string) (makeGraph, bool) {
				counts[dir]++
				return readMakeGraph(dir)
			},
		}
		ctx := context.WithValue(t.Context(), manifestMemoKey{}, memo)
		proj, err := detectOne(ctx, root)
		qt.Assert(t, qt.IsNil(err))
		ciPackageGates(ctx, &proj)
		qt.Check(t, qt.Equals(counts[root], 1))
		for _, count := range counts {
			qt.Check(t, qt.Equals(count, 1))
		}
	}
}

func TestNestedCandidatesMemoizesCIDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "jobs:\n  test:\n    defaults:\n      run:\n        working-directory: ci-only\n")
	testutil.Write(t, root, "one/go.mod", "module one\n")
	testutil.Write(t, root, "two/go.mod", "module two\n")
	testutil.Write(t, root, "three/go.mod", "module three\n")
	ctx := context.WithValue(t.Context(), manifestMemoKey{}, &manifestMemo{})

	want := []string{"ci-only", "one", "three", "two"}
	qt.Assert(t, qt.DeepEquals(nestedCandidates(ctx, root), want))
	qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(root, ".github/workflows/ci.yml"))))
	qt.Check(t, qt.DeepEquals(nestedCandidates(ctx, root), want))
	qt.Check(t, qt.DeepEquals(nestedCandidates(t.Context(), root), []string{"one", "three", "two"}))
}

func TestDotnetRepoRootsAtTheSolutionFromASubdirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, ".git/HEAD", "")
	testutil.Write(t, dir, "App.sln", "")
	testutil.Write(t, dir, "src/App/App.csproj", "")
	qt.Check(t, qt.Equals(locateProject(filepath.Join(dir, "src")).Root, dir))

	fsharp := t.TempDir()
	testutil.Write(t, fsharp, ".git/HEAD", "")
	testutil.Write(t, fsharp, "App.fsproj", "")
	testutil.Write(t, fsharp, "src/Lib.fs", "")
	qt.Check(t, qt.Equals(locateProject(filepath.Join(fsharp, "src")).Root, fsharp))
}

func TestToolKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"bun", "run", "eslint", "."}, "eslint"},
		{[]string{"uv", "run", "ruff", "check"}, "ruff"},
		{[]string{"go", "vet", "./..."}, "go vet"},
		{[]string{"go"}, "go"},
		{nil, ""},
	} {
		qt.Check(t, qt.Equals(toolKey(tc.argv), tc.want), qt.Commentf("%v", tc.argv))
	}
}

func TestHasDotnetTestReadsTheSdkReferenceAndSkipsBinAndObj(t *testing.T) {
	t.Parallel()
	sdk := t.TempDir()
	testutil.Write(t, sdk, "App.UnitTests.csproj", `<Project><ItemGroup><PackageReference Include="Microsoft.NET.Test.Sdk" /></ItemGroup></Project>`)
	qt.Check(t, qt.IsTrue(hasDotnetTest(sdk)))

	built := t.TempDir()
	testutil.Write(t, built, "App.csproj", "<Project/>")
	testutil.Write(t, built, "bin/Release/Foo.Tests.csproj", "<Project/>")
	testutil.Write(t, built, "obj/Bar.Tests.csproj", "<Project/>")
	qt.Check(t, qt.IsFalse(hasDotnetTest(built)))
}

func TestFallbackTestGatesWithOnlyBrowserScripts(t *testing.T) {
	t.Parallel()
	gates := fallbackTestGates("scripts ", nil, []string{"e2e"}, func(n string) string { return "bun run " + n })
	qt.Assert(t, qt.HasLen(gates, 1))
	qt.Check(t, qt.Equals(gates[0].Name, "test:e2e"))
}

// "^build" listed before a role edge must not hide the edge after it.
func TestTurboCaretDepBeforeARoleEdgeStillSerialises(t *testing.T) {
	t.Parallel()
	dir := turboProject(t, `{"scripts":{"test":"vitest run","typecheck":"tsc --noEmit"}}`, `{"tasks":{"test":{"dependsOn":["^build","typecheck"]},"typecheck":{}}}`)

	proj := detect(t, dir)
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "test").Serial))
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "typecheck").Serial))
}

// A tool go.mod pins outranks the copy on PATH, and one without it keeps the
// PATH ladder.
func TestGoModToolDirectivesBecomeGoToolGates(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.27\n\ntool (\n\tgithub.com/golangci/golangci-lint/v2/cmd/golangci-lint // pinned\n\tgolang.org/x/vuln/cmd/govulncheck\n)\n")
	proj := detect(t, dir)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "tools").Argv, []string{"go", "build", "-o", "/dev/null", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint", "golang.org/x/vuln/cmd/govulncheck"}))
	lint := gateNamed(t, proj, "lint")
	qt.Check(t, qt.DeepEquals(lint.Argv, []string{"go", "tool", "golangci-lint", "run", "--allow-parallel-runners", "./..."}))
	qt.Check(t, qt.DeepEquals(lint.Needs, []string{"tools"}))
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "vuln").Argv, []string{"go", "tool", "govulncheck", "./..."}))

	single := t.TempDir()
	testutil.Write(t, single, "go.mod", "module demo\n\ntool golang.org/x/vuln/cmd/govulncheck\n")
	proj = detect(t, single)
	qt.Check(t, qt.DeepEquals(gateNamed(t, proj, "tools").Argv, []string{"go", "build", "-o", "/dev/null", "golang.org/x/vuln/cmd/govulncheck"}))
	qt.Check(t, qt.HasLen(gateNamed(t, proj, "lint").Needs, 0))

	plain := t.TempDir()
	testutil.Write(t, plain, "go.mod", "module demo\n")
	qt.Check(t, qt.IsFalse(hasGate(detect(t, plain), "tools")))
}

func TestReadSmallRefusesNonRegularAndOversizeFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "big.json", strings.Repeat(" ", maxProjectFileBytes+1))
	_, err := readSmall(filepath.Join(dir, "big.json"))
	qt.Check(t, qt.IsNotNil(err))
	if runtime.GOOS != "windows" {
		qt.Assert(t, qt.IsNil(os.Symlink("/dev/zero", filepath.Join(dir, "package.json"))))
		_, ok := ReadPackageJSON(filepath.Join(dir, "package.json"))
		qt.Check(t, qt.IsFalse(ok))
	}
}

package detect

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

func hasGate(proj Project, name string) bool {
	return slices.ContainsFunc(proj.Gates, func(g Gate) bool { return g.Name == name })
}

// The rok-firmware shape: CI runs pytest and ruff in host/, whose pyproject.toml
// is the only Python manifest, and the root has no project of its own.
func TestCIRunPythonProjectBelowTheRootIsGated(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: host\n        run: uv run pytest\n")
	testutil.Write(t, root, "host/pyproject.toml", "[dependency-groups]\ndev = [\"pytest>=8\", \"ruff>=0.6\"]\n")

	host := gateNamed(t, detect(t, root), "host")
	qt.Check(t, qt.Equals(host.Dir, filepath.Join(root, "host")))
	qt.Check(t, qt.StringContains(host.Display(), "uv run pytest"))
	qt.Check(t, qt.StringContains(host.Display(), "uv run ruff check ."))

	// An Azure pipeline names the directory and the tools the same way.
	azure := t.TempDir()
	testutil.Write(t, azure, "Makefile", "")
	testutil.Write(t, azure, ".azuredevops/pipelines/ci.yml",
		"steps:\n  - script: |\n      set -euo pipefail\n      govulncheck ./...\n    workingDirectory: a/b/svc\n    displayName: \"pytest too\"\n  - task: X@1\n    inputs:\n      workingDirectory: $(Build.SourcesDirectory)/x\n")
	testutil.Write(t, azure, "a/b/svc/go.mod", "module svc\n")
	qt.Check(t, qt.IsTrue(hasGate(detect(t, azure), "a/b/svc")))
	got := CIGaps(t.Context(), azure, []string{"make ci"})
	qt.Assert(t, qt.HasLen(got, 1), qt.Commentf("gaps = %v", got))
	qt.Check(t, qt.StringContains(got[0], "(.azuredevops/pipelines/ci.yml:4)"))
}

// A nested manifest CI never names is still found, one or two levels down.
func TestNestedGoModuleIsFoundWithoutCI(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "")
	testutil.Write(t, root, "svc/go.mod", "module svc\n")
	testutil.Write(t, root, "tools/lint/go.mod", "module lint\n")
	testutil.Write(t, root, "a/b/c/go.mod", "module deep\n")

	proj := detect(t, root)
	qt.Check(t, qt.IsTrue(hasGate(proj, "svc")))
	qt.Check(t, qt.IsTrue(hasGate(proj, "tools/lint")))
	qt.Check(t, qt.IsFalse(hasGate(proj, "a/b/c")), qt.Commentf("three levels down is out of reach"))
}

// Installed, vendored and fixture trees carry manifests that are not the
// project's, and a hidden directory is tooling's.
func TestNestedDiscoverySkipsInstalledVendoredAndFixtureTrees(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "")
	for _, dir := range []string{"node_modules/x", "vendor/y", "testdata/z", ".venv/w", ".cache/v", "src/vendor/u"} {
		testutil.Write(t, root, dir+"/go.mod", "module m\n")
	}
	qt.Check(t, qt.IsFalse(slices.ContainsFunc(detect(t, root).Gates, func(g Gate) bool {
		return g.Name != "canon" // present only where canon is installed
	})))
}

// Discovery asks git, so a manifest under an ignored directory is not a
// project. Skipped where git is absent.
func TestNestedDiscoveryRespectsGitignore(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "")
	testutil.Write(t, root, ".gitignore", "scratch/\n")
	testutil.Write(t, root, "scratch/go.mod", "module scratch\n")
	testutil.Write(t, root, "real/go.mod", "module real\n")
	cmd := exec.CommandContext(t.Context(), "git", "init", "-q")
	cmd.Dir = root
	qt.Assert(t, qt.IsNil(cmd.Run()))

	proj := detect(t, root)
	qt.Check(t, qt.IsTrue(hasGate(proj, "real")))
	qt.Check(t, qt.IsFalse(hasGate(proj, "scratch")))
}

// A nested Python project under a root that is one too is a workspace member.
func TestNestedPythonUnderAPythonRootIsNotGatedTwice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"root\"\n")
	testutil.Write(t, root, "pkg/pyproject.toml", "[project]\nname = \"pkg\"\n")
	qt.Check(t, qt.IsFalse(hasGate(detect(t, root), "pkg")))
}

// The gravewell shape: a Go module and a package.json that declares build, lint
// and test side by side. The package scripts won every role and the Go gates
// were dropped, so CI's go build and tests ran nowhere.
func TestGoModuleBesideAPackageJSONStillRuns(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, "main.go", "package main\n\n//go:embed all:dist\nvar assets string\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"build":"vite build","lint":"biome check .","test":"bun test"}}`)
	testutil.Write(t, root, "bun.lock", "")

	proj := detect(t, root)
	goGate := gateNamed(t, proj, "go")
	qt.Check(t, qt.StringContains(goGate.Display(), "go build -o /dev/null ./..."))
	qt.Check(t, qt.StringContains(goGate.Display(), "go test -race ./..."))
	// An embed reads the dist/ the build rewrites, so the two cannot overlap.
	qt.Check(t, qt.IsTrue(goGate.Serial))
	qt.Check(t, qt.IsTrue(gateNamed(t, proj, "build").Serial))
	qt.Check(t, qt.Equals(gateNamed(t, proj, "build").Display(), "bun run build"))
}

// The mortar shape: the embed is there, but no other toolchain builds, so the
// build gate is Go's own and writes nothing the tests read.
func TestGoGateOverlapsGoBuildDespiteAnEmbed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, "main.go", "package main\n\n//go:embed all:dist\nvar assets string\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"lint":"biome check .","test":"bun test"}}`)
	testutil.Write(t, root, "bun.lock", "")

	proj := detect(t, root)
	qt.Check(t, qt.Equals(gateNamed(t, proj, "build").Display(), "go build -o /dev/null ./..."))
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "build").Serial))
	qt.Check(t, qt.IsFalse(gateNamed(t, proj, "go").Serial))
}

// Without an embed there is nothing to order, so the Go gate overlaps.
func TestGoGateBesideAPackageJSONIsConcurrentWithoutAnEmbed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"build":"vite build"}}`)
	testutil.Write(t, root, "bun.lock", "")

	qt.Check(t, qt.IsFalse(gateNamed(t, detect(t, root), "go").Serial))
}

// A Makefile target wraps the toolchain it names, so a Go convention that lost
// to it lost on purpose and is not run beside it.
func TestGoConventionLosingToAMakefileIsNotRunBesideIt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, "Makefile", "build:\n\tgo build -o bin ./...\ntest:\n\tgo test -race ./...\n")
	qt.Check(t, qt.IsFalse(hasGate(detect(t, root), "go")))
}

// The apply-kit shape on a fresh clone: no node_modules, a second tsconfig for
// the extension, knip declared, and bun tests with no test script.
func TestNodeToolsDeclaredButNotInstalledAreStillDetected(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"devDependencies":{"typescript":"^7","@biomejs/biome":"^2","knip":"^6"}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "tsconfig.json", "{}")
	testutil.Write(t, root, "tsconfig.extension.json", "{}")
	testutil.Write(t, root, "tsconfig.build.json", "{}")
	testutil.Write(t, root, "src/a.test.ts", "")

	proj := detect(t, root)
	typecheck := gateNamed(t, proj, "typecheck")
	// Where tsc comes from depends on the machine (a global install wins on
	// PATH), so the test pins the command shape and not the binary's path.
	qt.Check(t, qt.StringContains(typecheck.Display(), "tsc"))
	qt.Check(t, qt.StringContains(typecheck.Display(), "--noEmit -p tsconfig.extension.json"))
	qt.Check(t, qt.IsFalse(strings.Contains(typecheck.Display(), "tsconfig.build.json")))
	qt.Check(t, qt.IsTrue(hasGate(proj, "lint")))
	qt.Check(t, qt.Equals(filepath.Base(gateNamed(t, proj, "knip").Argv[0]), "knip"))
	qt.Check(t, qt.Equals(gateNamed(t, proj, "test").Display(), "bun test"))
}

// A tool the package does not declare is not invented, install or not.
func TestUndeclaredNodeToolsAreNotInvented(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "tsconfig.json", "{}")
	qt.Check(t, qt.IsFalse(hasGate(detect(t, root), "knip")))
}

// A CI-run directory a root gate already enters still gets the roles that
// gate never runs: the global-ai-alliance backend, whose make target builds
// and tests but never lints or scans.
func TestEnteredDirectoryStillGetsTheRolesNothingRuns(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\t@cd backend && go build ./...\ntest:\n\t@cd backend && go test ./...\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: backend\n")
	testutil.Write(t, root, "backend/go.mod", "module b\n")

	proj := detect(t, root)
	backend := gateNamed(t, proj, "backend")
	qt.Check(t, qt.IsFalse(strings.Contains(backend.Display(), "go build")))
	qt.Check(t, qt.IsFalse(strings.Contains(backend.Display(), "go test")))
	qt.Check(t, qt.IsTrue(hasNote(proj, "backend/ is entered by Makefile target")))
}

// Only what CI runs is gated beside a package.json that won the roles: a CI that
// calls one wrapper script never runs Go, and running it here would fail on
// checks the project does not make.
func TestGoBesideAPackageJSONIsLeftAloneWhenCINeverRunsGo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"build":"vite build","gate":"scripts/gate.sh"}}`)
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - run: bun run gate\n")

	proj := detect(t, root)
	qt.Check(t, qt.IsFalse(hasGate(proj, "go")))
	qt.Check(t, qt.IsTrue(hasNote(proj, "but CI never runs go")))
}

// A workflow runs a toolchain when a command in a `run:` step says so, read by
// the scan CI gap detection uses: a comment, or a mention outside a command,
// is not CI running it.
func TestCIRunsToolchainReadsRunCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		chain string
		run   string
		want  bool
	}{
		{"uv run is python", "python", "      - run: uv run script.py\n", true},
		{"cargo build is rust", "rust", "      - run: cargo build --release\n", true},
		{"pyrefly is python", "python", "      - run: pyrefly check\n", true},
		{"go mod tidy is go", "go", "      - run: go mod tidy\n", true},
		{"block scalar line", "go", "      - run: |\n          make setup\n          go vet ./...\n", true},
		{"a comment is not a command", "go", "      - run: bun run gate # go test ./...\n", false},
		{"a comment line in a block is not a command", "go", "      - run: |\n          # go test ./...\n          bun run gate\n", false},
		{"a step name is not a command", "go", "      - name: go test ./...\n        run: bun run gate\n", false},
		{"another toolchain", "rust", "      - run: go test ./...\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.Write(t, root, ".github/workflows/ci.yml", c.run)
			qt.Check(t, qt.Equals(ciRunsToolchain(t.Context(), root, c.chain), c.want))
		})
	}
}

// A CI step that names only a wrapper runs whatever the wrapper holds: a `make
// ci` target, or a `ci` package script, that reaches `go test` is CI running
// go, so the go convention gates are not discarded.
func TestCIRunsToolchainFollowsAWrapper(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, manifest, run string }{
		{"make target", "Makefile", "      - run: make ci\n"},
		{"package script", "package.json", "      - run: bun run ci\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if c.manifest == "Makefile" {
				testutil.Write(t, root, "Makefile", "ci:\n\tgo test ./...\n")
			} else {
				testutil.Write(t, root, "package.json", `{"scripts":{"ci":"go test ./..."}}`)
			}
			testutil.Write(t, root, ".github/workflows/ci.yml", c.run)
			qt.Check(t, qt.IsTrue(ciRunsToolchain(t.Context(), root, "go")))
		})
	}
}

// knip run from a package script is that script's, so declaring it as a
// devDependency does not run it twice.
func TestKnipAlreadyRunByAScriptIsNotAddedAgain(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"lint":"biome check . && knip"},"devDependencies":{"knip":"^6"}}`)
	testutil.Write(t, root, "bun.lock", "")
	qt.Check(t, qt.IsFalse(hasGate(detect(t, root), "knip")))
}

// CI's go test runs under the race detector, so the detected one does too.
func TestDetectedGoTestRunsUnderTheRaceDetector(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	qt.Check(t, qt.Equals(gateNamed(t, detect(t, root), "test").Display(), "go test -race ./..."))
}

// A workspace member that also has a script-less package.json is still the
// root's crate: gating it again races cargo on the shared target/.
func TestCargoWorkspaceMemberWithLockfileIsNotANestedProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Cargo.toml", "[workspace]\nmembers = [\"crates/*\"]\n")
	testutil.Write(t, root, "crates/console/Cargo.toml", "[package]\nname = \"console\"\n")
	testutil.Write(t, root, "crates/console/package.json", `{}`)
	testutil.Write(t, root, "crates/console/package-lock.json", `{}`)
	qt.Check(t, qt.IsFalse(hasGate(detect(t, root), "crates/console")))
}

// A member crate that is also a real JS package keeps only the package's
// own roles, not the workspace cargo commands.
func TestCargoWorkspaceMemberWithNpmTestRunsOnlyThePackageScript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Cargo.toml", "[workspace]\nmembers = [\"crates/*\"]\n")
	testutil.Write(t, root, "crates/console/Cargo.toml", "[package]\nname = \"console\"\n")
	testutil.Write(t, root, "crates/console/package.json", `{"scripts":{"test":"node test.js"}}`)
	testutil.Write(t, root, "crates/console/package-lock.json", `{}`)
	nested := gateNamed(t, detect(t, root), "crates/console")
	qt.Check(t, qt.StringContains(nested.Display(), "test"))
	qt.Check(t, qt.IsFalse(strings.Contains(nested.Display(), "cargo")))
}

func TestCargoWorkspaceExcludedCrateIsGatedAsNested(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Cargo.toml", "[workspace]\nmembers = [\"a\"]\nexclude = [\n  \"tools/x\", # why\n  \"gone\",\n]\n")
	testutil.Write(t, root, "a/Cargo.toml", "[package]\nname = \"a\"\n")
	testutil.Write(t, root, "tools/x/Cargo.toml", "[package]\nname = \"x\"\n")
	proj := detect(t, root)
	qt.Check(t, qt.IsTrue(hasGate(proj, "tools/x")))
	qt.Check(t, qt.IsFalse(hasGate(proj, "a")))
	qt.Check(t, qt.IsFalse(hasGate(proj, "gone")))
}

// YAML allows a list's dashes at the indent of the key that holds it.
func TestCIStepsAtTheIndentOfTheirKeyAreRead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"specs":"node specs.js","last":"node last.js"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", `on:
  push:
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
    - uses: actions/checkout@v7
    - name: Specs
      run: npm run specs
    - run: npm run last
    timeout-minutes: 5
`)

	proj := detect(t, root)
	qt.Check(t, qt.IsTrue(hasGate(proj, "specs")))
	qt.Check(t, qt.IsTrue(hasGate(proj, "last")))
}

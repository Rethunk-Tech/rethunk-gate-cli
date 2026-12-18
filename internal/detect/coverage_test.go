package detect

import (
	"bufio"
	"strings"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

func gaps(t *testing.T, workflow string, gates ...string) []string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", workflow)
	return CIGaps(t.Context(), root, gates)
}

// The rok-firmware shape: CI runs pytest and ruff in host/, and the only gate
// is actionlint.
func TestCIGapsNamesPytestAndRuffNoGateRuns(t *testing.T) {
	t.Parallel()
	got := gaps(t, "jobs:\n  host:\n    steps:\n      - run: uv run ruff check .\n      - run: uv run pytest\n", "actionlint")
	qt.Assert(t, qt.HasLen(got, 2))
	qt.Check(t, qt.StringContains(got[0], "(.github/workflows/ci.yml:4)"))
	qt.Check(t, qt.StringContains(got[0], "no gate runs ruff"))
	qt.Check(t, qt.StringContains(got[1], "(.github/workflows/ci.yml:5)"))
	qt.Check(t, qt.StringContains(got[1], "no gate runs pytest"))
}

// A tool a gate runs is not reported, whichever gate and however it is reached.
func TestCIGapsIgnoresWhatAGateRuns(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.HasLen(gaps(t, "      - run: uv run pytest\n", "uv run pytest"), 0))
	qt.Check(t, qt.HasLen(gaps(t, "      - run: uv run pytest\n", "sh -c uv run ruff check . && uv run pytest"), 0))
}

// A generated or minified workflow can carry one line past any fixed read
// buffer. The scan must not stop there: what follows is the evidence doctor
// reports, and losing it silently is a clean bill of health nobody checked.
func TestCIGapsReadsPastAVeryLongWorkflowLine(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", bufio.MaxScanTokenSize+1)
	workflow := "jobs:\n  scan:\n    steps:\n      - run: echo " + long + "\n      - run: osv-scanner --lockfile=bun.lock\n"
	got := gaps(t, workflow)
	qt.Assert(t, qt.HasLen(got, 1), qt.Commentf("the scan stopped at the long line: %q", got))
	qt.Check(t, qt.StringContains(got[0], "no gate runs osv-scanner"))
}

// A sibling key after a `- run: |` block ends the block: its text is not shell.
func TestCIRunBlockEndsAtASiblingKey(t *testing.T) {
	t.Parallel()
	got := gaps(t, "jobs:\n  scan:\n    steps:\n      - run: |\n          echo hi\n        name: osv-scanner --lockfile=bun.lock\n")
	qt.Check(t, qt.HasLen(got, 0), qt.Commentf("got %q", got))
}

// An Azure pipeline's `script:` steps are read, and one that opts out of
// pushes with `trigger: none` is not.
func TestCIScriptStepsReadsAzurePipelines(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".azuredevops/pipelines/build.yml", "steps:\n- script: bun run build\n  displayName: build\n- bash: echo hi\n")
	testutil.Write(t, root, ".azuredevops/pipelines/manual.yml", "trigger: none\nsteps:\n  - script: bun run e2e\n")
	steps := ciScriptSteps(root)
	qt.Assert(t, qt.HasLen(steps, 1))
	qt.Check(t, qt.Equals(steps[0].script, "build"))
}

// The gravewell shape: CI vets and race-tests Go, the gates run neither.
func TestCIGapsNamesGoVetAndRaceTests(t *testing.T) {
	t.Parallel()
	workflow := "      - run: go build ./...\n      - run: go vet ./...\n      - run: go test -race ./...\n"
	got := gaps(t, workflow, "bun run build", "govulncheck ./...")
	qt.Assert(t, qt.HasLen(got, 3))
	qt.Check(t, qt.StringContains(got[2], "no gate runs go test -race"))

	// golangci-lint runs go vet, and a plain go test is not a race run.
	got = gaps(t, workflow, "go build ./...", "golangci-lint run ./...", "go test ./...")
	qt.Assert(t, qt.HasLen(got, 1))
	qt.Check(t, qt.StringContains(got[0], "go test -race"))

	// -race on another command does not race-check go test.
	qt.Check(t, qt.HasLen(gaps(t, workflow, "go build ./...", "golangci-lint run ./...", "go test ./... && echo -race"), 1))

	qt.Check(t, qt.HasLen(gaps(t, workflow, "go build ./... && go vet ./... && go test -race ./..."), 0))
}

// The citadel-cli shape: a .gate.toml run string names a script that race-tests.
func TestCIGapsCreditsTheScriptAGateRuns(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - run: go test -race ./...\n")
	testutil.Write(t, root, "scripts/cov.sh", "#!/bin/sh\ngo test -race ./... -cover >\"$tmp\" 2>&1 || exit 1\n")
	text := GateCommandText(root, "", []string{"sh", "-c", "bash scripts/cov.sh"}, ".gate.toml")
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, []string{text}), 0))
}

// A package.json outside the workspace globs is not part of the turbo graph.
func TestCIGapsTurboCreditsOnlyWorkspacePackages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - run: go test -race ./...\n")
	testutil.Write(t, root, "package.json", `{"workspaces":["packages/*"]}`)
	testutil.Write(t, root, "stray/package.json", `{"scripts":{"t":"go test -race ./..."}}`)
	turbo := []string{"turbo run test"}
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, turbo), 1))
	testutil.Write(t, root, "packages/node_modules/dep/package.json", `{"scripts":{"t":"go test -race ./..."}}`)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, turbo), 1))
	// A package may be named like a build output.
	testutil.Write(t, root, "packages/build/package.json", `{"scripts":{"t":"go test -race ./..."}}`)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, turbo), 0))
}

func TestWorkspaceScriptsSkipsVendoredDirectories(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{".git", "node_modules", ".venv", "vendor"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.Write(t, root, "package.json", `{"workspaces":["packages/**"]}`)
			testutil.Write(t, root, "packages/"+dir+"/pkg/package.json", `{"scripts":{"t":"vendored-marker"}}`)
			qt.Check(t, qt.Equals(workspaceScripts(root), "{\"workspaces\":[\"packages/**\"]}\n"))
		})
	}
}

// `**` spans directories and `!` excludes.
func TestCIGapsWorkspaceGlobsSpanAndExclude(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - run: go test -race ./...\n")
	testutil.Write(t, root, "package.json", `{"workspaces":["packages/**","!packages/**/skip"]}`)
	turbo := []string{"turbo run test"}
	testutil.Write(t, root, "packages/a/skip/package.json", `{"scripts":{"t":"go test -race ./..."}}`)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, turbo), 1))
	testutil.Write(t, root, "packages/a/b/deep/package.json", `{"scripts":{"t":"go test -race ./..."}}`)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, turbo), 0))
}

func TestWorkspaceGlobsPreservesQuotesInsideQuotedScalar(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "pnpm-workspace.yaml", "packages:\n  - \"'packages/*'\"\n")

	qt.Check(t, qt.DeepEquals(workspaceGlobs(root), []string{"'packages/*'"}))
}

// The global-ai-alliance shape: osv-scanner and govulncheck run in CI only.
func TestCIGapsNamesScannersNoGateRuns(t *testing.T) {
	t.Parallel()
	got := gaps(t, "      - run: govulncheck ./...\n      - run: osv-scanner --lockfile=bun.lock\n", "make ci")
	qt.Check(t, qt.HasLen(got, 2))
}

// actionlint is skipped when it is not installed, and CI still runs it.
func TestCIGapsNamesActionlintNoGateRuns(t *testing.T) {
	t.Parallel()
	got := gaps(t, "      - run: actionlint\n", "make ci")
	qt.Check(t, qt.HasLen(got, 1))
	qt.Check(t, qt.HasLen(gaps(t, "      - run: actionlint\n", "actionlint"), 0))
}

// shellcheck is skipped when it is not installed, and CI still runs it.
func TestCIGapsNamesShellcheckNoGateRuns(t *testing.T) {
	t.Parallel()
	got := gaps(t, "      - run: shellcheck scripts/ci.sh\n", "make ci")
	qt.Check(t, qt.HasLen(got, 1))
	qt.Check(t, qt.StringContains(got[0], "CI runs `shellcheck scripts/ci.sh`"))
	qt.Check(t, qt.StringContains(got[0], "no gate runs shellcheck"))
	qt.Check(t, qt.HasLen(gaps(t, "      - run: shellcheck scripts/ci.sh\n", "shellcheck scripts/ci.sh"), 0))
}

// `uv audit` is two words, so a gate that only runs `uv run` does not cover it.
func TestCIGapsNamesUvAuditNoGateRuns(t *testing.T) {
	t.Parallel()
	got := gaps(t, "      - run: uv run pytest\n      - run: uv audit\n", "uv run pytest")
	qt.Check(t, qt.HasLen(got, 1))
	qt.Check(t, qt.StringContains(got[0], "no gate runs uv audit"))
	qt.Check(t, qt.HasLen(gaps(t, "      - run: uv audit\n", "uv audit"), 0))
}

// `cargo audit` is two words, so a gate that only runs `cargo test` does not cover it.
func TestCIGapsNamesCargoAuditNoGateRuns(t *testing.T) {
	t.Parallel()
	got := gaps(t, "      - run: cargo test\n      - run: cargo audit\n", "cargo test")
	qt.Check(t, qt.HasLen(got, 1))
	qt.Check(t, qt.StringContains(got[0], "no gate runs cargo audit"))
	qt.Check(t, qt.HasLen(gaps(t, "      - run: cargo audit\n", "cargo audit"), 0))
}

// A command outside the fixed list is never a finding: the YouDone packaging
// script, arbitrary shell, and anything built from an expression.
func TestCIGapsIgnoresUnknownCommands(t *testing.T) {
	t.Parallel()
	workflow := "      - run: bun scripts/package.ts\n      - run: ./deploy.sh --now\n      - run: ${{ matrix.run }}\n      - run: echo go test\n      # - run: go test ./...\n"
	qt.Check(t, qt.HasLen(gaps(t, workflow, "actionlint"), 0))
}

// The potluck shape: knip runs in CI through a package script name.
func TestCIGapsNamesKnip(t *testing.T) {
	t.Parallel()
	got := gaps(t, "      - run: bun run knip\n", "bun run lint")
	qt.Assert(t, qt.HasLen(got, 1))
	qt.Check(t, qt.StringContains(got[0], "no gate runs knip"))
	qt.Check(t, qt.HasLen(gaps(t, "      - run: bun run knip\n", "bun run knip"), 0))
}

// Block scalars and chained commands are read, each tool once at its first line.
func TestCIGapsReadsBlockScalarsAndChains(t *testing.T) {
	t.Parallel()
	workflow := "      - name: checks\n        run: |\n          set -e\n          go mod tidy && git diff --exit-code\n          pytest -q\n          pytest -x\n      - name: after\n        run: go vet ./...\n"
	got := gaps(t, workflow)
	qt.Assert(t, qt.HasLen(got, 3))
	qt.Check(t, qt.StringContains(got[0], "ci.yml:4"))
	qt.Check(t, qt.StringContains(got[1], "ci.yml:5"))
	qt.Check(t, qt.StringContains(got[2], "ci.yml:8"))
}

// A turbo gate's real commands live in the workspace packages' scripts.
func TestCIGapsCreditsTurboThroughPackageScripts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - run: bun run knip\n")
	testutil.Write(t, root, "package.json", `{"scripts":{"lint":"biome check . && knip"}}`)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, []string{"turbo run lint"}), 0))
	qt.Check(t, qt.IsTrue(strings.Contains(strings.Join(CIGaps(t.Context(), root, []string{"bun run lint"}), ""), "knip")))

	// A vendored manifest is not a workspace package.
	testutil.Write(t, root, "package.json", `{"scripts":{}}`)
	testutil.Write(t, root, "vendor/dep/package.json", `{"scripts":{"lint":"knip"}}`)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, []string{"turbo run lint"}), 1))
}

// A make gate is credited with the tools its recipes run, from the Makefile in
// the gate's own directory.
func TestGateCommandTextReadsMakeRecipesInTheGatesDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - run: go test -race ./...\n")
	testutil.Write(t, root, "svc/Makefile", "test:\n\tgo test -race ./...\n")
	text := GateCommandText(root, "svc", []string{"sh", "-c", "make build && make test"}, "")
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, []string{text}), 0))
}

const guardedTest = "jobs:\n  build:\n    steps:\n      - run: dotnet test -c Release\n        if: hashFiles('.template.config/template.json') == '' && hashFiles('tests/*/*.csproj') != ''\n"

// The mortar-lc-boombox shape: dotnet test runs only when tests/*/*.csproj
// exists, and none does.
func TestCIGapsSkipsAStepWhoseHashFilesGuardMatchesNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/build.yml", guardedTest)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, []string{"actionlint"}), 0))

	testutil.Write(t, root, "tests/Foo/Foo.csproj", "<Project/>")
	got := CIGaps(t.Context(), root, []string{"actionlint"})
	qt.Assert(t, qt.HasLen(got, 1))
	qt.Check(t, qt.StringContains(got[0], "no gate runs dotnet test"))
}

// The shared setup actions run their gates inside the action, so the inputs
// are the only place the calling workflow shows them.
func TestCIGapsReadsSharedSetupActionInputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", `jobs:
  go:
    steps:
      - name: go
        uses: Rethunk-Tech/gh-actions/setup-go@v1
        with:
          run-test-race: "true"
          run-lint: true # pinned
          run-gorelease: ${{ github.event_name == 'pull_request' }}
      - uses: Rethunk-Tech/gh-actions/setup-python@v1
        with:
          run-ruff: "false"
          run-audit: "true"
      - uses: Rethunk-Tech/gh-actions/setup-rust@v1
`)
	got := strings.Join(CIGaps(t.Context(), root, []string{"go test ./..."}), "\n")
	for _, want := range []string{"go test -race", "golangci-lint", "gorelease", "govulncheck", "uv audit"} {
		qt.Check(t, qt.StringContains(got, "no gate runs "+want), qt.Commentf("%s", want))
	}
	qt.Check(t, qt.IsFalse(strings.Contains(got, "ruff")))
	qt.Check(t, qt.IsFalse(strings.Contains(got, "cargo")))
	qt.Check(t, qt.IsTrue(ciRunsToolchain(t.Context(), root, "go")))

	// Default-on gates skip a caller with no module, and an opt-out is honoured.
	tools := t.TempDir()
	testutil.Write(t, tools, ".github/workflows/ci.yml", "    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-go@v1\n")
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), tools, nil), 0))
	testutil.Write(t, tools, "go.mod", "module demo\n")
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), tools, []string{"go test"}), 1))
	testutil.Write(t, tools, ".github/workflows/ci.yml", "    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-go@v1\n        with:\n          run-govulncheck: \"false\"\n")
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), tools, []string{"go test"}), 0))
}

func TestCIGapsHashFilesGuardOnALaterKeyAndOtherConditions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	later := "jobs:\n  b:\n    steps:\n      - name: t\n        if: ${{ hashFiles('tests/**/*.csproj') != '' }}\n        run: dotnet test\n"
	testutil.Write(t, root, ".github/workflows/build.yml", later)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, nil), 0))

	other := strings.Replace(later, "hashFiles('tests/**/*.csproj') != ''", "github.event_name == 'push'", 1)
	testutil.Write(t, root, ".github/workflows/build.yml", other)
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, nil), 1))

	// `**` spans zero or many directories, so either file keeps the step.
	for _, file := range []string{"tests/x.csproj", "tests/a/b.csproj"} {
		hit := t.TempDir()
		testutil.Write(t, hit, ".github/workflows/build.yml", later)
		testutil.Write(t, hit, file, "<Project/>")
		qt.Check(t, qt.HasLen(CIGaps(t.Context(), hit, nil), 1), qt.Commentf("%s did not match the guard", file))
	}

	// A negated pattern is not decided, so the step stays.
	negated := t.TempDir()
	testutil.Write(t, negated, ".github/workflows/build.yml",
		strings.Replace(later, "hashFiles('tests/**/*.csproj')", "hashFiles('**/*.csproj', '!tests/**')", 1))
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), negated, nil), 1))
}

// CI checks out only tracked files, so an installed dependency's file must not
// make a hashFiles guard true.
func TestCIGapsHashFilesGuardIgnoresVendoredFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".github/workflows/build.yml", guardedTest)
	testutil.Write(t, root, "node_modules/dep/tests/Foo/Foo.csproj", "<Project/>")
	qt.Check(t, qt.HasLen(CIGaps(t.Context(), root, []string{"actionlint"}), 0))
}

package doctor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

func TestFileReadsCachesWorkflowListings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, ".github/workflows/ci.yml", "")
	reads := &fileReads{}
	first := reads.workflowFiles(dir)
	testutil.Write(t, dir, ".github/workflows/later.yml", "")
	qt.Check(t, qt.HasLen(first, 1))
	qt.Check(t, qt.DeepEquals(reads.workflowFiles(dir), first))
}

func TestDoctorRegexesAreReused(t *testing.T) {
	t.Parallel()
	firstInput, secondInput := InputPattern("run-audit"), InputPattern("run-audit")
	firstWord, secondWord := wholeWord("eslint"), wholeWord("eslint")
	qt.Check(t, qt.IsTrue(firstInput == secondInput))
	qt.Check(t, qt.IsTrue(firstWord == secondWord))
}

// The mypy and black rows read pyproject.toml, so a project with no
// package.json (an empty eslint haystack) is judged on them too.
func TestSupersededToolingFlagsMypyAndBlackWithoutEslint(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "pyproject.toml", "[project]\nname = \"demo\"\n\n[tool.mypy]\nstrict = true\n\n[tool.black]\nline-length = 100\n")
	findings := runDoctor(t, dir)
	var whats []string
	for _, f := range findings {
		if f.Check == "superseded-tooling" {
			whats = append(whats, f.What)
		}
	}
	qt.Check(t, qt.Equals(len(whats), 2), qt.Commentf("findings = %v", checkNames(findings)))
	joined := strings.Join(whats, "|")
	qt.Check(t, qt.StringContains(joined, "mypy"))
	qt.Check(t, qt.StringContains(joined, "black"))
}

// The finding names the workflow that gates changes, not a scheduled audit
// that sorts first.
func TestSetupToolFindingTargetsTheGatingWorkflow(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	steps := "jobs:\n  a:\n    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-go@v1.7\n"
	testutil.Write(t, dir, ".github/workflows/audit.yml", "on:\n  schedule:\n    - cron: '0 0 * * 1'\n"+steps)
	testutil.Write(t, dir, ".github/workflows/ci.yml", "on:\n  pull_request:\n"+steps)
	findings := runDoctor(t, dir)
	f, ok := findingNamed(findings, "ci-govulncheck-off")
	qt.Assert(t, qt.IsTrue(ok), qt.Commentf("findings = %v", checkNames(findings)))
	qt.Check(t, qt.StringContains(f.Where, "ci.yml"))
}

func TestWorkflowJudgementsReadYAMLNotSubstrings(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.IsTrue(corepackFightsBun("jobs:\n    a:\n        steps:\n            - uses: x/setup-bun@v1\n            - run: corepack enable\n    b:\n        steps:\n            - run: pnpm install\n")),
		qt.Commentf("four-space jobs are one job each"))

	refs := actionRefs(detect.ScanUses("      - uses: \"Rethunk-Tech/gh-actions/setup-go@v1\"\n      - uses: Rethunk-Tech/gh-actions/setup-go@v1.2 # thanks @bob\n"))
	qt.Check(t, qt.Equals(len(refs), 2))
	qt.Check(t, qt.Equals(refs[0], actionRef{ref: "v1"}))
	qt.Check(t, qt.Equals(refs[1], actionRef{ref: "v1.2"}))

	body := "      - uses: Rethunk-Tech/gh-actions/setup-go@v1.7\n        with:\n          run-govulncheck: \"false\" # run-govulncheck: true\n"
	qt.Check(t, qt.IsFalse(stepMentionsInput(body, "setup-go", "run-govulncheck")))
	qt.Check(t, qt.IsFalse(stepMentionsInput("      - run: |\n          uses: x/setup-go@v1\n          run-govulncheck: true\n", "setup-go", "run-govulncheck")),
		qt.Commentf("block-scalar text is not a step"))
	qt.Check(t, qt.IsTrue(stepMentionsInput("      - {uses: x/setup-go@v1, with: {run-govulncheck: true}}\n", "setup-go", "run-govulncheck")),
		qt.Commentf("flow-mapping step is read"))
	qt.Check(t, qt.IsTrue(InputEnabled("with: { run-audit: true }", "run-audit")))

	qt.Check(t, qt.IsFalse(wholeWord("black").MatchString(`blacklist = ["a"]`)))
	qt.Check(t, qt.IsTrue(wholeWord("eslint").MatchString(`"eslint-config-next": "1"`)))
	qt.Check(t, qt.Equals(yamlScalar(`working-directory: "a #b"`, "working-directory:"), "a #b"))
	qt.Check(t, qt.Equals(CompareTags("v1.2", "v1.10"), -1))
	qt.Check(t, qt.Equals(CompareTags("v2.0", "bogus"), 0))

	qt.Check(t, qt.IsTrue(runsOnChanges("on: push\njobs: {}\n")))
	qt.Check(t, qt.IsFalse(runsOnChanges("on:\n  schedule:\n    - cron: '0 0 * * 1'\n# pull_request\n")))
	qt.Check(t, qt.IsFalse(gatesPullRequests("\"on\":\n  workflow_dispatch:\njobs: {}\n")))
}

// A workflow that only runs gate leaves the convention `go test -race` in
// charge, so it defines no test command to warn about.
func TestRunGateWorkflowDoesNotDefineATestWithoutRace(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	testutil.Write(t, dir, ".github/workflows/ci.yml", "on: push\njobs:\n  a:\n    steps:\n      - run: gate\n")
	findings := runDoctor(t, dir)
	qt.Check(t, qt.IsFalse(reported(findings, "go-test-no-race")), qt.Commentf("findings = %v", checkNames(findings)))
}

func TestCorepackFightsBunInALaterJob(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.IsTrue(corepackFightsBun("jobs:\n  lint:\n    steps:\n      - run: make lint\n  test:\n    steps:\n      - uses: x/setup-bun@v1\n      - run: corepack enable\n")))
}

func TestFloatingAndStaleActionRefsInOneFileAreBothReported(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"name":"demo"}`)
	testutil.Write(t, dir, ".github/workflows/ci.yml",
		"jobs:\n  a:\n    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-go@main\n      - uses: Rethunk-Tech/gh-actions/setup-bun@v1.2\n")
	findings := runDoctor(t, dir)
	qt.Check(t, qt.IsTrue(reported(findings, "actions-floating-ref")), qt.Commentf("findings = %v", checkNames(findings)))
	qt.Check(t, qt.IsTrue(reported(findings, "actions-stale-ref")), qt.Commentf("findings = %v", checkNames(findings)))
}

// A flow-mapping step and a local composite action are steps CI runs; a run
// script that prints "uses:" is not.
func TestFloatingRefIsReadFromFlowMappingsAndCompositeActions(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"name":"demo"}`)
	testutil.Write(t, dir, ".github/workflows/ci.yml",
		"jobs:\n  a:\n    steps:\n      - {uses: Rethunk-Tech/gh-actions/setup-go@main}\n      - uses: ./.github/actions/setup\n"+
			"      - run: |\n          uses: Rethunk-Tech/gh-actions/setup-bun@master\n")
	testutil.Write(t, dir, ".github/actions/setup/action.yml",
		"runs:\n  using: composite\n  steps:\n    - uses: Rethunk-Tech/gh-actions/setup-bun@v1\n")
	var got []string
	for _, f := range runDoctor(t, dir) {
		if f.Check == "actions-floating-ref" {
			got = append(got, filepath.ToSlash(f.Where)+" "+f.What)
		}
	}
	qt.Check(t, qt.DeepEquals(got, []string{
		".github/workflows/ci.yml shared action pinned to a moving ref (main)",
		".github/actions/setup/action.yml shared action pinned to a moving ref (v1)",
	}))
}

func TestNpxInAnNpmPackageInsideAGitRepoIsNotFlagged(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, ".git/HEAD", "ref: refs/heads/main\n")
	testutil.Write(t, dir, "package-lock.json", "{}")
	testutil.Write(t, dir, "package.json", `{"scripts":{"typecheck":"npx tsc --noEmit"}}`)
	findings := runDoctor(t, dir)
	qt.Check(t, qt.IsFalse(reported(findings, "npx-in-bun-workspace")), qt.Commentf("findings = %v", checkNames(findings)))
}

func TestMissingTypecheckIsReportedForAPackageWithATestGate(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"vitest run"}}`)
	findings := runDoctor(t, dir)
	qt.Check(t, qt.IsTrue(reported(findings, "missing-gate-typecheck")), qt.Commentf("findings = %v", checkNames(findings)))
	qt.Check(t, qt.IsFalse(reported(findings, "missing-gate-test")))
}

func TestNextRaceWithOneSerialGateOrAConfigOnlyBuild(t *testing.T) {
	testutil.IsolatePath(t)
	one := nextProject(t, "[gates.build]\nserial = true\n")
	findings := runDoctor(t, one)
	qt.Check(t, qt.IsTrue(reported(findings, "next-build-typecheck-race")), qt.Commentf("serial build, parallel typecheck: %v", checkNames(findings)))

	cfgBuild := t.TempDir()
	testutil.Write(t, cfgBuild, "package.json", `{"dependencies":{"next":"16.0.0"},"scripts":{"typecheck":"tsc --noEmit"}}`)
	testutil.Write(t, cfgBuild, ".gate.toml", "[gates.build]\nrun = \"next build\"\n")
	findings = runDoctor(t, cfgBuild)
	qt.Check(t, qt.IsTrue(reported(findings, "next-build-typecheck-race")), qt.Commentf("config-only build: %v", checkNames(findings)))
}

func TestDependabotNpmEntryAfterANonNpmEntryAndBlankLines(t *testing.T) {
	testutil.IsolatePath(t)
	dir := t.TempDir()
	testutil.Write(t, dir, "web/bun.lock", "")
	body := "version: 2\nupdates:\n" +
		"  - package-ecosystem: github-actions\n    directory: /\n\n" +
		"  - package-ecosystem: npm\n    directory: /web\n"
	qt.Check(t, qt.DeepEquals(DependabotNpmInBun(dir, body), []int{5}))
	testutil.Write(t, dir, ".github/dependabot.yml", body)
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"bun test"}}`)
	findings := runDoctor(t, dir)
	qt.Check(t, qt.IsTrue(reported(findings, "dependabot-npm-in-bun")), qt.Commentf("findings = %v", checkNames(findings)))
}

package detect

import (
	"path/filepath"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

func keys(steps []Step) []string {
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = s.Key
	}
	return out
}

// Work follows scripts and root turbo tasks through && chains, and stops where
// taking a command apart would change what it means.
func TestWorkFollowsScriptsAndRootTasks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"workspaces":["apps/*"],"scripts":{
		"lint":"biome check .",
		"typecheck":"turbo run typecheck && tsc -p tsconfig.json",
		"ci":"turbo run //#lint typecheck && bun run version && bun run piped",
		"version":"bun scripts/version.ts --check",
		"piped":"tsc | tee out",
		"loop":"bun run loop"
	}}`)
	testutil.Write(t, dir, "turbo.json", `{"tasks":{"//#lint":{},"typecheck":{}}}`)
	testutil.Write(t, dir, "node_modules/.bin/tsc", "")

	for _, c := range []struct {
		command string
		want    []string
	}{
		{"bun run ci", []string{"biome check .", "turbo run typecheck", "bun scripts/version.ts --check", "run piped"}},
		{"/p/node_modules/.bin/turbo run lint", []string{"biome check ."}},
		{"bunx turbo run typecheck --continue", []string{"turbo run typecheck --continue"}},
		{"npm run typecheck", []string{"turbo run typecheck", "tsc -p tsconfig.json"}},
		{"bun run loop", []string{"run loop"}},
		{"cd x && make", []string{"cd x && make"}},
	} {
		qt.Check(t, qt.DeepEquals(keys(Work(dir, c.command)), c.want), qt.Commentf("%s", c.command))
	}

	steps := Work(dir, "bun run typecheck")
	qt.Check(t, qt.Equals(steps[1].Text, filepath.Join(dir, "node_modules", ".bin", "tsc")+" -p tsconfig.json"))
}

func TestWorkExpandsMakeTargetRecipes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "Makefile", "lint:\n\tbiome check .\n\nquiet:\n\t-biome check .\n\nshelled:\n\techo $(shell date) && biome check .\n")
	qt.Check(t, qt.DeepEquals(keys(Work(dir, "make lint")), []string{"biome check ."}))
	for _, target := range []string{"quiet", "shelled", "missing"} {
		qt.Check(t, qt.DeepEquals(keys(Work(dir, "make "+target)), []string{"make " + target}), qt.Commentf("%s", target))
	}
}

// Without workspaces turbo runs the root's own script for every task.
func TestWorkExpandsEveryTaskOfASinglePackage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"vitest run"}}`)
	testutil.Write(t, dir, "turbo.json", `{"tasks":{"test":{}}}`)
	qt.Check(t, qt.DeepEquals(keys(Work(dir, "turbo run test")), []string{"vitest run"}))
}

func TestStepInstrumented(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		key, plain, how string
	}{
		{"vitest run --coverage", "vitest run", "coverage"},
		{"go test -coverpkg=./... -coverprofile coverage.out ./...", "go test ./...", "coverage"},
		{"go test -cover ./...", "go test ./...", "coverage"},
		{"pytest --cov=src", "pytest", "coverage"},
		{"go test -race ./...", "go test ./...", "-race"},
		{"go test -race -coverprofile=c.out ./...", "go test ./...", "coverage and -race"},
		{"go test ./...", "go test ./...", ""},
	} {
		plain, how := Step{Key: c.key}.Instrumented()
		qt.Check(t, qt.Equals(plain, c.plain), qt.Commentf("%s", c.key))
		qt.Check(t, qt.Equals(how, c.how), qt.Commentf("%s", c.key))
	}
}

// A package script is taken apart only at an `&&` outside quotes; a pipeline
// is one command, so what it names is neither followed nor counted as run.
func TestScriptReadersLeaveNonChainScriptsWhole(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{"quoted":"echo \"a && b\"","piped":"tsc | tee out && vitest run"}}`)
	testutil.Write(t, dir, "scripts/gate.sh", "#!/bin/sh\nbun run quoted\nbun run piped\n")

	lines, ok := ScriptLines(dir, Step{Text: "scripts/gate.sh"})
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(lines, [][]string{
		{"bun", "run", "quoted"}, {"echo", "a && b"}, {"bun", "run", "piped"},
	}))

	viaShell, ok := ScriptLines(dir, Step{Text: "CI=1 sh scripts/gate.sh"})
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(viaShell, lines), qt.Commentf("env assignments and the shell are not the script"))

	run := [][]string{{"tsc", "tee", "out"}, {"vitest", "run"}}
	qt.Check(t, qt.IsFalse(Covered(dir, Step{Key: "run piped"}, run)))
}

// A phrase the script quotes is one argument, never a command: an `echo`
// printing the command a project runs does not mean the script runs it, or
// dedupe would drop the real gate as already covered.
func TestQuotedScriptTextIsNotACommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "scripts/verify.sh", "#!/bin/sh\necho \"go test -race ./...\"\necho 'bun run lint'\nmake check\n")

	lines, ok := ScriptLines(dir, Step{Text: "scripts/verify.sh"})
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(lines, [][]string{
		{"echo", "go test -race ./..."}, {"echo", "bun run lint"}, {"make", "check"},
	}))
	for _, key := range []string{"go test ./...", "run lint"} {
		qt.Check(t, qt.IsFalse(Covered(dir, Step{Key: key}, lines)), qt.Commentf("%s", key))
	}
}

// Covered is true when the lines run the step, or every && part of a package
// script whose body cannot itself be a step.
func TestCovered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "package.json", `{"scripts":{
		"ci":"bun run lint && bun run typecheck",
		"lint":"biome check .",
		"typecheck":"tsc -p tsconfig.json",
		"loop":"bun run loop"
	}}`)
	both := [][]string{{"biome", "check", "."}, {"tsc", "-p", "tsconfig.json"}}
	for _, c := range []struct {
		key   string
		lines [][]string
		want  bool
	}{
		{key: "biome check .", lines: both, want: true},
		{key: "run ci", lines: both, want: true},
		{key: "run ci", lines: [][]string{{"biome", "check", "."}}, want: false},
		{key: "run loop", lines: both, want: false},
		{key: "run missing", lines: both, want: false},
	} {
		qt.Check(t, qt.Equals(Covered(dir, Step{Key: c.key}, c.lines), c.want), qt.Commentf("%s", c.key))
	}
}

// A script's named scripts are read once each, and a named file is read only
// when it is a script: text with a shebang or a .sh name.
func TestScriptLinesFollowsNamedScriptsOnceAndOnlyScripts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "scripts/a.sh", "#!/bin/sh\nscripts/b.sh\nscripts/a.sh\nscripts/blob.sh\nscripts/notes.txt\n")
	testutil.Write(t, dir, "scripts/b.sh", "#!/bin/sh\nmake lint # the linters\n")
	testutil.Write(t, dir, "scripts/blob.sh", "#!/bin/sh\nnot\x00text\n")
	testutil.Write(t, dir, "scripts/notes.txt", "make secret\n")

	lines, ok := ScriptLines(dir, Step{Text: "bash scripts/a.sh"})
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(lines, [][]string{
		{"scripts/b.sh"}, {"make", "lint"}, {"scripts/a.sh"}, {"scripts/blob.sh"}, {"scripts/notes.txt"},
	}))
}

package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// Every refusal here is an invocation that would otherwise do something the
// caller did not ask for: a run with nothing selected, a completion script for
// a shell that does not exist, or --failed silently ignored because the gates
// were named another way.
func TestRefusalsNameWhatTheInvocationGotWrong(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		args   []string
		stderr string
	}{
		{"run with no names", []string{"run"}, "run wants at least one gate name"},
		{"failed with named gates", []string{"--failed", "run", "build"}, "`gate run` names gates itself"},
		{"failed with a command", []string{"--failed", "true"}, "a named command is not a last run"},
		{"completion with no shell", []string{"completion"}, "completion requires exactly one shell argument"},
		{"completion with two shells", []string{"completion", "bash", "zsh"}, "completion requires exactly one shell argument"},
		{"completion for an unknown shell", []string{"completion", "tcsh"}, `unknown shell "tcsh"`},
		{"man with an argument", []string{"man", "extra"}, "man takes no arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, stderr, code := runGateTest(t, tc.args...)
			qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("gate %v = %d, stderr = %q", tc.args, code, stderr))
			qt.Check(t, qt.StringContains(stderr, tc.stderr))
		})
	}
}

// --help on the hidden generators is the same answer as everywhere else: the
// usage on stdout, nothing on stderr, and success.
func TestHiddenGeneratorsAnswerHelp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		help string
	}{
		{[]string{"completion", "--help"}, completionHelp},
		{[]string{"man", "-h"}, manHelp},
	} {
		stdout, stderr, code := runGateTest(t, tc.args...)
		qt.Check(t, qt.Equals(code, Success), qt.Commentf("gate %v: stderr = %q", tc.args, stderr))
		qt.Check(t, qt.Equals(stdout, tc.help))
	}
}

// A bad flag value is answered by its one-line error and a pointer, not by the
// whole usage block.
func TestBadFlagValueDoesNotDumpHelp(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--tail", "abc", "true")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "gate --help"))
	qt.Check(t, qt.IsTrue(strings.Count(stderr, "\n") <= 3), qt.Commentf("stderr = %q", stderr))
}

func TestRunHelpAndFlagsAfterRun(t *testing.T) {
	t.Parallel()
	stdout, stderr, code := runGateTest(t, "run", "--help")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "run NAME"))
	short, _, code := runGateTest(t, "run", "-h")
	qt.Check(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(short, stdout))

	_, stderr, code = runGateTest(t, "run", "canon", "--serial")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "flags go before run"))
}

func TestFixBadFlagIsOneLine(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "fix", "--bogus")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "gate: flag provided but not defined: -bogus"))
	qt.Check(t, qt.StringContains(stderr, "gate fix --help"))
	qt.Check(t, qt.IsTrue(strings.Count(stderr, "\n") <= 3), qt.Commentf("stderr = %q", stderr))
}

func TestFlagAfterDoctorOrRecordIsNamed(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"doctor", "record"} {
		_, stderr, code := runGateTest(t, verb, "--serial")
		qt.Check(t, qt.Equals(code, InvalidUsage))
		qt.Check(t, qt.StringContains(stderr, "flags go before the verb: gate --serial "+verb))
		_, stderr, _ = runGateTest(t, verb, "--bogus")
		qt.Check(t, qt.StringContains(stderr, "--bogus is not a flag gate defines"))
	}
}

// Each refusal names the flag the way gate spells it and what was meant, and
// never offers a remedy that is itself refused.
func TestUsageRefusalsNameTheRemedy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--lst"}, "unknown flag --lst; did you mean --list?"},
		{[]string{"--dry-run"}, "--list prints what would run"},
		{[]string{"--timeout", "5"}, `gate: --timeout: wants a duration`},
		{[]string{"--list", "-C", "/tmp"}, "-C goes before every other flag"},
		{[]string{"quick", "--al"}, "did you mean --all?"},
		{[]string{"doctor", "--fix"}, "--fix is not a flag; run `gate fix`"},
		{[]string{"help"}, "help is a flag: gate --help"},
		{[]string{"version"}, "gate -- version"},
		{[]string{""}, "empty command"},
		{[]string{"--isolate", "--no-isolate", "run", "ok"}, "contradict"},
		{[]string{"--stream", "--no-stream", "run", "ok"}, "contradict"},
		{[]string{"--skip", "x", "run", "ok"}, "--skip trims a bare run"},
	} {
		_, stderr, code := runGateTest(t, tc.args...)
		qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("%v: stderr = %q", tc.args, stderr))
		qt.Check(t, qt.StringContains(stderr, tc.want), qt.Commentf("%v", tc.args))
	}
}

func TestRunNameHintAndSkip(t *testing.T) {
	t.Parallel()
	root := dedupeProject(t, `"unit":"vitest run"`, "[gates.alpha]\nrun = \"echo a\"\n[gates.beta]\nrun = \"echo b\"\nneeds = [\"alpha\"]\n")
	_, stderr, code := runGateTest(t, "-C", root, "run", "alpa")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "did you mean alpha?"))
	_, stderr, _ = runGateTest(t, "-C", root, "run", "alpha,beta")
	qt.Check(t, qt.StringContains(stderr, "space-separated"))

	stdout := runPassed(t, root, "--list", "--skip", "beta")
	qt.Check(t, qt.StringContains(stdout, "skipped by --skip: beta"))
	qt.Check(t, qt.StringContains(stdout, "        skipped by --skip\n"), qt.Commentf("the skipped gate has its own row: %q", stdout))
	var listed listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(runPassed(t, root, "--json", "--skip", "beta")), &listed)))
	beta := listedNamed(t, listed.Gates, "beta")
	qt.Check(t, qt.IsTrue(beta.Skipped))
	qt.Check(t, qt.Equals(beta.SkippedBy, "--skip"))
	_, stderr, code = runGateTest(t, "-C", root, "--skip", "nope", "--list")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "no nope gate here"))
	_, stderr, code = runGateTest(t, "-C", root, "--skip", "alpha", "--list")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "beta needs alpha"))
}

// A --skip run judged fewer gates than a bare run, so its record is partial and
// neither `gate record` nor the next bare run treats it as a full pass.
func TestSkipRunWritesAPartialRecordNeverReusedAsFull(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.alpha]\nrun = \"true\"\n[gates.beta]\nrun = \"true\"\n")
	committedRepo(t, root)

	runPassed(t, root, "--skip", "beta")
	var rec record
	recJSON, _, code := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(recJSON), &rec)))
	qt.Check(t, qt.IsTrue(rec.Partial))

	stdout := runPassed(t, root)
	qt.Check(t, qt.Not(qt.StringContains(stdout, "unchanged since")), qt.Commentf("a partial pass answered a bare run: %q", stdout))
}

// A command that exits 77 judged itself skipped, so the record is partial and
// a later bare run must not treat it as a full pass; a real pass still reuses.
func TestCommandSkipExitWritesAPartialRecordNeverReusedAsFull(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.alpha]\nrun = \"exit 77\"\n[gates.beta]\nrun = \"true\"\n")
	committedRepo(t, root)

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: SKIP  alpha  exit 77  (command skip)"))
	var rec record
	recJSON, _, recCode := runGateTest(t, "-C", root, "--json", "record")
	qt.Check(t, qt.Not(qt.Equals(recCode, Success)))
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(recJSON), &rec)))
	qt.Check(t, qt.IsTrue(rec.Partial))
	qt.Check(t, qt.Equals(rec.Gates[0].Status, "skipped"))

	stdout := runPassed(t, root)
	qt.Check(t, qt.Not(qt.StringContains(stdout, "unchanged since")), qt.Commentf("a self-skip pass answered a bare run: %q", stdout))
}

func TestFullPassStillReusesTheRecordedRun(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.alpha]\nrun = \"true\"\n[gates.beta]\nrun = \"true\"\n")
	committedRepo(t, root)

	runPassed(t, root)
	stdout := runPassed(t, root)
	qt.Check(t, qt.StringContains(stdout, "unchanged since"), qt.Commentf("a full pass was not reused: %q", stdout))
}

func TestVersionJSON(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--json", "--version"}, {"--version", "--json"}} {
		stdout, stderr, code := runGateTest(t, args...)
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
		var doc struct {
			Schema   int            `json:"schema"`
			Go       string         `json:"go"`
			Defaults map[string]any `json:"defaults"`
		}
		qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &doc)), qt.Commentf("stdout = %q", stdout))
		qt.Check(t, qt.Equals(doc.Schema, 1))
		qt.Check(t, qt.Not(qt.Equals(doc.Go, "")))
		qt.Check(t, qt.IsTrue(doc.Defaults["timeout"] != nil))
	}
}

func TestIsolateEnvHelpDoesNotPointAtTheGeneralHelp(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "isolate-env", "--help")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "isolate-env takes no arguments"))
	qt.Check(t, qt.IsFalse(strings.Contains(stderr, "gate --help isolate-env")))
}

func TestFailedWithRunPointsAtBareFailed(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "run", "--failed")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "run gate --failed"))
}

func TestIsolateEnvRefusesArgumentsAndRunFlags(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--ndjson", "isolate-env")
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	_, stderr, code = runGateTest(t, "--profile", "isolate-env")
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	for _, arg := range []string{"--help", "--json", "x"} {
		_, stderr, code = runGateTest(t, "isolate-env", arg)
		qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("%s: stderr = %q", arg, stderr))
	}
}

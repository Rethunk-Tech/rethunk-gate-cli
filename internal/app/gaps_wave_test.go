package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/doctor"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestResolveKnownGoodReadsTodaysCacheIntoDoctor(t *testing.T) {
	state := t.TempDir()
	setenv(t, "XDG_STATE_HOME", state)
	sha := strings.Repeat("a", 40)
	today := time.Now().UTC().Format(time.DateOnly)
	testutil.Write(t, state, "gate/actions-known-good/"+today+".json", `{"tag":"v9.9","sha":"`+sha+`"}`)

	origLive := resolveKnownGoodLive
	origTag, origSHA := doctor.KnownGood()
	t.Cleanup(func() {
		resolveKnownGoodLive = origLive
		doctor.SetKnownGood(origTag, origSHA)
	})
	resolveKnownGoodLive = true
	doctor.SetKnownGood("", "")

	resolveKnownGood(testCtx(t), t.TempDir())
	tag, got := doctor.KnownGood()
	qt.Check(t, qt.Equals(tag, "v9.9"))
	qt.Check(t, qt.Equals(got, sha))
}

func TestDefaultRunNamesUnreachedTestsAndSkippedFuzz(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n\ntests:\n\tfalse\n")
	stdout, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "not run, no gate reaches them: tests"))

	prev := inPrePushHook
	t.Cleanup(func() { inPrePushHook = prev })
	inPrePushHook = func() bool { return false }
	setenv(t, "CI", "")
	setenv(t, "GITHUB_ACTIONS", "")
	setenv(t, "GATE_FUZZ", "")
	fuzz := fuzzRepo(t, fuzzModule)
	stdout, _, _ = runGateTest(t, "-C", fuzz)
	qt.Check(t, qt.StringContains(stdout, "fuzz gate skipped; `gate --fuzz` runs it"))
}

func TestVersionReportsTheUserConfigsWaits(t *testing.T) {
	cfg := t.TempDir()
	testutil.Write(t, cfg, "gate/config.toml", "[lock]\nscope = \"worktree\"\n")
	setenv(t, "XDG_CONFIG_HOME", cfg)
	stdout, _, code := runGateTest(t, "--version")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "lock worktree"))
}

func TestIsolateEnvFailsWithoutHomeAndOnAWriteError(t *testing.T) {
	var stderr bytes.Buffer
	qt.Check(t, qt.Equals(runIsolateEnv(env.Env{}, &bytes.Buffer{}, &stderr), Fatal))
	qt.Check(t, qt.StringContains(stderr.String(), "gate: $HOME is not defined"))

	stderr.Reset()
	qt.Check(t, qt.Equals(runIsolateEnv(env.Env{"HOME=/home/u"}, failWriter{}, &stderr), Fatal))
	qt.Check(t, qt.StringContains(stderr.String(), "gate: broken pipe"))
}

func TestFuzzRotationErrorFailsTheRun(t *testing.T) {
	root := fuzzRepo(t, fuzzModule)
	setenv(t, "GATE_FUZZ", "1")
	setenv(t, "GATE_FUZZ_BUDGET", "soon")
	_, stderr, code := runGateTest(t, "-C", root, "run", "fuzz")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	qt.Check(t, qt.StringContains(stderr, "GATE_FUZZ_BUDGET"), qt.Commentf("stderr = %q", stderr))
}

func TestIsolatedHomeCreateFailureIsFatalAndRunsNothing(t *testing.T) {
	root := t.TempDir()
	notDir := filepath.Join(root, "file")
	testutil.Write(t, root, "file", "x")
	setenv(t, "XDG_CACHE_HOME", notDir)
	setenv(t, "GATE_TMPDIR", notDir)
	marker := filepath.Join(t.TempDir(), "ran")
	_, stderr, code := runGateTest(t, "-C", root, "--isolate", "--log", tempLog(t), "touch", marker)
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	qt.Check(t, qt.StringContains(stderr, "cannot create an isolated HOME"))
	_, err := os.Stat(marker)
	qt.Check(t, qt.IsTrue(os.IsNotExist(err)))
}

func TestInsertAfterFallsBackToSecondOrAppends(t *testing.T) {
	markers := []string{"check", "format", "ci"}
	qt.Check(t, qt.DeepEquals(insertAfter([]string{"biome", "."}, markers, "--write"), []string{"biome", "--write", "."}))
	qt.Check(t, qt.DeepEquals(insertAfter(nil, markers, "--write"), []string{"--write"}))
}

package app

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

const fuzzModule = `package demo

import "testing"

func FuzzOK(f *testing.F) {
	f.Add("a")
	f.Fuzz(func(t *testing.T, s string) {})
}
`

const fuzzCrasher = `package demo

import "testing"

func FuzzBad(f *testing.F) {
	f.Add("a")
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 3 {
			panic("planted")
		}
	})
}
`

func fuzzRepo(t *testing.T, tests ...string) string {
	t.Helper()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	setenv(t, "GATE_FUZZTIME", "500ms")
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n\ngo 1.22\n")
	testutil.Write(t, root, "demo.go", "package demo\n")
	for i, body := range tests {
		testutil.Write(t, root, "pkg"+string(rune('a'+i))+"/x_test.go", body)
	}
	committedRepo(t, root)
	return root
}

func TestFuzzGateFailsOnACrasherNamesItsFileAndRecordsCleanTargets(t *testing.T) {
	t.Parallel()
	root := fuzzRepo(t, fuzzModule, fuzzCrasher)
	setenv(t, "CI", "")
	setenv(t, "GITHUB_ACTIONS", "")
	_, stderr, code := runGateTest(t, "-C", root, "run", "fuzz")
	qt.Check(t, qt.Not(qt.Equals(code, Success)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "testdata/fuzz/FuzzBad/"))

	path, err := stored.Path(testEnv(t), stored.Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	state, err := os.ReadFile(strings.TrimSuffix(path, ".json") + ".fuzz.tsv")
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.StringContains(string(state), ":FuzzOK\t"), qt.Commentf("clean target not recorded: %q", state))
	qt.Check(t, qt.Not(qt.StringContains(string(state), "FuzzBad")))
}

func TestFuzzGateIsOptInLocallyAndOnInAHookOrCI(t *testing.T) {
	root := fuzzRepo(t, fuzzModule)
	setenv(t, "CI", "")
	setenv(t, "GITHUB_ACTIONS", "")
	setenv(t, "GATE_FUZZ", "")
	prev := inPrePushHook
	t.Cleanup(func() { inPrePushHook = prev })
	inPrePushHook = func() bool { return false }

	listed := func(args ...string) string {
		stdout, stderr, code := runGateTest(t, append([]string{"-C", root, "--list"}, args...)...)
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
		return stdout
	}
	qt.Check(t, qt.StringContains(listed(), "fuzz, skipped by default"))
	qt.Check(t, qt.Not(qt.StringContains(listed("--fuzz"), "skipped by default")))
	setenv(t, "GATE_FUZZ", "1")
	qt.Check(t, qt.Not(qt.StringContains(listed(), "skipped by default")))
	setenv(t, "GATE_FUZZ", "")
	inPrePushHook = func() bool { return true }
	qt.Check(t, qt.Not(qt.StringContains(listed(), "skipped by default")))
	inPrePushHook = func() bool { return false }
	setenv(t, "CI", "true")
	qt.Check(t, qt.Not(qt.StringContains(listed(), "skipped by default")))
}

func TestFingerprintIgnoresTheFuzzRotationTimeout(t *testing.T) {
	full := []string{"sh", "-c", "x", "sh", "./a:FuzzA", "./b:FuzzB"}
	gate := func(d time.Duration) options {
		return options{gates: []gateSpec{{
			role: "fuzz", argv: full[:5], fingerprintArgv: full,
			timeout: d, hasTimeout: true,
		}}}
	}
	ctx := testCtx(t)
	qt.Check(t, qt.Equals(gatesFingerprint(ctx, gate(time.Minute)), gatesFingerprint(ctx, gate(2*time.Minute))))
}

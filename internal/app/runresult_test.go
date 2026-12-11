package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// runWithResult runs gate with --result and decodes the file it wrote.
func runWithResult(t *testing.T, root string, args ...string) (runResult, Code) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "result.json")
	_, _, code := runGateTest(t, append([]string{"-C", root, "--result", path}, args...)...)
	data, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err), qt.Commentf("no result file written"))
	var got runResult
	qt.Assert(t, qt.IsNil(json.Unmarshal(data, &got)), qt.Commentf("file = %q", data))
	qt.Check(t, qt.Equals(got.Code, int(code)))
	qt.Check(t, qt.Equals(got.Schema, runResultSchema))
	qt.Check(t, qt.IsNotNil(got.Gates))
	return got, code
}

func TestResultFileOnUsageError(t *testing.T) {
	t.Parallel()
	got, code := runWithResult(t, t.TempDir(), "--nope")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(got.Error, "nope"))
	qt.Check(t, qt.HasLen(got.Gates, 0))
}

func TestResultFileOnFailedAndPassingRuns(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@true\n")
	testutil.Write(t, root, ".gate.toml", "[gates.good]\nrun = \"true\"\n\n[gates.bad]\nrun = \"exit 3\"\n")
	committedRepo(t, root)
	head := testutil.Git(t, root, "rev-parse", "HEAD")

	got, code := runWithResult(t, root, "--force")
	qt.Assert(t, qt.Equals(code, Code(3)))
	qt.Check(t, qt.Equals(got.Root, stored.Canonical(root)))
	qt.Check(t, qt.Equals(got.Head, head))
	qt.Check(t, qt.Not(qt.Equals(got.Tree, "")))
	qt.Check(t, qt.Equals(got.Error, ""))
	status := map[string]runResultGate{}
	for _, g := range got.Gates {
		status[g.Name] = g
	}
	qt.Check(t, qt.Equals(status["good"].Status, "passed"))
	qt.Check(t, qt.Equals(status["bad"].Status, "failed"))
	qt.Check(t, qt.Equals(*status["bad"].Code, 3))
	qt.Check(t, qt.Not(qt.Equals(status["bad"].Log, "")))

	passing, code := runWithResult(t, root, "--force", "run", "good")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Assert(t, qt.HasLen(passing.Gates, 1))
	qt.Check(t, qt.Equals(passing.Gates[0].Status, "passed"))
}

func TestResultFileOnAReusedPass(t *testing.T) {
	t.Parallel()
	root, marker := unchangedSkipRepo(t)
	head := testutil.Git(t, root, "rev-parse", "HEAD")
	_, code := runWithResult(t, root)
	qt.Assert(t, qt.Equals(code, Success))

	got, code := runWithResult(t, root)
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 1), qt.Commentf("the pass ran again"))
	qt.Check(t, qt.Equals(got.Head, head))
	qt.Assert(t, qt.Not(qt.HasLen(got.Gates, 0)))
	for _, g := range got.Gates {
		qt.Check(t, qt.Equals(g.Status, "reused"))
	}
}

// A run that stops before any gate says why in the file, with the code the
// run exited with.
func TestResultFileOnRefusalAndInstallFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup func(t *testing.T) string
		code  Code
		error string
	}{
		"trust refusal": {
			setup: func(t *testing.T) string { return foreignCloneIsolated(t, "https://github.com/someone/else.git") },
			code:  InvalidUsage,
			error: "--trust",
		},
		"install failure": {
			setup: func(t *testing.T) string {
				fakeBun(t, 7)
				root := t.TempDir()
				testutil.Write(t, root, "bun.lock", "")
				testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
				return root
			},
			code:  Code(7),
			error: "FAIL install: bun install --frozen-lockfile (exit 7)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, code := runWithResult(t, tc.setup(t))
			qt.Check(t, qt.Equals(code, tc.code))
			qt.Check(t, qt.StringContains(got.Error, tc.error))
			qt.Check(t, qt.HasLen(got.Gates, 0))
		})
	}
}

// The memory-cap re-exec replaces the process: the parent writes nothing, the
// re-exec'd child writes the file once. The stub returns instead of
// replacing, so the same process plays the child.
func TestResultFileIsWrittenByTheReExecdChildOnly(t *testing.T) {
	bin := t.TempDir()
	testutil.WriteScript(t, bin, "systemd-run", "#!/bin/sh\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stubUnit(t, false)
	origWrap, origAvail, origCapped, origExec := applyMemoryWrap, systemdAvailable, cgroupLimit, execReplace
	t.Cleanup(func() {
		applyMemoryWrap, systemdAvailable, cgroupLimit, execReplace = origWrap, origAvail, origCapped, origExec
	})
	applyMemoryWrap, systemdAvailable, cgroupLimit = true, func(env.Env) bool { return true }, func() (uint64, bool) { return 0, false }
	path := filepath.Join(t.TempDir(), "result.json")
	execs, existedAtExec := 0, true
	execReplace = func(string, []string, []string) error {
		execs++
		_, err := os.Stat(path)
		existedAtExec = err == nil
		return nil
	}
	_, _, code := runGateTest(t, "-C", t.TempDir(), "--result", path, "--log", tempLog(t), "true")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(execs, 1))
	qt.Check(t, qt.IsFalse(existedAtExec), qt.Commentf("the parent wrote the file before the exec"))
	data, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err))
	var got runResult
	qt.Check(t, qt.IsNil(json.Unmarshal(data, &got)))
	qt.Check(t, qt.Equals(got.Code, 0))
}

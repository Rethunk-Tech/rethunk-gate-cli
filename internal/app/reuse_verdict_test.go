package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// recordView runs `gate --json record` for dir and decodes the reuse verdict
// with the freshness verdict beside it.
func recordView(t *testing.T, dir string, roles ...string) (fresh, reusable bool, reason string) {
	t.Helper()
	return recordViewFlags(t, dir, nil, roles...)
}

// recordViewFlags is recordView with run flags ahead of the verb.
func recordViewFlags(t *testing.T, dir string, flags []string, roles ...string) (fresh, reusable bool, reason string) {
	t.Helper()
	args := append(append([]string{"-C", dir}, flags...), "--json", "record")
	stdout, stderr, _ := runGateTest(t, append(args, roles...)...)
	var got struct {
		Fresh  bool    `json:"fresh"`
		Reason *string `json:"reason"`
		Reuse  struct {
			Reusable bool    `json:"reusable"`
			Reason   *string `json:"reason"`
		} `json:"reuse"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q, stderr = %q", stdout, stderr))
	if got.Reuse.Reason != nil {
		reason = *got.Reuse.Reason
	}
	qt.Check(t, qt.Equals(got.Reuse.Reusable, reason == ""), qt.Commentf("reusable and reason disagree: %q", stdout))
	return got.Fresh, got.Reuse.Reusable, reason
}

// namedRepo is a repository with a configured gate beside the Makefile's, so
// a named pass over one gate is genuinely a subset of the bare run.
func namedRepo(t *testing.T) string {
	t.Helper()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.g0]\nrun = \"true\"\n\n[gates.g1]\nrun = \"true\"\n")
	committedRepo(t, root)
	return root
}

// A fresh full pass is reusable, and the reason is absent rather than empty.
func TestRecordReuseSaysYesForAFreshFullPass(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	runPassed(t, root)

	fresh, reusable, reason := recordView(t, root)
	qt.Check(t, qt.IsTrue(fresh))
	qt.Check(t, qt.IsTrue(reusable))
	qt.Check(t, qt.Equals(reason, ""))
}

// The fingerprint hashes --timeout, so the verdict is for the run the flags
// describe: a pass under --timeout 0 answers a --timeout 0 query only.
func TestRecordReuseHonoursRunFlags(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	_, stderr, code := runGateTest(t, "-C", root, "--timeout", "0", "--force")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	_, reusable, _ := recordViewFlags(t, root, []string{"--timeout", "0"})
	qt.Check(t, qt.IsTrue(reusable))
	_, reusable, reason := recordView(t, root)
	qt.Check(t, qt.IsFalse(reusable))
	qt.Check(t, qt.Equals(reason, "fingerprint"))
}

// Reuse is decided by the same fingerprint the skip uses, so editing the tree
// makes both answers no -- and the reason names the check that refused.
func TestRecordReuseSaysNoAfterTheTreeChanges(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	runPassed(t, root)
	testutil.Write(t, root, "new.txt", "x")

	fresh, reusable, reason := recordView(t, root)
	qt.Check(t, qt.IsFalse(fresh))
	qt.Check(t, qt.IsFalse(reusable))
	qt.Check(t, qt.Equals(reason, "stale"))
}

// A build-affecting variable is part of the fingerprint, so the same tree under
// a different GOFLAGS is not the pass on record.
func TestRecordReuseSaysNoWhenTheFingerprintDiffers(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	runPassed(t, root)
	setenv(t, "GOFLAGS", "-tags=other")

	fresh, reusable, reason := recordView(t, root)
	qt.Check(t, qt.IsTrue(fresh), qt.Commentf("the tree did not change"))
	qt.Check(t, qt.IsFalse(reusable))
	qt.Check(t, qt.Equals(reason, "fingerprint"))
}

// A named subset is answered against the pass that named exactly it, which is
// what `gate run g0` stored.
func TestRecordReuseAnswersForANamedSubset(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	runPassed(t, root, "run", "g0")

	_, reusable, reason := recordView(t, root, "g0")
	qt.Check(t, qt.IsTrue(reusable), qt.Commentf("reason = %q", reason))
	// The bare set is two gates, and this record holds one: not its pass.
	_, reusable, reason = recordView(t, root)
	qt.Check(t, qt.IsFalse(reusable))
	qt.Check(t, qt.Equals(reason, "gates"))
}

// A gate the record never ran is not covered by it.
func TestRecordReuseRefusesAGateTheRecordDoesNotHold(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	runPassed(t, root, "run", "g0")

	_, reusable, reason := recordView(t, root, "g1")
	qt.Check(t, qt.IsFalse(reusable))
	qt.Check(t, qt.Equals(reason, "gates"))
}

// A named set takes the checks a bare run's skip takes, each with its own reason.
func TestRecordReuseRefusesANamedSet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		after  func(t *testing.T, root string)
		reason string
	}{
		{"failed run", func(t *testing.T, root string) { mutateRecord(t, root, func(r *record) { r.Exit = 1 }) }, "failed"},
		{"failed gate", func(t *testing.T, root string) { mutateRecord(t, root, func(r *record) { r.Gates[0].Status = "fail" }) }, "failed"},
		{"edited tree", func(t *testing.T, root string) { testutil.Write(t, root, "new.txt", "x") }, "stale"},
		{"other GOFLAGS", func(t *testing.T, _ string) { setenv(t, "GOFLAGS", "-tags=other") }, "fingerprint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := namedRepo(t)
			runPassed(t, root, "run", "g0")
			tc.after(t, root)

			_, reusable, reason := recordView(t, root, "g0")
			qt.Check(t, qt.IsFalse(reusable))
			qt.Check(t, qt.Equals(reason, tc.reason))
		})
	}
}

// Committing the gated tree leaves its pass this tree's, for a named set as
// for the bare one.
func TestRecordReuseCarriesANamedSetToACommit(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\ttrue\n\ntest:\n\ttest -d .\n")
	committedRepo(t, root)
	testutil.Write(t, root, "new.txt", "x")
	runPassed(t, root)
	commitAll(t, root, "second")

	fresh, reusable, reason := recordView(t, root, "build")
	qt.Check(t, qt.IsTrue(fresh))
	qt.Check(t, qt.IsTrue(reusable), qt.Commentf("reason = %q", reason))
}

// With no record at all the answer is no, and the file is still not invented.
func TestRecordReuseSaysNoWithNoRecord(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)

	_, reusable, reason := recordView(t, root)
	qt.Check(t, qt.IsFalse(reusable))
	qt.Check(t, qt.Equals(reason, "missing"))
}

// The verdict is read-only: asking twice writes nothing and does not run.
func TestRecordReuseNeverRunsOrWrites(t *testing.T) {
	t.Parallel()
	root := namedRepo(t)
	runPassed(t, root)
	path, err := stored.Path(testEnv(t), stored.Canonical(root))
	qt.Assert(t, qt.IsNil(err))
	before, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err))

	recordView(t, root)
	after, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(after), string(before)))
}

// A caller that installed once can say so for every later pass of the same
// session: the second run skips the sync the first ran, once.
func TestNoInstallEnvSkipsTheInstall(t *testing.T) {
	t.Parallel()
	calls := fakeBun(t, 0)
	root := t.TempDir()
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.vuln]\nrun = \"true\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: install: bun install --frozen-lockfile"))

	setenv(t, "GATE_NO_INSTALL", "1")
	_, stderr, code = runGateTest(t, "-C", root, "--force")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: installs skipped (GATE_NO_INSTALL)"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "gate: install: ")))

	data, err := os.ReadFile(filepath.Clean(calls))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(data), root+": install --frozen-lockfile\n"), qt.Commentf("installs ran: %q", data))
}

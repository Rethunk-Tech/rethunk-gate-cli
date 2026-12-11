package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// A gate configured ci = false runs locally and by name, and a bare run in CI
// leaves it out and says so rather than reporting a pass for it.
func TestLocalOnlyGateIsSkippedInCIWithAReason(t *testing.T) {
	t.Parallel()
	const cfg = "[gates.always]\nrun = \"true\"\n\n[gates.local]\nrun = \"touch local-ran\"\nci = false\n"

	for _, tc := range []struct {
		name, ci string
		args     []string
		ran      bool
	}{
		{"local", "", nil, true},
		{"ci", "true", nil, false},
		{"ci by name", "true", []string{"run", "local"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.Write(t, root, ".gate.toml", cfg)
			setenv(t, "CI", tc.ci)
			setenv(t, "GITHUB_ACTIONS", "")

			stdout, stderr, code := runGateTest(t, append([]string{"-C", root, "--no-stream"}, tc.args...)...)
			qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
			qt.Check(t, qt.Equals(exists(filepath.Join(root, "local-ran")), tc.ran))
			skipped := tc.ci != "" && !tc.ran
			qt.Check(t, qt.Equals(strings.Contains(stdout, "gate: 1 gate(s) skipped in CI (ci = false in .gate.toml)"), skipped), qt.Commentf("stdout = %q", stdout))
		})
	}

	root := t.TempDir()
	testutil.Write(t, root, ".gate.toml", cfg)
	setenv(t, "CI", "true")
	stdout, _, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "; 1 skipped in CI (ci = false)"))
	qt.Check(t, qt.StringContains(stdout, "ci = false, skipped in CI"))

	testutil.Write(t, root, ".gate.toml", "[detect]\nexclude = [\"canon\"]\n\n[gates.local]\nrun = \"true\"\nci = false\n")
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "is ci = false, which a run in CI skips"))

	testutil.Write(t, root, ".gate.toml", "[detect]\nexclude = [\"canon\"]\n\n[gates.local]\nrun = \"true\"\nci = false\n\n[gates.\"test:e2e\"]\nrun = \"echo e2e\"\ne2e = true\n")
	_, stderr, code = runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "e2e, fuzz or ci = false"))
}

// An unmet `requires` skips the gate without running it or failing the run,
// and the record cannot stand in for a full pass; a met one changes nothing.
func TestRequiresProbeDecidesWhetherTheGateRuns(t *testing.T) {
	t.Parallel()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		probe string
		runs  bool
	}{{"echo probe-noise; exit 3", false}, {`test "$WANT" = yes`, true}} {
		root := t.TempDir()
		testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
		testutil.Write(t, root, ".gate.toml", "[gates.g0]\nrun = \"touch ran\"\nrequires = '"+tc.probe+"'\nserial = true\n[gates.g0.env]\nWANT = \"yes\"\n[gates.g1]\nrun = \"touch after\"\nserial = true\n")
		committedRepo(t, root)
		stdout, stderr, code := runGateTest(t, "-C", root)
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
		qt.Check(t, qt.Equals(exists(filepath.Join(root, "ran")), tc.runs))
		qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "after"))))
		qt.Check(t, qt.IsFalse(strings.Contains(stdout+stderr, "probe-noise\n")))
		rec, err := loadRecord(testEnv(t), root)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.Equals(rec.Partial, !tc.runs))
		if !tc.runs {
			qt.Check(t, qt.StringContains(stderr, "(not run: requires `echo probe-noise; exit 3` exited 3)"))
			qt.Check(t, qt.Equals(rec.Gates[0].Status, "skipped"))
			qt.Check(t, qt.Equals(rec.Gates[0].Log, ""))
		}
	}
}

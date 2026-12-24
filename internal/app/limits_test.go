package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// limitsJSON runs `gate --json limits` in dir and decodes the report.
func limitsJSON(t *testing.T, dir string) limitsReport {
	t.Helper()
	stdout := runPassed(t, dir, "--json", "limits")
	var got limitsReport
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	return got
}

// limitsFixture is a project whose .gate.toml sets a memory cap, with the
// cgroup and systemd probes held still: the report is decided from them, so a
// test that let the machine answer would pass or fail by where it ran.
func limitsFixture(t *testing.T, projectLimits string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	if projectLimits != "" {
		testutil.Write(t, root, ".gate.toml", projectLimits)
	}
	committedRepo(t, root)
	return root
}

// holdProbes replaces the cgroup and systemd answers for one test.
func holdProbes(t *testing.T, capped bool, limit uint64, cpu, pids string, available bool) {
	t.Helper()
	probeChange(t, func(p *memProbes) {
		p.wrap = true
		p.systemd = func(env.Env) bool { return available }
		p.limit = func() (uint64, bool) { return limit, capped }
		p.quota = func() (string, string) { return cpu, pids }
		p.unit = func() bool { return false }
	})
}

// A project's own .gate.toml names the cap, and a scope is safe to create, so
// the run is capped at exactly that.
func TestLimitsReportsAProjectCapUnderACreatableScope(t *testing.T) {
	t.Parallel()
	holdProbes(t, false, 0, "", "", true)
	root := limitsFixture(t, "[limits]\nmemory = \"8G\"\n")

	got := limitsJSON(t, root)
	qt.Check(t, qt.Equals(got.Root, root))
	qt.Check(t, qt.Equals(got.MemoryMax, "8G"))
	qt.Check(t, qt.Equals(got.Scope, "create"))
	qt.Check(t, qt.StringContains(got.Reason, "8G"))
}

// The user-level file is the layer under the project's: it applies where the
// project says nothing, and the project still wins where it does.
func TestLimitsLayersUserConfigUnderTheProjectsOwn(t *testing.T) {
	t.Parallel()
	holdProbes(t, false, 0, "", "", true)
	home := t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", home)
	testutil.Write(t, home, "gate/config.toml", "[limits]\nmemory = \"12G\"\n")

	inherited := limitsJSON(t, limitsFixture(t, ""))
	qt.Check(t, qt.Equals(inherited.MemoryMax, "12G"), qt.Commentf("user config was not inherited"))

	overridden := limitsJSON(t, limitsFixture(t, "[limits]\nmemory = \"6G\"\n"))
	qt.Check(t, qt.Equals(overridden.MemoryMax, "6G"), qt.Commentf("project config did not win"))
}

// A nested project's own configuration is the one its checkout sits under: the
// configuration is read from the detected root, not from the outer project.
func TestLimitsResolvesANestedProjectsRootConfig(t *testing.T) {
	t.Parallel()
	holdProbes(t, false, 0, "", "", true)
	root := limitsFixture(t, "[limits]\nmemory = \"5G\"\n")
	sub := filepath.Join(root, "packages", "a")
	testutil.Write(t, sub, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, sub, ".gate.toml", "[limits]\nmemory = \"9G\"\n")

	got := limitsJSON(t, sub)
	qt.Check(t, qt.Equals(got.Root, sub))
	qt.Check(t, qt.Equals(got.MemoryMax, "9G"))

	outer := limitsJSON(t, root)
	qt.Check(t, qt.Equals(outer.Root, root))
	qt.Check(t, qt.Equals(outer.MemoryMax, "5G"))
}

// An enclosing cap below the configured one is the cap in force, and gate does
// not open a sibling scope to escape it unless it is a smaller request.
func TestLimitsReportsAnEnclosingCapLowerThanTheConfiguredOne(t *testing.T) {
	t.Parallel()
	holdProbes(t, true, 2<<30, "150%", "512", true)
	root := limitsFixture(t, "[limits]\nmemory = \"8G\"\n")

	got := limitsJSON(t, root)
	qt.Check(t, qt.Equals(got.MemoryMax, "2G"))
	qt.Check(t, qt.Equals(got.Scope, "inherit"))
	qt.Check(t, qt.Equals(got.CPUQuota, "150%"))
	qt.Check(t, qt.Equals(got.TasksMax, "512"))
	qt.Check(t, qt.StringContains(got.Reason, "2G"))
}

// --mem beats the config files, and an unrequested default inside another
// gate's scope says it adds no scope rather than that the cap is "lower".
func TestLimitsHonoursMemAndNamesTheDefaultReason(t *testing.T) {
	holdProbes(t, true, 40<<30, "", "", true)
	self := filepath.Join(t.TempDir(), "cgroup")
	qt.Assert(t, qt.IsNil(os.WriteFile(self, []byte("0::/gate-1-0badcafe.scope\n"), 0o600)))
	probeChange(t, func(p *memProbes) { p.selfPath = self })
	root := limitsFixture(t, "")

	def := limitsJSON(t, root)
	qt.Check(t, qt.Equals(def.Scope, "inherit"))
	qt.Check(t, qt.StringContains(def.Reason, "adds no scope"))

	var got limitsReport
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(runPassed(t, root, "--mem", "2G", "--json", "limits")), &got)))
	qt.Check(t, qt.Equals(got.Scope, "create"))
	qt.Check(t, qt.Equals(got.MemoryMax, "2G"))
}

// With no user systemd the cap cannot be applied; the report says so rather
// than naming a cap no scope will hold.
func TestLimitsSaysNoScopeWhenSystemdIsUnavailable(t *testing.T) {
	t.Parallel()
	holdProbes(t, false, 0, "", "", false)
	root := limitsFixture(t, "[limits]\nmemory = \"8G\"\n")

	got := limitsJSON(t, root)
	qt.Check(t, qt.Equals(got.Scope, "none"))
	qt.Check(t, qt.Equals(got.MemoryMax, "0"))
	qt.Check(t, qt.StringContains(got.Reason, "systemd-run --user is unavailable"))
}

// state_dir is the directory a run would read its records from, so a caller
// scheduling several checkouts can find the one this checkout writes.
func TestLimitsReportsTheStateDirGATE_STATE_DIRNames(t *testing.T) {
	t.Parallel()
	holdProbes(t, false, 0, "", "", true)
	state := t.TempDir()
	setenv(t, "GATE_STATE_DIR", state)

	got := limitsJSON(t, limitsFixture(t, ""))
	qt.Check(t, qt.Equals(got.StateDir, state))
}

// The text form carries the same facts, one per line, so a person reading it
// and a program parsing --json cannot see different answers.
func TestLimitsTextMatchesTheJSON(t *testing.T) {
	t.Parallel()
	holdProbes(t, true, 4<<30, "200%", "1024", true)
	root := limitsFixture(t, "")

	stdout := runPassed(t, root, "limits")
	got := limitsJSON(t, root)
	for _, want := range []string{
		"memory   " + got.MemoryMax,
		"scope    " + got.Scope,
		"cpu      " + got.CPUQuota,
		"tasks    " + got.TasksMax,
		"state    " + got.StateDir,
	} {
		qt.Check(t, qt.StringContains(stdout, want), qt.Commentf("stdout = %q", stdout))
	}
}

func TestLimitsHelpAndRefusals(t *testing.T) {
	t.Parallel()
	stdout, _, code := runGateTest(t, "limits", "--help")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(stdout, limitsHelp))
	_, stderr, code := runGateTest(t, "limits", "--serial")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "flags go before the verb: gate --serial limits"))
	_, stderr, code = runGateTest(t, "--ndjson", "limits")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "--json limits"))
}

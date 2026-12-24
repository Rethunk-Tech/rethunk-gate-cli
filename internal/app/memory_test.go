package app

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

func TestMemoryArgvDefaultTomlFlagZeroUnavailable(t *testing.T) {
	t.Parallel()
	cmd := []string{"make", "test"}
	prefix := []string{
		"systemd-run", "--user", "--scope", "-q", "--collect",
		"-p", "MemoryMax=24G", "-p", "MemorySwapMax=0", "-p", "OOMPolicy=continue", "-p", "CPUWeight=20", "--expand-environment=no", "--",
	}

	qt.Check(t, qt.DeepEquals(memoryArgv(defaultMemory, true, true, cmd), append(prefix, cmd...)))

	tomlPrefix := []string{
		"systemd-run", "--user", "--scope", "-q", "--collect",
		"-p", "MemoryMax=16G", "-p", "MemorySwapMax=0", "-p", "OOMPolicy=continue", "-p", "CPUWeight=20", "--expand-environment=no", "--",
	}
	qt.Check(t, qt.DeepEquals(memoryArgv("16G", true, true, cmd), append(tomlPrefix, cmd...)))

	flagPrefix := []string{
		"systemd-run", "--user", "--scope", "-q", "--collect",
		"-p", "MemoryMax=8G", "-p", "MemorySwapMax=0", "-p", "OOMPolicy=continue", "-p", "CPUWeight=20", "--expand-environment=no", "--",
	}
	qt.Check(t, qt.DeepEquals(memoryArgv("8G", true, true, cmd), append(flagPrefix, cmd...)))

	qt.Check(t, qt.DeepEquals(memoryArgv("0", true, true, cmd), cmd))
	qt.Check(t, qt.DeepEquals(memoryArgv(defaultMemory, false, true, cmd), cmd))
	qt.Check(t, qt.DeepEquals(memoryArgv("0", false, true, cmd), cmd))

	dollars := []string{"sh", "-c", "echo $$"}
	qt.Check(t, qt.DeepEquals(memoryArgv("24G", true, true, dollars), append(prefix, dollars...)))
}

// Before systemd 254 a scope's argv is not expanded and the flag does not
// exist, so argv goes through as it is.
func TestMemoryArgvOnSystemdWithoutExpandFlag(t *testing.T) {
	t.Parallel()
	got := memoryArgv("24G", true, false, []string{"sh", "-c", "echo $$"})
	qt.Check(t, qt.DeepEquals(got, []string{
		"systemd-run", "--user", "--scope", "-q", "--collect",
		"-p", "MemoryMax=24G", "-p", "MemorySwapMax=0", "-p", "OOMPolicy=continue", "-p", "CPUWeight=20",
		"--", "sh", "-c", "echo $$",
	}))
}

func TestMemoryKillLabel(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(memoryKillLabel(137, true, "24G"), "killed: memory cap 24G"))
	qt.Check(t, qt.Equals(memoryKillLabel(137, false, "24G"), ""))
	qt.Check(t, qt.Equals(memoryKillLabel(1, true, "24G"), ""))
	qt.Check(t, qt.Equals(memoryKillLabel(137, true, "0"), ""))
}

func TestMemoryOOMIsTheVerdictNotABareExit(t *testing.T) {
	t.Parallel()
	res := gateResult{
		spec:    gateSpec{argv: []string{"make", "test"}, display: "make test"},
		code:    137,
		oom:     true,
		memory:  "24G",
		started: true,
		ran:     true,
		logPath: "/var/tmp/gate/make-test.log",
		elapsed: time.Second,
	}
	var stderr bytes.Buffer
	reportRan(res, options{}, func(io.Writer, *lineTracker) {}, io.Discard, &stderr)
	qt.Check(t, qt.StringContains(stderr.String(), "killed: memory cap 24G"))
	qt.Check(t, qt.Not(qt.StringContains(stderr.String(), "FAIL exit 137")),
		qt.Commentf("stderr = %q", stderr.String()))

	var trailer bytes.Buffer
	qt.Assert(t, qt.IsNil(writeTrailer(&trailer, res, false)))
	qt.Check(t, qt.StringContains(trailer.String(), "killed: memory cap 24G"))
	qt.Check(t, qt.Not(qt.StringContains(trailer.String(), "exit 137")),
		qt.Commentf("trailer = %q", trailer.String()))
}

func TestMemoryUnusedNote(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(memoryUnusedNote("24G", false),
		"memory cap 24G unused: systemd-run --user is unavailable"))
	qt.Check(t, qt.Equals(memoryUnusedNote("24G", true), ""))
	qt.Check(t, qt.Equals(memoryUnusedNote("0", false), ""))
}

func TestMemFlagOverridesAndZeroDisables(t *testing.T) {
	t.Parallel()
	empty := t.TempDir()
	_, stderr, code := runGateTest(t, "-C", empty, "--mem", "soon", "--log", tempLog(t), "true")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "mem"))

	stdout, _, code := runGateTest(t, "-C", empty, "--mem", "0", "--log", tempLog(t), "true")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "gate: ok"))
}

func TestScopeRunDecision(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	testutil.WriteScript(t, bin, "systemd-run", "#!/bin/sh\n")
	setenv(t, "PATH", bin)
	for _, tc := range []struct {
		name      string
		size      string
		wrap      bool
		systemd   bool
		capped    bool
		wantWrapp bool
	}{
		{"wraps", "24G", true, true, false, true},
		{"mem 0 opts out", "0", true, true, false, false},
		{"already in a capped cgroup", "24G", true, true, true, false},
		{"no user systemd", "24G", true, false, false, false},
		{"wrap switched off", "24G", false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// A marker inherited from a process that left the scope is inert.
			setenv(t, "GATE_MEMORY_SCOPE", "24G")
			stubUnit(t, false)
			var gotArgv []string
			probeChange(t, func(p *memProbes) {
				p.wrap = tc.wrap
				p.systemd = func(env.Env) bool { return tc.systemd }
				p.limit = func() (uint64, bool) { return 0, tc.capped }
			})
			stubExec(t, func(argv []string) { gotArgv = argv })
			qt.Check(t, qt.Equals(shouldScopeRun(testCtx(t), tc.size, true, nil), tc.wantWrapp))

			scopeRun(testCtx(t), tc.size, true, testEnv(t))
			qt.Check(t, qt.Equals(gotArgv != nil, tc.wantWrapp))
			if tc.wantWrapp {
				qt.Check(t, qt.Equals(gotArgv[6], "MemoryMax="+tc.size))
				unit := slices.IndexFunc(gotArgv, func(a string) bool { return strings.HasPrefix(a, "--unit=gate-") })
				qt.Check(t, qt.IsTrue(unit > 0 && unit < slices.Index(gotArgv, "--")))
			}
		})
	}
}

// The re-exec happens before anything a second run would repeat or leak.
func TestScopeRunHappensBeforeTempDirs(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	testutil.WriteScript(t, bin, "systemd-run", "#!/bin/sh\n")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	base := t.TempDir()
	stubUnit(t, false)
	setenv(t, "GATE_TMPDIR", base)
	stubMemory(t, 0)
	var seen []os.DirEntry
	execed := false
	stubExec(t, func([]string) {
		execed = true
		seen, _ = os.ReadDir(base)
	})
	_, _, code := runGateTest(t, "-C", t.TempDir(), "--log", tempLog(t), "true")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Assert(t, qt.IsTrue(execed))
	qt.Check(t, qt.HasLen(seen, 0))
}

// A cap on an ancestor cgroup counts, and "max" at every level does not.
func TestCgroupCappedWalksAncestors(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	leaf := filepath.Join(root, "app.slice", "run.scope")
	qt.Assert(t, qt.IsNil(os.MkdirAll(leaf, 0o750)))
	proc := filepath.Join(t.TempDir(), "cgroup")
	qt.Assert(t, qt.IsNil(os.WriteFile(proc, []byte("0::/app.slice/run.scope\n"), 0o644)))
	probeChange(t, func(p *memProbes) { p.selfPath, p.cgroupFS = proc, root })
	probe := probes(testCtx(t))

	capped := func() bool { _, c := probe.cgroupLimit(); return c }
	write := func(dir, v string) {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, "memory.max"), []byte(v+"\n"), 0o644)))
	}
	qt.Check(t, qt.IsTrue(capped()), qt.Commentf("no memory.max anywhere: a scope cannot be told apart, never re-exec"))
	write(leaf, "max")
	write(filepath.Dir(leaf), "max")
	qt.Check(t, qt.IsFalse(capped()))

	write(filepath.Dir(leaf), "32212254720")
	qt.Check(t, qt.IsTrue(capped()))

	// The smallest cap on the way up is the one in force, whichever level
	// holds it.
	write(leaf, "25769803776")
	write(filepath.Dir(leaf), "17179869184")
	limit, _ := probe.cgroupLimit()
	qt.Check(t, qt.Equals(limit, uint64(17179869184)))
}

func TestScopeRunUnderEnclosingCap(t *testing.T) {
	t.Parallel()
	stubMemory(t, 0)
	stubUnit(t, false)
	const g = uint64(1) << 30
	for _, tc := range []struct {
		name  string
		size  string
		limit uint64
		want  bool
		note  string
	}{
		{"requested below enclosing", "4G", 40 * g, true, "memory cap 4G not applied: already under a 40G cap"},
		{"requested above enclosing", "64G", 40 * g, false, "memory cap 64G not applied: an enclosing 40G cap is lower"},
		{"requested equals enclosing", "40G", 40 * g, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probeChange(t, func(p *memProbes) { p.limit = func() (uint64, bool) { return tc.limit, true } })
			qt.Check(t, qt.Equals(shouldScopeRun(testCtx(t), tc.size, true, nil), tc.want))
			qt.Check(t, qt.Equals(enclosingLowerNote(testCtx(t), tc.size), tc.note))
		})
	}
	for name, tc := range map[string]struct {
		cgroup, size string
		want         bool
	}{
		"default under a session's larger cap":  {"/user.slice/session-cap.scope", "4G", true},
		"default under a session's smaller cap": {"/user.slice/session-cap.scope", "64G", false},
		"default inside another gate's scope":   {"/user.slice/gate-12-0badcafe.scope/child", "4G", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			self := filepath.Join(t.TempDir(), "cgroup")
			qt.Assert(t, qt.IsNil(os.WriteFile(self, []byte("0::"+tc.cgroup+"\n"), 0o600)))
			probeChange(t, func(p *memProbes) {
				p.limit = func() (uint64, bool) { return 40 * g, true }
				p.selfPath = self
			})
			qt.Check(t, qt.Equals(shouldScopeRun(testCtx(t), tc.size, false, nil), tc.want))
		})
	}
}

func TestMemoryNoteNamesWhyTheCapIsNotTheRequestedOne(t *testing.T) {
	t.Parallel()
	const g = uint64(1) << 30
	for _, tc := range []struct {
		name    string
		size    string
		limit   uint64
		capped  bool
		unit    string
		systemd bool
		want    string
	}{
		{"same cap in force", "24G", 24 * g, true, "", true, ""},
		{"smaller request under a larger cap is not scoped", "8G", 30 * g, true, "", true, ""},
		{"smaller request, no user systemd", "8G", 30 * g, true, "", false, ""},
		{"larger request under a smaller cap", "24G", 8 * g, true, "", true, ""},
		{"no memory controller visible", "8G", 0, true, "", true, "memory cap 8G unused: no cgroup memory controller visible"},
		{"started by a unit", "24G", 0, false, "abc", true, "memory cap 24G unused: started by a systemd unit, whose own limits apply"},
		{"no user systemd", "24G", 0, false, "", false, "memory cap 24G unused: systemd-run --user is unavailable"},
		{"disabled", "0", 8 * g, true, "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stubUnit(t, tc.unit != "")
			probeChange(t, func(p *memProbes) {
				p.systemd = func(env.Env) bool { return tc.systemd }
				p.limit = func() (uint64, bool) { return tc.limit, tc.capped }
			})
			qt.Check(t, qt.Equals(memoryNote(testCtx(t), tc.size, nil), tc.want))
		})
	}
}

func stubUnit(t *testing.T, v bool) {
	t.Helper()
	probeChange(t, func(p *memProbes) { p.unit = func() bool { return v } })
}

// stubMemory turns the memory wrap on for t's runs with systemd-run present
// and an enclosing cap of limit bytes (0 for none).
func stubMemory(t *testing.T, limit uint64) {
	t.Helper()
	probeChange(t, func(p *memProbes) {
		p.wrap = true
		p.systemd = func(env.Env) bool { return true }
		p.limit = func() (uint64, bool) { return limit, limit > 0 }
	})
}

// stubExec has t's runs call exec in place of replacing the process.
func stubExec(t *testing.T, exec func(argv []string)) {
	t.Helper()
	probeChange(t, func(p *memProbes) {
		p.exec = func(_ string, argv, _ []string) error { exec(argv); return nil }
	})
}

// fakeCgroup points the cgroup readers at a tree where this process sits in
// the cgroup at path, and returns that cgroup's directory.
func fakeCgroup(t *testing.T, path string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, path)
	qt.Assert(t, qt.IsNil(os.MkdirAll(dir, 0o750)))
	proc := filepath.Join(t.TempDir(), "cgroup")
	qt.Assert(t, qt.IsNil(os.WriteFile(proc, []byte("0::/"+path+"\n"), 0o600)))
	probeChange(t, func(p *memProbes) { p.selfPath, p.cgroupFS = proc, root })
	return dir
}

func TestScopeRunSkipsAUnitsProcess(t *testing.T) {
	t.Parallel()
	stubMemory(t, 0)
	proc := filepath.Join(t.TempDir(), "cgroup")
	probeChange(t, func(p *memProbes) { p.selfPath, p.cgroupFS = proc, t.TempDir() })
	// A terminal a service spawned carries INVOCATION_ID but sits in its own scope.
	setenv(t, "INVOCATION_ID", "0123abcd")
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/user.slice/user@1000.service/app.slice/app-ghostty-surface-transient-1.scope", true},
		{"/user.slice/user@1000.service/app.slice/bosun-live.service", false},
	} {
		qt.Assert(t, qt.IsNil(os.WriteFile(proc, []byte("0::"+tc.path+"\n"), 0o600)))
		qt.Check(t, qt.Equals(shouldScopeRun(testCtx(t), "24G", true, nil), tc.want), qt.Commentf("%s", tc.path))
	}
}

func TestSizeRoundTrip(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"1", "1024", "512M", "24G", "1T", "3K"} {
		n, err := config.ParseSizeBytes(s)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.Equals(formatSize(n), func() string {
			if s == "1024" {
				return "1K"
			}
			return s
		}()))
	}
}

// oom_kill is a lifetime count: a cgroup that was killed in before this run
// must not label this run's 137.
func TestOOMCountIsReadFromMemoryEvents(t *testing.T) {
	t.Parallel()
	scope := fakeCgroup(t, "run.scope")
	ctx := testCtx(t)

	events := func(n string) {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(scope, "memory.events"), []byte("low 0\noom 2\noom_kill "+n+"\n"), 0o600)))
	}
	events("3")
	base := cgroupOOMCount(ctx)
	qt.Check(t, qt.Equals(base, uint64(3)))
	qt.Check(t, qt.IsFalse(cgroupOOMCount(ctx) > base), qt.Commentf("an old kill is not this run's"))
	events("4")
	qt.Check(t, qt.IsTrue(cgroupOOMCount(ctx) > base))
}

// A kill under sh -c is a plain exit 1 to gate; the run still says the cap fired.
func TestRunReportsAnOOMKillWhateverTheExitCode(t *testing.T) {
	t.Parallel()
	scope := fakeCgroup(t, "run.scope")
	events := filepath.Join(scope, "memory.events")
	qt.Assert(t, qt.IsNil(os.WriteFile(events, []byte("oom_kill 3\n"), 0o600)))

	_, stderr, code := runGateTest(t, "--mem", "24G", "sh", "-c", "echo 'oom_kill 5' > "+events+"; exit 1")
	qt.Check(t, qt.Equals(code, Code(1)))
	qt.Check(t, qt.StringContains(stderr, "gate: 2 OOM kill(s) under the 24G cap during this run"))

	_, stderr, _ = runGateTest(t, "--mem", "24G", "true")
	qt.Check(t, qt.Not(qt.StringContains(stderr, "OOM")))
}

func TestScopeRunCarriesEnclosingQuota(t *testing.T) {
	t.Parallel()
	stubMemory(t, 0)
	stubUnit(t, false)
	probeChange(t, func(p *memProbes) { p.quota = func() (string, string) { return "10%", "512" } })
	var argv []string
	stubExec(t, func(a []string) { argv = a })
	scopeRun(testCtx(t), "24G", false, testEnv(t))
	qt.Check(t, qt.IsTrue(slices.Contains(argv, "CPUQuota=10%")))
	qt.Check(t, qt.IsTrue(slices.Contains(argv, "TasksMax=512")))
}

func TestCgroupQuotaWalksToTheTightestAncestor(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	procSelfCgroup, cgroupFS := filepath.Join(root, "proc"), filepath.Join(root, "fs")
	probeChange(t, func(p *memProbes) { p.selfPath, p.cgroupFS = procSelfCgroup, cgroupFS })
	probe := probes(testCtx(t))
	leaf := filepath.Join(cgroupFS, "a", "b")
	qt.Assert(t, qt.IsNil(os.MkdirAll(leaf, 0o750)))
	qt.Assert(t, qt.IsNil(os.WriteFile(procSelfCgroup, []byte("0::/a/b\n"), 0o600)))
	write := func(dir, name, v string) {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, name), []byte(v), 0o600)))
	}
	write(leaf, "cpu.max", "50000 100000\n")
	write(leaf, "pids.max", "1024\n")
	write(filepath.Dir(leaf), "cpu.max", "10000 100000\n")
	write(filepath.Dir(leaf), "pids.max", "256\n")
	cpu, pids := probe.cgroupQuota()
	qt.Check(t, qt.Equals(cpu, "10%"))
	qt.Check(t, qt.Equals(pids, "256"))

	write(filepath.Dir(leaf), "cpu.max", "2333 7000\n")
	cpu, _ = probe.cgroupQuota()
	qt.Check(t, qt.Equals(cpu, "33.32%"))
}

func TestVersionHasNoExpand(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]bool{
		"systemd 253 (253.1-1.fc38)\n": false,
		"systemd 254 (254.1-1.fc39)\n": true,
		"systemd 258 (258-1)\n":        true,
		"unparseable":                  false,
	} {
		qt.Check(t, qt.Equals(versionHasNoExpand(out), want), qt.Commentf("%q", out))
	}
}

func TestSystemdRunVersionIsAskedOncePerBinary(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	testutil.WriteScript(t, bin, "systemd-run", "#!/bin/sh\necho x >> "+calls+"\necho 'systemd 258 (258-1)'\n")
	e := env.Env{"PATH=" + bin + ":/usr/bin:/bin", "GATE_STATE_DIR=" + t.TempDir()}
	path := filepath.Join(bin, "systemd-run")
	qt.Assert(t, qt.IsTrue(systemdRunNoExpand(t.Context(), e, path)))
	qt.Assert(t, qt.IsTrue(systemdRunNoExpand(t.Context(), e, path)))
	asked, err := os.ReadFile(filepath.Clean(calls))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(asked), "x\n"))

	// A replaced binary is asked again.
	testutil.WriteScript(t, bin, "systemd-run", "#!/bin/sh\necho 'systemd 253 (253.1-1.fc38)'\n")
	qt.Check(t, qt.IsFalse(systemdRunNoExpand(t.Context(), e, path)))
}

func TestWrappedCommandTakesTheRepoMemoryCap(t *testing.T) {
	t.Parallel()
	stubMemory(t, 0)
	stubUnit(t, false)
	setenv(t, "GATE_MEMORY_SCOPE", "")

	capFor := func(toml string, flags ...string) string {
		dir := t.TempDir()
		if toml != "" {
			qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, ".gate.toml"), []byte(toml), 0o600)))
		}
		got := ""
		stubExec(t, func(argv []string) {
			got = argv[slices.IndexFunc(argv, func(a string) bool { return strings.HasPrefix(a, "MemoryMax=") })]
		})
		runGateTest(t, append(append([]string{"-C", dir}, flags...), "--", "true")...)
		return got
	}
	qt.Check(t, qt.Equals(capFor("[limits]\nmemory = \"8G\"\n"), "MemoryMax=8G"))
	qt.Check(t, qt.Equals(capFor("[limits]\nmemory = \"8G\"\n", "--mem", "4G"), "MemoryMax=4G"))
	qt.Check(t, qt.Equals(capFor(""), "MemoryMax=24G"))

	// A detected run settles its size and re-execs before detection, so even
	// a name no gate carries is refused inside the scope.
	dir := t.TempDir()
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, ".gate.toml"), []byte("[limits]\nmemory = \"8G\"\n"), 0o600)))
	var scoped []string
	stubExec(t, func(argv []string) { scoped = argv })
	_, _, code := runGateTest(t, "-C", dir, "run", "nosuchgate")
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.IsTrue(slices.Contains(scoped, "MemoryMax=8G")))
	// A listing runs nothing and opens no scope.
	scoped = nil
	runGateTest(t, "-C", dir, "--list")
	qt.Check(t, qt.IsNil(scoped))
}

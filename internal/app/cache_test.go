package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// feed writes lines through a cacheScanner the way runOne's MultiWriter
// would, split across two Write calls to prove buffering across a write
// boundary works the same as lineTracker's.
func feed(s *cacheScanner, lines ...string) {
	for i, line := range lines {
		if i%2 == 0 {
			_, _ = s.Write([]byte(line))
			_, _ = s.Write([]byte("\n"))
			continue
		}
		_, _ = s.Write([]byte(line + "\n"))
	}
	s.close()
}

func TestATurboSummaryLineIsAuthoritativeWhateverElseTheTaskGraphPrinted(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s,
		"lint: cache miss, executing 1a2b3c4d",
		"test:  Test Files  693 passed (693)",
		"Cached:    2 cached, 4 total",
		"  Time:    11.183s",
	)
	v := s.verdict()
	qt.Assert(t, qt.Equals(v.label(), "2/4 cached"))
}

func TestAFullyCachedTurboRunReportsCachedNotAFraction(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "Cached:    4 cached, 4 total", "  Time:    10ms >>> FULL TURBO")
	v := s.verdict()
	qt.Assert(t, qt.IsTrue(v.full()))
	qt.Assert(t, qt.Equals(v.label(), "cached"))
}

func TestGoTestCountsCachedPackagesAgainstTheWholeSet(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s,
		"?   \tgithub.com/example/cmd\t[no test files]",
		"ok  \tgithub.com/example/a\t(cached)",
		"ok  \tgithub.com/example/b\t0.004s",
		"FAIL\tgithub.com/example/c\t0.012s",
	)
	v := s.verdict()
	qt.Assert(t, qt.Equals(v.label(), "1/3 cached"))
}

func TestGoTestAllCachedReportsFull(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "ok  \tgithub.com/example/a\t(cached)", "ok  \tgithub.com/example/b\t(cached)")
	qt.Assert(t, qt.Equals(s.verdict().label(), "cached"))
}

func TestMakeReportsCachedOnlyWhenEveryLineWasItsOwnUpToDateMarker(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "make: 'test' is up to date.")
	qt.Assert(t, qt.Equals(s.verdict().label(), "cached"))
}

func TestMakeStaysSilentWhenARecipeActuallyRanBesideAnUpToDateTarget(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "cc -o build build.c", "make: 'test' is up to date.")
	// No count of how many targets make considered exists to weigh against
	// the one recognised line, so this must not guess at a fraction --
	// see cacheScanner.verdict.
	qt.Assert(t, qt.Equals(s.verdict().label(), ""))
}

func TestAnUnrecognisedOutputShapeReportsNothing(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "running 4 tests", "test result: ok. 4 passed; 0 failed")
	qt.Assert(t, qt.Equals(s.verdict().label(), ""))
	qt.Assert(t, qt.IsFalse(s.verdict().full()))
	qt.Assert(t, qt.IsFalse(s.verdict().partial()))
}

func TestCacheMarkerShapes(t *testing.T) {
	tests := []struct {
		line string

		turboCached, turboTotal, goCached, goTotal, makeLines int
	}{
		{"Cached: 2 cached, 3 total", 2, 3, 0, 0, 0},
		{"Cached:\t2  cached,\t3 total", 2, 3, 0, 0, 0},
		{"Cached: 2 cached, 3 total garbage", 0, 0, 0, 0, 0},
		{"Cached: 2 cached, total", 0, 0, 0, 0, 0},
		{"Cached: 2 cached , 3 total", 0, 0, 0, 0, 0},
		{"Cached: 999999999999999999999999 cached, 3 total", 0, 0, 0, 0, 0},
		{"ok\tpkg\t(cached)", 0, 0, 1, 1, 0},
		{"FAIL  pkg  ...s", 0, 0, 0, 1, 0},
		{"ok pkg (cached) garbage", 0, 0, 0, 0, 0},
		{"ok (cached)", 0, 0, 0, 0, 0},
		{"ok pkg extra (cached)", 0, 0, 0, 0, 0},
		{"ok pkg 1ss", 0, 0, 0, 0, 0},
		{"make: 'target is up to date.", 0, 0, 0, 0, 1},
		{"make: ` is up to date.", 0, 0, 0, 0, 1},
		{"make:  'target is up to date.", 0, 0, 0, 0, 0},
		{"make: 'target is up to date. garbage", 0, 0, 0, 0, 0},
		{"make: target is up to date.", 0, 0, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			s := &cacheScanner{}
			feed(s, tt.line)
			qt.Assert(t, qt.Equals(s.turboCached, tt.turboCached))
			qt.Assert(t, qt.Equals(s.turboTotal, tt.turboTotal))
			qt.Assert(t, qt.Equals(s.goCached, tt.goCached))
			qt.Assert(t, qt.Equals(s.goTotal, tt.goTotal))
			qt.Assert(t, qt.Equals(s.makeUpToDateLines, tt.makeLines))
		})
	}
}

func BenchmarkCacheMarkerLines(b *testing.B) {
	line := []byte("ok  \tgithub.com/example/package\t(cached)\n")
	var s cacheScanner
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = s.Write(line)
	}
}

func TestCacheScannerCapsAnOversizedLineLikeLineTrackerDoes(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	huge := make([]byte, maxTrackedLine*2)
	for i := range huge {
		huge[i] = 'x'
	}
	_, _ = s.Write(huge)
	_, _ = s.Write([]byte("\n"))
	s.close()
	// Must not panic or hang on a line far past the cap; no marker in it
	// either way.
	qt.Assert(t, qt.Equals(s.verdict().label(), ""))
}

func TestSkipGoTestCacheAddsCountOneAndKeepsAnExplicitCount(t *testing.T) {
	t.Parallel()
	qt.Assert(t, qt.DeepEquals(skipGoTestCache([]string{"A=1"}), []string{"A=1", "GOFLAGS=-count=1"}))
	// The gate's own GOFLAGS, appended after the process one, is the one extended.
	got := skipGoTestCache([]string{"GOFLAGS=-mod=mod", "GOFLAGS=-race"})
	qt.Assert(t, qt.Equals(got[len(got)-1], "GOFLAGS=-race -count=1"))
	explicit := []string{"GOFLAGS=-count=3"}
	qt.Assert(t, qt.DeepEquals(skipGoTestCache(explicit), explicit))

	// With no GOFLAGS in the environment, the go env file's value is kept: the
	// file $GOENV names, else <config dir>/go/env, and GOENV=off means none.
	// Read in process: no go is on this PATH.
	dir := t.TempDir()
	goenv := filepath.Join(dir, "env")
	qt.Assert(t, qt.IsNil(os.WriteFile(goenv, []byte("GOPROXY=off\nGOFLAGS=-tags=integration\n"), 0o600)))
	got = skipGoTestCache([]string{"PATH=/nonexistent", "GOENV=" + goenv})
	qt.Assert(t, qt.Equals(got[len(got)-1], "GOFLAGS=-tags=integration -count=1"))
	got = skipGoTestCache([]string{"GOENV=off"})
	qt.Assert(t, qt.Equals(got[len(got)-1], "GOFLAGS=-count=1"))
	testutil.Write(t, dir, "go/env", "GOFLAGS=-mod=vendor\n")
	got = skipGoTestCache([]string{"XDG_CONFIG_HOME=" + dir})
	qt.Assert(t, qt.Equals(got[len(got)-1], "GOFLAGS=-mod=vendor -count=1"))
}

func TestApplyForceCacheSetsTurboForceUnconditionally(t *testing.T) {
	t.Parallel()
	setenv(t, "MAKEFLAGS", "")
	spec := gateSpec{argv: []string{"echo", "hi"}, display: "echo hi"}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.Equals(spec.env["TURBO_FORCE"], "1"))
	qt.Assert(t, qt.StringContains(spec.env["GOFLAGS"], "-count=1"))
	qt.Assert(t, qt.Equals(spec.env["MAKEFLAGS"], "-B"))
	// Unrecognised commands are left otherwise untouched.
	qt.Assert(t, qt.DeepEquals(spec.argv, []string{"echo", "hi"}))
	qt.Assert(t, qt.Equals(spec.display, "echo hi"))
}

func TestApplyForceCacheInsertsGoTestCountOne(t *testing.T) {
	t.Parallel()
	spec := gateSpec{argv: []string{"go", "test", "./..."}, display: "go test ./..."}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.DeepEquals(spec.argv, []string{"go", "test", "-count=1", "./..."}))
	qt.Assert(t, qt.Equals(spec.display, "go test -count=1 ./..."))
}

func TestApplyForceCacheDoesNotDuplicateCountOne(t *testing.T) {
	t.Parallel()
	spec := gateSpec{argv: []string{"go", "test", "-count=1", "./..."}, display: "go test -count=1 ./..."}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.DeepEquals(spec.argv, []string{"go", "test", "-count=1", "./..."}))
}

func TestApplyForceCacheLeavesNonTestGoCommandsAlone(t *testing.T) {
	t.Parallel()
	spec := gateSpec{argv: []string{"go", "vet", "./..."}, display: "go vet ./..."}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.DeepEquals(spec.argv, []string{"go", "vet", "./..."}))
}

func TestApplyForceCacheInsertsMakeAlwaysMake(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"make", "gmake"} {
		spec := gateSpec{argv: []string{tool, "test"}, display: tool + " test"}
		applyForceCache(testEnv(t), &spec)
		qt.Assert(t, qt.DeepEquals(spec.argv, []string{tool, "-B", "test"}))
		qt.Assert(t, qt.Equals(spec.display, tool+" -B test"))
	}
}

func TestApplyForceCacheKeepsAGatesOwnGoFlags(t *testing.T) {
	t.Parallel()
	spec := gateSpec{env: map[string]string{"GOFLAGS": "-tags=x"}, argv: []string{"sh", "-c", "go test ./..."}}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.Equals(spec.env["GOFLAGS"], "-tags=x -count=1"))
}

func TestApplyForceCacheOnAShellStringLeavesArgvAlone(t *testing.T) {
	t.Parallel()
	// A config `run` or a caller's own command is `sh -c <string>`. Gate does
	// not parse that string. The environment is what reaches make and go test
	// inside it; the argv stays the string the project wrote.
	setenv(t, "MAKEFLAGS", "")
	spec := gateSpec{argv: []string{"sh", "-c", "make test"}, display: "make test"}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.DeepEquals(spec.argv, []string{"sh", "-c", "make test"}))
	qt.Assert(t, qt.Equals(spec.display, "make test"))
	qt.Assert(t, qt.Equals(spec.env["TURBO_FORCE"], "1"))
	qt.Assert(t, qt.Equals(spec.env["MAKEFLAGS"], "-B"))
	qt.Assert(t, qt.StringContains(spec.env["GOFLAGS"], "-count=1"))
}

func TestApplyForceCacheKeepsExistingMakeFlagsAndAddsAlwaysMake(t *testing.T) {
	t.Parallel()
	spec := gateSpec{
		env:  map[string]string{"MAKEFLAGS": "-j4 --jobserver-auth=fifo:/tmp/js"},
		argv: []string{"sh", "-c", "make test"},
	}
	applyForceCache(testEnv(t), &spec)
	qt.Assert(t, qt.Equals(spec.env["MAKEFLAGS"], "-j4 --jobserver-auth=fifo:/tmp/js -B"))
}

func TestApplyForceCacheDoesNotDuplicateAlwaysMake(t *testing.T) {
	t.Parallel()
	for _, flags := range []string{"-B", "-j4 -B", "--always-make", "-sB"} {
		spec := gateSpec{env: map[string]string{"MAKEFLAGS": flags}, argv: []string{"make", "test"}}
		applyForceCache(testEnv(t), &spec)
		qt.Assert(t, qt.Equals(spec.env["MAKEFLAGS"], flags), qt.Commentf("flags %q", flags))
	}
}

func TestTwoTurboRunsAccumulateTheirSummaries(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "Cached:    2 cached, 2 total", "Cached:    0 cached, 3 total")
	qt.Assert(t, qt.Equals(s.verdict().label(), "2/5 cached"))
}

// Turbo's summary is the exact count: a go (cached) line beside a 0/1 summary
// must not read as cached.
func TestTurboSummaryOutranksGoCachedLines(t *testing.T) {
	t.Parallel()
	s := &cacheScanner{}
	feed(s, "ok  \texample.com/p\t(cached)", "Cached:    0 cached, 1 total")
	qt.Assert(t, qt.Equals(s.verdict().label(), ""))
}

package detect

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

type fuzzOpenOnlyFS struct{ fs.FS }

func (f fuzzOpenOnlyFS) ReadFile(string) ([]byte, error) {
	return nil, errors.New("whole-file read")
}

func TestFuzzTargetsScansIncrementally(t *testing.T) {
	data := strings.Repeat("// filler\n", 10_000) + "func FuzzAfterLargePrefix(f *testing.F) {}\n"
	files := fuzzOpenOnlyFS{fstest.MapFS{
		"f_test.go": &fstest.MapFile{Data: []byte(data)},
	}}
	targets, ok := fuzzTargets(files, "f_test.go")
	qt.Assert(t, qt.IsTrue(ok))
	qt.Check(t, qt.DeepEquals(targets, []string{"FuzzAfterLargePrefix"}))
}

func TestFuzzGatesNamesEachTargetAndSkipsModulesWithout(t *testing.T) {
	root := t.TempDir()
	qt.Check(t, qt.HasLen(fuzzGates(root), 0))

	testutil.Write(t, root, "a/a_test.go", "package a\n\nfunc FuzzX(f *testing.F) {}\nfunc TestY(t *testing.T) {}\n")
	testutil.Write(t, root, "a/b_test.go", "package a\n\nfunc FuzzZ(f *testing.F) {}\n")
	testutil.Write(t, root, "a/b/n_test.go", "package b\n\nfunc FuzzN(f *testing.F) {}\n")
	testutil.Write(t, root, "nested/go.mod", "module nested\n")
	testutil.Write(t, root, "nested/n_test.go", "package n\n\nfunc FuzzNested(f *testing.F) {}\n")
	gates := fuzzGates(root)
	qt.Assert(t, qt.HasLen(gates, 1))
	qt.Check(t, qt.StringContains(gates[0].Argv[2], "-parallel=${GATE_FUZZ_PARALLEL:-"+strconv.Itoa(FuzzParallel(0))))
	qt.Check(t, qt.IsFalse(strings.Contains(gates[0].Argv[2], "@PAR@")))
	qt.Check(t, qt.DeepEquals(gates[0].Argv[4:], []string{"./a:FuzzX", "./a:FuzzZ", "./a/b:FuzzN"}))
}

// The script hands each "dir:Target" through awk, tr and xargs, none of which
// may re-parse a quote in the directory name. On Windows the script is fed on
// stdin: a lone apostrophe in argv is a quote to msys sh.
func TestFuzzScriptReachesAPackageDirWithAQuote(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module m\n\ngo 1.22\n")
	testutil.Write(t, root, "we'ird/f_test.go", "package weird\n\nimport \"testing\"\n\nfunc FuzzX(f *testing.F) { f.Fuzz(func(t *testing.T, b []byte) {}) }\n")
	gates := fuzzGates(root)
	qt.Assert(t, qt.HasLen(gates, 1))

	argv := gates[0].Argv
	qt.Assert(t, qt.Equals(argv[1], "-c"))
	// The stdin form is what Windows runs; it runs everywhere so Linux covers it too.
	stdin := exec.CommandContext(t.Context(), argv[0], "-s") //nolint:gosec // the argv is the gate under test, run in a temp dir
	stdin.Stdin = strings.NewReader(StdinScript(argv))
	cmds := []*exec.Cmd{stdin}
	if runtime.GOOS != "windows" {
		cmds = append(cmds, exec.CommandContext(t.Context(), argv[0], argv[1:]...)) //nolint:gosec // the argv is the gate under test, run in a temp dir
	}
	for _, cmd := range cmds {
		cmd.Dir = root
		out, _ := cmd.CombinedOutput()
		qt.Check(t, qt.StringContains(string(out), `./we'ird:FuzzX`), qt.Commentf("%v", cmd.Args))
	}
}

func rotationGate(n int) Gate {
	argv := []string{"sh", "-c", "x", "sh"}
	for i := range n {
		l := string(rune('A' + i))
		argv = append(argv, "./p"+l+":Fuzz"+l)
	}
	return Gate{Name: "fuzz", Argv: argv, Source: FuzzSource}
}

func TestRotateFuzzTakesLeastRecentFirstWithinTheBudget(t *testing.T) {
	g := rotationGate(6)
	state := map[string]FuzzStat{
		"./pA:FuzzA": {At: 500, Cost: 4 * time.Second},
		"./pB:FuzzB": {At: 100, Cost: 4 * time.Second},
		"./pC:FuzzC": {At: 300, Cost: 4 * time.Second},
		// D, E and F were never fuzzed: first, by name, at 2s+3s each.
	}
	// D, E and F (5s each) and B (4s) fill the four lanes to 5s; C would put a
	// lane at 8s.
	got := RotateFuzz(g, 5*time.Second, 2*time.Second, state, "/s/state")
	qt.Check(t, qt.DeepEquals(got.Argv[4:], []string{"./pD:FuzzD", "./pE:FuzzE", "./pF:FuzzF", "./pB:FuzzB"}))
	qt.Check(t, qt.Equals(got.Env["GATE_FUZZ_STATE"], "/s/state"))
	qt.Check(t, qt.Equals(got.Summary, "go test -fuzz (4/6 targets, rotating)"))

	// Once those have run, the oldest of the rest come next. Perfect packing
	// would fit B and C in 3s of four lanes (8s of cost / 4 lanes); the real
	// makespan is 4s, so only B runs.
	state["./pD:FuzzD"], state["./pE:FuzzE"], state["./pF:FuzzF"] = FuzzStat{At: 900, Cost: time.Second}, FuzzStat{At: 900, Cost: time.Second}, FuzzStat{At: 900, Cost: time.Second}
	got = RotateFuzz(g, 3*time.Second, 2*time.Second, state, "/s/state")
	qt.Check(t, qt.DeepEquals(got.Argv[4:], []string{"./pB:FuzzB"}))

	// A budget smaller than one target still runs one.
	got = RotateFuzz(g, time.Millisecond, 2*time.Second, nil, "/s/state")
	qt.Check(t, qt.HasLen(got.Argv[4:], 1))
}

func TestRotateFuzzKeepsEveryTargetWhenTheyFitOrBudgetIsZero(t *testing.T) {
	g := rotationGate(3)
	got := RotateFuzz(g, time.Minute, 2*time.Second, nil, "/s/state")
	qt.Check(t, qt.HasLen(got.Argv[4:], 3))
	qt.Check(t, qt.Equals(got.Summary, "go test -fuzz (3 targets)"))
	qt.Check(t, qt.DeepEquals(RotateFuzz(g, 0, 2*time.Second, nil, "/s/state"), g))
}

func TestLoadFuzzStateKeepsTheLatestLinePerTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.tsv")
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("./a:FuzzX\t10\t5000\nbad line\n./a:FuzzX\t20\t3000\n"), 0o600)))
	got := LoadFuzzState(path)
	qt.Check(t, qt.DeepEquals(got, map[string]FuzzStat{"./a:FuzzX": {At: 20, Cost: 3 * time.Second}}))
	qt.Check(t, qt.IsNil(LoadFuzzState(filepath.Join(t.TempDir(), "none"))))
}

func TestFuzzTimeoutCountsWavesAndKeepsTheFloor(t *testing.T) {
	pkgs := func(n int) []string { return rotationGate(n).Argv[4:] }
	qt.Check(t, qt.Equals(FuzzTimeout(pkgs(3), 2*time.Second, time.Minute), 62*time.Second))
	qt.Check(t, qt.Equals(FuzzTimeout(pkgs(5), 2*time.Second, time.Minute), 124*time.Second))
	qt.Check(t, qt.Equals(FuzzTimeout(pkgs(1), time.Second, 5*time.Minute), 5*time.Minute))
	// Targets of one package share a compile allowance and run serially.
	qt.Check(t, qt.Equals(FuzzTimeout([]string{"./p:FuzzA", "./p:FuzzB", "./p:FuzzC"}, 20*time.Second, time.Minute), 120*time.Second))
}

func TestRotateFuzzRunsAPackagesTargetsTogetherAndCostsThemAsOneGroup(t *testing.T) {
	g := Gate{Name: "fuzz", Source: FuzzSource, Argv: []string{"sh", "-c", "x", "sh", "./p:FuzzA", "./q:FuzzB", "./p:FuzzC"}}
	// A and B are older than C, which joins A's lane at fuzztime without a second startup.
	state := map[string]FuzzStat{"./p:FuzzA": {At: 1}, "./q:FuzzB": {At: 2}, "./p:FuzzC": {At: 3}}
	got := RotateFuzz(g, 7*time.Second, 2*time.Second, state, "/s/state")
	qt.Check(t, qt.DeepEquals(got.Argv[4:], []string{"./p:FuzzA", "./p:FuzzC", "./q:FuzzB"}))
	// C on A's lane makes 7s, over a 6s budget: only A and B run.
	got = RotateFuzz(g, 6*time.Second, 2*time.Second, state, "/s/state")
	qt.Check(t, qt.DeepEquals(got.Argv[4:], []string{"./p:FuzzA", "./q:FuzzB"}))
}

// History past the size cap is rewritten to the one latest line per target.
func TestLoadFuzzStateCompactsAnOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.tsv")
	var b strings.Builder
	for i := 0; b.Len() <= maxFuzzStateBytes; i++ {
		b.WriteString("./a:FuzzX\t" + strconv.Itoa(i) + "\t5000\n")
	}
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(b.String()), 0o600)))
	LoadFuzzState(path)
	data, err := os.ReadFile(filepath.Clean(path))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.HasLen(strings.Split(strings.TrimSpace(string(data)), "\n"), 1))
}

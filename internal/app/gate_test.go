package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// plantBin puts a no-op executable in the fixture's node_modules/.bin and
// returns its path. Detection resolves there before PATH, so planting the tool
// a fixture implies is what makes the gate set the same everywhere: a machine
// that happens to have tsc installed would otherwise get a typecheck gate this
// fixture never asked for, and a bare `tsc --noEmit` fails with no tsconfig.
func plantBin(t *testing.T, dir, name string) string {
	t.Helper()
	return testutil.WriteExecutable(t, dir, filepath.Join("node_modules", ".bin", name))
}

func listedNamed(t *testing.T, gates []listedGate, name string) listedGate {
	t.Helper()
	for _, g := range gates {
		if g.Name == name {
			return g
		}
	}
	t.Fatalf("no %q gate in %+v", name, gates)
	return listedGate{}
}

func namesWithoutCanon(gates []listedGate) []string {
	var names []string
	for _, g := range gates {
		if g.Name != "canon" {
			names = append(names, g.Name)
		}
	}
	return names
}

// fakeBun puts a `bun` first on PATH that appends its argv and working
// directory to the returned file and exits with status. A bun.lock fixture
// makes gate run a frozen install before any gate, and neither the real bun
// (absent in CI) nor a real install belongs in a test about something else.
func fakeBun(t *testing.T, status int) string {
	t.Helper()
	return fakeTool(t, "bun", status)
}

// fakeUv is fakeBun for `uv`. A uv.lock fixture syncs before any gate, and
// the real uv would try to install into the fixture.
func fakeUv(t *testing.T, status int) string {
	t.Helper()
	return fakeTool(t, "uv", status)
}

func fakeTool(t *testing.T, name string, status int) string {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), name+"-calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$PWD: $*\" >> %q\necho %s-said-this\nexit %d\n", calls, name, status)
	testutil.WriteScript(t, bin, name, script)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	return calls
}

// exists reports whether a path is present. Almost every fixture here proves
// a gate ran, or did not, by whether it created a marker file.
func exists(path string) bool {
	_, err := os.Stat(filepath.Clean(path))
	return err == nil
}

// waitFor polls until path appears. Two seconds is long enough for a gate to
// have started a child and short enough that a hung one fails the test rather
// than the run.
func waitFor(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !exists(path) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// withoutSweepLine drops the one housekeeping line every run prints, so a
// test can still assert that a passing run said nothing else on stderr.
func withoutSweepLine(stderr string) string {
	var rest []string
	for line := range strings.SplitSeq(stderr, "\n") {
		if line == "" || strings.HasPrefix(line, "gate: removed ") {
			continue
		}
		rest = append(rest, line)
	}
	return strings.Join(rest, "\n")
}

// runGateTest drives Run directly with buffers.
//
// WARNING: never call this without either a command or a -C into a directory
// with no project. gate with no command detects the *current* project and runs
// its gates -- and when these tests run, the current project is gate itself,
// whose test gate is `make test`. That recurses into `go test`, which runs
// this suite again.
//
// GATE_ACTIVE_ROOTS stops that loop at the second level rather than
// letting it fork-bomb, but a test that relied on it would still be running
// the whole suite inside itself to reach a refusal. Tests that legitimately
// exercise bare detection isolate themselves first, with t.Chdir into a
// fixture or -C into one.
func runGateTest(t *testing.T, args ...string) (stdout, stderr string, code Code) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = Run(testCtx(t), "v0.0.0-test", args, &out, &errBuf)
	return out.String(), errBuf.String(), code
}

func tempLog(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "gate.log")
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("reading log: %v", err)
	}
	return string(data)
}

// splitLog separates what the command wrote from gate's own trailer, failing
// if the trailer is missing. Every assertion about log contents goes through
// here, so a trailer that stopped being written -- or started being written
// somewhere other than the end -- fails the whole suite rather than one case.
func splitLog(t *testing.T, path string) (output, trailer string) {
	t.Helper()
	body := readLog(t, path)
	if strings.HasPrefix(body, trailerPrefix) {
		return "", body
	}
	i := strings.LastIndex(body, "\n"+trailerPrefix)
	if i < 0 {
		t.Fatalf("log %s has no gate trailer: %q", path, body)
	}
	return body[:i+1], body[i+1:]
}

// A passing gate is the common case -- 40% of real gate invocations finish in
// under half a second -- so it has to cost one line, and the command's own
// output must not reach the caller at all. That suppression is the entire
// point: the output is on disk, not in front of whoever ran the gate.
func TestRunPassEmitsOneLineAndKeepsOutputOffStdout(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	stdout, stderr, code := runGateTest(t, "--log", log, "sh", "-c", "echo hello; echo world")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	if rest := withoutSweepLine(stderr); rest != "" {
		t.Errorf("passing gate wrote stderr = %q, want only the housekeeping line", rest)
	}
	if got := strings.Count(stdout, "\n"); got != 1 {
		t.Errorf("passing verdict = %q, want exactly one line", stdout)
	}
	// The verdict names the command, and this command's own text contains
	// the words it prints -- so the leak to test for is the output body
	// itself reaching stdout, not the individual words.
	output, trailer := splitLog(t, log)
	qt.Check(t, qt.Not(qt.StringContains(stdout, output)), qt.Commentf("passing verdict leaked command output: %q", stdout))
	qt.Check(t, qt.StringContains(stdout, log))
	if want := "hello\nworld\n"; output != want {
		t.Errorf("log output = %q, want %q", output, want)
	}
	// A log that recorded output but not outcome would answer the wrong
	// question when read later.
	qt.Check(t, qt.StringContains(trailer, "exit 0"))
}

// The exit status is the verdict, so it is passed through exactly. Asserting
// a code that is neither 0 nor 1 is deliberate: an implementation that
// collapsed every failure to 1 would still satisfy a test that only checked
// "non-zero", and callers branching on a specific code would break silently.
func TestRunFailPropagatesExactExitCode(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "--log", log, "sh", "-c", "echo boom >&2; exit 3")
	qt.Assert(t, qt.Equals(code, Code(3)))
	qt.Check(t, qt.StringContains(stderr, "boom"), qt.Commentf("failure did not quote the output: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, log), qt.Commentf("failure did not name the log %s: %q", log, stderr))
	output, trailer := splitLog(t, log)
	if want := "boom\n"; output != want {
		t.Errorf("log output = %q, want %q", output, want)
	}
	qt.Check(t, qt.StringContains(trailer, "exit 3"))
}

// A command that passed and left a background writer behind is still a pass.
// exec bounds the wait for the pipe with ErrWaitDelay, and reading that as a
// status inverted exactly the one case that matters: success.
func TestAPassingCommandThatLeavesAWriterBehindStillPasses(t *testing.T) {
	// Not parallel: it shortens stopGrace, the pipe wait this case sits out.
	orig := stopGrace
	stopGrace = 50 * time.Millisecond
	t.Cleanup(func() { stopGrace = orig })
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "--log", log, "sh", "-c", "sleep 30 & exit 0")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "ends early"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "FAIL")))

	_, trailer := splitLog(t, log)
	qt.Check(t, qt.StringContains(trailer, "exit 0"))
}

// An empty argv is a gate whose display is the empty string. Reading an empty
// display as "this gate never ran" replaced the verdict it produced with a
// skip, turning `gate "$CMD"` with CMD unset into a green run.
func TestAnEmptyCommandNameKeepsItsOwnVerdict(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runGateTest(t, "")
	qt.Assert(t, qt.Not(qt.Equals(code, Success)), qt.Commentf("stdout = %q, stderr = %q", stdout, stderr))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "SKIP")), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "FAIL"))
}

// A config `run` is a shell string and may span lines. The trailer is the one
// line gate writes into a log, and the verdict header is one line too, so a
// multi-line command in either would read as several gates.
// Not parallel: it reads its whole log directory to prove exactly one log was
// written, so it needs a directory no concurrent test is logging into.
func TestAMultiLineRunKeepsOneTrailerAndOneVerdict(t *testing.T) {
	t.Parallel()
	setenv(t, "TMPDIR", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@true\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"\n[gates.test]\nrun = \"\"\"\necho one\necho two\nexit 3\n\"\"\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	fail := ""
	for _, line := range lines {
		if strings.HasPrefix(line, "gate: FAIL") {
			fail = line
			break
		}
	}
	qt.Assert(t, qt.Not(qt.Equals(fail, "")))
	qt.Check(t, qt.StringContains(fail, "echo one echo two exit 3"))

	logs, err := filepath.Glob(filepath.Join(logDir(testEnv(t)), "*.log"))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.HasLen(logs, 1))
	body := readLog(t, logs[0])
	qt.Check(t, qt.Equals(strings.Count(body, trailerPrefix), 1), qt.Commentf("log = %q", body))
	qt.Check(t, qt.IsTrue(strings.HasSuffix(strings.TrimSuffix(body, "\n"), "exit 3")), qt.Commentf("log = %q", body))
	qt.Check(t, qt.StringContains(lines[len(lines)-1], "gate: failed: echo one echo two exit 3 (gate run test) -> "))
}

func TestFailedStepsAreNamedLast(t *testing.T) {
	t.Parallel()
	root := gateProject(t, "exit 3", "exit 5")
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	qt.Assert(t, qt.IsTrue(len(lines) >= 2), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(lines[len(lines)-2], "gate: failed: exit 3 (gate run g0) -> "))
	qt.Check(t, qt.StringContains(lines[len(lines)-1], "gate: failed: exit 5 (gate run g1) -> "))
}

// The guarantee the whole tool rests on. The summary is deliberately bounded
// -- a capped number of trailing lines, and a cap on how much of any single
// line is held in memory -- so this drives output past BOTH bounds and
// requires the log to still match byte for byte. If this ever fails, the
// no-truncation rule the wrapper exists to honour has been broken.
func TestRunLogKeepsEveryByteThatTheSummaryDrops(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	const lineCount = 200
	long := strings.Repeat("A", maxTrackedLine*3)

	var want strings.Builder
	want.WriteString(long)
	want.WriteByte('\n')
	for i := 1; i <= lineCount; i++ {
		fmt.Fprintf(&want, "line%d\n", i)
	}

	script := fmt.Sprintf(`printf '%%s\n' "$0"; i=1; while [ $i -le %d ]; do echo "line$i"; i=$((i+1)); done`, lineCount)
	_, stderr, code := runGateTest(t, "--tail", "5", "--log", log, "sh", "-c", script, long)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	got, _ := splitLog(t, log)
	if got != want.String() {
		t.Fatalf("log lost bytes: got %d bytes, want %d", len(got), want.Len())
	}
	if len(got) <= maxTrackedLine {
		t.Fatalf("fixture too small to exercise the cap: %d bytes", len(got))
	}
}

// --tail 0 keeps nothing, which is not the same fact as the command having
// written nothing. Reporting the wrong one sends the reader looking for a log
// they have just been told is empty.
func TestTailZeroSaysNothingWasQuotedNotThatNothingWasWritten(t *testing.T) {
	t.Parallel()

	log := tempLog(t)
	_, stderr, code := runGateTest(t, "--tail", "0", "--log", log,
		"sh", "-c", "echo real output here; exit 3")
	qt.Assert(t, qt.Equals(code, Code(3)))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "no output")), qt.Commentf("claimed the command wrote nothing: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "--tail 0"), qt.Commentf("did not say why nothing was quoted: %q", stderr))
	// And the log has it, which is the whole reason the claim mattered.
	if output, _ := splitLog(t, log); !strings.Contains(output, "real output here") {
		t.Errorf("log lost the output: %q", output)
	}

	// A command that really wrote nothing still says so.
	quiet := tempLog(t)
	_, stderr, _ = runGateTest(t, "--log", quiet, "sh", "-c", "exit 3")
	qt.Check(t, qt.StringContains(stderr, "no output"), qt.Commentf("a silent command was not reported as silent: %q", stderr))
}

// A bounded tail is a display choice, so it must bound the display and
// nothing else -- the log above is already proven whole.
func TestRunFailureQuotesOnlyTheRequestedTail(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	script := `i=1; while [ $i -le 100 ]; do echo "line$i"; i=$((i+1)); done; exit 1`
	_, stderr, code := runGateTest(t, "--tail", "3", "--log", log, "sh", "-c", script)
	qt.Assert(t, qt.Equals(code, Code(1)))
	qt.Check(t, qt.StringContains(stderr, "line100"), qt.Commentf("tail omitted the last line: %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "line50")), qt.Commentf("tail of 3 quoted line50: %q", stderr))
	output, _ := splitLog(t, log)
	if lines := strings.Count(output, "\n"); lines != 100 {
		t.Errorf("log has %d lines, want 100", lines)
	}
}

// Neither of these has an exit status of its own, and inventing 1 for them
// would report "the gate failed" for something that never ran.
func TestRunReportsNotFoundAndSignalDistinctly(t *testing.T) {
	t.Parallel()

	t.Run("command that cannot be executed", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := runGateTest(t, "--log", tempLog(t), "gate-test-no-such-command")
		qt.Assert(t, qt.Equals(code, NotFound))
		qt.Check(t, qt.StringContains(stderr, "gate-test-no-such-command"))
	})

	t.Run("command killed by a signal", func(t *testing.T) {
		t.Parallel()
		_, _, code := runGateTest(t, "--log", tempLog(t), "sh", "-c", "kill -TERM $$")
		if want := Signaled(15); code != want {
			t.Fatalf("gate = %d, want %d for SIGTERM", code, want)
		}
	})
}

func TestRunUsageWithNoCommandAndNothingDetectable(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, ".gate.toml", detectNoCanon)
	t.Chdir(root)
	_, stderr, code := runGateTest(t)
	qt.Assert(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "no gates detected"))
}

func TestRunUsage(t *testing.T) {
	t.Parallel()

	t.Run("help", func(t *testing.T) {
		t.Parallel()
		for _, arg := range []string{"-h", "--help"} {
			stdout, stderr, code := runGateTest(t, arg)
			if code != Success || stdout != gateHelp || stderr != "" {
				t.Errorf("gate %s = %d, stdout %q, stderr %q", arg, code, stdout, stderr)
			}
		}
	})

	t.Run("unrecognized gate flag", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := runGateTest(t, "--nope", "true")
		qt.Assert(t, qt.Equals(code, InvalidUsage))
		qt.Check(t, qt.StringContains(stderr, "gate: "),
			qt.Commentf("usage error missing gate: prefix: %q", stderr))
		qt.Check(t, qt.Not(qt.StringContains(stderr, "error:")),
			qt.Commentf("usage error used error: prefix: %q", stderr))
	})

	t.Run("--tail wants a number", func(t *testing.T) {
		t.Parallel()
		_, _, code := runGateTest(t, "--tail", "many", "true")
		qt.Assert(t, qt.Equals(code, InvalidUsage))
	})

	// -- has to stop gate's own parsing, or a command whose first token
	// looks like a flag could never be run at all.
	t.Run("-- ends gate's flags", func(t *testing.T) {
		t.Parallel()
		stdout, _, code := runGateTest(t, "--log", tempLog(t), "--", "--version")
		qt.Assert(t, qt.Equals(code, NotFound), qt.Commentf("gate -- --version = %d, want %d (it is a command, not gate's flag)", code, NotFound))
		qt.Check(t, qt.Not(qt.StringContains(stdout, "v0.0.0-test")), qt.Commentf("gate answered --version itself after --: %q", stdout))
	})

	t.Run("--version before a command is gate's own", func(t *testing.T) {
		t.Parallel()
		stdout, _, code := runGateTest(t, "--version")
		qt.Assert(t, qt.Equals(code, Success))
		if !strings.HasPrefix(stdout, "gate v0.0.0-test ") {
			t.Errorf("stdout = %q, want it to name the tool and version", stdout)
		}
		qt.Check(t, qt.StringContains(stdout, "defaults:"))
	})
}

// --quiet is for callers that only care about the status, so a pass must
// print nothing at all while a failure still explains itself.
func TestRunQuietSuppressesOnlyThePassLine(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runGateTest(t, "--quiet", "--log", tempLog(t), "true")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(stdout, ""), qt.Commentf("a quiet pass wrote to stdout"))
	qt.Check(t, qt.Equals(stderr, ""), qt.Commentf("a quiet pass wrote to stderr"))

	stdout, stderr, code = runGateTest(t, "-q", "--log", tempLog(t), "true")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Equals(stdout, ""), qt.Commentf("-q pass wrote to stdout"))
	qt.Check(t, qt.Equals(stderr, ""), qt.Commentf("-q pass wrote to stderr"))

	_, stderr, code = runGateTest(t, "--quiet", "--log", tempLog(t), "sh", "-c", "echo bad >&2; exit 2")
	qt.Assert(t, qt.Equals(code, Code(2)))
	qt.Check(t, qt.StringContains(stderr, "bad"), qt.Commentf("quiet failure stayed silent: %q", stderr))
}

// detectNoCanon keeps a fixture's gate list exactly what the test named.
// `canon` on PATH would otherwise add a convention gate in every repository.
const detectNoCanon = "[detect]\nexclude = [\"canon\"]\n"

// gateProject writes a fixture whose .gate.toml declares the given commands as
// gates, in declaration order, and returns its root. The manifest is a Makefile
// with no recognised target, so detection finds the root and contributes
// nothing: the gates a case gets are exactly the ones it named.
func gateProject(t *testing.T, commands ...string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	var b strings.Builder
	b.WriteString(detectNoCanon + "\n")
	for i, command := range commands {
		fmt.Fprintf(&b, "[gates.g%d]\nrun = %q\n\n", i, command)
	}
	testutil.Write(t, root, ".gate.toml", b.String())
	return root
}

// Independent gates have no reason to wait for each other. Measured over 7
// days, back-to-back gate chains cost 7.93h sequentially against 5.57h if
// overlapped, so this is the single largest saving the tool offers.
func TestIndependentGatesOverlap(t *testing.T) {
	t.Parallel()

	// Each gate stamps its start and end. Overlapped, both starts precede both
	// ends; serialised, the second start follows the first end. The ordering
	// holds however slow the host is, which a wall-clock budget does not.
	marks := t.TempDir()
	gate := func(name string) string {
		return "date +%s%N > " + filepath.Join(marks, name+".start") + "; sleep 1; date +%s%N > " + filepath.Join(marks, name+".end")
	}
	root := gateProject(t, gate("a"), gate("b"))
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	stamp := func(file string) int64 {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(marks, file)))
		qt.Assert(t, qt.IsNil(err))
		n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		qt.Assert(t, qt.IsNil(err))
		return n
	}
	lastStart := max(stamp("a.start"), stamp("b.start"))
	firstEnd := min(stamp("a.end"), stamp("b.end"))
	qt.Check(t, qt.IsTrue(lastStart < firstEnd), qt.Commentf("the second gate started %dns after the first ended: they ran one after the other", lastStart-firstEnd))
}

// --jobs N (and top-level jobs = N) bound overlap: three independent gates
// with N=2 must never have three pid files in the active dir at once.
func TestJobsCapsConcurrency(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"0", "-1", "many"} {
		_, stderr, code := runGateTest(t, "--jobs", value, "--log", tempLog(t), "true")
		qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("--jobs %q = %d", value, code))
		qt.Check(t, qt.StringContains(stderr, "jobs"), qt.Commentf("stderr = %q", stderr))
	}

	bad := t.TempDir()
	testutil.Write(t, bad, ".gate.toml", "jobs = 0\n\n[gates.g0]\nrun = \"true\"\n")
	_, stderr, code := runGateTest(t, "-C", bad)
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("jobs = 0 = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.StringContains(stderr, "jobs"), qt.Commentf("stderr = %q", stderr))

	peak := func(t *testing.T, prefix string, args ...string) int {
		t.Helper()
		root := t.TempDir()
		qt.Assert(t, qt.IsNil(os.Mkdir(filepath.Join(root, "active"), 0o700)))
		qt.Assert(t, qt.IsNil(os.Mkdir(filepath.Join(root, "seen"), 0o700)))
		var b strings.Builder
		b.WriteString(prefix)
		for i := range 3 {
			run := fmt.Sprintf(`touch active/%[1]d; i=0; max=0; while [ "$i" -lt 40 ]; do n=$(ls -1 active | wc -l); n=$((n)); if [ "$n" -gt "$max" ]; then max=$n; fi; i=$((i+1)); done; echo "$max" > seen/%[1]d; rm -f active/%[1]d`, i)
			fmt.Fprintf(&b, "[gates.g%d]\nrun = %q\n\n", i, run)
		}
		testutil.Write(t, root, ".gate.toml", b.String())
		argv := append([]string{"-C", root}, args...)
		_, errBuf, code := runGateTest(t, argv...)
		if code != Success {
			t.Fatalf("gate = %d, stderr = %q", code, errBuf)
		}
		return peakSeen(t, filepath.Join(root, "seen"))
	}

	if n := peak(t, "", "--jobs", "2"); n > 2 {
		t.Errorf("--jobs 2 ran %d gates at once", n)
	}
	if n := peak(t, "", "-j", "2"); n > 2 {
		t.Errorf("-j 2 ran %d gates at once", n)
	}
	if n := peak(t, "jobs = 2\n\n"); n > 2 {
		t.Errorf("jobs = 2 ran %d gates at once", n)
	}
}

func TestGATEJOBSCapsConcurrency(t *testing.T) {
	t.Parallel()
	setenv(t, "GATE_JOBS", "0")
	_, stderr, code := runGateTest(t, "--log", tempLog(t), "true")
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("GATE_JOBS=0 = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.StringContains(stderr, "GATE_JOBS"), qt.Commentf("stderr = %q", stderr))

	setenv(t, "GATE_JOBS", "2")
	root := t.TempDir()
	qt.Assert(t, qt.IsNil(os.Mkdir(filepath.Join(root, "active"), 0o700)))
	qt.Assert(t, qt.IsNil(os.Mkdir(filepath.Join(root, "seen"), 0o700)))
	var b strings.Builder
	for i := range 3 {
		run := fmt.Sprintf(`touch active/%[1]d; i=0; max=0; while [ "$i" -lt 40 ]; do n=$(ls -1 active | wc -l); n=$((n)); if [ "$n" -gt "$max" ]; then max=$n; fi; i=$((i+1)); done; echo "$max" > seen/%[1]d; rm -f active/%[1]d`, i)
		fmt.Fprintf(&b, "[gates.g%d]\nrun = %q\n\n", i, run)
	}
	testutil.Write(t, root, ".gate.toml", b.String())
	_, errBuf, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", errBuf))
	if n := peakSeen(t, filepath.Join(root, "seen")); n > 2 {
		t.Errorf("GATE_JOBS=2 ran %d gates at once", n)
	}
}

func peakSeen(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	qt.Assert(t, qt.IsNil(err))
	peak := 0
	if len(ents) != 3 {
		t.Fatalf("seen files = %d, want 3", len(ents))
	}
	for _, ent := range ents {
		data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, ent.Name())))
		qt.Assert(t, qt.IsNil(err))
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		qt.Assert(t, qt.IsNil(err), qt.Commentf("seen %s = %q", ent.Name(), data))
		if n > peak {
			peak = n
		}
	}
	return peak
}

// A failing gate must not hide another gate's outcome: the whole reason to
// run them together is to learn everything wrong in one pass.
func TestEveryGateIsReportedAndTheFirstFailureWins(t *testing.T) {
	t.Parallel()

	root := gateProject(t,
		"echo first-problem >&2; exit 3",
		"echo second-problem >&2; exit 4")
	_, stderr, code := runGateTest(t, "-C", root)

	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("aggregate = %d, want 3 (the first gate named)", code))
	for _, want := range []string{"first-problem", "second-problem", "exit 3", "exit 4"} {
		qt.Check(t, qt.StringContains(stderr, want))
	}
}

// Concurrent gates finish in an order nobody controls, so the report is
// ordered by declaration instead -- otherwise the same run would print
// differently each time.
func TestReportFollowsDeclarationOrderNotFinishOrder(t *testing.T) {
	t.Parallel()

	root := gateProject(t, "sleep 0.05; exit 3", "exit 4")
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Not(qt.Equals(code, Success)), qt.Commentf("stderr = %q", stderr))
	slow := strings.Index(stderr, "exit 3  sleep")
	fast := strings.Index(stderr, "exit 4  exit 4")
	if slow < 0 || fast < 0 {
		t.Fatalf("stderr did not report both gates: %q", stderr)
	}
	if slow > fast {
		t.Errorf("report followed finish order, not declaration order: %q", stderr)
	}
}

// A log filename is how a directory of logs is read without opening them, so
// what the slug keeps and what it drops is pinned rather than incidental.
func TestSlug(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"plain command", []string{"true"}, "true"},
		// Separators and punctuation collapse to one dash each, and a run of
		// them is one dash, not one per byte.
		{"punctuation collapses", []string{"sh", "-c", "echo hello; echo world"}, "sh-c-echo-hello-echo-world"},
		// The resolved path detection puts in argv[0] would otherwise eat the
		// whole budget before reaching the command.
		{"resolved path drops its directory", []string{"/tmp/proj/node_modules/.bin/tsc", "--noEmit"}, "tsc-noEmit"},
		{"leading and trailing separators go", []string{"go", "test", "./...", "-race"}, "go-test-race"},
		// Nothing recognisable left is still a filename gate has to produce.
		{"nothing but separators", []string{"---", "...", "///"}, "gate"},
		// Multibyte runes are separators like any other byte the filename
		// cannot carry, so the budget below can never cut a rune in half.
		{"multibyte command", []string{"日本語", "テスト"}, "gate"},
		{"multibyte mid-argument", []string{"go", "test", "./日本/..."}, "go-test"},
		// Capped before the trim, so a command long enough to be cut mid-word
		// does not end in a dash.
		{"long command is capped", []string{"npx", "@biomejs/biome", "check", "--write", "--unsafe", "src/app", "--max-diagnostics=200"}, "npx-biomejs-biome-check-write-unsafe-src-app-max"},
		// This repository's windows gate must keep its vet half in the name.
		{"windows gate keeps vet", []string{"sh", "-c", "GOOS=windows go build ./... && GOOS=windows go vet ./..."}, "sh-c-GOOS-windows-go-build-GOOS-windows-go-vet"},
		{"no command at all", nil, "gate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := slug(tc.argv)
			qt.Assert(t, qt.Equals(got, tc.want))
			qt.Check(t, qt.IsTrue(len(got) <= slugBudget), qt.Commentf("slug %q is %d bytes", got, len(got)))
		})
	}
}

// Concurrent gates in one process share a pid, and two gates can reduce to
// the same slug -- so without a disambiguator they would overwrite each
// other's logs, losing exactly what this tool exists to keep.
//
// --timeout 0 is the flag that keeps the verdict line to its default shape:
// with a limit derived from this machine's load average, the line grows a
// "(timeout 4m0s)" note after the log path, and parsing the path off the end
// would read that note instead. The limit is a property of the host the suite
// happens to run on, so it is pinned rather than read.
func TestEachGateGetsItsOwnLog(t *testing.T) {
	t.Parallel()

	root := gateProject(t, "echo aaa", "echo bbb")
	stdout, stderr, code := runGateTest(t, "-C", root, "--timeout", "0")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	qt.Check(t, qt.StringContains(stdout, "gate: ok  2 gates  "), qt.Commentf("stdout = %q", stdout))
	// The per-gate log paths a green text run no longer lists come from --ndjson.
	recOut, recErr, recCode := runGateTest(t, "-C", root, "--timeout", "0", "--ndjson")
	qt.Assert(t, qt.Equals(recCode, Success), qt.Commentf("ndjson = %d, stderr = %q", recCode, recErr))
	logByName := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(recOut), "\n") {
		var g struct {
			Name string `json:"name"`
			Log  string `json:"log"`
		}
		qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(line), &g)), qt.Commentf("line = %q", line))
		logByName[g.Name] = g.Log
	}
	logs := []string{logByName["g0"], logByName["g1"]}
	if logs[0] == "" || logs[1] == "" {
		t.Fatalf("want a log per gate, got %q", recOut)
	}
	if logs[0] == logs[1] {
		t.Fatalf("both gates logged to %s", logs[0])
	}
	first, _ := splitLog(t, logs[0])
	second, _ := splitLog(t, logs[1])
	bodies := []string{first, second}
	if bodies[0] != "aaa\n" || bodies[1] != "bbb\n" {
		t.Errorf("logs = %q, want [\"aaa\\n\" \"bbb\\n\"]", bodies)
	}
}

// --serial is for gates that depend on each other. build-then-test is the
// third most common real chain and is not order-independent, so a failed
// build must stop the run rather than let the tests fail for a reason nobody
// needs to read.
func TestRunSerialStopsAtFirstFailure(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "second-ran")
	root := gateProject(t, "exit 5", "touch "+marker)
	_, stderr, code := runGateTest(t, "-C", root, "--serial")

	qt.Assert(t, qt.Equals(code, Code(5)))
	qt.Check(t, qt.IsFalse(exists(marker)), qt.Commentf("--serial ran the second gate after the first failed"))
	// Stopped, and said so. A gate the caller asked for that simply vanishes
	// from the output is indistinguishable from one that passed -- the same
	// reading doctor's ci-no-final-gate check exists to condemn.
	qt.Check(t, qt.StringContains(stderr, "SKIP"))
	qt.Check(t, qt.StringContains(stderr, "touch"),
		qt.Commentf("the second gate was dropped rather than named: %q", stderr))
	// A skipped gate has no verdict, so it must not move the exit status.
	qt.Check(t, qt.Equals(code, Code(5)), qt.Commentf("gate = %d, want the failing gate's own 5", code))
}

// Gates run concurrently unless something explicitly asked for order, so a
// failing build does NOT stop a test that never said it depended on one.
// Sharing a toolchain is not such a statement: measured, sequencing on that
// basis cost 24-42% of the wall clock and bought nothing.
func TestGatesRunConcurrentlyUnlessMarkedSerial(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\texit 5\n\ntest:\n\ttouch "+filepath.Join(root, "test-ran")+"\n")

	_, stderr, code := runGateTest(t, "-C", root)

	// 2 is make's own status for a failed recipe, not the recipe's 5 -- which
	// is the point: gate passes through what it ran, not what ran inside it.
	qt.Assert(t, qt.Equals(code, Code(2)), qt.Commentf("gate = %d, want make's own 2 -- stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "test-ran"))),
		qt.Commentf("the test gate was sequenced behind a build it never depended on: %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "SKIP")),
		qt.Commentf("a concurrent gate was reported as skipped: %q", stderr))
}

// --fail-fast (and top-level fail-fast = true) is the opt-in that a failure
// in one group interrupts every other group. The sleeper is declared first
// so a broken aggregate would report Interrupted instead of the exit 7.
func TestFailFastInterruptsOtherGroups(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		toml string
		args []string
	}{
		{name: "flag", args: []string{"--fail-fast"}},
		{name: "toml", toml: "fail-fast = true\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
			// fast fails only once slow is running, so slow is cancelled rather than never started.
			started := filepath.Join(root, "slow-started")
			testutil.Write(t, root, ".gate.toml", tc.toml+"[gates.slow]\nrun = \"touch "+started+" && sleep 10\"\n\n[gates.fast]\nrun = \"while [ ! -f "+started+" ]; do sleep 0.01; done; exit 7\"\n")
			args := append([]string{"-C", root, "--timeout", "0"}, tc.args...)
			_, stderr, code := runGateTest(t, args...)
			qt.Assert(t, qt.Equals(code, Code(7)), qt.Commentf("gate = %d, stderr = %q", code, stderr))
			qt.Check(t, qt.StringContains(stderr, "cancelled"), qt.Commentf("stderr = %q", stderr))
			qt.Check(t, qt.Not(qt.StringContains(stderr, "INTERRUPTED")), qt.Commentf("stderr = %q", stderr))
			qt.Check(t, qt.StringContains(stderr, "sleep 10"), qt.Commentf("stderr = %q", stderr))
			var interruptedLog string
			for line := range strings.SplitSeq(stderr, "\n") {
				if after, ok := strings.CutPrefix(line, "gate: partial log  "); ok {
					interruptedLog = after
					break
				}
			}
			qt.Assert(t, qt.Not(qt.Equals(interruptedLog, "")), qt.Commentf("no interrupted log in %q", stderr))
			_, trailer := splitLog(t, interruptedLog)
			qt.Check(t, qt.StringContains(trailer, "interrupted"))
		})
	}
}

// The other way a gate is stopped, and the one --serial does not cover: gates
// a project marked serial run in sequence inside one group, so a failure there
// stops the rest of that group while other groups carry on. Those gates were
// detected, listed, and then never ran -- reporting nothing about them is the
// gap this covers.
func TestGatesStoppedByAFailingGroupAreReportedAsSkipped(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// build first, per gateOrder, and the config is what puts them in one
	// group -- without it these two would run concurrently.
	testutil.Write(t, root, "Makefile", "build:\n\texit 5\n\ntest:\n\ttouch "+filepath.Join(root, "test-ran")+"\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"\n[gates.build]\nserial = true\n\n[gates.test]\nserial = true\n")

	_, stderr, code := runGateTest(t, "-C", root)

	qt.Assert(t, qt.Equals(code, Code(2)), qt.Commentf("gate = %d, want make's own 2 -- stderr = %q", code, stderr))
	qt.Check(t, qt.IsFalse(exists(filepath.Join(root, "test-ran"))), qt.Commentf("the test gate ran despite the build in its group failing"))
	qt.Check(t, qt.StringContains(stderr, "SKIP"))
	qt.Check(t, qt.StringContains(stderr, "make test"),
		qt.Commentf("the stopped gate was dropped rather than named: %q", stderr))
}

func TestRunSerialRunsEveryGateWhenAllPass(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "second-ran")
	root := gateProject(t, "true", "touch "+marker)
	stdout, stderr, code := runGateTest(t, "-C", root, "--serial")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("--serial skipped the second gate"))
	qt.Check(t, qt.StringContains(stdout, "gate: ok  2 gates  "), qt.Commentf("want one line for both gates, got %q", stdout))
}

// Detection puts the resolved path in argv, which execution needs and the
// one-line verdict does not. Both halves are asserted together: shortening
// the line is only safe while the full path survives where it answers a
// question -- the log trailer for what ran, --list for what will.
func TestResolvedPathIsShortenedOnTheVerdictLineOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bin := plantBin(t, root, "biome")
	plantBin(t, root, "tsc")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, "bun.lock", "")
	fakeBun(t, 0)
	logs := t.TempDir()
	setenv(t, "TMPDIR", logs)

	stdout, stderr, code := runGateTest(t, "-C", root, "run", "lint")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	// The verdict names the command, not the directory it was resolved from.
	qt.Check(t, qt.StringContains(stdout, "biome check ."), qt.Commentf("verdict does not name the command: %q", stdout))
	qt.Check(t, qt.Not(qt.StringContains(stdout, filepath.Dir(bin))), qt.Commentf("verdict carries the resolved directory: %q", stdout))

	// --list still answers "what exactly will run", so it keeps the path.
	listOut, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(listOut, bin), qt.Commentf("--list dropped the resolved path: %q", listOut))

	// The log is named for the command, and its trailer keeps the full path.
	entries, err := os.ReadDir(logDir(testEnv(t)))
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "biome-") {
			continue
		}
		found = true
		if body, err := os.ReadFile(filepath.Clean(filepath.Join(logDir(testEnv(t)), e.Name()))); err != nil {
			t.Fatal(err)
		} else if !strings.Contains(string(body), bin) {
			t.Errorf("log trailer dropped the resolved path: %q", body)
		}
	}
	if !found {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("no log named for the command; got %v", names)
	}
}

// --list is written for a person, so a program that reads it is broken by any
// cosmetic change to the layout. --json carries the same facts in a shape
// that cannot be reformatted out from under a consumer.
//
// The shape is asserted against a real detected project rather than a
// hand-built struct: a fixture exercises the resolved argv, the serial
// grouping, a source that survived the config merge, and a note. Every gate's
// argv is tied back to what --list shows for the same fixture, so the two
// listings cannot drift apart.
func TestJSONListingCarriesWhatListDoes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tsc := plantBin(t, root, "tsc")
	testutil.Write(t, root, "tsconfig.json", "{}")
	plantBin(t, root, "biome")
	plantBin(t, root, "bun")
	testutil.Write(t, root, "package.json", `{"name":"app","scripts":{"ci":"bun run typecheck && bun run lint"}}`)
	testutil.Write(t, root, "bun.lock", "")
	// typecheck and lint are declared serial, so they share one group while
	// the config-only gate runs as its own.
	testutil.Write(t, root, ".gate.toml",
		"[gates.typecheck]\nserial = true\n\n[gates.lint]\nserial = true\n\n[gates.e2e]\nrun = \"echo e2e\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate --json = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.Equals(stderr, ""), qt.Commentf("--json wrote to stderr: %q", stderr))
	qt.Check(t, qt.IsTrue(strings.HasPrefix(strings.TrimSpace(stdout), "{\n  \"schema\":")),
		qt.Commentf("--json must open with schema, got %q", stdout[:min(len(stdout), 80)]))

	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout is not JSON: %q", stdout))
	qt.Check(t, qt.Equals(got.Schema, jsonSchema))

	qt.Assert(t, qt.Equals(got.Root, root))
	qt.Assert(t, qt.DeepEquals(namesWithoutCanon(got.Gates), []string{"typecheck", "lint", "vuln", "e2e"}))

	typecheck := listedNamed(t, got.Gates, "typecheck")
	lint := listedNamed(t, got.Gates, "lint")
	e2e := listedNamed(t, got.Gates, "e2e")
	// Gates sharing a group run one after another; groups run concurrently.
	qt.Check(t, qt.Equals(typecheck.Group, lint.Group), qt.Commentf("the two serial gates were not grouped together"))
	qt.Check(t, qt.Not(qt.Equals(e2e.Group, typecheck.Group)), qt.Commentf("a gate that asked for no order joined the serial group"))
	qt.Check(t, qt.IsTrue(typecheck.Serial))
	qt.Check(t, qt.IsTrue(lint.Serial))
	qt.Check(t, qt.IsFalse(e2e.Serial))

	// The RESOLVED path is what execution uses, so it is what a consumer has
	// to be given.
	qt.Check(t, qt.DeepEquals(typecheck.Argv, []string{tsc, "--noEmit"}))
	// A gate's source survives the config merge, naming both where it was
	// detected and what changed it.
	qt.Check(t, qt.StringContains(typecheck.Source, "convention: node"))
	qt.Check(t, qt.StringContains(typecheck.Source, ".gate.toml"))

	qt.Check(t, qt.DeepEquals(got.Config, []string{filepath.Join(root, ".gate.toml")}))
	// A note is the record of a gate deliberately not created.
	qt.Assert(t, qt.Equals(len(got.Notes), 1), qt.Commentf("notes = %v", got.Notes))
	qt.Check(t, qt.StringContains(got.Notes[0], "scripts.ci"))

	// The tie to the text listing, in both directions: every gate's argv is
	// either the display itself or the shell invocation of it -- or, for a
	// gate that declares a summary, a command --list prints on its own `runs`
	// line instead. Every display is a line --list prints, whichever it is.
	listOut, _, _ := runGateTest(t, "-C", root, "--list")
	for _, g := range got.Gates {
		if strings.Join(g.Argv, " ") != g.Display {
			qt.Check(t, qt.DeepEquals(g.Argv, []string{"sh", "-c", g.Display}),
				qt.Commentf("%s: argv %q is neither the display nor a shell running it", g.Name, g.Argv))
		}
		qt.Check(t, qt.StringContains(listOut, g.Display),
			qt.Commentf("--list does not show %q", g.Display))
	}
}

// The fork bomb the header of this file warns about, made structurally
// impossible rather than documented. gate's own test gate is `make test`,
// which runs this suite, which calls Run -- so a bare Run that detected this
// project would run `make test` again, forever.
func TestGateRefusesToDetectAProjectItIsAlreadyRunning(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttouch ran\n")
	setenv(t, activeRootsVar, root)
	setenv(t, activeRunVar, "4242 /var/tmp/x.log")

	_, stderr, code := runGateTest(t, "-C", root)

	qt.Check(t, qt.StringContains(stderr, "pid 4242, log /var/tmp/x.log"))
	qt.Check(t, qt.StringContains(stderr, "make test"), qt.Commentf("detected gates not listed: %q", stderr))
	qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("gate = %d, want Fatal -- stderr = %q", code, stderr))
	qt.Check(t, qt.IsFalse(exists(filepath.Join(root, "ran"))), qt.Commentf("the gate ran despite the project already being in flight"))
	// Refusing without saying what to do instead is just a broken tool.
	qt.Check(t, qt.StringContains(stderr, "name the command instead"), qt.Commentf("refusal does not name the way out: %q", stderr))
}

// Only detection is refused. A gate that wraps a command -- including one in
// another project -- is not recursion, and breaking that would break the
// ordinary case of a project gate that calls gate.
func TestAnExplicitCommandStillRunsInsideAnActiveProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	setenv(t, activeRootsVar, root)

	log := tempLog(t)
	_, stderr, code := runGateTest(t, "-C", root, "--log", log, "touch", "marker")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "marker"))), qt.Commentf("a named command was refused inside an active project"))
}

// The mark has to reach the child, or nothing downstream can detect the loop.
func TestTheActiveProjectReachesTheChildEnvironment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "-C", root, "--log", log,
		"sh", "-c", "printf '%s' \"$"+activeRootsVar+"\"")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	output, _ := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, root), qt.Commentf("child did not see its project root in %s: %q", activeRootsVar, output))
}

// A configured dir is where the child runs, not the project it belongs to.
// Detect walks up from that cwd, so GATE_ACTIVE_ROOTS must still name the
// root or a nested `gate` re-enters the same project.
func TestActiveRootsIncludeTheProjectRootWhenTheGateRunsInASubdir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "empty-subdir")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.loop]\nrun = \"printenv GATE_ACTIVE_ROOTS\"\ndir = \"empty-subdir\"\n")
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "-C", root, "--log", log, "run", "loop")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	output, _ := splitLog(t, log)
	qt.Check(t, qt.IsTrue(slices.Contains(strings.Split(strings.TrimSuffix(output, "\n"), "\n"), root)),
		qt.Commentf("child = %q", output))
}

// Go's test cache keys on the PWD a test reads through os.Getwd, so a child that
// inherited gate's would miss the cache whenever gate started somewhere else.
func TestTheChildPWDIsItsOwnDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "-C", root, "--log", log, "env")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	output, _ := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, "PWD="+root+"\n"))
}

// CI-derived env can name GATE_ACTIVE_ROOTS; config cannot. The mark still
// has to win, or a workflow env on a bun run step that itself runs gate
// re-enters detection.
func TestGateEnvCannotOverrideActiveRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	log := tempLog(t)
	res := runOne(testCtx(t), gateSpec{
		argv: []string{"sh", "-c", "printf '%s' \"$" + activeRootsVar + "\""},
		dir:  root,
		env:  map[string]string{activeRootsVar: "/tmp/x"},
	}, options{logPath: log})
	qt.Assert(t, qt.Equals(res.code, Success), qt.Commentf("fatal = %v", res.fatalErr))
	output, _ := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, root), qt.Commentf("child = %q", output))
	qt.Check(t, qt.Not(qt.Equals(output, "/tmp/x")), qt.Commentf("child = %q", output))
}

// The doctor package is tested directly, but nothing exercised the command
// that renders it -- so the output a user actually sees, and the promise that
// advice never fails the build, were both unverified.
func TestDoctorRendersFindingsAndNeverFailsTheBuild(t *testing.T) {
	t.Parallel()

	// A workflow with an aggregating gate but no govulncheck, with one pin
	// behind its sibling: the CI gap and the stale pin, which
	// between them exercise every field of the rendering. The assertions name
	// the finding they want rather than counting them, so a new check does
	// not fail a test about the renderer.
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	qt.Assert(t, qt.IsNil(os.MkdirAll(wf, 0o750)))
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	testutil.Write(t, wf, "ci.yml", "jobs:\n  a:\n    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-go@v1.7\n      - uses: Rethunk-Tech/gh-actions/setup-go@v1.9\n")

	stdout, stderr, code := runGateTest(t, "-C", dir, "doctor")

	// Advice that failed the build would stop being advice.
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("doctor = %d, want 0 -- stderr = %q", code, stderr))
	qt.Check(t, qt.StringContains(stdout, "ci-govulncheck-off"), qt.Commentf("doctor did not report the CI gap: %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "actions-stale-ref"), qt.Commentf("doctor did not report the stale pin: %q", stdout))
	// Every finding carries what, why and fix; a check that cannot say why it
	// fired is a preference, and the renderer is what makes that visible.
	for _, field := range []string{"what", "why", "fix", "[warn]"} {
		qt.Check(t, qt.StringContains(stdout, field))
	}

	// And a project with nothing to say says so, rather than printing nothing.
	clean := t.TempDir()
	stdout, _, code = runGateTest(t, "-C", clean, "doctor")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "nothing to suggest"), qt.Commentf("silence instead of an answer: %q", stdout))
}

// --json doctor answers the same question the text form does, so it must not
// fail where the text form succeeds. Collecting the warnings array must not
// re-enter the run: inside a project gate that re-entry is refused as
// recursion -- a refusal the warnings array has no business turning into a
// fatal status.
func TestDoctorJSONSucceedsInsideAProjectGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "go.mod", "module demo\n\ngo 1.26\n")
	testutil.Write(t, dir, ".github/workflows/ci.yml", "jobs:\n  scan:\n    steps:\n      - run: osv-scanner --lockfile=bun.lock\n      - run: go test ./...\n")
	resolved, err := filepath.EvalSymlinks(dir)
	qt.Assert(t, qt.IsNil(err))
	setenv(t, activeRootsVar, resolved)

	_, textErr, textCode := runGateTest(t, "-C", dir, "doctor")
	qt.Assert(t, qt.Equals(textCode, Success), qt.Commentf("stderr = %q", textErr))

	out, stderr, code := runGateTest(t, "-C", dir, "--json", "doctor")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("--json doctor failed where text doctor passed: %q", stderr))
	var doc struct {
		Findings []reportedFinding `json:"findings"`
		Warnings []string          `json:"warnings"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(out), &doc)), qt.Commentf("stdout = %q", out))
	qt.Check(t, qt.Not(qt.HasLen(doc.Findings, 0)))
	qt.Assert(t, qt.HasLen(doc.Warnings, 1), qt.Commentf("warnings = %q", doc.Warnings))
	qt.Check(t, qt.StringContains(doc.Warnings[0], "no gate runs osv-scanner"))
}

// Gate names are reached through `run` and nowhere else. A bare role word is
// the caller's command like any other, which is what makes one rule cover
// every gate name rather than six of them.
func TestOnlyRunSelectsGatesAndABareRoleIsTheProgram(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttouch "+filepath.Join(root, "test-ran")+"\n"+
		"lint:\n\ttouch "+filepath.Join(root, "lint-ran")+"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "run", "test")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate run test = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "test-ran"))), qt.Commentf("gate run test did not run the project's test gate"))
	// One name selects one gate, not the whole project.
	qt.Check(t, qt.IsFalse(exists(filepath.Join(root, "lint-ran"))), qt.Commentf("gate run test ran the lint gate too"))
	qt.Check(t, qt.StringContains(stdout, "make test"), qt.Commentf("verdict does not name the selected gate: %q", stdout))

	// The word itself is not gate's. /usr/bin/test with no arguments evaluates
	// the empty expression and exits 1, and it must reach it without needing
	// `--` at all. The sentinel from above has to go first, or the check below
	// would pass on a file the earlier phase wrote.
	qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(root, "test-ran"))))
	_, _, code = runGateTest(t, "-C", root, "--log", tempLog(t), "test")
	qt.Check(t, qt.Equals(code, Code(1)), qt.Commentf("gate test = %d, want the program's own 1", code))
	qt.Check(t, qt.IsFalse(exists(filepath.Join(root, "test-ran"))),
		qt.Commentf("a bare role word was still diverted to the project's gate"))
}

// A gate's name is not always a role: config declares gates detection could
// never infer, and those had no spelling that ran them -- naming one ran a
// program of that name instead, so the only way to reach it was to run the
// whole project. `run` names gates explicitly, which is also why it can take
// names that would be ambiguous bare.
func TestRunNamesGatesIncludingTheOnesOnlyConfigKnows(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ran := func(name string) string { return filepath.Join(root, name+"-ran") }
	testutil.Write(t, root, "Makefile", "test:\n\ttouch "+ran("test")+"\n")
	testutil.Write(t, root, ".gate.toml", "[gates.e2e]\nrun = \"touch "+ran("e2e")+"\"\n")
	// Remove any sentinel from an earlier step so a pass cannot occur without
	// the gate having run.
	reset := func(names ...string) {
		t.Helper()
		for _, n := range names {
			qt.Assert(t, qt.IsNil(os.Remove(ran(n))))
		}
	}

	// The bug: e2e is a real gate of this project and nothing could run it.
	_, stderr, code := runGateTest(t, "-C", root, "run", "e2e")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate run e2e = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(ran("e2e"))), qt.Commentf("the config-declared gate did not run"))
	qt.Check(t, qt.IsFalse(exists(ran("test"))), qt.Commentf("naming one gate ran another"))

	// Several names select several gates.
	reset("e2e")
	_, stderr, code = runGateTest(t, "-C", root, "run", "test", "e2e")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate run test e2e = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(ran("test")) && exists(ran("e2e"))),
		qt.Commentf("two names did not select two gates"))

	// One unknown name fails the whole run and leaves nothing run. Running the
	// subset that matched would report a pass covering a gate that never ran.
	reset("test", "e2e")
	_, stderr, code = runGateTest(t, "-C", root, "run", "test", "nosuch")
	qt.Assert(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "nosuch"), qt.Commentf("stderr does not name what was missing: %q", stderr))
	qt.Check(t, qt.IsFalse(exists(ran("test"))), qt.Commentf("a partly-resolvable selection still ran a gate"))

	// `run` takes arguments, unlike every other word gate claims, so the escape
	// matters more here rather than less: this must reach a program, not gate's
	// own usage error.
	_, stderr, code = runGateTest(t, "-C", root, "--log", tempLog(t), "--", "run")
	qt.Check(t, qt.Not(qt.Equals(code, InvalidUsage)),
		qt.Commentf("`gate -- run` was still treated as gate's own word: %q", stderr))
}

// Refusing rather than falling through matters most exactly here: the caller
// is least sure what the project has, which is where silently running
// /usr/bin/test would be worst.
func TestANamedGateThatDoesNotExistRefusesRatherThanRunningAProgram(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "lint:\n\ttrue\n")

	_, stderr, code := runGateTest(t, "-C", root, "run", "test")
	qt.Assert(t, qt.Equals(code, InvalidUsage), qt.Commentf("gate run test = %d, want InvalidUsage -- stderr = %q", code, stderr))
	qt.Check(t, qt.StringContains(stderr, root), qt.Commentf("refusal does not name the project: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate -- test"), qt.Commentf("refusal does not name the escape: %q", stderr))
}

// A terminal signals the foreground process group, which is gate's, while
// every child sits in its own so a timeout can kill the whole tree. Unhandled,
// that leaves the child running after gate exits and its log unfinished --
// both invariants broken at once.
//
// Run takes its context from the caller, so cancelling it here exercises
// everything except the handler in main.
func TestAnInterruptedGateIsStoppedNotFailedAndKeepsItsLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "child-started")
	log := tempLog(t)

	ctx, cancel := context.WithCancel(testCtx(t))
	// The background child's pid is the proof: asserting on a file it writes
	// after a sleep races the cancel under load.
	script := "echo before-the-interrupt; sleep 30 & echo $! > " + started + ".tmp && mv " +
		started + ".tmp " + started + "; wait"

	var out, errBuf bytes.Buffer
	done := make(chan Code, 1)
	go func() {
		done <- Run(ctx, "v0.0.0-test", []string{
			"--timeout", "0", "--log", log,
			"sh", "-c", script,
		}, &out, &errBuf)
	}()

	waitFor(t, started)
	cancel()

	code := <-done
	stderr := errBuf.String()

	qt.Assert(t, qt.Equals(code, Interrupted), qt.Commentf("gate = %d, want %d (128+SIGINT) -- stderr = %q", code, Interrupted, stderr))
	// Stopped, not judged. 137 would be the SIGKILL gate itself sent.
	qt.Check(t, qt.StringContains(stderr, "INTERRUPTED"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "FAIL")),
		qt.Commentf("an interrupt was reported as a failure: %q", stderr))

	qt.Assert(t, qt.IsTrue(exists(started)), qt.Commentf("the background child never ran, so nothing here is proven"))
	raw, err := os.ReadFile(started) //nolint:gosec // path under t.TempDir()
	qt.Assert(t, qt.IsNil(err))
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	qt.Assert(t, qt.IsNil(err))
	// Run has returned, so the group is already signalled; allow the kernel
	// to finish tearing the process down.
	gone := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if processGone(pid) {
			gone = true
			break
		}
	}
	qt.Check(t, qt.IsTrue(gone), qt.Commentf("a process spawned by the gate survived the interrupt"))

	// The log is the guarantee: an interrupted run still finishes its file.
	output, trailer := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, "before-the-interrupt"), qt.Commentf("log lost what the command wrote: %q", output))
	qt.Check(t, qt.StringContains(trailer, "interrupted"))
}

// Gates the interrupt stopped from starting are reported as not run, and say
// why -- "an earlier gate failed" would be false.
func TestGatesNotStartedWhenInterruptedSayTheRunWasInterrupted(t *testing.T) {
	t.Parallel()

	root := gateProject(t, "sleep 10", "true")
	ctx, cancel := context.WithCancel(testCtx(t))
	var out, errBuf bytes.Buffer
	done := make(chan Code, 1)
	go func() {
		done <- Run(ctx, "v0.0.0-test",
			[]string{"-C", root, "--serial", "--timeout", "0"}, &out, &errBuf)
	}()

	time.Sleep(40 * time.Millisecond)
	cancel()
	<-done

	stderr := errBuf.String()
	qt.Check(t, qt.StringContains(stderr, "SKIP"))
	qt.Check(t, qt.StringContains(stderr, "interrupted"),
		qt.Commentf("the gate that never started did not say why: %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "an earlier gate failed")), qt.Commentf("an interrupted run blamed a failing gate: %q", stderr))
}

// The conflict is reported on every invocation until someone acts, so it has
// to say what acting looks like. Nothing silences it: choosing quietly
// between two stated intents is the behaviour this exists to prevent.
func TestAShadowWarningNamesItsFixOnceAndCannotBeSilenced(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	// Written the way biome formats it: a package.json also attracts the
	// convention lint gate on a machine that has biome, and a fixture that
	// fails formatting would fail this test for an unrelated reason.
	testutil.Write(t, root, "package.json", "{\n\t\"scripts\": {\n\t\t\"test\": \"vitest run\"\n\t}\n}\n")
	testutil.Write(t, root, "bun.lock", "")
	fakeBun(t, 0)
	plantBin(t, root, "tsc")

	// --quiet governs the pass line, not a disagreement about what to run.
	_, stderr, code := runGateTest(t, "-C", root, "--quiet")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.StringContains(stderr, "declared twice"), qt.Commentf("--quiet silenced a conflict: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "remove one of the declarations"), qt.Commentf("the warning does not say how to finish: %q", stderr))
	// Once per run. The whole point of this tool is that output stays small,
	// and this one repeats forever until the project changes.
	if n := strings.Count(stderr, "remove one of the declarations"); n != 1 {
		t.Errorf("the fix was printed %d times, want once", n)
	}
}

// Config adds and overrides; it never replaces. A file that mentions one gate
// must leave the rest of detection intact, or a single override would quietly
// become the whole gate list.
func TestConfigCannotRemoveADetectedGate(t *testing.T) {
	t.Parallel()
	root := timeoutProject(t, "[gates.test]\nserial = true\n")
	testutil.Write(t, root, "Makefile", "test:\n\ttouch "+filepath.Join(root, "test-ran")+"\n"+
		"lint:\n\ttouch "+filepath.Join(root, "lint-ran")+"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "test-ran"))))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "lint-ran"))),
		qt.Commentf("a config entry for one gate removed another"))
}

// Config is found from the DETECTED project root, which is what makes -C pick
// up the other project's settings rather than the caller's.
func TestConfigComesFromTheProjectNotTheCaller(t *testing.T) {
	t.Parallel()
	other := timeoutProject(t, "[gates.e2e]\nrun = \"true\"\n")
	testutil.Write(t, other, "Makefile", "test:\n\ttrue\n")

	stdout, stderr, code := runGateTest(t, "-C", other, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "e2e"),
		qt.Commentf("the other project's config was not read: %q", stdout))
	// --list exists to answer "why is this running", so a config-supplied
	// gate has to name the file that supplied it.
	qt.Check(t, qt.StringContains(stdout, ".gate.toml"))
}

// An unparseable file refuses rather than falling back to defaults, and the
// refusal is a usage error rather than a failing gate.
func TestABrokenConfigRefusesInsteadOfIgnoringItself(t *testing.T) {
	t.Parallel()
	root := timeoutProject(t, "[gates.test]\ntimout = \"10m\"\n")
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "timout"))
}

// The conflict warning fires on every invocation until someone acts, and the
// only way to finish it short of editing a manifest is to say which command
// wins. A config `run` is a third declaration and the most local one, so it
// settles the disagreement -- and the settlement is visible, not a mute.
func TestAConfigRunSettlesAShadowConflict(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, "package.json", "{\n\t\"scripts\": {\n\t\t\"test\": \"vitest run\"\n\t}\n}\n")
	testutil.Write(t, root, "bun.lock", "")
	fakeBun(t, 0)
	plantBin(t, root, "tsc")

	// Unresolved, it warns.
	_, stderr, code := runGateTest(t, "-C", root, "--quiet")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Assert(t, qt.StringContains(stderr, "declared twice"))

	// Settled, it does not -- and --list names the file that settled it,
	// rather than the conflict simply disappearing.
	testutil.Write(t, root, ".gate.toml", "[gates.test]\nrun = \"true\"\n")
	_, stderr, code = runGateTest(t, "-C", root, "--quiet")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "declared twice")),
		qt.Commentf("the conflict was still reported after being settled: %q", stderr))

	stdout, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(stdout, ".gate.toml"),
		qt.Commentf("--list does not name what settled it: %q", stdout))
}

// Detection notes a role it left empty for want of a tool, but configuration
// can fill that role, and a listing naming the configured gate beside a note
// that the role is skipped contradicts itself.
func TestAConfiguredGateWithdrawsTheSkipNoteForItsRole(t *testing.T) {
	t.Parallel()
	// Not parallel: PATH is emptied so the machine's own cargo-audit and
	// shellcheck cannot decide whether the notes exist.
	setenv(t, "PATH", filepath.Join(t.TempDir(), "no-such-bin"))

	for _, tc := range []struct{ role, note string }{
		{"vuln", "cargo-audit not installed"},
		{"shell", "shellcheck not installed"},
	} {
		t.Run(tc.role, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.Write(t, root, "Cargo.toml", "[package]\nname = \"demo\"\n")
			testutil.Write(t, root, "build.sh", "#!/bin/sh\n")

			stdout, _, _ := runGateTest(t, "-C", root, "--list")
			qt.Check(t, qt.StringContains(stdout, tc.note),
				qt.Commentf("nothing supplies the %s gate and nothing says so", tc.role))

			testutil.Write(t, root, ".gate.toml", "[gates."+tc.role+"]\nrun = \"true\"\n")
			stdout, _, _ = runGateTest(t, "-C", root, "--list")
			qt.Check(t, qt.StringContains(stdout, "gates."+tc.role))
			qt.Check(t, qt.Not(qt.StringContains(stdout, tc.note)),
				qt.Commentf("the configured %s gate is listed and reported skipped: %q", tc.role, stdout))
		})
	}
}

// One path cannot hold several gates' logs, and silently sharing it would
// destroy every gate's output but the last.
func TestRunLogWithSeveralGatesIsRefused(t *testing.T) {
	t.Parallel()
	root := gateProject(t, "true", ":")
	_, stderr, code := runGateTest(t, "-C", root, "--log", tempLog(t))
	qt.Assert(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "--log names a single file"))
}

// --list is the trust escape hatch for detection: a tool that picks commands
// on your behalf and cannot show its working is one you end up fighting. It
// must name what it chose, where that came from, and what it ignored -- and
// must run nothing at all.
func TestListShowsChosenAndShadowedAndRunsNothing(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "SHOULD-NOT-EXIST")
	testutil.Write(t, dir, "Makefile", "test:\n\ttouch "+marker+"\n")
	testutil.Write(t, dir, "package.json", `{"scripts":{"test":"vitest run"}}`)
	testutil.Write(t, dir, "bun.lock", "")
	// supabase/ is found and deliberately not turned into a gate, which
	// --list has to say: silence there reads as "nothing to report" rather
	// than "a decision was made".
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(dir, "supabase"), 0o750)))
	t.Chdir(dir)

	stdout, stderr, code := runGateTest(t, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate --list = %d, stderr = %q", code, stderr))
	for _, want := range []string{"make test", "Makefile target test", "shadows", "vitest run", "note: supabase"} {
		qt.Check(t, qt.StringContains(stdout, want))
	}
	qt.Assert(t, qt.IsFalse(exists(marker)), qt.Commentf("--list executed a gate"))
}

// Logs hold whatever the command printed, which can include tokens and
// connection strings, so log directories and files must be private. The modes
// are asserted rather than assumed.
func TestLogsArePrivate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	setenv(t, "TMPDIR", dir)

	stdout, stderr, code := runGateTest(t, "echo", "secret-ish")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	gateDir := logDir(testEnv(t))
	info, err := os.Stat(gateDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("log directory mode = %o, want 700", perm)
	}

	fields := strings.Fields(strings.TrimSpace(stdout))
	logPath := fields[len(fields)-1]
	logInfo, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := logInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("log mode = %o, want 600", perm)
	}
}

// MkdirAll leaves an existing directory's mode alone, so a looser one has to
// be tightened rather than accepted. Logs can hold tokens.
func TestExistingLooseLogDirectoryIsTightened(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	setenv(t, "TMPDIR", dir)
	gateDir := logDir(testEnv(t))
	qt.Assert(t, qt.IsNil(os.MkdirAll(gateDir, 0o750)))

	_, stderr, code := runGateTest(t, "true")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	info, err := os.Stat(gateDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("pre-existing log directory left at %o, want 700", perm)
	}
}

// gate's own log directory is created on use, however deep it sits.
func TestAMissingLogDirectoryIsCreated(t *testing.T) {
	t.Parallel()
	setenv(t, "TMPDIR", filepath.Join(t.TempDir(), "does", "not", "exist", "yet"))
	_, stderr, code := runGateTest(t, "true")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
}

// A killed gate must never read as a failed one. 124 is timeout(1)'s status
// and is not something the command could have returned itself, so a caller
// branching on it can tell "slower than the limit" from "broken".
func TestTimeoutReportsKilledNotFailed(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "--timeout", "50ms", "--log", log,
		"sh", "-c", "echo before-the-kill; sleep 10")

	qt.Assert(t, qt.Equals(code, TimedOut))
	qt.Check(t, qt.StringContains(stderr, "TIMEOUT"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "FAIL")),
		qt.Commentf("a kill was reported as a failure: %q", stderr))

	// Whatever the command managed to write before the kill is still the
	// log's job to keep.
	output, trailer := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, "before-the-kill"), qt.Commentf("log lost output written before the kill: %q", output))
	// The trailer must not claim an exit status the command never produced.
	qt.Check(t, qt.StringContains(trailer, "killed on timeout"))
}

// A gate can fail twice over: the command timed out AND gate could not finish
// the log. The two components that speak about that run -- the reported
// verdict and the trailer written into the log -- must name the same thing,
// or the exit status and the log tell different stories about one run.
//
// The precedence lives on gateResult.outcome: what happened to the command
// outranks what happened to gate's own log, and the log failure is reported
// beside the verdict rather than in place of it.
func TestALogFailureNeverMasksWhatHappenedToTheCommand(t *testing.T) {
	t.Parallel()
	res := gateResult{
		spec:     gateSpec{argv: []string{"sleep", "10"}, display: "sleep 10", timeout: 50 * time.Millisecond},
		code:     TimedOut,
		started:  true,
		timedOut: true,
		tracker:  newLineTracker(defaultTail),
		logPath:  "/dev/full",
		fatalErr: errors.New("log /dev/full may be incomplete: no space left on device"),
	}

	var out, errBuf bytes.Buffer
	code := report([]gateResult{res}, options{tail: defaultTail}, &out, &errBuf)

	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("stderr = %q", errBuf.String()))
	qt.Check(t, qt.StringContains(errBuf.String(), "TIMEOUT"),
		qt.Commentf("the timeout went unreported: %q", errBuf.String()))
	// Losing a log is the one failure nobody would otherwise notice, so it is
	// still said out loud alongside the verdict.
	qt.Check(t, qt.StringContains(errBuf.String(), "may be incomplete"))

	var trailer bytes.Buffer
	qt.Assert(t, qt.IsNil(writeTrailer(&trailer, res, false)))
	qt.Check(t, qt.StringContains(trailer.String(), "killed on timeout"),
		qt.Commentf("the trailer disagrees with the reported verdict: %q", trailer.String()))
}

// The other half of the same precedence: with no verdict of the command's own
// to defer to, gate's own failure is the status.
func TestALogFailureIsTheVerdictWhenTheCommandHasNone(t *testing.T) {
	t.Parallel()
	broken := errors.New("cannot create log /nowhere/gate.log: permission denied")
	spec := gateSpec{argv: []string{"true"}, display: "true"}

	for _, tc := range []struct {
		name string
		res  gateResult
	}{
		// A log that could not be created: nothing ever ran.
		{"log never opened", gateResult{spec: spec, fatalErr: broken}},
		// A command that passed, whose log was then lost. The gate passed and
		// the run still fails, because a silent lost log is worse.
		{"passed but log lost", gateResult{spec: spec, started: true, fatalErr: broken, tracker: newLineTracker(0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errBuf bytes.Buffer
			code := report([]gateResult{tc.res}, options{tail: defaultTail}, &out, &errBuf)
			qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("stderr = %q", errBuf.String()))
			qt.Check(t, qt.StringContains(errBuf.String(), "cannot create log"))
		})
	}
}

// lenientWriter is what the full-disk invariant rests on: a failing log write
// must still report success to the copy, because io.MultiWriter stops at the
// first writer that fails and the copy feeding the command's pipe would then
// abort -- the command dying of SIGPIPE and changing the verdict. Nothing
// else in the suite makes Write fail, so a regression to returning err here
// would restore exactly the failure the type exists to prevent.
type failingWriter struct{ calls int }

func (f *failingWriter) Write([]byte) (int, error) {
	f.calls++
	return 0, errors.New("no space left on device")
}

func TestLenientWriterSwallowsAWriteError(t *testing.T) {
	t.Parallel()
	failing := &failingWriter{}
	l := &lenientWriter{w: failing}

	p := []byte("some output\n")
	n, err := l.Write(p)
	qt.Check(t, qt.Equals(n, len(p)))
	qt.Check(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNotNil(l.err))
	qt.Check(t, qt.StringContains(l.err.Error(), "no space left"))

	// One failure is remembered, not repeated: a command that keeps writing
	// must not keep hammering a disk that is already full.
	_, err = l.Write(p)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(failing.calls, 1))
}

func TestGateInsideItsTimeoutIsUnaffected(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--timeout", "30s", "--log", tempLog(t), "true")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
}

func TestTimeoutZeroDisablesTheLimit(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--timeout", "0", "--log", tempLog(t),
		"sh", "-c", "sleep 0.05")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
}

// Killing only the direct child leaves whatever it spawned still running --
// a test runner's workers keep holding their port, and the next run fails
// for a reason that has nothing to do with the code.
func TestTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "child-started")
	orphan := filepath.Join(dir, "orphan-survived")
	release := filepath.Join(dir, "release")
	// A failed assert skips the release below; a survivor would then poll a deleted directory forever.
	// Cleanups run last-in first-out, so this one runs before TempDir removes the directory.
	t.Cleanup(func() {
		if !t.Failed() || os.WriteFile(release, nil, 0o600) != nil {
			return
		}
		for deadline := time.Now().Add(2 * time.Second); !exists(orphan) && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
		}
	})

	// The subshell outlives its parent's kill unless the whole group is
	// signalled. It marks its own start immediately, so a subshell that never
	// ran cannot be mistaken for one that was killed -- without that, this
	// test passes whether or not the kill works. It runs in the foreground
	// because sh starts a background job with SIGINT ignored. A survivor
	// writes the orphan file only once the test releases it, so how late the
	// kill lands under load cannot make a killed child look like a survivor.
	script := "(touch " + started + "; while [ ! -e " + release + " ]; do sleep 0.05; done; touch " + orphan + "); sleep 10"
	_, _, code := runGateTest(t, "--timeout", "1s", "--log", tempLog(t), "sh", "-c", script)
	qt.Assert(t, qt.Equals(code, TimedOut))
	qt.Assert(t, qt.IsTrue(exists(started)), qt.Commentf("the background child never ran, so nothing here is proven"))

	qt.Assert(t, qt.IsNil(os.WriteFile(release, nil, 0o600)))
	time.Sleep(500 * time.Millisecond)
	qt.Check(t, qt.IsFalse(exists(orphan)), qt.Commentf("a process spawned by the gate survived the timeout kill"))
}

func TestTimeoutWantsADuration(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--timeout", "soon", "true")
	qt.Assert(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "duration"))
}

// timeoutProject writes a fixture whose .gate.toml is the given body. The
// Makefile declares no recognised target, so the gates are exactly the ones
// the body names until a caller writes a Makefile of its own over it.
func timeoutProject(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"\n"+body)
	return root
}

// One slow gate in a project of fast ones is the case --timeout is the wrong
// shape for: raising it for the run raises it for everything.
func TestAGatesOwnTimeoutBoundsIt(t *testing.T) {
	t.Parallel()
	root := timeoutProject(t, "[gates.slow]\nrun = \"sleep 10\"\ntimeout = \"50ms\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	// The gate's own limit, not the default, is what the report names.
	qt.Check(t, qt.StringContains(stderr, "TIMEOUT after 50ms"))
}

// An absent key and a deliberate 0 mean opposite things, and the difference
// has to survive all the way to the runner: inherit the limit, versus run with
// none. It is per gate, so the sibling keeps its own.
func TestAGateTimeoutOfZeroDisablesTheLimitForThatGateAlone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	finished := filepath.Join(root, "unbounded-finished")
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.bounded]\nrun = \"sleep 10\"\ntimeout = \"50ms\"\n\n"+
		"[gates.unbounded]\nrun = \"sleep 0.1; touch "+finished+"\"\ntimeout = \"0\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.StringContains(stderr, "TIMEOUT after 50ms"))
	// It outlived the sibling's limit by a wide margin, so a limit that leaked
	// across gates would have killed it.
	qt.Check(t, qt.IsTrue(exists(finished)),
		qt.Commentf("a gate with timeout = 0 was killed anyway: %q", stderr))
}

// Flags are the most local statement of intent, so --timeout beats a gate's
// own key -- in both directions, which is why the file is proven to bite first.
func TestTheTimeoutFlagBeatsAGatesOwnTimeout(t *testing.T) {
	t.Parallel()
	root := timeoutProject(t, "[gates.slow]\nrun = \"sleep 0.08\"\ntimeout = \"20ms\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("the file's own timeout did not fire: %d, %q", code, stderr))

	_, stderr, code = runGateTest(t, "-C", root, "--timeout", "0")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("the flag did not lift the file's timeout: %d, %q", code, stderr))
}

// A duration that cannot be read refuses the file, the same as a misspelled
// key: falling back to the default would run the gate under a limit its author
// deliberately changed, and say nothing.
func TestAMalformedGateTimeoutRefusesTheFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ran := filepath.Join(root, "test-ran")
	testutil.Write(t, root, "Makefile", "test:\n\ttouch "+ran+"\n")
	testutil.Write(t, root, ".gate.toml", "[gates.test]\ntimeout = \"soon\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	for _, want := range []string{"gates.test.timeout", "soon", "duration"} {
		qt.Check(t, qt.StringContains(stderr, want))
	}
	// Refused, not ignored: nothing ran under a limit nobody chose.
	qt.Check(t, qt.IsFalse(exists(ran)), qt.Commentf("a gate ran despite an unusable config"))
}

// -C runs the command in that directory. Proven by a marker the gate writes
// into its own working directory, rather than by parsing `pwd` output.
func TestChdirRunsTheCommandThere(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	_, stderr, code := runGateTest(t, "-C", dir, "--log", tempLog(t), "touch", "marker")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(dir, "marker"))), qt.Commentf("command did not run in the -C directory"))
}

// Detection walks UP to the project root, so a detected gate that ran in the
// caller's directory would work only when you stood exactly at the root. A
// detected gate must run where the project's commands actually work.
func TestDetectedGatesRunAtTheProjectRootNotTheCallerDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttouch ran-at-root\n")
	sub := filepath.Join(root, "deep", "inside")
	qt.Assert(t, qt.IsNil(os.MkdirAll(sub, 0o750)))

	// -C points inside the project; detection walks up to the root.
	_, stderr, code := runGateTest(t, "-C", sub)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q -- a detected gate ran where its Makefile is not", code, stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "ran-at-root"))), qt.Commentf("detected gate did not run at the project root"))
}

// git's own accumulation rules, by way of rgit's -C. A second dialect of one
// flag would be worse than no flag.
func TestChdirRepeatsAccumulateAndAbsoluteResets(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	qt.Assert(t, qt.IsNil(os.MkdirAll(nested, 0o750)))
	other := t.TempDir()

	t.Run("relative repeats join", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := runGateTest(t, "-C", root, "-C", "a", "-C", "b",
			"--log", tempLog(t), "touch", "joined")
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
		qt.Check(t, qt.IsTrue(exists(filepath.Join(nested, "joined"))), qt.Commentf("-C a -C b did not resolve to a/b"))
	})

	t.Run("absolute resets", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := runGateTest(t, "-C", root, "-C", other,
			"--log", tempLog(t), "touch", "reset")
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
		qt.Check(t, qt.IsTrue(exists(filepath.Join(other, "reset"))), qt.Commentf("an absolute -C did not reset the accumulated path"))
	})

	t.Run("empty is a no-op", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := runGateTest(t, "-C", root, "-C", "",
			"--log", tempLog(t), "touch", "noop")
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
		qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "noop"))), qt.Commentf(`-C "" was not a no-op`))
	})
}

// A malformed -C is the caller's mistake; a directory that is not there is the
// system's. Collapsing them into one status would lose which happened.
func TestChdirRefusalsUseDistinctCodes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		args []string
		want Code
	}{
		{"glued spelling", []string{"-Cwherever", "true"}, InvalidUsage},
		{"no directory given", []string{"-C"}, InvalidUsage},
		{"directory absent", []string{"-C", filepath.Join(t.TempDir(), "nope"), "true"}, Fatal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, stderr, code := runGateTest(t, tc.args...)
			if code != tc.want {
				t.Fatalf("gate %v = %d, want %d (stderr %q)", tc.args, code, tc.want, stderr)
			}
		})
	}

	t.Run("a file is not a directory", func(t *testing.T) {
		t.Parallel()
		file := filepath.Join(t.TempDir(), "regular")
		qt.Assert(t, qt.IsNil(os.WriteFile(file, nil, 0o600)))
		_, _, code := runGateTest(t, "-C", file, "true")
		qt.Assert(t, qt.Equals(code, Fatal))
	})
}

// -C should be indistinguishable from having stood there, which includes
// where a relative output path lands.
func TestRelativeLogResolvesAgainstChdir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	_, stderr, code := runGateTest(t, "-C", dir, "--log", "gate.log", "true")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(dir, "gate.log"))), qt.Commentf("relative --log did not resolve against -C"))
}

// The invariant guard: gates carry their own directory rather than the
// process having one. This fails the moment anyone "simplifies" cmd.Dir into
// an os.Chdir, because a single chdir cannot satisfy two gates at once.
func TestConcurrentGatesEachRunInTheirOwnDirectory(t *testing.T) {
	t.Parallel()
	first, second := t.TempDir(), t.TempDir()

	opts := options{
		tail: defaultTail,
		gates: []gateSpec{
			{argv: []string{"touch", "from-first"}, display: "touch from-first", dir: first},
			{argv: []string{"touch", "from-second"}, display: "touch from-second", dir: second},
		},
	}
	var out, errBuf bytes.Buffer
	if code := runGates(testCtx(t), opts, &out, &errBuf); code != Success {
		t.Fatalf("runGates = %d, stderr = %q", code, errBuf.String())
	}

	qt.Check(t, qt.IsTrue(exists(filepath.Join(first, "from-first"))), qt.Commentf("first gate ran elsewhere"))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(second, "from-second"))), qt.Commentf("second gate ran elsewhere"))
}

// helpFlags pulls every flag the help text documents out of its own indented
// flag lines, so the check below cannot drift out of date with the help.
func helpFlags(help string) []string {
	var flags []string
	for line := range strings.SplitSeq(help, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) != 2 || !strings.HasPrefix(trimmed, "-") {
			continue
		}
		flags = append(flags, strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ' ' || r == ','
		})[0])
	}
	return flags
}

// Help that promises a flag the parser rejects is worse than no help. This
// reads the flags out of the help itself and puts each one through the real
// parser.
func TestHelpDocumentsOnlyFlagsTheParserAccepts(t *testing.T) {
	t.Parallel()

	flags := helpFlags(gateHelp)
	if len(flags) < 8 {
		t.Fatalf("only found %d flags in the help; the extractor is broken: %v", len(flags), flags)
	}
	// -C into an empty directory is not decoration. A flag given with no
	// command makes gate detect the *current* project and run its gates --
	// and the current project here is gate itself, whose test gate is
	// `make test`. Without this the suite forks itself until the machine
	// gives up; it did exactly that once.
	empty := t.TempDir()
	for _, flag := range flags {
		_, stderr, _ := runGateTest(t, "-C", empty, flag)
		qt.Check(t, qt.Not(qt.StringContains(stderr, "unrecognized flag")), qt.Commentf("help documents %s but the parser rejects it", flag))
	}
}

// helpRoles pulls the gate roles the help text names out of its own prose, so
// the check below reads the shipped help rather than a copy of it.
func helpRoles(help string) []string {
	// A miss on either boundary leaves list empty, which the expected list
	// below rejects rather than passing on nothing.
	_, after, _ := strings.Cut(help, "run the named gates:")
	list, _, _ := strings.Cut(after, ", and any others")
	return strings.Fields(strings.ReplaceAll(list, ",", " "))
}

// The help has to name exactly the roles `run` accepts, in both directions: a
// role the help invents is a promise `gate run <role>` refuses to keep, and a
// name it lists that is not a role is a vocabulary that does not exist.
//
// The expected list is deliberate. It is one literal spelling of the roles,
// and it is a test's expectation rather than a production copy that can drift
// unnoticed -- comparing against it fails on a help text that drops, adds or
// reorders a role, and on an extractor that returns nothing.
//
// One direction stays out of reach from here: a role added to detect's
// gateOrder and left out of the help passes, because gateOrder is unexported
// and the help is the only list this package can see.
func TestHelpNamesExactlyTheRolesRunAccepts(t *testing.T) {
	t.Parallel()

	roles := helpRoles(gateHelp)
	qt.Assert(t, qt.DeepEquals(roles, []string{"build", "format", "typecheck", "lint", "knip", "workflows", "markdown", "shell", "canon", "test", "vuln"}))
	for _, role := range roles {
		qt.Check(t, qt.IsTrue(detect.IsRole(role)),
			qt.Commentf("the help offers %q, which is not a gate role", role))
	}
}

func TestHelpSpellingsAgreeAndDoctorHasItsOwn(t *testing.T) {
	t.Parallel()

	short, _, shortCode := runGateTest(t, "-h")
	long, _, longCode := runGateTest(t, "--help")
	if shortCode != Success || longCode != Success {
		t.Fatalf("-h = %d, --help = %d", shortCode, longCode)
	}
	if short != long {
		t.Error("-h and --help printed different text")
	}
	// A tool with a subcommand should say so where people look first.
	if !strings.Contains(short, "doctor") {
		t.Error("top-level help does not mention the doctor command")
	}
	if !strings.Contains(short, "fix") {
		t.Error("top-level help does not mention the fix command")
	}
	if !strings.Contains(short, "quick") {
		t.Error("top-level help does not mention the quick command")
	}

	doctorText, _, code := runGateTest(t, "doctor", "--help")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(short, "[--json] doctor"), qt.Commentf("top-level usage omits --json on doctor: %q", short))
	qt.Check(t, qt.StringContains(doctorText, "[--json]"), qt.Commentf("doctor help omits --json: %q", doctorText))
	qt.Check(t, qt.StringContains(doctorText, "Read-only"), qt.Commentf("doctor help does not state its central guarantee: %q", doctorText))
	qt.Check(t, qt.StringContains(doctorText, "no-ci"), qt.Commentf("doctor help does not name check slugs: %q", doctorText))
	qt.Check(t, qt.StringContains(doctorText, "next-build-typecheck-race"), qt.Commentf("doctor help does not name check slugs: %q", doctorText))
	if doctorText == short {
		t.Error("gate doctor --help printed the top-level help")
	}
	if len(doctorText) >= len(short) {
		t.Errorf("doctor help is %d bytes; top-level help is %d; a subcommand whose help outgrows the tool's own stops being read", len(doctorText), len(short))
	}
}

var checkSlug = regexp.MustCompile(`Check:\s+"([^"]+)"`)

func TestDoctorHelpNamesEveryCheck(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "doctor", "doctor.go"))
	qt.Assert(t, qt.IsNil(err))
	seen := map[string]struct{}{}
	for _, m := range checkSlug.FindAllSubmatch(src, -1) {
		slug := string(m[1])
		if strings.HasSuffix(slug, "-") {
			slug += "*"
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		qt.Check(t, qt.StringContains(doctorHelp, slug),
			qt.Commentf("doctorHelp omits check %q", slug))
	}
}

// `gate doctor` is gate's own, but a real program called doctor must stay
// reachable -- only the bare word and its help spellings are claimed.
func TestOnlyBareDoctorIsClaimed(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--log", tempLog(t), "doctor", "--some-flag-doctor-would-take")
	if code == Success {
		t.Fatal("expected the doctor program to be run and fail, not gate's own doctor")
	}
	if strings.Contains(stderr, "finding(s)") {
		t.Error("gate ran its own doctor for `doctor <args>`")
	}

	// The escape the comment beside that code has always promised, which did
	// not actually work: -- was consumed by the flag loop and the word was
	// then claimed anyway.
	_, stderr, code = runGateTest(t, "--log", tempLog(t), "--", "doctor")
	if strings.Contains(stderr, "finding(s)") {
		t.Error("`gate -- doctor` ran gate's own doctor rather than the program")
	}
	if code == Success {
		t.Error("`gate -- doctor` did not reach a program named doctor")
	}
}

// Config overrides a detected gate in place; it never adds a second one of
// the same name. Two gates sharing a name run the same work twice and make
// `gate run <name>` ambiguous.
//
// The name here is deliberate. `ci` is not a role, and detection still
// produces it -- an aggregating Makefile target that claims none of the gates
// it runs becomes a gate so the project is not left unchecked. So the
// question the config-only loop has to ask is what detection produced, not
// whether the name is a role.
func TestConfigOverridesADetectedGateInsteadOfDuplicatingIt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "ci:\n\t@echo running ci\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.ci]\nrun = \"echo config-ci\"\n\n[gates.e2e]\nrun = \"echo e2e\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate --json = %d, stderr = %q", code, stderr))

	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout is not JSON: %q", stdout))

	// One ci, and the config-only gate detection could not infer is still added.
	qt.Assert(t, qt.DeepEquals(namesWithoutCanon(got.Gates), []string{"ci", "e2e"}), qt.Commentf("listing = %q", stdout))

	ci := listedNamed(t, got.Gates, "ci")
	e2e := listedNamed(t, got.Gates, "e2e")
	// The surviving gate carries config's command and still names where
	// detection found it, so --list keeps answering why the gate is there.
	qt.Check(t, qt.Equals(ci.Display, "echo config-ci"))
	qt.Check(t, qt.StringContains(ci.Source, "Makefile target ci"))
	qt.Check(t, qt.StringContains(ci.Source, "overridden by"))
	qt.Check(t, qt.Equals(e2e.Display, "echo e2e"))
}

// A failure stops its group and the gates behind it are reported as skipped
// (AGENTS.md, Concurrency). A gate whose log could not be created never
// reached a command, so it has no status of its own -- reading its zero Code
// as a pass would let the chain run on and report `ok` for gates whose
// premise had already failed.
func TestAGateThatNeverStartedStopsItsSerialGroup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "lint:\n\t@echo l\ntest:\n\t@echo t\n")
	// A regular file where the log directory would go: MkdirAll cannot create
	// it, so no gate in the run reaches its command.
	blocked := t.TempDir()
	testutil.Write(t, blocked, "not-a-dir", "")
	setenv(t, "TMPDIR", filepath.Join(blocked, "not-a-dir"))

	stdout, stderr, code := runGateTest(t, "-C", root, "--serial")

	qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("gate --serial = %d, stdout = %q, stderr = %q", code, stdout, stderr))
	qt.Check(t, qt.Equals(strings.Count(stderr, "cannot create log directory"), 1),
		qt.Commentf("the chain continued past a gate that never ran: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: SKIP"),
		qt.Commentf("a stopped gate was dropped rather than reported: %q", stderr))
	qt.Check(t, qt.IsFalse(strings.Contains(stdout, "gate: ok")),
		qt.Commentf("a gate reported ok inside a stopped group: %q", stdout))
}

// The two listings state the same facts, so a field the text form omits is
// absent from the JSON rather than present and empty. `"root": ""` is a claim
// about a project a wrapped command does not have, and a workspace equal to
// the root is the root said twice. Collections are the exception: they are
// always present, so "none" is never mistaken for "not reported".
func TestJSONListingOmitsWhatTheTextListingOmits(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runGateTest(t, "--json", "--", "echo", "hi")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	for _, field := range []string{`"root"`, `"workspace"`, `"name"`, `"source"`} {
		qt.Check(t, qt.IsFalse(strings.Contains(stdout, field)),
			qt.Commentf("%s is empty and still reported: %q", field, stdout))
	}
	for _, present := range []string{`"argv"`, `"display"`, `"group"`, `"config": []`, `"notes": []`} {
		qt.Check(t, qt.StringContains(stdout, present),
			qt.Commentf("%s is missing, so a consumer cannot tell none from absent: %q", present, stdout))
	}

	// A lockfile at the root makes the workspace the root, which is exactly
	// the case the text listing declines to print.
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\t@echo t\n")
	testutil.Write(t, root, "bun.lock", "")
	stdout, stderr, code = runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate --json = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.IsFalse(strings.Contains(stdout, `"workspace"`)),
		qt.Commentf("the workspace repeats the root: %q", stdout))
	qt.Check(t, qt.StringContains(stdout, `"root"`), qt.Commentf("a detected project has a root to report: %q", stdout))
}

// The stream's contract: one line per gate, every gate, whatever happened to
// it. A gate missing from the stream reads as one that passed, which is the
// answer this tool exists never to give.
func TestNDJSONReportsEveryGate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\texit 5\n\ntest:\n\ttrue\n")
	// Serial, so the failing build stops test and leaves a skipped gate to
	// report -- the outcome with no verdict of its own.
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"\n[gates.build]\nserial = true\n\n[gates.test]\nserial = true\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson")
	// make reports 2 for a failed recipe, whatever the recipe itself exited.
	qt.Assert(t, qt.Equals(code, Code(2)), qt.Commentf("stderr = %q", stderr))

	var got []result
	for line := range strings.Lines(strings.TrimSpace(stdout)) {
		var r result
		qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(line), &r)),
			qt.Commentf("stdout line is not JSON: %q", line))
		got = append(got, r)
	}
	qt.Assert(t, qt.Equals(len(got), 2), qt.Commentf("stdout = %q", stdout))

	build, test := got[0], got[1]
	qt.Check(t, qt.Equals(build.Name, "build"))
	qt.Check(t, qt.Equals(build.Status, "fail"))
	qt.Assert(t, qt.IsNotNil(build.Code))
	// The command's own status, passed through -- the same byte the exit
	// status carries.
	qt.Check(t, qt.Equals(*build.Code, 2))
	qt.Check(t, qt.IsTrue(exists(build.Log)), qt.Commentf("log = %q", build.Log))
	qt.Assert(t, qt.IsNotNil(build.Ms))

	qt.Check(t, qt.Equals(test.Name, "test"))
	qt.Check(t, qt.Equals(test.Status, "skipped"))
	// A gate that never ran has no verdict, and reporting `"code": 0` would
	// invent the pass it never gave.
	qt.Check(t, qt.IsNil(test.Code), qt.Commentf("code = %v", test.Code))
	qt.Check(t, qt.Not(qt.Equals(test.Reason, "")))
}

// stdout carries the stream alone: a human line in the middle of it is a
// parse error for the consumer that asked for the machine shape.
func TestNDJSONKeepsStdoutMachineOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon)

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "gate: ok")),
		qt.Commentf("stdout = %q", stdout))

	var r result
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(strings.TrimSpace(stdout)), &r)),
		qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Equals(r.Status, "ok"))
	qt.Assert(t, qt.IsNotNil(r.Code))
	qt.Check(t, qt.Equals(*r.Code, 0))
}

// An agent reads the stream's status and code, not the log: a Ctrl-C, a
// fail-fast stop, a missing tool and a timeout each have their own word, and
// none may read as plain "fail".
func TestNDJSONNamesInterruptedCancelledNotFoundAndTimedOut(t *testing.T) {
	t.Parallel()
	ndjson := func(stdout string) map[string]result {
		got := map[string]result{}
		for line := range strings.Lines(strings.TrimSpace(stdout)) {
			var r result
			qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(line), &r)), qt.Commentf("stdout line is not JSON: %q", line))
			got[r.Name] = r
		}
		return got
	}
	check := func(r result, status string, code int) {
		t.Helper()
		qt.Check(t, qt.Equals(r.Status, status), qt.Commentf("gate %s", r.Name))
		qt.Assert(t, qt.IsNotNil(r.Code), qt.Commentf("gate %s", r.Name))
		qt.Check(t, qt.Equals(*r.Code, code), qt.Commentf("gate %s", r.Name))
	}

	// fail-fast stops the slow gate; the failing one reports its own status.
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"\n[gates.bad]\nrun = \"sleep 0.5; exit 1\"\n\n[gates.slow]\nrun = \"sleep 30\"\n")
	stdout, stderr, _ := runGateTest(t, "-C", root, "--ndjson", "--fail-fast")
	got := ndjson(stdout)
	qt.Assert(t, qt.Equals(len(got), 2), qt.Commentf("stdout = %q stderr = %q", stdout, stderr))
	check(got["bad"], "fail", 1)
	check(got["slow"], "cancelled", int(Interrupted))

	// A user stop reads "interrupted", never "cancelled".
	marker := filepath.Join(t.TempDir(), "started")
	solo := t.TempDir()
	testutil.Write(t, solo, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, solo, ".gate.toml", detectNoCanon+"\n[gates.g]\nrun = \"touch "+marker+"; sleep 30\"\n")
	ctx, cancel := context.WithCancel(testCtx(t))
	var out, errBuf bytes.Buffer
	done := make(chan Code, 1)
	go func() {
		done <- Run(ctx, "v0.0.0-test", []string{"-C", solo, "--ndjson", "--timeout", "0"}, &out, &errBuf)
	}()
	waitFor(t, marker)
	cancel()
	<-done
	check(ndjson(out.String())["g"], "interrupted", int(Interrupted))

	stdout, stderr, _ = runGateTest(t, "--ndjson", "--", "gate-no-such-binary-xyz")
	nf := ndjson(stdout)
	qt.Assert(t, qt.Equals(len(nf), 1), qt.Commentf("stdout = %q stderr = %q", stdout, stderr))
	for _, r := range nf {
		check(r, "not-found", int(NotFound))
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

// A failed stdout write must not drop the line silently. The command's status
// is still the verdict; the encode error is what a caller reading the stream
// would otherwise never see.
func TestNDJSONReportsEncodeError(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	code := Run(testCtx(t), "v0.0.0-test", []string{"--ndjson", "true"}, failWriter{}, &stderr)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr.String()))
	qt.Check(t, qt.StringContains(stderr.String(), "writing --ndjson"),
		qt.Commentf("stderr = %q", stderr.String()))
	qt.Check(t, qt.StringContains(stderr.String(), "broken pipe"),
		qt.Commentf("stderr = %q", stderr.String()))
}

// --list and --json run nothing, so pairing either with --ndjson would hand
// the caller an empty stream it cannot tell from a project with no gates.
func TestNDJSONRefusesTheFlagsThatRunNothing(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--list", "--json"} {
		_, stderr, code := runGateTest(t, "--ndjson", flag, "true")
		qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("%s: stderr = %q", flag, stderr))
		qt.Check(t, qt.StringContains(stderr, "run nothing"))
	}
}

// Logs are the only state gate leaves, and nothing else removes them: one
// operator's directory measured 811 files in two days.
//
// Ages are written as 8 and 6 days rather than derived from pruneAge: the
// retention itself is the claim, so a constant moved back to 14 days has to
// fail here rather than move the test with it.
func TestPruneRemovesOldLogsAndKeepsRecentOnes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := filepath.Join(dir, "old.log")
	stale := filepath.Join(dir, "stale.log")
	recent := filepath.Join(dir, "recent.log")
	other := filepath.Join(dir, "notes.txt")
	for _, path := range []string{old, recent, other} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	eightDays := time.Now().Add(-2 * pruneAge)
	aged := time.Now().Add(-pruneAge - time.Hour)
	for _, path := range []string{old, other} {
		if err := os.Chtimes(path, aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(stale, eightDays, eightDays); err != nil {
		t.Fatal(err)
	}

	qt.Check(t, qt.Equals(pruneLogs(dir), 2), qt.Commentf("the count the info line reports"))
	qt.Check(t, qt.IsFalse(exists(old)), qt.Commentf("a log past %s survived", pruneAge))
	qt.Check(t, qt.IsFalse(exists(stale)), qt.Commentf("a log 8 days old survived a 7-day retention"))
	qt.Check(t, qt.IsTrue(exists(recent)), qt.Commentf("a log inside %s was removed", pruneAge))
	// Only gate's own logs. Anything else in the directory is someone else's.
	qt.Check(t, qt.IsTrue(exists(other)), qt.Commentf("a file that is not a log was removed"))
}

// The sweep is a prune by age, not by name: a log that is merely old enough
// goes, and one that is not yet does not, whatever else sits beside it.
func TestPruneKeepsALogOneDayInsideTheRetention(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.log")
	qt.Assert(t, qt.IsNil(os.WriteFile(keep, []byte("x"), 0o600)))
	sixDays := time.Now().Add(-pruneAge + time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(keep, sixDays, sixDays)))

	qt.Check(t, qt.Equals(pruneLogs(dir), 0), qt.Commentf("count for a directory with nothing to remove"))
	qt.Check(t, qt.IsTrue(exists(keep)))
}

// The count cap drops the oldest logs beyond maxLogs, but never one written
// within liveLogAge: that may be a run in flight in another session.
func TestPruneCapsLogCountButSparesLiveOnes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	base := time.Now().Add(-2 * liveLogAge)
	for i := range 2003 {
		path := filepath.Join(dir, fmt.Sprintf("l%d.log", i))
		qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("x"), 0o600)))
		mod := base.Add(time.Duration(i) * time.Second)
		qt.Assert(t, qt.IsNil(os.Chtimes(path, mod, mod)))
	}
	live := filepath.Join(dir, "live.log")
	qt.Assert(t, qt.IsNil(os.WriteFile(live, []byte("x"), 0o600)))

	qt.Check(t, qt.Equals(pruneLogs(dir), 4))
	left, err := os.ReadDir(dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(len(left), 2000))
	qt.Check(t, qt.IsTrue(exists(live)))
	qt.Check(t, qt.IsFalse(exists(filepath.Join(dir, "l0.log"))))

	// Within liveLogAge nothing is removed, however many there are.
	fresh := t.TempDir()
	for i := range 2003 {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(fresh, fmt.Sprintf("l%d.log", i)), []byte("x"), 0o600)))
	}
	qt.Check(t, qt.Equals(pruneLogs(fresh), 0))
}

// A planted $TMPDIR/gate symlink is not chmod'd, written, or pruned through.
func TestDefaultLogDirRefusesASymlink(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	victim := t.TempDir()
	setenv(t, "TMPDIR", tmp)
	qt.Assert(t, qt.IsNil(os.Symlink(victim, logDir(testEnv(t)))))
	keep := filepath.Join(victim, "keep.log")
	qt.Assert(t, qt.IsNil(os.WriteFile(keep, []byte("x"), 0o600)))
	aged := time.Now().Add(-pruneAge - time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(keep, aged, aged)))

	_, stderr, code := runGateTest(t, "-C", t.TempDir(), "true")
	qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "symlink"))
	qt.Check(t, qt.IsTrue(exists(keep)), qt.Commentf("prune followed the symlink"))
}

func TestDefaultLogDirRefusesARegularFile(t *testing.T) {
	t.Parallel()
	setenv(t, "TMPDIR", t.TempDir())
	qt.Assert(t, qt.IsNil(os.WriteFile(logDir(testEnv(t)), []byte("x"), 0o600)))

	_, stderr, code := runGateTest(t, "-C", t.TempDir(), "true")
	qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "not a directory"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "symlink")))
}

func TestPruneLogsDoesNotFollowASymlink(t *testing.T) {
	t.Parallel()
	victim := t.TempDir()
	old := filepath.Join(victim, "old.log")
	qt.Assert(t, qt.IsNil(os.WriteFile(old, []byte("x"), 0o600)))
	aged := time.Now().Add(-pruneAge - time.Hour)
	qt.Assert(t, qt.IsNil(os.Chtimes(old, aged, aged)))
	link := filepath.Join(t.TempDir(), "gate")
	qt.Assert(t, qt.IsNil(os.Symlink(victim, link)))

	pruneLogs(link)
	qt.Check(t, qt.IsTrue(exists(old)), qt.Commentf("prune deleted through a symlink"))
}

// --log must not O_TRUNC a file the named path only points at.
func TestLogFlagRefusesASymlink(t *testing.T) {
	t.Parallel()
	target := filepath.Join(t.TempDir(), "target")
	qt.Assert(t, qt.IsNil(os.WriteFile(target, []byte("secret"), 0o600)))
	log := filepath.Join(t.TempDir(), "log")
	qt.Assert(t, qt.IsNil(os.Symlink(target, log)))

	_, stderr, code := runGateTest(t, "--log", log, "true")
	qt.Assert(t, qt.Equals(code, Fatal), qt.Commentf("stderr = %q", stderr))
	body, err := os.ReadFile(filepath.Clean(target))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(body), "secret"))
}

// A warning that names its own remedy gets read; one that only says what
// happened gets skipped. The default kills roughly one working gate in ninety,
// so this line is reached regularly.
func TestTimeoutNamesItsRemedy(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\tsleep 10\n")
	testutil.Write(t, root, ".gate.toml", "[gates.test]\ntimeout = \"50ms\"\n")

	_, stderr, code := runGateTest(t, "-C", root, "run", "test")
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("stderr = %q", stderr))
	// The per-gate key, named with the gate it belongs to: one slow gate in a
	// project of fast ones is the usual shape, and --timeout is the wrong
	// tool for it.
	qt.Check(t, qt.StringContains(stderr, `timeout = "1s"`))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "--timeout 5m")))
	qt.Check(t, qt.StringContains(stderr, "[gates.test]"))
}

// --timeout beats a gate's own key, so naming the key would be advice that
// changes nothing.
func TestTimeoutRemedyWhenTheFlagSetTheLimitNamesTheFlag(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\tsleep 10\n")

	_, stderr, code := runGateTest(t, "-C", root, "--timeout", "50ms", "run", "test")
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "--timeout 0"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, ".gate.toml")), qt.Commentf("stderr = %q", stderr))
}

// A command the caller named has no .gate.toml entry to configure, so
// pointing at one would be advice that cannot be taken.
func TestTimeoutRemedyForAWrappedCommandNamesOnlyTheFlag(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--timeout", "50ms", "--log", tempLog(t),
		"sh", "-c", "sleep 10")

	qt.Assert(t, qt.Equals(code, TimedOut))
	qt.Check(t, qt.StringContains(stderr, "--timeout 1s"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, ".gate.toml")),
		qt.Commentf("a wrapped command was pointed at a config entry it has no place in: %q", stderr))
}

// Three gates over the limit have one thing to say, not three.
func TestTimeoutRemedyIsPrintedOncePerRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "build:\n\tsleep 10\n\ntest:\n\tsleep 10\n")

	_, stderr, _ := runGateTest(t, "-C", root, "--timeout", "50ms")
	qt.Check(t, qt.Equals(strings.Count(stderr, "raise it"), 1),
		qt.Commentf("stderr = %q", stderr))
}

// An allowed gate killed by the limit is still excused from the aggregate,
// but the TIMEOUT line and its remedy are still printed: allowing is never
// hiding, and the default kills roughly one working gate in ninety.
func TestAllowedTimeoutStillPrintsRemedyAndStaysGreen(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"[gates.a]\nrun = \"sleep 10\"\nallow-failure = true\n")

	_, stderr, code := runGateTest(t, "-C", root, "--timeout", "50ms")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("an allowed timeout failed the run: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "TIMEOUT"), qt.Commentf("the kill went unreported: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "allowed"), qt.Commentf("the report does not say the timeout was allowed: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "raise it"), qt.Commentf("the remedy was dropped for an allowed run: %q", stderr))
}

// A fleet sweep otherwise greps findings out of a layout written for a person,
// which is the failure the machine shape exists to prevent.
func TestDoctorJSONCarriesWhatTheReportDoes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Gates to run and no workflows to run them in, which is one finding
	// that depends on the fixture rather than on this machine. no-ci is
	// judged from the repository, so the fixture has to be one.
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".git/HEAD", "ref: refs/heads/main\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json", "doctor")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Equals(stderr, ""), qt.Commentf("--json doctor wrote to stderr: %q", stderr))

	var got doctorReport
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout is not JSON: %q", stdout))
	qt.Check(t, qt.Equals(got.Schema, jsonSchema))
	qt.Check(t, qt.IsTrue(strings.HasPrefix(strings.TrimSpace(stdout), "{\n  \"schema\":")),
		qt.Commentf("--json doctor must open with schema, got %q", stdout[:min(len(stdout), 80)]))
	qt.Assert(t, qt.Equals(len(got.Findings), 1), qt.Commentf("findings = %+v", got.Findings))

	f := got.Findings[0]
	qt.Check(t, qt.Equals(f.Check, "no-ci"))
	qt.Check(t, qt.IsTrue(f.Warn))
	// The short form is for reading; a consumer acting on a finding has to
	// resolve the file, so both are carried.
	qt.Check(t, qt.Equals(f.Where, filepath.Join(".github", "workflows")))
	qt.Check(t, qt.Equals(f.Path, filepath.Join(root, ".github", "workflows")))
	// A finding without evidence is a preference, in either rendering.
	qt.Check(t, qt.Not(qt.Equals(f.Why, "")))
	qt.Check(t, qt.Not(qt.Equals(f.Fix, "")))

	// The tie to the text report: the same run, the same findings.
	text, _, _ := runGateTest(t, "-C", root, "doctor")
	qt.Check(t, qt.StringContains(text, f.Check))
	qt.Check(t, qt.StringContains(text, f.What))

	after, afterErr, afterCode := runGateTest(t, "-C", root, "doctor", "--json")
	qt.Assert(t, qt.Equals(afterCode, Success), qt.Commentf("stderr = %q", afterErr))
	qt.Check(t, qt.Equals(after, stdout),
		qt.Commentf("doctor --json must be the same document as --json doctor"))
}

func TestDoctorJSONIncludesAStaleResult(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "name: CI\njobs:\n  a:\n    steps:\n      - run: true\n")
	committedRepo(t, root)
	state := stored.ReadTree(testCtx(t), root)
	qt.Assert(t, qt.IsTrue(state.OK))

	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), record{
		Schema: recordSchema,
		Root:   stored.Canonical(root),
		Head:   "0000000000000000000000000000000000000000",
		Status: state.Status,
		Exit:   0,
	})))
	stdout, stderr, code := runGateTest(t, "-C", root, "--json", "doctor")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	var got doctorReport
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	var found *reportedFinding
	for i := range got.Findings {
		if got.Findings[i].Check == "result-not-fresh" {
			found = &got.Findings[i]
			break
		}
	}
	qt.Assert(t, qt.IsNotNil(found), qt.Commentf("findings = %+v", got.Findings))
	qt.Check(t, qt.Equals(found.Fix, "run gate"))

	qt.Assert(t, qt.IsNil(writeRecord(testEnv(t), record{
		Schema: recordSchema,
		Root:   stored.Canonical(root),
		Head:   state.Head,
		Dirty:  state.Dirty,
		Status: state.Status,
		Exit:   0,
	})))
	stdout, _, code = runGateTest(t, "-C", root, "--json", "doctor")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "result-not-fresh")), qt.Commentf("stdout = %q", stdout))
}

// No findings is an empty list, never null: a consumer must not have to tell
// "nothing to suggest" from "nothing reported".
func TestDoctorJSONReportsNoFindingsAsAnEmptyList(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "name: CI\njobs:\n  a:\n    steps:\n      - run: true\n")

	stdout, _, code := runGateTest(t, "-C", root, "--json", "doctor")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, `"findings": []`), qt.Commentf("stdout = %q", stdout))
}

// A config typo is refused the same way a run is: stderr names the file, and
// --json doctor does not emit an empty warnings array as if the listing worked.
func TestJSONDoctorRefusesAMalformedConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "nope = true\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json", "doctor")
	qt.Assert(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q stdout = %q", stderr, stdout))
	qt.Check(t, qt.StringContains(stderr, ".gate.toml"))
	qt.Check(t, qt.Not(qt.StringContains(stdout, `"warnings"`)))
}

// doctor runs nothing, so there is no stream to give a caller asking for one.
func TestNDJSONIsRefusedForDoctor(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--ndjson", "doctor")
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "doctor runs nothing"))
	// Refusals that name the working spelling are the ones people act on.
	qt.Check(t, qt.StringContains(stderr, "--json doctor"))
}

// shellcheck takes every script as an argument, which measured 3,263
// characters on the largest repository in this fleet -- twenty terminal rows
// for a tool whose whole premise is one line on screen.
func TestShellGateShowsASummaryAndStillRunsEveryScript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	shellcheck := plantBin(t, root, "shellcheck")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, "build.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, root, "scripts/deploy.sh", "#!/bin/sh\ntrue\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	var shell listedGate
	for _, g := range got.Gates {
		if g.Name == "shell" {
			shell = g
		}
	}
	qt.Assert(t, qt.Equals(shell.Name, "shell"), qt.Commentf("gates = %+v", got.Gates))
	qt.Check(t, qt.Equals(shell.Display, "shellcheck (2 scripts)"))
	// Argv is untouched: what runs is every script, and a consumer
	// reproducing the gate needs the whole command.
	qt.Check(t, qt.DeepEquals(shell.Argv, []string{shellcheck, "-x", "--", "build.sh", "scripts/deploy.sh"}))

	// --list still answers "what exactly runs", which is the whole point of
	// it; the summary must not become a detector that cannot be inspected.
	listOut, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(listOut, "shellcheck (2 scripts)"))
	qt.Check(t, qt.StringContains(listOut, "runs "+shellcheck+" -x -- build.sh scripts/deploy.sh"))
}

// One script is one script. A count that reads "1 scripts" is a line someone
// has to explain away.
func TestShellGateSummaryIsSingularForOneScript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plantBin(t, root, "shellcheck")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, "build.sh", "#!/bin/sh\ntrue\n")

	listOut, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(listOut, "shellcheck (1 script)"), qt.Commentf("listing = %q", listOut))
}

// The project's own declaration always wins. That is decided by role name
// everywhere else, which is enough while a project uses the role's name --
// two repositories in this fleet declare their shellcheck under a name of
// their own, and were running the same tool twice, concurrently, disagreeing
// about which scripts each covered.
func TestADeclaredShellcheckOutranksTheConvention(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plantBin(t, root, "shellcheck")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, "build.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.shellcheck]\nrun = \"shellcheck build.sh\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	var names []string
	for _, g := range got.Gates {
		names = append(names, g.Name)
	}
	// Named rather than compared to a whole list: what else this fixture
	// detects depends on which tools the machine has, and the claim here is
	// about one gate not being there beside another.
	qt.Check(t, qt.IsTrue(slices.Contains(names, "shellcheck")), qt.Commentf("gates = %v", names))
	qt.Check(t, qt.IsFalse(slices.Contains(names, "shell")),
		qt.Commentf("the convention ran beside the project's own declaration: %v", names))
	// A convention losing to a declaration is not a disagreement, and is not
	// reported.
	qt.Check(t, qt.Equals(stderr, ""), qt.Commentf("stderr = %q", stderr))
}

// A name asked for outright is not a tie to break.
func TestRunShellStillReachesTheConventionGate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plantBin(t, root, "shellcheck")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, "build.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.shellcheck]\nrun = \"shellcheck build.sh\"\n")

	_, stderr, code := runGateTest(t, "-C", root, "run", "shell")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
}

// A project that already runs `canon verify` under a name of its own must
// not get the convention beside it. Same shape as the shellcheck rule, and
// the reason Rethunk-Tech/canon would otherwise run the check twice.
func TestADeclaredCanonVerifyOutranksTheConvention(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plantBin(t, root, "canon")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, ".gate.toml", "[gates.docs]\nrun = \"canon verify .\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	var names []string
	for _, g := range got.Gates {
		names = append(names, g.Name)
	}
	qt.Check(t, qt.IsTrue(slices.Contains(names, "docs")), qt.Commentf("gates = %v", names))
	qt.Check(t, qt.IsFalse(slices.Contains(names, "canon")),
		qt.Commentf("the convention ran beside the project's own declaration: %v", names))
	qt.Check(t, qt.Equals(stderr, ""), qt.Commentf("stderr = %q", stderr))
}

func TestDetectExcludeTurnsTheCanonGateOff(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plantBin(t, root, "canon")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, ".gate.toml", "[detect]\nexclude = [\"canon\"]\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsFalse(strings.Contains(stdout, "  canon ")), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "canon, but detect.exclude in .gate.toml leaves it out"))
}

func TestTheConventionCanonGateRunsWhenCanonIsPresent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	canon := plantBin(t, root, "canon")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)

	stdout, stderr, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	var found listedGate
	for _, g := range got.Gates {
		if g.Name == "canon" {
			found = g
		}
	}
	qt.Assert(t, qt.Equals(found.Name, "canon"), qt.Commentf("gates = %+v", got.Gates))
	qt.Check(t, qt.DeepEquals(found.Argv, []string{canon, "verify", "."}))
}

// A project with no shellcheck of its own still gets the convention.
func TestTheConventionShellGateSurvivesUnrelatedConfig(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plantBin(t, root, "shellcheck")
	testutil.Write(t, root, "package.json", `{"name":"app"}`)
	testutil.Write(t, root, "build.sh", "#!/bin/sh\ntrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.e2e]\nrun = \"echo e2e\"\n")

	stdout, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(stdout, "shellcheck (1 script)"), qt.Commentf("listing = %q", stdout))
}

// A shell gate's argv is its display with `sh -c` in front. Printing that back
// restates the line above it with a prefix, on every project that configures a
// gate -- and noise is how a listing stops being read.
func TestListingDoesNotRestateAShellGatesArgv(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.docs]\nrun = \"echo docs\"\n")

	stdout, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(stdout, "echo docs"), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "runs ")),
		qt.Commentf("the listing restated a shell gate's argv: %q", stdout))
}

func TestFixFlagIsRefusedWithAPointerAtTheVerb(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--fix")
	qt.Assert(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "gate fix"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "unrecognized flag")))
}

func TestFixHelpIsItsOwn(t *testing.T) {
	t.Parallel()
	stdout, stderr, code := runGateTest(t, "fix", "--help")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Equals(stdout, fixHelp))
	qt.Check(t, qt.StringContains(stdout, "Doctor stays read-only"))
	qt.Check(t, qt.StringContains(stdout, "next-build-typecheck-race"))
	qt.Check(t, qt.StringContains(stdout, "skipped"))
	qt.Check(t, qt.StringContains(stdout, "Unappliable"))
	if stdout == gateHelp {
		t.Error("gate fix --help printed the top-level help")
	}
	if len(stdout) >= len(gateHelp) {
		t.Errorf("fix help is %d bytes; top-level help is %d; a subcommand whose help outgrows the tool's own stops being read", len(stdout), len(gateHelp))
	}
}

func TestFixDryRunWritesNothingAndJSONNamesTheOutcome(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"name":"demo"}`)
	testutil.Write(t, root, "bun.lock", "")
	wf := filepath.Join(".github", "workflows", "ci.yml")
	testutil.Write(t, root, wf, "jobs:\n  a:\n    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-bun@main\n      - run: npx tsc\n")
	before, err := os.ReadFile(filepath.Clean(filepath.Join(root, wf)))
	qt.Assert(t, qt.IsNil(err))

	stdout, stderr, code := runGateTest(t, "-C", root, "--json", "fix", "--dry-run")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	var got fixReport
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &got)), qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Equals(got.Schema, jsonSchema))
	qt.Assert(t, qt.Not(qt.Equals(len(got.Findings), 0)), qt.Commentf("stdout = %q", stdout))

	jsonAfter, jsonErr, jsonCode := runGateTest(t, "-C", root, "fix", "--json", "--dry-run")
	qt.Assert(t, qt.Equals(jsonCode, Success), qt.Commentf("stderr = %q", jsonErr))
	qt.Check(t, qt.Equals(jsonAfter, stdout),
		qt.Commentf("fix --json must be the same document as --json fix"))

	var sawDry, sawSkip bool
	for _, f := range got.Findings {
		switch f.Outcome {
		case "dry-run":
			sawDry = true
		case "skipped":
			sawSkip = true
			qt.Check(t, qt.Not(qt.Equals(f.Reason, "")), qt.Commentf("%s skipped with no reason", f.Check))
		default:
			t.Errorf("%s: outcome = %q, want dry-run or skipped", f.Check, f.Outcome)
		}
	}
	qt.Check(t, qt.IsTrue(sawDry), qt.Commentf("no dry-run outcome: %+v", got.Findings))
	qt.Check(t, qt.IsTrue(sawSkip), qt.Commentf("no skip outcome: %+v", got.Findings))

	after, err := os.ReadFile(filepath.Clean(filepath.Join(root, wf)))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(after), string(before)))
}

func TestFixAppliesAndDoctorStillWritesNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"name":"demo"}`)
	testutil.Write(t, root, "bun.lock", "")
	wf := filepath.Join(".github", "workflows", "ci.yml")
	testutil.Write(t, root, wf, "jobs:\n  a:\n    steps:\n      - uses: Rethunk-Tech/gh-actions/setup-bun@v1.11\n      - run: npx tsc\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "fix")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q stdout = %q", stderr, stdout))
	qt.Check(t, qt.StringContains(stdout, "npx-in-bun-workspace"))
	qt.Check(t, qt.StringContains(stdout, "applied"))

	body, err := os.ReadFile(filepath.Clean(filepath.Join(root, wf)))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.StringContains(string(body), "bunx tsc"))

	before := string(body)
	_, _, code = runGateTest(t, "-C", root, "doctor")
	qt.Assert(t, qt.Equals(code, Success))
	after, err := os.ReadFile(filepath.Clean(filepath.Join(root, wf)))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(after), before), qt.Commentf("doctor wrote to the repository"))
}

func TestFixExitsZeroWhenEveryFindingIsUnappliable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"devDependencies":{"eslint":"9.0.0"}}`)

	stdout, stderr, code := runGateTest(t, "-C", root, "fix")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q stdout = %q", stderr, stdout))
	qt.Check(t, qt.StringContains(stdout, "skipped"))
	qt.Check(t, qt.StringContains(stdout, "superseded-tooling"))
}

func TestNDJSONIsRefusedForFix(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--ndjson", "fix")
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "--json fix"))
}

func TestOnlyBareFixIsClaimed(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "--log", tempLog(t), "--", "fix")
	if strings.Contains(stderr, "finding(s)") || strings.Contains(stderr, "gate fix:") {
		t.Error("`gate -- fix` ran gate's own fix rather than the program")
	}
	if code == Success {
		t.Error("`gate -- fix` did not reach a program named fix")
	}
}

func TestFixUnknownArgIsUsage(t *testing.T) {
	t.Parallel()
	_, stderr, code := runGateTest(t, "fix", "please")
	qt.Assert(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "--dry-run"))
}

// A gate's configured env reaches its command, layered the way every other
// key is: the project file names FOO, the user file names BAZ, and the gate
// sees both. Values are literal -- what the file says is what runs.
func TestConfigEnvReachesTheGate(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", home)
	testutil.Write(t, home, "gate/config.toml", "[gates.docs.env]\nBAZ = \"qux\"\n")

	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.docs]\nrun = \"test \\\"$FOO\\\" = bar && test \\\"$BAZ\\\" = qux\"\n\n[gates.docs.env]\nFOO = \"bar\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("the gate did not see its configured env: %q", stderr))
}

// dir moves one gate off the project root: the marker lands in sub/, not in
// root/, and --list names the resolved directory so the move is inspectable.
func TestConfigDirRunsTheGateThere(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(root, "sub"), 0o750)))
	testutil.Write(t, root, ".gate.toml", "[gates.docs]\nrun = \"touch marker\"\ndir = \"sub\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(filepath.Join(root, "sub", "marker"))),
		qt.Commentf("the gate did not run in its configured directory"))
	qt.Check(t, qt.IsFalse(exists(filepath.Join(root, "marker"))),
		qt.Commentf("the gate ran at the project root despite dir"))

	stdout, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.StringContains(stdout, "dir "+filepath.Join(root, "sub")),
		qt.Commentf("the listing does not name the resolved directory: %q", stdout))
}

// A configured directory that is not there refuses the run before anything
// starts: falling back to the project root would run the gate somewhere its
// author did not choose, and say nothing about it.
func TestConfigDirMissingRefusesBeforeAnythingRuns(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.e2e]\nrun = \"true\"\ndir = \"nope\"\n\n[gates.aaa]\nrun = \"touch marker\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, InvalidUsage), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gates.e2e.dir"), qt.Commentf("the refusal does not name the gate: %q", stderr))
	qt.Check(t, qt.IsFalse(exists(filepath.Join(root, "marker"))),
		qt.Commentf("a gate ran despite the refused directory"))
}

// allow-failure excuses the aggregate but nothing else: the FAIL line still
// names the failure, and --serial still runs the gate behind it rather than
// reporting it skipped. Without the flag the same failure stops the group,
// which the control case below proves.
func TestAllowFailureKeepsTheAggregateGreenAndTheGroupRunning(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "second-ran")
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.a]\nrun = \"exit 3\"\nallow-failure = true\n\n[gates.b]\nrun = \"touch "+marker+"\"\n")

	_, stderr, code := runGateTest(t, "-C", root, "--serial")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("an allowed failure failed the run: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "FAIL"), qt.Commentf("the failure went unreported: %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "allowed"), qt.Commentf("the report does not say the failure was allowed: %q", stderr))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("the group stopped past an allowed failure"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "SKIP")), qt.Commentf("a gate past an allowed failure was skipped: %q", stderr))
}

func TestAllowFailureFalseStillFailsAndStopsTheGroup(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "second-ran")
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.a]\nrun = \"exit 3\"\nallow-failure = false\n\n[gates.b]\nrun = \"touch "+marker+"\"\n")

	_, stderr, code := runGateTest(t, "-C", root, "--serial")
	qt.Assert(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsFalse(exists(marker)), qt.Commentf("the group ran on past a non-allowed failure"))
	qt.Check(t, qt.StringContains(stderr, "SKIP"))
}

// The stream keeps the honest status word -- the gate did fail -- and marks
// that the run ignored it, so a consumer aggregating the stream reads the
// same verdict gate's own exit status carries.
func TestAllowedFailureNDJSONKeepsTheWordAndMarksIt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon+"\n[gates.docs]\nrun = \"exit 3\"\nallow-failure = true\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("an allowed failure failed the run: %q", stderr))

	var r result
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(strings.TrimSpace(stdout)), &r)),
		qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Equals(r.Status, "fail"))
	qt.Check(t, qt.IsTrue(r.Allowed))
	qt.Assert(t, qt.IsNotNil(r.Code))
	qt.Check(t, qt.Equals(*r.Code, 3))
}

// --list names every configured key that differs from the default, in a
// stable order, and --json carries the same facts for a program to read. A
// gate without any of them prints exactly what it always did.
func TestListingShowsConfiguredEnvDirAndAllowFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(root, "sub"), 0o750)))
	testutil.Write(t, root, ".gate.toml",
		"[gates.e2e]\nrun = \"true\"\ndir = \"sub\"\nallow-failure = true\n\n[gates.e2e.env]\nB = \"2\"\nA = \"1\"\n")

	stdout, _, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success))
	for _, want := range []string{"dir " + filepath.Join(root, "sub"), "env A B", "allow-failure"} {
		qt.Check(t, qt.StringContains(stdout, want), qt.Commentf("listing = %q", stdout))
	}
	qt.Check(t, qt.Not(qt.StringContains(stdout, "A=1")), qt.Commentf("listing leaked env values: %q", stdout))

	jsonOut, _, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success))
	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(jsonOut), &got)), qt.Commentf("stdout is not JSON: %q", jsonOut))
	gate := listedNamed(t, got.Gates, "e2e")
	qt.Check(t, qt.Equals(gate.Dir, filepath.Join(root, "sub")))
	qt.Check(t, qt.DeepEquals(gate.Env, map[string]string{"A": "", "B": ""}))
	qt.Check(t, qt.IsTrue(gate.AllowFailure))
}

// A gate with nothing configured keeps the old shape: no dir, no env, no
// allow_failure -- additive fields must not rewrite lines that have nothing
// new to say.
func TestListingOmitsUnsetConfigKeys(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.e2e]\nrun = \"true\"\n")

	stdout, _, _ := runGateTest(t, "-C", root, "--list")
	qt.Check(t, qt.Not(qt.StringContains(stdout, "dir ")), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "allow-failure")), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "timeout")), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "        serial")), qt.Commentf("listing = %q", stdout))

	jsonOut, _, _ := runGateTest(t, "-C", root, "--json")
	for _, field := range []string{`"dir"`, `"env"`, `"allow_failure"`, `"timeout"`, `"serial"`} {
		qt.Check(t, qt.Not(qt.StringContains(jsonOut, field)), qt.Commentf("json = %q", jsonOut))
	}
}

// A configured timeout is a key that differs from the default, including a
// deliberate 0. The listing names it the way --version does; a gate that
// never set the key stays quiet even though every gate takes some limit.
func TestListingShowsConfiguredTimeout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.slow]\nrun = \"true\"\ntimeout = \"5m\"\n\n[gates.unbounded]\nrun = \"echo unbounded\"\ntimeout = \"0\"\n")

	stdout, _, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "timeout "+describeTimeout(5*time.Minute)), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "timeout off"), qt.Commentf("listing = %q", stdout))

	jsonOut, _, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success))
	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(jsonOut), &got)), qt.Commentf("stdout is not JSON: %q", jsonOut))
	byName := map[string]listedGate{}
	for _, g := range got.Gates {
		byName[g.Name] = g
	}
	qt.Check(t, qt.Equals(byName["slow"].Timeout, describeTimeout(5*time.Minute)))
	qt.Check(t, qt.Equals(byName["unbounded"].Timeout, "off"))
}

// --list names serial the way it names allow-failure: a flag with no value
// on a gate whose spec set the key. A lone serial gate still has an all-
// concurrent header because groups are concurrent; --serial does not put
// the key on gates the file left concurrent.
func TestListingShowsConfiguredSerial(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml",
		"[gates.a]\nrun = \"true\"\nserial = true\n\n[gates.b]\nrun = \"echo b\"\nserial = true\n\n[gates.c]\nrun = \"echo c\"\n")

	stdout, _, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "then"), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.Equals(strings.Count(stdout, "        serial\n"), 2), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "c          echo c"), qt.Commentf("listing = %q", stdout))

	jsonOut, _, code := runGateTest(t, "-C", root, "--json")
	qt.Assert(t, qt.Equals(code, Success))
	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(jsonOut), &got)), qt.Commentf("stdout is not JSON: %q", jsonOut))
	byName := map[string]listedGate{}
	for _, g := range got.Gates {
		byName[g.Name] = g
	}
	qt.Check(t, qt.Equals(byName["a"].Group, byName["b"].Group))
	qt.Check(t, qt.IsTrue(byName["a"].Serial))
	qt.Check(t, qt.IsTrue(byName["b"].Serial))
	qt.Check(t, qt.IsFalse(byName["c"].Serial))
	qt.Check(t, qt.Not(qt.Equals(byName["c"].Group, byName["a"].Group)))

	lone := t.TempDir()
	testutil.Write(t, lone, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, lone, ".gate.toml", "[gates.only]\nrun = \"true\"\nserial = true\n")
	loneOut, _, code := runGateTest(t, "-C", lone, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("listing = %q", loneOut))
	qt.Check(t, qt.StringContains(loneOut, "all concurrent"), qt.Commentf("listing = %q", loneOut))
	qt.Check(t, qt.StringContains(loneOut, "        serial\n"), qt.Commentf("listing = %q", loneOut))
	loneJSON, _, _ := runGateTest(t, "-C", lone, "--json")
	qt.Check(t, qt.StringContains(loneJSON, `"serial": true`), qt.Commentf("json = %q", loneJSON))

	flagRoot := t.TempDir()
	testutil.Write(t, flagRoot, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, flagRoot, ".gate.toml", "[gates.a]\nrun = \"true\"\n\n[gates.b]\nrun = \"echo b\"\n")
	flagOut, _, code := runGateTest(t, "-C", flagRoot, "--serial", "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("listing = %q", flagOut))
	qt.Check(t, qt.Not(qt.StringContains(flagOut, "        serial")), qt.Commentf("listing = %q", flagOut))
}

// --profile names what the run cost without touching what it reports: the
// slowest gates first on stderr, wall against summed gate time beside them.
func TestProfileNamesSlowestFirst(t *testing.T) {
	t.Parallel()

	root := gateProject(t, "sleep 0.05", "true")
	stdout, stderr, code := runGateTest(t, "-C", root, "--profile")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))

	qt.Check(t, qt.StringContains(stderr, "gate: profile wall "))
	qt.Check(t, qt.StringContains(stderr, "sum "))
	qt.Check(t, qt.StringContains(stderr, "overlap"))
	qt.Check(t, qt.StringContains(stdout, "gate: ok"), qt.Commentf("the text report went missing: %q", stdout))

	_, slowest, found := strings.Cut(stderr, "gate: slowest ")
	qt.Assert(t, qt.IsTrue(found), qt.Commentf("no slowest line: %q", stderr))
	slow, fast := strings.Index(slowest, "sleep 0.05"), strings.Index(slowest, "true")
	if slow < 0 || fast < 0 {
		t.Fatalf("slowest line does not name both gates: %q", slowest)
	}
	if slow > fast {
		t.Errorf("slowest line is not slowest-first: %q", slowest)
	}
}

// Off by default: a line nobody asked for on every run is how output starts
// being skipped.
func TestProfileIsSilentUnlessAsked(t *testing.T) {
	t.Parallel()

	root := gateProject(t, "true")
	stdout, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "profile")), qt.Commentf("an unasked profile was printed: %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "profile")), qt.Commentf("an unasked profile was printed: %q", stdout))
}

// The profile goes to stderr, so the stream on stdout stays one JSON line
// per gate in arrival order -- the contract the stream exists to keep.
func TestProfileLeavesTheNDJSONStreamAlone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon)

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson", "--profile")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: slowest"))

	var r result
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(strings.TrimSpace(stdout)), &r)),
		qt.Commentf("stdout is not one JSON line: %q", stdout))
	qt.Check(t, qt.Equals(r.Status, "ok"))
}

// A profile needs a run to measure. The listings run nothing, and doctor and
// fix are not runs, so there is no wall time and no slowest gate to name.
func TestProfileRefusesWhatRunsNothing(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--profile", "--list", "true"},
		{"--profile", "--json", "true"},
		{"--profile", "doctor"},
		{"--profile", "fix"},
	} {
		_, stderr, code := runGateTest(t, args...)
		qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("gate %v = %d, want InvalidUsage -- stderr = %q", args, code, stderr))
		qt.Check(t, qt.StringContains(stderr, "--profile"), qt.Commentf("refusal does not name the flag: %q", stderr))
	}
}

// Cache awareness (cache.go) never touches the exit status -- these tests
// exercise it through Run so a change to the ok line or the NDJSON record
// is caught the same way any other output regression here is, rather than
// only at the cacheScanner unit level.

// A gate whose own output carries turbo's exact summary line reports it on
// the ok line, distinctly from a gate that ran fresh -- the gap the two
// measured cases in this repository's history (a fully-cached `bun run ci`
// reading identically to a real one) exists to close.
func TestOkLineNamesAFullyCachedGate(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	stdout, stderr, code := runGateTest(t, "--log", log,
		"sh", "-c", "printf 'Cached:    2 cached, 2 total\\n  Time:    10ms >>> FULL TURBO\\n'")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "(cached)"), qt.Commentf("stdout = %q", stdout))
}

// A partial cache is reported as a fraction, not folded into the same word
// as a full one -- the two are different facts about the run.
func TestOkLineNamesAPartiallyCachedGate(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	stdout, stderr, code := runGateTest(t, "--log", log,
		"sh", "-c", "printf 'Cached:    2 cached, 4 total\\n  Time:    1.2s\\n'")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "(2/4 cached)"), qt.Commentf("stdout = %q", stdout))
}

// A gate whose output carries no marker gate recognises reads exactly as it
// always did -- the safe direction for a parser of another program's text.
func TestOkLineStaysPlainWithNoCacheMarker(t *testing.T) {
	t.Parallel()
	log := tempLog(t)

	stdout, stderr, code := runGateTest(t, "--log", log, "sh", "-c", "echo hello")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "cached")), qt.Commentf("stdout = %q", stdout))
}

// The NDJSON record carries the same label as the text report, so a
// consumer computing its own summary from the stream sees what a person
// reading stderr would.
func TestNDJSONCarriesTheCacheLabel(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\tprintf 'Cached:    3 cached, 3 total\\n'\n")
	testutil.Write(t, root, ".gate.toml", detectNoCanon)

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	var r result
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(strings.TrimSpace(stdout)), &r)),
		qt.Commentf("stdout is not one JSON line: %q", stdout))
	qt.Check(t, qt.Equals(r.Cache, "cached"))
}

// The stream names the same dir and timeout the listing does, including
// timeout off for a deliberate 0. A gate that never set either key must
// not grow those JSON keys.
func TestNDJSONCarriesConfiguredDirAndTimeout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Join(root, "sub"), 0o750)))
	testutil.Write(t, root, ".gate.toml",
		detectNoCanon+"\n[gates.docs]\nrun = \"true\"\ndir = \"sub\"\ntimeout = \"5m\"\n\n"+
			"[gates.other]\nrun = \"echo other\"\n\n"+
			"[gates.unbounded]\nrun = \"echo unbounded\"\ntimeout = \"0\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	byName := map[string]result{}
	raw := map[string]string{}
	for line := range strings.Lines(strings.TrimSpace(stdout)) {
		var r result
		qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(line), &r)),
			qt.Commentf("stdout line is not JSON: %q", line))
		byName[r.Name] = r
		raw[r.Name] = line
	}
	qt.Assert(t, qt.Equals(len(byName), 3), qt.Commentf("stdout = %q", stdout))

	docs := byName["docs"]
	qt.Check(t, qt.Equals(docs.Dir, filepath.Join(root, "sub")))
	qt.Check(t, qt.Equals(docs.Timeout, describeTimeout(5*time.Minute)))
	qt.Assert(t, qt.IsNotNil(docs.Code))
	qt.Check(t, qt.Equals(*docs.Code, 0))

	other := raw["other"]
	qt.Check(t, qt.Not(qt.StringContains(other, `"dir"`)), qt.Commentf("other = %q", other))
	qt.Check(t, qt.Not(qt.StringContains(other, `"timeout"`)), qt.Commentf("other = %q", other))
	qt.Check(t, qt.Equals(byName["unbounded"].Timeout, "off"))
}

func TestNDJSONTimeoutKillKeepsCode124(t *testing.T) {
	t.Parallel()
	root := timeoutProject(t, "[gates.slow]\nrun = \"sleep 10\"\ntimeout = \"50ms\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--ndjson")
	qt.Assert(t, qt.Equals(code, TimedOut), qt.Commentf("stderr = %q", stderr))

	var r result
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(strings.TrimSpace(stdout)), &r)),
		qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Equals(r.Status, "timeout"))
	qt.Assert(t, qt.IsNotNil(r.Code))
	qt.Check(t, qt.Equals(*r.Code, int(TimedOut)))
	qt.Check(t, qt.Equals(r.Timeout, describeTimeout(50*time.Millisecond)))
	qt.Check(t, qt.StringContains(r.Reason, "exceeded 50ms"))
}

// --force-cache rewrites a `go test` gate so Go's own cache cannot answer
// for it, and sets TURBO_FORCE unconditionally so a shell-string gate that
// happens to invoke turbo is covered too. A fake `go` on PATH stands in for
// the real tool so the test proves what gate executed rather than what the
// real go toolchain decided to do with it.
func TestForceCacheRewritesAGoTestGateAndSetsTurboForce(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	script := "#!/bin/sh\necho \"argv: $*\"\necho \"TURBO_FORCE=$TURBO_FORCE\"\n"
	testutil.WriteScript(t, bin, "go", script)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	log := tempLog(t)

	stdout, stderr, code := runGateTest(t, "--force-cache", "--log", log, "go", "test", "./...")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "go test -count=1 ./..."),
		qt.Commentf("stdout = %q", stdout))

	output, _ := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, "argv: test -count=1 ./..."), qt.Commentf("log = %q", output))
	qt.Check(t, qt.StringContains(output, "TURBO_FORCE=1"), qt.Commentf("log = %q", output))
}

// A .gate.toml `run` string is sh -c, so the argv rewrite that inserts make -B
// never sees make. MAKEFLAGS=-B is what makes an up-to-date target rebuild,
// and GOFLAGS=-count=1 is what a nested go test inherits through the same shell,
// with or without the flag (skipGoTestCache).
func TestForceCacheBustsMakeAndGoTestInsideARunString(t *testing.T) {
	t.Parallel()
	setenv(t, "MAKEFLAGS", "")
	setenv(t, "GOFLAGS", "")

	bin := t.TempDir()
	root := t.TempDir()
	seen := filepath.Join(root, "go-flags")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$GOFLAGS\" > %q\n", seen)
	testutil.WriteScript(t, bin, "go", script)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))

	testutil.Write(t, root, "Makefile", "stamp:\n\techo RAN > stamp.ran\n")
	testutil.Write(t, root, "stamp", "")
	testutil.Write(t, root, ".gate.toml", "[gates.mk]\nrun = \"make stamp\"\n\n[gates.gotest]\nrun = \"go test ./...\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	if _, err := os.Stat(filepath.Join(root, "stamp.ran")); !os.IsNotExist(err) {
		t.Fatalf("make rebuilt an up-to-date target without --force-cache: %v", err)
	}
	without, err := os.ReadFile(filepath.Clean(seen))
	if err != nil {
		t.Fatal(err)
	}
	qt.Assert(t, qt.Equals(strings.TrimSpace(string(without)), "-count=1"))

	_, stderr, code = runGateTest(t, "-C", root, "--force-cache")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	ran, err := os.ReadFile(filepath.Clean(filepath.Join(root, "stamp.ran")))
	if err != nil {
		t.Fatal(err)
	}
	qt.Assert(t, qt.Equals(strings.TrimSpace(string(ran)), "RAN"))
	with, err := os.ReadFile(filepath.Clean(seen))
	if err != nil {
		t.Fatal(err)
	}
	qt.Assert(t, qt.StringContains(string(with), "-count=1"))
}

// Without --force-cache, a gate that would have been rewritten runs exactly
// as named -- forcing is opt-in, never inferred from the gate's shape.
func TestWithoutForceCacheAGoTestGateIsUnchanged(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	script := "#!/bin/sh\necho \"argv: $*\"\n"
	testutil.WriteScript(t, bin, "go", script)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
	log := tempLog(t)

	_, stderr, code := runGateTest(t, "--log", log, "go", "test", "./...")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))

	output, _ := splitLog(t, log)
	qt.Check(t, qt.StringContains(output, "argv: test ./..."), qt.Commentf("log = %q", output))
}

// A workspace with a lockfile gets its frozen install once, from the
// workspace root, before any gate -- and a package run from a member
// directory installs the workspace, not the member.
func TestFrozenInstallRunsOnceInTheWorkspaceBeforeTheGates(t *testing.T) {
	t.Parallel()
	calls := fakeBun(t, 0)
	ws := t.TempDir()
	testutil.Write(t, ws, "bun.lock", "")
	member := filepath.Join(ws, "packages", "a")
	marker := filepath.Join(t.TempDir(), "install-seen")
	testutil.Write(t, member, "Makefile", "test:\n\tcp "+calls+" "+marker+"\nlint:\n\ttrue\n")

	_, stderr, code := runGateTest(t, "-C", member)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: install: bun install --frozen-lockfile (in "+ws+")"))
	got, err := os.ReadFile(filepath.Clean(calls))
	if err != nil {
		t.Fatal(err)
	}
	qt.Check(t, qt.Equals(string(got), ws+": install --frozen-lockfile\n"))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("the test gate ran before the install finished"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "bun-said-this")), qt.Commentf("a passing install was quoted: %q", stderr))
}

// installScript puts a `bun` first on PATH that runs body instead of
// installing, so a test can drive the install path without a package manager.
func installScript(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" + body + "\n"
	testutil.WriteScript(t, bin, "bun", script)
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))
}

// A failed frozen install is the run's verdict: its exit status passes
// through, its output is quoted, and no gate runs against node_modules it
// just failed to bring up to date.
func TestAFailedFrozenInstallFailsTheRunBeforeAnyGate(t *testing.T) {
	t.Parallel()
	fakeBun(t, 7)
	root := t.TempDir()
	marker := filepath.Join(root, "test-ran")
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "Makefile", "test:\n\ttouch "+marker+"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(7)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "bun-said-this"))
	qt.Check(t, qt.StringContains(stderr, "gate: FAIL install: bun install --frozen-lockfile (exit 7)"))
	qt.Check(t, qt.IsFalse(exists(marker)), qt.Commentf("a gate ran after the install failed"))
}

// A uv.lock syncs once, from the directory that holds it, before any gate.
// --list, --json, and a command named on the argv install nothing.
func TestUvSyncLockedRunsInTheWorkspaceBeforeTheGates(t *testing.T) {
	t.Parallel()
	calls := fakeUv(t, 0)
	ws := t.TempDir()
	testutil.Write(t, ws, "uv.lock", "version = 1\n")
	member := filepath.Join(ws, "packages", "a")
	marker := filepath.Join(t.TempDir(), "install-seen")
	testutil.Write(t, member, "Makefile", "test:\n\tcp "+calls+" "+marker+"\nlint:\n\ttrue\n")

	_, stderr, code := runGateTest(t, "-C", member)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: install: uv sync --locked (in "+ws+")"))
	got, err := os.ReadFile(filepath.Clean(calls))
	if err != nil {
		t.Fatal(err)
	}
	qt.Check(t, qt.Equals(string(got), ws+": sync --locked\n"))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("the test gate did not run after the sync"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "uv-said-this")), qt.Commentf("a passing sync was quoted: %q", stderr))

	for _, args := range [][]string{
		{"-C", member, "--list"},
		{"-C", member, "--json"},
		{"-C", member, "true"},
	} {
		_, _, code = runGateTest(t, args...)
		qt.Assert(t, qt.Equals(code, Success), qt.Commentf("args = %q", args))
	}
	after, err := os.ReadFile(filepath.Clean(calls))
	if err != nil {
		t.Fatal(err)
	}
	qt.Check(t, qt.Equals(string(after), string(got)), qt.Commentf("a listing or named command ran uv sync"))
}

// A failed uv sync is the run's verdict: its exit status passes through,
// its output is quoted, and no gate runs against the .venv it just failed
// to bring in line with uv.lock.
func TestAFailedUvSyncFailsTheRunBeforeAnyGate(t *testing.T) {
	t.Parallel()
	fakeUv(t, 7)
	root := t.TempDir()
	marker := filepath.Join(root, "test-ran")
	testutil.Write(t, root, "uv.lock", "version = 1\n")
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, "Makefile", "typecheck:\n\ttouch "+marker+"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Code(7)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "gate: install: uv sync --locked (in "+root+")"))
	qt.Check(t, qt.StringContains(stderr, "uv-said-this"))
	qt.Check(t, qt.StringContains(stderr, "gate: FAIL install: uv sync --locked (exit 7)"))
	qt.Check(t, qt.IsFalse(exists(marker)), qt.Commentf("a gate ran after the sync failed"))
}

// A Node lockfile and a uv.lock in the same tree each install. The Node
// command stays the one its own lockfile names.
func TestNodeAndUvInstallsBothRun(t *testing.T) {
	t.Parallel()
	bunCalls := fakeBun(t, 0)
	uvCalls := fakeUv(t, 0)
	root := t.TempDir()
	testutil.Write(t, root, "bun.lock", "")
	testutil.Write(t, root, "uv.lock", "version = 1\n")
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.vuln]\nrun = \"true\"\n")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	bunAt := strings.Index(stderr, "gate: install: bun install --frozen-lockfile (in "+root+")")
	uvAt := strings.Index(stderr, "gate: install: uv sync --locked (in "+root+")")
	qt.Check(t, qt.IsTrue(bunAt >= 0 && uvAt > bunAt), qt.Commentf("stderr = %q", stderr))

	bunGot, err := os.ReadFile(filepath.Clean(bunCalls))
	if err != nil {
		t.Fatal(err)
	}
	uvGot, err := os.ReadFile(filepath.Clean(uvCalls))
	if err != nil {
		t.Fatal(err)
	}
	qt.Check(t, qt.Equals(string(bunGot), root+": install --frozen-lockfile\n"))
	qt.Check(t, qt.Equals(string(uvGot), root+": sync --locked\n"))
}

// A CI-run package gate runs in its own directory after its own frozen
// install; a configured gate of the same name overrides it and, like every
// configured command, runs from the root.
func TestCIRunPackageGateRunsInItsDirectoryUnlessConfigured(t *testing.T) {
	t.Parallel()
	calls := fakeBun(t, 0)
	// Only the fake bun and the system: a biome or tsc on this machine's PATH
	// would add a convention gate to the package.
	fake, _, _ := strings.Cut(getenv(t, "PATH"), string(os.PathListSeparator))
	setenv(t, "PATH", fake+string(os.PathListSeparator)+"/usr/bin:/bin")
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: frontend\n")
	front := filepath.Join(root, "frontend")
	testutil.Write(t, front, "package.json", `{"scripts":{"test":"bun test"}}`)
	testutil.Write(t, front, "bun.lock", "")

	_, stderr, code := runGateTest(t, "-C", root, "run", "frontend")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	got, err := os.ReadFile(filepath.Clean(calls))
	if err != nil {
		t.Fatal(err)
	}
	qt.Check(t, qt.Equals(string(got), front+": install --frozen-lockfile\n"+front+": run test\n"))

	marker := filepath.Join(root, "ran-at-root")
	testutil.Write(t, root, ".gate.toml", "[gates.frontend]\nrun = \"touch ran-at-root\"\n")
	_, stderr, code = runGateTest(t, "-C", root, "run", "frontend")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(marker)), qt.Commentf("a configured run moved into the package directory"))
}

// A configured gate under another name that already builds the package's
// directory covers it: the detected gate beside it would run the same build
// there at the same time, and so would its install.
func TestCIRunPackageCoveredByAConfiguredGateIsNotGated(t *testing.T) {
	t.Parallel()
	calls := fakeBun(t, 0)
	fake, _, _ := strings.Cut(getenv(t, "PATH"), string(os.PathListSeparator))
	setenv(t, "PATH", fake+string(os.PathListSeparator)+"/usr/bin:/bin")
	root := t.TempDir()
	testutil.Write(t, root, "pyproject.toml", "[project]\nname = \"demo\"\n")
	testutil.Write(t, root, ".github/workflows/ci.yml", "      - working-directory: frontend\n")
	front := filepath.Join(root, "frontend")
	testutil.Write(t, front, "package.json", `{"scripts":{"test":"bun test"}}`)
	testutil.Write(t, front, "bun.lock", "")
	testutil.Write(t, root, ".gate.toml", "[gates.web]\nrun = \"cd frontend && bun run build\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "CI working-directory frontend")))
	qt.Check(t, qt.StringContains(stdout, "CI runs frontend/, and "))

	_, stderr, code = runGateTest(t, "-C", root, "run", "web")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	got, err := os.ReadFile(filepath.Clean(calls))
	if err != nil {
		t.Fatal(err)
	}
	qt.Check(t, qt.Equals(string(got), front+": run build\n"), qt.Commentf("the covered package's install still ran"))
}

// A CI step's env reaches its gate, and configuration layers over it per
// variable rather than replacing it.
func TestCIStepEnvLayersUnderConfiguredEnv(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "package.json", `{"scripts":{"e2e":"playwright test"}}`)
	testutil.Write(t, root, ".github/workflows/ci.yml", "on: push\njobs:\n  a:\n    steps:\n      - run: bun run e2e\n        env:\n          CONFIG: min.yaml\n          PORT: \"1\"\n")
	testutil.Write(t, root, ".gate.toml", "[gates.e2e.env]\nPORT = \"2\"\n")

	stdout, stderr, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "env CI CONFIG PORT"))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "min.yaml")), qt.Commentf("listing leaked env values: %q", stdout))
}

// e2e is opt-in: a default run skips it and says so in one line, --e2e and a
// name asked for outright run it, and .gate.toml settles detection's reading
// either way.
func TestE2EGatesAreOptIn(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	marker := func(name string) string { return filepath.Join(root, name+"-ran") }
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", "[gates.unit]\nrun = \"touch unit-ran\"\n\n"+
		"[gates.\"test:e2e\"]\nrun = \"touch e2e-ran\"\n")
	reset := func() {
		t.Helper()
		for _, n := range []string{"unit", "e2e"} {
			_ = os.Remove(marker(n))
		}
	}

	stdout, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(marker("unit"))))
	qt.Check(t, qt.IsFalse(exists(marker("e2e"))), qt.Commentf("a default run ran the e2e gate"))
	qt.Check(t, qt.StringContains(stdout, "gate: 1 e2e gate(s) skipped; `gate --e2e` runs them"), qt.Commentf("stdout = %q", stdout))

	reset()
	stdout, stderr, code = runGateTest(t, "-C", root, "--e2e")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(marker("unit")) && exists(marker("e2e"))))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "skipped")), qt.Commentf("stdout = %q", stdout))

	reset()
	_, stderr, code = runGateTest(t, "-C", root, "run", "test:e2e")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(exists(marker("e2e"))), qt.Commentf("a gate named outright was skipped"))

	// The override, both ways.
	reset()
	testutil.Write(t, root, ".gate.toml", "[gates.unit]\nrun = \"touch unit-ran\"\ne2e = true\n\n"+
		"[gates.\"test:e2e\"]\nrun = \"touch e2e-ran\"\ne2e = false\n")
	_, stderr, code = runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsFalse(exists(marker("unit"))), qt.Commentf("e2e = true did not skip the gate"))
	qt.Check(t, qt.IsTrue(exists(marker("e2e"))), qt.Commentf("e2e = false did not run the gate"))
}

// Nothing is hidden: both listings name the e2e gate and mark it skipped
// unless --e2e asks for it.
func TestListingsMarkE2EGatesSkippedByDefault(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "[gates.e2e]\nrun = \"playwright test\"\n")

	stdout, _, code := runGateTest(t, "-C", root, "--list")
	qt.Assert(t, qt.Equals(code, Success))
	qt.Check(t, qt.StringContains(stdout, "1 e2e skipped by default (gate --e2e runs them)"), qt.Commentf("listing = %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "e2e, skipped by default"), qt.Commentf("listing = %q", stdout))

	stdout, _, _ = runGateTest(t, "-C", root, "--e2e", "--list")
	qt.Check(t, qt.Not(qt.StringContains(stdout, "skipped")), qt.Commentf("listing = %q", stdout))

	jsonOut, _, _ := runGateTest(t, "-C", root, "--json")
	var got listing
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(jsonOut), &got)))
	test := listedNamed(t, got.Gates, "test")
	e2e := listedNamed(t, got.Gates, "e2e")
	qt.Check(t, qt.IsFalse(test.E2E || test.Skipped), qt.Commentf("json = %s", jsonOut))
	qt.Check(t, qt.IsTrue(e2e.E2E && e2e.Skipped), qt.Commentf("json = %s", jsonOut))
	qt.Check(t, qt.Not(qt.StringContains(jsonOut, `"skipped": false`)))

	jsonOut, _, _ = runGateTest(t, "-C", root, "--e2e", "--json")
	qt.Check(t, qt.StringContains(jsonOut, `"e2e": true`))
	qt.Check(t, qt.Not(qt.StringContains(jsonOut, `"skipped"`)), qt.Commentf("json = %s", jsonOut))
}

// A passing run over budget says so in one line naming the slowest gates, and
// still passes. A failing run, a disabled budget, or a run within it is silent.
func TestBudgetWarnsOnASlowPassOnly(t *testing.T) {
	t.Parallel()
	root := gateProject(t, "sleep 0.05", "true")

	stdout, stderr, code := runGateTest(t, "-C", root, "--budget", "1ms")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "is over the 1ms budget; slowest sleep 0.05 "), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.Equals(strings.Count(stderr, "budget"), 1))
	qt.Check(t, qt.Not(qt.StringContains(stdout, "budget")))

	_, stderr, _ = runGateTest(t, "-C", root, "--budget", "0")
	qt.Check(t, qt.Not(qt.StringContains(stderr, "budget")), qt.Commentf("stderr = %q", stderr))
	_, stderr, _ = runGateTest(t, "-C", root)
	qt.Check(t, qt.Not(qt.StringContains(stderr, "budget")), qt.Commentf("stderr = %q", stderr))

	failing := gateProject(t, "sleep 0.05; exit 1")
	_, stderr, _ = runGateTest(t, "-C", failing, "--budget", "1ms")
	qt.Check(t, qt.Not(qt.StringContains(stderr, "budget")), qt.Commentf("a failing run warned: %q", stderr))

	// The .gate.toml key, which the flag beats.
	testutil.Write(t, root, ".gate.toml", "budget = \"1ms\"\n\n[gates.g0]\nrun = \"sleep 0.05\"\n")
	_, stderr, _ = runGateTest(t, "-C", root)
	qt.Check(t, qt.StringContains(stderr, "over the 1ms budget"), qt.Commentf("stderr = %q", stderr))
	_, stderr, _ = runGateTest(t, "-C", root, "--budget", "1m")
	qt.Check(t, qt.Not(qt.StringContains(stderr, "budget")), qt.Commentf("stderr = %q", stderr))

	// An e2e run uses the 2m default only when nothing set a budget. The
	// flag, including 0, is what --help says it is.
	e2e := t.TempDir()
	testutil.Write(t, e2e, ".gate.toml", "[gates.e2e]\nrun = \"sleep 0.05\"\n")
	_, stderr, code = runGateTest(t, "-C", e2e, "--e2e", "--budget", "1ms")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "is over the 1ms budget"), qt.Commentf("stderr = %q", stderr))
	_, stderr, _ = runGateTest(t, "-C", e2e, "--e2e", "--budget", "0")
	qt.Check(t, qt.Not(qt.StringContains(stderr, "budget")), qt.Commentf("stderr = %q", stderr))
}

// A log that cannot be written must not change the command's verdict or hide
// its output: the failure is reported beside the command's own status.
func TestAFailingLogDoesNotChangeTheCommandsStatus(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	t.Parallel()
	stdout, stderr, code := runGateTest(t, "--log", "/dev/full", "sh", "-c", "i=0; while [ $i -lt 20000 ]; do echo line $i; i=$((i+1)); done; exit 3")
	qt.Check(t, qt.Equals(code, Code(3)), qt.Commentf("stdout=%q stderr=%q", stdout, stderr))
	qt.Check(t, qt.StringContains(stderr, "line 19999"))
	qt.Check(t, qt.StringContains(stderr, "may be incomplete"))
}

func TestQuickRaceExitKeepsACallersGORACE(t *testing.T) {
	t.Parallel()
	setenv(t, "GORACE", "halt_on_error=1")
	if got := quickRaceExit(testEnv(t), []string{"A=1"}); !slices.Equal(got, []string{"A=1"}) {
		t.Fatalf("with GORACE set: %q", got)
	}
	unsetenv(t, "GORACE")
	want := []string{"A=1", "GORACE=atexit_sleep_ms=0"}
	if got := quickRaceExit(testEnv(t), []string{"A=1"}); !slices.Equal(got, want) {
		t.Fatalf("without GORACE: %q", got)
	}
}

func needsProject(t *testing.T, toml string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, ".gate.toml", toml)
	return root
}

// A gate with needs starts only after the gate it names has finished, even
// though nothing else sequences them.
func TestNeedsOrdersAGateAfterItsNeed(t *testing.T) {
	t.Parallel()

	order := filepath.Join(t.TempDir(), "order")
	root := needsProject(t, fmt.Sprintf(`[gates.a]
run = "i=0; while ! grep -qx c %[1]s 2>/dev/null && [ $i -lt 500 ]; do sleep 0.02; i=$((i+1)); done; echo tools >> %[1]s"

[gates.b]
run = "echo b >> %[1]s"
needs = ["a"]

[gates.c]
run = "echo c >> %[1]s"
`, order))
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	got := strings.Fields(readLog(t, order))
	qt.Check(t, qt.IsTrue(slices.Index(got, "tools") < slices.Index(got, "b")), qt.Commentf("order = %v", got))
	qt.Check(t, qt.IsTrue(slices.Index(got, "c") < slices.Index(got, "tools")), qt.Commentf("c waited though it needs nothing: %v", got))
}

// A gate whose need failed does not run, is named as skipped, and leaves the
// failing gate's own status as the verdict.
func TestNeedsSkipsAGateWhoseNeedFailed(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "b-ran")
	root := needsProject(t, fmt.Sprintf(`[gates.a]
run = "exit 7"

[gates.b]
run = "touch %s"
needs = ["a"]
`, marker))
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, Code(7)))
	qt.Check(t, qt.IsFalse(exists(marker)), qt.Commentf("b ran though its need failed"))
	qt.Check(t, qt.StringContains(stderr, "SKIP"))
	qt.Check(t, qt.StringContains(stderr, "needs a"), qt.Commentf("stderr = %q", stderr))
}

// A misspelt need would let the gate run unordered, so it refuses the file.
func TestNeedsRefusesAnUnknownName(t *testing.T) {
	t.Parallel()

	root := needsProject(t, "[gates.a]\nrun = \"true\"\nneeds = [\"tolls\"]\n")
	_, stderr, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, `"tolls"`), qt.Commentf("stderr = %q", stderr))
}

// Gates that wait on each other, directly or through a serial chain, could
// never start.
func TestNeedsRefusesACycle(t *testing.T) {
	t.Parallel()

	direct := needsProject(t, "[gates.a]\nrun = \"true\"\nneeds = [\"b\"]\n\n[gates.b]\nrun = \"echo b\"\nneeds = [\"a\"]\n")
	_, stderr, code := runGateTest(t, "-C", direct)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "cycle"), qt.Commentf("stderr = %q", stderr))

	// a runs first in the serial chain but needs b, which sits behind it.
	chain := needsProject(t, "[gates.a]\nrun = \"true\"\nserial = true\nneeds = [\"b\"]\n\n[gates.b]\nrun = \"echo b\"\nserial = true\n")
	_, stderr, code = runGateTest(t, "-C", chain)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "wait on each other"), qt.Commentf("stderr = %q", stderr))
}

// `gate run step` still runs the gates step needs, even when those names
// were not asked for, and in that dependency order.
func TestNamedRunPullsInUnnamedNeeds(t *testing.T) {
	t.Parallel()

	order := filepath.Join(t.TempDir(), "order")
	root := needsProject(t, fmt.Sprintf(`[gates.a]
run = "echo a >> %[1]s"

[gates.b]
run = "echo b >> %[1]s"
needs = ["a"]

[gates.step]
run = "echo step >> %[1]s"
needs = ["b"]
`, order))
	_, stderr, code := runGateTest(t, "-C", root, "run", "step")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.DeepEquals(strings.Fields(readLog(t, order)), []string{"a", "b", "step"}))
	qt.Check(t, qt.StringContains(stderr, "also running a, b"), qt.Commentf("stderr = %q", stderr))
}

// A configured shell gate's command can run to hundreds of characters; the
// pass line names it by role so a green run stays a few short lines.
func TestOkLineNamesALongShellGateByRole(t *testing.T) {
	t.Parallel()

	long := "true " + strings.Repeat("x", 80)
	stdout, stderr, code := runGateTest(t, "-C", gateProject(t, long))
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("gate = %d, stderr = %q", code, stderr))
	qt.Check(t, qt.Not(qt.StringContains(stdout, long)), qt.Commentf("pass line repeats the long command: %q", stdout))
	qt.Check(t, qt.StringContains(stdout, "gate: ok  g0  "), qt.Commentf("pass line does not name the role: %q", stdout))
	stdout, _, _ = runGateTest(t, "-C", gateProject(t, "true"))
	qt.Check(t, qt.StringContains(stdout, "gate: ok  true  "), qt.Commentf("a short command lost its name: %q", stdout))
}

// A test target only an opt-in gate runs is reached: a default run names the
// skipped gate, not the target as unreached.
func TestOptInGateReachesItsTestTarget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\t@true\ntest-race:\n\t@test -d .\n")
	testutil.Write(t, root, ".gate.toml", "[gates.unit]\nrun = \"true\"\n\n"+
		"[gates.race]\nrun = \"make test-race\"\ne2e = true\n")

	stdout, stderr, code := runGateTest(t, "-C", root)
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stdout, "gate: 1 e2e gate(s) skipped"), qt.Commentf("stdout = %q", stdout))
	qt.Check(t, qt.Not(qt.StringContains(stdout+stderr, "no gate reaches them")), qt.Commentf("stdout = %q stderr = %q", stdout, stderr))
}

// A file the kernel refuses to execute never ran: it is the could-not-run
// outcome with the cause, not gate's own 128.
func TestRunReportsUnexecutableFileAsNotRun(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "noexec.sh")
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("#!/bin/sh\ntrue\n"), 0o600)))
	_, stderr, code := runGateTest(t, "--log", tempLog(t), path)
	qt.Check(t, qt.Equals(code, NotFound), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "permission denied"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "fork/exec")), qt.Commentf("the path is repeated: %q", stderr))
}

// An executable file with no interpreter line is the same could-not-run outcome.
func TestRunReportsAnExecutableWithNoInterpreterAsNotRun(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "noshebang.sh")
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte("true\n"), 0o600)))
	qt.Assert(t, qt.IsNil(os.Chmod(path, 0o700))) //nolint:gosec // the exec bit is what makes it fail with ENOEXEC
	_, stderr, code := runGateTest(t, "--log", tempLog(t), path)
	qt.Check(t, qt.Equals(code, NotFound), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "exec format error"))
}

// -C names a directory to enter: a path that is missing or not a directory is
// refused, and a directory that is no repository is only a project with no
// gate to list.
func TestChdirErrorForms(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	qt.Assert(t, qt.IsNil(os.WriteFile(file, nil, 0o600)))
	for _, tc := range []struct {
		name, path, want string
		code             Code
	}{
		{"missing", filepath.Join(dir, "nope"), "no such file or directory", Fatal},
		{"file", file, "not a directory", Fatal},
		{"non-repo", t.TempDir(), "", Success},
	} {
		_, stderr, code := runGateTest(t, "-C", tc.path, "--list")
		qt.Check(t, qt.Equals(code, tc.code), qt.Commentf("%s: stderr = %q", tc.name, stderr))
		if tc.want == "" {
			qt.Check(t, qt.Not(qt.StringContains(stderr, "cannot enter")), qt.Commentf("%s: %q", tc.name, stderr))
			continue
		}
		qt.Check(t, qt.StringContains(stderr, "cannot enter"), qt.Commentf("%s: %q", tc.name, stderr))
		qt.Check(t, qt.StringContains(stderr, tc.want), qt.Commentf("%s: %q", tc.name, stderr))
	}
}

// A deadline that passes while gate waits out the log pipe of a command that
// already exited stopped nothing, so the command's own status is the verdict.
func TestDeadlineDuringThePipeWaitKeepsTheCommandsStatus(t *testing.T) {
	orig := stopGrace
	stopGrace = 2 * time.Second
	t.Cleanup(func() { stopGrace = orig })

	for _, want := range []Code{Success, 7} {
		_, stderr, code := runGateTest(t, "--timeout", "1s", "--log", tempLog(t), "sh", "-c", "(sleep 20 &); sleep 0.2; exit "+strconv.Itoa(int(want)))
		qt.Check(t, qt.Equals(code, want), qt.Commentf("stderr = %q", stderr))
		qt.Check(t, qt.Not(qt.StringContains(stderr, "TIMEOUT")))
	}
}

// A failing command whose background writer outlived it has a log that ends
// early as much as a passing one does, and the note says so.
func TestAFailingCommandThatLeavesAWriterBehindNotesTheCutLog(t *testing.T) {
	orig := stopGrace
	stopGrace = 50 * time.Millisecond
	t.Cleanup(func() { stopGrace = orig })

	_, stderr, code := runGateTest(t, "--log", tempLog(t), "sh", "-c", "(sleep 30; echo late) & echo early; exit 3")
	qt.Check(t, qt.Equals(code, Code(3)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.StringContains(stderr, "ends early"))
}

// A stopped command and a child that both ignore SIGINT get one grace between
// them, not one for the command and another for the child holding the log.
func TestStoppedGateWaitsOneGraceForACommandAndItsChild(t *testing.T) {
	// Not parallel: it rewrites stopGrace.
	orig := stopGrace
	stopGrace = 2 * time.Second
	t.Cleanup(func() { stopGrace = orig })

	start := time.Now()
	_, stderr, code := runGateTest(t, "--timeout", "300ms", "--log", tempLog(t), "sh", "-c", `trap "" INT; sleep 30 & sleep 30`)
	qt.Check(t, qt.Not(qt.Equals(code, Success)), qt.Commentf("stderr = %q", stderr))
	qt.Check(t, qt.IsTrue(time.Since(start) < 3300*time.Millisecond), qt.Commentf("took %v", time.Since(start)))
}

// The install half of the same rule: a deadline that passes while gate waits
// out a finished install's pipe leaves the install's own failure standing.
func TestInstallExitingZeroWithAChildHoldingItsOutputSucceeds(t *testing.T) {
	// Not parallel: it rewrites stopGrace.
	orig := stopGrace
	stopGrace = time.Second
	t.Cleanup(func() { stopGrace = orig })

	root := t.TempDir()
	proj := detect.Project{Root: root, Installs: []detect.Install{{Dir: root, Argv: []string{"sh", "-c", "(sleep 4 &); echo installed; exit 0"}}}}
	var stderr bytes.Buffer
	code := frozenInstall(testCtx(t), proj, time.Minute, &stderr)
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", stderr.String()))
}

func TestInstallDeadlineDuringThePipeWaitKeepsItsFailure(t *testing.T) {
	// Not parallel: it rewrites stopGrace.
	orig := stopGrace
	stopGrace = 2 * time.Second
	t.Cleanup(func() { stopGrace = orig })

	root := t.TempDir()
	proj := detect.Project{Root: root, Installs: []detect.Install{{Dir: root, Argv: []string{"sh", "-c", "(sleep 20 &); sleep 0.2; exit 7"}}}}
	var stderr bytes.Buffer
	code := frozenInstall(testCtx(t), proj, time.Second, &stderr)
	qt.Check(t, qt.Equals(code, Code(7)), qt.Commentf("stderr = %q", stderr.String()))
	qt.Check(t, qt.Not(qt.StringContains(stderr.String(), "killed on timeout")))
}

func TestNewPartialFileLivesInRunDir(t *testing.T) {
	dir := t.TempDir()
	qt.Check(t, qt.Equals(filepath.Dir(newPartialFile(dir)), dir))
}

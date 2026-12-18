package detect

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// FuzzSource is the source label of the convention fuzz gate.
const FuzzSource = "convention: go (Fuzz targets)"

// IsFuzzGate reports whether g is the convention fuzz gate, whose argv is the
// fuzz script followed by its targets. A CI step or script that is only named
// fuzz is an ordinary gate.
func IsFuzzGate(g Gate) bool {
	return g.Name == "fuzz" && g.Source == FuzzSource
}

var fuzzTarget = regexp.MustCompile(`(?m)^func (Fuzz\w+)\(\w+ \*testing\.F\)`)

// fuzzScript runs each "dir:Target" argument with a short -fuzztime. The
// targets of one package run one after another in one worker, so they share its
// instrumented build; four packages run at a time, each target with -parallel a
// share of half the CPUs (go test otherwise starts one worker per CPU per
// target): go test takes one -fuzz target and one package per run. Minimising a
// finding is left to the scheduled fuzz workflow. A crasher stays in the
// package's testdata/fuzz, and go test prints that path in the failure. Output
// is held until a package finishes so failures do not interleave.
const fuzzScript = `[ -n "$GATE_FUZZ_STATE" ] && mkdir -p "${GATE_FUZZ_STATE%/*}"
printf '%s\n' "$@" | awk -F: '{ if (!($1 in g)) o[++n] = $1; g[$1] = g[$1] (g[$1] == "" ? "" : ",") $2 } END { for (i = 1; i <= n; i++) print o[i] ":" g[o[i]] }' | tr '\n' '\000' | xargs -0 -P 4 -I{} sh -c '
d=${1%%:*}; rc=0; all=
for t in $(printf %s "${1#*:}" | tr , " "); do
s=$(date +%s%3N)
ok=; out=$(cd "$d" && go test -run='"'"'^$'"'"' -fuzz="^$t\$" -fuzzminimizetime=0 -parallel=${GATE_FUZZ_PARALLEL:-@PAR@} -fuzztime="${GATE_FUZZTIME:-2s}" . 2>&1) && ok=1 || rc=1
if [ -n "$ok" ] && [ -n "$GATE_FUZZ_STATE" ]; then e=$(date +%s%3N); printf "%s\t%s\t%s\n" "$d:$t" "$((e/1000))" "$((e-s))" >> "$GATE_FUZZ_STATE"; fi
all=$(printf "%s%s:%s\n%s\n" "$all" "$d" "$t" "$out")
done
printf "%s\n" "$all"; exit $rc' _ {}`

// fuzzGates is one gate for a module that declares Fuzz targets, none where
// it declares none. GATE_FUZZTIME overrides the 2s each target gets.
func fuzzGates(root string) []Gate {
	targets := map[string][]string{}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return nil
	}
	defer func() { _ = tree.Close() }()
	fsys := tree.FS()
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // an unreadable entry holds no targets
		}
		if d.IsDir() {
			name := d.Name()
			if p != "." && (skippedDir(name) || Exists(filepath.Join(root, p, "go.mod"))) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		found, ok := fuzzTargets(fsys, p)
		if !ok {
			return nil
		}
		for _, target := range found {
			dir := "./" + path.Dir(p)
			// The script splits "dir:Target" at the first colon and reads one
			// directory per line.
			if strings.ContainsAny(dir, ":\n") {
				continue
			}
			targets[dir] = append(targets[dir], target)
		}
		return nil
	})
	if len(targets) == 0 {
		return nil
	}
	dirs := slices.Sorted(maps.Keys(targets))
	script := strings.Replace(fuzzScript, "@PAR@", strconv.Itoa(FuzzParallel(0)), 1)
	argv := []string{"sh", "-c", script, "sh"}
	for _, d := range dirs {
		ts := targets[d]
		slices.Sort(ts)
		for _, t := range ts {
			argv = append(argv, d+":"+t)
		}
	}
	return []Gate{{Name: "fuzz", Argv: argv, Source: FuzzSource, Summary: fmt.Sprintf("go test -fuzz (%d targets)", len(argv)-4)}}
}

// fuzzTargets scans one bounded test file a line at a time, retaining only
// fuzz declarations instead of the full file.
func fuzzTargets(fsys fs.FS, name string) ([]string, bool) {
	file, err := fsys.Open(name)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()

	limited := &io.LimitedReader{R: file, N: maxProjectFileBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), maxProjectFileBytes)
	var targets []string
	for scanner.Scan() {
		for _, match := range fuzzTarget.FindAllSubmatch(scanner.Bytes(), -1) {
			targets = append(targets, string(match[1]))
		}
	}
	if scanner.Err() != nil || limited.N == 0 {
		return nil, false
	}
	return targets, true
}

// FuzzParallel is each target's -parallel. Four targets run at once, so the
// fleet of workers is four times this: half the CPUs, leaving the rest to the
// gates running beside fuzz, and no more than a positive jobs cap.
func FuzzParallel(jobs int) int {
	workers := max(1, runtime.NumCPU()/2)
	if jobs > 0 {
		workers = min(workers, jobs)
	}
	return max(1, workers/fuzzLanes)
}

// StdinScript is a `sh -c SCRIPT NAME ARGS...` argv as one script for `sh -s`:
// the args become a quoted `set --` line, since msys sh re-parses a lone
// apostrophe in its Windows command line as a quote.
func StdinScript(argv []string) string {
	var b strings.Builder
	b.WriteString("set --")
	for _, a := range argv[4:] {
		b.WriteString(" '" + strings.ReplaceAll(a, "'", `'\''`) + "'")
	}
	b.WriteString("\n" + argv[2])
	return b.String()
}

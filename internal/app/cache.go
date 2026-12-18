package app

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// This file is gate's one deliberate exception to "no per-runner parsers"
// (AGENTS.md, Delegation boundary). The exit status stays the sole verdict --
// nothing here ever changes a Code. What it adds is a second, independent
// reading of the same bytes the log already keeps in full, to answer a
// question the exit status cannot: did the command do the work, or did its
// own cache hand back a stale answer to a real question. Turbo's own
// documented example — "Cached: 2 cached, 2 total ... Time: 20ms >>> FULL
// TURBO", exit 0 — passed a run where nothing had executed in 20ms; that is
// the gap this closes.

// cacheVerdict is what a gate's own output said about whether it did the
// work or a cache answered for it. It never reaches gateResult.code: the
// exit status is still the only verdict, and this is display alongside it,
// the same way --profile's timing is.
type cacheVerdict struct {
	cached, total int
}

func (v cacheVerdict) full() bool {
	return v.total > 0 && v.cached == v.total
}

func (v cacheVerdict) partial() bool {
	return v.cached > 0 && v.cached < v.total
}

// label is what the one-line verdict and the NDJSON record both append, or
// "" for a gate that either ran fresh or produced no marker gate recognises.
// Those two are deliberately indistinguishable: an absent marker is not
// evidence of caching, only evidence that this output did not match, and
// reporting "ran fresh" for the second case would be a guess dressed as a
// fact. See cacheScanner's doc comment for why under-reporting is the safe
// direction here.
func (v cacheVerdict) label() string {
	switch {
	case v.full():
		return "cached"
	case v.partial():
		return fmt.Sprintf("%d/%d cached", v.cached, v.total)
	default:
		return ""
	}
}

// cacheScanner watches a gate's combined stdout/stderr on its way to the log
// and turns the handful of cache markers the fleet's tools actually print
// into a cacheVerdict.
//
// Parsing another program's text is inherently brittle -- a version bump can
// reword a line this matches today, and gate has no contract with turbo or
// go about it. The safe direction is to under-report: a marker gate misses
// just leaves the ok line looking like it always has, which is exactly
// today's behaviour. Over-reporting would be worse -- it would tell an
// operator a gate ran fresh, or was cached, when it does not actually know
// that. So every pattern matches a whole trimmed line rather than a
// substring, and an unrecognised shape resolves to an empty verdict rather than the
// closest guess.
//
// It sits in the same MultiWriter as the log and the failure-tail tracker,
// never between them and the command (AGENTS.md, Invariants in the capture
// path): losing this reading costs a label on one line, never a byte of the
// log.
type cacheScanner struct {
	partial bytes.Buffer

	turboCached, turboTotal int

	goCached, goTotal int
	makeUpToDateLines int
	nonBlankLines     int
}

// Write never reports an error, for the same reason lineTracker's does not:
// a failure here must never abort the copy that feeds the log.
func (s *cacheScanner) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.appendPartial(p)
			break
		}
		s.appendPartial(p[:i])
		s.finishLine()
		p = p[i+1:]
	}
	return n, nil
}

func (s *cacheScanner) appendPartial(p []byte) {
	if room := maxTrackedLine - s.partial.Len(); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		s.partial.Write(p)
	}
}

func (s *cacheScanner) finishLine() {
	line := bytes.TrimSpace(s.partial.Bytes())
	s.observe(line)
	s.partial.Reset()
}

// close finalises a stream that ended mid-line, the same reason
// lineTracker.close exists.
func (s *cacheScanner) close() {
	if s.partial.Len() > 0 {
		s.finishLine()
	}
}

func (s *cacheScanner) observe(line []byte) {
	if len(line) == 0 {
		return
	}
	s.nonBlankLines++

	if bytes.HasPrefix(line, []byte("Cached:")) {
		fields, n := cacheFields(line)
		if n != 5 || !bytes.Equal(fields[0], []byte("Cached:")) ||
			!bytes.Equal(fields[2], []byte("cached,")) || !bytes.Equal(fields[4], []byte("total")) {
			return
		}
		cached, ok1 := cacheInt(fields[1])
		total, ok2 := cacheInt(fields[3])
		if ok1 && ok2 && total > 0 {
			s.turboCached += cached
			s.turboTotal += total
		}
		return
	}
	if bytes.HasPrefix(line, []byte("ok")) || bytes.HasPrefix(line, []byte("FAIL")) {
		fields, n := cacheFields(line)
		if n != 3 ||
			(!bytes.Equal(fields[0], []byte("ok")) && !bytes.Equal(fields[0], []byte("FAIL"))) {
			return
		}
		duration := fields[2]
		cached := bytes.Equal(duration, []byte("(cached)"))
		if !cached && !cacheDuration(duration) {
			return
		}
		s.goTotal++
		if cached {
			s.goCached++
		}
		return
	}
	if bytes.HasPrefix(line, []byte("make: ")) && len(line) >= len("make: ' is up to date.") &&
		(line[6] == '\'' || line[6] == '`') && bytes.HasSuffix(line, []byte(" is up to date.")) {
		s.makeUpToDateLines++
	}
}

func cacheDuration(duration []byte) bool {
	if len(duration) < 2 || duration[len(duration)-1] != 's' {
		return false
	}
	for _, c := range duration[:len(duration)-1] {
		if (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return true
}

// cacheFields uses the ASCII whitespace recognized by Go's regexp \s.
func cacheFields(line []byte) ([5][]byte, int) {
	var fields [5][]byte
	n := 0
	for len(line) > 0 {
		if n == len(fields) {
			return fields, -1
		}
		i := 0
		for i < len(line) && !cacheSpace(line[i]) {
			i++
		}
		fields[n] = line[:i]
		n++
		line = line[i:]
		for len(line) > 0 && cacheSpace(line[0]) {
			line = line[1:]
		}
	}
	return fields, n
}

func cacheSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func cacheInt(field []byte) (int, bool) {
	n := 0
	maxInt := int(^uint(0) >> 1)
	for _, c := range field {
		if c < '0' || c > '9' || n > (maxInt-int(c-'0'))/10 {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, len(field) > 0
}

// verdict resolves what was observed. Turbo's summary line is authoritative
// on its own -- it carries an exact count regardless of what else the task
// graph printed -- and go test's per-package lines are exact the same way.
// make gets no count of its own, so a "cached" verdict there requires every
// line the gate produced to be one of make's own up-to-date lines: the
// moment something else was printed, make did real work this scanner cannot
// separate from the skipped part, and the honest answer is an empty verdict.
func (s *cacheScanner) verdict() cacheVerdict {
	switch {
	case s.turboTotal > 0:
		return cacheVerdict{cached: s.turboCached, total: s.turboTotal}
	case s.goTotal > 0:
		return cacheVerdict{cached: s.goCached, total: s.goTotal}
	case s.makeUpToDateLines > 0 && s.makeUpToDateLines == s.nonBlankLines:
		return cacheVerdict{cached: 1, total: 1}
	}
	return cacheVerdict{}
}

// skipGoTestCache adds -count=1 to the GOFLAGS of a gate's child environment
// so a go test anywhere under it, behind make or a script too, never consults
// Go's test-result cache. Gate's own pass record already skips an unchanged
// tree, and on a miss go test first hashes every file each test opened, which
// can cost several times the tests themselves. A -count already in the
// effective GOFLAGS (the last one in childEnv, as os/exec keeps) is left alone.
// It is applied at exec, not to the gate spec, so listings and the pass
// fingerprint show only what the project set.
func skipGoTestCache(childEnv []string) []string {
	flags, set := "", false
	for _, kv := range childEnv {
		if v, ok := strings.CutPrefix(kv, "GOFLAGS="); ok {
			flags, set = v, true
		}
	}
	if !set {
		flags = goEnvFlags(childEnv)
	}
	if strings.Contains(flags, "-count") {
		return childEnv
	}
	return append(childEnv, "GOFLAGS="+strings.TrimSpace(flags+" -count=1"))
}

// childGoCache is skipGoTestCache unless the project kept Go's cache on;
// --force overrides that, as it overrides every cache.
func childGoCache(childEnv []string, opts options) []string {
	if opts.goTestCache && !opts.force {
		return childEnv
	}
	return skipGoTestCache(childEnv)
}

// goEnvFlags is the GOFLAGS the go env file holds, read in place of spawning
// `go env GOFLAGS`. The environment wins over the file, so injecting
// GOFLAGS=-count=1 alone would drop a stored value (tags, -mod); extending the
// file's keeps it. The file is $GOENV, else <user config dir>/go/env, and
// GOENV=off means none. A GOROOT/go.env default is not read; the stock one
// sets no GOFLAGS.
func goEnvFlags(childEnv []string) string {
	e := env.Env(childEnv)
	path := e.Getenv("GOENV")
	if path == "off" {
		return ""
	}
	if path == "" {
		dir := e.Getenv("XDG_CONFIG_HOME")
		switch {
		case dir != "":
		case runtime.GOOS == "linux" && e.Getenv("HOME") != "":
			dir = filepath.Join(e.Getenv("HOME"), ".config")
		case runtime.GOOS != "linux":
			dir, _ = os.UserConfigDir()
		}
		if dir == "" {
			return ""
		}
		path = filepath.Join(dir, "go", "env")
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return ""
	}
	flags := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "GOFLAGS="); ok {
			flags = strings.TrimSpace(v)
		}
	}
	return flags
}

// applyForceCache rewrites spec so the fleet's three cache-bearing tools
// cannot serve it from cache, when --force-cache asked for that. It is
// additive and best-effort only: a command it does not recognise runs
// exactly as it would without the flag, the same safe direction
// cacheScanner takes on the way back.
//
// TURBO_FORCE, GOFLAGS=-count=1, and MAKEFLAGS including -B are set
// unconditionally. An environment variable a command never reads changes
// nothing about it, so there is no cost to setting them on a gate that turns
// out not to be turbo, go, or make. The two argv rewrites are narrower: they
// fire only where argv[0] resolves to exactly "go" or "make", because
// inserting a flag into a command gate cannot identify would be guessing at
// another program's argument grammar.
//
// A config `run` gate is `sh -c <string>` (or `cmd /c` on Windows). Gate does
// not parse that string. The environment is what reaches a tool buried in it:
// GOFLAGS forces a nested `go test` to rerun, and MAKEFLAGS=-B is the same
// unconditional rebuild as `make -B` on the argv of a direct make gate.
//
// The flag is the most local statement of intent (the same precedence
// --timeout follows over a gate's own configured value), so it overrides
// whatever a project's .gate.toml already set for TURBO_FORCE. GOFLAGS and
// MAKEFLAGS are merged with a value the gate or the process already had, so
// an existing -j or -count is kept and the force flag is added beside it.
func applyForceCache(e env.Env, spec *gateSpec) {
	if spec.env == nil {
		spec.env = map[string]string{}
	}
	spec.env["TURBO_FORCE"] = "1"
	// A go test behind make or a script never reaches the argv rewrite below,
	// and make -B does not clear Go's test cache. GOFLAGS reaches it through
	// any wrapper; the go command ignores a GOFLAGS flag a subcommand lacks.
	spec.env["GOFLAGS"] = strings.TrimSpace(cmp.Or(spec.env["GOFLAGS"], e.Getenv("GOFLAGS")) + " -count=1")
	spec.env["MAKEFLAGS"] = withAlwaysMake(cmp.Or(spec.env["MAKEFLAGS"], e.Getenv("MAKEFLAGS")))

	if len(spec.argv) == 0 {
		return
	}
	switch filepath.Base(spec.argv[0]) {
	case "go":
		if len(spec.argv) > 1 && spec.argv[1] == "test" && !slices.Contains(spec.argv, "-count=1") {
			spec.argv = slices.Insert(spec.argv, 2, "-count=1")
			spec.display = strings.Join(spec.argv, " ")
		}
	case "make", "gmake":
		if !slices.Contains(spec.argv, "-B") {
			spec.argv = slices.Insert(spec.argv, 1, "-B")
			spec.display = strings.Join(spec.argv, " ")
		}
	}
}

// withAlwaysMake returns flags with GNU make's unconditional-rebuild switch
// present. -B is appended as its own word: fusing it onto a short option that
// takes an argument (the -j in -j4) makes make read the letter as that
// argument instead of as always-make.
func withAlwaysMake(flags string) string {
	if makeflagsForcesRebuild(flags) {
		return flags
	}
	flags = strings.TrimSpace(flags)
	if flags == "" {
		return "-B"
	}
	return flags + " -B"
}

func makeflagsForcesRebuild(flags string) bool {
	if strings.Contains(flags, "--always-make") {
		return true
	}
	for field := range strings.FieldsSeq(flags) {
		if field == "-B" {
			return true
		}
		if len(field) > 1 && field[0] == '-' && field[1] != '-' && strings.ContainsRune(field, 'B') {
			return true
		}
	}
	return false
}

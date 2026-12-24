package app

import (
	"context"
	"fmt"
	"io"
	"iter"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// defaultMemory is the ceiling the whole run sits under unless a flag or
// [limits] memory says otherwise.
const defaultMemory = "24G"

// memProbes are the host answers a memory cap depends on. A run reads them
// from its context (probes); a nil field is the real probe, so a test
// overrides only what it stands for and runs beside tests with other answers.
type memProbes struct {
	// wrap is the switch for re-exec'ing under systemd-run. A test binary must
	// never replace itself, so it starts off there.
	wrap     bool
	systemd  func(env.Env) bool                     // whether a user systemd can take a --user --scope
	exec     func(string, []string, []string) error // swaps the process image; returns only on failure
	unit     func() bool
	limit    func() (uint64, bool)
	quota    func() (cpu, pids string)
	used     func() uint64
	cgroupFS string // the cgroup v2 tree
	selfPath string // this process's path in it
}

type memProbesKey struct{}

// withMemProbes is ctx whose probes are those of ctx after change.
func withMemProbes(ctx context.Context, change func(*memProbes)) context.Context {
	p := probes(ctx)
	change(&p)
	return context.WithValue(ctx, memProbesKey{}, p)
}

func probes(ctx context.Context) memProbes {
	if p, ok := ctx.Value(memProbesKey{}).(memProbes); ok {
		return p
	}
	return memProbes{wrap: !testing.Testing(), cgroupFS: "/sys/fs/cgroup", selfPath: "/proc/self/cgroup"}
}

func (p memProbes) systemdAvailable(e env.Env) bool {
	if p.systemd != nil {
		return p.systemd(e)
	}
	return userSystemdAvailable(e)
}

func (p memProbes) execReplace(path string, argv, environ []string) error {
	if p.exec != nil {
		return p.exec(path, argv, environ)
	}
	return execProcess(path, argv, environ)
}

// cpuWeight is the scope's share against the default 100: a run yields to the
// desktop under contention (about 1/6 of a default-weight peer) and still gets
// idle CPU in full, since a weight is never a ceiling.
const cpuWeight = "20"

func memoryOn(size string) bool {
	return size != "" && size != "0"
}

// memoryArgv is the argv systemd-run should see. available false or a
// disabled size leave argv unchanged -- the command still runs, never fails
// for want of a wrapper.
// noExpand says systemd-run understands --expand-environment (254 and later),
// where it is passed so argv reaches the command verbatim; older versions do
// not expand a scope's argv at all, so it is passed unchanged.
func memoryArgv(size string, available, noExpand bool, argv []string) []string {
	if !memoryOn(size) || !available || len(argv) == 0 {
		return append([]string(nil), argv...)
	}
	out := make([]string, 0, 12+len(argv))
	out = append(out,
		"systemd-run", "--user", "--scope", "-q", "--collect",
		"-p", "MemoryMax="+size,
		"-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue",
		"-p", "CPUWeight="+cpuWeight,
	)
	if noExpand {
		out = append(out, "--expand-environment=no")
	}
	out = append(out, "--")
	return append(out, argv...)
}

// systemdRunNoExpand reports whether the systemd-run at path is 254 or later,
// the first with --expand-environment. The answer is kept in the state
// directory beside the binary's size and mtime, so only a systemd-run this
// user has not run gate under is asked for its version.
func systemdRunNoExpand(ctx context.Context, e env.Env, path string) bool {
	stamp, cache := "", ""
	if info, err := os.Stat(path); err == nil {
		if state, err := stored.StateDir(e); err == nil {
			stamp = fmt.Sprintf("%s\x00%d\x00%d\x00", path, info.Size(), info.ModTime().UnixNano())
			cache = filepath.Join(state, "gate", "systemd-run-version")
		}
	}
	if cache != "" {
		if b, err := os.ReadFile(cache); err == nil { //nolint:gosec // gate's own state file
			if v, ok := strings.CutPrefix(string(b), stamp); ok && (v == "0" || v == "1") {
				return v == "1"
			}
		}
	}
	out, err := e.Command(ctx, path, "--version").Output()
	if err != nil {
		return false
	}
	noExpand := versionHasNoExpand(string(out))
	if cache != "" && os.MkdirAll(filepath.Dir(cache), 0o700) == nil {
		// A lost or torn write only costs the next run its own probe.
		answer := "0"
		if noExpand {
			answer = "1"
		}
		_ = os.WriteFile(cache, []byte(stamp+answer), 0o600)
	}
	return noExpand
}

func versionHasNoExpand(versionOutput string) bool {
	var ver int
	_, _ = fmt.Sscanf(versionOutput, "systemd %d", &ver)
	return ver >= 254
}

func memoryUnusedNote(size string, available bool) string {
	if !memoryOn(size) || available {
		return ""
	}
	return "memory cap " + size + " unused: systemd-run --user is unavailable"
}

// memoryKillLabel is the one-line verdict for a command the cap killed.
// 137 is 128+SIGKILL; the run's cgroup counts oom_kill. Either missing is a
// bare signalled exit, not this label -- a kill from elsewhere must not claim
// the cap did it.
func memoryKillLabel(exit int, oomKilled bool, size string) string {
	if !memoryOn(size) || Code(exit) != Signaled(9) || !oomKilled {
		return ""
	}
	return "killed: memory cap " + size
}

func userSystemdAvailable(e env.Env) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := e.LookPath("systemd-run"); err != nil {
		return false
	}
	dir := e.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Clean(filepath.Join(dir, "systemd", "private")))
	return err == nil && st.Mode()&os.ModeSocket != 0
}

// memoryNote says why the requested cap will not be the one in force, or ""
// when it will be (or none was asked for). A cap at or above the enclosing one
// is silent here; announceMemoryCap names it for an explicit request only, as
// the default would repeat it on every run under a small cap.
func memoryNote(ctx context.Context, size string, e env.Env) string {
	p := probes(ctx)
	if !memoryOn(size) {
		return ""
	}
	if limit, capped := p.cgroupLimit(); capped {
		if limit == 0 {
			return "memory cap " + size + " unused: no cgroup memory controller visible"
		}
		return ""
	}
	if p.startedByUnit() {
		return "memory cap " + size + " unused: started by a systemd unit, whose own limits apply"
	}
	return memoryUnusedNote(size, p.systemdAvailable(e))
}

// startedByUnit is true for a process running directly in a systemd service's
// cgroup. Re-exec'ing would move it out of that unit, so `systemctl stop` and
// cgroup kills would no longer reach it. INVOCATION_ID is not the test: it is
// inherited by terminals and sessions a service spawned into their own scopes.
func (p memProbes) startedByUnit() bool {
	if p.unit != nil {
		return p.unit()
	}
	dir, ok := p.cgroupDir()
	return ok && strings.HasSuffix(dir, ".service")
}

func announceMemoryCap(ctx context.Context, stderr io.Writer, opts options) {
	if !probes(ctx).wrap || opts.quiet {
		return
	}
	note := memoryNote(ctx, opts.memory, opts.environ())
	if note == "" && opts.memExplicit {
		note = enclosingLowerNote(ctx, opts.memory)
	}
	if note != "" {
		fmt.Fprintf(stderr, "gate: %s\n", note)
	}
}

// enclosingLowerNote says an enclosing cap differs from the one asked for; the
// enclosing one is the cap that really applies. Only worth saying for a request the
// caller made: the default would repeat it on every run under a small cap.
func enclosingLowerNote(ctx context.Context, size string) string {
	limit, capped := probes(ctx).cgroupLimit()
	want, err := config.ParseSizeBytes(size)
	ok := err == nil
	if !capped || !ok || limit == 0 || want == limit {
		return ""
	}
	if want < limit {
		return "memory cap " + size + " not applied: already under a " + formatSize(limit) + " cap"
	}
	return "memory cap " + size + " not applied: an enclosing " + formatSize(limit) + " cap is lower"
}

// shouldScopeRun is whether this process must re-exec itself under a memory
// scope: wrapping on, cap enabled, not started by a systemd unit, a user
// systemd to open one, and either no enclosing memory.max at all or one above
// size. A larger cap belongs to a whole session, and a run that fills it takes
// the session down. The default size leaves a cap another gate opened alone:
// that run chose it. systemd-run --scope opens a sibling unit, so the scope
// carries the enclosing cpu and pids limits itself.
func shouldScopeRun(ctx context.Context, size string, explicit bool, e env.Env) bool {
	p := probes(ctx)
	if !p.wrap || !memoryOn(size) || p.startedByUnit() || !p.systemdAvailable(e) {
		return false
	}
	limit, capped := p.cgroupLimit()
	if !capped {
		return true
	}
	want, err := config.ParseSizeBytes(size)
	ok := err == nil
	return ok && limit > 0 && want < limit && (explicit || !p.inGateScope())
}

// inGateScope is whether a scope gate itself opened encloses this process.
func (p memProbes) inGateScope() bool {
	for dir := range p.cgroupLevels() {
		if name := filepath.Base(dir); strings.HasPrefix(name, scopePrefix) && strings.HasSuffix(name, ".scope") {
			return true
		}
	}
	return false
}

// scopeRun re-execs gate under one systemd scope for the whole run. Gates run
// in parallel, so only a cgroup around all of them bounds the run; a scope per
// gate would be a sibling cgroup, outside this one. A failed exec continues
// uncapped; a size systemd cannot parse would fail the run after the exec, so
// config.ParseMemory refuses every form systemd refuses.
func scopeRun(ctx context.Context, size string, explicit bool, e env.Env) {
	if !shouldScopeRun(ctx, size, explicit, e) {
		return
	}
	p := probes(ctx)
	exe, err := os.Executable()
	if err != nil {
		return
	}
	path, err := e.LookPath("systemd-run")
	if err != nil {
		return
	}
	argv := memoryArgv(size, true, systemdRunNoExpand(ctx, e, path), append([]string{exe}, os.Args[1:]...))
	// systemd-run names a scope after its pid; gate is that pid after the
	// exec, so when gate itself is the command of an outer scope the default
	// name is taken. A unit name of our own cannot clash.
	if i := slices.Index(argv, "--"); i > 0 {
		props := []string{"--unit=" + scopeUnitName()}
		cpu, pids := p.cgroupQuota()
		if cpu != "" {
			props = append(props, "-p", "CPUQuota="+cpu)
		}
		if pids != "" {
			props = append(props, "-p", "TasksMax="+pids)
		}
		argv = slices.Insert(argv, i, props...)
	}
	_ = p.execReplace(path, argv, e.Environ())
}

const scopePrefix = "gate-"

func scopeUnitName() string {
	return fmt.Sprintf(scopePrefix+"%d-%08x", os.Getpid(), rand.Uint32()) //nolint:gosec // a unit name, not a secret
}

// cgroupDir is this process's cgroup v2 directory.
func (p memProbes) cgroupDir() (string, bool) {
	b, err := os.ReadFile(p.selfPath)
	if err != nil {
		return "", false
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if rel, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join(p.cgroupFS, filepath.Clean("/"+rel)), true
		}
	}
	return "", false
}

// cgroupLevels yields this process's cgroup directory, then each ancestor
// below the cgroup root: a limit on any of them bounds this process.
func (p memProbes) cgroupLevels() iter.Seq[string] {
	return func(yield func(string) bool) {
		dir, ok := p.cgroupDir()
		for ; ok && len(dir) > len(p.cgroupFS); dir = filepath.Dir(dir) {
			if !yield(dir) {
				return
			}
		}
	}
}

// cgroupFile is one control file of a cgroup directory, trimmed.
func cgroupFile(dir, name string) (string, bool) {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
	return strings.TrimSpace(string(data)), err == nil
}

// cgroupLimit walks from this process's cgroup up to the root and returns the
// smallest numeric memory.max on the way, with capped true when there is one:
// a cap on an ancestor bounds this process as much as one on its own cgroup,
// e.g. an outer `systemd-run --scope -p MemoryMax=...`. Where no level has a
// memory.max at all (no cgroup v2, no memory controller) a scope could not be
// told from no scope, so that counts as capped with limit 0: the re-exec would
// repeat in every child.
func (p memProbes) cgroupLimit() (limit uint64, capped bool) {
	if p.limit != nil {
		return p.limit()
	}
	seen := false
	for dir := range p.cgroupLevels() {
		data, ok := cgroupFile(dir, "memory.max")
		if !ok {
			continue
		}
		seen = true
		if n, err := strconv.ParseUint(data, 10, 64); err == nil && (!capped || n < limit) {
			limit, capped = n, true
		}
	}
	return limit, capped || !seen
}

// cgroupQuota is the tightest cpu.max (as a systemd CPUQuota percentage) and
// pids.max on the way from this process's cgroup to the root, "" for none. A
// sibling scope does not inherit them, so scopeRun restates them or the run
// would escape the caller's quota.
func (p memProbes) cgroupQuota() (cpu, pids string) {
	if p.quota != nil {
		return p.quota()
	}
	var best float64
	var bestPids uint64
	for dir := range p.cgroupLevels() {
		if data, ok := cgroupFile(dir, "cpu.max"); ok {
			var quota, period float64
			if n, _ := fmt.Sscanf(data, "%f %f", &quota, &period); n == 2 && period > 0 {
				// systemd refuses more than two decimals; flooring keeps the
				// restated quota from exceeding the enclosing one.
				if pct := math.Floor(quota*100/period*100) / 100; best == 0 || pct < best {
					best = pct
					cpu = strconv.FormatFloat(pct, 'f', -1, 64) + "%"
				}
			}
		}
		if data, ok := cgroupFile(dir, "pids.max"); ok {
			if n, err := strconv.ParseUint(data, 10, 64); err == nil && (bestPids == 0 || n < bestPids) {
				bestPids = n
				pids = strconv.FormatUint(n, 10)
			}
		}
	}
	return cpu, pids
}

// cgroupUsed is memory.current at the level whose memory.max is tightest: what
// already counts against the cap that bounds this process.
func (p memProbes) cgroupUsed() uint64 {
	if p.used != nil {
		return p.used()
	}
	var limit, used uint64
	for dir := range p.cgroupLevels() {
		data, ok := cgroupFile(dir, "memory.max")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(data, 10, 64)
		if err != nil || (limit != 0 && n >= limit) {
			continue
		}
		limit = n
		cur, _ := cgroupFile(dir, "memory.current")
		used, _ = strconv.ParseUint(cur, 10, 64)
	}
	return used
}

// runMemory is the cap a run started now would sit under and what is already
// used under it: a fresh scope of size when gate would open one, else the
// enclosing cap. ok is false when no cap would apply.
func runMemory(ctx context.Context, size string, explicit bool, e env.Env) (limit, used uint64, ok bool) {
	if !memoryOn(size) {
		return 0, 0, false
	}
	if shouldScopeRun(ctx, size, explicit, e) {
		want, err := config.ParseSizeBytes(size)
		return want, 0, err == nil
	}
	p := probes(ctx)
	if limit, capped := p.cgroupLimit(); capped && limit > 0 {
		return limit, p.cgroupUsed(), true
	}
	return 0, 0, false
}

// ownCgroupFile reads a file of this process's cgroup v2 directory.
func (p memProbes) ownCgroupFile(name string) (string, bool) {
	dir, ok := p.cgroupDir()
	if !ok {
		return "", false
	}
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
	return string(data), err == nil
}

// cgroupOOMCount is the kernel's oom_kill count for this process's cgroup. It
// is a lifetime count, so a run compares it with the value it started at.
func cgroupOOMCount(ctx context.Context) uint64 {
	v, ok := probes(ctx).ownCgroupFile("memory.events")
	if !ok {
		return 0
	}
	for line := range strings.SplitSeq(v, "\n") {
		if n, ok := strings.CutPrefix(line, "oom_kill "); ok {
			c, _ := strconv.ParseUint(strings.TrimSpace(n), 10, 64)
			return c
		}
	}
	return 0
}

// writeOOMNote says so when the cap killed anything during the run. A kill
// under sh -c, make or go test reaches the gate as a plain failure, so the
// per-gate "killed" label cannot be the only place it is reported.
func writeOOMNote(ctx context.Context, stderr io.Writer, opts options) {
	if opts.quiet || !memoryOn(opts.memory) {
		return
	}
	if n := cgroupOOMCount(ctx); n > opts.oomBase {
		fmt.Fprintf(stderr, "gate: %d OOM kill(s) under the %s cap during this run\n", n-opts.oomBase, capInForce(ctx, opts.memory))
	}
}

var sizeUnits = "KMGTPE"

// formatSize is config.ParseSizeBytes inverted, in the largest unit that divides n.
func formatSize(n uint64) string {
	unit := ""
	for i := len(sizeUnits) - 1; i >= 0; i-- {
		if n != 0 && n%(1<<(10*(i+1))) == 0 {
			n >>= 10 * (i + 1)
			unit = string(sizeUnits[i])
			break
		}
	}
	return strconv.FormatUint(n, 10) + unit
}

// capInForce names the cap that actually bounds this process, which is the
// requested size only when no cgroup says otherwise.
func capInForce(ctx context.Context, size string) string {
	if limit, capped := probes(ctx).cgroupLimit(); capped && limit > 0 {
		return formatSize(limit)
	}
	return size
}

package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// runTempPrefix names the directory a run's children share, followed by the
// pid that made it in base 36: a run killed outright cannot remove its own, so
// a later run has to tell whose a directory was before deleting it. The name
// is short because tests bind unix sockets under TMPDIR, and Linux caps a
// socket path at 108 bytes.
const runTempPrefix = "gr-"

// goBuildPrefix is what the Go tool names a build or test work directory
// after. It carries no pid, and it is where nearly all of the litter lands.
const goBuildPrefix = "go-build"

// isolatedHomePrefix names a gate's throwaway HOME, followed by the owning
// pid in base 36 as runTempPrefix does, so a long run's HOME is not swept.
const isolatedHomePrefix = "gate-home-"

// orphanRunAge is how long a dead run's directory is left alone. Long enough
// that a run started a moment ago still reads as running to a sweep on
// another core, short enough that a SIGKILLed run's leftovers go the same day.
const orphanRunAge = time.Hour

// orphanBuildAge is the longer leash a go-build directory gets: nothing in
// its name says who owns it, so age is the only evidence nothing is using it.
const orphanBuildAge = 24 * time.Hour

// newRunTempDir makes this run's private temp directory. It is what TMPDIR
// and GOTMPDIR name for every child, so a killed or timed-out step leaves its
// go-build and fixture directories here rather than in the shared directory,
// and the run removes them all at once when it ends.
func newRunTempDir(base string) (string, error) {
	return os.MkdirTemp(base, runDirPrefix(runTempPrefix))
}

func runDirPrefix(prefix string) string {
	return prefix + strconv.FormatInt(int64(os.Getpid()), 36) + "-" + namespaceTag() + "-"
}

// namespaceTag is the pid namespace's inode in base 36: the raw link
// "pid:[N]" puts ':' and brackets into TMPDIR, which tools read as a
// transport prefix (skopeo) or a glob class.
func namespaceTag() string {
	ns := pidNamespace()
	inode, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(ns, "pid:["), "]"), 10, 64)
	if err != nil {
		return "unknown"
	}
	return strconv.FormatUint(inode, 36)
}

func sameRunNamespace(name, prefix string) bool {
	rest := strings.TrimPrefix(name, prefix)
	_, rest, ok := strings.Cut(rest, "-")
	if !ok {
		return true
	}
	ns, _, tagged := strings.Cut(rest, "-")
	if !tagged {
		return true
	}
	ours := namespaceTag()
	return ours != "unknown" && ns == ours
}

// sweepOrphans removes what killed runs left behind and reports how many
// entries each part of the sweep removed. Housekeeping never fails a run: an
// entry that will not go is simply still there for the next sweep.
func sweepOrphans(e env.Env) (runs, builds, homes, logs, locks int) {
	if base := childTempDir(e); base != "" {
		runs, builds = sweepTemp(base)
	}
	homes = sweepHomes(isolatedHomeBase(e))
	// The log and lock directories hold tens of thousands of entries, so
	// walking them is paced rather than done on every run.
	// The stamps live in the log directory, so it is checked first: a planted
	// symlink or a foreign-owned directory ends the paced work, not the run.
	if prepareLogDir(logDir(e)) != nil {
		return runs, builds, homes, 0, 0
	}
	if due(filepath.Join(logDir(e), ".pruned"), logPruneEvery) {
		logs, locks = pruneLogs(logDir(e)), pruneLocks(e)
	}
	if due(filepath.Join(logDir(e), ".pruned-results"), resultPruneEvery) {
		stored.Prune(e, resultMaxAge)
	}
	return runs, builds, homes, logs, locks
}

// logPruneEvery paces the log and lock walk; resultPruneEvery the results one.
const (
	logPruneEvery    = time.Hour
	resultPruneEvery = 24 * time.Hour
	// resultMaxAge: a record whose root is gone is kept this long, long enough
	// that a scratch checkout deleted and recreated within the month keeps its
	// duration history.
	resultMaxAge = 30 * 24 * time.Hour
)

// due reports whether stamp is older than every (or missing), and renews it.
// A stamp that cannot be written makes the work run every time, which is slow
// but never wrong.
func due(stamp string, every time.Duration) bool {
	if info, err := os.Stat(stamp); err == nil && time.Since(info.ModTime()) < every {
		return false
	}
	f, err := openLogFile(stamp)
	if err != nil {
		return true
	}
	_ = f.Close()
	now := time.Now()
	_ = os.Chtimes(stamp, now, now)
	return true
}

// sweepHomes removes throwaway HOMEs a killed run never got to delete: the
// owning run removes its own in a defer that SIGKILL skips.
func sweepHomes(base string) (n int) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), isolatedHomePrefix) {
			continue
		}
		// Its run is over, whatever its pid and age.
		if strings.Contains(e.Name(), trashMark) {
			if sweepTrash(filepath.Join(base, e.Name())) {
				n++
			}
			continue
		}
		if !sameRunNamespace(e.Name(), isolatedHomePrefix) {
			continue
		}
		// A name without a readable pid predates the pid, and ages out.
		if pid, ok := pidFromName(e.Name(), isolatedHomePrefix); ok && pidAlive(pid) {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < orphanRunAge {
			continue
		}
		if removeAllWritable(filepath.Join(base, e.Name())) == nil {
			n++
		}
	}
	return n
}

// reportSweep runs the sweep and says what it removed, once per run, so a
// directory gate never cleans up is visible rather than silent. --quiet drops
// the line, not the sweep: a passing run prints nothing at all, and the
// leftovers still go.
func reportSweep(e env.Env, w io.Writer, quiet bool) {
	runs, builds, homes, logs, locks := sweepOrphans(e)
	if quiet || runs+builds+homes+logs+locks == 0 {
		return
	}
	fmt.Fprintf(w, "gate: removed %d dead run dir(s), %d go-build dir(s), %d isolated home(s), %d log(s) older than %d days or beyond the newest %d, %d idle lock(s)\n",
		runs, builds, homes, logs, int(pruneAge.Hours()/24), maxLogs, locks)
}

// orphanScanEvery paces the dead-run /proc pass.
const orphanScanEvery = time.Minute

// orphanScanDue renews the pass's stamp beside .pruned. A log directory that
// cannot be trusted (a planted symlink, a foreign owner) cannot hold the stamp,
// so the pass runs every time.
func orphanScanDue(e env.Env) bool {
	if prepareLogDir(logDir(e)) != nil {
		return true
	}
	return due(filepath.Join(logDir(e), ".pruned-orphans"), orphanScanEvery)
}

// sweepDeadRuns kills what dead runs left running, then sweeps their files.
//
// The /proc pass reads every process's environment, so it is paced like the log
// walk: a SIGKILLed run's orphans live up to orphanScanEvery longer. Each gate
// still kills its own orphans when its command ends.
func sweepDeadRuns(ctx context.Context, e env.Env, w io.Writer, quiet bool) {
	if orphanScanOf(ctx) && orphanScanDue(e) {
		killDeadRunOrphans()
	}
	reportSweep(e, w, quiet)
}

// randomRunTemp is a temp directory of this run's own under base, with its
// removal; both are empty when none can be made.
func randomRunTemp(base string) (string, func()) {
	dir, err := newRunTempDir(base)
	if err != nil {
		return "", func() {}
	}
	return dir, func() { discardDir(dir) }
}

// sweepTemp removes dead runs' temp directories and stale go-build ones under
// base. A directory belonging to a live pid is never touched, whatever its
// age: that is a run in flight, not litter.
func sweepTemp(base string) (runs, builds int) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		isRun := strings.HasPrefix(name, runTempPrefix)
		switch {
		case strings.HasPrefix(name, tempSlotPrefix), isRun && strings.Contains(name, trashMark):
			if sweepUnheld(base, e) {
				runs++
			}
			continue
		case isRun:
			if !sameRunNamespace(name, runTempPrefix) {
				continue
			}
			// A name this sweep cannot read a pid from is not something it
			// made, so it is left alone rather than guessed at.
			if pid, ok := pidFromName(name, runTempPrefix); !ok || pidAlive(pid) {
				continue
			}
		case !isGoWorkDir(name):
			continue
		}
		age := orphanBuildAge
		if isRun {
			age = orphanRunAge
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < age {
			continue
		}
		if removeAllWritable(filepath.Join(base, name)) != nil {
			continue
		}
		if isRun {
			runs++
		} else {
			builds++
		}
	}
	return runs, builds
}

// sweepUnheld removes a discarded directory, or a killed run's slot whose
// project never ran again, unless something still holds it.
func sweepUnheld(base string, e os.DirEntry) bool {
	path := filepath.Join(base, e.Name())
	if strings.Contains(e.Name(), trashMark) {
		return sweepTrash(path)
	}
	info, err := e.Info()
	return err == nil && time.Since(info.ModTime()) >= orphanRunAge && sweepSlot(path)
}

// isGoWorkDir is a name the Go tool makes: go-build and decimal digits. A
// longer name is somebody's directory, such as a GOCACHE.
func isGoWorkDir(name string) bool {
	rest, ok := strings.CutPrefix(name, goBuildPrefix)
	return ok && strings.TrimLeft(rest, "0123456789") == ""
}

// pidFromName reads a pid from a legacy or namespace-tagged temp directory.
func pidFromName(name, prefix string) (int, bool) {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return 0, false
	}
	num, suffix, ok := strings.Cut(rest, "-")
	if _, taggedSuffix, tagged := strings.Cut(suffix, "-"); tagged {
		suffix = taggedSuffix
	}
	if !ok || suffix == "" || strings.TrimLeft(suffix, "0123456789") != "" {
		return 0, false
	}
	pid, err := strconv.ParseInt(num, 36, 32)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return int(pid), true
}

// removeAllWritable is os.RemoveAll for a tree with read-only directories, as
// the Go module cache makes: RemoveAll cannot unlink inside a directory
// without u+w, so each is made writable first, as go clean -modcache does.
func removeAllWritable(path string) error {
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // a directory needs the execute bit
		}
		return nil
	})
	return os.RemoveAll(path)
}

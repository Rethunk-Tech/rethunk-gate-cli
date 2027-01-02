package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

const (
	// loadWaitBound is the default longest a run waits for the machine to
	// quiet down. Past it the gate runs anyway: a host that never idles must
	// not hang the run.
	loadWaitBound = 2 * time.Minute
	loadWaitPoll  = time.Second
	// idleSample is the window one busy-CPU reading covers.
	idleSample = 100 * time.Millisecond
	// loadWaitOffEnv disables the wait when on (envOn).
	loadWaitOffEnv = "GATE_NO_LOAD_WAIT"
	// loadMaxEnv sets the wait ceiling as an absolute count of busy CPUs.
	loadMaxEnv = "GATE_MAX_LOAD"
	// loadBoundEnv sets the longest wait, as a duration.
	loadBoundEnv = "GATE_MAX_LOAD_WAIT"
)

// loadCeiling is the count of busy CPUs above which a run waits:
// GATE_MAX_LOAD, else the configured max-load, else half the CPUs.
func loadCeiling(e env.Env, configured float64, cpus int) float64 {
	if v, err := strconv.ParseFloat(e.Getenv(loadMaxEnv), 64); err == nil && v > 0 {
		return v
	}
	if configured > 0 {
		return configured
	}
	return float64(cpus) / 2
}

// loadBound is the longest a run waits: GATE_MAX_LOAD_WAIT, else the
// configured max-load-wait, else loadWaitBound.
func loadBound(e env.Env, configured time.Duration) time.Duration {
	if d, err := config.ParseTimeout(e.Getenv(loadBoundEnv)); err == nil && d > 0 {
		return d
	}
	if configured > 0 {
		return configured
	}
	return loadWaitBound
}

// currentLoad is systemLoad, or the tasks runnable right now when they are
// fewer: the average stays high for a minute after the machine goes idle.
func currentLoad() (float64, int) {
	load, cpus := systemLoad()
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return load, cpus
	}
	return min(load, runnable(string(data), load)), cpus
}

// runnable is the count of runnable tasks in a /proc/loadavg line (the 33 of
// "33/10298"), or fallback where it has none.
func runnable(line string, fallback float64) float64 {
	fields := strings.Fields(line)
	if len(fields) < 4 {
		return fallback
	}
	now, _, _ := strings.Cut(fields[3], "/")
	n, err := strconv.ParseFloat(now, 64)
	if err != nil {
		return fallback
	}
	return n
}

// busyCPUs is how many CPUs are not idle right now, sampled from /proc/stat
// over idleSample, and the CPU count. A load average counts tasks blocked on
// I/O and lags by a minute. Without /proc/stat nothing is busy.
func busyCPUs() (float64, int) {
	_, cpus := systemLoad()
	before, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, cpus
	}
	time.Sleep(idleSample)
	after, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, cpus
	}
	return busyShare(string(before), string(after)) * float64(cpus), cpus
}

// busyShare is the fraction of CPU time not idle or waiting on I/O between two
// /proc/stat readings, 0 where they do not tell.
func busyShare(before, after string) float64 {
	t0, i0 := cpuTimes(before)
	t1, i1 := cpuTimes(after)
	if t1 <= t0 {
		return 0
	}
	return min(1, max(0, 1-(i1-i0)/(t1-t0)))
}

// cpuTimes is the total and idle (idle + iowait) ticks of the first line of
// /proc/stat. Guest time is already inside user, so only 8 fields count.
func cpuTimes(stat string) (total, idle float64) {
	line, _, _ := strings.Cut(stat, "\n")
	fields := strings.Fields(line)
	for i := 1; i < len(fields) && i <= 8; i++ {
		n, err := strconv.ParseFloat(fields[i], 64)
		if err != nil {
			return 0, 0
		}
		total += n
		if i == 4 || i == 5 {
			idle += n
		}
	}
	return total, idle
}

// overloaded is the decision: the 1-minute load average exceeds the CPU count.
func overloaded(load float64, cpus int) bool {
	return cpus > 0 && load > float64(cpus)
}

// loadForJobs is the load reader defaultJobs uses when neither -j nor
// GATE_JOBS nor a config jobs key set a cap. A test replaces it.
var loadForJobs = currentLoad

// defaultJobs is the concurrency cap when the caller did not set one: none,
// unless the load exceeds nproc, then nproc/2 (at least 1).
func defaultJobs(read func() (float64, int)) int {
	load, cpus := read()
	if !overloaded(load, cpus) {
		return 0
	}
	return max(1, cpus/2)
}

// loadWaiter holds a run back while the machine is oversubscribed, reporting
// the wait once.
type loadWaiter struct {
	env    env.Env
	stderr io.Writer
	quiet  bool
	read   func() (float64, int)
	poll   time.Duration
	bound  time.Duration
	max    float64
	once   sync.Once
	waited time.Duration
}

func newLoadWaiter(opts options, stderr io.Writer) *loadWaiter {
	if opts.noLoadWait || envOn(opts.environ().Getenv, loadWaitOffEnv) {
		return nil
	}
	return &loadWaiter{env: opts.environ(), stderr: stderr, quiet: opts.quiet, read: busyCPUs, poll: loadWaitPoll, bound: loadBound(opts.environ(), opts.maxLoadWait), max: opts.maxLoad}
}

// wait holds the whole run back once, before its first gate: the first caller
// polls until the load is at or under loadCeiling, the bound has passed, or
// ctx ends, and every other caller blocks on that and then proceeds. Later
// gates never wait, so load the run itself produced cannot delay it. A nil
// waiter returns at once.
func (w *loadWaiter) wait(ctx context.Context) {
	if w == nil {
		return
	}
	w.once.Do(func() { w.waited = w.poll1(ctx) })
}

// waitedFor is how long the run's one wait took; read it after the gates
// finished. A nil waiter never waited.
func (w *loadWaiter) waitedFor() time.Duration {
	if w == nil {
		return 0
	}
	return w.waited
}

// slept is whether the run's wait held it back at all.
func (w *loadWaiter) slept() bool {
	return w != nil && w.waited >= w.poll
}

func waitedNote(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	return fmt.Sprintf(" (waited %s for load)", d.Round(time.Second))
}

func (w *loadWaiter) poll1(ctx context.Context) time.Duration {
	start := time.Now()
	var ceiling float64
	first, gaveUp, announced := -1.0, false, false
	for {
		load, cpus := w.read()
		ceiling = loadCeiling(w.env, w.max, cpus)
		if first < 0 {
			first = load
		}
		if cpus <= 0 || load <= ceiling {
			break
		}
		if time.Since(start) >= w.bound {
			gaveUp = true
			break
		}
		// Said once, before the wait: the bound can be half an hour of silence.
		if !announced && !w.quiet {
			fmt.Fprintf(w.stderr, "gate: waiting for load (%.1f > %g, up to %s)\n", load, ceiling, w.bound)
		}
		announced = true
		select {
		case <-ctx.Done():
			return time.Since(start)
		case <-time.After(w.poll):
		}
	}
	elapsed := time.Since(start)
	if elapsed >= w.poll {
		anyway := ""
		if gaveUp {
			anyway = ", running anyway"
		}
		fmt.Fprintf(w.stderr, "gate: waited %s for load (%.1f > %g)%s\n", elapsed.Round(time.Second), first, ceiling, anyway)
	}
	return elapsed
}

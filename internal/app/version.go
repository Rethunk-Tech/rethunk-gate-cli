package app

import (
	"cmp"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// resolveVersion works out what to call this build.
//
// The Makefile passes a `git describe` value through -ldflags, but nothing
// does that for `go install`, which would otherwise report the "dev"
// placeholder forever. debug.ReadBuildInfo carries the module version and, for
// a build from a checkout, the VCS revision and dirty flag -- so a go install
// build can name itself without any build tooling at all.
func resolveVersion(ldflags string) string {
	if ldflags != "" && ldflags != "dev" {
		return ldflags
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return cmp.Or(ldflags, "unknown")
	}

	// A tagged install reports its own version, which is what we want. An
	// untagged build gets a synthesized pseudo-version instead --
	// "v0.0.0-20260816043017-0690f029c5af+dirty" -- which is 44 characters
	// of mostly noise for a CLI banner. The short revision below says the
	// same thing in twelve, and once this repo carries tags the branch above
	// takes over and prints the tag.
	if v := info.Main.Version; v != "" && v != "(devel)" && !strings.HasPrefix(v, "v0.0.0-") {
		return v
	}

	var revision string
	var dirty bool
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			dirty = setting.Value == "true"
		}
	}
	if revision == "" {
		return cmp.Or(ldflags, "unknown")
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if dirty {
		revision += "-dirty"
	}
	return revision
}

// writeVersion prints what this binary is and how it will behave.
//
// The second line is the point. A version alone answers "which build" but not
// "why did it do that", and every value on it can be moved by a flag or the
// environment -- which is exactly what a bug report needs and what nobody
// thinks to ask for.
func writeVersion(w io.Writer, e env.Env, ldflags string, timeout, budget time.Duration, memory, waits string) {
	fmt.Fprintf(w, "gate %s (%s, %s/%s)\n",
		resolveVersion(ldflags), runtime.Version(), runtime.GOOS, runtime.GOARCH)
	// Retention is on this line because gate deletes files. Everything else
	// here can be moved by a flag; this one cannot, and it is the only
	// default that destroys something, so leaving it to the documentation
	// makes the line say less than it claims to.
	mem := memory
	if !memoryOn(mem) {
		mem = "off"
	}
	fmt.Fprintf(w, "flags and defaults: timeout %s, budget %s, memory %s, %s, logs %s (kept %d days)\n",
		describeTimeout(timeout), describeTimeout(budget), mem, waits, logDir(e), int(pruneAge.Hours()/24))
}

// describeWaits is the load wait and run lock a run outside any project would
// take: the flags and environment, then ~/.config/gate/config.toml, then the
// built-in values. A project's .gate.toml can still move them.
func describeWaits(opts options, user config.Config) string {
	load := "load wait off"
	if newLoadWaiter(opts, io.Discard) != nil {
		load = fmt.Sprintf("max-load %g, max-load-wait %s", loadCeiling(opts.environ(), user.MaxLoad, runtime.NumCPU()), loadBound(opts.environ(), user.MaxLoadWait))
	}
	lock := "lock " + cmp.Or(user.LockScope, "repo")
	if opts.noLock || envOn(opts.environ().Getenv, noLockEnv) {
		lock = "lock off"
	}
	return load + ", " + lock
}

func describeTimeout(timeout time.Duration) string {
	if timeout <= 0 {
		return "off"
	}
	return timeout.String()
}

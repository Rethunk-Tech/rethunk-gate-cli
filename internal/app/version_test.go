package app

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
)

// version renders the version output for one set of settings.
func version(t *testing.T, ldflags string, timeout, budget time.Duration) string {
	var out bytes.Buffer
	writeVersion(&out, testEnv(t), ldflags, timeout, budget, defaultMemory, "max-load 96, max-load-wait 2m0s, lock repo")
	return out.String()
}

// --version must name the tool and the build. A bare hash like "53984be-dirty"
// gives no tool identity, and a `go install` build without -ldflags must not
// print the "dev" placeholder.
func TestVersionNamesTheToolAndTheBuild(t *testing.T) {
	t.Parallel()
	first, _, _ := strings.Cut(version(t, "v1.2.3", defaultTimeout, defaultBudget), "\n")

	qt.Check(t, qt.IsTrue(strings.HasPrefix(first, "gate v1.2.3 ")),
		qt.Commentf("version line = %q, want it to name the tool and version", first))
	for _, want := range []string{"go1.", "/"} { // toolchain, and GOOS/GOARCH
		qt.Check(t, qt.StringContains(first, want))
	}
}

// A version alone answers "which build" but not "why did it do that". Every
// value on the second line can be moved by a flag, so it has to report the
// values in force rather than the built-in defaults.
func TestVersionSettingsLineReflectsOverrides(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name    string
		timeout time.Duration
		budget  time.Duration
		want    string
	}{
		{name: "default timeout", timeout: defaultTimeout, budget: defaultBudget, want: "timeout 1m"},
		{name: "overridden timeout", timeout: 5 * time.Minute, budget: defaultBudget, want: "timeout 5m"},
		{name: "disabled timeout", timeout: 0, budget: defaultBudget, want: "timeout off"},
		{name: "default budget", timeout: defaultTimeout, budget: defaultBudget, want: "budget 45s"},
		{name: "overridden budget", timeout: defaultTimeout, budget: 15 * time.Second, want: "budget 15s"},
		{name: "disabled budget", timeout: defaultTimeout, budget: 0, want: "budget off"},
	} {
		got := version(t, "v1", c.timeout, c.budget)
		qt.Check(t, qt.StringContains(got, c.want), qt.Commentf("%s: %q", c.name, got))
	}
}

// An -ldflags value wins, and the result is never empty.
//
// The interesting case -- a go install build naming itself from VCS stamps
// instead of the "dev" placeholder -- cannot be asserted from here: a test
// binary carries no vcs.revision, so there is genuinely nothing better for
// resolveVersion to find. That path is covered by building the binary without
// -ldflags and reading its output, which is in the verification steps rather
// than in this suite.
func TestResolveVersionPrefersLdflagsAndIsNeverEmpty(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.Equals(resolveVersion("v9.9.9"), "v9.9.9"))
	qt.Check(t, qt.Not(qt.Equals(resolveVersion(""), "")),
		qt.Commentf("a version line with no version is useless"))
	// The placeholder is not treated as a version, but it is still better than
	// nothing when the build carries no stamps to fall back on.
	qt.Check(t, qt.Equals(resolveVersion("dev"), "dev"))
}

// gate deletes files, and the line whose job is to state the defaults in force
// is where that belongs: every other value on it can be moved by a flag, and
// this is the only one that destroys something.
func TestVersionNamesLogRetention(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	writeVersion(&out, testEnv(t), "v1.2.3", time.Minute, defaultBudget, defaultMemory, "")
	qt.Check(t, qt.StringContains(out.String(), "kept 1 days"), qt.Commentf("version = %q", out.String()))
}

func TestVersionNamesTheMemoryCap(t *testing.T) {
	t.Parallel()
	qt.Check(t, qt.StringContains(version(t, "v1.2.3", defaultTimeout, defaultBudget), "memory "+defaultMemory+","))
	var out bytes.Buffer
	writeVersion(&out, testEnv(t), "v1.2.3", defaultTimeout, defaultBudget, "0", "")
	qt.Check(t, qt.StringContains(out.String(), "memory off,"))
}

// The load wait and the lock are on the line with the values in force: the
// flags and environment, then the user config, then the built-in ones.
func TestVersionNamesTheLoadWaitAndLock(t *testing.T) {
	t.Parallel()
	setenv(t, loadMaxEnv, "")
	setenv(t, loadBoundEnv, "")
	setenv(t, loadWaitOffEnv, "")
	setenv(t, noLockEnv, "")
	user := config.Config{MaxLoad: 32, MaxLoadWait: 30 * time.Minute}
	base := testEnv(t)
	for _, c := range []struct {
		name string
		opts options
		user config.Config
		env  map[string]string
		want string
	}{
		{name: "user config", user: user, want: "max-load 32, max-load-wait 30m0s, lock repo"},
		{name: "env beats user config", user: user, env: map[string]string{loadMaxEnv: "40", loadBoundEnv: "5m"}, want: "max-load 40, max-load-wait 5m0s, lock repo"},
		{name: "worktree lock", user: config.Config{LockScope: "worktree"}, want: ", lock worktree"},
		{name: "flags off", opts: options{noLoadWait: true, noLock: true}, user: user, want: "load wait off, lock off"},
		{name: "env off", env: map[string]string{loadWaitOffEnv: "1", noLockEnv: "1"}, want: "load wait off, lock off"},
		{name: "env 0 and false are unset", user: user, env: map[string]string{loadWaitOffEnv: "0", noLockEnv: "false"}, want: "max-load 32, max-load-wait 30m0s, lock repo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.opts.env = base
			for k, v := range c.env {
				c.opts.env = append(slices.Clone(c.opts.env), k+"="+v)
			}
			qt.Check(t, qt.StringContains(describeWaits(c.opts, c.user), c.want))
		})
	}
}

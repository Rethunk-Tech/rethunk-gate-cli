// Package env carries the environment a run reads and hands to its children.
// A run without one uses the process environment; a test gives each run its
// own, which is what lets tests that set variables run in parallel.
package env

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// Env is a KEY=VALUE list, the shape os.Environ and exec.Cmd.Env use.
// The last entry for a key wins, as it does for a child.
type Env []string

// ActiveRootsVar names the project roots gate is already running gates for;
// config refuses it as a gate's setting, detect skips it in CI files, and the
// runner appends it last.
const ActiveRootsVar = "GATE_ACTIVE_ROOTS"

type ctxKey struct{}

// With returns ctx carrying e. Tests use it to give a run its own environment.
func With(ctx context.Context, e Env) context.Context {
	return context.WithValue(ctx, ctxKey{}, e)
}

// From is the environment ctx carries, else the process environment.
func From(ctx context.Context) Env {
	if e, ok := ctx.Value(ctxKey{}).(Env); ok {
		return e
	}
	return Env(os.Environ())
}

// Lookup is os.LookupEnv over e.
func (e Env) Lookup(key string) (string, bool) {
	prefix := key + "="
	for _, kv := range slices.Backward(e) {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v, true
		}
	}
	return "", false
}

// Getenv is os.Getenv over e.
func (e Env) Getenv(key string) string {
	v, _ := e.Lookup(key)
	return v
}

// Environ is e as a slice a child's Env can hold.
func (e Env) Environ() []string { return append([]string(nil), e...) }

// UserHomeDir is os.UserHomeDir over e.
func (e Env) UserHomeDir() (string, error) {
	name := "HOME"
	if runtime.GOOS == "windows" {
		name = "USERPROFILE"
	}
	if home := e.Getenv(name); home != "" {
		return home, nil
	}
	return "", errors.New("$" + name + " is not defined")
}

// XDGDir is the XDG base directory named by the variable name: its value when
// absolute, which is all the spec lets a reader accept, else home joined with
// rel. An empty home with no usable value is an error.
func XDGDir(lookup func(string) string, home, name string, rel ...string) (string, error) {
	if dir := lookup(name); filepath.IsAbs(dir) {
		return dir, nil
	}
	if home == "" {
		return "", errors.New("neither $" + name + " nor $HOME are defined")
	}
	return filepath.Join(append([]string{home}, rel...)...), nil
}

// XDGDir is the package XDGDir over e's variables and home.
func (e Env) XDGDir(name string, rel ...string) (string, error) {
	home, _ := e.UserHomeDir()
	return XDGDir(e.Getenv, home, name, rel...)
}

// UserCacheDir is os.UserCacheDir over e.
func (e Env) UserCacheDir() (string, error) { return e.XDGDir("XDG_CACHE_HOME", ".cache") }

// TempDir is os.TempDir over e.
func (e Env) TempDir() string {
	if dir := e.Getenv("TMPDIR"); dir != "" {
		return dir
	}
	return fallbackTempDir()
}

// lookCache remembers hits only, keyed by the PATH they were found on, so a
// tool installed mid-run is still found and tests with different PATHs never
// share an answer. A hit is re-stat-ed once, which is cheaper than the walk.
var (
	lookMu    sync.Mutex
	lookCache = map[lookKey]string{}
)

type lookKey struct{ path, name string }

// LookPath is exec.LookPath against e's PATH. A name with a separator is
// checked as given; a relative PATH entry is skipped, as exec refuses it.
func (e Env) LookPath(name string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		return exec.LookPath(name)
	}
	pathVar := e.Getenv("PATH")
	key := lookKey{pathVar, name}
	lookMu.Lock()
	cached, ok := lookCache[key]
	lookMu.Unlock()
	if ok {
		if hit, err := exec.LookPath(cached); err == nil {
			return hit, nil
		}
	}
	for _, dir := range filepath.SplitList(pathVar) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			lookMu.Lock()
			lookCache[key] = path
			lookMu.Unlock()
			return path, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// Command is exec.CommandContext resolved against e's PATH, with e as the
// child's environment. A caller that builds its own Env overwrites it.
func (e Env) Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	// A name with a separator is the caller's path, resolved against the
	// command's own directory, not looked up; an empty one is left to os/exec.
	if name == "" || strings.ContainsRune(name, filepath.Separator) {
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // callers pass their own argv
		cmd.Env = e.Environ()
		return cmd
	}
	path, err := e.LookPath(name)
	if err != nil {
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // callers pass their own argv
		cmd.Err = err
		return cmd
	}
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // callers pass their own argv
	cmd.Args[0] = name
	cmd.Env = e.Environ()
	return cmd
}

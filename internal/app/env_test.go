package app

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// testEnvs holds what each test changed in the environment gate runs with,
// in order; an entry without "=" removes its key. t.Setenv changes the process
// and so forbids t.Parallel; a test changes its own view here instead.
var testEnvs sync.Map // test name -> changes

// testEnv is the environment of t: the process environment plus what the test changed.
func testEnv(t testing.TB) env.Env {
	t.Helper()
	e := env.Env(os.Environ())
	// A subtest sees what its parents changed, so each name along the path counts.
	var changes []string
	name := t.Name()
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '/' {
			v, _ := testEnvs.Load(name[:i])
			c, _ := v.([]string)
			changes = append(changes, c...)
		}
	}
	for _, c := range changes {
		if key, _, set := strings.Cut(c, "="); set {
			e = e.Set(key, c[len(key)+1:])
			continue
		}
		var kept env.Env
		for _, kv := range e {
			if !strings.HasPrefix(kv, c+"=") {
				kept = append(kept, kv)
			}
		}
		e = kept
	}
	return e
}

func addChange(t *testing.T, change string) {
	t.Helper()
	v, loaded := testEnvs.Load(t.Name())
	if !loaded {
		t.Cleanup(func() { testEnvs.Delete(t.Name()) })
	}
	prev, _ := v.([]string)
	testEnvs.Store(t.Name(), append(slices.Clone(prev), change))
}

// setenv is t.Setenv for the environment gate reads, which only this test sees.
func setenv(t *testing.T, key, value string) {
	t.Helper()
	addChange(t, key+"="+value)
}

// unsetenv removes key from the environment gate sees in t.
func unsetenv(t *testing.T, key string) {
	t.Helper()
	addChange(t, key)
}

func getenv(t testing.TB, key string) string {
	t.Helper()
	return testEnv(t).Getenv(key)
}

// testCtx is t's context carrying its environment.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	return env.With(t.Context(), testEnv(t))
}

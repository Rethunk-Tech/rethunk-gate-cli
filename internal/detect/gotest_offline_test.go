package detect

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	"github.com/go-quicktest/qt"
)

// An uncached dependency must fail the listing at once, never wait on a
// proxy: the check runs in `gate --list` and `gate doctor`.
func TestGoTestsCompileEverythingStaysOffline(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module x\n\ngo 1.22\n\nrequire example.com/nope v1.0.0\n")
	testutil.Write(t, root, "go.sum", "example.com/nope v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\nexample.com/nope v1.0.0/go.mod h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n")
	testutil.Write(t, root, "a.go", "package x\n\nimport _ \"example.com/nope\"\n")
	e := env.Env{"PATH=" + env.From(t.Context()).Getenv("PATH"), "HOME=" + t.TempDir(), "GOMODCACHE=" + t.TempDir(), "GOPROXY=http://192.0.2.1"}
	ctx, cancel := context.WithTimeout(env.With(t.Context(), e), 4*time.Second)
	defer cancel()

	start := time.Now()
	qt.Check(t, qt.IsFalse(goTestsCompileEverything(ctx, root)))
	qt.Check(t, qt.IsTrue(time.Since(start) < 3*time.Second))
}

// go list stamps VCS info by running git status, which would run the
// project's core.fsmonitor hook: detection must tell go not to.
func TestGoTestsCompileEverythingSpawnsNoGit(t *testing.T) {
	root := t.TempDir()
	gitRepo(t, root)
	testutil.Write(t, root, "go.mod", "module x\n\ngo 1.22\n")
	testutil.Write(t, root, "main.go", "package main\n\nfunc main() {}\n")
	shim, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	testutil.Write(t, shim, "git", "#!/bin/sh\necho \"$@\" >> "+calls+"\nexit 1\n")
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(shim, "git"), 0o755))) //nolint:gosec // fixture git must be executable
	base := env.From(t.Context())
	e := env.Env{"PATH=" + shim + string(os.PathListSeparator) + base.Getenv("PATH"), "HOME=" + t.TempDir(), "GOCACHE=" + t.TempDir(), "GOMODCACHE=" + t.TempDir()}
	ctx, cancel := context.WithTimeout(env.With(t.Context(), e), 20*time.Second)
	defer cancel()

	qt.Check(t, qt.IsFalse(goTestsCompileEverything(ctx, root)))
	logged, _ := os.ReadFile(filepath.Clean(calls))
	qt.Check(t, qt.Equals(string(logged), ""), qt.Commentf("go list ran git"))
}

// A Makefile build target outranks the convention build gate, so deciding
// that gate (the slow go list) is skipped: with no go on PATH the listing
// would fail and add the gate.
func TestGoListIsSkippedWhenAMakefileOwnsBuild(t *testing.T) {
	t.Parallel()
	ctx := withPath(t, t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module x\n\ngo 1.22\n")
	testutil.Write(t, root, "Makefile", "build:\n\tgo build ./...\n")
	gates, _ := goConventionGates(ctx, root, &Project{Root: root, env: env.From(ctx)})
	for _, g := range gates {
		qt.Check(t, qt.Not(qt.Equals(g.Name, "build")), qt.Commentf("convention build gate added"))
	}
}

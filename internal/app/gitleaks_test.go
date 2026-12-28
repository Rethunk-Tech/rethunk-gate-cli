package app

import (
	"os"
	"testing"

	"github.com/go-quicktest/qt"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestGitleaksSinceChoosesTheRangeOrFallsBackToFullHistory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, ".gitleaks.toml", "title = \"a\"\n")
	testutil.CommitAll(t, root)
	first := testutil.Git(t, root, "rev-parse", "HEAD")
	testutil.Write(t, root, "f", "x")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "--quiet", "-m", "second")

	ctx := testCtx(t)
	e := testEnv(t)
	good := record{
		Schema: recordSchema, Head: first, Version: "v1", GitleaksCfg: gitleaksFingerprint(root),
		Gates: []result{{Name: gitleaksRole, Status: "ok"}},
	}
	rng, ok := gitleaksSince(ctx, e, root, "v1", good)
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(rng, first+"..HEAD"))

	noPass := good
	noPass.Gates = []result{{Name: gitleaksRole, Status: "fail"}}
	otherVersion := good
	otherVersion.Version = "v0"
	otherCfg := good
	otherCfg.GitleaksCfg = "stale"
	notAncestor := good
	notAncestor.Head = "0123456789012345678901234567890123456789"
	for name, rec := range map[string]record{"no passing result": noPass, "version": otherVersion, "config": otherCfg, "not an ancestor": notAncestor, "no record": {}} {
		_, ok := gitleaksSince(ctx, e, root, "v1", rec)
		qt.Check(t, qt.IsFalse(ok), qt.Commentf("%s", name))
	}
}

// A new gate build keeps the range, and --force re-runs the gate over it; only a new
// gitleaks version widens the scan.
func TestScanSinceLastPassKeysOnTheGitleaksVersionAndSurvivesForce(t *testing.T) {
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, ".gitleaks.toml", "title = \"a\"\n")
	testutil.CommitAll(t, root)
	first := testutil.Git(t, root, "rev-parse", "HEAD")
	testutil.Write(t, root, "f", "x")
	testutil.Git(t, root, "add", ".")
	testutil.Git(t, root, "commit", "--quiet", "-m", "second")
	bin := t.TempDir()
	testutil.WriteScript(t, bin, "gitleaks", "#!/bin/sh\necho 8.30.0\n")
	setenv(t, "PATH", bin+string(os.PathListSeparator)+getenv(t, "PATH"))

	ctx := testCtx(t)
	opts := options{env: testEnv(t), root: root, forceCache: true}
	spec := gateSpec{role: gitleaksRole, source: gitleaksSource, argv: []string{"gitleaks", "detect"}}
	rec := record{
		Schema: recordSchema, Root: stored.Canonical(root), Head: first, Version: "8.30.0", GitleaksCfg: gitleaksFingerprint(root),
		Gates: []result{{Name: gitleaksRole, Status: "ok"}},
	}
	qt.Assert(t, qt.IsNil(writeRecord(opts.env, rec)))
	got := scanSinceLastPass(ctx, spec, opts)
	qt.Check(t, qt.DeepEquals(got.argv, []string{"gitleaks", "detect", "--log-opts=" + first + "..HEAD"}))

	rec.Version = "8.29.0"
	qt.Assert(t, qt.IsNil(writeRecord(opts.env, rec)))
	qt.Check(t, qt.DeepEquals(scanSinceLastPass(ctx, spec, opts).argv, spec.argv))

	// An origin default branch bounds the scan when the record cannot, except in CI.
	testutil.Git(t, root, "update-ref", "refs/remotes/origin/main", first)
	setenv(t, "CI", "")
	opts.env = testEnv(t)
	got = scanSinceLastPass(ctx, spec, opts)
	qt.Check(t, qt.DeepEquals(got.argv, []string{"gitleaks", "detect", "--log-opts=" + first + "..HEAD"}))
	// A checkout with no record at all, as every new worktree is.
	fresh := opts
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	fresh.env = testEnv(t)
	qt.Check(t, qt.DeepEquals(scanSinceLastPass(ctx, spec, fresh).argv, got.argv))
	setenv(t, "CI", "true")
	opts.env = testEnv(t)
	qt.Check(t, qt.DeepEquals(scanSinceLastPass(ctx, spec, opts).argv, spec.argv))
}

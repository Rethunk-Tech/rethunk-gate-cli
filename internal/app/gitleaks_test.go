package app

import (
	"testing"

	"github.com/go-quicktest/qt"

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

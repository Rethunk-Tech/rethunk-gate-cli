package detect

import (
	"context"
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

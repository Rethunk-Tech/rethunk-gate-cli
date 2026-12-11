package detect

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// A git that never returns must be cut off by gitDeadline. The shim is
// the test's own argv, found through PATH; exec makes the sleep the killed
// process, so no child keeps the output pipe open past the deadline.
func TestHungGitIsCutOffAtTheDeadline(t *testing.T) {
	// Not parallel: it rewrites gitDeadline, which parallel tests read.
	orig := gitDeadline
	gitDeadline = 500 * time.Millisecond
	t.Cleanup(func() { gitDeadline = orig })

	root := t.TempDir()
	gitRepo(t, root)
	testutil.Write(t, root, "go.mod", "module x\n\ngo 1.22\n")
	shim := t.TempDir()
	testutil.Write(t, shim, "git", "#!/bin/sh\nexec sleep 600\n")
	qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(shim, "git"), 0o755))) //nolint:gosec // fixture program must be executable
	ctx := env.With(t.Context(), env.Env{"PATH=" + shim + string(os.PathListSeparator) + "/usr/bin:/bin", "HOME=" + t.TempDir()})

	start := time.Now()
	_, ok := listGitFiles(ctx, root)
	qt.Check(t, qt.IsFalse(ok))
	qt.Check(t, qt.IsTrue(time.Since(start) < 4*gitDeadline), qt.Commentf("took %s", time.Since(start)))
}

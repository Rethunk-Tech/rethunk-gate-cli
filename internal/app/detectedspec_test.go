package app

import (
	"testing"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
	qt "github.com/go-quicktest/qt"
)

// A configured dir that does not exist makes detectedSpec fail for a detected
// gate; the run must say so and exit nonzero rather than skip the gate.
func TestDetectedSpecErrorFailsTheRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module demo\n\ngo 1.22\n")
	testutil.Write(t, root, "demo.go", "package demo\n")
	testutil.Write(t, root, ".gate.toml", "[gates.test]\ndir = \"missing\"\n")
	_, stderr, code := runGateTest(t, "-C", root, "run", "test")
	qt.Check(t, qt.Not(qt.Equals(code, Success)))
	qt.Check(t, qt.StringContains(stderr, "gates.test.dir"), qt.Commentf("stderr = %q", stderr))
}

package detect

import (
	"testing"

	"github.com/go-quicktest/qt"
)

// Only the parts an entering gate's command names are dropped; a multiplexer
// such as uv is told apart by its subcommand, and a resolved path by its name.
func TestWithoutToolsKeepsWhatTheEnteringGateNeverRuns(t *testing.T) {
	t.Parallel()
	g := packageGate("host", "/r/host", []Gate{
		{Name: "lint", Argv: []string{"uv", "run", "/r/host/.venv/bin/ruff", "check", "."}},
		{Name: "test", Argv: []string{"uv", "run", "pytest"}},
		{Name: "vuln", Argv: []string{"/usr/bin/uv", "audit"}},
	})
	g.Source = "nested project host: lint, test, vuln as detected there"

	whole, roles := WithoutTools(g, "\nuv run deptry .")
	qt.Check(t, qt.DeepEquals(roles, []string{"lint", "test", "vuln"}))
	qt.Check(t, qt.Equals(whole.Summary, g.Summary))

	kept, roles := WithoutTools(g, "\nuv run ruff check . && uv audit")
	qt.Check(t, qt.DeepEquals(roles, []string{"test"}))
	qt.Check(t, qt.DeepEquals(kept.Argv, []string{"sh", "-c", "uv run pytest"}))
	qt.Check(t, qt.Equals(kept.Source, "nested project host: test as detected there"))

	// The keying itself: one multiplexer, told apart by what it runs.
	qt.Check(t, qt.Equals(enteredKey([]string{"/x/uv", "audit"}), "uv audit"))
	qt.Check(t, qt.Equals(enteredKey([]string{"uv", "run", "deptry", "."}), "deptry"))
	qt.Check(t, qt.Equals(enteredKey([]string{"uv", "tool", "run", "x"}), "uv tool"))

	none, roles := WithoutTools(g, "\nuv run ruff check . && uv run pytest && uv audit")
	qt.Check(t, qt.HasLen(roles, 0))
	qt.Check(t, qt.HasLen(none.Parts, 0))
}

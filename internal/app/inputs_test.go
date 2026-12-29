package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

// A pass depends on each linked folder's content, checkout or plain.
func TestLinkedInputsDecideReuse(t *testing.T) {
	t.Parallel()
	for _, checkout := range []bool{true, false} {
		t.Run(map[bool]string{true: "checkout", false: "plain"}[checkout], func(t *testing.T) {
			t.Parallel()
			root, marker := unchangedSkipRepo(t)
			sib := t.TempDir()
			write := func(name, body string) {
				qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(sib, name), []byte(body), 0o600)))
			}
			commit := func() {
				if checkout {
					testutil.Git(t, sib, "add", "a.txt")
					testutil.Git(t, sib, "commit", "--quiet", "--allow-empty", "-m", "c")
				}
			}
			write("a.txt", "one")
			if checkout {
				testutil.Git(t, sib, "init", "--quiet")
			}
			commit()
			rel, err := filepath.Rel(root, sib)
			qt.Assert(t, qt.IsNil(err))
			config := filepath.Join(root, ".gate.toml")
			data, err := os.ReadFile(filepath.Clean(config))
			qt.Assert(t, qt.IsNil(err))
			data = append([]byte("inputs = ["+strconvQuote(rel)+"]\n"), data...)
			qt.Assert(t, qt.IsNil(os.WriteFile(config, data, 0o600)))
			testutil.Git(t, root, "commit", "--quiet", "-am", "inputs")

			runs := 0
			check := func(step string, ran bool) {
				if ran {
					runs++
				}
				runPassed(t, root)
				qt.Assert(t, qt.Equals(markerHits(t, marker, "ran"), runs), qt.Commentf("%s", step))
			}
			check("first", true)
			check("unchanged", false)
			write("a.txt", "two")
			_, _, code := runGateTest(t, "-C", root, "record")
			qt.Check(t, qt.Equals(code, recordNotFresh))
			check("edit", true)
			commit()
			check("commit", checkout)
			write("new.txt", "x")
			check("untracked", true)
			qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(sib, "new.txt"))))
			check("removed again", true)
			write("a.txt", "three")
			write("a.txt", "two")
			check("same content", false)

			qt.Assert(t, qt.IsNil(os.RemoveAll(sib)))
			_, stderr, code := runGateTest(t, "-C", root)
			qt.Check(t, qt.Equals(code, InvalidUsage))
			qt.Check(t, qt.StringContains(stderr, "is not a folder"))
		})
	}
}

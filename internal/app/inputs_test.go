package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(path), 0o700)))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(body), 0o600)))
}

// addInputs puts the key above root's config and commits it.
func addInputs(t *testing.T, root, lines string) {
	t.Helper()
	config := filepath.Join(root, ".gate.toml")
	data, err := os.ReadFile(filepath.Clean(config))
	qt.Assert(t, qt.IsNil(err))
	writeFile(t, config, lines+string(data))
	testutil.Git(t, root, "commit", "--quiet", "-am", "inputs")
}

// A pass depends on the content of each entry, checkout or plain, not on its
// history.
func TestLinkedInputsDecideReuse(t *testing.T) {
	t.Parallel()
	for _, checkout := range []bool{true, false} {
		t.Run(map[bool]string{true: "checkout", false: "plain"}[checkout], func(t *testing.T) {
			t.Parallel()
			root, marker := unchangedSkipRepo(t)
			sib := t.TempDir()
			write := func(name, body string) { writeFile(t, filepath.Join(sib, name), body) }
			write("src/a.txt", "one")
			write("one.txt", "one")
			write(".gitignore", "*.log\n")
			if checkout {
				testutil.Git(t, sib, "init", "--quiet")
			}
			rel, err := filepath.Rel(root, sib)
			qt.Assert(t, qt.IsNil(err))
			addInputs(t, root, "inputs = ["+strconvQuote(rel+"/src")+", "+strconvQuote(rel+"/one.txt")+"]\n")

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
			write("src/a.txt", "two")
			_, _, code := runGateTest(t, "-C", root, "record")
			qt.Check(t, qt.Equals(code, recordNotFresh))
			check("edit", true)
			if checkout {
				testutil.Git(t, sib, "add", ".")
				testutil.Git(t, sib, "commit", "--quiet", "-m", "c")
				check("commit of the same content", false)
			}
			write("src/new.txt", "x")
			check("new file", true)
			qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(sib, "src/new.txt"))))
			check("removed again", true)
			write("src/x.log", "x")
			write("src/node_modules/m.js", "x")
			write("outside.txt", "x")
			write("src/a.txt", "three")
			write("src/a.txt", "two")
			check("same content, ignored and outside files", false)
			qt.Assert(t, qt.IsNil(os.Chmod(filepath.Join(sib, "src/a.txt"), 0o700)))
			check("mode", true)
			write("one.txt", "two")
			check("file entry", true)

			qt.Assert(t, qt.IsNil(os.RemoveAll(sib)))
			check("absent", true)
			check("still absent", false)
			write("src/a.txt", "two")
			check("back", true)
		})
	}
}

// A named run and another worktree's pass depend on the entries too: a pass
// taken in a worktree beside copies the install step made is the main
// checkout's beside the clone, until the clone changes.
func TestLinkedInputsAcrossCopiesAndNamedRuns(t *testing.T) {
	t.Parallel()
	made, marker := unchangedSkipRepo(t)
	base := t.TempDir()
	root, clone := filepath.Join(base, "main"), filepath.Join(base, "sib")
	qt.Assert(t, qt.IsNil(os.Rename(made, root)))
	writeFile(t, filepath.Join(clone, "src/a.txt"), "one")
	testutil.Git(t, clone, "init", "--quiet")
	testutil.Git(t, clone, "add", ".")
	testutil.Git(t, clone, "commit", "--quiet", "-m", "c")
	pre := "test -d ../sib || { mkdir ../sib && cp -a " + clone + "/src ../sib/ && touch ../sib/.copy; }"
	addInputs(t, root, "inputs = [\"../sib/src\"]\ninstall = { pre = "+strconvQuote(pre)+" }\n")
	wt := filepath.Join(t.TempDir(), "wt")
	testutil.Git(t, root, "worktree", "add", "--quiet", "--detach", wt)

	runPassed(t, wt)
	qt.Check(t, qt.StringContains(runPassed(t, root), "gate: reused the pass from "+stored.Canonical(wt)))
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 1))
	// The stamp is the copy's, made after the config was read.
	runPassed(t, root, "run", "g0")
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 1))

	writeFile(t, filepath.Join(clone, "src/a.txt"), "two")
	runPassed(t, root, "run", "g0")
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 2))
	writeFile(t, filepath.Join(clone, "src/a.txt"), "three")
	runPassed(t, root)
	qt.Check(t, qt.Equals(markerHits(t, marker, "ran"), 3))
}

// A change made while the gates run is not what they passed on.
func TestLinkedInputsChangedDuringRun(t *testing.T) {
	t.Parallel()
	sib := filepath.Join(t.TempDir(), "a.txt")
	writeFile(t, sib, "one")
	root := project(t, "", "[gates.g0]\nrun = "+strconvQuote("echo two > "+sib)+"\n", true)
	rel, err := filepath.Rel(root, sib)
	qt.Assert(t, qt.IsNil(err))
	addInputs(t, root, "inputs = ["+strconvQuote(rel)+"]\n")
	runPassed(t, root)
	_, _, code := runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh))
}

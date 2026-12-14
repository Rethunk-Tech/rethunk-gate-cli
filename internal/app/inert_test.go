package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestInertMatch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		glob, path string
		want       bool
	}{
		{"docs/**", "docs/a/b.md", true},
		{"docs/**", "docs", true},
		{"docs/**", "src/docs/a.md", false},
		{"**/*.md", "README.md", true},
		{"**/*.md", "a/b/c.md", true},
		{"**/*.md", "a/b/c.go", false},
		{"*.md", "a/b.md", false},
	} {
		qt.Check(t, qt.Equals(inertMatch(c.glob, c.path), c.want), qt.Commentf("%s ~ %s", c.glob, c.path))
	}
}

// Convention gates keep to their own list; the top-level one is for the rest.
func TestConventionGatesIgnoreTopLevelInert(t *testing.T) {
	t.Parallel()
	st := &runState{opts: options{gates: []gateSpec{
		{role: "gitleaks"}, {role: "build"}, {role: "markdown", hasInert: true, inert: []string{"x/**"}},
	}}}
	st.applyConfig(t.Context(), config.Config{Inert: []string{"docs/**"}}, nil)
	qt.Check(t, qt.HasLen(st.opts.gates[0].inert, 0))
	qt.Check(t, qt.DeepEquals(st.opts.gates[1].inert, []string{"docs/**"}))
	qt.Check(t, qt.DeepEquals(st.opts.gates[2].inert, []string{"x/**"}))
}

type inertRepo struct {
	t    *testing.T
	root string
	logs string
}

// newInertRepo is a committed project whose gates `build` (the top-level inert
// list) and `strict` (inert = []) each append a line to a log outside it, and
// that has passed once.
func newInertRepo(t *testing.T) *inertRepo {
	t.Helper()
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	r := &inertRepo{t: t, root: t.TempDir(), logs: t.TempDir()}
	testutil.Write(t, r.root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, r.root, "src/x.go", "package x\n")
	testutil.Write(t, r.root, "docs/a.md", "a\n")
	r.writeConfig("")
	committedRepo(t, r.root)
	_, errOut, code := runGateTest(t, "-C", r.root, "--timeout", "0")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", errOut))
	return r
}

func (r *inertRepo) writeConfig(extra string) {
	testutil.Write(r.t, r.root, ".gate.toml", "inert = [\"docs/**\"]\n"+extra+
		"[gates.build]\nrun = 'echo x >> "+filepath.Join(r.logs, "build")+"'\n\n"+
		"[gates.strict]\ninert = []\nrun = 'echo x >> "+filepath.Join(r.logs, "strict")+"'\n")
}

func (r *inertRepo) commit(file, body string) {
	testutil.Write(r.t, r.root, file, body)
	testutil.Git(r.t, r.root, "add", ".")
	testutil.Git(r.t, r.root, "commit", "--quiet", "-m", "c")
}

func (r *inertRepo) runs(gate string) int {
	data, _ := os.ReadFile(filepath.Join(r.logs, gate)) //nolint:gosec // a fixture log under t.TempDir
	return strings.Count(string(data), "x")
}

func (r *inertRepo) run() string {
	stdout, errOut, code := runGateTest(r.t, "-C", r.root, "--timeout", "0")
	qt.Assert(r.t, qt.Equals(code, Success), qt.Commentf("stderr = %q", errOut))
	return stdout
}

func TestInertReuse(t *testing.T) {
	t.Run("docs-only commit reuses build, strict runs", func(t *testing.T) {
		r := newInertRepo(t)
		first := readRecord(t, r.root)
		r.commit("docs/b.md", "b\n")
		out := r.run()
		qt.Check(t, qt.StringContains(out, "gate: reused  build  (inert since "))
		qt.Check(t, qt.Equals(r.runs("build"), 1))
		qt.Check(t, qt.Equals(r.runs("strict"), 2))

		rec := readRecord(t, r.root)
		qt.Check(t, qt.IsFalse(rec.Partial))
		qt.Check(t, qt.Equals(rec.Base, first.Tree))
		for i, g := range rec.Gates {
			qt.Check(t, qt.Equals(g.Reused, g.Name == "build"))
			if g.Name == "build" {
				// Chained reuse never refreshes the age.
				qt.Check(t, qt.IsTrue(g.RanAt.Equal(first.Gates[i].RanAt)))
			}
		}
	})
	t.Run("chained reuse keeps the original ran_at", func(t *testing.T) {
		r := newInertRepo(t)
		first := readRecord(t, r.root)
		r.commit("docs/b.md", "b\n")
		r.run()
		r.commit("docs/c.md", "c\n")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 1))
		rec := readRecord(t, r.root)
		for i, g := range rec.Gates {
			if g.Name == "build" {
				qt.Check(t, qt.IsTrue(g.RanAt.Equal(first.Gates[i].RanAt)))
			}
		}
	})
	t.Run("code change runs everything", func(t *testing.T) {
		r := newInertRepo(t)
		r.commit("src/x.go", "package x // 2\n")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 2))
		qt.Check(t, qt.Equals(r.runs("strict"), 2))
	})
	t.Run("untracked file under a non-inert path runs, under an inert one does not", func(t *testing.T) {
		r := newInertRepo(t)
		testutil.Write(t, r.root, "docs/new.md", "n\n")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 1))
		testutil.Write(t, r.root, "src/new.go", "package x\n")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 2))
	})
	t.Run("a rename out of a non-inert path runs", func(t *testing.T) {
		r := newInertRepo(t)
		testutil.Git(t, r.root, "mv", "src/x.go", "docs/x.go")
		testutil.Git(t, r.root, "commit", "--quiet", "-m", "mv")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 2))
	})
	t.Run("a pass older than a day is not reused", func(t *testing.T) {
		r := newInertRepo(t)
		first := readRecord(t, r.root)
		dir, _ := treePassDir(testCtx(t), r.root)
		pass, ok := readTreePass(dir, first.Tree)
		qt.Assert(t, qt.IsTrue(ok))
		for i := range pass.Gates {
			pass.Gates[i].RanAt = time.Now().Add(-25 * time.Hour)
		}
		qt.Assert(t, qt.IsNil(writeRecordAt(filepath.Join(dir, first.Tree+".json"), pass)))
		r.commit("docs/b.md", "b\n")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 2))
	})
	t.Run("a .gate.toml change runs everything", func(t *testing.T) {
		r := newInertRepo(t)
		r.writeConfig("# edited\n")
		r.run()
		qt.Check(t, qt.Equals(r.runs("build"), 2))
		qt.Check(t, qt.Equals(r.runs("strict"), 2))
	})
	t.Run("a sibling branch's pass is not the base", func(t *testing.T) {
		r := newInertRepo(t)
		first := readRecord(t, r.root)
		testutil.Git(t, r.root, "checkout", "--quiet", "-b", "side")
		r.commit("src/x.go", "package x // side\n")
		r.run()
		testutil.Git(t, r.root, "checkout", "--quiet", "-")
		r.commit("docs/b.md", "b\n")
		r.run()
		qt.Check(t, qt.Equals(readRecord(t, r.root).Base, first.Tree))
		qt.Check(t, qt.Equals(r.runs("build"), 2))
	})
}

// --list says what a run would do with each gate that has inert globs.
func TestListSaysWhyAGateWouldRun(t *testing.T) {
	r := newInertRepo(t)
	r.commit("docs/b.md", "b\n")
	stdout, _, code := runGateTest(t, "-C", r.root, "--timeout", "0", "--json", "--list")
	qt.Assert(t, qt.Equals(code, Success))
	var out struct {
		Gates []struct {
			Name  string `json:"name"`
			Inert string `json:"inert"`
		} `json:"gates"`
	}
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &out)))
	for _, g := range out.Gates {
		if g.Name == "build" {
			qt.Check(t, qt.StringContains(g.Inert, "reuse since "))
		}
		if g.Name == "strict" {
			qt.Check(t, qt.Equals(g.Inert, ""))
		}
	}
	r.commit("src/x.go", "package x // 2\n")
	stdout, _, _ = runGateTest(t, "-C", r.root, "--timeout", "0", "--json", "--list")
	qt.Assert(t, qt.IsNil(json.Unmarshal([]byte(stdout), &out)))
	for _, g := range out.Gates {
		if g.Name == "build" {
			qt.Check(t, qt.Equals(g.Inert, "not-inert:src/x.go"))
		}
	}
}

func TestInertOnlyDirt(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "src/x.go", "package x\n")
	testutil.Write(t, root, "docs/a.md", "a\n")
	committedRepo(t, root)
	opts := options{root: root, gates: []gateSpec{
		{role: "build", inert: []string{"docs/**", "**/*.md"}},
		{role: "gitleaks"},
	}}
	qt.Check(t, qt.IsFalse(inertOnlyDirt(t.Context(), opts)), qt.Commentf("clean tree"))
	testutil.Write(t, root, "NOTE.md", "n\n")
	testutil.Write(t, root, "docs/a.md", "b\n")
	qt.Check(t, qt.IsTrue(inertOnlyDirt(t.Context(), opts)), qt.Commentf("docs only"))
	testutil.Write(t, root, "src/x.go", "package y\n")
	qt.Check(t, qt.IsFalse(inertOnlyDirt(t.Context(), opts)), qt.Commentf("mixed"))
	opts.gates[0].inert = nil
	qt.Check(t, qt.IsFalse(inertOnlyDirt(t.Context(), opts)), qt.Commentf("no list"))
}

// A kept docs-only change leaves the record fresh, as dirty already is false.
func TestRecordStaysFreshOverInertDirt(t *testing.T) {
	setenv(t, "XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "test:\n\ttrue\n")
	testutil.Write(t, root, ".gate.toml", "inert = [\"docs/**\"]\n")
	committedRepo(t, root)
	_, errOut, code := runGateTest(t, "-C", root, "--timeout", "0")
	qt.Assert(t, qt.Equals(code, Success), qt.Commentf("stderr = %q", errOut))

	testutil.Write(t, root, "docs/new.md", "n\n")
	_, errOut, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, Success), qt.Commentf("inert dirt: stderr = %q", errOut))

	testutil.Write(t, root, "main.go", "package main\n")
	_, _, code = runGateTest(t, "-C", root, "record")
	qt.Check(t, qt.Equals(code, recordNotFresh), qt.Commentf("code dirt"))
}

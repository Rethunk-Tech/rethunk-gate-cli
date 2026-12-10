package allowed

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(p), 0o750)))
	qt.Assert(t, qt.IsNil(os.WriteFile(p, []byte(body), 0o600)))
}

func TestCollectFollowsLocalCompositeActions(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".github/workflows/ci.yml", `jobs:
  a:
    uses: org/repo/.github/workflows/x.yml@v1
  b:
    steps:
      - uses: actions/checkout@abc # v4
      - uses: "./.github/actions/mine"
      - uses: ./.github/actions/mine
      - run: |
          uses: fake/thing@v1
      - {uses: flow/style@v1}
      - run: echo `+strings.Repeat("x", 70000)+`
`)
	write(t, root, ".github/actions/mine/action.yml", "runs:\n  steps:\n    - uses: EndBug/label-sync@v2\n")
	uses, err := Collect(root)
	qt.Assert(t, qt.IsNil(err))
	var refs []string
	for _, u := range uses {
		refs = append(refs, u.Ref)
	}
	qt.Check(t, qt.DeepEquals(refs, []string{
		"org/repo/.github/workflows/x.yml@v1", "actions/checkout@abc",
		"./.github/actions/mine", "./.github/actions/mine", "flow/style@v1", "EndBug/label-sync@v2",
	}))
}

func TestCheck(t *testing.T) {
	uses := []Use{
		{Ref: "actions/checkout@v4"},
		{Ref: "./x"},
		{Ref: "EndBug/label-sync@v2"},
		{Ref: "org/repo/.github/workflows/x.yml@v1"},
		{Ref: "docker://alpine"},
		{Ref: "evil/x@v1"},
		{Ref: "own/tool/sub@v1"},
		{Ref: "own/shared/.github/workflows/ci.yml@v1"},
	}
	cases := []struct {
		name string
		s    Settings
		want map[string]bool // ref -> fail
	}{
		{"all", Settings{AllowedActions: "all"}, map[string]bool{}},
		{"local_only", Settings{AllowedActions: "local_only"}, map[string]bool{
			"actions/checkout@v4": true, "EndBug/label-sync@v2": true,
			"org/repo/.github/workflows/x.yml@v1": true, "evil/x@v1": true,
		}},
		{"selected", Settings{
			AllowedActions: "selected", GithubOwnedAllowed: true,
			PatternsAllowed: []string{"org/repo/.github/workflows/*@*", "evil/*", "!evil/x@*"},
		}, map[string]bool{"EndBug/label-sync@v2": true, "evil/x@v1": true}},
		{"sha pinning exempts a reusable workflow", Settings{AllowedActions: "all", SHAPinningRequired: true}, map[string]bool{
			"actions/checkout@v4": true, "EndBug/label-sync@v2": true, "evil/x@v1": true, "own/tool/sub@v1": true,
		}},
		{"verified", Settings{
			AllowedActions: "selected", GithubOwnedAllowed: true, VerifiedAllowed: true,
			PatternsAllowed: []string{"org/*"},
		}, map[string]bool{
			"EndBug/label-sync@v2": false, "evil/x@v1": false,
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := map[string]bool{}
			for _, f := range Check(uses, c.s, "own") {
				got[f.Use.Ref] = f.Fail
			}
			qt.Check(t, qt.DeepEquals(got, c.want))
		})
	}
}

func TestLoadFetchesOncePerDay(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	fetch := func(p string) ([]byte, error) {
		calls++
		if p == "repos/o/r/actions/permissions" {
			return []byte(`{"enabled":true,"allowed_actions":"selected"}`), nil
		}
		return []byte(`{"github_owned_allowed":true,"verified_allowed":false,"patterns_allowed":["a/*"]}`), nil
	}
	s, err := Load("o/r", dir, "2026-11-21", fetch)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(s, Settings{AllowedActions: "selected", GithubOwnedAllowed: true, PatternsAllowed: []string{"a/*"}}))
	s2, err := Load("o/r", dir, "2026-11-21", func(string) ([]byte, error) { return nil, errors.New("offline") })
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(s2, s))
	qt.Check(t, qt.Equals(calls, 2))
	_, err = Load("o/r", dir, "2026-11-22", func(string) ([]byte, error) { return nil, errors.New("offline") })
	qt.Check(t, qt.IsNotNil(err))
}

func TestLoadRefetchesACorruptCache(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "o__r-2026-11-21.json", "{")
	fetched := 0
	fetch := func(string) ([]byte, error) {
		fetched++
		return []byte(`{"allowed_actions":"all","sha_pinning_required":true}`), nil
	}
	s, err := Load("o/r", dir, "2026-11-21", fetch)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(fetched, 1))
	qt.Check(t, qt.DeepEquals(s, Settings{AllowedActions: "all", SHAPinningRequired: true}))
}

func TestCheckEnforcesSHAPinningWhenRequired(t *testing.T) {
	uses := []Use{
		{Ref: "actions/checkout@v4"},
		{Ref: "actions/checkout@" + "3d3c42e5aac5ba805825da76410c181273ba90b1"},
		{Ref: "./local"},
		{Ref: "docker://alpine"},
		{Ref: "o/a@abc1234"},
		{Ref: "o/a@3d3c42e5aac5ba805825da76410c181273ba90b"},
		{Ref: "o/r/.github/workflows/ci.yml@v1"},
	}
	var got []string
	for _, f := range Check(uses, Settings{AllowedActions: "all", SHAPinningRequired: true}, "own") {
		got = append(got, f.Use.Ref)
	}
	qt.Check(t, qt.DeepEquals(got, []string{"actions/checkout@v4", "o/a@abc1234", "o/a@3d3c42e5aac5ba805825da76410c181273ba90b"}))
	qt.Check(t, qt.HasLen(Check(uses, Settings{AllowedActions: "all"}, "own"), 0))
}

func TestLoadPrunesOtherDays(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "o__r-2026-11-20.json", "{}")
	write(t, dir, "owners-2026-11-20.json", "{}")
	fetch := func(string) ([]byte, error) { return []byte(`{"allowed_actions":"all"}`), nil }
	_, err := Load("o/r", dir, "2026-11-21", fetch)
	qt.Assert(t, qt.IsNil(err))
	entries, err := os.ReadDir(dir)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.HasLen(entries, 1))
	qt.Check(t, qt.Equals(entries[0].Name(), "o__r-2026-11-21.json"))
}

func TestGlobWithSeveralStars(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{"a/*/b/*@v1", "a/x/b/y@v1", true},
		{"a/*/b/*@v1", "a/x/c/y@v1", false},
		{"*mid*end", "startmidend", true},
		{"*mid*end", "startendmid", false},
		{"octo/*@v1", "octo/x@v1.2", false},
		{"o/*ab*b", "o/ab", false},
		{"o/*ab*b", "o/abb", true},
	} {
		qt.Check(t, qt.Equals(glob(c.pattern, c.s), c.want), qt.Commentf("%s ~ %s", c.pattern, c.s))
	}
}

func TestCheckWarnsOnAnUnverifiableOwner(t *testing.T) {
	s := Settings{AllowedActions: "selected", VerifiedAllowed: true}
	got := Check([]Use{{Ref: "google/x@v1"}}, s, "own")
	qt.Assert(t, qt.HasLen(got, 1))
	qt.Check(t, qt.IsFalse(got[0].Fail))
	qt.Check(t, qt.StringContains(got[0].Reason, "google"))
	qt.Check(t, qt.StringContains(got[0].Reason, "cannot be checked"))
}

func TestLoadReportsASelectedActionsFailure(t *testing.T) {
	for name, second := range map[string]func(string) ([]byte, error){
		"fetch error": func(string) ([]byte, error) { return nil, errors.New("boom") },
		"bad json":    func(string) ([]byte, error) { return []byte("{"), nil },
	} {
		_, err := Load("o/r", t.TempDir(), "2026-11-21", func(p string) ([]byte, error) {
			if p == "repos/o/r/actions/permissions" {
				return []byte(`{"allowed_actions":"selected"}`), nil
			}
			return second(p)
		})
		qt.Check(t, qt.IsNotNil(err), qt.Commentf(name))
	}
}

func TestForgetDropsOnlyThatRepository(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"o__a-2026-01-01.json", "o__b-2026-01-01.json"} {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, n), []byte("{}"), 0o600)))
	}
	Forget("o/a", dir)
	_, errA := os.Stat(filepath.Join(dir, "o__a-2026-01-01.json"))
	_, errB := os.Stat(filepath.Join(dir, "o__b-2026-01-01.json"))
	qt.Check(t, qt.IsNotNil(errA))
	qt.Check(t, qt.IsNil(errB))
}

func TestCheckAllowsGithubOwnedAndFoldsPatternCase(t *testing.T) {
	t.Parallel()
	s := Settings{AllowedActions: "selected", GithubOwnedAllowed: true, PatternsAllowed: []string{"Foo/*"}}
	got := Check([]Use{{Ref: "github/codeql-action@v3"}, {Ref: "foo/bar@v1"}}, s, "own")
	qt.Check(t, qt.HasLen(got, 0), qt.Commentf("%v", got))
}

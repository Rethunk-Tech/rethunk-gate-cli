// Package allowed checks the actions a repository's workflows use against the
// repository's own allowed-actions settings, so a workflow GitHub would refuse
// at startup fails the workflows gate instead of the first push.
package allowed

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/detect"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/doctor"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

// Settings is what the two settings endpoints return, merged.
type Settings struct {
	AllowedActions     string   `json:"allowed_actions"` // all | local_only | selected
	GithubOwnedAllowed bool     `json:"github_owned_allowed"`
	VerifiedAllowed    bool     `json:"verified_allowed"`
	PatternsAllowed    []string `json:"patterns_allowed"`
	SHAPinningRequired bool     `json:"sha_pinning_required"`
}

// Use is one `uses:` reference and where it was written.
type Use struct {
	Ref  string
	File string
	Line int
}

// Finding is a use the settings refuse (Fail) or cannot judge (Warn).
type Finding struct {
	Use    Use
	Fail   bool
	Reason string
}

func (f Finding) String() string {
	level := "unverifiable"
	if f.Fail {
		level = "not allowed"
	}
	return fmt.Sprintf("%s:%d: %s: %s (%s)", f.Use.File, f.Use.Line, f.Use.Ref, level, f.Reason)
}

var usesLine = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*['"]?([^\s'"#]+)`)

// flowUses matches `{uses: X}` mappings written on one line.
var flowUses = regexp.MustCompile(`[{,]\s*uses:\s*['"]?([^\s'",}#]+)`)

// blockScalarKey ends in a `|` or `>` header, whose deeper lines are text.
var blockScalarKey = regexp.MustCompile(`:\s*[|>][+-]?\d*\s*(#.*)?$`)

// Collect lists every `uses:` in the repository's workflows and in the local
// composite actions they call, transitively. Paths in the result are relative
// to root.
func Collect(root string) ([]Use, error) {
	files := detect.WorkflowFiles(root)
	var uses []Use
	seen := map[string]bool{}
	for len(files) > 0 {
		f := files[0]
		files = files[1:]
		if seen[f] {
			continue
		}
		seen[f] = true
		found, err := scan(root, f)
		if err != nil {
			return nil, err
		}
		for _, u := range found {
			uses = append(uses, u)
			if strings.HasPrefix(u.Ref, "./") {
				dir := filepath.Join(root, filepath.FromSlash(u.Ref))
				for _, name := range []string{"action.yml", "action.yaml"} {
					if detect.Exists(filepath.Join(dir, name)) {
						files = append(files, filepath.Join(dir, name))
					}
				}
			}
		}
	}
	return uses, nil
}

func scan(root, path string) ([]Use, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	rel, err := filepath.Rel(root, path)
	if err != nil {
		rel = path
	}
	var uses []Use
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	blockIndent := -1 // indent of the key whose block scalar we are inside
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		indent := detect.Indent(line)
		if blockIndent >= 0 {
			if strings.TrimSpace(line) == "" || indent > blockIndent {
				continue
			}
			blockIndent = -1
		}
		if blockScalarKey.MatchString(line) {
			blockIndent = indent
		}
		m := usesLine.FindStringSubmatch(line)
		if m == nil {
			m = flowUses.FindStringSubmatch(line)
		}
		if m != nil {
			uses = append(uses, Use{Ref: m[1], File: filepath.ToSlash(rel), Line: n})
		}
	}
	return uses, sc.Err()
}

// Check judges each use against s. Local (./) and docker:// references are not
// governed by the allowlist. Under "selected" and "local_only", the repository
// owner's own actions and reusable workflows are allowed without a pattern.
func Check(uses []Use, s Settings, repoOwner string) []Finding {
	var out []Finding
	for _, u := range uses {
		if strings.HasPrefix(u.Ref, "./") || strings.HasPrefix(u.Ref, "docker://") {
			continue
		}
		if s.SHAPinningRequired && !shaPinned(u.Ref) && !reusableWorkflow(u.Ref) {
			out = append(out, Finding{u, true, "the repository requires actions pinned to a full commit SHA"})
			continue
		}
		switch s.AllowedActions {
		case "local_only":
			if repoOwner != "" && strings.EqualFold(ownerOf(u.Ref), repoOwner) {
				continue
			}
			out = append(out, Finding{u, true, "only local actions are allowed"})
		case "selected":
			if f, bad := checkSelected(u, s, repoOwner); bad {
				out = append(out, f)
			}
		}
	}
	return out
}

func ownerOf(ref string) string {
	owner, _, _ := strings.Cut(ref, "/")
	return owner
}

func shaPinned(ref string) bool {
	_, pin, ok := strings.Cut(ref, "@")
	// GitHub accepts only the full 40-character sha under sha_pinning_required.
	return ok && len(pin) == 40 && doctor.IsSHA(strings.ToLower(pin))
}

var workflowRef = regexp.MustCompile(`^[^/@]+/[^/@]+/\.github/workflows/[^@]+\.ya?ml@`)

// reusableWorkflow is exempt from SHA pinning: GitHub lets a reusable workflow
// be referenced by tag even when actions must be pinned.
func reusableWorkflow(ref string) bool { return workflowRef.MatchString(ref) }

func checkSelected(u Use, s Settings, repoOwner string) (Finding, bool) {
	ref := strings.ToLower(u.Ref)
	owner, _, _ := strings.Cut(ref, "/")
	excluded, matched := false, false
	for _, p := range s.PatternsAllowed {
		p = strings.ToLower(strings.TrimSpace(p))
		if neg := strings.HasPrefix(p, "!"); neg && glob(p[1:], ref) {
			excluded = true
		} else if !neg && glob(p, ref) {
			matched = true
		}
	}
	switch {
	case excluded:
		return Finding{u, true, "excluded by a patterns_allowed entry"}, true
	case matched, owner == strings.ToLower(repoOwner), s.GithubOwnedAllowed && (owner == "actions" || owner == "github"):
		return Finding{}, false
	case s.VerifiedAllowed:
		// GitHub offers no API for a marketplace creator's verified badge, so this
		// cannot be judged here.
		return Finding{u, false, owner + " matches no patterns_allowed entry and its verified-creator status cannot be checked"}, true
	}
	return Finding{u, true, "not GitHub-owned and matches no patterns_allowed entry"}, true
}

// glob matches s against a pattern whose only metacharacter is *, which
// matches any run of characters.
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, last)
}

// Fetcher returns the body of a GitHub API path.
type Fetcher func(path string) ([]byte, error)

// Load reads the settings for repo (owner/name) through fetch, reusing a
// same-day answer under cacheDir. Cached bytes are the merged Settings.
func Load(repo, cacheDir, today string, fetch Fetcher) (Settings, error) {
	cache := filepath.Join(cacheDir, strings.ReplaceAll(repo, "/", "__")+"-"+today+".json")
	var s Settings
	prune(cacheDir, today)
	if data, err := os.ReadFile(filepath.Clean(cache)); err == nil && json.Unmarshal(data, &s) == nil {
		return s, nil
	}
	body, err := fetch("repos/" + repo + "/actions/permissions")
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(body, &s); err != nil {
		return s, err
	}
	if s.AllowedActions == "selected" {
		body, err = fetch("repos/" + repo + "/actions/permissions/selected-actions")
		if err != nil {
			return s, err
		}
		if err := json.Unmarshal(body, &s); err != nil {
			return s, err
		}
	}
	if data, err := json.Marshal(s); err == nil && os.MkdirAll(cacheDir, 0o750) == nil {
		_ = stored.WriteAtomic(cache, ".cache-", data)
	}
	return s, nil
}

// Forget drops repo's cached answers, leaving other repositories' alone.
func Forget(repo, cacheDir string) {
	matches, _ := filepath.Glob(filepath.Join(cacheDir, strings.ReplaceAll(repo, "/", "__")+"-*.json"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// prune removes cached answers from any day but today.
func prune(cacheDir, today string) {
	entries, _ := os.ReadDir(cacheDir)
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".json") && !strings.HasSuffix(n, "-"+today+".json") {
			_ = os.Remove(filepath.Join(cacheDir, n))
		}
	}
}

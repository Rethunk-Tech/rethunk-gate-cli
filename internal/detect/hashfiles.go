package detect

import (
	"context"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	hashFilesTerm = regexp.MustCompile(`^hashFiles\(\s*('[^']*'(?:\s*,\s*'[^']*')*)\s*\)\s*(!=|==)\s*''$`)
	quotedArg     = regexp.MustCompile(`'([^']*)'`)
	ifKey         = regexp.MustCompile(`^(?:-\s+)?if:\s*(.*)$`)
)

// stepNeverRuns reports whether the step holding the `run:` at lines[i] is
// guarded by an `if:` made only of hashFiles(...) comparisons against ” that
// the repository at root proves false. Anything else is not decided here.
func stepNeverRuns(ctx context.Context, root string, lines []string, i int) bool {
	isItem := func(j int) bool { return strings.HasPrefix(strings.TrimSpace(lines[j]), "- ") }
	// The step's keys sit one level in from its `- ` marker.
	keys := Indent(lines[i])
	if isItem(i) {
		keys += 2
	}
	start := i
	for start > 0 && !isItem(start) {
		start--
	}
	for j := start; j < len(lines); j++ {
		if IsBlankOrComment(lines[j]) {
			continue
		}
		if j > start && Indent(lines[j]) < keys {
			break
		}
		if m := ifKey.FindStringSubmatch(strings.TrimSpace(lines[j])); m != nil && (j == start || Indent(lines[j]) == keys) {
			return hashFilesGuardFalse(ctx, root, stripComment(strings.TrimSpace(m[1])))
		}
	}
	return false
}

// hashFilesGuardFalse evaluates cond when every `&&` term is a hashFiles
// comparison with ” and reports whether the whole condition is false.
func hashFilesGuardFalse(ctx context.Context, root, cond string) bool {
	memo, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo)
	key := root + "\x00" + cond
	if memo != nil {
		memo.mu.Lock()
		result, hit := memo.hashes[key]
		memo.mu.Unlock()
		if hit {
			return result
		}
	}
	result := hashFilesGuardFalseUncached(ctx, root, cond)
	if memo != nil {
		memo.mu.Lock()
		if memo.hashes == nil {
			memo.hashes = map[string]bool{}
		}
		memo.hashes[key] = result
		memo.mu.Unlock()
	}
	return result
}

func hashFilesGuardFalseUncached(ctx context.Context, root, cond string) bool {
	cond = unquote(cond)
	if rest, ok := strings.CutPrefix(cond, "${{"); ok {
		cond, ok = strings.CutSuffix(strings.TrimSpace(rest), "}}")
		if !ok {
			return false
		}
	}
	falsy := false
	for term := range strings.SplitSeq(cond, "&&") {
		m := hashFilesTerm.FindStringSubmatch(strings.TrimSpace(term))
		if m == nil {
			return false
		}
		var globs []string
		for _, q := range quotedArg.FindAllStringSubmatch(m[1], -1) {
			if strings.HasPrefix(q[1], "!") {
				return false
			}
			globs = append(globs, q[1])
		}
		if matchesAnyFile(ctx, root, globs) == (m[2] == "==") {
			falsy = true
		}
	}
	return falsy
}

// matchesAnyFile reports whether any file the checkout CI sees matches a
// pattern, with hashFiles' rules: slash-separated, relative to the workspace,
// `*` and `?` within one segment, `**` across directories. That checkout is
// what git tracks plus what it would track; where git cannot answer, a walk
// that skips vendored and generated trees stands in.
func matchesAnyFile(ctx context.Context, root string, globs []string) bool {
	files := projectFiles(ctx, root)
	return slices.ContainsFunc(files, func(rel string) bool {
		return slices.ContainsFunc(globs, func(g string) bool {
			return globMatch(strings.Split(strings.TrimPrefix(g, "./"), "/"), strings.Split(rel, "/"))
		}) && Exists(filepath.Join(root, filepath.FromSlash(rel)))
	})
}

func globMatch(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		for k := 0; k <= len(name); k++ {
			if globMatch(pat[1:], name[k:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	ok, _ := path.Match(pat[0], name[0])
	return ok && globMatch(pat[1:], name[1:])
}

package detect

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Use is one `uses:` reference and where it was written.
type Use struct {
	Ref  string
	File string
	Line int
	// Comment is the YAML comment after the reference, "#" included.
	Comment string
}

var usesLine = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*['"]?([^\s'"#]+)`)

// flowUses matches `{uses: X}` mappings written on one line.
var flowUses = regexp.MustCompile(`[{,]\s*uses:\s*['"]?([^\s'",}#]+)`)

// blockScalarKey ends in a `|` or `>` header, whose deeper lines are text.
var blockScalarKey = regexp.MustCompile(`:\s*[|>][+-]?\d*\s*(#.*)?$`)

// WorkflowUses lists every `uses:` in root's workflows and in the local
// composite actions they call, transitively. File is relative to root.
func WorkflowUses(root string) ([]Use, error) {
	return WorkflowUsesRead(root, func(path string) ([]byte, error) { return os.ReadFile(filepath.Clean(path)) })
}

// WorkflowUsesRead is WorkflowUses reading each file through read, so a caller
// that holds the bytes already does not read them again.
func WorkflowUsesRead(root string, read func(path string) ([]byte, error)) ([]Use, error) {
	files := WorkflowFiles(root)
	var uses []Use
	seen := map[string]bool{}
	for len(files) > 0 {
		f := files[0]
		files = files[1:]
		if seen[f] {
			continue
		}
		seen[f] = true
		data, err := read(f)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, f)
		if err != nil {
			rel = f
		}
		for _, u := range ScanUses(string(data)) {
			u.File = filepath.ToSlash(rel)
			uses = append(uses, u)
			if strings.HasPrefix(u.Ref, "./") {
				dir := filepath.Join(root, filepath.FromSlash(u.Ref))
				for _, name := range []string{"action.yml", "action.yaml"} {
					if Exists(filepath.Join(dir, name)) {
						files = append(files, filepath.Join(dir, name))
					}
				}
			}
		}
	}
	return uses, nil
}

// ScanUses lists the `uses:` keys of one workflow or action file, in the block
// form and the one-line flow form. Text inside a block scalar is not a key.
func ScanUses(body string) []Use {
	var uses []Use
	blockIndent := -1 // indent of the key whose block scalar we are inside
	n := 0
	for line := range strings.SplitSeq(body, "\n") {
		n++
		indent := Indent(line)
		if blockIndent >= 0 {
			if strings.TrimSpace(line) == "" || indent > blockIndent {
				continue
			}
			blockIndent = -1
		}
		if blockScalarKey.MatchString(line) {
			blockIndent = indent
		}
		m := usesLine.FindStringSubmatchIndex(line)
		if m == nil {
			m = flowUses.FindStringSubmatchIndex(line)
		}
		if m == nil {
			continue
		}
		u := Use{Ref: line[m[2]:m[3]], Line: n}
		if at := strings.IndexByte(line[m[3]:], '#'); at >= 0 {
			u.Comment = strings.TrimRight(line[m[3]+at:], "\r")
		}
		uses = append(uses, u)
	}
	return uses
}

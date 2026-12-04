package detect

import (
	"regexp"
	"strings"
)

// npxCall is npx as a command word: pnpx and a prose "annpx " do not match.
var npxCall = regexp.MustCompile(`(^|[^A-Za-z0-9])npx `)

// HasNpx reports whether body invokes npx on a line that is not a comment.
func HasNpx(body string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if !IsCommentLine(line) && npxCall.MatchString(line) {
			return true
		}
	}
	return false
}

// ReplaceNpx rewrites each npx invocation to bunx, leaving comment lines and
// words that merely end in npx alone.
func ReplaceNpx(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if !IsCommentLine(line) {
			lines[i] = npxCall.ReplaceAllString(line, "${1}bunx ")
		}
	}
	return strings.Join(lines, "\n")
}

// IsCommentLine reports whether a line is only a YAML or shell comment.
func IsCommentLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "#")
}

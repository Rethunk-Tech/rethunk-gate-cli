package detect

import (
	"path/filepath"
	"slices"
	"strings"
)

// multiplexers are programs whose first argument names the tool that runs,
// so the program's name alone says nothing about what a command covers.
var multiplexers = []string{"uv", "bun", "npm", "pnpm", "yarn", "cargo", "deno", "dotnet"}

// enteredKey is the text to look for in a command that enters a directory to
// learn whether it already runs argv: toolKey, plus the subcommand of a
// multiplexer, so `uv audit` is not found in `uv run deptry`.
func enteredKey(argv []string) string {
	// A resolved path names the same tool the entering command spells bare.
	argv = slices.Clone(argv)
	if len(argv) > 0 {
		argv[0] = filepath.Base(argv[0])
	}
	key := toolKey(argv)
	if len(argv) > 1 && slices.Contains(multiplexers, key) {
		key += " " + argv[1]
	}
	return key
}

// WithoutTools is the package gate g without the parts whose tool the text of
// the gates entering its directory already names, and the roles left. A gate
// with no part left has no Parts.
func WithoutTools(g Gate, entered string) (Gate, []string) {
	var parts []Gate
	for _, p := range g.Parts {
		key := enteredKey(p.Argv)
		if key == "" || !strings.Contains(entered, key) {
			parts = append(parts, p)
		}
	}
	if len(parts) == len(g.Parts) {
		return g, roleNames(parts)
	}
	if len(parts) == 0 {
		g.Parts = nil
		return g, nil
	}
	kept := packageGate(g.Name, g.Dir, parts)
	if kind, _, ok := strings.Cut(g.Source, " "+g.Name+": "); ok {
		_, roles, _ := strings.Cut(kept.Source, " "+g.Name+": ")
		kept.Source = kind + " " + g.Name + ": " + roles
	}
	return kept, roleNames(parts)
}

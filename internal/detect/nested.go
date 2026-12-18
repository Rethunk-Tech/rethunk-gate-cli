package detect

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// nestedSkipped are directory names no nested project is looked for under:
// installed or vendored code, and fixtures that carry manifests on purpose.
var nestedSkipped = map[string]bool{"node_modules": true, ".venv": true, "vendor": true, "testdata": true}

// nestedMaxDepth is how many directories below the root a manifest is looked
// for when no CI workflow names the directory.
const nestedMaxDepth = 2

// nestedManifests are the files whose presence makes a subdirectory a project
// of its own. package.json is not here: a JavaScript package under a
// workspace is covered by the workspace's gates, so it counts only when CI
// names its directory.
var nestedManifests = []string{"go.mod", "pyproject.toml", "Cargo.toml"}

// nestedCandidates lists the subdirectories, relative to root, that may be
// projects the root's own gates never reach: every directory CI runs commands
// in, then every directory up to nestedMaxDepth down holding a manifest.
// Discovery asks git, so what .gitignore excludes is never found, and skips
// nestedSkipped.
func nestedCandidates(ctx context.Context, root string) []string {
	dirs := slices.Clone(ciPackageDirsContext(ctx, root))
	seen := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		seen[dir] = true
	}
	for _, rel := range slices.Concat(discoverNested(ctx, root), goWorkUses(root), cargoExcludesContext(ctx, root)) {
		if !seen[rel] {
			seen[rel] = true
			dirs = append(dirs, rel)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// goWorkUses are the directories go.work's use directives name, at any depth:
// they are modules the root's ./... never reaches. A go.work git ignores is
// still read, since go itself honours it.
func goWorkUses(root string) []string {
	data, err := readSmall(filepath.Join(root, "go.work"))
	if err != nil {
		return nil
	}
	var dirs []string
	inBlock := false
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		line = strings.TrimSpace(line)
		var arg string
		switch {
		case inBlock && line == ")":
			inBlock = false
		case inBlock:
			arg = line
		case strings.HasPrefix(line, "use") && strings.TrimSpace(strings.TrimPrefix(line, "use")) == "(":
			inBlock = true
		case strings.HasPrefix(line, "use "):
			arg = strings.TrimSpace(strings.TrimPrefix(line, "use"))
		}
		rel := filepath.ToSlash(filepath.Clean(strings.Trim(arg, "\"`")))
		if arg != "" && rel != "." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel) && nestedAllowed(rel) {
			dirs = append(dirs, rel)
		}
	}
	return dirs
}

// cargoExcludes are the directories the root Cargo.toml's [workspace] excludes
// (a nested crate is checked for later): cargo's --workspace never reaches them.
// Glob entries are not expanded.
func cargoExcludes(root string) []string {
	return cargoExcludesContext(context.Background(), root)
}

func cargoExcludesContext(ctx context.Context, root string) []string {
	return cargoManifestFor(ctx, root).excludes
}

type cargoResult struct {
	workspace bool
	excludes  []string
}

func cargoManifestFor(ctx context.Context, root string) cargoResult {
	if memo, _ := ctx.Value(manifestMemoKey{}).(*manifestMemo); memo != nil {
		memo.mu.Lock()
		defer memo.mu.Unlock()
		if result, ok := memo.cargos[root]; ok {
			return result
		}
		result := readCargoManifest(root)
		if memo.cargos == nil {
			memo.cargos = map[string]cargoResult{}
		}
		memo.cargos[root] = result
		return result
	}
	return readCargoManifest(root)
}

func readCargoManifest(root string) cargoResult {
	data, err := readSmall(filepath.Join(root, "Cargo.toml"))
	if err != nil {
		return cargoResult{}
	}
	result := cargoResult{workspace: cargoHasWorkspaceRE.Match(data)}
	table := cargoWorkspaceRE.FindSubmatch(data)
	if table == nil {
		return result
	}
	m := cargoExcludeRE.FindSubmatch(table[1])
	if m == nil {
		return result
	}
	for _, q := range cargoQuotedRE.FindAllSubmatch(m[1], -1) {
		rel := filepath.ToSlash(filepath.Clean(string(q[1])))
		if rel != "." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel) && nestedAllowed(rel) {
			result.excludes = append(result.excludes, rel)
		}
	}
	return result
}

var (
	// The [workspace] table ends at the next table header, so a [package]
	// exclude below it is not the workspace's.
	cargoWorkspaceRE    = regexp.MustCompile(`(?ms)^\s*\[workspace\]\s*$(.*?)(?:^\s*\[|\z)`)
	cargoHasWorkspaceRE = regexp.MustCompile(`(?m)^\s*\[workspace\]`)
	cargoExcludeRE      = regexp.MustCompile(`(?ms)^\s*exclude\s*=\s*\[(.*?)\]`)
	cargoQuotedRE       = regexp.MustCompile(`["']([^"']+)["']`)
)

func discoverNested(ctx context.Context, root string) []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(rel string) {
		dir := filepath.ToSlash(filepath.Dir(rel))
		if dir == "." || strings.Count(dir, "/") >= nestedMaxDepth || !nestedAllowed(dir) || seen[dir] {
			return
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	files := projectFiles(ctx, root)
	for _, f := range files {
		if slices.Contains(nestedManifests, filepath.Base(f)) && Exists(filepath.Join(root, filepath.FromSlash(f))) {
			add(f)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// nestedAllowed reports whether no component of rel is skipped or hidden.
func nestedAllowed(rel string) bool {
	for part := range strings.SplitSeq(rel, "/") {
		if skippedDir(part) {
			return false
		}
	}
	return true
}

// nestedProject reports whether dir is a project of its own that the root's
// gates do not already cover. A nested Python project or crate under a root
// that is one too is taken for a workspace member, except a package.json with
// a lockfile, which is nested only for what the package itself declares.
func nestedProject(ctx context.Context, root, dir string) bool {
	switch {
	case Exists(filepath.Join(dir, "package.json")) && frozenInstall(dir) != nil:
		return !rootWorkspaceMember(ctx, root, dir) || packageDeclaresJS(dir)
	case Exists(filepath.Join(dir, "go.mod")):
		return true
	case Exists(filepath.Join(dir, "pyproject.toml")):
		return !Exists(filepath.Join(root, "pyproject.toml"))
	case Exists(filepath.Join(dir, "Cargo.toml")):
		rel, err := filepath.Rel(root, dir)
		return !Exists(filepath.Join(root, "Cargo.toml")) || (err == nil && slices.Contains(cargoExcludesContext(ctx, root), filepath.ToSlash(rel)))
	}
	return false
}

// rootWorkspaceMember reports whether dir is a crate or Python project the
// root already gates as a workspace member (not excluded).
func rootWorkspaceMember(ctx context.Context, root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return false
	}
	slash := filepath.ToSlash(rel)
	if Exists(filepath.Join(dir, "Cargo.toml")) && Exists(filepath.Join(root, "Cargo.toml")) &&
		!slices.Contains(cargoExcludesContext(ctx, root), slash) {
		return true
	}
	return Exists(filepath.Join(dir, "pyproject.toml")) && Exists(filepath.Join(root, "pyproject.toml"))
}

// packageDeclaresJS reports whether dir's package.json names a role script or
// a JS tool detection would run (typescript, biome, knip).
func packageDeclaresJS(dir string) bool {
	pkg, ok := readPackageFile(filepath.Join(dir, "package.json"))
	if !ok {
		return false
	}
	for _, role := range []string{"build", "lint", "test", "typecheck"} {
		if pkg.Scripts[role] != "" {
			return true
		}
	}
	for _, dep := range []string{"typescript", "@biomejs/biome", "knip"} {
		if _, in := pkg.Dependencies[dep]; in {
			return true
		}
		if _, in := pkg.DevDeps[dep]; in {
			return true
		}
	}
	return false
}

// dropRootOwnedRoles removes convention gates for a toolchain the root
// workspace already runs, so a nested JS package does not duplicate cargo or
// pytest on a shared target/ or venv.
func dropRootOwnedRoles(ctx context.Context, root, dir string, gates []Gate) []Gate {
	if !rootWorkspaceMember(ctx, root, dir) {
		return gates
	}
	var out []Gate
	for _, g := range gates {
		chain, ok := conventionToolchain(g.Source)
		if ok && (chain == "rust" || chain == "python") {
			continue
		}
		out = append(out, g)
	}
	return out
}

// conventionToolchain is the toolchain a convention gate's source names
// ("convention: go" is go), and whether the source is one that can lose a role
// to another toolchain. The workflow and shell conventions own roles no
// toolchain declares, so they never lose one.
func conventionToolchain(source string) (string, bool) {
	rest, ok := strings.CutPrefix(source, "convention: ")
	if !ok {
		return "", false
	}
	name, _, _ := strings.Cut(rest, " ")
	switch name {
	case "go", "rust", "dotnet", "python", "node":
		return name, true
	}
	return "", false
}

// shadowsAcross reports whether a convention gate of chain that lost a role
// to winner lost it to another toolchain. A Makefile target, and a package
// script that wraps node's own tools, are deliberate wrappers of the very
// toolchain they name, so losing to one is the intended outcome; losing a Go
// build to a package.json build is a second toolchain going unrun.
func shadowsAcross(chain, winner string) bool {
	if chain == "node" {
		return false
	}
	if strings.HasPrefix(winner, packageSource) || strings.HasPrefix(winner, turboSource) {
		return true
	}
	other, ok := conventionToolchain(winner)
	return ok && other != chain
}

// shadowedGate folds a toolchain's lost gates into one gate named for the
// toolchain, so both toolchains in a directory run. Where Go code embeds a
// directory the other toolchain builds (`//go:embed all:dist`), the gate is
// serial behind that toolchain's build gate.
func shadowedGate(root, chain string, parts []Gate, proj *Project) Gate {
	g := packageGate(chain, "", parts)
	g.Source = "convention: " + chain + " (roles another source in this directory declared)"
	if chain == "go" && embedsGenerated(root) {
		for i := range proj.Gates {
			// Only another toolchain's build writes what the embed reads; go build writes nothing.
			if proj.Gates[i].Name == "build" && proj.Gates[i].Source != "convention: go" {
				proj.Gates[i].Serial = true
				g.Serial = true
			}
		}
	}
	proj.Notes = append(proj.Notes, chain+" gates share roles with another toolchain here; run together as the "+chain+" gate")
	return g
}

// embedsGenerated reports whether a Go file in root embeds a directory.
func embedsGenerated(root string) bool {
	files, _ := filepath.Glob(filepath.Join(root, "*.go"))
	for _, f := range files {
		data, err := readSmall(f)
		if err == nil && strings.Contains(string(data), "//go:embed") {
			return true
		}
	}
	return false
}

// ciRunsToolchain reports whether the project's workflows run chain's tools,
// so a toolchain a package script wrapper already hides behind (a `gate`
// script that CI calls) is not run again on gate's own say-so. A step that
// names only a wrapper -- `make ci`, `bun run ci` -- runs whatever the target
// or script holds, so that text is read too. A project without workflows has
// nothing to contradict.
func ciRunsToolchain(ctx context.Context, root, chain string) bool {
	files := ciFiles(root)
	if len(files) == 0 || !slices.ContainsFunc(ciTools, func(t ciTool) bool { return t.toolchain == chain }) {
		return true
	}
	pkg, _ := readPackage(ctx, filepath.Join(root, "package.json"))
	found := false
	eachCIRunLine(ctx, root, func(_ string, _ int, line string) {
		found = found || ciRunsChain(root, pkg, line, chain, 0)
	})
	return found
}

// ciRunsChain reports whether one shell line invokes chain's tools, directly
// or through the make target or package script it names. Files are read,
// never run.
func ciRunsChain(root string, pkg PackageJSON, command, chain string, depth int) bool {
	if slices.ContainsFunc(invocationsIn(command, "", 0), func(inv ciInvocation) bool { return inv.chain == chain }) {
		return true
	}
	if depth >= scriptDepth {
		return false
	}
	if m := makeInvocation.FindStringSubmatch(command); m != nil {
		for recipe := range strings.SplitSeq(makeRecipes(root, m[1]), "\n") {
			if ciRunsChain(root, pkg, recipe, chain, depth+1) {
				return true
			}
		}
	}
	for _, seg := range shellSeparators.Split(command, -1) {
		c, ok := parseRun(strings.TrimSpace(seg))
		if !ok {
			continue
		}
		name := c.scriptName()
		body, isScript := pkg.Scripts[name]
		if name != "" && isScript && ciRunsChain(root, pkg, body, chain, depth+1) {
			return true
		}
	}
	return false
}

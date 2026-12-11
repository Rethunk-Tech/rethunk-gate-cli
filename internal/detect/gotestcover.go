package detect

import (
	"context"
	"errors"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

var errGoUnresolved = errors.New("go package graph not resolvable in-process")

// goTestsCompileEverything reports whether `go test ./...` compiles every
// package of the module: each has test files or is a dependency of a test
// binary. A package main nothing imports and without tests is not covered; a
// package of only test files has nothing to build.
//
// It reads import clauses itself instead of asking the toolchain, so it only
// claims what it can see: anything that could make the toolchain's package
// set differ (a workspace, vendoring, a local replace, build flags, an
// unparsable file) is false, and the build gate stays.
func goTestsCompileEverything(ctx context.Context, root string) bool {
	goEnv := goEnvLookup(env.From(ctx))
	if flags := goEnv("GOFLAGS"); strings.Contains(flags, "-tags") || strings.Contains(flags, "-mod") {
		return false
	}
	if goWorkspace(goEnv("GOWORK"), root) {
		return false
	}
	module, ok := goModulePath(root)
	// Under vendoring the toolchain builds dependencies from vendor/.
	if !ok || Exists(filepath.Join(root, "vendor", "modules.txt")) {
		return false
	}
	bctx := build.Default
	if v := goEnv("GOOS"); v != "" {
		bctx.GOOS = v
	}
	if v := goEnv("GOARCH"); v != "" {
		bctx.GOARCH = v
	}
	// Whether cgo is on depends on a C compiler detection cannot ask for, so
	// a module that uses it must be covered both ways.
	bctx.CgoEnabled = true
	pkgs := map[string]*build.Package{}
	if err := goModulePackages(ctx, &bctx, root, module, pkgs); err != nil || !goTestsCover(pkgs) {
		return false
	}
	bctx.CgoEnabled = false
	usesCgo := false
	for importPath, p := range pkgs {
		if len(p.CgoFiles) == 0 && !slices.Contains(p.AllTags, "cgo") {
			continue
		}
		usesCgo = true
		without, err := bctx.ImportDir(p.Dir, 0)
		if _, noGo := errors.AsType[*build.NoGoError](err); noGo {
			delete(pkgs, importPath)
		} else if err != nil {
			return false
		} else {
			pkgs[importPath] = without
		}
	}
	return !usesCgo || goTestsCover(pkgs)
}

// goTestsCover walks the module's own import graph from every package with
// test files, and reports whether that reaches every package with files to
// build.
func goTestsCover(pkgs map[string]*build.Package) bool {
	covered := map[string]bool{}
	var visit func(importPath string)
	visit = func(importPath string) {
		p := pkgs[importPath]
		if p == nil || covered[importPath] {
			return
		}
		covered[importPath] = true
		for _, imp := range p.Imports {
			visit(imp)
		}
	}
	for importPath, p := range pkgs {
		if len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 {
			continue
		}
		visit(importPath)
		for _, imp := range p.TestImports {
			visit(imp)
		}
		for _, imp := range p.XTestImports {
			visit(imp)
		}
	}
	built := 0
	for importPath, p := range pkgs {
		if len(p.GoFiles)+len(p.CgoFiles) == 0 {
			continue
		}
		if !covered[importPath] {
			return false
		}
		built++
	}
	return built > 0
}

// goModulePackages fills pkgs, import path to package, for every directory
// `./...` matches: not dot, underscore, testdata or vendor directories, not
// nested modules. A package imported from one of those stays unresolved.
func goModulePackages(ctx context.Context, bctx *build.Context, dir, importPath string, pkgs map[string]*build.Package) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	hasGo := false
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			hasGo = hasGo || strings.HasSuffix(name, ".go")
			continue
		}
		sub := filepath.Join(dir, name)
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" || Exists(filepath.Join(sub, "go.mod")) {
			continue
		}
		if err := goModulePackages(ctx, bctx, sub, importPath+"/"+name, pkgs); err != nil {
			return err
		}
	}
	if !hasGo {
		return nil
	}
	p, err := bctx.ImportDir(dir, 0)
	if _, noGo := errors.AsType[*build.NoGoError](err); noGo {
		return nil
	}
	if err != nil {
		return errGoUnresolved
	}
	pkgs[importPath] = p
	return nil
}

// goModulePath reads the module path from go.mod. It is not ok when there is
// none, or when a replace points at a local directory: that module's packages
// are outside what the walk resolves.
func goModulePath(root string) (module string, ok bool) {
	data, err := readSmall(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "module" {
			module = strings.Trim(fields[1], "\"`")
		}
		for i, f := range fields[:max(len(fields)-1, 0)] {
			target := strings.Trim(fields[i+1], "\"`")
			if f == "=>" && (strings.HasPrefix(target, ".") || strings.HasPrefix(target, "/") || filepath.IsAbs(target)) {
				return "", false
			}
		}
	}
	return module, module != ""
}

// goWorkspace reports whether a go.work governs root: one named by GOWORK, or
// found in root or a parent.
func goWorkspace(gowork, root string) bool {
	if gowork == "off" {
		return false
	}
	if gowork != "" {
		return true
	}
	dir, err := filepath.Abs(root)
	if err != nil {
		return true
	}
	for {
		if Exists(filepath.Join(dir, "go.work")) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// goEnvLookup resolves a go setting the way the toolchain does: the
// environment, then the `go env -w` file.
func goEnvLookup(e env.Env) func(key string) string {
	file := map[string]string{}
	path := e.Getenv("GOENV")
	if path == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			path = filepath.Join(dir, "go", "env")
		}
	}
	if path != "" && path != "off" {
		data, _ := readSmall(path)
		for line := range strings.SplitSeq(string(data), "\n") {
			if k, v, found := strings.Cut(strings.TrimSpace(line), "="); found {
				file[k] = v
			}
		}
	}
	return func(key string) string {
		if v := e.Getenv(key); v != "" {
			return v
		}
		return file[key]
	}
}

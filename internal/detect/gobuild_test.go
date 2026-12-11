package detect

import (
	"maps"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestGoBuildGateDroppedWhenTestsCompileEveryPackage(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module m\n")
	testutil.Write(t, root, "lib/lib.go", "package lib\n\nfunc F() {}\n")
	testutil.Write(t, root, "app/app.go", "package app\n\nimport \"m/lib\"\n\nfunc G() { lib.F() }\n")
	testutil.Write(t, root, "app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestG(t *testing.T) { G() }\n")
	gates, _ := goConventionGates(t.Context(), root, &Project{})
	qt.Check(t, qt.IsFalse(hasGate(Project{Gates: gates}, "build")))
	qt.Check(t, qt.IsTrue(hasGate(Project{Gates: gates}, "test")))
}

func TestGoBuildGateKeptForAnUntestedMain(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module m\n")
	testutil.Write(t, root, "lib/lib.go", "package lib\n\nfunc F() {}\n")
	testutil.Write(t, root, "lib/lib_test.go", "package lib\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F() }\n")
	testutil.Write(t, root, "cmd/x/main.go", "package main\n\nfunc main() {}\n")
	gates, _ := goConventionGates(t.Context(), root, &Project{})
	qt.Check(t, qt.IsTrue(hasGate(Project{Gates: gates}, "build")))
}

func TestGoBuildGateDroppedForAPackageOfOnlyTestFiles(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module m\n")
	testutil.Write(t, root, "lib/lib.go", "package lib\n\nfunc F() {}\n")
	testutil.Write(t, root, "lib/lib_test.go", "package lib\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F() }\n")
	testutil.Write(t, root, "e2e/e2e_test.go", "package e2e\n")
	gates, _ := goConventionGates(t.Context(), root, &Project{})
	qt.Check(t, qt.IsFalse(hasGate(Project{Gates: gates}, "build")))
}

// The check reads the tree itself, so every shape it cannot be sure of must
// answer false: the build gate stays.
func TestGoTestsCompileEverythingShapes(t *testing.T) {
	t.Parallel()
	const lib = "package lib\n\nfunc F() {}\n"
	const libTest = "package lib\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F() }\n"
	const untestedMain = "package main\n\nfunc main() {}\n"
	for name, tc := range map[string]struct {
		files map[string]string
		env   string
		want  bool
	}{
		"an external test package's imports are covered": {want: true, files: map[string]string{
			"lib/lib_test.go": "package lib_test\n\nimport _ \"m/dep\"\n",
			"dep/dep.go":      "package dep\n",
		}},
		"what ./... does not match needs no cover": {want: true, files: map[string]string{
			"testdata/x/main.go":    untestedMain,
			"_gen/main.go":          untestedMain,
			"web/vendor/x/main.go":  untestedMain,
			"nested/go.mod":         "module n\n",
			"nested/main.go":        untestedMain,
			"tools/tools.go":        "//go:build tools\n\npackage tools\n",
			"lib/zz_plan9_test.go":  "package lib\n\nimport _ \"m/nowhere\"\n",
			"lib/zz_other_plan9.go": "package lib\n",
		}},
		"a test file its build constraint excludes covers nothing": {files: map[string]string{
			"lib/lib_test.go": "//go:build never\n\n" + libTest,
		}},
		"an import only a cgo file makes": {files: map[string]string{
			"lib/c.go":   "package lib\n\nimport \"C\"\n\nimport _ \"m/dep\"\n",
			"dep/dep.go": "package dep\n",
		}},
		"two packages in one directory": {files: map[string]string{"lib/other.go": "package other\n"}},
		"vendored dependencies":         {files: map[string]string{"vendor/modules.txt": ""}},
		"a workspace":                   {files: map[string]string{"go.work": "go 1.22\n\nuse .\n"}},
		"a local replace":               {files: map[string]string{"go.mod": "module m\n\nreplace example.com/x => ../x\n"}},
		"build tags from GOFLAGS":       {env: "GOFLAGS=-tags=integration"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			files := map[string]string{"go.mod": "module m\n", "lib/lib.go": lib, "lib/lib_test.go": libTest}
			maps.Copy(files, tc.files)
			for path, body := range files {
				testutil.Write(t, root, path, body)
			}
			e := env.Env{"GOENV=off", "GOWORK="}
			if tc.env != "" {
				e = append(e, tc.env)
			}
			qt.Check(t, qt.Equals(goTestsCompileEverything(env.With(t.Context(), e), root), tc.want))
		})
	}
}

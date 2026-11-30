package detect

import (
	"testing"

	"github.com/go-quicktest/qt"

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

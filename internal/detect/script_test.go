package detect

import (
	"testing"

	"github.com/go-quicktest/qt"
)

func TestHasRaceFlag(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"go test -race ./...":       true,
		"go test -race=true ./...":  true,
		"go test -race=false ./...": false,
		"go test -racer ./...":      false,
		"go test ./...":             false,
	} {
		qt.Check(t, qt.Equals(HasRaceFlag(text), want), qt.Commentf("%q", text))
	}
}

func TestPackageRunnersMatchNodeManagers(t *testing.T) {
	t.Parallel()
	if len(packageRunners) != len(nodeManagers) {
		t.Fatalf("package runner count = %d, want %d", len(packageRunners), len(nodeManagers))
	}
	for i, manager := range nodeManagers {
		if packageRunners[i] != manager.name {
			t.Errorf("package runner %d = %q, want %q", i, packageRunners[i], manager.name)
		}
	}
}

func TestPackageScript(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		argv   []string
		script string
		ok     bool
	}{
		{[]string{"npm", "run", "ci"}, "ci", true},
		{[]string{"yarn", "ci"}, "ci", true},
		{[]string{"yarn", "install"}, "", false},
		{[]string{"yarn", "--check"}, "", false},
		{[]string{"make", "ci"}, "", false},
	} {
		script, ok := PackageScript(c.argv)
		qt.Check(t, qt.Equals(script, c.script), qt.Commentf("%v", c.argv))
		qt.Check(t, qt.Equals(ok, c.ok), qt.Commentf("%v", c.argv))
	}
}

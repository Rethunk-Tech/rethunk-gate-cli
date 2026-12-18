package detect

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestHashFilesGuardMemoKeepsTheFirstMatchResult(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "evidence.txt")
	if err := os.WriteFile(path, []byte("present"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), manifestMemoKey{}, &manifestMemo{})
	cond := "hashFiles('*.txt') != ''"
	if got := hashFilesGuardFalse(ctx, root, cond); got {
		t.Fatal("matching file made the guard false")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := hashFilesGuardFalse(ctx, root, cond); got {
		t.Fatal("guard result was not reused")
	}
}

func TestBareDashStepGuard(t *testing.T) {
	lines := []string{
		"steps:",
		"  - name: previous",
		"    run: echo previous",
		"  -",
		"    if: hashFiles('missing.txt') != ''",
		"    run: dotnet test",
	}
	items := listItems(lines, 0, len(lines))
	if len(items) != 2 || items[1][0] != 3 {
		t.Errorf("listItems = %v, want two steps with second at 3", items)
	}
	if !stepNeverRuns(t.Context(), t.TempDir(), lines, 5) {
		t.Error("bare-dash step's false guard was missed")
	}
}

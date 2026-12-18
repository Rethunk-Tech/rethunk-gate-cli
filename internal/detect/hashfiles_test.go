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

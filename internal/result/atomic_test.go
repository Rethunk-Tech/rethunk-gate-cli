package result

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteAtomicRemovesTempWhenRenameFails(t *testing.T) {
	parent := t.TempDir()
	destination := filepath.Join(parent, "destination")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(destination, "marker")
	if err := os.WriteFile(marker, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := WriteAtomic(destination, "result-", []byte("replacement")); err == nil {
		t.Fatal("WriteAtomic succeeded replacing a non-empty directory")
	}

	got, err := os.ReadFile(marker) // #nosec G304 -- marker is created under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "unchanged" {
		t.Fatalf("marker = %q, want unchanged", got)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "destination" {
		t.Fatalf("parent entries = %v, want only destination", entries)
	}
}

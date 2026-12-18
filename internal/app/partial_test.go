package app

import (
	"os"
	"strings"
	"testing"
)

func TestReadPartialWhyCapsOversizedFile(t *testing.T) {
	path := t.TempDir() + "/partial"
	line := strings.Repeat("x", 1300) + "\n"
	if err := os.WriteFile(path, []byte(strings.Repeat(line, 60)), 0o600); err != nil {
		t.Fatal(err)
	}

	got := readPartialWhy(path)
	if len(got) == 0 {
		t.Fatal("got no lines")
	}
	if len(got) > 51 {
		t.Fatalf("got %d lines, want at most 51", len(got))
	}
	if got[len(got)-1] != "list was cut" {
		t.Fatalf("last line = %q, want cut note", got[len(got)-1])
	}
}

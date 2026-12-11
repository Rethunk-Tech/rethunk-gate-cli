//go:build unix

package env

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"
)

func TestLookPathCachesHitsOnly(t *testing.T) {
	dir := t.TempDir()
	e := Env{"PATH=" + dir}
	_, err := e.LookPath("gate-lookpath-probe")
	qt.Assert(t, qt.IsNotNil(err))
	tool := filepath.Join(dir, "gate-lookpath-probe")
	qt.Assert(t, qt.IsNil(os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755))) //nolint:gosec // test executable
	got, err := e.LookPath("gate-lookpath-probe")
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(got, tool))
	qt.Assert(t, qt.IsNil(os.Remove(tool)))
	_, err = e.LookPath("gate-lookpath-probe")
	qt.Check(t, qt.IsNotNil(err))
}

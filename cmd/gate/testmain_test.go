package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

var (
	binOnce sync.Once
	binDir  string
	binPath string
	binErr  error
)

// gateBinary builds this package once for every test that runs the real
// binary.
func gateBinary(t *testing.T) string {
	t.Helper()
	binOnce.Do(func() {
		if binDir, binErr = os.MkdirTemp("", "gate-bin"); binErr != nil { //nolint:usetesting // shared by every test, removed in TestMain
			return
		}
		binPath = filepath.Join(binDir, "gate")
		out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, ".").CombinedOutput() //nolint:gosec // binPath is under a fresh temp dir
		if err != nil {
			binErr = &buildError{err: err, out: out}
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
	return binPath
}

type buildError struct {
	err error
	out []byte
}

func (e *buildError) Error() string { return e.err.Error() + ": " + string(e.out) }

// A suite on a loaded host must not sit in gate's load wait.
func TestMain(m *testing.M) {
	if err := os.Setenv("GATE_NO_LOAD_WAIT", "1"); err != nil {
		panic(err)
	}
	code := m.Run()
	if binDir != "" {
		_ = os.RemoveAll(binDir)
	}
	os.Exit(code)
}

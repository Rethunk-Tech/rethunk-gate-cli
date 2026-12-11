package main

import (
	"os"
	"testing"
)

// binDir is the directory gateBinary builds into, removed in TestMain.
var binDir string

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

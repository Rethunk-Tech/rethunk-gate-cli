//go:build unix

package env

import "testing"

func TestTempDirFallsBackToVarTmpNotTmp(t *testing.T) {
	if got := (Env{"TMPDIR=/x"}).TempDir(); got != "/x" {
		t.Errorf("TempDir with TMPDIR = %q, want /x", got)
	}
	if got := (Env{}).TempDir(); got != "/var/tmp" {
		t.Errorf("TempDir without TMPDIR = %q, want /var/tmp", got)
	}
}

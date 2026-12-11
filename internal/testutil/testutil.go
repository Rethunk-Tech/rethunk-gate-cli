// Package testutil plants fixture files for the test suites. Every package
// here is exercised against directories of manifests, so the same two writes
// open almost every case.
//
// It uses testing.T directly rather than go-quicktest: a non-test package
// importing qt would make a test-only dependency part of the build graph.
package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// TreeDigest hashes every file's path and contents under root, so any edit,
// addition or deletion changes the result.
func TreeDigest(t *testing.T, root string) string {
	t.Helper()
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	fsys := r.FS()
	var entries []string
	err = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		entries = append(entries, path+":"+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(sum[:])
}

// Write creates a fixture file at dir/name, making its parents.
func Write(t *testing.T, dir, name, body string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), body, 0o644)
}

// WriteTree creates every fixture file in files, keyed by its path under dir.
func WriteTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		Write(t, dir, name, body)
	}
}

// Read returns a file's body, failing the test when it cannot be read.
func Read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// WriteExecutable plants a no-op runnable file at dir/relPath and returns its
// path. relPath is the full path under dir, so a caller standing in for a tool
// that resolves from node_modules/.bin or .venv/bin names that directory.
func WriteExecutable(t *testing.T, dir, relPath string) string {
	t.Helper()
	path := filepath.Join(dir, relPath)
	writeFile(t, path, "#!/bin/sh\nexit 0\n", 0o755)
	return path
}

// WriteScript plants an executable script at dir/name and returns its path.
// body is the whole file, shebang included. Use it for any script a test then
// runs: it waits out a parallel test's fork that would otherwise still hold
// the file open for writing.
func WriteScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	writeFile(t, path, body, 0o755)
	return path
}

// IsolatePath empties PATH so a check that depends on a tool being installed
// is decided by the fixture rather than by whatever this machine happens to
// have.
func IsolatePath(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// BunWorkflow plants a Bun project whose CI workflow has the gaps doctor
// reports and fix repairs: corepack beside setup-bun, npx in a Bun workspace,
// a floating action ref, and no final gate job.
func BunWorkflow(t *testing.T, dir string) {
	t.Helper()
	Write(t, dir, "package.json", `{"name":"demo"}`)
	Write(t, dir, "bun.lock", "")
	Write(t, dir, ".github/workflows/ci.yml", strings.Join([]string{
		"jobs:",
		"  a:",
		"    strategy:",
		"      matrix:",
		"        include: []",
		"    steps:",
		"      - uses: Rethunk-Tech/gh-actions/setup-bun@main",
		"      - run: corepack enable",
		"      - run: npx tsc",
	}, "\n")+"\n")
}

func writeFile(t *testing.T, path, body string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), perm); err != nil {
		t.Fatal(err)
	}
	awaitForks()
}

// awaitForks returns once no fork that began before it is still running. A
// child forked by a parallel test while the file was open for writing holds
// that descriptor until it execs, and executing the file meanwhile fails with
// ETXTBSY. os/exec holds syscall.ForkLock until the child has exec'd.
func awaitForks() {
	syscall.ForkLock.Lock()
	syscall.ForkLock.Unlock() //nolint:staticcheck // the lock is the barrier; nothing runs inside it
}

// Git runs git in dir under a config that cannot reach the developer's own and
// returns its trimmed combined output. A machine with no git skips the test;
// any other failure fails it, so a broken fixture is never a silent skip.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "protocol.file.allow=always", "-c", "maintenance.auto=false"}, args...)
	cmd := exec.CommandContext(t.Context(), "git", full...) //nolint:gosec // fixed git operations on a test repository
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			t.Skipf("git %v: %v", args, err)
		}
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// CommitAll makes dir a repository with every file committed and returns HEAD.
func CommitAll(t *testing.T, dir string) string {
	t.Helper()
	Git(t, dir, "init", "--quiet")
	Git(t, dir, "add", ".")
	Git(t, dir, "commit", "--quiet", "-m", "first")
	return Git(t, dir, "rev-parse", "HEAD")
}

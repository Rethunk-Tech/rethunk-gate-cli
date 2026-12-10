package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/testutil"
)

func TestOriginOrg(t *testing.T) {
	t.Parallel()
	for remote, want := range map[string]string{
		"https://github.com/Rethunk-Tech/x.git":              "rethunk-tech",
		"git@github.com:Totative/x.git":                      "totative",
		"ssh://git@github.com/AlbinoGeek/x":                  "albinogeek",
		"https://org@dev.azure.com/MyOrg/proj/_git/r":        "myorg",
		"git@ssh.dev.azure.com:v3/MyOrg/proj/r":              "myorg",
		"https://github.com.evil.example/Rethunk-Tech/x.git": "",
		"https://evil.example/github.com/Rethunk-Tech/x":     "",
		"git@gitlab.com:Rethunk-Tech/x.git":                  "",
	} {
		qt.Check(t, qt.Equals(originOrg(remote), want), qt.Commentf("%s", remote))
	}
}

func foreignClone(t *testing.T, origin string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "Makefile", "help:\n\t@echo nothing to do\n")
	testutil.Write(t, root, "package.json", `{"name":"x"}`)
	testutil.Write(t, root, "package-lock.json", "{}")
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", origin}} {
		qt.Assert(t, qt.IsNil(exec.CommandContext(testCtx(t), "git", append([]string{"-C", root}, args...)...).Run())) //nolint:gosec // fixed git arguments against the temp repo
	}
	return root
}

// foreignCloneIsolated is foreignClone with a user config dir of its own, so
// the machine's trusted-orgs cannot trust it.
func foreignCloneIsolated(t *testing.T, origin string) string {
	t.Helper()
	setenv(t, "XDG_CONFIG_HOME", t.TempDir())
	return foreignClone(t, origin)
}

func trustedFor(t *testing.T, root string) bool {
	t.Helper()
	cfg, err := config.Load(testEnv(t), root)
	qt.Assert(t, qt.IsNil(err))
	return trusted(testCtx(t), root, cfg)
}

func TestBareRunRefusesForeignOriginWithoutTrust(t *testing.T) {
	t.Parallel()
	root := foreignCloneIsolated(t, "https://github.com/someone/else.git")

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "--trust"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "install:")))

	_, stderr, code = runGateTest(t, "-C", root, "run", "build")
	qt.Check(t, qt.Equals(code, InvalidUsage), qt.Commentf("role run: %q", stderr))
}

func TestTrustedOrgsComeFromUserConfig(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	setenv(t, "XDG_CONFIG_HOME", cfgDir)
	root := foreignClone(t, "https://github.com/someone/else.git")
	qt.Check(t, qt.IsFalse(trustedFor(t, root)))

	testutil.Write(t, cfgDir, "gate/config.toml", "trusted-orgs = [\"SomeOne\"]\n")
	qt.Check(t, qt.IsTrue(trustedFor(t, root)))
}

func TestOwnGateTomlTrustsAForeignOrigin(t *testing.T) {
	t.Parallel()
	root := foreignCloneIsolated(t, "https://github.com/someone/else.git")
	testutil.Write(t, root, ".gate.toml", "[gates.docs]\nrun = \"true\"\n")
	qt.Check(t, qt.IsTrue(trustedFor(t, root)))
}

func TestSymlinkGateTomlDoesNotTrustAForeignOrigin(t *testing.T) {
	t.Parallel()
	root := foreignCloneIsolated(t, "https://github.com/untrusted/repo.git")
	target := filepath.Join(t.TempDir(), "gate.toml")
	qt.Assert(t, qt.IsNil(os.WriteFile(target, []byte("[gates.docs]\nrun = \"true\"\n"), 0o600)))
	qt.Assert(t, qt.IsNil(os.Symlink(target, filepath.Join(root, config.ProjectFile))))
	qt.Check(t, qt.IsFalse(trustedFor(t, root)))

	_, stderr, code := runGateTest(t, "-C", root)
	qt.Check(t, qt.Equals(code, InvalidUsage))
	qt.Check(t, qt.StringContains(stderr, "--trust"))
	qt.Check(t, qt.Not(qt.StringContains(stderr, "install:")))
}

func TestGithubRepo(t *testing.T) {
	t.Parallel()
	for remote, want := range map[string]string{
		"https://github.com/Rethunk-Tech/x.git":          "Rethunk-Tech/x",
		"https://GitHub.com/Rethunk-Tech/x.git":          "Rethunk-Tech/x",
		"ssh://git@github.com:22/Rethunk-Tech/x.git":     "Rethunk-Tech/x",
		"git@github.com:Rethunk-Tech/x":                  "Rethunk-Tech/x",
		"https://github.com/Rethunk-Tech/x/":             "Rethunk-Tech/x",
		"https://notgithub.com/Rethunk-Tech/x.git":       "",
		"https://github.com.evil.example/Rethunk-Tech/x": "",
		"https://dev.azure.com/o/p/_git/r":               "",
		"https://github.com/Rethunk-Tech":                "",
	} {
		qt.Check(t, qt.Equals(githubRepo(remote), want), qt.Commentf("%s", remote))
	}
}

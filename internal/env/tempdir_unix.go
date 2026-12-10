//go:build unix

package env

// fallbackTempDir is where Env.TempDir lands without TMPDIR: /var/tmp, not
// os.TempDir's /tmp, which is a tmpfs here and the place gate keeps nothing.
func fallbackTempDir() string { return "/var/tmp" }

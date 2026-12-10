//go:build !unix

package env

import "os"

// fallbackTempDir is os.TempDir off unix, where it reads TMP and TEMP.
func fallbackTempDir() string { return os.TempDir() }

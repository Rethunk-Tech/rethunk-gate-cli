package result

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// siblingExts are the files kept beside a record under its stem; prune
// removes them with it.
var siblingExts = []string{durationsExt, FuzzExt}

// FuzzExt is the fuzz rotation state kept beside a record.
const FuzzExt = ".fuzz.tsv"

// SiblingPath is where root's file of one kind lives beside its record:
// ext replaces the record's ".json", as in ".durations.json".
func SiblingPath(e env.Env, root, ext string) (string, error) {
	path, err := Path(e, Canonical(root))
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, ".json") + ext, nil
}

// WriteAtomic replaces path with data through a temp file in the same
// directory, so a reader sees the old file or the new one, never half of one.
// prefix names the temp file.
func WriteAtomic(path, prefix string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), prefix+"*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

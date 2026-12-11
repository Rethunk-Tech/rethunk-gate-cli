// Package fsutil holds file reads shared by detection, config, doctor and fix.
package fsutil

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// MaxFileBytes bounds every project file gate reads: a manifest or
// workflow larger than this is not one.
const MaxFileBytes = 8 << 20

var errNotSmallRegular = errors.New("not a regular file within the size cap")

// ReadSmall reads a project file only when it is a regular file no larger than
// MaxFileBytes, so a symlink to /dev/zero cannot exhaust memory.
func ReadSmall(path string) ([]byte, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readSmallFile(f)
}

// ReadSmallFS is ReadSmall for a file in fsys.
func ReadSmallFS(fsys fs.FS, path string) ([]byte, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readSmallFile(f)
}

func readSmallFile(f fs.File) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxFileBytes {
		return nil, errNotSmallRegular
	}
	return io.ReadAll(io.LimitReader(f, MaxFileBytes))
}

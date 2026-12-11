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
	// One byte over the stat distinguishes a complete read from a file that grew.
	buf := make([]byte, info.Size()+1)
	n, err := io.ReadFull(f, buf)
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return buf[:n], nil
	case err != nil:
		return nil, err
	}
	rest, err := io.ReadAll(io.LimitReader(f, max(MaxFileBytes-int64(n), 0)))
	return append(buf[:n], rest...)[:min(int64(n+len(rest)), MaxFileBytes)], err
}

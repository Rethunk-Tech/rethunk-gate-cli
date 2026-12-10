package detect

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// maxProjectFileBytes bounds every project file detection reads: a manifest or
// workflow larger than this is not one.
const maxProjectFileBytes = 8 << 20

var errNotSmallRegular = errors.New("not a regular file within the size cap")

// readSmall reads a project file only when it is a regular file no larger than
// maxProjectFileBytes, so a symlink to /dev/zero cannot exhaust memory.
func readSmall(path string) ([]byte, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readSmallFile(f)
}

// readSmallFS is readSmall for a file in fsys.
func readSmallFS(fsys fs.FS, path string) ([]byte, error) {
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
	if !info.Mode().IsRegular() || info.Size() > maxProjectFileBytes {
		return nil, errNotSmallRegular
	}
	return io.ReadAll(io.LimitReader(f, maxProjectFileBytes))
}

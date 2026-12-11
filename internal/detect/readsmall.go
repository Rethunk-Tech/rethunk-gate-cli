package detect

import (
	"io/fs"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/fsutil"
)

const maxProjectFileBytes = fsutil.MaxFileBytes

func readSmall(path string) ([]byte, error) { return fsutil.ReadSmall(path) }

func readSmallFS(fsys fs.FS, path string) ([]byte, error) { return fsutil.ReadSmallFS(fsys, path) }

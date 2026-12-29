package result

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// LinkedInputs hashes the folders root's config names in `inputs`: a git
// checkout by its HEAD and uncommitted content, any other folder by its files.
// It is "" without the key. A folder that cannot be read yields a value that
// matches no other, so no pass stands for it.
func LinkedInputs(ctx context.Context, root string) string {
	cfg, err := config.Load(env.From(ctx), root)
	if err == nil && len(cfg.Inputs) == 0 {
		return ""
	}
	h := sha256.New()
	for _, in := range cfg.Inputs {
		state, ferr := folderState(ctx, filepath.Join(root, in))
		if ferr != nil {
			err = ferr
			break
		}
		fmt.Fprintf(h, "%q %s\n", in, state)
	}
	if err != nil {
		return fmt.Sprintf("unreadable %d", time.Now().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

func folderState(ctx context.Context, dir string) (string, error) {
	// A link to a sibling is walked as the folder it names.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	// Only a checkout of its own is asked of git: a plain copy inside another
	// repository (an ignored worktree folder) would answer for that one.
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		if s := ReadTree(ctx, dir); s.OK {
			return "git " + s.Head + " " + s.Status, nil
		}
	}
	h := sha256.New()
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" || d.Name() == "node_modules" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%q %v ", filepath.ToSlash(rel), info.Mode())
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			fmt.Fprintf(h, "%q\n", target)
			return err
		case !info.Mode().IsRegular():
			return nil
		}
		f, err := os.Open(path) //nolint:gosec // a file under a folder the project names
		if err != nil {
			return err
		}
		sum := sha256.New()
		_, err = io.Copy(sum, f)
		fmt.Fprintf(h, "%x\n", sum.Sum(nil))
		_ = f.Close()
		return err
	})
	return "files " + hex.EncodeToString(h.Sum(nil)), err
}

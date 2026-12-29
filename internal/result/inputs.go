package result

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// LinkedInputs hashes the files of the folders and files root's config names
// in `inputs`: path, mode and content, never history, so a checkout and a plain
// copy of it agree. It is "" without the key. A missing entry is its own state;
// one that cannot be read yields a value that matches no other.
func LinkedInputs(ctx context.Context, root string) string {
	cfg, err := config.Load(env.From(ctx), root)
	if err == nil && len(cfg.Inputs) == 0 {
		return ""
	}
	h := sha256.New()
	var r inputReader
	defer r.close()
	for _, in := range cfg.Inputs {
		fmt.Fprintf(h, "entry %q\n", in)
		if err = r.entry(ctx, h, root, in); err != nil {
			break
		}
	}
	if err != nil {
		return fmt.Sprintf("unreadable %d", time.Now().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

type inputReader struct {
	// empty is a repository with nothing in it, through which git lists a
	// plain folder by that folder's .gitignore files.
	empty string
}

func (r *inputReader) close() {
	if r.empty != "" {
		_ = os.RemoveAll(r.empty)
	}
}

func (r *inputReader) entry(ctx context.Context, h io.Writer, root, in string) error {
	// A link to a sibling is read as what it names.
	path, err := filepath.EvalSymlinks(filepath.Join(root, in))
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(h, "absent")
		return nil
	}
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return hashFile(h, path, ".")
	}
	// The sibling an entry is in ("../x" of "../x/src") is the folder whose
	// ignore rules apply.
	parts := strings.Split(filepath.ToSlash(filepath.Clean(in)), "/")
	n := 0
	for n < len(parts)-1 && parts[n] == ".." {
		n++
	}
	base, err := filepath.EvalSymlinks(filepath.Join(root, filepath.Join(parts[:n+1]...)))
	if err != nil {
		return err
	}
	return r.folder(ctx, h, path, base, "")
}

// folder hashes the files under dir that git does not ignore in base.
func (r *inputReader) folder(ctx context.Context, h io.Writer, dir, base, prefix string) error {
	args := []string{"ls-files", "-z", "--cached", "--others", "--exclude-standard"}
	// Only a checkout of its own is asked of its git: a plain copy inside
	// another repository would answer for that one.
	if _, err := os.Lstat(filepath.Join(base, ".git")); err != nil {
		if r.empty == "" {
			tmp, err := os.MkdirTemp("", "gate-inputs-")
			if err != nil {
				return err
			}
			r.empty = tmp
			if err := env.From(ctx).GitCommand(ctx, "", tmp, "init", "--quiet").Run(); err != nil {
				return err
			}
		}
		args = append([]string{"--git-dir=" + filepath.Join(r.empty, ".git"), "--work-tree=" + base}, args...)
	}
	out, err := env.From(ctx).GitCommand(ctx, "", dir, args...).Output()
	if err != nil {
		return err
	}
	names := strings.Split(string(out), "\x00")
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if name == "" || slices.Contains(strings.Split(name, "/"), "node_modules") {
			continue
		}
		path, rel := filepath.Join(dir, name), prefix+name
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist): // deleted, still in the index
		case err != nil:
			return err
		case info.IsDir(): // a submodule or nested repository
			if err := r.folder(ctx, h, path, path, strings.TrimSuffix(rel, "/")+"/"); err != nil {
				return err
			}
		default:
			if err := hashFile(h, path, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

// hashFile writes one file's name, git mode and content hash.
func hashFile(h io.Writer, path, rel string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	mode := "100644"
	var data io.Reader
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		mode, data = "120000", strings.NewReader(target)
	case !info.Mode().IsRegular():
		return nil
	default:
		if info.Mode().Perm()&0o100 != 0 {
			mode = "100755"
		}
		f, err := os.Open(path) //nolint:gosec // a file under an entry the project names
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		data = f
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, data); err != nil {
		return err
	}
	fmt.Fprintf(h, "%q %s %x\n", rel, mode, sum.Sum(nil))
	return nil
}

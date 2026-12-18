package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// inertMaxAge bounds how old a gate's run may be when a later commit reuses
// it, and how long a tree's pass is kept.
const inertMaxAge = 24 * time.Hour

// treePassDir is where the passing trees of root's project are kept, one file
// per tree id, beside the repository's newest pass (repoPassPath).
func treePassDir(ctx context.Context, root string) (string, bool) {
	path, ok := repoPassPath(ctx, root)
	return strings.TrimSuffix(path, ".json") + ".trees", ok
}

// writeTreePass keeps a full pass under its tree id, and drops the passes
// older than inertMaxAge. A record without a tree id has nothing to be keyed
// by and is not kept.
func writeTreePass(ctx context.Context, root string, rec record, now time.Time) error {
	dir, ok := treePassDir(ctx, root)
	if !ok || rec.Tree == "" {
		return nil
	}
	if err := writeRecordAtIfChanged(filepath.Join(dir, filepath.Base(rec.Tree)+".json"), rec); err != nil {
		return err
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > inertMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// readTreePass is the stored full pass of one tree id.
func readTreePass(dir, tree string) (record, bool) {
	rec, err := readRecordAt(filepath.Join(dir, filepath.Base(tree)+".json"))
	return rec, err == nil && rec.Schema == recordSchema && rec.Exit == 0 && !rec.Partial
}

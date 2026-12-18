package result

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// Prune removes the records, and the repo passes under gate/repos, of roots that no longer exist, with their
// durations and fuzz siblings, once the record is older than maxAge. The age
// leaves a scratch checkout that is deleted and recreated, or a drive that is
// briefly unmounted, its history. A record naming no root cannot be tied to a
// directory and is treated as gone. Beyond maxGoneRecords such records per
// directory the oldest go whatever their age, so abandoned scratch checkouts
// cannot pile up until the age binds. It returns how many records it removed.
func Prune(e env.Env, maxAge time.Duration) (removed int) {
	state, err := StateDir(e)
	if err != nil {
		return 0
	}
	for _, sub := range []string{"results", "repos"} {
		dir := filepath.Join(state, "gate", sub)
		removed += pruneDir(dir, maxAge, maxGoneRecords)
		if sub == "repos" {
			pruneOrphanRepoTrees(dir)
		}
	}
	return removed
}

// maxGoneRecords bounds the records kept for roots that no longer exist. It
// sits above a month of worktree churn, so the age is what normally removes a
// record and the cap only stops a runaway.
const maxGoneRecords = 20000

// dropRecord removes a record and the sibling files kept under its stem.
func dropRecord(dir, stem string) bool {
	if os.Remove(filepath.Join(dir, stem+".json")) != nil {
		return false
	}
	for _, ext := range siblingExts {
		_ = os.Remove(filepath.Join(dir, stem+ext))
	}
	_ = os.RemoveAll(filepath.Join(dir, stem+".trees"))
	return true
}

func pruneOrphanRepoTrees(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasSuffix(name, ".trees") {
			continue
		}
		stem := strings.TrimSuffix(name, ".trees")
		if _, err := os.Stat(filepath.Join(dir, stem+".json")); os.IsNotExist(err) {
			_ = os.RemoveAll(filepath.Join(dir, name))
		}
	}
}

func pruneDir(dir string, maxAge time.Duration, limit int) (removed int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	type goneRecord struct {
		stem string
		mod  time.Time
	}
	var gone []goneRecord
	for _, e := range entries {
		name := e.Name()
		stem, ok := strings.CutSuffix(name, ".json")
		if !ok || isSibling(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		root, err := recordRoot(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if root != "" {
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				continue
			}
		}
		if time.Since(info.ModTime()) >= maxAge {
			if dropRecord(dir, stem) {
				removed++
			}
			continue
		}
		gone = append(gone, goneRecord{stem, info.ModTime()})
	}
	if len(gone) > limit {
		slices.SortFunc(gone, func(a, b goneRecord) int { return b.mod.Compare(a.mod) })
		for _, g := range gone[limit:] {
			if dropRecord(dir, g.stem) {
				removed++
			}
		}
	}
	return removed
}

func recordRoot(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // a name read from the results dir
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	return readRecordRoot(file)
}

func readRecordRoot(reader io.Reader) (string, error) {
	decoder := json.NewDecoder(io.LimitReader(reader, 4096))
	open, err := decoder.Token()
	if err != nil {
		return "", err
	}
	if open != json.Delim('{') {
		return "", io.EOF
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return "", err
		}
		name, ok := key.(string)
		if !ok {
			return "", io.EOF
		}
		if name == "root" {
			var root string
			if err := decoder.Decode(&root); err != nil {
				return "", err
			}
			return root, nil
		}
		var ignored json.RawMessage
		if err := decoder.Decode(&ignored); err != nil {
			return "", err
		}
	}
	return "", nil
}

// isSibling reports whether a file name is one of the files kept beside a record.
func isSibling(name string) bool {
	return slices.ContainsFunc(siblingExts, func(ext string) bool { return strings.HasSuffix(name, ext) })
}

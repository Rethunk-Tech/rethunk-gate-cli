package result

import (
	"encoding/json"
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
		removed += pruneDir(filepath.Join(state, "gate", sub), maxAge, maxGoneRecords)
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
	return true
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
		data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // a name read from the results dir
		if err != nil {
			continue
		}
		var rec struct {
			Root string `json:"root"`
		}
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		if rec.Root != "" {
			if _, err := os.Stat(rec.Root); !os.IsNotExist(err) {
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

// isSibling reports whether a file name is one of the files kept beside a record.
func isSibling(name string) bool {
	return slices.ContainsFunc(siblingExts, func(ext string) bool { return strings.HasSuffix(name, ext) })
}

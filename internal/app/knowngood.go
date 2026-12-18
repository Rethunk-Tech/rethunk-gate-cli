package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/allowed"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/doctor"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
	stored "github.com/Rethunk-Tech/rethunk-gate-cli/internal/result"
)

const sharedActionsRepo = "Rethunk-Tech/gh-actions"

var releaseTag = regexp.MustCompile(`^v\d+\.\d+$`)

type liveKnownGoodKey struct{}

// withLiveKnownGood is ctx whose runs resolve the known-good tag online; a
// test binary's runs do not, so one must not reach gh or the real state
// directory unless a test opts in.
func withLiveKnownGood(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveKnownGoodKey{}, true)
}

func liveKnownGood(ctx context.Context) bool {
	if v, ok := ctx.Value(liveKnownGoodKey{}).(bool); ok {
		return v
	}
	return !testing.Testing()
}

// resolveKnownGood is ctx carrying the newest shared-actions tag worth
// pinning to, and the commit it names, for doctor and fix. The target is the
// newest tag repo-ops has proven, or the newest vX.Y tag when it records none.
// The answer is cached for the day like the allowed-actions settings, and any
// failure leaves doctor on the newest tag the repository already pins, with no
// SHA, which fix refuses to pin with.
func resolveKnownGood(ctx context.Context, dir string) context.Context {
	if !liveKnownGood(ctx) {
		return ctx
	}
	state, err := stored.StateDir(env.From(ctx))
	if err != nil {
		return ctx
	}
	proven := filepath.Join(state, "repo-ops", "gh-actions-proven.json")
	cache := filepath.Join(state, "gate", "actions-known-good")
	today := time.Now().UTC().Format(time.DateOnly)
	if tag, sha, err := knownGood(cache, today, proven, ghFetch(ctx, dir)); err == nil {
		return doctor.WithKnownGood(ctx, tag, sha)
	}
	return ctx
}

type knownGoodAnswer struct {
	Tag string `json:"tag"`
	SHA string `json:"sha"`
}

// knownGood is the tag to pin to and its commit, from today's cache or else
// from provenPath and fetch.
func knownGood(cacheDir, today, provenPath string, fetch allowed.Fetcher) (tag, sha string, err error) {
	cache := filepath.Join(cacheDir, today+".json")
	if data, err := os.ReadFile(filepath.Clean(cache)); err == nil {
		var a knownGoodAnswer
		if json.Unmarshal(data, &a) == nil && a.Tag != "" && a.SHA != "" {
			return a.Tag, a.SHA, nil
		}
	}
	tag = provenTag(provenPath)
	if tag == "" {
		raw, err := fetch("repos/" + sharedActionsRepo + "/tags")
		if err != nil {
			return "", "", err
		}
		var tags []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &tags); err != nil {
			return "", "", err
		}
		for _, t := range tags {
			if releaseTag.MatchString(t.Name) && newerTag(t.Name, tag) {
				tag = t.Name
			}
		}
	}
	if tag == "" {
		return "", "", os.ErrNotExist
	}
	raw, err := fetch("repos/" + sharedActionsRepo + "/commits/" + tag)
	if err != nil {
		return "", "", err
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(raw, &commit); err != nil {
		return "", "", err
	}
	if !doctor.IsSHA(commit.SHA) {
		return "", "", os.ErrInvalid
	}
	if data, err := json.Marshal(knownGoodAnswer{tag, commit.SHA}); err == nil {
		old, _ := filepath.Glob(filepath.Join(cacheDir, "*.json"))
		for _, f := range old {
			_ = os.Remove(f)
		}
		_ = stored.WriteAtomic(cache, ".cache-", data)
	}
	return tag, commit.SHA, nil
}

// provenTag is the highest tag in repo-ops's record of tags it has run
// callers against, or "" when there is no such record.
func provenTag(path string) string {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return ""
	}
	var rec struct {
		Proven []string `json:"proven"`
	}
	if json.Unmarshal(data, &rec) != nil {
		return ""
	}
	best := ""
	for _, t := range rec.Proven {
		if t = strings.TrimSpace(t); releaseTag.MatchString(t) && newerTag(t, best) {
			best = t
		}
	}
	return best
}

// newerTag is whether a is a later vX.Y than b; any a is newer than "".
func newerTag(a, b string) bool {
	if b == "" {
		return true
	}
	return doctor.CompareTags(a, b) > 0
}

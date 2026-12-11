package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

const (
	gitleaksRole   = "gitleaks"
	gitleaksSource = "convention: .gitleaks.toml"
)

// gitleaksFingerprint is what a gitleaks pass is only good for: the gitleaks
// config's bytes (a new rule can flag an old commit). The gate CLI's version
// is recorded beside it.
func gitleaksFingerprint(root string) string {
	data, err := os.ReadFile(filepath.Join(root, ".gitleaks.toml")) //nolint:gosec // the project's own gitleaks config
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// gitleaksSince is the commit range the convention gitleaks gate may scan
// instead of the whole history: from the head of the last passing record to
// HEAD. ok is false, meaning scan everything, when there is no passing gitleaks
// result, its head is not an ancestor of HEAD (rebase, reset), or the gitleaks
// config or gate version differ from the ones that record was made under.
func gitleaksSince(ctx context.Context, e env.Env, root, version string, rec record) (rng string, ok bool) {
	if rec.Schema != recordSchema || rec.Head == "" || version == "" || rec.Version != version {
		return "", false
	}
	cfg := gitleaksFingerprint(root)
	if cfg == "" || rec.GitleaksCfg != cfg {
		return "", false
	}
	if !slices.ContainsFunc(rec.Gates, func(g result) bool { return g.Name == gitleaksRole && g.Status == "ok" }) {
		return "", false
	}
	cmd := e.Command(ctx, "git", "-C", root, "merge-base", "--is-ancestor", rec.Head, "HEAD")
	cmd.Env = e.Git("")
	if cmd.Run() != nil {
		return "", false
	}
	return rec.Head + "..HEAD", true
}

// scanSinceLastPass narrows the convention gitleaks gate to the commits since
// the last pass. Applied at exec, not to the spec, so the record fingerprint
// stays the same from run to run.
func scanSinceLastPass(ctx context.Context, spec gateSpec, opts options) gateSpec {
	if spec.role != gitleaksRole || spec.source != gitleaksSource || opts.forceCache || opts.root == "" {
		return spec
	}
	rec, err := loadRecord(opts.environ(), opts.root)
	if err != nil {
		return spec
	}
	rng, ok := gitleaksSince(ctx, opts.environ(), opts.root, opts.version, rec)
	if !ok {
		return spec
	}
	spec.argv = append(slices.Clone(spec.argv), "--log-opts="+rng)
	return spec
}

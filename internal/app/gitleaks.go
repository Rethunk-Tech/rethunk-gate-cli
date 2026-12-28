package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

const (
	gitleaksRole   = "gitleaks"
	gitleaksSource = "convention: .gitleaks.toml"
)

// gitleaksFingerprint is what a gitleaks pass is only good for: the gitleaks
// config's bytes (a new rule can flag an old commit). The gitleaks binary's
// version is recorded beside it, since a new release can carry new built-in rules.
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
// config or the gitleaks version differ from the ones that record was made under.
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
	cmd.Env = e.Git(root, "")
	if cmd.Run() != nil {
		return "", false
	}
	return rec.Head + "..HEAD", true
}

// gitleaksVersion is what `gitleaks version` prints, or "" when it cannot run,
// which scans everything.
func gitleaksVersion(ctx context.Context, e env.Env) string {
	out, err := e.Command(ctx, gitleaksRole, "version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// unpushedRange is the commits HEAD has beyond its upstream, else beyond the
// origin default branch. ok is false when there is neither.
func unpushedRange(ctx context.Context, e env.Env, root string) (rng string, ok bool) {
	for _, ref := range []string{"@{upstream}", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"} {
		cmd := e.Command(ctx, "git", "-C", root, "merge-base", ref, "HEAD")
		cmd.Env = e.Git(root, "")
		if out, err := cmd.Output(); err == nil {
			return strings.TrimSpace(string(out)) + "..HEAD", true
		}
	}
	return "", false
}

// scanSinceLastPass narrows the convention gitleaks gate to the commits since
// the last pass, else to the unpushed ones, --force included: force re-runs the gate, it does not widen it. Applied at exec, not to the spec, so the record fingerprint
// stays the same from run to run.
func scanSinceLastPass(ctx context.Context, spec gateSpec, opts options) gateSpec {
	if spec.role != gitleaksRole || spec.source != gitleaksSource || opts.root == "" {
		return spec
	}
	// No record, or one that does not read, is a zero record: it bounds nothing.
	rec, _ := loadRecord(opts.environ(), opts.root)
	rng, ok := gitleaksSince(ctx, opts.environ(), opts.root, gitleaksVersion(ctx, opts.environ()), rec)
	// CI keeps the whole history: a push build's HEAD is its own remote branch,
	// so a base there would scan nothing.
	if !ok && !envOn(opts.environ().Getenv, "CI") {
		rng, ok = unpushedRange(ctx, opts.environ(), opts.root)
	}
	if !ok {
		return spec
	}
	spec.argv = append(slices.Clone(spec.argv), "--log-opts="+rng)
	return spec
}

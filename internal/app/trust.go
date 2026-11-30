package app

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/config"
	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

var scpRemote = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):([^/].*)$`)

// trusted reports whether a bare or role run may install and gate root: it
// carries its own .gate.toml, has no origin, or its origin org is trusted.
// An origin on any host other than github.com / Azure DevOps is not.
func trusted(ctx context.Context, root string, cfg config.Config) bool {
	if root == "" {
		return true
	}
	// A symlink named .gate.toml is not the project carrying that file:
	// Stat would follow it to any path that already exists.
	info, err := os.Lstat(filepath.Join(root, config.ProjectFile))
	if err == nil && info.Mode().IsRegular() {
		return true
	}
	remote, err := originURL(ctx, root)
	if err != nil || remote == "" {
		return true
	}
	allowed := config.DefaultTrustedOrgs
	if cfg.HasTrustedOrgs {
		allowed = cfg.TrustedOrgs
	}
	return slices.Contains(allowed, originOrg(remote))
}

// originURL is the URL git would fetch origin from, with url.insteadOf applied.
func originURL(ctx context.Context, dir string) (string, error) {
	out, err := env.From(ctx).Command(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	return strings.TrimSpace(string(out)), err
}

// parseRemote splits a remote URL (https, ssh:// with or without a port, or
// scp-like) into its lowercase host and path segments.
func parseRemote(remote string) (host string, parts []string) {
	var path string
	if m := scpRemote.FindStringSubmatch(remote); m != nil && !strings.Contains(remote, "://") {
		host, path = m[1], m[2]
	} else if u, err := url.Parse(remote); err == nil {
		host, path = u.Hostname(), u.Path
	}
	parts = strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	return strings.ToLower(host), parts
}

// githubRepo is "owner/repo" for a github.com remote, or "" for any other host.
func githubRepo(remote string) string {
	host, parts := parseRemote(remote)
	if host != "github.com" || len(parts) < 2 {
		return ""
	}
	return parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
}

// originOrg is the lowercase org (or Azure DevOps namespace) of a remote URL,
// or "" for an unrecognised host.
func originOrg(remote string) string {
	host, parts := parseRemote(remote)
	switch host {
	case "dev.azure.com", "ssh.dev.azure.com":
		if len(parts) > 0 && parts[0] == "v3" {
			parts = parts[1:]
		}
	case "github.com":
	default:
		return ""
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.ToLower(parts[0])
}

package env

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RepoBound is the git state a hook runner exports to point git at one
// repository.
var RepoBound = map[string]bool{
	"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
	"GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_PREFIX": true, "GIT_COMMON_DIR": true, "GIT_QUARANTINE_PATH": true,
	"GIT_NAMESPACE": true, "GIT_PUSH_OPTION_COUNT": true,
}

// Git is the environment for gate's own read-only git calls in dir. The
// RepoBound variables are dropped unless they name dir's repository, so a read
// never answers for another one. Optional locks
// stay off so this never contends with a gate that is itself running git.
// GIT_EXTERNAL_DIFF, GIT_PAGER, GIT_ASKPASS and GIT_DIFF_OPTS are dropped:
// the first three name programs, and GIT_DIFF_OPTS can turn --ext-diff back
// on. GIT_PAGER=cat is set after the drop so a pager cannot run even if
// stdout is a tty. An inherited GIT_ATTR_SOURCE is dropped too: the caller
// passing attrSource decides which attributes apply, and inheriting one would
// silently read a tree other than the one this read names.
func (e Env) Git(dir, attrSource string) []string {
	bound := e.boundTo(dir)
	out := make([]string, 0, len(e)+3)
	for _, kv := range e {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_EXTERNAL_DIFF", "GIT_PAGER", "GIT_ASKPASS", "GIT_DIFF_OPTS", "GIT_ATTR_SOURCE":
			continue
		}
		if RepoBound[k] && !bound {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_OPTIONAL_LOCKS=0", "GIT_PAGER=cat")
	if attrSource != "" {
		out = append(out, "GIT_ATTR_SOURCE="+attrSource)
	}
	return out
}

// GitCommand is a read-only git call in dir under Git's environment. Emptying
// core.fsmonitor keeps a repository gate did not create from naming a program
// for git to execute on gate's behalf.
func (e Env) GitCommand(ctx context.Context, attrSource, dir string, args ...string) *exec.Cmd {
	cmd := e.Command(ctx, "git", append([]string{"-C", dir, "-c", "core.fsmonitor="}, args...)...)
	cmd.Env = e.Git(dir, attrSource)
	return cmd
}

// boundTo reports whether the binding variables name dir's repository, as they
// do inside one of its own git hooks. GIT_DIR decides; without it, an index in
// dir's git dir does, which is where git puts the one a commit is staged in.
func (e Env) boundTo(dir string) bool {
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	own := gitDirOf(dir)
	gitDir, workTree := e.Getenv("GIT_DIR"), e.Getenv("GIT_WORK_TREE")
	if gitDir == "" {
		index := e.Getenv("GIT_INDEX_FILE")
		return index != "" && sameFile(filepath.Dir(abs(index)), own)
	}
	if workTree == "" {
		return sameFile(abs(gitDir), own)
	}
	// A work tree kept apart from its git dir has no .git to discover.
	rel, err := filepath.Rel(abs(workTree), abs("."))
	return err == nil && filepath.IsLocal(rel) && (own == "" || sameFile(abs(gitDir), own))
}

// gitDirOf is the git dir of the repository holding dir, found as git finds it
// from the .git directory or file above; "" when there is none.
func gitDirOf(dir string) string {
	d, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		dotGit := filepath.Join(d, ".git")
		if info, err := os.Stat(dotGit); err == nil {
			if info.IsDir() {
				return dotGit
			}
			data, _ := os.ReadFile(dotGit) //nolint:gosec // the repository's own .git file
			target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
			switch {
			case !ok:
				return ""
			case filepath.IsAbs(target):
				return target
			}
			return filepath.Join(d, target)
		}
		if filepath.Dir(d) == d {
			return ""
		}
		d = filepath.Dir(d)
	}
}

func sameFile(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	return errX == nil && errY == nil && os.SameFile(x, y)
}

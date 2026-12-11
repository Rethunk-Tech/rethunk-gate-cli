package env

import (
	"context"
	"os/exec"
	"strings"
)

// Git is the environment for gate's own read-only git calls. Optional locks
// stay off so this never contends with a gate that is itself running git.
// GIT_EXTERNAL_DIFF, GIT_PAGER, GIT_ASKPASS and GIT_DIFF_OPTS are dropped:
// the first three name programs, and GIT_DIFF_OPTS can turn --ext-diff back
// on. GIT_PAGER=cat is set after the drop so a pager cannot run even if
// stdout is a tty. An inherited GIT_ATTR_SOURCE is dropped too: the caller
// passing attrSource decides which attributes apply, and inheriting one would
// silently read a tree other than the one this read names.
func (e Env) Git(attrSource string) []string {
	out := make([]string, 0, len(e)+3)
	for _, kv := range e {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_EXTERNAL_DIFF", "GIT_PAGER", "GIT_ASKPASS", "GIT_DIFF_OPTS", "GIT_ATTR_SOURCE":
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
	cmd.Env = e.Git(attrSource)
	return cmd
}

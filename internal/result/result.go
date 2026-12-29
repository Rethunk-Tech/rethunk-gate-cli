// Package result reads a project's stored gate result and the tree it has to
// match. Doctor and the record command share this so a stale pass is decided
// once.
package result

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Rethunk-Tech/rethunk-gate-cli/internal/env"
)

// Schema is bumped on any change a reader must know about. See
// docs/USAGE.md, Result record.
const Schema = 3

// State is HEAD, whether the work tree differs from it, and the status hash
// of that tree. OK is false where root is not a git work tree with a commit,
// or the tree could not be hashed.
type State struct {
	Head   string
	Dirty  bool
	Status string
	// Tree is the tree id of the work tree at the start of a run, set only by
	// the run that records it (see TreeID).
	Tree string
	OK   bool
	// Unreadable is a repository with a HEAD whose worktree could not be
	// read, as opposed to a directory that is not a repository.
	Unreadable bool
	// Inputs is LinkedInputs as read with this.
	Inputs string
}

// Loaded is the part of a stored record a freshness check reads.
type Loaded struct {
	Schema  int
	Head    string
	Status  string
	Partial bool
	Exit    int
	Path    string
	// Tree is the work tree's id when the run started; empty in a record from before it was kept.
	Tree string
	// Inputs is LinkedInputs as read with this.
	Inputs string
}

// TreeID is the git tree id of root's whole work tree: HEAD's tree when it
// is clean, otherwise a throwaway copy of the index with every non-ignored
// file added, so a commit of exactly this tree has the same id. Clean filter
// drivers are blanked so reading a repository never runs a program it names.
// Empty when git cannot say.
func TreeID(ctx context.Context, root string, dirty bool) string {
	e := env.From(ctx)
	git := func(extraEnv []string, args ...string) (string, bool) {
		cmd := e.GitCommand(ctx, "", root, args...)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err == nil
	}
	if !dirty {
		id, _ := git(nil, "rev-parse", "--verify", "HEAD^{tree}")
		return id
	}
	paths3, ok := git(nil, "rev-parse", "--path-format=absolute", "--git-path", "index", "--git-path", "objects", "--show-toplevel")
	if !ok {
		return ""
	}
	locs := strings.Split(paths3, "\n")
	if len(locs) != 3 {
		return ""
	}
	index, objects, top := locs[0], locs[1], locs[2]
	dir, err := os.MkdirTemp(e.TempDir(), "gate-tree-*")
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(dir) }()
	tmp := filepath.Join(dir, "index")
	if data, err := os.ReadFile(index); err == nil { //nolint:gosec // git's own index path, from rev-parse
		if os.WriteFile(tmp, data, 0o600) != nil { //nolint:gosec // a fresh private temp dir
			return ""
		}
		// git judges a racily clean entry against the index file's mtime; a
		// fresh one would pass a same-size edit as unchanged.
		if info, err := os.Stat(index); err != nil || os.Chtimes(tmp, info.ModTime(), info.ModTime()) != nil {
			return ""
		}
	}
	add := []string{"-c", "core.autocrlf=false"}
	drivers, _ := git(nil, "config", "--name-only", "--get-regexp", `^filter\..*\.(clean|process|required)$`)
	for name := range strings.SplitSeq(drivers, "\n") {
		switch {
		case strings.HasSuffix(name, ".required"):
			add = append(add, "-c", name+"=false")
		case name != "":
			add = append(add, "-c", name+"=")
		}
	}
	// The tree objects land in a throwaway object directory that reads fall
	// through from to the real one, so nothing enters the repository's
	// database.
	scratch := filepath.Join(dir, "objects")
	if os.Mkdir(scratch, 0o700) != nil {
		return ""
	}
	withIndex := []string{
		"GIT_INDEX_FILE=" + tmp,
		"GIT_OBJECT_DIRECTORY=" + scratch,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects,
	}
	// ls-files lists only what sits under its directory, and the id covers
	// the whole work tree.
	root = top
	list := e.Command(ctx, "git", slices.Concat([]string{"-C", root, "-c", "core.fsmonitor="}, add,
		[]string{"ls-files", "-z", "--modified", "--deleted", "--others", "--exclude-standard"})...)
	list.Env = append(e.Git(root, ""), withIndex...)
	paths, err := list.Output()
	if err != nil {
		return ""
	}
	// --info-only records each file's id, mode and kind as `git add` would,
	// without compressing its bytes into an object nobody reads.
	update := e.Command(ctx, "git", slices.Concat([]string{"-C", root, "-c", "core.fsmonitor="}, add,
		[]string{"update-index", "--add", "--remove", "--info-only", "-z", "--stdin"})...)
	update.Env = append(e.Git(root, ""), withIndex...)
	// An untracked repository is listed with a trailing slash, which
	// update-index does not take.
	update.Stdin = bytes.NewReader(bytes.ReplaceAll(paths, []byte("/\x00"), []byte("\x00")))
	if update.Run() != nil {
		return ""
	}
	id, _ := git(withIndex, "write-tree", "--missing-ok")
	return id
}

// ReadTree asks git for HEAD and the working tree. Optional locks are off so
// this never contends with a gate that is itself running git, and fsmonitor
// is emptied for the same reason detection empties it: a repository must not
// get to name a program for this read to run.
//
// The attributes source is the empty tree, which is the other half of that
// rule: .gitattributes is the repository's own declaration, and a
// filter.<driver>.clean or diff.<driver>.textconv bound there names a program
// git would run while converting a file. With no attributes there is no
// driver to run, so every read below sees raw bytes. What the hash covers is
// then the file on disk and nothing the repository configured.
//
// The read covers the whole worktree even for a project below the top: its
// gates read sibling packages, a go.work replace, a lint config at the top,
// and a change there changes their result. skip-worktree and assume-unchanged
// hide a path from diff-files; those worktree bytes are still hashed when
// they differ from the index.
func ReadTree(ctx context.Context, root string) State {
	// One spawn answers the object format, the top and HEAD. With no commit
	// it fails after the first two, which is the unrecorded state.
	e := env.From(ctx)
	cmd := e.Command(ctx, "git", "-C", root, "rev-parse", "--show-object-format", "--show-toplevel", "--verify", "--quiet", "HEAD")
	cmd.Env = e.Git(root, "")
	out, err := cmd.Output()
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	if err != nil || len(lines) != 3 {
		return State{}
	}
	head := lines[2]
	// The empty tree in this repository's own object format: sha1 repos and
	// sha256 repos name it differently. A format not listed is asked of git.
	emptyTree, ok := emptyTrees[lines[0]]
	if !ok {
		if emptyTree, ok = gitTree(ctx, root); !ok {
			return State{}
		}
	}
	// git reads root on each call, so every read below runs from the top.
	root = strings.TrimRight(lines[1], "\r")
	git := gitReader(ctx, root, emptyTree)
	// The four listings are independent reads, so they run side by side and
	// the wall is the slowest of them rather than their sum.
	var (
		staged, worktree, untracked, verbose         []byte
		okStaged, okWorktree, okUntracked, okVerbose bool
		wg                                           sync.WaitGroup
	)
	// Index against HEAD, then the worktree against the index: both raw, so a
	// changed file is named by ids rather than by diffed content.
	// Submodules are never ignored here: .gitmodules and diff.ignoreSubmodules
	// are the repository's to set, and hiding a dirty one hides an input.
	wg.Go(func() {
		staged, okStaged = git(nil, "diff-index", "--cached", "--raw", "-z", "--ignore-submodules=none", "HEAD")
	})
	wg.Go(func() {
		if worktree, okWorktree = git(nil, "diff-files", "--raw", "-z", "--ignore-submodules=none"); okWorktree {
			worktree, okWorktree = dropStatOnly(root, worktree, git)
		}
	})
	wg.Go(func() {
		untracked, okUntracked = git(nil, "ls-files", "-z", "--others", "--exclude-standard")
	})
	// skip-worktree and assume-unchanged keep git diff-files quiet, so a
	// local edit of either would otherwise hash as a clean tree.
	wg.Go(func() {
		verbose, okVerbose = git(nil, "ls-files", "-v", "-z")
	})
	wg.Wait()
	if !okStaged || !okWorktree || !okUntracked || !okVerbose {
		return State{Unreadable: true}
	}
	paths, submodules := readPaths(worktree, untracked)
	// hash-object opens each path; a FIFO, socket, or device blocks forever
	// waiting for a peer. Bound the remaining git reads so one missed type
	// cannot stall a bare `gate` or `gate record`.
	parent := ctx
	hctx, hcancel := context.WithTimeout(ctx, 30*time.Second)
	ctx = hctx
	git = gitReader(ctx, root, emptyTree)
	blobs, ok := hashChanged(root, paths, git)
	if !ok {
		hcancel()
		return State{Unreadable: true}
	}
	flags, ok := hashIndexFlags(root, verbose, git)
	hcancel()
	ctx = parent
	if !ok {
		return State{Unreadable: true}
	}
	blobs = append(blobs, flags.blobs...)
	hiddenDirty, flaggedSubs := flags.dirty, flags.submodules
	submodules = append(submodules, slices.Sorted(maps.Keys(flaggedSubs))...)
	// A changed submodule's raw line keeps the same ids while its files
	// change, so its own tree is read and hashed in its place.
	for _, sub := range submodules {
		if !worktreePath(sub) {
			return State{Unreadable: true}
		}
		inner := ReadTree(ctx, filepath.Join(root, sub))
		if inner.Unreadable {
			return State{Unreadable: true}
		}
		// A repository with no commit has no head to hash and stays readable;
		// its files are hashed in the head's place.
		if !inner.OK {
			content, ok := hashNoCommitRepo(ctx, filepath.Join(root, sub))
			if !ok {
				return State{Unreadable: true}
			}
			blobs = fmt.Appendf(blobs, "%s %s\n", sub, content)
			continue
		}
		if want, flagged := flaggedSubs[sub]; flagged && (inner.Head != want || inner.Dirty) {
			hiddenDirty = true
		}
		blobs = fmt.Appendf(blobs, "%s %s %s\n", sub, inner.Head, inner.Status)
	}
	return State{
		Head:   strings.TrimSpace(head),
		Dirty:  len(staged)+len(worktree)+len(untracked) > 0 || hiddenDirty,
		Status: statusHash(staged, worktree, untracked, blobs),
		OK:     true,
	}
}

// gitReader runs git in root with the hashing environment, from an attributes
// source of emptyTree.
func gitReader(ctx context.Context, root, emptyTree string) gitRead {
	e := env.From(ctx)
	return func(stdin []byte, args ...string) ([]byte, bool) {
		cmd := e.GitCommand(ctx, emptyTree, root, args...)
		if len(stdin) > 0 {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		out, err := cmd.Output()
		return out, err == nil
	}
}

// hashNoCommitRepo is a digest of every indexed and untracked file of the
// repository at root, which has no commit to name its state.
func hashNoCommitRepo(ctx context.Context, root string) (string, bool) {
	tree, ok := gitTree(ctx, root)
	if !ok {
		return "", false
	}
	git := gitReader(ctx, root, tree)
	list, ok := git(nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if !ok {
		return "", false
	}
	var paths []string
	for p := range bytes.SplitSeq(list, []byte{0}) {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	blobs, ok := hashChanged(root, paths, git)
	return fmt.Sprintf("%x", sha256.Sum256(append(list, blobs...))), ok
}

// emptyTrees is the empty tree's object id in each object format git has.
var emptyTrees = map[string]string{
	"sha1":   "4b825dc642cb6eb9a060e54bf8d69288fbee4904",
	"sha256": "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321",
}

// gitTree is the object id of the empty tree in root's object format, which
// is what an attributes source with nothing bound to anything resolves to.
func gitTree(ctx context.Context, root string) (string, bool) {
	e := env.From(ctx)
	cmd := e.GitCommand(ctx, "", root, "hash-object", "-t", "tree", "--stdin")
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// CleanStatus is the Status of a tree with no uncommitted change.
func CleanStatus() string { return statusHash(nil, nil, nil, nil) }

// statusHash is the hex SHA-256 of four outputs concatenated, in order: raw
// index-against-HEAD `git diff-index`, raw worktree-against-index
// `git diff-files`, raw `git ls-files --others`, and `git hash-object`
// (never -w) for the content of every changed and untracked regular file
// (FIFOs, sockets, and devices are skipped: hash-object would block
// opening them) and of each skip-worktree or assume-unchanged path that
// differs from the index.
// A clean tree is four empty outputs, which is the SHA-256 of no bytes.
func statusHash(staged, worktree, untracked, blobs []byte) string {
	sum := sha256.New()
	_, _ = sum.Write(staged)
	_, _ = sum.Write(worktree)
	_, _ = sum.Write(untracked)
	_, _ = sum.Write(blobs)
	return hex.EncodeToString(sum.Sum(nil))
}

// gitRead runs one git query, feeding stdin when it is non-empty. ok is false
// on any error, which is what makes the caller's record "unreadable" rather
// than silently about a different tree.
type gitRead func(stdin []byte, args ...string) ([]byte, bool)

// indexFlags is every tracked path whose skip-worktree bit or
// assume-unchanged bit is set. `git ls-files -v` tags skip-worktree S (s
// when both bits are on) and writes a lowercase tag for assume-unchanged.
func indexFlags(verbose []byte) []string {
	var paths []string
	for rec := range bytes.SplitSeq(verbose, []byte{0}) {
		if len(rec) < 3 || rec[1] != ' ' {
			continue
		}
		tag := rec[0]
		if tag != 'S' && tag != 's' && (tag < 'a' || tag > 'z') {
			continue
		}
		paths = append(paths, string(rec[2:]))
	}
	return paths
}

// stagedIDs maps each cached path to its index object id.
func stagedIDs(out []byte) map[string]string {
	ids := make(map[string]string)
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		_, rest, ok := bytes.Cut(rec, []byte{' '})
		if !ok {
			continue
		}
		object, rest, ok := bytes.Cut(rest, []byte{' '})
		if !ok {
			continue
		}
		_, path, ok := bytes.Cut(rest, []byte{'\t'})
		if !ok || len(path) == 0 {
			continue
		}
		ids[string(path)] = string(object)
	}
	return ids
}

// flagRead is what hashIndexFlags found: the hashes of changed flagged paths,
// whether any differs from the index, and each flagged gitlink with its index id.
type flagRead struct {
	blobs      []byte
	dirty      bool
	submodules map[string]string
}

// stagedGitlinks is the set of cached paths whose index mode is 160000.
func stagedGitlinks(out []byte) map[string]bool {
	links := make(map[string]bool)
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		mode, _, _ := bytes.Cut(rec, []byte{' '})
		if string(mode) != "160000" {
			continue
		}
		if _, path, ok := bytes.Cut(rec, []byte{'\t'}); ok {
			links[string(path)] = true
		}
	}
	return links
}

// maxNamedFlagged bounds the paths hashIndexFlags names on one git argv.
const maxNamedFlagged = 64

// hashIndexFlags hashes skip-worktree and assume-unchanged paths whose
// worktree bytes differ from the index, which diff-files will not name. A
// flagged gitlink is returned in submodules, with its index id, for the caller's submodule read.
func hashIndexFlags(root string, verbose []byte, git gitRead) (flags flagRead, ok bool) {
	flagged, missing, infos := skipNonRegular(root, indexFlags(verbose))
	flags.blobs = missingDigest(missing)
	if len(flagged) == 0 {
		return flags, true
	}
	// A few flagged paths are named to git; a sparse checkout flags most of
	// the index, where one full listing beats pathspec matching per path.
	args := []string{"ls-files", "-s", "-z"}
	if len(flagged) <= maxNamedFlagged {
		args = append(args, "--")
		for _, p := range flagged {
			args = append(args, ":(literal)"+p)
		}
	}
	stage, ok := git(nil, args...)
	if !ok {
		return flagRead{}, false
	}
	ids := stagedIDs(stage)
	flags.submodules = make(map[string]string)
	gitlinks := stagedGitlinks(stage)
	var files, argvFiles []string
	hashes := make(map[string]string)
	for _, p := range flagged {
		fi := infos[p]
		switch {
		case gitlinks[p] && fi.IsDir():
			// A directory that is not its own work tree resolves to this
			// repository, so reading it would recurse.
			if up, ok := git(nil, "-C", filepath.FromSlash(p), "rev-parse", "--show-cdup"); ok && len(bytes.TrimSpace(up)) == 0 {
				flags.submodules[p] = ids[p]
			}
		case fi.IsDir():
		case fi.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(filepath.Join(root, filepath.FromSlash(p)))
			out, ok := git([]byte(target), "hash-object", "--no-filters", "--stdin")
			if !ok {
				return flagRead{}, false
			}
			hashes[p] = strings.TrimSpace(string(out))
		case needsArgv(p):
			argvFiles = append(argvFiles, p)
		default:
			files = append(files, p)
		}
	}
	batches := [][]string{files}
	for _, p := range argvFiles {
		batches = append(batches, []string{p})
	}
	for _, batch := range batches {
		out, ok := hashChanged(root, batch, git)
		if !ok {
			return flagRead{}, false
		}
		lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
		if len(batch) > 0 && (len(out) == 0 || len(lines) != len(batch)) {
			return flagRead{}, false
		}
		for i, p := range batch {
			hashes[p] = lines[i]
		}
	}
	for _, p := range flagged {
		got := hashes[p]
		if got == "" || got == ids[p] {
			continue
		}
		flags.blobs = fmt.Appendf(flags.blobs, "%s\n", got)
		flags.dirty = true
	}
	return flags, true
}

// readPaths is every path whose content the hash covers: each path a raw
// `git diff-files` record names, and each path `git ls-files --others`
// listed. A raw record is one `:<modes> <ids> <status>` header followed by its
// NUL-terminated path, and plumbing's diff-files detects no renames, so there
// is never a second path. A deleted path is skipped: there is no file left to
// hash, and the header's status already says it went. Its new blob id, where
// there is one, is in the header the hash already covers. A submodule, whose
// worktree mode is 160000, is a directory hash-object cannot read, so it is
// returned apart.
func readPaths(worktree, untracked []byte) (paths, submodules []string) {
	for len(worktree) > 0 {
		i := bytes.IndexByte(worktree, 0)
		if i < 0 {
			break
		}
		header := worktree[:i]
		worktree = worktree[i+1:]
		if len(header) == 0 || header[0] != ':' {
			continue
		}
		j := bytes.IndexByte(worktree, 0)
		if j < 0 {
			break
		}
		p := string(worktree[:j])
		worktree = worktree[j+1:]
		switch fields := bytes.Fields(header); {
		case strings.HasPrefix(string(header[bytes.LastIndexByte(header, ' ')+1:]), "D"):
		case len(fields) > 1 && string(fields[1]) == "160000":
			submodules = append(submodules, p)
		default:
			paths = append(paths, p)
		}
	}
	for p := range bytes.SplitSeq(untracked, []byte{0}) {
		switch {
		case len(p) == 0:
		case p[len(p)-1] == '/':
			// An untracked nested repository lists as one directory entry;
			// its own tree is read like a submodule's.
			submodules = append(submodules, string(p[:len(p)-1]))
		default:
			paths = append(paths, string(p))
		}
	}
	return paths, submodules
}

// hashChanged is the concatenated stdout of `git hash-object --no-filters`
// over paths, relative to the repository top. No -w: the object database is
// not modified.
//
// The whole list goes in one `--stdin-paths` call, which is the difference
// between one git spawn and one per fifty files on a tree with a large
// unignored build directory. A path carrying a newline cannot be one line of
// that list, and one starting with a double quote would be C-unquoted by
// --stdin-paths into a different file, so both are hashed from argv instead.
func hashChanged(root string, paths []string, git gitRead) ([]byte, bool) {
	if len(paths) == 0 {
		return nil, true
	}
	var stdin []byte
	var argv []string
	var buf bytes.Buffer
	for _, p := range paths {
		if !worktreePath(p) {
			return nil, false
		}
		full := filepath.Join(root, filepath.FromSlash(p))
		fi, lerr := os.Lstat(full)
		if lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				if blocksHash(root, p) {
					continue
				}
			} else if isBlocking(fi) {
				continue
			}
			if hashlessEntry(full, fi, &buf) {
				continue
			}
			// An untracked file has no index mode to carry its executable bit.
			if fi.Mode().Perm()&0o111 != 0 {
				buf.WriteString("x " + p + "\n")
			}
		}
		if needsArgv(p) {
			argv = append(argv, p)
			continue
		}
		stdin = append(append(stdin, p...), '\n')
	}
	if len(stdin) == 0 && len(argv) == 0 {
		return buf.Bytes(), true
	}
	if len(stdin) > 0 {
		out, ok := git(stdin, "hash-object", "--no-filters", "--stdin-paths")
		if !ok {
			return nil, false
		}
		buf.Write(out)
	}
	if len(argv) > 0 {
		out, ok := git(nil, append([]string{"hash-object", "--no-filters", "--"}, argv...)...)
		if !ok {
			return nil, false
		}
		buf.Write(out)
	}
	return buf.Bytes(), true
}

// needsArgv reports a path --stdin-paths cannot carry faithfully.
func needsArgv(p string) bool {
	return strings.ContainsRune(p, '\n') || strings.HasPrefix(p, `"`)
}

// dropStatOnly removes the raw diff-files records of regular files whose bytes
// still hash to the index id. A touch or an identical rewrite leaves such a
// record until something refreshes the index, and git is read here without
// optional locks, so the tree would otherwise read as dirty.
func dropStatOnly(root string, worktree []byte, git gitRead) ([]byte, bool) {
	type rec struct {
		raw  []byte // header, NUL, path, NUL
		id   string
		path string
		keep bool
	}
	var recs []rec
	var stdin []byte
	var cand []int
	rest := worktree
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, 0)
		if i < 0 {
			return worktree, true
		}
		header := rest[:i]
		j := bytes.IndexByte(rest[i+1:], 0)
		if j < 0 {
			return worktree, true
		}
		r := rec{raw: rest[:i+1+j+1], path: string(rest[i+1 : i+1+j]), keep: true}
		rest = rest[i+1+j+1:]
		f := strings.Fields(string(header))
		unchangedMode := len(f) == 5 && f[4] == "M" && f[0] == ":"+f[1] && (f[1] == "100644" || f[1] == "100755")
		if unchangedMode {
			if worktreePath(r.path) && !needsArgv(r.path) && !blocksHash(root, r.path) {
				r.id = f[2]
				stdin = append(append(stdin, r.path...), '\n')
				cand = append(cand, len(recs))
			}
		}
		recs = append(recs, r)
	}
	if len(cand) == 0 {
		return worktree, true
	}
	out, ok := git(stdin, "hash-object", "--no-filters", "--stdin-paths")
	if !ok {
		return nil, false
	}
	ids := strings.Fields(string(out))
	if len(ids) != len(cand) {
		return nil, false
	}
	var kept []byte
	for n, i := range cand {
		recs[i].keep = ids[n] != recs[i].id
	}
	for _, r := range recs {
		if r.keep {
			kept = append(kept, r.raw...)
		}
	}
	return kept, true
}

// hashlessEntry covers the entries hash-object cannot read. It cannot open a
// directory (an untracked nested repository lists as one) or follow a dangling
// symlink, and failing the whole read for either would leave the run
// unrecorded. A symlink's identity is its target text, as git stores it,
// written to buf; a directory has no content of its own to add.
func hashlessEntry(full string, fi os.FileInfo, buf *bytes.Buffer) bool {
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, _ := os.Readlink(full)
		sum := sha256.Sum256([]byte(target))
		buf.WriteString(hex.EncodeToString(sum[:]) + "\n")
		return true
	}
	return fi.IsDir()
}

// blocksHash reports a path hash-object would block opening: a FIFO, socket,
// or device, including a symlink that resolves to one.
func blocksHash(root, p string) bool {
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(p)))
	return err == nil && isBlocking(fi)
}

func isBlocking(fi os.FileInfo) bool {
	return fi.Mode()&(os.ModeNamedPipe|os.ModeSocket|os.ModeDevice|os.ModeCharDevice) != 0
}

// missingDigest is one line for every flagged path with no file, so a sparse
// checkout's many absent paths cost no git call and no memory per path, yet
// deleting a flagged file still changes the status.
func missingDigest(missing []string) []byte {
	if len(missing) == 0 {
		return nil
	}
	h := sha256.New()
	for _, p := range missing {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return fmt.Appendf(nil, "missing %x\n", h.Sum(nil))
}

// skipNonRegular splits paths hash-object can read, with their Lstat, from
// paths with no file at all.
func skipNonRegular(root string, paths []string) (kept, missing []string, infos map[string]os.FileInfo) {
	infos = make(map[string]os.FileInfo)
	for _, p := range paths {
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil {
			if os.IsNotExist(err) {
				missing = append(missing, p)
			}
			continue
		}
		if !blocksHash(root, p) {
			kept = append(kept, p)
			infos[p] = fi
		}
	}
	return kept, missing, infos
}

// worktreePath is a path that stays inside the repository. hash-object reads
// the named file, so an absolute path or a `..` component would hash
// something git was not asked to track.
func worktreePath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) || filepath.IsAbs(p) {
		return false
	}
	clean := path.Clean(filepath.ToSlash(p))
	return clean != ".." && !strings.HasPrefix(clean, "../") && clean != "."
}

// StateDirEnv names the state directory an isolated run's children use: the
// throwaway HOME they run under holds none of the caller's state.
const StateDirEnv = "GATE_STATE_DIR"

// StateDir is $GATE_STATE_DIR when absolute, else $XDG_STATE_HOME, or
// ~/.local/state where that is unset or not absolute, which is what the XDG
// spec says a reader must then assume.
func StateDir(e env.Env) (string, error) {
	home, _ := e.UserHomeDir()
	return StateDirFrom(e.Getenv, home)
}

// StateDirFrom is StateDir over an arbitrary lookup. home is used when the
// lookup yields no absolute state directory; empty is an error.
func StateDirFrom(lookup func(string) string, home string) (string, error) {
	if dir := lookup(StateDirEnv); filepath.IsAbs(dir) {
		return dir, nil
	}
	return env.XDGDir(lookup, home, "XDG_STATE_HOME", ".local", "state")
}

// Canonical resolves symlinks so the key does not depend on which path the
// caller happened to cd through.
func Canonical(root string) string {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		return resolved
	}
	return root
}

// Path is where root's record lives: the hex SHA-256 of the canonical root,
// so any path maps to one flat file name. root is used as given.
func Path(e env.Env, root string) (string, error) {
	dir, err := StateDir(e)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(dir, "gate", "results", hex.EncodeToString(sum[:])+".json"), nil
}

// readFile reads the record at path. The directory is opened as a root and
// the base name is opened inside it, so the lookup stays the one file Path
// computed.
func readFile(path string) ([]byte, error) {
	dir, name := filepath.Split(path)
	fsys, err := os.OpenRoot(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	f, err := fsys.Open(name)
	if err != nil {
		return nil, errors.Join(err, fsys.Close())
	}
	data, rerr := io.ReadAll(f)
	return data, errors.Join(rerr, f.Close(), fsys.Close())
}

// Read reads the record written for root, keyed the same way a run writes it.
func Read(e env.Env, root string) ([]byte, error) {
	path, err := Path(e, Canonical(root))
	if err != nil {
		return nil, err
	}
	return readFile(path)
}

// Load reads the fields a freshness check compares. A missing file is
// os.ErrNotExist.
func Load(e env.Env, root string) (Loaded, error) {
	path, err := Path(e, Canonical(root))
	if err != nil {
		return Loaded{}, err
	}
	data, err := readFile(path)
	if err != nil {
		return Loaded{}, err
	}
	var rec struct {
		Schema  int    `json:"schema"`
		Head    string `json:"head"`
		Status  string `json:"status"`
		Partial bool   `json:"partial"`
		Exit    int    `json:"exit"`
		Tree    string `json:"tree"`
		Inputs  string `json:"inputs"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return Loaded{}, err
	}
	return Loaded{
		Schema: rec.Schema, Head: rec.Head, Status: rec.Status,
		Partial: rec.Partial, Exit: rec.Exit, Path: path, Tree: rec.Tree, Inputs: rec.Inputs,
	}, nil
}

// Carries is whether a record made at another head still names state's tree:
// state is a clean checkout of exactly the tree the run gated, as after
// committing it.
func Carries(ctx context.Context, root string, l Loaded, state State) bool {
	if l.Tree == "" || l.Schema != Schema || !state.OK || state.Dirty || (l.Head == state.Head && l.Status == state.Status) {
		return false
	}
	return TreeID(ctx, root, false) == l.Tree
}

// Verdict is why a loaded record is or is not fresh: a tree or schema
// mismatch is stale even when the run failed, a failed run is failed even
// when partial, and partial is only the remaining case. An empty reason
// means fresh. A partial run named only some gates, so it is not a pass of
// this tree even when head, status, and exit agree.
func Verdict(schema int, head, status string, partial bool, exit int, state State) (bool, string) {
	if !state.OK || schema != Schema || head != state.Head || status != state.Status {
		return false, "stale"
	}
	if exit != 0 {
		return false, "failed"
	}
	if partial {
		return false, "partial"
	}
	return true, ""
}

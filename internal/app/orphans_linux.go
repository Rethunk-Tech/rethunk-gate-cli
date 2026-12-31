//go:build linux

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"
)

// killOrphans SIGKILLs every process still carrying entry (a NAME=value pair)
// in its environment. A child that called setsid left the gate's process
// group, so the group kill never reaches it; the environment follows it
// anywhere, and the entry is unique to one gate's run.
//
// A process in the middle of execve reads an empty environ while its exe link
// already resolves, so those are read again for a short while. Processes that
// keep an empty environment (some services) would cost the whole wait, so a
// process that started before the gate's command (start ticks below since, 0
// for unknown) is skipped: it cannot be a descendant.
func killOrphans(entry string, since uint64) {
	want := []byte(entry)
	self := os.Getpid()
	var buf []byte
	var pending []string
	for _, dir := range procDirs() {
		if pid, err := strconv.Atoi(filepath.Base(dir)); err != nil || pid == self {
			continue
		}
		if judge(dir, want, since, &buf) {
			pending = append(pending, dir)
		}
	}
	for range 10 {
		if len(pending) == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
		still := pending[:0]
		for _, dir := range pending {
			if judge(dir, want, since, &buf) {
				still = append(still, dir)
			}
		}
		pending = still
	}
}

// killProfileHolders SIGKILLs each of this user's processes whose browser
// profile is inside dir, a temp directory one run holds alone. A browser that
// overwrote its environment, or left for a cgroup of its own, still names its
// profile on its command line. Only that argument matches, so an editor open
// on a file in dir is left alone. Chromium rewrites its command line into one
// space-joined string, so in a command line of one string the argument is
// looked for after a space too. No start-time bound is needed: dir is locked
// by its holder, or freshly made under a random name, so no other run's
// browser can name it.
func killProfileHolders(dir string) {
	if dir == "" {
		return
	}
	flag := []byte("--user-data-dir=" + dir + "/")
	uid := uint32(os.Getuid())
	for _, proc := range procDirs() {
		pid, err := strconv.Atoi(filepath.Base(proc))
		if err != nil || pid == os.Getpid() {
			continue
		}
		data, err := os.ReadFile(filepath.Clean(filepath.Join(proc, "cmdline")))
		if err != nil || !namesProfile(data, flag) {
			continue
		}
		info, err := os.Stat(proc)
		if err != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == uid {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// namesProfile reports whether the command line has an argument that starts
// with flag.
func namesProfile(cmdline, flag []byte) bool {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	if len(args) == 1 {
		args = bytes.Split(args[0], []byte{' '})
	}
	return slices.ContainsFunc(args, func(a []byte) bool { return bytes.HasPrefix(a, flag) })
}

// processStart is the start time, in clock ticks since boot, of pid; 0 when
// it cannot be read.
func processStart(pid int) uint64 {
	return statStart(filepath.Join("/proc", strconv.Itoa(pid)))
}

// statStart reads field 22 of dir/stat. The command name in field 2 may hold
// spaces and parentheses, so fields count from the last ')'.
func statStart(dir string) uint64 {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "stat")))
	if err != nil {
		return 0
	}
	_, rest, ok := bytes.CutLast(data, []byte{')'})
	if !ok {
		return 0
	}
	fields := bytes.Fields(rest)
	// fields[0] is field 3 (state), so field 22 is fields[19].
	if len(fields) < 20 {
		return 0
	}
	n, err := strconv.ParseUint(string(fields[19]), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// judge kills the process behind dir when its environment carries want, and
// reports whether it could not tell yet because the environ read came back empty
// from a live process. One that started before since is neither: stat is read
// only once the environment has made the process a candidate, since nearly
// every process on the host is ruled out by its environment alone.
func judge(dir string, want []byte, since uint64, buf *[]byte) bool {
	env, err := readEnviron(dir, buf)
	if err != nil {
		return false
	}
	if len(env) == 0 {
		// Kernel threads and zombies have no readable exe link.
		_, err := os.Readlink(filepath.Join(dir, "exe"))
		return err == nil && !startedBefore(dir, since)
	}
	if !bytes.Contains(env, want) {
		return false
	}
	pid, _ := strconv.Atoi(filepath.Base(dir))
	for kv := range bytes.SplitSeq(env, []byte{0}) {
		if bytes.Equal(kv, want) {
			if !startedBefore(dir, since) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			break
		}
	}
	return false
}

// procDirs lists /proc/<pid> for every numeric entry.
func procDirs() []string {
	f, err := os.Open("/proc")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	names, _ := f.Readdirnames(-1)
	dirs := make([]string, 0, len(names))
	for _, n := range names {
		if n != "" && n[0] >= '0' && n[0] <= '9' {
			dirs = append(dirs, "/proc/"+n)
		}
	}
	return dirs
}

func liveRunLogs() map[string]bool {
	live := make(map[string]bool)
	prefix := []byte(activeRunVar + "=")
	var buf []byte
	for _, dir := range procDirs() {
		env, err := readEnviron(dir, &buf)
		if err != nil || !bytes.Contains(env, prefix) {
			continue
		}
		var entry []byte
		for kv := range bytes.SplitSeq(env, []byte{0}) {
			if rest, ok := bytes.CutPrefix(kv, prefix); ok {
				entry = rest
			}
		}
		if _, path, ok := bytes.Cut(entry, []byte{' '}); ok && len(path) > 0 {
			live[string(path)] = true
		}
	}
	return live
}

// readEnviron reads dir/environ into *buf, which is reused across processes so
// a sweep of every process on the host allocates once. The result is valid
// until the next call with the same buf.
func readEnviron(dir string, buf *[]byte) ([]byte, error) {
	fd, err := syscall.Open(filepath.Clean(filepath.Join(dir, "environ")), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Close(fd) }()
	if cap(*buf) == 0 {
		*buf = make([]byte, 0, 16<<10)
	}
	b := (*buf)[:0]
	for {
		if len(b) == cap(b) {
			b = append(b, 0)[:len(b)]
		}
		n, err := syscall.Read(fd, b[len(b):cap(b)])
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return nil, err
		}
		if n == 0 {
			*buf = b
			return b, nil
		}
		b = b[:len(b)+n]
	}
}

// startedBefore reports whether the process at dir is known to have started
// before since, 0 for no bound.
func startedBefore(dir string, since uint64) bool {
	if since == 0 {
		return false
	}
	start := statStart(dir)
	return start > 0 && start < since
}

// pidNamespace is this process's pid namespace link, "" when unreadable.
func pidNamespace() string {
	ns, _ := os.Readlink("/proc/self/ns/pid")
	return ns
}

// inOurPIDNamespace reports whether the process at dir shares this process's
// pid namespace; one whose namespace cannot be read is not.
func inOurPIDNamespace(dir string) bool {
	ours := pidNamespace()
	if ours == "" {
		return false
	}
	theirs, err := os.Readlink(filepath.Join(dir, "ns", "pid"))
	return err == nil && theirs == ours
}

// killDeadRunOrphans sweeps every process on the host.
func killDeadRunOrphans() {
	killDeadRunOrphansIn(procDirs())
}

// killDeadRunOrphansIn SIGKILLs each process among the /proc dirs whose
// effective GATE_ACTIVE_RUN names a pid that is gone: a gate killed with
// SIGKILL never ran killOrphans, and its children sit in their own process
// groups. A pid number only means something in the namespace of the gate that
// recorded it, so the owner is tested only when GATE_ACTIVE_RUN_NS names this
// process's namespace; an entry without one is judged only for a process in
// this namespace. A pid that has been reused reads as alive and is skipped,
// which errs toward leaving a process.
func killDeadRunOrphansIn(dirs []string) {
	prefix := []byte(activeRunVar + "=")
	nsPrefix := []byte(activeRunNSVar + "=")
	ours := pidNamespace()
	self := os.Getpid()
	var buf []byte
	for _, dir := range dirs {
		pid, err := strconv.Atoi(filepath.Base(dir))
		if err != nil || pid == self {
			continue
		}
		env, err := readEnviron(dir, &buf)
		if err != nil || !bytes.Contains(env, prefix) {
			continue
		}
		var entry, ownerNS []byte
		for kv := range bytes.SplitSeq(env, []byte{0}) {
			if rest, ok := bytes.CutPrefix(kv, prefix); ok {
				entry = rest
			}
			if rest, ok := bytes.CutPrefix(kv, nsPrefix); ok {
				ownerNS = rest
			}
		}
		if len(entry) == 0 {
			continue
		}
		if len(ownerNS) > 0 {
			if ours == "" || string(ownerNS) != ours {
				continue
			}
		} else if !inOurPIDNamespace(dir) {
			continue
		}
		owner, _, _ := bytes.Cut(entry, []byte{' '})
		if n, err := strconv.Atoi(string(owner)); err == nil && n > 0 && !pidAlive(n) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

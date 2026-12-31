//go:build linux

package app

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// userHz is the unit of /proc/stat, fixed at 100 for userspace.
const userHz = 100

func systemCPU() cpuSample {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuSample{}
	}
	s := parseStat(string(data))
	for _, who := range []int{syscall.RUSAGE_SELF, syscall.RUSAGE_CHILDREN} {
		var u syscall.Rusage
		if syscall.Getrusage(who, &u) != nil {
			return cpuSample{}
		}
		s.own += time.Duration(u.Utime.Nano() + u.Stime.Nano())
	}
	s.at = time.Now()
	return s
}

// parseStat is the machine's side of a sample: the busy time on the "cpu"
// line (all but idle and iowait; guest is already in user) and the CPU count.
func parseStat(data string) cpuSample {
	var s cpuSample
	for line := range strings.Lines(data) {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			s.cpus++
			continue
		}
		if len(f) < 9 {
			return cpuSample{}
		}
		for _, i := range []int{1, 2, 3, 6, 7, 8} {
			n, err := strconv.ParseInt(f[i], 10, 64)
			if err != nil {
				return cpuSample{}
			}
			s.machine += time.Duration(n) * time.Second / userHz
		}
		s.ok = true
	}
	return s
}

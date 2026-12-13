//go:build linux

package procstat

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const supported = true

// Read reads pid from /proc.
func Read(pid int) (Process, bool) {
	dir := "/proc/" + strconv.Itoa(pid) + "/"
	stat, err := os.ReadFile(dir + "stat")
	if err != nil {
		return Process{}, false
	}
	p, ok := parseStat(stat, bootTime(), os.Getpagesize())
	if !ok || p.PID != pid {
		return Process{}, false
	}
	if raw, err := os.ReadFile(dir + "cmdline"); err == nil {
		p.Args = strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if len(p.Args) == 1 && p.Args[0] == "" {
			p.Args = nil
		}
	}
	return p, true
}

// bootTime is when the system started, /proc/stat's btime.
var bootTime = sync.OnceValue(func() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			if s, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return time.Unix(s, 0)
			}
		}
	}
	return time.Time{}
})

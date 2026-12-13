package procstat

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"strings"
	"time"
)

// clockTick is USER_HZ, the unit /proc counts processor time in: 100 on
// every architecture Linux runs on, whatever the kernel's own HZ.
const clockTick = time.Second / 100

// parseStat reads /proc/<pid>/stat: pid (comm) state ppid ..., the comm
// in parentheses that may hold any byte, ')' too; boot is when the system
// started and page the size of a page, which its times and memory count in.
func parseStat(b []byte, boot time.Time, page int) (Process, bool) {
	open, close := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open <= 0 || close < open {
		return Process{}, false
	}
	pid, err := strconv.Atoi(string(bytes.TrimSpace(b[:open])))
	if err != nil || pid <= 0 {
		return Process{}, false
	}
	// Fields from the third on: state is [0], ppid [1], utime [11],
	// stime [12], starttime [19], rss [21].
	f := strings.Fields(string(b[close+1:]))
	if len(f) < 22 {
		return Process{}, false
	}
	num := func(i int) uint64 { n, _ := strconv.ParseUint(f[i], 10, 64); return n }
	p := Process{
		PID:  pid,
		PPID: int(num(1)),
		Name: string(b[open+1 : close]),
		CPU:  time.Duration(num(11)+num(12)) * clockTick,
		RSS:  num(21) * uint64(page),
	}
	if !boot.IsZero() {
		p.Started = boot.Add(time.Duration(num(19)) * clockTick)
	}
	return p, true
}

// parseProcArgs2 reads KERN_PROCARGS2's arguments:
//
//	[int32 argc][exec_path\0][\0 padding][argv[0]\0]...[argv[argc-1]\0][envp...]
//
// argv[0] is the kernel's exec_path, which a process cannot rewrite.
func parseProcArgs2(raw []byte) []string {
	if len(raw) < 4 {
		return nil
	}
	argc := int(int32(binary.LittleEndian.Uint32(raw)))
	rest := raw[4:]
	nul := bytes.IndexByte(rest, 0)
	if argc <= 0 || argc > 4096 || nul <= 0 {
		return nil
	}
	exe := string(rest[:nul])
	rest = bytes.TrimLeft(rest[nul:], "\x00")
	args := make([]string, 0, argc)
	for len(args) < argc {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			break
		}
		args = append(args, string(rest[:end]))
		rest = rest[end+1:]
	}
	if len(args) == 0 {
		return []string{exe}
	}
	args[0] = exe
	return args
}

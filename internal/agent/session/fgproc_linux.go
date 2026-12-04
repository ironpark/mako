//go:build linux

package session

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func procControllingTpgid(pid int) (int, bool) {
	if !linuxProcOwnedByCurrentUser(pid) {
		return 0, false
	}
	_, tpgid, ok := linuxProcPgrpAndTpgid(pid)
	if !ok || tpgid <= 0 {
		return 0, false
	}
	return tpgid, true
}

func procArgvCWD(pgrp int) (argv []string, cwd string, ok bool) {
	if args, dir, found := linuxProcArgvCWD(pgrp); found {
		return args, dir, true
	}
	// Fall back to scanning /proc for another member of pgrp owned by current user.
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, "", false
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if !linuxProcOwnedByCurrentUser(pid) {
			continue
		}
		pg, _, foundStat := linuxProcPgrpAndTpgid(pid)
		if !foundStat || pg != pgrp {
			continue
		}
		if args, dir, found := linuxProcArgvCWD(pid); found {
			return args, dir, true
		}
	}
	return nil, "", false
}

func linuxProcOwnedByCurrentUser(pid int) bool {
	fi, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(os.Getuid())
}

func linuxProcArgvCWD(pid int) ([]string, string, bool) {
	if !linuxProcOwnedByCurrentUser(pid) {
		return nil, "", false
	}
	base := "/proc/" + strconv.Itoa(pid)
	exePath, err := os.Readlink(base + "/exe")
	if err != nil || exePath == "" || strings.HasSuffix(exePath, " (deleted)") {
		return nil, "", false
	}
	raw, err := os.ReadFile(base + "/cmdline")
	if err != nil || len(raw) == 0 {
		return nil, "", false
	}
	raw = bytes.TrimRight(raw, "\x00")
	if len(raw) == 0 {
		return nil, "", false
	}
	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, 0, len(parts))
	for i, p := range parts {
		if i == 0 {
			// Bind argv[0] to kernel-verified /proc/<pid>/exe so userspace
			// cannot spoof executable identity via cmdline.
			argv = append(argv, exePath)
			continue
		}
		argv = append(argv, string(p))
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, "", false
	}
	cwd, err := os.Readlink(base + "/cwd")
	if err != nil {
		cwd = ""
	}
	return argv, cwd, true
}

func linuxProcPgrpAndTpgid(pid int) (pgrp int, tpgid int, ok bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1, -1, false
	}
	// Field 2 (comm) is in parentheses and may contain spaces; skip past the last ')'.
	idx := bytes.LastIndexByte(data, ')')
	if idx < 0 || idx+2 >= len(data) {
		return -1, -1, false
	}
	fields := strings.Fields(string(data[idx+2:]))
	// After ") ": fields[0]=state, fields[1]=ppid, fields[2]=pgrp,
	// fields[3]=session, fields[4]=tty_nr, fields[5]=tpgid.
	if len(fields) < 6 {
		return -1, -1, false
	}
	pg, err := strconv.Atoi(fields[2])
	if err != nil {
		return -1, -1, false
	}
	tg, err := strconv.Atoi(fields[5])
	if err != nil {
		return -1, -1, false
	}
	return pg, tg, true
}

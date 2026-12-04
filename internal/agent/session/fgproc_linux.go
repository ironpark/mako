//go:build linux

package session

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

func procArgvCWD(pgrp int) (argv []string, cwd string, ok bool) {
	if args, dir, found := linuxProcArgvCWD(pgrp); found {
		return args, dir, true
	}
	// Fallback: scan /proc for a process belonging to pgrp.
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, "", false
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if linuxProcPgrp(pid) != pgrp {
			continue
		}
		if args, dir, found := linuxProcArgvCWD(pid); found {
			return args, dir, true
		}
	}
	return nil, "", false
}

func linuxProcArgvCWD(pid int) ([]string, string, bool) {
	base := "/proc/" + strconv.Itoa(pid)
	raw, err := os.ReadFile(base + "/cmdline")
	if err != nil || len(raw) == 0 {
		return nil, "", false
	}
	raw = bytes.TrimSuffix(raw, []byte{0})
	if len(raw) == 0 {
		return nil, "", false
	}
	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, 0, len(parts))
	for _, p := range parts {
		argv = append(argv, string(p))
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, "", false
	}
	cwd, _ := os.Readlink(base + "/cwd")
	return argv, cwd, true
}

func linuxProcPgrp(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1
	}
	// Field 2 (comm) is in parentheses and may contain spaces; skip past the last ')'.
	idx := bytes.LastIndexByte(data, ')')
	if idx < 0 || idx+2 >= len(data) {
		return -1
	}
	fields := strings.Fields(string(data[idx+2:]))
	// After ") ": fields[0]=state, fields[1]=ppid, fields[2]=pgrp.
	if len(fields) < 3 {
		return -1
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return -1
	}
	return pgrp
}

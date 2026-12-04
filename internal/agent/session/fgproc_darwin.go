//go:build darwin

package session

import (
	"bytes"
	"encoding/binary"
	"os"

	"golang.org/x/sys/unix"
)

func procArgvCWD(pgrp int) (argv []string, cwd string, ok bool) {
	if args, found := darwinProcArgv(pgrp); found {
		return args, "", true
	}
	// If the process group leader exited while another member still holds the
	// foreground process group, fall back to scanning this user's processes.
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, "", false
	}
	uid := uint32(os.Getuid())
	for _, kp := range procs {
		if kp.Eproc.Ucred.Uid != uid || int(kp.Eproc.Pgid) != pgrp {
			continue
		}
		if args, found := darwinProcArgv(int(kp.Proc.P_pid)); found {
			return args, "", true
		}
	}
	return nil, "", false
}

func darwinProcArgv(pid int) ([]string, bool) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, false
	}
	return parseDarwinProcArgs2(raw)
}

// parseDarwinProcArgs2 decodes macOS KERN_PROCARGS2 output:
//
//	[int32 argc][exec_path\0][\0 padding...][argv[0]\0]...[argv[argc-1]\0][envp...]
func parseDarwinProcArgs2(raw []byte) ([]string, bool) {
	if len(raw) < 4 {
		return nil, false
	}
	argc := int(int32(binary.LittleEndian.Uint32(raw[:4])))
	if argc <= 0 || argc > 4096 {
		return nil, false
	}
	rest := raw[4:]
	// Skip exec_path up to its terminating NUL.
	nul := bytes.IndexByte(rest, 0)
	if nul < 0 {
		return nil, false
	}
	rest = rest[nul:]
	// Skip NUL padding bytes between exec_path and argv[0].
	i := 0
	for i < len(rest) && rest[i] == 0 {
		i++
	}
	rest = rest[i:]

	argv := make([]string, 0, argc)
	for len(argv) < argc && len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			argv = append(argv, string(rest))
			break
		}
		argv = append(argv, string(rest[:end]))
		rest = rest[end+1:]
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, false
	}
	return argv, true
}

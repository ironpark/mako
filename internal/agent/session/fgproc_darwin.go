//go:build darwin

package session

import (
	"bytes"
	"encoding/binary"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// darwinSysProcInfo is the macOS proc_info syscall number (SYS_PROC_INFO),
	// used directly so cross-compiled CGO_ENABLED=0 builds do not require CGo.
	darwinSysProcInfo    = 336
	procInfoCallPidInfo  = 2
	procPidVnodePathInfo = 9
	vnodePathInfoSize    = 2352
	vnodeCdirPathOffset  = 152
	vnodePathMaxLen      = 1024
)

func procControllingTpgid(pid int) (int, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil {
		return 0, false
	}
	if kp.Eproc.Ucred.Uid != uint32(os.Getuid()) {
		return 0, false
	}
	tpgid := int(kp.Eproc.Tpgid)
	if tpgid <= 0 {
		return 0, false
	}
	return tpgid, true
}

func procArgvCWD(pgrp int) (argv []string, cwd string, ok bool) {
	uid := uint32(os.Getuid())
	if kp, err := unix.SysctlKinfoProc("kern.proc.pid", pgrp); err == nil && kp != nil && kp.Eproc.Ucred.Uid == uid {
		if args, found := darwinProcArgv(pgrp); found {
			return args, darwinProcCWD(pgrp), true
		}
	}
	// If the process group leader exited while another member still holds the
	// foreground process group, fall back to scanning this user's processes.
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, "", false
	}
	for _, kp := range procs {
		if kp.Eproc.Ucred.Uid != uid || int(kp.Eproc.Pgid) != pgrp {
			continue
		}
		pid := int(kp.Proc.P_pid)
		if args, found := darwinProcArgv(pid); found {
			return args, darwinProcCWD(pid), true
		}
	}
	return nil, "", false
}

func darwinProcCWD(pid int) string {
	var buf [vnodePathInfoSize]byte
	r1, _, errno := unix.Syscall6(
		darwinSysProcInfo,
		procInfoCallPidInfo,
		uintptr(pid),
		procPidVnodePathInfo,
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if errno != 0 || int(r1) < vnodeCdirPathOffset+1 {
		return ""
	}
	raw := buf[vnodeCdirPathOffset : vnodeCdirPathOffset+vnodePathMaxLen]
	if nul := bytes.IndexByte(raw, 0); nul >= 0 {
		raw = raw[:nul]
	}
	return string(raw)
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
//
// It binds argv[0] to the kernel-recorded exec_path so userspace processes
// cannot spoof their executable identity via argv[0].
func parseDarwinProcArgs2(raw []byte) ([]string, bool) {
	if len(raw) < 4 {
		return nil, false
	}
	argc := int(int32(binary.LittleEndian.Uint32(raw[:4])))
	if argc <= 0 || argc > 4096 {
		return nil, false
	}
	rest := raw[4:]
	// Read kernel-verified exec_path up to its terminating NUL.
	nul := bytes.IndexByte(rest, 0)
	if nul <= 0 {
		return nil, false
	}
	execPath := string(rest[:nul])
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
			return nil, false
		}
		argv = append(argv, string(rest[:end]))
		rest = rest[end+1:]
	}
	if len(argv) != argc || len(argv) == 0 {
		return nil, false
	}
	argv[0] = execPath
	return argv, true
}

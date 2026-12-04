//go:build unix

package session

import "golang.org/x/sys/unix"

// foregroundPgrpOf returns the PTY's active foreground process group ID for p.
// For direct PTY processes it prefers TIOCGPGRP on the master fd; for shim
// processes (where mako-core owns the PTY fd) it queries the controlling
// terminal's tpgid from the OS kernel using the root child PID.
func foregroundPgrpOf(p proc) (int, bool) {
	if p == nil {
		return 0, false
	}
	if dp, ok := p.(*directProc); ok && dp != nil && dp.tty != nil {
		if raw, err := dp.tty.SyscallConn(); err == nil {
			pgrp := -1
			_ = raw.Control(func(fd uintptr) {
				if v, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil {
					pgrp = v
				}
			})
			if pgrp > 0 {
				return pgrp, true
			}
		}
	}
	rootPID := p.pid()
	if rootPID <= 0 {
		return 0, false
	}
	return procControllingTpgid(rootPID)
}

// foregroundProcessOf inspects the PTY's active foreground process group and
// returns the foreground program's kernel-verified executable + argv and cwd
// when a child process (not the session's root process itself) is running in
// the foreground.
func foregroundProcessOf(p proc) (argv []string, cwd string, ok bool) {
	if p == nil {
		return nil, "", false
	}
	pgrp, ok := foregroundPgrpOf(p)
	if !ok || pgrp <= 0 || pgrp == p.pid() {
		return nil, "", false
	}
	return procArgvCWD(pgrp)
}

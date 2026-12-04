//go:build unix

package session

import "golang.org/x/sys/unix"

// foregroundPgrp returns the PTY's active foreground process group ID.
func (p *proc) foregroundPgrp() (int, bool) {
	if p == nil || p.tty == nil {
		return 0, false
	}
	raw, err := p.tty.SyscallConn()
	if err != nil {
		return 0, false
	}
	pgrp := -1
	_ = raw.Control(func(fd uintptr) {
		if v, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil {
			pgrp = v
		}
	})
	if pgrp <= 0 {
		return 0, false
	}
	return pgrp, true
}

// foregroundProcess inspects the PTY's active foreground process group and
// returns the foreground program's argv and cwd when a child process (not the
// session's root process itself) is running in the foreground.
func (p *proc) foregroundProcess() (argv []string, cwd string, ok bool) {
	pgrp, ok := p.foregroundPgrp()
	if !ok || pgrp == p.pid() {
		return nil, "", false
	}
	return procArgvCWD(pgrp)
}

//go:build darwin

package procscope

import (
	"os"

	"golang.org/x/sys/unix"
)

// szomb matches SZOMB (5) from <sys/proc.h> on Darwin.
const szomb = 5

// processes returns the PIDs of this user's non-zombie processes.
func processes() []int {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	uid := uint32(os.Getuid())
	var out []int
	for _, p := range procs {
		if p.Eproc.Ucred.Uid == uid && p.Proc.P_stat != szomb {
			out = append(out, int(p.Proc.P_pid))
		}
	}
	return out
}

// environ returns what can be read of the process's arguments and environment,
// NUL-separated.
func environ(pid int) []byte {
	b, _ := unix.SysctlRaw("kern.procargs2", pid)
	return b
}

func isZombie(int) bool {
	return false
}

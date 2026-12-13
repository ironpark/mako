//go:build darwin

package procstat

import (
	"bytes"
	"encoding/binary"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const supported = true

const (
	// sysProcInfo is SYS_PROC_INFO, called directly so a CGO_ENABLED=0
	// build reads it too.
	sysProcInfo         = 336
	procInfoCallPidInfo = 2
	procPidTaskInfo     = 4
	// taskInfoSize is sizeof(struct proc_taskinfo): six uint64s, then
	// twelve int32s.
	taskInfoSize = 96
)

// taskInfo is the start of struct proc_taskinfo, from <sys/proc_info.h>.
type taskInfo struct {
	VirtualSize, ResidentSize uint64
	TotalUser, TotalSystem    uint64 // in Mach absolute time units
}

// Read reads pid, a process of this user's.
func Read(pid int) (Process, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil || int(kp.Proc.P_pid) != pid || kp.Eproc.Ucred.Uid != uint32(os.Getuid()) {
		return Process{}, false
	}
	p := Process{
		PID:     pid,
		PPID:    int(kp.Eproc.Ppid),
		Name:    cString(kp.Proc.P_comm[:]),
		Started: time.Unix(kp.Proc.P_starttime.Sec, int64(kp.Proc.P_starttime.Usec)*1000),
	}
	if raw, err := unix.SysctlRaw("kern.procargs2", pid); err == nil {
		p.Args = parseProcArgs2(raw)
	}
	if ti, ok := readTaskInfo(pid); ok {
		p.RSS = ti.ResidentSize
		p.CPU = machDuration(ti.TotalUser + ti.TotalSystem)
	}
	return p, true
}

func readTaskInfo(pid int) (taskInfo, bool) {
	var buf [taskInfoSize]byte
	n, _, errno := unix.Syscall6(sysProcInfo, procInfoCallPidInfo, uintptr(pid), procPidTaskInfo, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if errno != 0 || int(n) < taskInfoSize {
		return taskInfo{}, false
	}
	le := binary.LittleEndian
	return taskInfo{
		VirtualSize:  le.Uint64(buf[0:]),
		ResidentSize: le.Uint64(buf[8:]),
		TotalUser:    le.Uint64(buf[16:]),
		TotalSystem:  le.Uint64(buf[24:]),
	}, true
}

// machDuration is t Mach absolute time units as a duration. A unit is a
// nanosecond on Intel and a tick of a 24 MHz clock on Apple silicon;
// mach_timebase_info, which says which, is libc's, so the ratio is taken
// from this process instead: its own task time in those units, over what
// getrusage says it is.
func machDuration(t uint64) time.Duration {
	numer, denom := timebase()
	return time.Duration(float64(t) * numer / denom)
}

var timebase = sync.OnceValues(func() (float64, float64) {
	fallback := func() (float64, float64) {
		if isArm64 {
			return 125, 3
		}
		return 1, 1
	}
	ti, ok := readTaskInfo(os.Getpid())
	var ru syscall.Rusage
	if !ok || syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return fallback()
	}
	used := time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	units := ti.TotalUser + ti.TotalSystem
	if used < 20*time.Millisecond || units == 0 {
		return fallback()
	}
	// Round to the known ratios, which a measurement only comes close to.
	r := float64(used) / float64(units)
	switch {
	case r > 30 && r < 55:
		return 125, 3
	case r > 0.75 && r < 1.3:
		return 1, 1
	}
	return float64(used), float64(units)
})

func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

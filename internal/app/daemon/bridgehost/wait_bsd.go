//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package bridgehost

import (
	"errors"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func waitLeaderUnreaped(pid int) {
	if pid <= 0 {
		return
	}
	kq, err := unix.Kqueue()
	if err != nil {
		for unix.Kill(pid, 0) == nil {
			time.Sleep(10 * time.Millisecond)
		}
		return
	}
	unix.CloseOnExec(kq)
	defer func() { _ = unix.Close(kq) }()

	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ENABLE|unix.EV_ONESHOT)
	change.Fflags = unix.NOTE_EXIT

	var events [1]unix.Kevent_t
	changes := []unix.Kevent_t{change}
	for {
		n, kerr := unix.Kevent(kq, changes, events[:], nil)
		if errors.Is(kerr, syscall.EINTR) {
			continue
		}
		changes = nil
		if kerr != nil || n > 0 {
			return
		}
	}
}

//go:build darwin

package corewire

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func peerUIDFromRawConn(raw syscall.RawConn) (uint32, error) {
	var (
		cred    *unix.Xucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	return cred.Uid, nil
}

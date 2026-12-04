//go:build linux

package corewire

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func peerUIDFromRawConn(raw syscall.RawConn) (uint32, error) {
	var (
		cred    *unix.Ucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	return cred.Uid, nil
}

//go:build unix && !darwin && !linux

package corewire

import (
	"errors"
	"syscall"
)

func peerUIDFromRawConn(syscall.RawConn) (uint32, error) {
	return 0, errors.New("corewire: peer credential lookup unsupported on this platform")
}

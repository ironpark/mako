//go:build unix && !darwin && !linux

package shimwire

import (
	"errors"
	"syscall"
)

func peerUIDFromRawConn(syscall.RawConn) (uint32, error) {
	return 0, errors.New("shimwire: peer credential lookup unsupported on this platform")
}

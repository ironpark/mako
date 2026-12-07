//go:build unix

package sandbox

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
)

// rawConnectTCP performs a raw syscall.Socket + syscall.Connect for one of the
// six IPv4/IPv6 loopback and unspecified address forms ("<form>:<port>").
// It reports whether the error was syscall.EPERM so TestHelperProcess can
// distinguish Seatbelt denial (exit 4) from routing/refusal errors (exit 3).
func rawConnectTCP(spec string) (bool, error) {
	form, portStr, ok := strings.Cut(spec, ":")
	if !ok {
		return false, fmt.Errorf("invalid SANDBOX_RAW_CONNECT_TCP %q", spec)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return false, fmt.Errorf("invalid port in %q", spec)
	}

	var domain int
	var sa syscall.Sockaddr
	switch form {
	case "ipv4-loopback":
		domain = syscall.AF_INET
		sa = &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}
	case "ipv4-any":
		domain = syscall.AF_INET
		sa = &syscall.SockaddrInet4{Port: port, Addr: [4]byte{0, 0, 0, 0}}
	case "ipv6-loopback":
		domain = syscall.AF_INET6
		sa = &syscall.SockaddrInet6{Port: port, Addr: [16]byte{15: 1}}
	case "ipv6-any":
		domain = syscall.AF_INET6
		sa = &syscall.SockaddrInet6{Port: port}
	case "ipv6-v4mapped-loopback":
		domain = syscall.AF_INET6
		sa = &syscall.SockaddrInet6{Port: port, Addr: [16]byte{10: 0xff, 11: 0xff, 12: 127, 15: 1}}
	case "ipv6-v4mapped-any":
		domain = syscall.AF_INET6
		sa = &syscall.SockaddrInet6{Port: port, Addr: [16]byte{10: 0xff, 11: 0xff}}
	default:
		return false, fmt.Errorf("unknown raw connect form %q", form)
	}

	fd, err := syscall.Socket(domain, syscall.SOCK_STREAM, 0)
	if err != nil {
		return errors.Is(err, syscall.EPERM), fmt.Errorf("socket(%s): %w", form, err)
	}
	defer syscall.Close(fd)

	if err := syscall.Connect(fd, sa); err != nil {
		return errors.Is(err, syscall.EPERM), fmt.Errorf("connect(%s, port=%d): %w", form, port, err)
	}
	return false, nil
}

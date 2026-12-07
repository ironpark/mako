//go:build !windows

package daemon

import "syscall"

// dialRawV4MappedV6 opens a dual-stack AF_INET6 TCP socket and invokes raw
// syscall.Connect to [::ffff:<ip4>]:<port> (e.g. [::ffff:0.0.0.0]:5037) to
// verify OS sandbox profiles cannot be bypassed via IPv4-mapped IPv6 addresses.
func dialRawV4MappedV6(ip4 [4]byte, port int) error {
	fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	_ = syscall.SetsockoptInt(fd, syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY, 0)
	var addr [16]byte
	addr[10] = 0xff
	addr[11] = 0xff
	copy(addr[12:16], ip4[:])
	return syscall.Connect(fd, &syscall.SockaddrInet6{
		Port: port,
		Addr: addr,
	})
}

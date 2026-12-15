// Package listenaddr checks the TCP address that the Agent Host Protocol
// endpoint listens on (docs/ahp.md). It delegates core address validation to
// internal/wire/config so runtime AHP serving and `mako config check` share a
// single definition without pulling in the AHP HTTP/WebSocket server.
package listenaddr

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/wire/config"
)

// Check refuses addr as the endpoint's listen address. Without allowRemote,
// its host must be localhost or a loopback IP address. With allowRemote, it
// can also be one global unicast IP address that is not loopback, such as a
// tailnet address. Every interface (0.0.0.0, ::), host names other than
// localhost, and multicast stay refused. With allowRemote, the port must be
// a fixed number from 1 to 65535: workspace sandboxes close that port on
// every host, and they must know it before the endpoint listens.
func Check(addr string, allowRemote bool) error {
	return config.CheckAHPListen(addr, allowRemote)
}

// CheckBound refuses bound, the IP address that the endpoint bound for addr,
// a listen address that Check let through. bound must be the IP address
// that addr names, or a loopback address when addr names localhost, whatever
// localhost resolves to.
func CheckBound(addr string, bound net.IP) error {
	host, _, err := net.SplitHostPort(addr)
	ok := err == nil && bound != nil
	if ok {
		if ip := net.ParseIP(host); ip != nil {
			ok = bound.Equal(ip)
		} else {
			ok = strings.EqualFold(host, "localhost") && bound.IsLoopback()
		}
	}
	if !ok {
		return fmt.Errorf("ahp: bound address %s is not the listen address %q", bound, addr)
	}
	return nil
}

// RemotePort returns the port of addr when the endpoint listens there with
// allowRemote and addr is not loopback, and 0 for any other address.
func RemotePort(addr string) int {
	if Check(addr, true) != nil {
		return 0
	}
	host, port, _ := net.SplitHostPort(addr)
	if LoopbackHost(host) {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}

// LoopbackHost reports whether host is localhost or a loopback IP address.
func LoopbackHost(host string) bool {
	return config.LoopbackHost(host)
}

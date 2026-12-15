//go:build !windows

package p2p

import (
	"errors"
	"net"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/makoenv"
)

// dialSSHAgentAt connects to the SSH agent sock names, refusing Mako proxy sockets.
func dialSSHAgentAt(sock string) (net.Conn, error) {
	sock = strings.TrimSpace(sock)
	if sock == "" || makoenv.IsMakoSSHAgentSocket(sock, "") {
		return nil, errors.New("no SSH agent")
	}
	return net.DialTimeout("unix", sock, 2*time.Second)
}

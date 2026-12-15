package p2p

import (
	"net"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/ironpark/mako/internal/sys/makoenv"
)

// opensshAgentPipe is the pipe Windows' own OpenSSH agent serves, which
// sets no SSH_AUTH_SOCK.
const opensshAgentPipe = `\\.\pipe\openssh-ssh-agent`

// dialSSHAgentAt connects to the SSH agent: the pipe or socket sock names,
// else Windows' own.
func dialSSHAgentAt(sock string) (net.Conn, error) {
	timeout := 2 * time.Second
	sock = strings.TrimSpace(sock)
	if makoenv.IsMakoSSHAgentSocket(sock, "") {
		sock = ""
	}
	if len(sock) >= 9 && (strings.EqualFold(sock[:9], `\\.\pipe\`) || strings.EqualFold(sock[:9], `//./pipe/`)) {
		return winio.DialPipe(sock, &timeout)
	}
	if sock != "" {
		// A socket Go reaches; Git for Windows' MSYS one is not, and
		// its user may have added the key to Windows' agent too.
		if conn, err := net.DialTimeout("unix", sock, timeout); err == nil {
			return conn, nil
		}
	}
	return winio.DialPipe(opensshAgentPipe, &timeout)
}

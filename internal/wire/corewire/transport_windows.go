//go:build windows

package corewire

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Listen creates a Windows Named Pipe listener secured by an owner-SID-only
// SDDL DACL and FILE_PIPE_REJECT_REMOTE_CLIENTS.
func Listen(addr string) (net.Listener, error) {
	if addr == "" {
		return nil, errors.New("corewire: empty pipe address")
	}
	sid, err := currentUserSID()
	if err != nil {
		return nil, fmt.Errorf("corewire: resolve current user SID: %w", err)
	}
	return winio.ListenPipe(addr, &winio.PipeConfig{
		SecurityDescriptor: fmt.Sprintf("D:P(A;;GA;;;%s)", sid),
		MessageMode:        false,
		InputBufferSize:    64 << 10,
		OutputBufferSize:   64 << 10,
	})
}

// Dial connects to the Windows Named Pipe at addr.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	if addr == "" {
		return nil, errors.New("corewire: empty pipe address")
	}
	return winio.DialPipeContext(ctx, addr)
}

// VerifyPeerUID verifies the connection; on Windows the Named Pipe SDDL DACL
// and PIPE_REJECT_REMOTE_CLIENTS enforce local owner-SID access at accept time.
func VerifyPeerUID(conn net.Conn) error {
	if conn == nil {
		return errors.New("corewire: nil connection")
	}
	return nil
}

func currentUserSID() (string, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return "", err
	}
	defer tok.Close()
	user, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

//go:build unix

package corewire

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// Listen creates a 0600 Unix domain socket listener at addr after validating
// that its parent directory is user-owned, non-symlink, and mode 0700.
func Listen(addr string) (net.Listener, error) {
	if addr == "" {
		return nil, errors.New("corewire: empty socket address")
	}
	dir := filepath.Dir(addr)
	if err := ensureSecureSocketDir(dir); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(addr); err == nil {
		if fi.Mode()&os.ModeSocket != 0 {
			_ = os.Remove(addr)
		}
	}
	ln, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(addr, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// Dial connects to the Unix domain socket at addr.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	if addr == "" {
		return nil, errors.New("corewire: empty socket address")
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

// VerifyPeerUID validates via OS socket peer credentials that the remote peer
// on conn belongs to os.Getuid().
func VerifyPeerUID(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("corewire: expected *net.UnixConn, got %T", conn)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	uid, err := peerUIDFromRawConn(raw)
	if err != nil {
		return err
	}
	want := uint32(os.Getuid())
	if uid != want {
		return fmt.Errorf("corewire: peer uid %d does not match %d", uid, want)
	}
	return nil
}

func ensureSecureSocketDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("corewire: socket dir %q must not be a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("corewire: socket dir %q is not a directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("corewire: cannot verify owner of socket dir %q", dir)
	}
	if st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("corewire: socket dir %q owned by uid %d, want %d", dir, st.Uid, os.Getuid())
	}
	return os.Chmod(dir, 0o700)
}

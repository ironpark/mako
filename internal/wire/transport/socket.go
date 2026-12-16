// Package transport carries mako's protocol frames: between a front-end
// and the daemon of its machine on the daemon's Unix socket, and between
// daemons on IVNP streams.
package transport

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ErrInUse is a socket another daemon listens on.
var ErrInUse = protocol.ErrDaemonInUse

// Listen listens on the Unix socket at path, which only this user may
// reach. A socket left behind by a daemon that is gone is replaced; one a
// daemon still answers on is not.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("%s: %w", path, ErrInUse)
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", path, err)
	}
	owned := OwnListener(ln, path)
	if err := os.Chmod(path, 0o600); err != nil {
		owned.Close()
		return nil, err
	}
	return owned, nil
}

// OwnListener wraps a Unix listener so Close removes path only when it
// still names the socket this listener created. A daemon finishing its
// shutdown after a newer daemon took over the path will not unlink the
// newer daemon's socket.
func OwnListener(ln net.Listener, path string) net.Listener {
	if uln, ok := ln.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	info, _ := os.Lstat(path)
	return &ownedListener{Listener: ln, path: path, info: info}
}

type ownedListener struct {
	net.Listener
	path string
	info os.FileInfo
	once sync.Once
	err  error
}

func (l *ownedListener) Close() error {
	l.once.Do(func() {
		l.err = l.Listener.Close()
		if l.info != nil {
			if cur, err := os.Lstat(l.path); err == nil && os.SameFile(l.info, cur) {
				_ = os.Remove(l.path)
			}
		}
	})
	return l.err
}

// Dial opens a greeted stream to the daemon on the socket at path, and
// returns the daemon's node record from its welcome.
func Dial(ctx context.Context, path string, hello *protocol.Hello) (*Stream, *protocol.Node, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", path, err)
	}
	s := NewStream(conn)
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopGreet := context.AfterFunc(ctx, func() { _ = conn.Close() })
	node, err := Greet(s, hello)
	if !stopGreet() {
		conn.Close()
		return nil, nil, ctx.Err()
	}
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return s, node, nil
}

// Greet sends hello on a fresh stream and returns the node that welcomes
// it.
func Greet(stream *Stream, hello *protocol.Hello) (*protocol.Node, error) {
	if err := stream.Hail(hello); err != nil {
		return nil, err
	}
	return stream.Welcomed()
}

// CloseWith hangs s up when ctx is done, if it is still open then.
func CloseWith(s *Stream, ctx context.Context) {
	stop := context.AfterFunc(ctx, func() {
		_ = s.Hangup()
	})
	s.addOnClose(func() {
		stop()
	})
}

// OnClose runs fn once when s is closed or hung up (or immediately if s is
// already closed).
func OnClose(s *Stream, fn func()) {
	s.addOnClose(fn)
}

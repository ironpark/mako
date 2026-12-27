package transport

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// failingListener fails its first accepts as a process out of file
// descriptors does, then gives one connection, then is closed.
type failingListener struct {
	fails    int
	accepted bool
}

func (l *failingListener) Accept() (net.Conn, error) {
	if l.fails > 0 {
		l.fails--
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: syscall.EMFILE}
	}
	if !l.accepted {
		l.accepted = true
		return &net.UnixConn{}, nil
	}
	return nil, &net.OpError{Op: "accept", Net: "unix", Err: net.ErrClosed}
}
func (l *failingListener) Close() error   { return nil }
func (l *failingListener) Addr() net.Addr { return &net.UnixAddr{Name: "test.sock", Net: "unix"} }

// A listener outlives accepts that fail for a while, neither spinning nor
// filling the log meanwhile.
func TestAcceptLoopOutlivesFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		var conns int
		start := time.Now()
		AcceptLoop(t.Context(), &failingListener{fails: 100}, slog.New(slog.NewTextHandler(&out, nil)), func(net.Conn) { conns++ })
		if conns != 1 {
			t.Fatalf("%d connections taken after the failures, want 1", conns)
		}
		// 5ms doubled up to a second: 8 waits of 1.275s, then 92s.
		if took := time.Since(start); took != 92*time.Second+1275*time.Millisecond {
			t.Fatalf("100 failures were waited out for %v", took)
		}
		if lines := bytes.Count(out.Bytes(), []byte("\n")); lines < 2 || lines > 10 {
			t.Fatalf("%d lines logged:\n%s", lines, out.String())
		}
	})
}

// A loop waiting out a failure ends with ctx.
func TestAcceptLoopEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		AcceptLoop(ctx, &failingListener{fails: 1 << 30}, slog.New(slog.DiscardHandler), func(net.Conn) {})
		if ctx.Err() == nil {
			t.Fatal("the loop ended before ctx did")
		}
	})
}

package client

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// silentDaemon listens at a socket of its own, greets each connection and
// then answers nothing, until the test ends.
func silentDaemon(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mako")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock") // short, as a Unix socket's path must be
	ln, err := transport.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}})
				_, _ = io.Copy(io.Discard, conn) // until the client hangs up
			}(conn)
		}
	}()
	return path
}

// A request keeps to its context after the daemon greets, by its deadline
// or by its being cancelled, and the client takes the next one as before.
func TestARequestKeepsToItsContext(t *testing.T) {
	path := silentDaemon(t)
	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Nodes(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a request past its deadline: %v", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := c.Nodes(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a request cancelled: %v", err)
	}
	if c.Node().GetId() != "d" {
		t.Fatalf("the client lost its daemon: %v", c.Node())
	}
}

func TestWaitSession(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-wait")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	ln, err := transport.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	hangupSeen := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "d"}}); err != nil {
					return
				}
				env, err := protocol.ReadFrame(s)
				if err != nil {
					return
				}
				if env.Type() != protocol.TypeWaitSession {
					return
				}
				req, err := protocol.Body[*protocol.WaitSession](env)
				if err != nil {
					_ = protocol.WriteError(s, env.GetId(), err)
					return
				}
				switch req.GetSessionId() {
				case "exited-now":
					_ = s.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
						SessionId: "exited-now",
						ExitCode:  0,
					})
				case "live-wait":
					time.Sleep(60 * time.Millisecond)
					_ = s.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
						SessionId: "live-wait",
						ExitCode:  42,
					})
				case "stopped-sess":
					_ = protocol.WriteError(s, env.GetId(), &protocol.CodedError{
						Code:    "stopped",
						Message: `session "stopped-sess" is stopped and has no exit status`,
						Args:    []string{"stopped-sess"},
					})
				case "hang-forever":
					_, _ = io.Copy(io.Discard, conn)
					select {
					case hangupSeen <- struct{}{}:
					default:
					}
				}
			}(conn)
		}
	}()

	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	t.Run("immediate exited", func(t *testing.T) {
		ex, err := c.WaitSession(context.Background(), &protocol.WaitSession{SessionId: "exited-now"})
		if err != nil {
			t.Fatalf("WaitSession: %v", err)
		}
		if ex.GetSessionId() != "exited-now" || ex.GetExitCode() != 0 {
			t.Fatalf("got %+v, want exited-now code 0", ex)
		}
	})

	t.Run("live wait", func(t *testing.T) {
		ex, err := c.WaitSession(context.Background(), &protocol.WaitSession{SessionId: "live-wait"})
		if err != nil {
			t.Fatalf("WaitSession: %v", err)
		}
		if ex.GetSessionId() != "live-wait" || ex.GetExitCode() != 42 {
			t.Fatalf("got %+v, want live-wait code 42", ex)
		}
	})

	t.Run("stopped error preserves CodedError", func(t *testing.T) {
		_, err := c.WaitSession(context.Background(), &protocol.WaitSession{SessionId: "stopped-sess"})
		if err == nil {
			t.Fatal("expected error for stopped session")
		}
		var ce *protocol.CodedError
		if !errors.As(err, &ce) {
			t.Fatalf("expected *protocol.CodedError, got %T: %v", err, err)
		}
		if ce.Code != "stopped" || len(ce.Args) != 1 || ce.Args[0] != "stopped-sess" || !strings.Contains(ce.Error(), "stopped") {
			t.Fatalf("unexpected CodedError: %+v", ce)
		}
	})

	t.Run("context cancellation hangs up stream", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(80*time.Millisecond, cancel)
		_, err := c.WaitSession(ctx, &protocol.WaitSession{SessionId: "hang-forever"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		select {
		case <-hangupSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("server did not observe client hangup after context cancel")
		}
	})
}

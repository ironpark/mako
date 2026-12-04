package client

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestDialCancelOnlyContextAbortsStuckGreet(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-greet")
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

	accepted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		close(accepted)
		defer conn.Close()
		<-time.After(5 * time.Second)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-accepted
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err = Dial(ctx, path)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Dial err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Dial took too long to abort on cancel: %v", time.Since(start))
	}
}

func TestClientCloseAbortsStuckLocalSocketGreet(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-greet-close")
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

	// First connection completes Greet so Dial succeeds; second connection stalls Greet.
	stalled := make(chan struct{})
	go func() {
		for i := 0; i < 2; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if i == 0 {
				go func(c net.Conn) {
					defer c.Close()
					s := transport.NewStream(c)
					if _, err := protocol.ReadFrame(s); err != nil {
						return
					}
					_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "local"}})
					_, _ = protocol.ReadFrame(s)
				}(conn)
				continue
			}
			close(stalled)
			defer conn.Close()
			<-time.After(5 * time.Second)
		}
	}()

	c, err := Dial(context.Background(), path)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	go func() {
		<-stalled
		time.Sleep(30 * time.Millisecond)
		_ = c.Close()
	}()

	start := time.Now()
	_, err = c.Nodes(context.Background())
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Nodes err = %v, want net.ErrClosed", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Client.Close took too long to abort local Greet: %v", time.Since(start))
	}
}

func TestWatchFilesHandlesClosedMoreChannelWithoutSpinning(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-watchfiles")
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

	var watchFrames atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s := transport.NewStream(c)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Id: "local"}}); err != nil {
					return
				}
				for {
					env, err := protocol.ReadFrame(s)
					if err != nil {
						return
					}
					if env.GetWatchFiles() != nil {
						watchFrames.Add(1)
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

	more := make(chan *protocol.WatchFiles)
	close(more)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err = c.WatchFiles(ctx, &protocol.WatchFiles{}, more, func(*protocol.FilesChanged) {})
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("WatchFiles err = %v, want deadline/closed", err)
	}
	if got := watchFrames.Load(); got != 1 {
		t.Fatalf("server received %d WatchFiles frames, want exactly 1", got)
	}
}

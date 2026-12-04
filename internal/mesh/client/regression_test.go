package client

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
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

func TestWatchFilesHandlesClosedMoreChannelWithoutSpinning(t *testing.T) {
	path := silentDaemon(t)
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
}

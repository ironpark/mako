package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// A front-end still connected when the daemon stops is hung up on before Run
// returns: no request is served past it, to open a session the daemon no
// longer holds.
func TestRunEndsTheRequestsItServes(t *testing.T) {
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	d := New(cfg, nil)
	d.dir = t.TempDir()
	t.Setenv("MAKO_HOME", d.dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("daemon startup: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not become ready")
	}

	stream, _, err := transport.Dial(t.Context(), d.Socket(), &protocol.Hello{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	recv := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		recv <- err
	}()
	select {
	case err := <-recv:
		if err == nil {
			t.Fatal("Recv after Run returned a frame, want the stream closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream is still served after Run returned")
	}
}

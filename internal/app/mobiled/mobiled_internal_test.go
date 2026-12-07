package mobiled

import (
	"log/slog"
	"math"
	"net"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestPeerHelloHopsUint32OverflowRejected(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	for _, hops := range []uint32{maxHops, maxHops + 1, math.MaxUint32} {
		cConn, sConn := net.Pipe()
		cs, ss := transport.NewStream(cConn), transport.NewStream(sConn)
		done := make(chan error, 1)
		go func() {
			defer ss.Close()
			done <- d.serveStream(t.Context(), ss, true)
		}()
		if err := cs.Send(protocol.TypeHello, "h1", &protocol.Hello{Name: "evil", Hops: hops}); err != nil {
			t.Fatalf("send hello(hops=%d): %v", hops, err)
		}
		reply, err := cs.Recv()
		_ = cs.Close()
		<-done
		if err != nil {
			t.Fatalf("recv reply for hops=%d: %v", hops, err)
		}
		if reply.Type() != protocol.TypeError {
			t.Fatalf("hops=%d returned %s, want TypeError", hops, reply.Type())
		}
	}

	// Below maxHops is accepted.
	cConn, sConn := net.Pipe()
	cs, ss := transport.NewStream(cConn), transport.NewStream(sConn)
	done := make(chan error, 1)
	go func() {
		defer ss.Close()
		done <- d.serveStream(t.Context(), ss, true)
	}()
	if err := cs.Send(protocol.TypeHello, "h2", &protocol.Hello{Name: "peer", Hops: maxHops - 1}); err != nil {
		t.Fatalf("send hello(hops=%d): %v", maxHops-1, err)
	}
	reply, err := cs.Recv()
	_ = cs.Close()
	<-done
	if err != nil {
		t.Fatalf("recv welcome for hops=%d: %v", maxHops-1, err)
	}
	if reply.Type() != protocol.TypeWelcome {
		t.Fatalf("hops=%d returned %s, want TypeWelcome", maxHops-1, reply.Type())
	}
}

package daemon

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestPeerReportsGenIncrementsOnPutOnly(t *testing.T) {
	var r peerReports
	if g := r.gen(); g != 0 {
		t.Fatalf("initial gen = %d, want 0", g)
	}
	r.put("peer-a", nil, map[string]uint32{"node-a": 1})
	if g := r.gen(); g != 1 {
		t.Fatalf("gen after put = %d, want 1", g)
	}
	r.drop("peer-a")
	if g := r.gen(); g != 1 {
		t.Fatalf("gen after drop = %d, want 1", g)
	}
}

func TestRequestContextPreservesPipelinedByte(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	srv := transport.NewStream(a)
	reqCtx, stop := requestContext(context.Background(), srv, &protocol.Envelope{})

	// Client pipelines a byte while request is running.
	writeDone := make(chan error, 1)
	go func() {
		_, err := b.Write([]byte{'P'})
		writeDone <- err
	}()
	if err := <-writeDone; err != nil {
		t.Fatalf("client write: %v", err)
	}

	// Give watcher goroutine a moment to read and unread the byte.
	time.Sleep(30 * time.Millisecond)
	if reqCtx.Err() != nil {
		t.Fatalf("reqCtx cancelled on pipelined byte: %v", reqCtx.Err())
	}
	stop()

	var buf [1]byte
	n, err := srv.Read(buf[:])
	if err != nil || n != 1 || buf[0] != 'P' {
		t.Fatalf("Read after stop = (%d, %v, %q), want (1, nil, 'P')", n, err, buf[0])
	}
}

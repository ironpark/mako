package daemon

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestPeerReportsGenIncrementsOnChangedPutOnlyAndPrunesExpired(t *testing.T) {
	var r peerReports
	if g := r.gen(); g != 0 {
		t.Fatalf("initial gen = %d, want 0", g)
	}
	r.put("peer-a", meshroute.PeerReport{Sessions: []*protocol.SessionInfo{{Id: "s1"}}, Hops: map[string]uint32{"node-a": 1}})
	if g := r.gen(); g != 1 {
		t.Fatalf("gen after first put = %d, want 1", g)
	}
	// Identical heartbeat must not bump gen so expiry notifications aren't suppressed.
	r.put("peer-a", meshroute.PeerReport{Sessions: []*protocol.SessionInfo{{Id: "s1"}}, Hops: map[string]uint32{"node-a": 1}})
	if g := r.gen(); g != 1 {
		t.Fatalf("gen after unchanged heartbeat = %d, want 1", g)
	}
	// Expire peer-a and verify pruneExpired surfaces both session and route expiry.
	r.mu.Lock()
	rep := r.from["peer-a"]
	rep.At = time.Now().Add(-stateFresh - time.Second)
	r.from["peer-a"] = rep
	r.mu.Unlock()
	live := func(id string) bool { return id == "peer-a" }
	if sessions, routes := r.pruneExpired(live); sessions || routes || len(r.fresh(live)) != 1 {
		t.Fatal("expired live direct report")
	}
	sessExp, routeExp := r.pruneExpired(func(string) bool { return false })
	if !sessExp || !routeExp {
		t.Fatalf("pruneExpired() = (%v, %v), want (true, true)", sessExp, routeExp)
	}
	if sessExp2, routeExp2 := r.pruneExpired(func(string) bool { return false }); sessExp2 || routeExp2 {
		t.Fatalf("second pruneExpired() = (%v, %v), want (false, false)", sessExp2, routeExp2)
	}
	r.put("peer-b", meshroute.PeerReport{Sessions: nil, Hops: map[string]uint32{"node-b": 1}})
	if g := r.gen(); g != 2 {
		t.Fatalf("gen after new peer put = %d, want 2", g)
	}
	r.drop("peer-b")
	if g := r.gen(); g != 2 {
		t.Fatalf("gen after drop = %d, want 2", g)
	}
}

func TestPeerReportsLiveExemptionIsBounded(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		age  time.Duration
		live bool
		want bool
	}{
		{"fresh", stateFresh, false, true},
		{"stale", stateFresh + time.Second, false, false},
		{"stale but live", stateFresh + time.Second, true, true},
		{"live at bound", maxLiveReportAge, true, true},
		{"live past bound", maxLiveReportAge + time.Second, true, false},
	} {
		if got := current(meshroute.PeerReport{At: now.Add(-tc.age)}, now, tc.live); got != tc.want {
			t.Errorf("%s: current = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A sender still linked whose state stalled past the bound loses its
	// sessions and routes all the same.
	var r peerReports
	r.put("stalled", meshroute.PeerReport{Sessions: []*protocol.SessionInfo{{Id: "s1"}}, Hops: map[string]uint32{"behind": 1}})
	r.mu.Lock()
	rep := r.from["stalled"]
	rep.At = time.Now().Add(-maxLiveReportAge - time.Second)
	r.from["stalled"] = rep
	r.mu.Unlock()
	live := func(string) bool { return true }
	if len(r.fresh(live)) != 0 {
		t.Fatal("stalled live sender's report still taken for current")
	}
	if sessions, routes := r.pruneExpired(live); !sessions || !routes {
		t.Fatalf("pruneExpired() = (%v, %v), want (true, true)", sessions, routes)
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

	_ = a.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf [1]byte
	n, err := srv.Read(buf[:])
	if err != nil || n != 1 || buf[0] != 'P' {
		t.Fatalf("Read after stop = (%d, %v, %q), want (1, nil, 'P')", n, err, buf[0])
	}
}

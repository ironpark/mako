package daemon

import (
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestMergeKeepsASecondHandLastSeen(t *testing.T) {
	p := newPeerTable(knownnodes.New(slog.New(slog.DiscardHandler)))
	stale := time.Now().Add(-2 * peerTTL)
	p.merge(&protocol.Node{Id: "c", Addr: "10.0.0.3:4242", LastSeen: timestamppb.New(stale)})

	got, ok := p.get("c")
	if !ok || !got.GetLastSeen().AsTime().Equal(stale) || got.GetSource() != "mesh" {
		t.Fatalf("merge new node = %+v, %v", got, ok)
	}

	// Relaying the same stale record again must not refresh it.
	p.merge(&protocol.Node{Id: "c", LastSeen: timestamppb.New(stale)})
	p.prune(peerTTL, func(*protocol.Node) bool { return false })
	if _, ok := p.get("c"); ok {
		t.Fatal("stale gossiped node survived prune")
	}
}

func TestMergeKeepsKnownAddrAndSource(t *testing.T) {
	p := newPeerTable(knownnodes.New(slog.New(slog.DiscardHandler)))
	p.upsert(&protocol.Node{Id: "b", Addr: "10.0.0.2:4242", Source: "mdns"})
	before, _ := p.get("b")

	time.Sleep(time.Millisecond)
	later := time.Now()
	p.merge(&protocol.Node{Id: "b", Addr: "[::]:4242", Source: "self", LastSeen: timestamppb.New(later)})

	got, _ := p.get("b")
	if got.GetAddr() != "10.0.0.2:4242" || got.GetSource() != "mdns" || !got.GetLastSeen().AsTime().Equal(later) || !later.After(before.GetLastSeen().AsTime()) {
		t.Fatalf("merge known node = %+v", got)
	}
}

func TestUpsertKeepsWhatASightingLacks(t *testing.T) {
	p := newPeerTable(knownnodes.New(slog.New(slog.DiscardHandler)))
	p.upsert(&protocol.Node{Id: "b", Addr: "10.0.0.2:4243", Source: "mdns", Os: "linux"})
	p.upsert(&protocol.Node{Id: "b", Addr: "10.0.0.2:4243", Source: "mesh"})

	got, _ := p.get("b")
	if got.GetSource() != "mesh" || got.GetOs() != "linux" {
		t.Fatalf("upsert over a sighting = %+v", got)
	}
}

func TestPeerTableStripsSSHFeatures(t *testing.T) {
	p := newPeerTable(knownnodes.New(slog.New(slog.DiscardHandler)))
	feats := []string{"ssh", "ssh:daemon", "ssh:legacy-daemon=/x", "other"}

	p.upsert(&protocol.Node{Id: "a", Features: feats})
	got, ok := p.get("a")
	if !ok || !slices.Equal(got.GetFeatures(), []string{"other"}) {
		t.Fatalf("upsert features = %v (ok=%v), want [other]", got.GetFeatures(), ok)
	}

	p.merge(&protocol.Node{
		Id:       "b",
		Features: feats,
		LastSeen: timestamppb.New(time.Now()),
	})
	got, ok = p.get("b")
	if !ok || !slices.Equal(got.GetFeatures(), []string{"other"}) {
		t.Fatalf("merge features = %v (ok=%v), want [other]", got.GetFeatures(), ok)
	}
}

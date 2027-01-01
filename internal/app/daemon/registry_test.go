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

func TestMergeBackfillsMissingAgentsAndRevisionFromEarlierSighting(t *testing.T) {
	p := newPeerTable(knownnodes.New(slog.New(slog.DiscardHandler)))
	// Local mDNS / untrusted direct sighting records B with current LastSeen
	// but without agents or revision.
	p.upsert(&protocol.Node{Id: "b", Addr: "10.0.0.2:4243", Source: "mdns"})

	// Relay A gossips B with an earlier LastSeen timestamp, carrying B's
	// agents, projects, and revision.
	earlier := time.Now().Add(-5 * time.Second)
	scope := &protocol.ProjectScope{Id: "p1", Name: "repo", Paths: []string{"/work/repo"}}
	changed := p.merge(&protocol.Node{
		Id:       "b",
		Revision: protocol.Revision,
		Agents:   []*protocol.AgentInfo{{Name: "claude"}, {Name: "shell"}},
		Projects: []*protocol.ProjectScope{scope},
		LastSeen: timestamppb.New(earlier),
	})
	if !changed {
		t.Fatal("expected merge to report change when backfilling missing agents/revision")
	}

	got, ok := p.get("b")
	if !ok {
		t.Fatal("missing node b after merge")
	}
	if got.GetRevision() != protocol.Revision {
		t.Fatalf("revision = %d, want %d", got.GetRevision(), protocol.Revision)
	}
	if len(got.GetAgents()) != 2 || got.GetAgents()[0].GetName() != "claude" {
		t.Fatalf("agents = %+v, want [claude shell]", got.GetAgents())
	}
	if len(got.GetProjects()) != 1 || got.GetProjects()[0].GetId() != "p1" {
		t.Fatalf("projects = %+v, want [p1]", got.GetProjects())
	}

	// Re-merging identical metadata with a newer LastSeen must not fire churn.
	if p.merge(&protocol.Node{
		Id:       "b",
		Revision: protocol.Revision,
		Agents:   []*protocol.AgentInfo{{Name: "claude"}, {Name: "shell"}},
		Projects: []*protocol.ProjectScope{{Id: "p1", Name: "repo", Paths: []string{"/work/repo"}}},
		LastSeen: timestamppb.New(time.Now().Add(time.Second)),
	}) {
		t.Fatal("heartbeat merge with identical metadata should not report change")
	}
}

package meshroute

import (
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestComputeDirectPeers(t *testing.T) {
	got := new(Router).Routes("local", []string{"peer-a", "", "peer-b", "local"}, nil)
	want := map[string]Route{
		"peer-a": {Hops: 1, Via: ""},
		"peer-b": {Hops: 1, Via: ""},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Routes() = %v, want %v", got, want)
	}
}

func TestComputeMultiHopShortestPath(t *testing.T) {
	reports := map[string]PeerReport{
		"peer-a": {
			Hops: map[string]uint32{
				"node-c": 3,
				"node-d": 1,
			},
		},
		"peer-b": {
			Hops: map[string]uint32{
				"node-c": 1, // shorter than peer-a's 3
				"node-d": 2, // longer than peer-a's 1
				"peer-a": 1, // cannot beat direct 1-hop route to peer-a
			},
		},
	}

	got := new(Router).Routes("local", []string{"peer-a", "peer-b"}, reports)
	want := map[string]Route{
		"peer-a": {Hops: 1, Via: ""},
		"peer-b": {Hops: 1, Via: ""},
		"node-c": {Hops: 2, Via: "peer-b"},
		"node-d": {Hops: 2, Via: "peer-a"},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Routes() = %v, want %v", got, want)
	}
}

func TestComputeMaxHopsBoundary(t *testing.T) {
	reports := map[string]PeerReport{
		"peer-a": {
			Hops: map[string]uint32{
				"hop-zero":     0,              // invalid 0-hop report rejected
				"hop-7-ok":     MaxHops - 1,    // 7 + 1 = 8 (accepted)
				"hop-8-reject": MaxHops,        // 8 + 1 = 9 (rejected)
				"hop-overflow": math.MaxUint32, // uint32 overflow rejected
			},
		},
	}

	got := new(Router).Routes("local", []string{"peer-a"}, reports)
	want := map[string]Route{
		"peer-a":   {Hops: 1, Via: ""},
		"hop-7-ok": {Hops: MaxHops, Via: "peer-a"},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Routes() = %v, want %v", got, want)
	}
	if _, ok := got["hop-8-reject"]; ok {
		t.Fatalf("9-hop route should have been rejected: %v", got["hop-8-reject"])
	}
	if _, ok := got["hop-zero"]; ok {
		t.Fatalf("0-hop route should have been rejected: %v", got["hop-zero"])
	}
	if _, ok := got["hop-overflow"]; ok {
		t.Fatalf("overflow hop route should have been rejected: %v", got["hop-overflow"])
	}
}

func TestComputeRejectsSelfLoopsAndEmptyIDs(t *testing.T) {
	reports := map[string]PeerReport{
		"peer-a": {
			Hops: map[string]uint32{
				"local":  1,
				"":       1,
				"remote": 1,
			},
		},
	}

	got := new(Router).Routes("local", []string{"peer-a"}, reports)
	want := map[string]Route{
		"peer-a": {Hops: 1, Via: ""},
		"remote": {Hops: 2, Via: "peer-a"},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Routes() = %v, want %v", got, want)
	}
}

func TestComputeIgnoresUntrustedPeerReports(t *testing.T) {
	reports := map[string]PeerReport{
		"trusted": {
			Hops: map[string]uint32{
				"transitive": 1,
			},
		},
		// Not in trustedPeers directly (even though reachable via "trusted").
		"transitive": {
			Hops: map[string]uint32{
				"behind-transitive": 1,
			},
		},
		// Completely untrusted peer.
		"revoked": {
			Hops: map[string]uint32{
				"behind-revoked": 1,
			},
		},
	}

	got := new(Router).Routes("local", []string{"trusted"}, reports)
	want := map[string]Route{
		"trusted":    {Hops: 1, Via: ""},
		"transitive": {Hops: 2, Via: "trusted"},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Routes() = %v, want %v", got, want)
	}
}

func TestComputeDeterministicTieBreaking(t *testing.T) {
	trusted := []string{"peer-z", "peer-m", "peer-a", "peer-b"}
	reports := map[string]PeerReport{
		"peer-z": {Hops: map[string]uint32{"target": 2, "tie-bm": 1}},
		"peer-m": {Hops: map[string]uint32{"target": 2, "tie-bm": 1}},
		"peer-a": {Hops: map[string]uint32{"target": 2}},
		"peer-b": {Hops: map[string]uint32{"target": 2, "tie-bm": 1}},
	}

	for i := range 50 {
		got := new(Router).Routes("local", trusted, reports)
		if got["target"] != (Route{Hops: 3, Via: "peer-a"}) {
			t.Fatalf("iter %d: target route = %v, want {Hops:3 Via:peer-a}", i, got["target"])
		}
		if got["tie-bm"] != (Route{Hops: 2, Via: "peer-b"}) {
			t.Fatalf("iter %d: tie-bm route = %v, want {Hops:2 Via:peer-b}", i, got["tie-bm"])
		}
	}
}

func TestSessionsFilteringAndAntiSpoofing(t *testing.T) {
	routes := map[string]Route{
		"peer-a": {Hops: 1, Via: ""},
		"peer-b": {Hops: 1, Via: ""},
		"node-c": {Hops: 2, Via: "peer-a"},
		"node-d": {Hops: 3, Via: "peer-b"},
	}

	reports := map[string]PeerReport{
		"peer-b": {
			Sessions: []*protocol.SessionInfo{
				{Id: "b-own", NodeId: "peer-b"},      // valid: direct peer's own session
				{Id: "d-via-b", NodeId: "node-d"},    // valid: node-d is routed via peer-b
				{Id: "spoof-a", NodeId: "peer-a"},    // rejected: peer-a is direct, not via peer-b
				{Id: "spoof-c", NodeId: "node-c"},    // rejected: node-c is routed via peer-a, not peer-b
				{Id: "stale-ghost", NodeId: "ghost"}, // rejected: no route to ghost
				{Id: "empty-node", NodeId: ""},       // rejected: empty node ID
				nil,                                  // rejected safely without panic
			},
		},
		"peer-a": {
			Sessions: []*protocol.SessionInfo{
				{Id: "a-own", NodeId: "peer-a"},   // valid: direct peer's own session
				{Id: "c-via-a", NodeId: "node-c"}, // valid: node-c is routed via peer-a
				{Id: "spoof-b", NodeId: "peer-b"}, // rejected: peer-b is direct, not via peer-a
				{Id: "spoof-d", NodeId: "node-d"}, // rejected: node-d is routed via peer-b
			},
		},
		"untrusted": {
			Sessions: []*protocol.SessionInfo{
				{Id: "u-own", NodeId: "untrusted"},  // rejected: untrusted has no route
				{Id: "u-spoof-a", NodeId: "peer-a"}, // rejected: cannot spoof peer-a
			},
		},
	}

	got := Sessions(routes, reports)
	var ids []string
	for _, s := range got {
		ids = append(ids, s.GetId())
	}
	// Deterministic sorted peer order: peer-a's valid sessions, then peer-b's valid sessions.
	want := []string{"a-own", "c-via-a", "b-own", "d-via-b"}
	if !slices.Equal(ids, want) {
		t.Fatalf("Sessions() IDs = %v, want %v", ids, want)
	}
}

func TestReachFiltersSelfAndZeroHops(t *testing.T) {
	peers := []*protocol.Node{
		{Id: "node-self", Hops: 1, Via: ""},              // excluded: is self
		{Id: "loop-via-self", Hops: 2, Via: "node-self"}, // excluded: routed via self
		{Id: "unreachable", Hops: 0, Via: ""},            // excluded: zero hops
		{Id: "valid-direct", Hops: 1, Via: ""},           // kept
		{Id: "valid-via", Hops: 3, Via: "other"},         // kept
	}

	got := Reach(peers, "node-self")
	want := map[string]uint32{
		"valid-direct": 1,
		"valid-via":    3,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Reach() = %v, want %v", got, want)
	}
}

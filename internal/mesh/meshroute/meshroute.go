// Package meshroute implements pure, lock-free shortest-hop mesh routing
// and remote session filtering for the daemon mesh.
package meshroute

import (
	"maps"
	"slices"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// MaxHops is as far as a request goes: the most daemons it goes through
// to the node it is for.
const MaxHops = 8

// Route is how a daemon reaches a node: how many daemons a request goes
// through to it, and the node ID of the peer it goes to first, "" when
// it goes to the node itself.
type Route struct {
	Hops uint32
	Via  string
}

// PeerReport is the routing and session snapshot reported by a single peer.
type PeerReport struct {
	Hops     map[string]uint32
	Sessions []*protocol.SessionInfo
	// LeftOut is the nodes it reaches whose sessions it did not send, for
	// this daemon said it reaches them another way.
	LeftOut map[string]bool
}

// Report is what the state st says of its sender's routes and sessions to
// the daemon self.
func Report(st *protocol.NodeState, self string) PeerReport {
	return PeerReport{Hops: Reach(st.GetPeers(), self), Sessions: st.GetSessions(), LeftOut: LeftOut(st.GetPeers())}
}

// Reach extracts how far a peer's state says it reaches each node,
// excluding self and any route that reaches a node through self.
func Reach(peers []*protocol.Node, self string) map[string]uint32 {
	hops := map[string]uint32{}
	for _, n := range peers {
		if h := n.GetHops(); h > 0 && n.GetVia() != self && n.GetId() != self {
			hops[n.GetId()] = h
		}
	}
	return hops
}

// Compute returns how localNodeID reaches each node it can, by node ID:
// the peers in trustedPeers directly (Hops=1, Via=""), and the nodes those
// trusted peers report reaching through the fewest hops up to MaxHops.
// Equal-hop ties are broken deterministically in favor of the
// lexicographically first reporting peer ID.
func Compute(localNodeID string, trustedPeers []string, reports map[string]PeerReport) map[string]Route {
	out := map[string]Route{}
	for _, node := range trustedPeers {
		if node == "" || node == localNodeID {
			continue
		}
		out[node] = Route{Hops: 1}
	}
	for _, peer := range slices.Sorted(maps.Keys(reports)) {
		if out[peer] != (Route{Hops: 1}) {
			continue // a peer that no longer lets this daemon in
		}
		for id, h := range reports[peer].Hops {
			if h == 0 || h >= MaxHops || id == "" || id == localNodeID {
				continue
			}
			if r, ok := out[id]; !ok || h+1 < r.Hops {
				out[id] = Route{Hops: h + 1, Via: peer}
			}
		}
	}
	return out
}

// Sessions filters peer-reported sessions to those belonging to nodes that
// routes reach through the reporting peer: each peer's own sessions when
// reached directly, and relayed sessions of nodes routed via that peer.
// Peers are traversed in deterministic sorted order.
func Sessions(routes map[string]Route, reports map[string]PeerReport) []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	for _, peer := range slices.Sorted(maps.Keys(reports)) {
		for _, s := range reports[peer].Sessions {
			r := routes[s.GetNodeId()]
			if r.Hops > 0 && (r.Via == peer || r.Via == "" && s.GetNodeId() == peer) {
				out = append(out, s)
			}
		}
	}
	return out
}

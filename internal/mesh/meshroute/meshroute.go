// Package meshroute implements pure, lock-free shortest-hop mesh routing
// and remote session filtering for the daemon mesh.
package meshroute

import (
	"maps"
	"slices"
	"time"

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
	Hops map[string]uint32
	// Seqs is the number each of those goes with, and the peer's own; see
	// Router. None of a daemon that knows of no numbers.
	Seqs     map[string]uint64
	Sessions []*protocol.SessionInfo
	// LeftOut is the nodes it reaches whose sessions it did not send, for
	// this daemon said it reaches them another way.
	LeftOut map[string]bool
	At      time.Time // when it was taken in
}

// Report is what the state st says of its sender's routes and sessions to
// the daemon self.
func Report(st *protocol.NodeState, self string) PeerReport {
	r := PeerReport{Hops: Reach(st.GetPeers(), self), Sessions: st.GetSessions(), LeftOut: LeftOut(st.GetPeers())}
	if own := st.GetNode().GetRouteSeq(); own > 0 {
		r.Seqs = map[string]uint64{st.GetNode().GetId(): own}
		for _, n := range st.GetPeers() {
			if r.Hops[n.GetId()] > 0 && n.GetRouteSeq() > 0 {
				r.Seqs[n.GetId()] = n.GetRouteSeq()
			}
		}
	}
	return r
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

package meshroute

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Relay is what a daemon has to pass on to its peers: the sessions of the
// nodes it reaches. A peer keeps those of the nodes it reaches through this
// daemon and drops the rest, so it is sent no others; where all nodes are
// linked to one another that is none, and a session that changed goes from
// its own node to each peer once, not from every node to every other.
type Relay struct {
	nodes    []string // those it reaches, sorted
	sessions []*protocol.SessionInfo
	reports  map[string]PeerReport
}

// NewRelay is the relay of sessions, those of the nodes in routes, to peers
// that last said reports.
func NewRelay(routes map[string]Route, sessions []*protocol.SessionInfo, reports map[string]PeerReport) *Relay {
	return &Relay{nodes: slices.Sorted(maps.Keys(routes)), sessions: sessions, reports: reports}
}

// Part is what one peer alone is sent: its part of a Relay, and the numbers
// of routes asked of it.
type Part struct {
	Sessions []*protocol.SessionInfo
	// Key names the nodes left out: parts of one relay with the same key are
	// the same, and "" is all of it.
	Key  string
	left map[string]bool
	// asks and answers are the numbers asked of the peer and those it asked
	// for, by node ID; see Told.To.
	asks, answers map[string]uint64
}

// LeftOut reports whether node is reached and its sessions left out.
func (p Part) LeftOut(node string) bool { return p.left[node] }

// All is the whole relay, for a peer that does not know of parts.
func (r *Relay) All() Part { return Part{Sessions: r.sessions} }

// To is the part for peer, a node ID: without its own sessions, and without
// those of the nodes it says it reaches, but not through this daemon. One
// that says nothing of a node, or does not let this daemon in to hear it, is
// sent the node's.
func (r *Relay) To(peer string) Part {
	reaches := r.reports[peer].Hops
	var left []string
	for _, id := range r.nodes {
		if id == peer || reaches[id] > 0 {
			left = append(left, id)
		}
	}
	if len(left) == 0 {
		return r.All()
	}
	p := Part{Key: strings.Join(left, "\n"), left: make(map[string]bool, len(left))}
	for _, id := range left {
		p.left[id] = true
	}
	for _, s := range r.sessions {
		if !p.left[s.GetNodeId()] {
			p.Sessions = append(p.Sessions, s)
		}
	}
	return p
}

// LeftOut is the nodes whose sessions a peer says it left out of its state.
func LeftOut(peers []*protocol.Node) map[string]bool {
	var out map[string]bool
	for _, n := range peers {
		if n.GetSessionsLeftOut() {
			if out == nil {
				out = map[string]bool{}
			}
			out[n.GetId()] = true
		}
	}
	return out
}

// Held reads the sessions of the mesh as Sessions does, and keeps those of
// each node for when the way to it changes: the peer it is then reached
// through has left them out until it hears of that, a second or two later, or
// has said nothing yet, and meanwhile they are as they last were. The zero
// Held is ready to use.
type Held struct {
	mu   sync.Mutex
	last map[string]heldSessions // by node ID
}

type heldSessions struct {
	sessions []*protocol.SessionInfo
	at       time.Time // when the peer that said so did
}

// Sessions is Sessions(routes, reports) as of now, with the sessions no one
// said of the nodes whose were said no longer than keep ago.
func (h *Held) Sessions(routes map[string]Route, reports map[string]PeerReport, now time.Time, keep time.Duration) []*protocol.SessionInfo {
	out := Sessions(routes, reports)
	read := map[string][]*protocol.SessionInfo{}
	for _, s := range out {
		read[s.GetNodeId()] = append(read[s.GetNodeId()], s)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last == nil {
		h.last = map[string]heldSessions{}
	}
	maps.DeleteFunc(h.last, func(_ string, l heldSessions) bool { return now.Sub(l.at) > keep })
	for _, id := range slices.Sorted(maps.Keys(routes)) {
		by := routes[id].Via
		if by == "" {
			by = id
		}
		if said, ok := reports[by]; !ok || said.LeftOut[id] {
			out = append(out, h.last[id].sessions...)
		} else {
			h.last[id] = heldSessions{sessions: read[id], at: said.At}
		}
	}
	return out
}

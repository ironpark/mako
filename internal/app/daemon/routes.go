package daemon

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Requests reach past the nodes that let this daemon in. A node that lets
// this daemon in serves its requests, those addressed to another node
// among them: it passes them on as its own, and they are served where that
// node lets it in. So a daemon reaches every node at the end of a chain of
// nodes each letting in the one before, through the first of them, which
// could ask as much of the rest itself. Each daemon says in the state it
// sends the peers it lets in how it reaches each node it knows, in
// Node.hops and Node.via, and the sessions of those nodes; a peer that
// cannot reach a node as well itself routes its requests through it.

// maxHops is as far as a request goes: the most daemons it goes through
// to the node it is for.
const maxHops = meshroute.MaxHops

// peerReports keeps what each peer that lets this daemon in last said in
// its state: the sessions it sent, its own and those of the nodes it
// reaches, and how far it reaches each node.
type peerReports struct {
	mu     sync.Mutex
	from   map[string]peerReport // by the peer's node ID
	putGen uint64
}

type peerReport struct {
	sessions []*protocol.SessionInfo
	hops     map[string]uint32 // by node ID
	at       time.Time
}

// maxLiveReportAge bounds how long a report outlives stateFresh because its
// sender still stands linked: a sender whose state worker stalls must not
// keep its sessions and routes forever.
const maxLiveReportAge = 60 * time.Second

// current reports whether the report is still taken for what its sender
// says: fresh, or, while its sender still lets this daemon in, not older
// than maxLiveReportAge.
func (p peerReport) current(now time.Time, live bool) bool {
	age := now.Sub(p.at)
	return age <= stateFresh || (live && age <= maxLiveReportAge)
}

// put keeps what the peer said, and reports whether its sessions, or how
// far it reaches each node, changed.
func (r *peerReports) put(peer string, sessions []*protocol.SessionInfo, hops map[string]uint32) (sessionsChanged, hopsChanged bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.from == nil {
		r.from = map[string]peerReport{}
	}
	prev, ok := r.from[peer]
	r.from[peer] = peerReport{sessions: sessions, hops: hops, at: time.Now()}
	fresh := ok && time.Since(prev.at) <= stateFresh
	sessionsChanged = !fresh || !sameSessions(prev.sessions, sessions)
	hopsChanged = !fresh || !maps.Equal(prev.hops, hops)
	if sessionsChanged || hopsChanged {
		r.putGen++
	}
	return sessionsChanged, hopsChanged
}

func (r *peerReports) gen() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.putGen
}

// pruneExpired removes reports no longer current and reports whether any
// expired entry carried sessions or hop routes.
func (r *peerReports) pruneExpired(isLive func(string) bool) (sessionsExpired, routesExpired bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for peer, p := range r.from {
		if !p.current(now, isLive(peer)) {
			if len(p.sessions) > 0 {
				sessionsExpired = true
			}
			if len(p.hops) > 0 {
				routesExpired = true
			}
			delete(r.from, peer)
		}
	}
	return sessionsExpired, routesExpired
}

// drop forgets what the peer said, and reports whether it had said
// anything.
func (r *peerReports) drop(peer string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.from[peer]
	delete(r.from, peer)
	return ok
}

// fresh is what each peer said lately, by its node ID.
func (r *peerReports) fresh(isLive func(string) bool) map[string]peerReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]peerReport{}
	now := time.Now()
	for peer, p := range r.from {
		if p.current(now, isLive(peer)) {
			out[peer] = p
		}
	}
	return out
}

// A direct report remains current while its sender still lets us in.
func (d *Daemon) liveReport(nodeID string) bool {
	node, ok := d.peers.get(nodeID)
	if !ok {
		return false
	}
	p, ok := d.linkedPeer(node)
	return ok && p.TrustedBy && p.Node == nodeID
}

func (d *Daemon) freshMesh() map[string]meshroute.PeerReport {
	fresh := d.remote.fresh(d.liveReport)
	out := make(map[string]meshroute.PeerReport, len(fresh))
	for peer, p := range fresh {
		out[peer] = meshroute.PeerReport{
			Hops:     p.hops,
			Sessions: p.sessions,
		}
	}
	return d.known.Carried(out)
}

// reach is how far a peer's state says it reaches each node, but those it
// reaches through self, which would come back here.
func reach(peers []*protocol.Node, self string) map[string]uint32 {
	return meshroute.Reach(peers, self)
}

// route is how this daemon reaches a node: how many daemons a request
// goes through to it, and the node ID of the peer it goes to first, ""
// when it goes to the node itself.
type route struct {
	hops uint32
	via  string
}

// routing is how this daemon reaches each node it can, by node ID: the
// peers that let it in directly, and the nodes they reach through the
// fewest hops.
func (d *Daemon) routing() map[string]route {
	out := map[string]route{}
	if d.p2p == nil {
		return out
	}
	peers := d.p2p.Standings()
	trusted := make([]string, 0, len(peers))
	for _, p := range peers {
		if p.TrustedBy && p.Node != "" {
			trusted = append(trusted, p.Node)
		}
	}
	for id, r := range meshroute.Compute(d.config().NodeID, trusted, d.freshMesh()) {
		out[id] = route{hops: r.Hops, via: r.Via}
	}
	return out
}

// meshSessions are the sessions peers sent of the nodes routes reach
// through them: each peer's own, and those of the nodes it is the way to.
func (d *Daemon) meshSessions(routes map[string]route) []*protocol.SessionInfo {
	meshRoutes := make(map[string]meshroute.Route, len(routes))
	for id, r := range routes {
		meshRoutes[id] = meshroute.Route{Hops: r.hops, Via: r.via}
	}
	return meshroute.Sessions(meshRoutes, d.freshMesh())
}

type hopsKey struct{}

// withHops marks ctx as a request that went through hops daemons before
// this one.
func withHops(ctx context.Context, hops uint32) context.Context {
	return context.WithValue(ctx, hopsKey{}, hops)
}

// hopsOf is how many daemons the request of ctx went through before this
// one: 0 for one this daemon's own front-end made.
func hopsOf(ctx context.Context) uint32 {
	h, _ := ctx.Value(hopsKey{}).(uint32)
	return h
}

type peerKey struct{}

// withPeer marks ctx as a request of the peer id, on IVNP.
func withPeer(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, peerKey{}, id)
}

// peerOf is the peer that passed the request of ctx on, "" for one of a
// front-end on this daemon's socket.
func peerOf(ctx context.Context) string {
	p, _ := ctx.Value(peerKey{}).(string)
	return p
}

type fromPeerKey struct{}

// withFromPeer marks ctx as originating from an IVNP mesh peer stream.
func withFromPeer(ctx context.Context) context.Context {
	return context.WithValue(ctx, fromPeerKey{}, true)
}

// isFromPeer reports whether ctx came from a remote IVNP peer stream or a
// peer-originated plugin invocation.
func isFromPeer(ctx context.Context) bool {
	if v, _ := ctx.Value(fromPeerKey{}).(bool); v {
		return true
	}
	return peerOf(ctx) != "" || hopsOf(ctx) > 0 || plugin.IsPeerOrigin(ctx)
}

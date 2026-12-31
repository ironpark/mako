package meshroute

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

var meshSimNodes = []sim.NodeID{"n0", "n1", "n2", "n3"}

const (
	meshSimTickStep  = 100 * time.Millisecond
	meshSimReportTTL = 600 * time.Millisecond
	meshSimMaxDelay  = 4 * meshSimTickStep // the longest a message is on its way
)

// meshSimMsg is the state snapshot gossiped between simulated mesh daemons.
type meshSimMsg struct {
	Seq      uint64 // the sender's own number
	Peers    []*protocol.Node
	Sessions []*protocol.SessionInfo
	Wanted   []*protocol.RouteWanted
}

func cloneMeshSimMsg(m meshSimMsg) meshSimMsg {
	out := meshSimMsg{Seq: m.Seq, Wanted: m.Wanted} // Wanted is never changed
	if len(m.Peers) > 0 {
		out.Peers = make([]*protocol.Node, len(m.Peers))
		for i, p := range m.Peers {
			out.Peers[i] = proto.CloneOf(p)
		}
	}
	if len(m.Sessions) > 0 {
		out.Sessions = make([]*protocol.SessionInfo, len(m.Sessions))
		for i, s := range m.Sessions {
			out.Sessions[i] = proto.CloneOf(s)
		}
	}
	return out
}

type meshSimStoredReport struct {
	PeerReport
	receivedAt time.Time
}

type meshSimNode struct {
	id             sim.NodeID
	gossipInterval time.Duration
	cluster        *meshSimCluster

	mu sync.Mutex // Short lock only; never held across channel ops or sleeps.

	// Durable state (persisted across Crash/Restart):
	trusted       map[sim.NodeID]bool
	localSessions map[string]*protocol.SessionInfo
	nextSessSeq   int

	// Volatile state (cleared on Crash):
	reports map[sim.NodeID]meshSimStoredReport
	router  *Router

	// Incarnation lifecycle:
	ep      *sim.Endpoint[meshSimMsg]
	inbox   chan sim.Envelope[meshSimMsg]
	trigger chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

type meshSimCluster struct {
	net     *sim.Network[meshSimMsg]
	nodes   map[sim.NodeID]*meshSimNode
	nodeIDs []sim.NodeID

	obsMu                  sync.Mutex
	sawMultiHop            bool
	sawThreeHopOrTie       bool
	sawSpoofOrMisrouted    bool
	sawExplicitSpoof       bool
	sawTrustChange         bool
	sawPartition           bool
	sawCrashedConvergence  bool
	sawIsolatedConvergence bool
}

func newMeshSimCluster() *meshSimCluster {
	c := &meshSimCluster{
		nodes:   make(map[sim.NodeID]*meshSimNode, len(meshSimNodes)),
		nodeIDs: slices.Clone(meshSimNodes),
	}
	c.net = sim.New(sim.Config[meshSimMsg]{
		Nodes: c.nodeIDs,
		Clone: cloneMeshSimMsg,
		Deliver: func(env sim.Envelope[meshSimMsg]) {
			n := c.nodes[env.To]
			n.mu.Lock()
			inbox := n.inbox
			n.mu.Unlock()
			if inbox != nil {
				inbox <- env
			}
		},
		OnCrash: func(id sim.NodeID) {
			c.nodes[id].crash()
		},
		OnRestart: func(id sim.NodeID) {
			c.nodes[id].start()
		},
	})

	// Staggered intervals avoid intra-node timer ties; quiescent sealing orders cross-node sends.
	intervals := []time.Duration{
		100 * time.Millisecond,
		117 * time.Millisecond,
		134 * time.Millisecond,
		151 * time.Millisecond,
	}
	for i, id := range c.nodeIDs {
		sessID := fmt.Sprintf("%s-s0", id)
		c.nodes[id] = &meshSimNode{
			id:             id,
			gossipInterval: intervals[i],
			cluster:        c,
			trusted:        make(map[sim.NodeID]bool),
			localSessions: map[string]*protocol.SessionInfo{
				sessID: {Id: sessID, NodeId: string(id)},
			},
			nextSessSeq: 1,
			reports:     make(map[sim.NodeID]meshSimStoredReport),
			router:      new(Router),
		}
	}

	// Start with a 3-hop chain n0--n1--n2--n3 so multi-hop routing is exercised immediately.
	c.setTrustEdge("n0", "n1", true)
	c.setTrustEdge("n1", "n2", true)
	c.setTrustEdge("n2", "n3", true)
	c.obsMu.Lock()
	c.sawTrustChange = false
	c.obsMu.Unlock()

	for _, id := range c.nodeIDs {
		c.nodes[id].start()
		c.nodes[id].signalGossip()
	}
	c.net.Settle()
	return c
}

func (c *meshSimCluster) close() {
	for _, id := range c.nodeIDs {
		c.nodes[id].crash()
	}
}

func (n *meshSimNode) start() {
	n.mu.Lock()
	if n.stop != nil {
		n.mu.Unlock()
		return
	}
	ep := n.cluster.net.Endpoint(n.id)
	inbox := make(chan sim.Envelope[meshSimMsg], 128)
	trigger := make(chan struct{}, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	n.ep = ep
	n.inbox = inbox
	n.trigger = trigger
	n.stop = stop
	n.done = done
	n.reports = make(map[sim.NodeID]meshSimStoredReport)
	n.router = new(Router)
	n.mu.Unlock()

	go n.loop(ep, inbox, trigger, stop, done)
}

func (n *meshSimNode) crash() {
	n.mu.Lock()
	stop := n.stop
	done := n.done
	n.stop = nil
	n.done = nil
	n.inbox = nil
	n.trigger = nil
	n.ep = nil
	n.reports = make(map[sim.NodeID]meshSimStoredReport)
	n.router = new(Router)
	n.mu.Unlock()

	if stop != nil {
		close(stop)
		<-done
	}
}

func (n *meshSimNode) signalGossip() {
	n.mu.Lock()
	ch := n.trigger
	n.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (n *meshSimNode) loop(
	ep *sim.Endpoint[meshSimMsg],
	inbox chan sim.Envelope[meshSimMsg],
	trigger chan struct{},
	stop chan struct{},
	done chan struct{},
) {
	defer close(done)
	ticker := time.NewTicker(n.gossipInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case env := <-inbox:
			n.handleReport(env)
		case <-trigger:
			n.gossip(ep)
		case <-ticker.C:
			n.gossip(ep)
		}
	}
}

func (n *meshSimNode) handleReport(env sim.Envelope[meshSimMsg]) {
	now := time.Now()
	msg := cloneMeshSimMsg(env.Payload)
	said := Report(&protocol.NodeState{
		Node: &protocol.Node{Id: string(env.From), RouteSeq: msg.Seq}, Peers: msg.Peers, Sessions: msg.Sessions,
	}, string(n.id))
	n.mu.Lock()
	last := n.reports[env.From]
	n.reports[env.From] = meshSimStoredReport{PeerReport: said, receivedAt: now}
	asks := n.trusted[env.From] && n.router.Ask(string(env.From), msg.Wanted, now)
	n.mu.Unlock()
	// As the daemon does, what changed how it reaches others goes on at once.
	if asks || !maps.Equal(last.Hops, said.Hops) || !maps.Equal(last.Seqs, said.Seqs) {
		n.signalGossip()
	}
}

// freshReportsLocked returns all non-expired reports (including any stale reports
// from recently revoked peers, so meshroute.Compute and meshroute.Sessions are
// directly exercised on untrusted-peer filtering).
func (n *meshSimNode) freshReportsLocked(now time.Time) map[string]PeerReport {
	out := make(map[string]PeerReport, len(n.reports))
	for peer, rep := range n.reports {
		if now.Sub(rep.receivedAt) <= meshSimReportTTL {
			out[string(peer)] = PeerReport{
				Hops:     maps.Clone(rep.Hops),
				Seqs:     maps.Clone(rep.Seqs),
				Sessions: slices.Clone(rep.Sessions),
			}
		}
	}
	return out
}

// liveTrustedLocked returns directly trusted peers from which this node has a fresh report.
func (n *meshSimNode) liveTrustedLocked(now time.Time) []string {
	var trusted []string
	for _, peer := range slices.Sorted(maps.Keys(n.trusted)) {
		if !n.trusted[peer] {
			continue
		}
		if rep, ok := n.reports[peer]; ok && now.Sub(rep.receivedAt) <= meshSimReportTTL {
			trusted = append(trusted, string(peer))
		}
	}
	return trusted
}

func (n *meshSimNode) snapshotRouting(now time.Time) (trusted []string, reports map[string]PeerReport, routes map[string]Route) {
	n.mu.Lock()
	defer n.mu.Unlock()
	trusted = n.liveTrustedLocked(now)
	reports = n.freshReportsLocked(now)
	routes = n.router.Routes(string(n.id), trusted, reports)
	return trusted, reports, routes
}

func (n *meshSimNode) gossip(ep *sim.Endpoint[meshSimMsg]) {
	now := time.Now()
	n.mu.Lock()
	trustedTargets := make([]sim.NodeID, 0, len(n.trusted))
	for _, peer := range slices.Sorted(maps.Keys(n.trusted)) {
		if n.trusted[peer] {
			trustedTargets = append(trustedTargets, peer)
		}
	}
	liveTrusted := n.liveTrustedLocked(now)
	reports := n.freshReportsLocked(now)
	routes, told := n.router.Tell(string(n.id), liveTrusted, reports, now)
	peers, seq := toldPeers(routes, told)

	// Encode local sessions + relayed mesh sessions (mirrors daemon encodeState).
	localKeys := slices.Sorted(maps.Keys(n.localSessions))
	sessions := make([]*protocol.SessionInfo, 0, len(localKeys))
	for _, k := range localKeys {
		sessions = append(sessions, proto.CloneOf(n.localSessions[k]))
	}
	for _, s := range Sessions(routes, reports) {
		sessions = append(sessions, proto.CloneOf(s))
	}
	n.mu.Unlock()

	for _, target := range trustedTargets {
		wanted, _ := told.To(string(target), Part{}).Wanted()
		ep.Send(target, meshSimMsg{Seq: seq, Peers: peers, Sessions: sessions, Wanted: wanted})
	}
}

// toldPeers is what a state says of the nodes in routes, in the order of
// their IDs, and the number of its sender.
func toldPeers(routes map[string]Route, told Told) ([]*protocol.Node, uint64) {
	peers := make([]*protocol.Node, 0, len(routes))
	for _, id := range slices.Sorted(maps.Keys(routes)) {
		n := &protocol.Node{Id: id}
		told.Peer(n)
		peers = append(peers, n)
	}
	self := &protocol.Node{}
	told.Self(self)
	return peers, self.GetRouteSeq()
}

func (c *meshSimCluster) setTrustEdge(a, b sim.NodeID, trusted bool) bool {
	if a == b {
		return false
	}
	na, nb := c.nodes[a], c.nodes[b]
	na.mu.Lock()
	prevA := na.trusted[b]
	if trusted {
		na.trusted[b] = true
	} else {
		delete(na.trusted, b)
	}
	na.mu.Unlock()

	nb.mu.Lock()
	prevB := nb.trusted[a]
	if trusted {
		nb.trusted[a] = true
	} else {
		delete(nb.trusted, a)
	}
	nb.mu.Unlock()

	changed := prevA != trusted || prevB != trusted
	if changed {
		c.obsMu.Lock()
		c.sawTrustChange = true
		c.obsMu.Unlock()
	}
	return changed
}

func (c *meshSimCluster) addSession(id sim.NodeID) string {
	n := c.nodes[id]
	n.mu.Lock()
	if len(n.localSessions) >= 3 {
		n.mu.Unlock()
		return "cap"
	}
	sessID := fmt.Sprintf("%s-s%d", id, n.nextSessSeq)
	n.nextSessSeq++
	n.localSessions[sessID] = &protocol.SessionInfo{Id: sessID, NodeId: string(id)}
	n.mu.Unlock()
	n.signalGossip()
	c.net.Settle()
	return sessID
}

func (c *meshSimCluster) removeSession(id sim.NodeID) string {
	n := c.nodes[id]
	n.mu.Lock()
	keys := slices.Sorted(maps.Keys(n.localSessions))
	if len(keys) == 0 {
		n.mu.Unlock()
		return "empty"
	}
	victim := keys[0]
	delete(n.localSessions, victim)
	n.mu.Unlock()
	n.signalGossip()
	c.net.Settle()
	return victim
}

// injectSpoofReport sends a peer report from sender to receiver containing an
// extra session claiming to belong to targetNode (plus an unreachable ghost node
// and receiver's own ID) so anti-spoofing in meshroute.Sessions is actively exercised.
func (c *meshSimCluster) injectSpoofReport(sender, receiver, targetNode sim.NodeID) string {
	if sender == receiver || c.net.IsCrashed(sender) || c.net.IsCrashed(receiver) {
		return "skip"
	}
	now := time.Now()
	n := c.nodes[sender]
	n.mu.Lock()
	liveTrusted := n.liveTrustedLocked(now)
	reports := n.freshReportsLocked(now)
	routes, told := n.router.Tell(string(n.id), liveTrusted, reports, now)
	peers, seq := toldPeers(routes, told)
	var sessions []*protocol.SessionInfo
	for _, k := range slices.Sorted(maps.Keys(n.localSessions)) {
		sessions = append(sessions, proto.CloneOf(n.localSessions[k]))
	}
	for _, s := range Sessions(routes, reports) {
		sessions = append(sessions, proto.CloneOf(s))
	}
	n.mu.Unlock()

	sessions = append(sessions,
		&protocol.SessionInfo{Id: fmt.Sprintf("spoof-%s-as-%s", sender, targetNode), NodeId: string(targetNode)},
		&protocol.SessionInfo{Id: fmt.Sprintf("spoof-%s-as-self-%s", sender, receiver), NodeId: string(receiver)},
		&protocol.SessionInfo{Id: fmt.Sprintf("spoof-%s-as-ghost", sender), NodeId: "ghost-node"},
	)

	// Send while bubble is settled on the driver goroutine.
	sent := c.net.Send(sender, receiver, meshSimMsg{Seq: seq, Peers: peers, Sessions: sessions})
	c.net.Settle()
	if !sent {
		return "dropped"
	}
	return "sent"
}

func (c *meshSimCluster) checkStepInvariants() error {
	now := time.Now()
	for _, id := range c.nodeIDs {
		if c.net.IsCrashed(id) {
			continue
		}
		n := c.nodes[id]
		liveTrusted, reports, routes := n.snapshotRouting(now)

		// 1. No self-loops.
		if r, hasSelf := routes[string(id)]; hasSelf {
			return fmt.Errorf("node %s has self-loop route %+v\n%s", id, r, c.net.FormatTrace())
		}

		// 2. Direct live trusted peers MUST always have Hops == 1, Via == "".
		trustedSet := make(map[string]bool, len(liveTrusted))
		for _, peer := range liveTrusted {
			trustedSet[peer] = true
			got, ok := routes[peer]
			if !ok || got != (Route{Hops: 1, Via: ""}) {
				return fmt.Errorf("node %s direct trusted peer %s has route %+v (ok=%v), want {Hops:1 Via:\"\"}\n%s",
					id, peer, got, ok, c.net.FormatTrace())
			}
		}

		// 3. Hop bounds strictly in [1, MaxHops] and structural route consistency.
		for dst, r := range routes {
			if dst == "" || dst == string(id) {
				return fmt.Errorf("node %s invalid route destination %q: %+v\n%s", id, dst, r, c.net.FormatTrace())
			}
			if r.Hops < 1 || r.Hops > MaxHops {
				return fmt.Errorf("node %s route to %s has hops=%d outside [1,%d]\n%s",
					id, dst, r.Hops, MaxHops, c.net.FormatTrace())
			}
			if r.Hops == 1 {
				if r.Via != "" || !trustedSet[dst] {
					return fmt.Errorf("node %s 1-hop route to %s has Via=%q trusted=%v\n%s",
						id, dst, r.Via, trustedSet[dst], c.net.FormatTrace())
				}
			} else {
				if r.Via == "" || r.Via == string(id) || r.Via == dst || !trustedSet[r.Via] {
					return fmt.Errorf("node %s %d-hop route to %s has invalid Via=%q (liveTrusted=%v)\n%s",
						id, r.Hops, dst, r.Via, liveTrusted, c.net.FormatTrace())
				}
				c.obsMu.Lock()
				c.sawMultiHop = true
				if r.Hops >= 3 {
					c.sawThreeHopOrTie = true
				}
				c.obsMu.Unlock()
			}
		}

		// 4. Anti-spoofing invariant on meshroute.Sessions.
		gotSessions := Sessions(routes, reports)
		gotSet := make(map[*protocol.SessionInfo]bool, len(gotSessions))
		for _, s := range gotSessions {
			gotSet[s] = true
			nid := s.GetNodeId()
			if nid == "" || nid == string(id) {
				return fmt.Errorf("node %s Sessions() leaked invalid/self session %+v\n%s", id, s, c.net.FormatTrace())
			}
			r, ok := routes[nid]
			if !ok || r.Hops == 0 {
				return fmt.Errorf("node %s Sessions() included session %q for unrouted node %q\n%s",
					id, s.GetId(), nid, c.net.FormatTrace())
			}
		}

		// Verify exact reporter authorization for every reported session.
		for _, peer := range slices.Sorted(maps.Keys(reports)) {
			for _, s := range reports[peer].Sessions {
				r := routes[s.GetNodeId()]
				authorized := r.Hops > 0 && (r.Via == peer || (r.Via == "" && s.GetNodeId() == peer))
				included := gotSet[s]
				if authorized && !included {
					return fmt.Errorf("node %s Sessions() dropped authorized session %q (node=%s) from peer %s (route=%+v)\n%s",
						id, s.GetId(), s.GetNodeId(), peer, r, c.net.FormatTrace())
				}
				if !authorized && included {
					return fmt.Errorf("node %s Sessions() ACCEPTED spoofed/unauthorized session %q (node=%s) from peer %s (route=%+v)\n%s",
						id, s.GetId(), s.GetNodeId(), peer, r, c.net.FormatTrace())
				}
				if !authorized && !included {
					c.obsMu.Lock()
					c.sawSpoofOrMisrouted = true
					if strings.HasPrefix(s.GetId(), "spoof-") {
						c.sawExplicitSpoof = true
					}
					c.obsMu.Unlock()
				}
			}
		}
	}
	return nil
}

// stabilize advances virtual time and delivers all due gossip messages for enough
// rounds to expire crashed/isolated peers (> meshSimReportTTL), from when the last
// message they sent has come (<= meshSimMaxDelay), and for what then changed to
// cross the mesh once. That a node that went is gone at once, and is not told
// round the mesh, is for TestRouteToANodeThatWent.
func (c *meshSimCluster) stabilize() {
	// Each 160ms advance fires every live node's gossip ticker (100..151ms) at least once.
	const rounds = int((meshSimMaxDelay+meshSimReportTTL)/(160*time.Millisecond)) + 1 + 3
	c.deliverAllDue()
	for range rounds {
		c.net.Advance(160 * time.Millisecond)
		c.deliverAllDue()
	}
}

func (c *meshSimCluster) deliverAllDue() {
	for range 64 {
		delivered, more := c.net.DeliverDue(64)
		if !more || delivered == 0 {
			return
		}
	}
}

// bfsOracle computes the independent shortest-path reference routing table for src
// over the undirected trust graph induced by healthyNodes, bounded by MaxHops, with
// lexicographical tie-breaking on Via.
func (c *meshSimCluster) bfsOracle(src sim.NodeID, healthy map[sim.NodeID]bool) (map[string]Route, bool) {
	// Build symmetric adjacency map over healthy nodes.
	adj := make(map[sim.NodeID][]sim.NodeID, len(healthy))
	for _, u := range c.nodeIDs {
		if !healthy[u] {
			continue
		}
		nu := c.nodes[u]
		nu.mu.Lock()
		for _, v := range c.nodeIDs {
			if u == v || !healthy[v] || !nu.trusted[v] {
				continue
			}
			// Also check reciprocal trust on v (always symmetric via setTrustEdge).
			nv := c.nodes[v]
			nv.mu.Lock()
			ok := nv.trusted[u]
			nv.mu.Unlock()
			if ok {
				adj[u] = append(adj[u], v)
			}
		}
		nu.mu.Unlock()
		slices.Sort(adj[u])
	}

	// Standard BFS from every healthy node to get exact shortest-path distances.
	distFrom := func(start sim.NodeID) map[sim.NodeID]uint32 {
		dist := map[sim.NodeID]uint32{start: 0}
		queue := []sim.NodeID{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			d := dist[cur]
			if d >= MaxHops {
				continue
			}
			for _, nxt := range adj[cur] {
				if _, seen := dist[nxt]; !seen {
					dist[nxt] = d + 1
					queue = append(queue, nxt)
				}
			}
		}
		return dist
	}

	srcDist := distFrom(src)
	neighborDist := make(map[sim.NodeID]map[sim.NodeID]uint32, len(adj[src]))
	for _, nb := range adj[src] {
		neighborDist[nb] = distFrom(nb)
	}

	want := make(map[string]Route)
	hadTie := false
	for _, dst := range c.nodeIDs {
		if dst == src || !healthy[dst] {
			continue
		}
		d, ok := srcDist[dst]
		if !ok || d == 0 || d > MaxHops {
			continue
		}
		if d == 1 {
			want[string(dst)] = Route{Hops: 1, Via: ""}
			continue
		}
		// Pick lexicographically smallest direct neighbor with dist(nb, dst) == d - 1.
		var candidates []sim.NodeID
		for _, nb := range adj[src] {
			if nd, ok := neighborDist[nb][dst]; ok && nd == d-1 {
				candidates = append(candidates, nb)
			}
		}
		if len(candidates) > 1 {
			hadTie = true
		}
		want[string(dst)] = Route{Hops: d, Via: string(candidates[0])}
	}
	return want, hadTie
}

func (c *meshSimCluster) checkConvergence(healthy map[sim.NodeID]bool) error {
	now := time.Now()
	for _, id := range c.nodeIDs {
		if !healthy[id] {
			continue
		}
		n := c.nodes[id]
		_, reports, gotRoutes := n.snapshotRouting(now)
		wantRoutes, hadTie := c.bfsOracle(id, healthy)
		if hadTie {
			c.obsMu.Lock()
			c.sawThreeHopOrTie = true
			c.obsMu.Unlock()
		}

		if !maps.Equal(gotRoutes, wantRoutes) {
			return fmt.Errorf("node %s routes did not converge to BFS oracle:\n  got:  %v\n  want: %v\n  healthy: %v\n%s",
				id, gotRoutes, wantRoutes, healthy, c.net.FormatTrace())
		}

		// Verify no offline/isolated node appears as Via or destination.
		for dst, r := range gotRoutes {
			if !healthy[sim.NodeID(dst)] {
				return fmt.Errorf("node %s retained route to offline node %s: %+v\n%s", id, dst, r, c.net.FormatTrace())
			}
			if r.Via != "" && !healthy[sim.NodeID(r.Via)] {
				return fmt.Errorf("node %s routes %s via offline node %s\n%s", id, dst, r.Via, c.net.FormatTrace())
			}
		}

		// Verify converged Sessions() matches the exact set of local sessions of all reachable healthy peers.
		gotSessions := Sessions(gotRoutes, reports)
		gotSessIDs := make([]string, 0, len(gotSessions))
		for _, s := range gotSessions {
			gotSessIDs = append(gotSessIDs, s.GetId())
		}
		var wantSessIDs []string
		for _, peerID := range c.nodeIDs {
			if peerID == id || !healthy[peerID] {
				continue
			}
			if _, reachable := wantRoutes[string(peerID)]; !reachable {
				continue
			}
			pn := c.nodes[peerID]
			pn.mu.Lock()
			wantSessIDs = append(wantSessIDs, slices.Sorted(maps.Keys(pn.localSessions))...)
			pn.mu.Unlock()
		}
		slices.Sort(gotSessIDs)
		slices.Sort(wantSessIDs)
		if !slices.Equal(gotSessIDs, wantSessIDs) {
			return fmt.Errorf("node %s converged sessions mismatch:\n  got:  %v\n  want: %v\n%s",
				id, gotSessIDs, wantSessIDs, c.net.FormatTrace())
		}
	}
	return nil
}

func TestMeshRouteDeterministicSimHomun(t *testing.T) {
	// Undirected node pairs for AddTrust / RevokeTrust.
	type edgeArg struct {
		A, B sim.NodeID
	}
	var allEdges []edgeArg
	for i := 0; i < len(meshSimNodes); i++ {
		for j := i + 1; j < len(meshSimNodes); j++ {
			allEdges = append(allEdges, edgeArg{meshSimNodes[i], meshSimNodes[j]})
		}
	}
	edgeGen := gen.OneOf(allEdges...)
	nodeGen := gen.OneOf(meshSimNodes...)

	type spoofArg struct {
		Sender, Receiver, Target sim.NodeID
	}
	spoofGen := homun.Custom(func(s *homun.Source) spoofArg {
		return spoofArg{
			Sender:   s.Draw(nodeGen),
			Receiver: s.Draw(nodeGen),
			Target:   s.Draw(nodeGen),
		}
	})

	// 2v2 symmetric network partitions across the 4 nodes.
	partitionSplits := [][2][]sim.NodeID{
		{{"n0", "n1"}, {"n2", "n3"}},
		{{"n0", "n2"}, {"n1", "n3"}},
		{{"n0", "n3"}, {"n1", "n2"}},
	}

	faultCfg := sim.DefaultFaultConfig(meshSimNodes, meshSimTickStep)
	faultCfg.MaxCrashed = 2
	faultCfg.MaxDelayTicks = int(meshSimMaxDelay / meshSimTickStep)
	faultCfg.CrashNodeWeight = 2
	faultCfg.RestartNodeWeight = 2

	customActions := []stateful.ActionSpec[*meshSimCluster, struct{}]{
		stateful.StaticRule("mesh:TriggerGossip", 4, nodeGen,
			func(c *meshSimCluster, id sim.NodeID) string {
				if c.net.IsCrashed(id) {
					return "crashed"
				}
				c.nodes[id].signalGossip()
				c.net.Settle()
				return "ok"
			},
			func(_ *struct{}, _ sim.NodeID, _ string) error { return nil },
		),
		stateful.StaticRule("mesh:AddTrust", 4, edgeGen,
			func(c *meshSimCluster, e edgeArg) bool {
				changed := c.setTrustEdge(e.A, e.B, true)
				if !c.net.IsCrashed(e.A) {
					c.nodes[e.A].signalGossip()
				}
				if !c.net.IsCrashed(e.B) {
					c.nodes[e.B].signalGossip()
				}
				c.net.Settle()
				return changed
			},
			func(_ *struct{}, _ edgeArg, _ bool) error { return nil },
		),
		stateful.StaticRule("mesh:RevokeTrust", 3, edgeGen,
			func(c *meshSimCluster, e edgeArg) bool {
				changed := c.setTrustEdge(e.A, e.B, false)
				if !c.net.IsCrashed(e.A) {
					c.nodes[e.A].signalGossip()
				}
				if !c.net.IsCrashed(e.B) {
					c.nodes[e.B].signalGossip()
				}
				c.net.Settle()
				return changed
			},
			func(_ *struct{}, _ edgeArg, _ bool) error { return nil },
		),
		stateful.StaticRule("mesh:AddSession", 3, nodeGen,
			func(c *meshSimCluster, id sim.NodeID) string {
				if c.net.IsCrashed(id) {
					return "crashed"
				}
				return c.addSession(id)
			},
			func(_ *struct{}, _ sim.NodeID, _ string) error { return nil },
		),
		stateful.StaticRule("mesh:RemoveSession", 2, nodeGen,
			func(c *meshSimCluster, id sim.NodeID) string {
				if c.net.IsCrashed(id) {
					return "crashed"
				}
				return c.removeSession(id)
			},
			func(_ *struct{}, _ sim.NodeID, _ string) error { return nil },
		),
		stateful.StaticRule("mesh:SpoofSessionReport", 5, spoofGen,
			func(c *meshSimCluster, a spoofArg) string {
				return c.injectSpoofReport(a.Sender, a.Receiver, a.Target)
			},
			func(_ *struct{}, _ spoofArg, _ string) error { return nil },
		),
		stateful.StaticRule("mesh:Partition", 2, gen.IntRange(0, len(partitionSplits)-1),
			func(c *meshSimCluster, idx int) string {
				sp := partitionSplits[idx]
				c.net.Partition(sp[0], sp[1])
				c.obsMu.Lock()
				c.sawPartition = true
				c.obsMu.Unlock()
				return fmt.Sprintf("%s|%s", joinNodeIDs(sp[0]), joinNodeIDs(sp[1]))
			},
			func(_ *struct{}, _ int, _ string) error { return nil },
		),
	}

	actions := append(
		sim.Actions[*meshSimCluster, struct{}, meshSimMsg](
			func(c *meshSimCluster) *sim.Network[meshSimMsg] { return c.net },
			faultCfg,
		),
		customActions...,
	)

	homun.Check(t, func(t *homun.T) {
		isolateTarget := t.Draw("isolate_check_node", nodeGen)
		doIsolatePhase := t.Draw("do_isolate_phase", gen.Bool())

		cfg := stateful.Config[*meshSimCluster, struct{}]{
			MaxSteps: 45,
			NewSUT:   newMeshSimCluster,
			CloseSUT: func(c *meshSimCluster) {
				c.close()
			},
			NewModel: func() struct{} { return struct{}{} },
			CheckInvariant: func(c *meshSimCluster, _ struct{}) error {
				return c.checkStepInvariants()
			},
			AfterStep: func(t *homun.T, c *meshSimCluster, _ struct{}) {
				c.net.AttachTrace(t, "MeshRoute DST")
			},
			Final: func(t *homun.T, c *meshSimCluster, _ struct{}) {
				// Phase 1: Heal all link cuts/delays while keeping any currently crashed nodes crashed.
				// Verify healthy nodes converge to the exact BFS oracle over the healthy subgraph
				// (crashed nodes never corrupt routes among healthy peers).
				c.net.HealAll()
				c.net.ClearDelays()
				c.stabilize()

				healthy := make(map[sim.NodeID]bool, len(c.nodeIDs))
				crashedCount := 0
				for _, id := range c.nodeIDs {
					if c.net.IsCrashed(id) {
						crashedCount++
					} else {
						healthy[id] = true
					}
				}
				if err := c.checkStepInvariants(); err != nil {
					t.Fatalf("post-heal step invariant violation: %v", err)
				}
				if err := c.checkConvergence(healthy); err != nil {
					t.Fatalf("healthy-subgraph convergence failed (crashed=%d): %v", crashedCount, err)
				}
				if crashedCount > 0 {
					c.obsMu.Lock()
					c.sawCrashedConvergence = true
					c.obsMu.Unlock()
				}

				// Phase 2: Restart any crashed nodes, stabilize, and verify full 4-node convergence.
				if crashedCount > 0 {
					for _, id := range c.nodeIDs {
						if c.net.IsCrashed(id) {
							c.net.Restart(id)
						}
					}
					c.stabilize()
					allHealthy := make(map[sim.NodeID]bool, len(c.nodeIDs))
					for _, id := range c.nodeIDs {
						allHealthy[id] = true
					}
					if err := c.checkStepInvariants(); err != nil {
						t.Fatalf("post-restart step invariant violation: %v", err)
					}
					if err := c.checkConvergence(allHealthy); err != nil {
						t.Fatalf("full 4-node convergence failed after restart: %v", err)
					}
				}

				// Phase 3 (sampled): Isolate one live node while keeping it running and verify
				// the remaining 3 healthy nodes converge to the 3-node BFS oracle without corruption.
				if doIsolatePhase {
					c.net.Isolate(isolateTarget)
					c.stabilize()
					withoutIsolated := make(map[sim.NodeID]bool, len(c.nodeIDs)-1)
					for _, id := range c.nodeIDs {
						if id != isolateTarget {
							withoutIsolated[id] = true
						}
					}
					if err := c.checkStepInvariants(); err != nil {
						t.Fatalf("post-isolate step invariant violation: %v", err)
					}
					if err := c.checkConvergence(withoutIsolated); err != nil {
						t.Fatalf("isolated-node non-interference failed (isolated=%s): %v", isolateTarget, err)
					}
					c.obsMu.Lock()
					c.sawIsolatedConvergence = true
					c.obsMu.Unlock()
				}

				st := c.net.Stats()
				c.obsMu.Lock()
				sawMultiHop := c.sawMultiHop
				sawThreeHopOrTie := c.sawThreeHopOrTie
				sawSpoof := c.sawSpoofOrMisrouted
				sawExplicitSpoof := c.sawExplicitSpoof
				sawTrust := c.sawTrustChange
				sawPart := c.sawPartition
				sawCrashConv := c.sawCrashedConvergence
				sawIsoConv := c.sawIsolatedConvergence
				c.obsMu.Unlock()

				t.Cover("mesh:multihop_route", 50.0, sawMultiHop)
				t.Cover("mesh:three_hop_or_tie", 20.0, sawThreeHopOrTie)
				t.Cover("mesh:spoof_or_misrouted_rejected", 25.0, sawSpoof)
				t.Cover("mesh:explicit_spoof_rejected", 10.0, sawExplicitSpoof)
				t.Cover("mesh:trust_changed", 30.0, sawTrust)
				t.Cover("mesh:network_fault", 50.0, st.Cuts > 0 || st.Dropped > 0 || st.Duplicated > 0 || st.Crashes > 0 || sawPart)
				t.Cover("mesh:crashed_node_isolation", 15.0, sawCrashConv)
				t.Cover("mesh:isolated_node_non_interference", 25.0, sawIsoConv)
			},
			Actions: actions,
		}

		homun.SyncTest(t, stateful.Property(cfg))
	}, homun.WithChecks(60), homun.WithSwarm(), homun.WithPropID("meshroute_sim_dst"))
}

func joinNodeIDs(ids []sim.NodeID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return strings.Join(parts, ",")
}

// Package daemon implements the mako background service: it owns local agent
// sessions, tracks peer daemons, and serves front-ends on its socket and
// peers over IVNP.
package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// registry holds the daemon's local sessions.
type registry struct {
	mu         sync.RWMutex
	sessions   map[string]*session.Session
	afterClose func()
}

func newRegistry() *registry {
	return &registry{sessions: map[string]*session.Session{}}
}

func (r *registry) add(s *session.Session) {
	r.mu.Lock()
	r.sessions[s.ID()] = s
	r.mu.Unlock()
}

func (r *registry) get(id string) (*session.Session, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sessions[id]
	return s, ok
}

func (r *registry) remove(id string) {
	r.mu.Lock()
	delete(r.sessions, id)
	r.mu.Unlock()
}

func (r *registry) removeIf(id string, s *session.Session) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[id] != s {
		return false
	}
	delete(r.sessions, id)
	return true
}

func (r *registry) list() []*protocol.SessionInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*protocol.SessionInfo, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s.Info())
	}
	sortByStart(out)
	return out
}

func (r *registry) all() []*session.Session {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*session.Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s)
	}
	return out
}

// sortByStart orders sessions by when they started.
func sortByStart(sessions []*protocol.SessionInfo) {
	sort.Slice(sessions, func(i, j int) bool {
		return protocol.TimeOf(sessions[i].GetStartedAt()).Before(protocol.TimeOf(sessions[j].GetStartedAt()))
	})
}

func (r *registry) closeAll() {
	for _, s := range r.takeAll() {
		_ = s.Close()
	}
	if r.afterClose != nil {
		r.afterClose()
	}
}

func (r *registry) detachAll() {
	for _, s := range r.takeAll() {
		if s.CanDetach() {
			_ = s.Detach()
		} else {
			_ = s.Close()
		}
	}
}

func (r *registry) takeAll() []*session.Session {
	r.mu.Lock()
	sessions := make([]*session.Session, 0, len(r.sessions))
	for id, s := range r.sessions {
		sessions = append(sessions, s)
		delete(r.sessions, id)
	}
	r.mu.Unlock()
	return sessions
}

// peerTable tracks daemons discovered on the mesh. It keeps nodes of its own,
// copying what it is given and what it hands out, so no caller shares one.
type peerTable struct {
	known  *knownnodes.Book // which peer is which node
	mu     sync.RWMutex
	nodes  map[string]*protocol.Node
	pinned map[string]*protocol.Node // configured targets keyed by peer ID, even before introduction
}

func newPeerTable(known *knownnodes.Book) *peerTable {
	return &peerTable{known: known, pinned: map[string]*protocol.Node{}, nodes: map[string]*protocol.Node{}}
}

// repin keeps id as a configured link target with hints, in place of prev
// when a configured host:port now reaches another identity. Configured
// endpoints stay apart from gossip and UI-visible node IDs. The swap is made
// under one lock so dialTargets never sees both pins or neither.
func (p *peerTable) repin(prev, id string, hints []string) *protocol.Node {
	p.mu.Lock()
	defer p.mu.Unlock()
	if prev != "" && prev != id {
		delete(p.pinned, prev)
	}
	node := &protocol.Node{PeerId: id, Source: "static", Multiaddrs: slices.Clone(hints)}
	p.pinned[id] = node
	return proto.CloneOf(node)
}

func (p *peerTable) dialTargets() []*protocol.Node {
	nodes := p.list()
	p.mu.RLock()
	defer p.mu.RUnlock()
	seen := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		seen[node.GetPeerId()] = true
	}
	for id, node := range p.pinned {
		if !seen[id] {
			nodes = append(nodes, proto.CloneOf(node))
		}
	}
	return nodes
}

func (p *peerTable) dialHints(node *protocol.Node) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	hints := slices.Clone(node.GetMultiaddrs())
	for _, hint := range p.pinned[node.GetPeerId()].GetMultiaddrs() {
		if !slices.Contains(hints, hint) {
			hints = append(hints, hint)
		}
	}
	return hints
}

func localHints(groups ...[]string) []string {
	var hints []string
	for _, group := range groups {
		for _, raw := range group {
			if hint, ok := normalizePairHint(raw, false); ok && !slices.Contains(hints, hint) {
				hints = append(hints, hint)
				if len(hints) == 4 {
					return hints
				}
			}
		}
	}
	return hints
}

// upsert records a node this daemon observed directly (discovery, a probe, an
// inbound hello) and stamps it as seen now. It reports whether the node was
// new or moved.
func (p *peerTable) upsert(node *protocol.Node) bool {
	if node.GetId() == "" {
		return false
	}
	node = proto.CloneOf(node)
	// An SSH host's node is made by the daemon the host is set on, never taken from a peer.
	node.Features = slices.DeleteFunc(node.Features, sshremote.IsSSHFeature)
	node.LastSeen = timestamppb.Now()
	if !p.known.Admit(node) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, existed := p.nodes[node.GetId()]
	if existed {
		// Details the new sighting lacks are kept.
		if node.GetOs() == "" {
			node.Os, node.Arch, node.Version = prev.GetOs(), prev.GetArch(), prev.GetVersion()
		}
		if node.GetRevision() == 0 {
			node.Revision = prev.GetRevision()
		}
		if node.GetAgents() == nil {
			node.Agents = prev.GetAgents()
			if node.GetProjects() == nil {
				node.Projects = prev.GetProjects()
			}
		}
		if node.GetWorkspaceDigest() == nil {
			node.WorkspaceDigest = prev.GetWorkspaceDigest()
		}
		if node.GetPeerId() == "" {
			node.PeerId, node.Multiaddrs = prev.GetPeerId(), prev.GetMultiaddrs()
		}
		if node.GetAddr() == "" {
			node.Addr = prev.GetAddr()
		}
	}
	var old []string
	if prev.GetPeerId() == node.GetPeerId() {
		old = prev.GetMultiaddrs()
	}
	node.Multiaddrs = localHints(node.Multiaddrs, old)
	p.nodes[node.GetId()] = node
	return !existed || !slices.Equal(old, node.Multiaddrs) || prev.GetAddr() != node.GetAddr() || prev.GetName() != node.GetName()
}

// merge folds in a node learned second-hand, from a peer's state. The sender's
// LastSeen is kept rather than refreshed, so peers relaying a dead node to
// each other cannot keep it alive past peerTTL. A node already known keeps
// its address and source and only advances its LastSeen.
func (p *peerTable) merge(node *protocol.Node) bool {
	if node.GetId() == "" || node.GetLastSeen() == nil {
		return false
	}
	node = proto.CloneOf(node)
	// An SSH host's node is made by the daemon the host is set on, never taken from a peer.
	node.Features = slices.DeleteFunc(node.Features, sshremote.IsSSHFeature)
	if now := time.Now(); protocol.TimeOf(node.GetLastSeen()).After(now) {
		node.LastSeen = timestamppb.New(now) // do not trust a peer clock running ahead
	}
	if !p.known.Admit(node) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, existed := p.nodes[node.GetId()]
	if !existed {
		node.Source = "mesh"
		node.Multiaddrs = localHints(node.Multiaddrs)
		p.nodes[node.GetId()] = node
		return true
	}
	changed := false
	if prev.GetOs() == "" && node.GetOs() != "" {
		prev.Os, prev.Arch = node.GetOs(), node.GetArch()
		changed = true
	}
	if prev.GetRevision() == 0 && node.GetRevision() != 0 {
		prev.Revision = node.GetRevision()
		changed = true
	}
	if len(prev.GetAgents()) == 0 && len(node.GetAgents()) > 0 {
		prev.Agents = node.GetAgents()
		changed = true
	}
	if len(prev.GetProjects()) == 0 && len(node.GetProjects()) > 0 {
		prev.Projects = node.GetProjects()
		changed = true
	}
	if protocol.TimeOf(node.GetLastSeen()).After(protocol.TimeOf(prev.GetLastSeen())) {
		prev.LastSeen = node.GetLastSeen()
		if node.GetRevision() != 0 && prev.Revision != node.GetRevision() {
			prev.Revision = node.GetRevision()
			changed = true
		}
		if node.GetAgents() != nil {
			if !slices.EqualFunc(prev.Agents, node.GetAgents(), func(a, b *protocol.AgentInfo) bool {
				return proto.Equal(a, b)
			}) {
				changed = true
			}
			prev.Agents = node.GetAgents() // what it launches, as of that sighting
			if !slices.EqualFunc(prev.Projects, node.GetProjects(), func(a, b *protocol.ProjectScope) bool {
				return proto.Equal(a, b)
			}) {
				changed = true
			}
			prev.Projects = node.GetProjects()
		}
		if node.GetPeerId() != "" {
			if prev.PeerId != node.PeerId {
				prev.Multiaddrs = nil
			}
			prev.PeerId = node.PeerId
			prev.Multiaddrs = localHints(prev.Multiaddrs, node.Multiaddrs)
		}
	}
	return changed
}

// rebind forgets what is recorded of the node ID by another peer than peer,
// and of peer by another ID, and returns the IDs of what it forgot.
func (p *peerTable) rebind(id, peer string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var gone []string
	for old, node := range p.nodes {
		if (old == id) != (node.GetPeerId() == peer) && node.GetPeerId() != "" {
			delete(p.nodes, old)
			gone = append(gone, old)
		}
	}
	return gone
}

func (p *peerTable) get(id string) (*protocol.Node, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	node, ok := p.nodes[id]
	return proto.CloneOf(node), ok
}

func (p *peerTable) list() []*protocol.Node {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*protocol.Node, 0, len(p.nodes))
	for _, node := range p.nodes {
		out = append(out, proto.CloneOf(node))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out
}

// prune drops nodes not seen within ttl, but those linked says are still
// linked, and reports whether it did.
func (p *peerTable) prune(ttl time.Duration, linked func(*protocol.Node) bool) bool {
	cutoff := time.Now().Add(-ttl)
	p.mu.Lock()
	defer p.mu.Unlock()
	dropped := false
	for id, node := range p.nodes {
		if p.pinned[node.GetPeerId()] == nil && node.GetSource() != "self" && protocol.TimeOf(node.GetLastSeen()).Before(cutoff) && !linked(node) {
			delete(p.nodes, id)
			dropped = true
		}
	}
	return dropped
}

// dropMeshByPeerID removes transient "mesh"-sourced peer records for peerID
// (used when an unauthenticated inbound peer is evicted by the control cap so
// periodic maintain() does not dial it back outbound) and returns removed node IDs.
func (p *peerTable) dropMeshByPeerID(peerID string) []string {
	if peerID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var removed []string
	for id, node := range p.nodes {
		if node.GetPeerId() == peerID && node.GetSource() == "mesh" {
			delete(p.nodes, id)
			removed = append(removed, id)
		}
	}
	return removed
}

func newSessionID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(fmt.Sprintf("mako: no entropy for session id: %v", err))
	}
	return hex.EncodeToString(buf[:])
}

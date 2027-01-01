package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

// The mesh over IVNP. Daemons link to every peer they know of, and on
// each link introduce themselves and say whether they let the other in
// (see internal/p2p). Trust runs one way: a daemon serves the requests of
// the peers it lets in, and asks things only of the peers that let it in.
// Each daemon sends its state to its peers when it changes and every few
// seconds besides: to those it lets in, its record, its own sessions and
// the nodes it knows of; to those that let it in, whether a window of its
// is answering approvals. Listing the mesh's sessions asks no one, and a
// front-end watching its daemon hears as soon as anything changes.

// stateEvery is how often a daemon sends its state though nothing
// changed, and stateFresh how long one sent is taken for current.
const (
	stateEvery = 5 * time.Second
	stateFresh = 4 * stateEvery
)

// startP2P starts the IVNP host and serves the mako protocol on it.
func (d *Daemon) startP2P(ctx context.Context, dir string) error {
	cfg := d.config()
	host, port, err := cfg.P2P.HostPort()
	if err != nil {
		return err
	}
	if len(cfg.P2P.Relays) > 0 {
		d.log.Warn("ignoring legacy p2p.relays entries; IVNP manages overlay routing automatically", "count", len(cfg.P2P.Relays))
	}
	if rawPart := strings.TrimSpace(cfg.P2P.Participation); rawPart != "" {
		if _, ok := config.NormalizeParticipation(rawPart); !ok {
			d.log.Warn("unknown p2p.participation value; defaulting to light", "value", rawPart)
		}
	}
	legacyPeers := 0
	for _, peerAddr := range cfg.Peers {
		if p2p.IsLegacyMultiaddr(peerAddr) {
			legacyPeers++
		}
	}
	if legacyPeers > 0 {
		d.log.Warn("ignoring legacy /p2p/ peer entries; replace with .b32.i2p or host:port addresses", "count", legacyPeers)
	}
	// A mesh that cannot be read keeps the daemon off IVNP if it is
	// exclusive, rather than on the public overlays it is meant to keep it
	// off. Beside them, the daemon starts without it.
	var mesh *p2p.MeshConfig
	if !d.lanOnly {
		if mesh, err = p2p.MeshConfigFrom(cfg.P2P); err != nil {
			if cfg.P2P.Mesh.ExclusiveEffective() {
				if cfg.P2P.Mesh.DecodeError() != nil {
					return fmt.Errorf(`%w (a p2p.mesh that does not read counts as exclusive unless it says "exclusive": false)`, err)
				}
				return err
			}
			d.log.Error("the dedicated mesh cannot be read; IVNP starts without it", "err", err)
			mesh = nil
		}
	}
	var owner ssh.Signer
	if cfg.SSHKey != "" {
		if owner, err = p2p.LoadSignerWithAgentSock(fsutil.ExpandHome(cfg.SSHKey), d.hostSSHAuthSock()); err != nil {
			d.log.Warn("the SSH key cannot vouch for this node; it is let in by its own key alone", "key", cfg.SSHKey, "err", err)
		}
	}
	hostCfg := p2p.Config{
		Dir:               dir,
		Host:              host,
		Port:              port,
		ExplicitListen:    strings.TrimSpace(cfg.P2P.Listen) != "",
		Node:              cfg.NodeID,
		Name:              cfg.Name,
		Known:             d.known,
		Peers:             cfg.Peers,
		Owner:             owner,
		SSHAuthorizedKeys: fsutil.ExpandHome("~/.ssh/authorized_keys"), // a key that logs in here by SSH vouches
		OnPeer:            d.onPeer,
		OnDrop:            d.onDrop,
		OnEvict:           d.onEvict,
		OnLANChange:       d.notifyLANChange,
		OnNetworkChange:   d.onNetworkChange,
		SocketControl:     d.socketControl,
		LAN:               cfg.P2P.LANEnabled(),
		I2PFallback:       cfg.P2P.I2PFallbackEnabled(),
		RelayedOnly:       cfg.P2P.RelayedOnly,
		Participation:     cfg.P2P.EffectiveParticipation(),
		Mesh:              mesh,
		Mobile:            d.mobile,
		LANOnly:           d.lanOnly,
		UserAgent:         "mako/" + config.Version,
		NoNAT:             host != "" && net.ParseIP(host).IsLoopback(),
		Log:               d.log,
	}
	h, err := p2p.New(ctx, hostCfg)
	if err != nil && ctx.Err() == nil && mesh != nil && !mesh.Exclusive {
		// The mesh's router failing to start, as on a damaged key, need not
		// take lan and the public overlays with it.
		d.log.Error("IVNP did not start with the dedicated mesh; starting it without", "err", err)
		hostCfg.Mesh, mesh = nil, nil
		first := err
		if h, err = p2p.New(ctx, hostCfg); err != nil {
			// Failing without the mesh too, the fault was likely not the
			// mesh's: both are said.
			err = errors.Join(first, err)
		}
	}
	if err != nil {
		if c, ok := owner.(io.Closer); ok {
			_ = c.Close()
		}
		return err
	}
	d.p2p = h
	d.p2pPtr.Store(h)
	d.keyPrint, d.ownerPrint = fingerprint(h.Key()), fingerprint(h.Owner())
	h.HandleStreams(func(s *p2p.Stream) {
		defer s.Close()
		// What a peer asks is its: a session host binds a front-end to the
		// peer that passes its requests on.
		d.serveRequests(withPeer(ctx, s.RemotePeer().String()), transport.NewPeerStream(s), true, "peer stream")
	})
	h.HandleState(d.takeState)
	h.HandleAccess(d.takeAccessRequest)
	d.log.Info("IVNP listening", "peer", h.ID().String(), "addrs", h.Addrs(), "key", d.keyPrint)
	if mesh != nil {
		if hash, _, err := h.MeshRouterInfo(); err == nil {
			d.log.Info("joined the dedicated IVNP mesh", "network", cfg.P2P.Mesh.NetworkName(), "net_id", mesh.NetID,
				"router_hash", config.EncodeRouterHash(hash), "exclusive", mesh.Exclusive,
				"admission", cfg.P2P.Mesh.AdmissionPolicy(),
				"router_info", filepath.Join(dir, config.MeshRouterFile))
		}
	}
	return nil
}

// NotifyNetworkChange forwards an OS-level network transition event to the
// embedded IVNP host, refreshes mDNS discovery on recovery/topology changes,
// and resets peer relink backoff so known peers reconnect immediately.
func (d *Daemon) NotifyNetworkChange(ctx context.Context, change p2p.NetworkChange) error {
	if d == nil {
		return nil
	}
	h := d.p2pPtr.Load()
	if h == nil {
		return nil
	}
	err := h.NotifyNetworkChange(ctx, change)
	if err != nil || (ctx != nil && ctx.Err() != nil) || d.ctx.Err() != nil {
		return err
	}
	if change.Kind == p2p.NetworkChangeUp || change.Kind == p2p.NetworkChangeTopology {
		if len(change.Networks) == 0 || slices.ContainsFunc(change.Networks, func(s string) bool {
			return strings.TrimSpace(s) == "lan"
		}) {
			d.notifyLANChange()
		}
		d.onNetworkChange()
	}
	return nil
}

func (d *Daemon) onNetworkChange() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	d.log.Info("network changed", "tailscale", d.config().Discovery.Tailscale)
	d.refreshTailscale()
	d.ssh.onNetworkChange()
	d.relinkDisconnected()
}

func (d *Daemon) refreshTailscale() {
	select {
	case d.tailscaleRefresh <- struct{}{}:
	default:
	}
}

func (d *Daemon) notifyLANChange() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	d.refreshTailscale()
	select {
	case d.mdnsAdvRefresh <- struct{}{}:
	default:
	}
	select {
	case d.mdnsBrowseRefresh <- struct{}{}:
	default:
	}
}

func (d *Daemon) relinkDisconnected() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	for _, try := range d.linking {
		try.fails = 0
		try.next = time.Time{}
		if try.busy {
			try.relink = true
		}
	}
	d.wakeStaticLocked()
	d.mu.Unlock()
	for _, node := range d.peers.dialTargets() {
		d.link(node)
	}
}

// wakeStatic wakes every keepStatic sleeper to resolve its peer again.
func (d *Daemon) wakeStatic() {
	d.mu.Lock()
	d.wakeStaticLocked()
	d.mu.Unlock()
}

func (d *Daemon) wakeStaticLocked() {
	if d.staticWake != nil {
		close(d.staticWake)
		d.staticWake = make(chan struct{})
	}
}

func (d *Daemon) staticWakeCh() <-chan struct{} {
	d.mu.Lock()
	ch := d.staticWake
	d.mu.Unlock()
	return ch
}

func (d *Daemon) peerID() string {
	if d.p2p == nil {
		return ""
	}
	return d.p2p.ID().String()
}

func (d *Daemon) multiaddrs() []string {
	if d.p2p == nil {
		return nil
	}
	return d.p2p.Addrs()
}

// addr is where this daemon is on IVNP, as host and TCP port, for
// people to read; "" without a local listener.
func (d *Daemon) addr() string {
	if d.p2p == nil {
		return ""
	}
	return d.p2p.HostPort()
}

// linkedPeer is how this daemon stands with node on IVNP, if they are
// linked.
func (d *Daemon) linkedPeer(node *protocol.Node) (p2p.Peer, bool) {
	if d.p2p == nil || node.GetPeerId() == "" {
		return p2p.Peer{}, false
	}
	return d.p2p.Standing(node.GetPeerId())
}

// nodes are this daemon and its peers, each with how this daemon stands
// with it, which only this daemon can say: a node it has no link to reads
// as neither. Local callers also see node-local SSH hosts and sync conflicts.
func (d *Daemon) nodes() []*protocol.Node {
	return d.listNodes(false)
}

// nodesForPeer returns this daemon and its IVNP peers, omitting node-local
// SSH hosts ("ssh:<id>") and node-local sync conflict summaries which are
// never exposed to mesh peers or plugins.
func (d *Daemon) nodesForPeer() []*protocol.Node {
	return d.listNodes(true)
}

func (d *Daemon) listNodes(forPeer bool) []*protocol.Node {
	out := []*protocol.Node{d.selfForCaller(forPeer)}
	routes := d.routing()
	for _, node := range d.peers.list() {
		if forPeer && node.GetId() == node.GetPeerId() {
			continue // goes by no node ID, which is this daemon's own finding
		}
		p, _ := d.linkedPeer(node)
		// One that goes by no node ID is asked nothing, though it lets this
		// node in: a front-end offers to ask it, which has it chosen.
		node.Trusted, node.TrustsUs = p.Trusts, p.TrustedBy && p.Claims == ""
		node.Key, node.Owner = fingerprint(p.Key), fingerprint(p.Owner)
		r := routes[node.GetId()]
		node.Hops, node.Via, node.SessionsLeftOut, node.RouteSeq = r.Hops, r.Via, false, 0
		if r.Hops > 0 {
			// Its peers say it is there, and not each time when they saw it.
			node.LastSeen = timestamppb.Now()
		}
		d.linkState(node)
		out = append(out, node)
	}
	if !forPeer && d.ssh != nil {
		out = append(out, d.ssh.nodes()...)
	}
	return out
}

// fingerprint is key's SHA256 fingerprint, "" for none.
func fingerprint(key ssh.PublicKey) string {
	if key == nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

// notePeer records a node this daemon saw itself, links to it, and tells
// the watching front-ends of one new. It reports whether the node was new
// or moved.
func (d *Daemon) notePeer(node *protocol.Node) bool {
	if node.GetId() == "" || node.GetId() == d.config().NodeID {
		return false
	}
	moved := d.peers.upsert(node)
	if moved {
		d.changes.fire(true, false)
	}
	d.link(node)
	return moved
}

// onPeer takes in how this daemon stands with a peer, each time the two
// introduce themselves: it records the node, sends it this daemon's state
// at once, and forgets the sessions of a peer that no longer lets it in. A
// peer that claims a node ID another holds is recorded by its peer ID.
func (d *Daemon) onPeer(p p2p.Peer) {
	id := p.Record()
	if id == "" {
		return
	}
	// What is known of the node ID by another peer, or of this one by another
	// ID, is no longer so: an ID may pass from one to the other.
	dropped := false
	for _, old := range d.peers.rebind(id, p.ID.String()) {
		if d.remote.drop(old) {
			dropped = true
		}
	}
	node, ok := d.peers.get(id)
	if !ok {
		node = &protocol.Node{Id: id, Source: "mesh"}
	}
	node.Name, node.PeerId = p.Name, p.ID.String()
	// Every peer says what it runs on, let in or not.
	if p.OS != "" {
		node.Os, node.Arch = p.OS, p.Arch
	}
	node.Multiaddrs = []string{p.Addr}
	d.log.Info("peer standing", "peer", node.PeerId, "node", id, "trusts", p.Trusts, "trusted_by", p.TrustedBy)
	d.peers.upsert(node)
	if p.Trusts {
		d.access.dropPeer(p.ID)
	} else {
		d.access.refile(p)
	}
	if !p.TrustedBy && d.remote.drop(id) {
		dropped = true
	}
	d.changes.fire(true, dropped)
	routes, told := d.tellRoutes()
	// A peer just linked is sent the workspace whole: it is likely to hold
	// another.
	d.enqueueState(d.ctx, p, d.encodeState(d.state(), told, true), told.To(p.Node, d.partFor(d.relay(routes, d.meshSessions(routes)), p)))
	d.pokeStatus() // the others are told of it
}

// A failed link to a peer is tried again after relinkFirst, then after
// twice as long each time it fails again, up to relinkAfter; linkTimeout
// is how long one is tried.
const (
	relinkFirst = 2 * time.Second
	relinkAfter = 30 * time.Second
	linkTimeout = 15 * time.Second
)

// linkTry is how the link to a peer not linked is being made.
type linkTry struct {
	busy   bool      // a try is under way
	relink bool      // a network transition asked for a fresh retry once busy ends
	fails  int       // how many tries failed in a row
	next   time.Time // when the next may begin
	err    string    // why the last failed
}

// relinkWait is how long a link that failed fails times in a row waits.
func relinkWait(fails int) time.Duration {
	return min(relinkFirst<<min(max(fails-1, 0), 5), relinkAfter)
}

// link connects to node over IVNP, if it has an identity there and is
// not linked already. One attempt at a time goes to a peer, and one that
// failed waits, longer each time.
func (d *Daemon) link(node *protocol.Node) {
	id := node.GetPeerId()
	h := d.p2pPtr.Load()
	if d.ctx.Err() != nil || h == nil || id == "" {
		return
	}
	if h.Connected(id) {
		d.mu.Lock()
		if try := d.linking[id]; try != nil && !try.busy {
			delete(d.linking, id) // linked from the other side
		}
		d.mu.Unlock()
		return
	}
	d.mu.Lock()
	try := d.linking[id]
	if try == nil {
		try = &linkTry{}
		d.linking[id] = try
	}
	if try.busy || time.Now().Before(try.next) {
		d.mu.Unlock()
		return
	}
	try.busy = true
	d.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, linkTimeout)
		defer cancel()
		err := h.Ensure(ctx, id, d.peers.dialHints(node))
		d.mu.Lock()
		try.busy = false
		retryNow := false
		fails := 0
		if err == nil {
			// A relink asked for meanwhile is moot once linked.
			try.relink = false
			if d.linking[id] == try {
				delete(d.linking, id)
			}
		} else if try.relink {
			try.relink = false
			try.fails = 0
			try.err = err.Error()
			try.next = time.Time{}
			// A try retired meanwhile (its peer re-keyed) is not made again.
			retryNow = d.linking[id] == try
		} else {
			try.fails++
			try.err = err.Error()
			try.next = time.Now().Add(relinkWait(try.fails))
			fails = try.fails
		}
		d.mu.Unlock()
		if fails > 0 {
			level := slog.LevelDebug
			if fails == 1 || fails == 3 || fails%10 == 0 {
				level = slog.LevelWarn
			}
			d.log.Log(ctx, level, "IVNP link failed", "peer", id, "node", node.GetName(), "err", err, "fails", fails)
		}
		d.changes.fire(true, false)
		if retryNow {
			// Discovery or a static re-resolution may have replaced the
			// hints while Ensure was in flight.
			if latest := d.dialTarget(id); latest != nil {
				node = latest
			}
			d.link(node)
		}
	}()
}

// dialTarget is the node, discovered or configured, to link to for the peer
// id as the table has it now; nil when none is.
func (d *Daemon) dialTarget(id string) *protocol.Node {
	for _, node := range d.peers.dialTargets() {
		if node.GetPeerId() == id {
			return node
		}
	}
	return nil
}

// onDrop links again at once to a peer whose link dropped, as a laptop
// waking or a network changing drops them, and forgets what it said. A
// retired link's drop can arrive after its replacement came up, so the link
// is checked again right before each piece of the peer's state goes.
func (d *Daemon) onDrop(id string) {
	h := d.p2pPtr.Load()
	gone := func() bool { return h == nil || !h.Connected(id) }
	if !gone() {
		return
	}
	d.log.Info("peer disconnected", "peer", id)
	for _, node := range d.peers.list() {
		if node.GetPeerId() == id && gone() && d.remote.drop(node.GetId()) {
			d.changes.fire(true, true)
		}
	}
	if gone() {
		d.stateSenders.drop(id)
	}
	d.pokeStatus() // its peers are told at once that it reaches the node no more
	if d.ctx.Err() != nil {
		return
	}
	d.relink(id)
}

// onEvict releases state worker and transient mesh peer records when an
// unauthenticated inbound peer is evicted by the control cap, without
// auto-relinking it outbound.
func (d *Daemon) onEvict(id string) {
	d.stateSenders.drop(id)
	d.mu.Lock()
	delete(d.linking, id)
	d.mu.Unlock()
	removed := d.peers.dropMeshByPeerID(id)
	droppedRemote := false
	for _, nodeID := range removed {
		if d.remote.drop(nodeID) {
			droppedRemote = true
		}
		d.access.drop(nodeID)
	}
	if len(removed) > 0 || droppedRemote {
		d.changes.fire(true, droppedRemote)
	}
}

// relink forgets the wait of the link to the peer id and tries it now.
func (d *Daemon) relink(id string) {
	d.mu.Lock()
	if try := d.linking[id]; try != nil {
		if try.busy {
			try.relink = true
		} else {
			delete(d.linking, id)
		}
	}
	d.mu.Unlock()
	d.changes.fire(true, false)
	if node := d.dialTarget(id); node != nil {
		d.link(node)
	}
}

// linkState sets on node how this daemon's link to it stands.
func (d *Daemon) linkState(node *protocol.Node) {
	id := node.GetPeerId()
	if d.p2p == nil || id == "" {
		return
	}
	if d.p2p.Connected(id) {
		node.Link = protocol.LinkUp
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	node.Link = protocol.LinkDown
	if try := d.linking[id]; try != nil {
		// Only a first try, or one asked for again (fails reset), is the
		// link being made. A retry after failures leaves it down and
		// retrying, so a node that is off does not flip between linking
		// and down with each try, nor take Reconnect away while it waits.
		if try.busy && try.fails == 0 {
			node.Link = protocol.LinkLinking
		}
		node.LinkError = try.err
		if !try.next.IsZero() {
			node.RelinkAt = protocol.Time(try.next)
		}
	}
}

// state is this daemon's state as it stands, the node without its time.
// Node-local SSH host sessions are omitted so peers never see or address them.
func (d *Daemon) state() *protocol.NodeState {
	node := d.selfForCaller(true)
	node.LastSeen = nil
	sessions := d.listSessionsForCaller(true)
	d.shareScopes(sessions)
	st := &protocol.NodeState{Node: node, Sessions: sessions, WatchingApprovals: d.approvals.watchedHere(), WatchingSecrets: d.approvals.watchedSecretsHere()}
	if d.syncsWorkspace() {
		st.Workspace = d.workspace.shared()
		st.PluginSyncDigest = d.pluginSyncDigest()
	}
	if d.syncsPlugins() {
		st.PluginConfigSyncDigest = d.pluginConfigSyncDigest()
	}
	if d.syncsAgents() {
		st.AgentSyncDigest = d.agentSyncDigest()
	}
	return st
}

// watchState sends this daemon's state to its peers, and tells watching
// front-ends when its own sessions change. Without IVNP it does the
// latter alone, and nothing while no one watches.
func (d *Daemon) watchState(ctx context.Context) {
	defer d.stateSenders.closeAndWait()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	settle := time.NewTimer(0)
	<-settle.C
	var last *protocol.NodeState
	var lastRoutes, lastTold map[string]meshroute.Route
	var lastRelayed []*protocol.SessionInfo
	var lastRemGen uint64
	var sent time.Time
	// sentDigest is the digest of the workspace last sent whole. A peer
	// is sent the workspace whole when it changes, and its digest alone
	// otherwise; one that holds another asks for it.
	var sentDigest []byte
	var sentParts map[string]meshroute.Part // by peer ID
	for {
		_ = d.followed()
		if d.syncsAgents() {
			d.captureLocalAgentConfig()
		}
		if d.syncsPlugins() {
			d.captureLocalPluginConfig()
		}
		if d.p2p != nil || d.changes.watched() {
			st := d.state()
			// A route that changed goes on at once, as do the sessions of the
			// nodes reached, so they travel a chain a hop a tick.
			expiredSessions, expiredRoutes := d.remote.pruneExpired(d.liveReport)
			remGen := d.remote.gen()
			routes, told := d.tellRoutes()
			relayed := d.meshSessions(routes)
			d.followRemoteChildren(relayed)
			routesChanged := !maps.Equal(routes, lastRoutes)
			relayedChanged := !sameSessions(relayed, lastRelayed)
			remoteChangedLocally := remGen == lastRemGen
			toldChanged := !maps.Equal(told.Routes, lastTold)
			lastRoutes, lastTold, lastRelayed, lastRemGen = routes, told.Routes, relayed, remGen
			nodesChanged := last != nil && !proto.Equal(st.GetNode(), last.GetNode())
			sessionsChanged := last != nil && !sameSessions(st.GetSessions(), last.GetSessions())
			if last == nil {
				if d.changes.watched() {
					d.changes.fire(true, true)
				}
			} else {
				fireNodes := nodesChanged || expiredRoutes || (routesChanged && remoteChangedLocally)
				fireSessions := sessionsChanged || expiredSessions || (relayedChanged && remoteChangedLocally)
				if fireNodes || fireSessions {
					d.changes.fire(fireNodes, fireSessions)
				}
			}
			changed := last == nil || nodesChanged || sessionsChanged || toldChanged || st.GetWatchingApprovals() != last.GetWatchingApprovals() ||
				st.GetWatchingSecrets() != last.GetWatchingSecrets() ||
				!bytes.Equal(st.GetWorkspace().GetDigest(), last.GetWorkspace().GetDigest()) ||
				!bytes.Equal(st.GetPluginSyncDigest(), last.GetPluginSyncDigest()) ||
				!bytes.Equal(st.GetPluginConfigSyncDigest(), last.GetPluginConfigSyncDigest()) ||
				!bytes.Equal(st.GetAgentSyncDigest(), last.GetAgentSyncDigest())
			if d.p2p != nil {
				all := changed || time.Since(sent) >= stateEvery
				digest := st.GetWorkspace().GetDigest()
				sentParts = d.sendState(ctx, st, routes, told, relayed, all, !bytes.Equal(digest, sentDigest), sentParts)
				if all {
					sentDigest, sent = digest, time.Now()
				}
			}
			last = st
		} else {
			last = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			continue
		case <-d.statusPoke:
		}
		// A status that changed goes out without waiting for the tick,
		// once those changing with it have: a turn's end and its approval
		// cleared go together.
		settle.Reset(statusSettle)
		select {
		case <-ctx.Done():
			return
		case <-settle.C:
		}
	}
}

// statusSettle is how long watchState lets a session's status settle once
// it changed before it sends it, which bounds how often it does.
const statusSettle = 100 * time.Millisecond

// pokeStatus tells watchState a session's status changed. It never blocks:
// sessions call it locked.
func (d *Daemon) pokeStatus() {
	select {
	case d.statusPoke <- struct{}{}:
	default:
	}
}

// encodeState is st stamped now, as sent to a peer this daemon lets in,
// with its sessions and the nodes it knows of, and the workspace for one
// that lets it in too, whole or, unless wholeWorkspace, its digest alone;
// and as sent to one that only lets it in, without.
// A peer this daemon lets in may route through it, so it has routes, how
// this daemon reaches each node, and what it needs of those nodes' sessions
// is added for each.
func (d *Daemon) encodeState(st *protocol.NodeState, told meshroute.Told, wholeWorkspace bool) *meshstate.Round {
	node := proto.CloneOf(st.GetNode())
	node.LastSeen = timestamppb.Now()
	told.Self(node)
	peers := d.known.Tell(d.peers.list())
	for _, n := range peers {
		told.Peer(n)
	}
	full := &protocol.NodeState{Node: node, Sessions: st.GetSessions(), Peers: peers, WatchingApprovals: st.GetWatchingApprovals(), WatchingSecrets: st.GetWatchingSecrets()}
	shared := &protocol.NodeState{
		Node: node, Sessions: st.GetSessions(), Peers: peers, WatchingApprovals: st.GetWatchingApprovals(), WatchingSecrets: st.GetWatchingSecrets(),
		Workspace: st.GetWorkspace(), PluginSyncDigest: st.GetPluginSyncDigest(), PluginConfigSyncDigest: st.GetPluginConfigSyncDigest(), AgentSyncDigest: st.GetAgentSyncDigest(),
	}
	if ws := shared.GetWorkspace(); ws != nil && !wholeWorkspace {
		shared.Workspace = &protocol.Workspace{Digest: ws.GetDigest()}
	}
	self := d.publicSelf()
	self.LastSeen = node.LastSeen
	public := &protocol.NodeState{Node: self, WatchingApprovals: st.GetWatchingApprovals(), WatchingSecrets: st.GetWatchingSecrets()}
	return d.stateEncoder.Round(shared, full, public)
}

type peerStateItem struct {
	peer p2p.Peer
	st   *meshstate.State
}

type peerStateWorker struct {
	peer p2p.Peer // as it stood when a state for it was last queued; under stateSenders.mu

	mu      sync.Mutex
	pending *peerStateItem
	notify  chan struct{}
	cancel  context.CancelFunc
}

type stateSenders struct {
	mu      sync.Mutex
	closed  bool
	workers map[string]*peerStateWorker
	wg      sync.WaitGroup
	sendFn  func(context.Context, p2p.Peer, *meshstate.State)
}

// statePayload is what of round the peer p is sent, nil for nothing.
func statePayload(p p2p.Peer, round *meshstate.Round, part meshroute.Part) *meshstate.State {
	switch {
	case p.Trusts && p.TrustedBy:
		return round.State(meshstate.Shared, part)
	case p.Trusts:
		return round.State(meshstate.Full, part)
	case p.TrustedBy:
		return round.State(meshstate.Public, part)
	default:
		return nil
	}
}

// demoted reports whether a peer that stood as was lost some of its standing
// since: what it was to be sent then may be more than it may have now.
func demoted(was, now p2p.Peer) bool {
	return was.Trusts && !now.Trusts || was.TrustedBy && !now.TrustedBy
}

// enqueue has st sent to p next, in place of what waits. What is on its way
// goes on, unless p was demoted: hosts introduce themselves several times as
// they link, and a send started over each time would leave the peer waiting on
// the streams given up.
func (s *stateSenders) enqueue(ctx context.Context, p p2p.Peer, st *meshstate.State, defaultSend func(context.Context, p2p.Peer, *meshstate.State)) {
	id := p.ID.String()
	if st == nil {
		s.drop(id)
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if s.workers == nil {
		s.workers = map[string]*peerStateWorker{}
	}
	sendFn := s.sendFn
	if sendFn == nil {
		sendFn = defaultSend
	}
	w := s.workers[id]
	if w != nil && demoted(w.peer, p) {
		w.cancel()
		w = nil
	}
	if w == nil {
		wctx, cancel := context.WithCancel(ctx)
		w = &peerStateWorker{
			notify: make(chan struct{}, 1),
			cancel: cancel,
		}
		s.workers[id] = w
		s.wg.Add(1)
		go s.runWorker(wctx, w, sendFn)
	}
	w.peer = p
	w.mu.Lock()
	w.pending = &peerStateItem{peer: p, st: st}
	w.mu.Unlock()
	s.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (s *stateSenders) runWorker(ctx context.Context, w *peerStateWorker, sendFn func(context.Context, p2p.Peer, *meshstate.State)) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.notify:
		}
		for {
			if ctx.Err() != nil {
				return
			}
			w.mu.Lock()
			item := w.pending
			w.pending = nil
			w.mu.Unlock()
			if item == nil {
				break
			}
			sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			sendFn(sendCtx, item.peer, item.st)
			cancel()
		}
	}
}

func (s *stateSenders) drop(id string) {
	s.mu.Lock()
	w := s.workers[id]
	if w != nil {
		delete(s.workers, id)
	}
	s.mu.Unlock()
	if w != nil {
		w.cancel()
	}
}

// prune cancels and removes workers whose peer IDs are no longer in keep.
func (s *stateSenders) prune(keep map[string]bool) {
	s.mu.Lock()
	var stale []*peerStateWorker
	for id, w := range s.workers {
		if !keep[id] {
			delete(s.workers, id)
			stale = append(stale, w)
		}
	}
	s.mu.Unlock()
	for _, w := range stale {
		w.cancel()
	}
}

func (s *stateSenders) closeAndWait() {
	s.mu.Lock()
	s.closed = true
	workers := make([]*peerStateWorker, 0, len(s.workers))
	for _, w := range s.workers {
		workers = append(workers, w)
	}
	clear(s.workers)
	s.mu.Unlock()
	for _, w := range workers {
		w.cancel()
	}
	s.wg.Wait()
}

func (d *Daemon) enqueueState(ctx context.Context, p p2p.Peer, round *meshstate.Round, part meshroute.Part) {
	d.stateSenders.enqueue(ctx, p, statePayload(p, round, part), d.sendStatePayload)
}

// sendState sends its state to every peer or, unless all, to those whose part
// is not the one in sent, which has each peer's last by its ID: what is
// relayed changed, or a number of a route is waited for. It returns sent as it then is.
func (d *Daemon) sendState(ctx context.Context, st *protocol.NodeState, routes map[string]meshroute.Route, told meshroute.Told, relayed []*protocol.SessionInfo, all, wholeWorkspace bool, sent map[string]meshroute.Part) map[string]meshroute.Part {
	relay := d.relay(routes, relayed)
	next := map[string]meshroute.Part{}
	var round *meshstate.Round
	for _, p := range d.p2p.Peers() {
		var part meshroute.Part
		if p.Trusts {
			part = d.partFor(relay, p)
		}
		part = told.To(p.Node, part)
		id := p.ID.String()
		last, ok := sent[id]
		next[id] = part
		if !all && ok && last.Key == part.Key && !part.Asks(last) && sameSessions(last.Sessions, part.Sessions) {
			next[id] = last
			continue
		}
		if round == nil {
			round = d.encodeState(st, told, wholeWorkspace)
		}
		d.enqueueState(ctx, p, round, part)
	}
	return next
}

// sendStatePayload sends p the preselected state payload after re-verifying
// that the peer's live trust state has not been demoted since enqueue.
func (d *Daemon) sendStatePayload(ctx context.Context, p p2p.Peer, st *meshstate.State) {
	if d.p2p == nil {
		return
	}
	cur, ok := d.p2p.Peer(p.ID.String())
	if !ok || demoted(p, cur) {
		return
	}
	if err := d.p2p.SendStateFor(ctx, p.ID, p.Trusts, st); err != nil && ctx.Err() == nil {
		d.log.Debug("state send failed", "node", p.Name, "err", err)
	}
}

// sameSessions reports whether a and b differ in nothing but last output
// and the spinner of an agent at work, which turns in its title every
// second: the next regular state carries them. Taken as a change, one
// working agent had every watching window read the sessions anew, and
// every peer sent this daemon's state, each second.
func sameSessions(a, b []*protocol.SessionInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if proto.Equal(a[i], b[i]) {
			continue
		}
		x, y := proto.CloneOf(a[i]), proto.CloneOf(b[i])
		x.LastOutput, y.LastOutput = nil, nil
		x.Title, y.Title = protocol.BareTitle(x.GetTitle()), protocol.BareTitle(y.GetTitle())
		if !proto.Equal(x, y) {
			return false
		}
	}
	return true
}

// takeState takes in a state a peer sent: its record, as it says of
// itself; from a peer that lets this daemon in, its sessions and the
// nodes it knows of; and from one this daemon lets in, whether a window
// of its answers approvals.
func (d *Daemon) takeState(from p2p.Peer, data []byte) {
	st := &protocol.NodeState{}
	if proto.Unmarshal(data, st) != nil {
		return
	}
	node := st.GetNode()
	nodeID := d.config().NodeID
	if node.GetId() == "" || node.GetId() == nodeID || node.GetId() != from.Node || node.GetPeerId() != from.ID.String() {
		return
	}
	node.Source = "mesh"
	if meshstate.IsPublic(st) {
		// It no longer lets this daemon in, and word of that is on its way:
		// what it said while it did holds until then.
		from.TrustedBy = false
	}
	var digest []byte
	if prev, ok := d.peers.get(node.GetId()); ok {
		digest = prev.GetWorkspaceDigest()
	}
	d.notePeer(node)
	// A node that reads this peer's workspace without merging it, as a
	// phone does, learns from the nodes changing that it may read it again.
	if from.TrustedBy && len(node.GetWorkspaceDigest()) > 0 && !bytes.Equal(digest, node.GetWorkspaceDigest()) {
		d.changes.fire(true, false)
	}
	// A workspace is merged from a peer trusted both ways: one person's
	// nodes, whose windows show each other's sessions; and only while this
	// node shares its own.
	if from.TrustedBy && from.Trusts {
		if d.syncsWorkspace() {
			d.takeWorkspace(node.GetId(), st.GetWorkspace())
			d.takePluginSyncDigest(node.GetId(), st.GetPluginSyncDigest())
		}
		if d.syncsPlugins() {
			d.takePluginConfigSyncDigest(node.GetId(), st.GetPluginConfigSyncDigest())
		}
		if d.syncsAgents() {
			d.takeAgentSyncDigest(node.GetId(), st.GetAgentSyncDigest())
		}
	}
	if from.TrustedBy {
		for _, other := range st.GetPeers() {
			if other.GetId() == nodeID || other.GetPeerId() == "" || other.GetPeerId() == d.peerID() {
				continue
			}
			// A node not believed to be the one it is told as may be so all
			// the same, made anew: linked, it says so itself.
			d.link(other)
		}
		mergedNodes := false
		for _, other := range d.known.Hear(from.ID.String(), node.GetRevision(), st.GetPeers()) {
			if d.peers.merge(other) {
				mergedNodes = true
			}
		}
		// Its sessions, its own and those of the nodes it reaches, which
		// are read as this daemon routes.
		sessionsChanged, routesChanged := d.remote.put(node.GetId(), meshroute.Report(st, nodeID))
		if !d.known.Holds(from.ID.String(), node.GetId()) {
			sessionsChanged = d.remote.drop(node.GetId()) // the ID passed to another meanwhile
		}
		nodesChanged := routesChanged || mergedNodes
		if sessionsChanged || nodesChanged {
			d.changes.fire(nodesChanged, sessionsChanged)
		}
		if routesChanged {
			d.pokeStatus() // goes on at once
		}
	}
	if from.Trusts && d.router.Ask(node.GetId(), st.GetRoutesWanted(), time.Now()) {
		d.pokeStatus()
	}
	if from.Trusts && st.GetWatchingApprovals() {
		d.approvals.watch(false)
		if st.GetWatchingSecrets() {
			d.approvals.watchSecrets(false)
		}
	}
}

// notifier tells the front-ends watching their daemon what changed.
type notifier struct {
	mu       sync.Mutex
	watchers map[chan *protocol.Changed]bool // true for external client Watch streams
}

// fire tells every watcher that the nodes or the sessions changed.
func (n *notifier) fire(nodes, sessions bool) {
	n.send(&protocol.Changed{Nodes: nodes, Sessions: sessions})
}

// fireAccess tells every watcher that a request came, or the keys let in
// changed.
func (n *notifier) fireAccess() { n.send(&protocol.Changed{Access: true}) }

// fireWorkspace tells every watcher that the workspace the daemon holds
// changed.
func (n *notifier) fireWorkspace() { n.send(&protocol.Changed{Workspace: true}) }

// firePlugins tells every watcher that a plugin came, went, or changed
// how it stands.
func (n *notifier) firePlugins() { n.send(&protocol.Changed{Plugins: true}) }

// fireAgentBlocks tells every watcher that an agent's block came, went or
// moved.
func (n *notifier) fireAgentBlocks() { n.send(&protocol.Changed{AgentBlocks: true}) }

// fireDevices tells every watcher that a device lent or borrowed here
// changed.
func (n *notifier) fireDevices() { n.send(&protocol.Changed{Devices: true}) }

// fireConfig tells every watcher that synced agent config, MCP servers,
// skills, or templates changed on this node.
func (n *notifier) fireConfig() { n.send(&protocol.Changed{Nodes: true, Config: true}) }

// send gives every watcher c, merged into what it has not taken yet.
func (n *notifier) send(c *protocol.Changed) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for ch := range n.watchers {
		next := proto.CloneOf(c)
		select {
		case pending := <-ch:
			next.Nodes = next.Nodes || pending.GetNodes()
			next.Sessions = next.Sessions || pending.GetSessions()
			next.Access = next.Access || pending.GetAccess()
			next.Workspace = next.Workspace || pending.GetWorkspace()
			next.Devices = next.Devices || pending.GetDevices()
			next.Plugins = next.Plugins || pending.GetPlugins()
			next.AgentBlocks = next.AgentBlocks || pending.GetAgentBlocks()
			next.Config = next.Config || pending.GetConfig()
		default:
		}
		ch <- next
	}
}

// watched reports whether any subscriber (front-end or internal) is watching.
func (n *notifier) watched() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.watchers) > 0
}

// clientWatcherCount returns the number of active external client Watch feeds.
func (n *notifier) clientWatcherCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, isClient := range n.watchers {
		if isClient {
			count++
		}
	}
	return count
}

// watch is an internal feed of changes until stop.
func (n *notifier) watch() (feed <-chan *protocol.Changed, stop func()) {
	return n.watchWith(false)
}

func (n *notifier) watchWith(isClient bool) (feed <-chan *protocol.Changed, stop func()) {
	ch := make(chan *protocol.Changed, 1)
	n.mu.Lock()
	if n.watchers == nil {
		n.watchers = map[chan *protocol.Changed]bool{}
	}
	n.watchers[ch] = isClient
	n.mu.Unlock()
	return ch, func() {
		n.mu.Lock()
		delete(n.watchers, ch)
		n.mu.Unlock()
	}
}

// handleWatch sends a front-end a Changed whenever the mesh's nodes or
// sessions change, until it hangs up, and counts it as watching for
// approvals meanwhile if it asks.
func (d *Daemon) handleWatch(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) (err error) {
	req, _ := protocol.Body[*protocol.Watch](env) // older front-ends send nothing
	if req.GetApprovals() && !fromPeer {
		defer d.approvals.hold()()
		if req.GetSecrets() && !isExternalFrontEnd(ctx) {
			defer d.approvals.holdSecrets()()
		}
	}
	if req.GetLayouts() && !fromPeer {
		defer d.layouts.hold()()
	}
	feed, stop := d.changes.watchWith(!isExternalFrontEnd(ctx))
	defer stop()
	d.pokeStatus()
	// The first says the daemon watches, and that everything is new to
	// the front-end.
	if err := stream.Send(protocol.TypeChanged, env.GetId(), &protocol.Changed{
		Nodes: true, Sessions: true, Access: true,
		Workspace: true, Devices: true, Plugins: true, AgentBlocks: true,
	}); err != nil {
		return err
	}
	h := watchStreamHangup(stream, nil)
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()
	for {
		select {
		case c := <-feed:
			if err := stream.Send(protocol.TypeChanged, env.GetId(), c); err != nil {
				return err
			}
		case err := <-h.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// meshRecordStale reports whether the mesh-router.json in dir belongs to no
// mesh the configuration has the daemon on: it is off IVNP, on it without
// a mesh, or on another mesh than the record's. A daemon that fails to
// start on its own mesh keeps the record for when it is back.
func meshRecordStale(p config.P2P, dir string) bool {
	if p.Disabled || !p.Mesh.Enabled() {
		return true
	}
	id, ok := p.Mesh.NetIDThatReads()
	if !ok || !config.ValidMeshNetID(id) {
		return false // a net_id that does not read, or no mesh's: kept until it does
	}
	rec, err := config.ReadMeshRouterRecord(dir)
	return err == nil && rec.NetID != id
}

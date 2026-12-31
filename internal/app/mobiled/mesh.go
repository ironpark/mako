package mobiled

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	stateEvery       = 5 * time.Second
	stateFresh       = 4 * stateEvery
	stateSendTimeout = 15 * time.Second
	statusSettle     = 100 * time.Millisecond
	relinkFirst      = 2 * time.Second
	relinkAfter      = 30 * time.Second
	linkTimeout      = 15 * time.Second
	approvalGrace    = 15 * time.Second
	maxHops          = meshroute.MaxHops
	maxNodeHints     = 4
)

func (d *Daemon) startP2P(ctx context.Context, dir string) error {
	cfg := d.config()
	host, port, err := cfg.P2P.HostPort()
	if err != nil {
		return err
	}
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
		if owner, err = p2p.LoadSigner(fsutil.ExpandHome(cfg.SSHKey)); err != nil {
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
		SSHAuthorizedKeys: fsutil.ExpandHome("~/.ssh/authorized_keys"),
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
		d.log.Error("IVNP did not start with the dedicated mesh; starting it without", "err", err)
		hostCfg.Mesh, mesh = nil, nil
		first := err
		if h, err = p2p.New(ctx, hostCfg); err != nil {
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
		if err := d.serveStream(ctx, transport.NewPeerStream(s), true); err != nil && !isClosed(err) {
			d.log.Debug("peer stream ended", "err", err)
		}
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

type hostTestHooks struct {
	nonLANNetworks  func() []string
	notifyNetChange func(context.Context, p2p.NetworkChange) error
	revalidateLinks func()
	ensure          func(context.Context, string, []string) error
	connected       func(string) bool
	standings       func() []p2p.Peer
	resolveStatic   func(context.Context, string) (p2p.ProbeResult, []string, error)
}

func (d *Daemon) hostNonLANNetworks(h *p2p.Host) []string {
	if d.testHooks != nil && d.testHooks.nonLANNetworks != nil {
		return d.testHooks.nonLANNetworks()
	}
	return h.NonLANNetworkNames()
}

func (d *Daemon) hostNotifyNetChange(h *p2p.Host, ctx context.Context, change p2p.NetworkChange) error {
	if d.testHooks != nil && d.testHooks.notifyNetChange != nil {
		return d.testHooks.notifyNetChange(ctx, change)
	}
	return h.NotifyNetworkChange(ctx, change)
}

func (d *Daemon) hostRevalidateLinks(h *p2p.Host) {
	if d.testHooks != nil && d.testHooks.revalidateLinks != nil {
		d.testHooks.revalidateLinks()
		return
	}
	h.RevalidateLinks()
}

func (d *Daemon) hostEnsure(h *p2p.Host, ctx context.Context, id string, hints []string) error {
	if d.testHooks != nil && d.testHooks.ensure != nil {
		return d.testHooks.ensure(ctx, id, hints)
	}
	return h.Ensure(ctx, id, hints)
}

func (d *Daemon) hostConnected(h *p2p.Host, id string) bool {
	if d.testHooks != nil && d.testHooks.connected != nil {
		return d.testHooks.connected(id)
	}
	return h.Connected(id)
}

func (d *Daemon) hostStandings(h *p2p.Host) []p2p.Peer {
	if d.testHooks != nil && d.testHooks.standings != nil {
		return d.testHooks.standings()
	}
	return h.Standings()
}

func networkChangeKindName(kind p2p.NetworkChangeKind) string {
	switch kind {
	case p2p.NetworkChangeTopology:
		return "topology"
	case p2p.NetworkChangeDown:
		return "down"
	case p2p.NetworkChangeUp:
		return "up"
	default:
		return fmt.Sprintf("unknown(%d)", kind)
	}
}

// NotifyNetworkChange forwards an OS-level network transition event to the
// embedded IVNP host, refreshes mDNS/Tailscale discovery on recovery/topology
// changes, and relinks disconnected peers (canceling busy dials only on hard
// resets).
func (d *Daemon) NotifyNetworkChange(ctx context.Context, change p2p.NetworkChange) error {
	if d == nil {
		return nil
	}
	h := d.p2pPtr.Load()
	if h == nil {
		return nil
	}
	// Resolve Android's WAN scope here, after debounce, so it includes any
	// private mesh without treating a LAN-only host as a global reset.
	if len(change.Networks) == 1 && change.Networks[0] == "@wan" {
		change.Networks = d.hostNonLANNetworks(h)
		if len(change.Networks) == 0 {
			return nil
		}
	}
	err := d.hostNotifyNetChange(h, ctx, change)
	if err != nil {
		d.log.Warn("network change failed",
			"kind", networkChangeKindName(change.Kind),
			"networks", change.Networks,
			"reset", change.ResetConnections,
			"err", err,
		)
		return err
	}
	d.log.Info("network change applied",
		"kind", networkChangeKindName(change.Kind),
		"networks", change.Networks,
		"reset", change.ResetConnections,
	)
	if (ctx != nil && ctx.Err() != nil) || d.ctx.Err() != nil {
		return nil
	}
	if change.Kind == p2p.NetworkChangeUp || change.Kind == p2p.NetworkChangeTopology {
		if len(change.Networks) == 0 || slices.ContainsFunc(change.Networks, func(s string) bool {
			return strings.TrimSpace(s) == "lan"
		}) {
			d.notifyLANChange()
		} else {
			d.wakeTailscale()
		}
		d.relinkDisconnected(change.ResetConnections)
	}
	return nil
}

func (d *Daemon) onNetworkChange() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	d.wakeTailscale()
	d.relinkDisconnected(false)
}

func (d *Daemon) notifyLANChange() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	select {
	case d.mdnsAdvRefresh <- struct{}{}:
	default:
	}
	select {
	case d.mdnsBrowseRefresh <- struct{}{}:
	default:
	}
	d.wakeTailscale()
}

func (d *Daemon) wakeTailscale() {
	if d == nil || d.ctx.Err() != nil || !d.config().Discovery.Tailscale {
		return
	}
	select {
	case d.tailscaleRefresh <- struct{}{}:
	default:
	}
}

func (d *Daemon) relinkDisconnected(cancelBusy bool) {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	var cancels []context.CancelFunc
	d.mu.Lock()
	for _, try := range d.linking {
		try.fails = 0
		try.next = time.Time{}
		if try.busy {
			try.relink = true
			if cancelBusy && try.cancel != nil {
				cancels = append(cancels, try.cancel)
			}
		}
	}
	if d.staticWake != nil {
		close(d.staticWake)
		d.staticWake = make(chan struct{})
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	for _, node := range d.linkableNodes() {
		d.link(node)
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
	if d.p2p == nil || d.config().P2P.RelayedOnly {
		return nil
	}
	return d.p2p.Addrs()
}

func (d *Daemon) addr() string {
	if d.p2p == nil || d.config().P2P.RelayedOnly {
		return ""
	}
	return d.p2p.HostPort()
}

func (d *Daemon) linkedPeer(node *protocol.Node) (p2p.Peer, bool) {
	if d.p2p == nil || node.GetPeerId() == "" {
		return p2p.Peer{}, false
	}
	return d.p2p.Standing(node.GetPeerId())
}

func (d *Daemon) nodes() []*protocol.Node {
	out := []*protocol.Node{d.Self()}
	routes := d.routing()
	for _, node := range d.peers.list() {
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
	return out
}

func fingerprint(key ssh.PublicKey) string {
	if key == nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}

func (d *Daemon) notePeer(node *protocol.Node) bool {
	if node.GetId() == "" || node.GetId() == d.config().NodeID {
		return false
	}
	moved := d.peers.upsert(node)
	if moved {
		d.changes.fire(true, false)
	}
	d.link(d.dialable(node))
	return moved
}

// dialable is node with the sanitized hints the table keeps, or its own made
// so when the table has another peer as the node: linked, the peer says
// itself which node it is.
func (d *Daemon) dialable(node *protocol.Node) *protocol.Node {
	if stored, ok := d.peers.get(node.GetId()); ok && (node.GetPeerId() == "" || node.GetPeerId() == stored.GetPeerId()) {
		return stored
	}
	node = proto.CloneOf(node)
	node.Multiaddrs = refreshNodeHints(nil, node.GetMultiaddrs()...)
	return node
}

// verifiedHintAddr accepts only literal host:port endpoints whose IP is a
// permitted local LAN/Tailscale IP (rejecting network labels, .b32.i2p IDs,
// hostnames, port 0, link-local, loopback, and public IPs).
func verifiedHintAddr(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasSuffix(strings.ToLower(raw), ".b32.i2p") {
		return "", false
	}
	ep, err := netip.ParseAddrPort(raw)
	if err != nil || ep.Port() == 0 {
		return "", false
	}
	ip := ep.Addr()
	if ip.Zone() != "" {
		return "", false
	}
	ip = ip.Unmap()
	if !p2p.IsPermittedLocalIP(ip.AsSlice()) {
		return "", false
	}
	return netip.AddrPortFrom(ip, ep.Port()).String(), true
}

// refreshNodeHints builds a deduplicated, newest-first list of verified local
// host:port hints capped at maxNodeHints while stripping invalid entries.
func refreshNodeHints(existing []string, candidates ...string) []string {
	out := make([]string, 0, min(len(existing)+len(candidates), maxNodeHints))
	seen := make(map[string]struct{}, maxNodeHints)
	add := func(raw string) {
		if len(out) >= maxNodeHints {
			return
		}
		addr, ok := verifiedHintAddr(raw)
		if !ok {
			return
		}
		if _, dup := seen[addr]; dup {
			return
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	for _, raw := range candidates {
		add(raw)
	}
	for _, raw := range existing {
		add(raw)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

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
	d.log.Info("peer link updated",
		"node", p.Name,
		"peer", p.ID.String(),
		"addr", p.Addr,
		"trusts", p.Trusts,
		"trusted_by", p.TrustedBy,
	)
	node, ok := d.peers.get(id)
	if !ok {
		node = &protocol.Node{Id: id, Source: "mesh"}
	}
	node.Name, node.PeerId = p.Name, p.ID.String()
	if p.OS != "" {
		node.Os, node.Arch = p.OS, p.Arch
	}
	node.Multiaddrs = []string{p.Addr}
	d.peers.upsert(node)
	if p.Trusts {
		d.access.dropPeer(p.ID)
	} else {
		d.access.refile(p)
	}
	if !p.Trusts || !p.TrustedBy {
		d.stateSenders.drop(p.ID.String())
	}
	if !p.TrustedBy && d.remote.drop(id) {
		dropped = true
	}
	d.changes.fire(true, dropped)
	routes, told := d.tellRoutes()
	d.enqueueState(d.ctx, p, d.encodeState(d.state(), told, true), told.To(p.Node, d.partFor(d.relay(routes, d.meshSessions(routes)), p)))
	d.pokeStatus() // the others are told of it
}

type linkTry struct {
	hints  []string
	busy   bool
	relink bool
	cancel context.CancelFunc
	fails  int
	next   time.Time
	err    string
}

// A newly discovered LAN endpoint can recover a failed or stalled dial.
// Reordered or repeated DNS answers must not defeat the retry backoff.
func (try *linkTry) updateHints(node *protocol.Node) {
	if node.GetSource() != "mdns" || (!try.busy && try.next.IsZero()) {
		return
	}
	for _, addr := range node.GetMultiaddrs() {
		if slices.Contains(try.hints, addr) {
			continue
		}
		endpoint, err := netip.ParseAddrPort(addr)
		if err != nil || endpoint.Port() == 0 || !p2p.IsPermittedLocalIP(endpoint.Addr().AsSlice()) {
			continue
		}
		try.fails = 0
		try.next = time.Time{}
		if try.busy {
			try.relink = true
			try.cancel()
		}
		return
	}
}

func relinkWait(fails int) time.Duration {
	return min(relinkFirst<<min(max(fails-1, 0), 5), relinkAfter)
}

func (d *Daemon) link(node *protocol.Node) {
	id := node.GetPeerId()
	h := d.p2pPtr.Load()
	if d.ctx.Err() != nil || h == nil || id == "" {
		return
	}
	if d.hostConnected(h, id) {
		d.mu.Lock()
		if try := d.linking[id]; try != nil && !try.busy {
			delete(d.linking, id)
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
	try.updateHints(node)
	if try.busy || time.Now().Before(try.next) {
		d.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, linkTimeout)
	try.busy = true
	try.hints = node.GetMultiaddrs()
	try.cancel = cancel
	d.mu.Unlock()
	go func() {
		defer cancel()
		err := d.hostEnsure(h, ctx, id, node.GetMultiaddrs())
		d.mu.Lock()
		try.busy = false
		try.cancel = nil
		retryNow := false
		fails := 0
		if err == nil {
			if d.linking[id] == try {
				delete(d.linking, id)
			}
		} else if try.relink {
			try.relink = false
			try.fails = 0
			try.err = err.Error()
			try.next = time.Time{}
			// A try retired meanwhile (its peer re-keyed or was removed)
			// is not made again.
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
			if fails == 1 || fails == 3 || fails == 10 {
				level = slog.LevelWarn
			}
			d.log.Log(d.ctx, level, "IVNP link failed", "node", node.GetName(), "peer", id, "fails", fails, "err", err)
		}
		d.changes.fire(true, false)
		if retryNow {
			// Discovery or a static re-resolution may have replaced the
			// hints while Ensure was in flight.
			if latest := d.linkableNodeForPeer(id); latest != nil {
				node = latest
			}
			d.link(node)
		}
	}()
}

// onDrop forgets what a peer whose link dropped said and links again at
// once. A retired link's drop can arrive after its replacement came up, so
// the link is checked again right before each piece of the peer's state goes.
func (d *Daemon) onDrop(id string) {
	h := d.p2pPtr.Load()
	gone := func() bool { return h == nil || !d.hostConnected(h, id) }
	if !gone() {
		d.log.Info("peer drop ignored; replacement link active", "peer", id)
		return
	}
	d.log.Info("peer link dropped", "peer", id)
	droppedReport := false
	for _, node := range d.peers.list() {
		if node.GetPeerId() == id && gone() && d.remote.drop(node.GetId()) {
			droppedReport = true
		}
	}
	if gone() {
		d.stateSenders.drop(id)
	}
	if droppedReport {
		d.changes.fire(true, true)
	}
	d.pokeStatus() // its peers are told at once that it reaches the node no more
	if d.ctx.Err() != nil {
		return
	}
	d.relink(id)
	d.scheduleDiscoveryRescan()
}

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

func (d *Daemon) relink(id string) {
	d.mu.Lock()
	if try := d.linking[id]; try != nil {
		try.fails = 0
		try.next = time.Time{}
		if try.busy {
			try.relink = true
		} else {
			delete(d.linking, id)
		}
	}
	d.mu.Unlock()
	for _, node := range d.linkableNodes() {
		if node.GetPeerId() == id {
			d.link(node)
			d.changes.fire(true, false)
			return
		}
	}
	d.changes.fire(true, false)
}

func (d *Daemon) linkState(node *protocol.Node) {
	id := node.GetPeerId()
	h := d.p2pPtr.Load()
	if h == nil || id == "" {
		return
	}
	if d.hostConnected(h, id) {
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

func (d *Daemon) state() *protocol.NodeState {
	node := d.Self()
	node.LastSeen = nil
	st := &protocol.NodeState{
		Node:              node,
		WatchingApprovals: d.approvals.watchedHere(),
		WatchingSecrets:   d.approvals.watchedSecretsHere(),
	}
	if d.syncsWorkspace() {
		st.Workspace = d.workspace.shared()
	}
	return st
}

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
	var sentDigest []byte
	var sentParts map[string]meshroute.Part // by peer ID
	for {
		if d.p2p != nil || d.changes.watched() {
			st := d.state()
			expiredSessions, expiredRoutes := d.remote.pruneExpired(d.liveDirectNodes())
			remGen := d.remote.gen()
			routes, told := d.tellRoutes()
			relayed := d.meshSessions(routes)
			routesChanged := !maps.Equal(routes, lastRoutes)
			relayedChanged := !sameSessions(relayed, lastRelayed)
			remoteChangedLocally := remGen == lastRemGen
			toldChanged := !maps.Equal(told.Routes, lastTold)
			lastRoutes, lastTold, lastRelayed, lastRemGen = routes, told.Routes, relayed, remGen
			nodesChanged := last != nil && !proto.Equal(st.GetNode(), last.GetNode())
			if last != nil {
				fireNodes := nodesChanged || expiredRoutes || (routesChanged && remoteChangedLocally)
				fireSessions := expiredSessions || (relayedChanged && remoteChangedLocally)
				if fireNodes || fireSessions {
					d.changes.fire(fireNodes, fireSessions)
				}
			}
			changed := last == nil || nodesChanged || toldChanged ||
				st.GetWatchingApprovals() != last.GetWatchingApprovals() ||
				st.GetWatchingSecrets() != last.GetWatchingSecrets() ||
				!bytes.Equal(st.GetWorkspace().GetDigest(), last.GetWorkspace().GetDigest())
			if d.p2p != nil {
				all := changed || time.Since(sent) >= stateEvery
				digest := st.GetWorkspace().GetDigest()
				sentParts = d.sendState(ctx, st, routes, told, relayed, all, !bytes.Equal(digest, sentDigest), sentParts)
				if all {
					sentDigest, sent = digest, time.Now()
				}
			}
			last = st
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			continue
		case <-d.statusPoke:
		}
		settle.Reset(statusSettle)
		select {
		case <-ctx.Done():
			return
		case <-settle.C:
		}
	}
}

func (d *Daemon) pokeStatus() {
	select {
	case d.statusPoke <- struct{}{}:
	default:
	}
}

func (d *Daemon) encodeState(st *protocol.NodeState, told meshroute.Told, wholeWorkspace bool) *meshstate.Round {
	node := proto.CloneOf(st.GetNode())
	node.LastSeen = timestamppb.Now()
	told.Self(node)
	peers := d.known.Tell(d.peers.list())
	for _, n := range peers {
		told.Peer(n)
	}
	full := &protocol.NodeState{Node: node, Peers: peers, WatchingApprovals: st.GetWatchingApprovals(), WatchingSecrets: st.GetWatchingSecrets()}
	shared := &protocol.NodeState{Node: node, Peers: peers, WatchingApprovals: st.GetWatchingApprovals(), WatchingSecrets: st.GetWatchingSecrets(), Workspace: st.GetWorkspace()}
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

func (s *stateSenders) enqueue(ctx context.Context, p p2p.Peer, st *meshstate.State, sendFn func(context.Context, p2p.Peer, *meshstate.State)) {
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
	w := s.workers[id]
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
			sendCtx, cancel := context.WithTimeout(ctx, stateSendTimeout)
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

func (d *Daemon) sendStatePayload(ctx context.Context, p p2p.Peer, st *meshstate.State) {
	if d.p2p == nil {
		return
	}
	cur, ok := d.p2p.Peer(p.ID.String())
	if !ok || (p.Trusts && !cur.Trusts) || (p.TrustedBy && !cur.TrustedBy) {
		return
	}
	if err := d.p2p.SendStateFor(ctx, p.ID, p.Trusts, st); err != nil && ctx.Err() == nil {
		d.log.Debug("state send failed", "node", p.Name, "err", err)
	}
}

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
	if len(node.GetMultiaddrs()) == 0 {
		// A state without addresses says nothing new of where the peer is:
		// the link it came on is all, and the table keeps what it knew.
		node.Multiaddrs = []string{from.Addr}
	}
	d.notePeer(node)
	if from.TrustedBy && len(node.GetWorkspaceDigest()) > 0 && !bytes.Equal(digest, node.GetWorkspaceDigest()) {
		d.changes.fire(true, false)
	}
	if from.TrustedBy && from.Trusts && d.syncsWorkspace() {
		d.takeWorkspace(node.GetId(), st.GetWorkspace())
	}
	if from.TrustedBy {
		for _, other := range d.known.Hear(from.ID.String(), node.GetRevision(), st.GetPeers()) {
			d.peers.merge(other)
		}
		for _, other := range st.GetPeers() {
			if other.GetId() == nodeID || other.GetPeerId() == "" || other.GetPeerId() == d.peerID() {
				continue
			}
			d.link(d.dialable(other))
		}
		sessionsChanged, routesChanged := d.remote.put(node.GetId(), meshroute.Report(st, nodeID))
		if !d.known.Holds(from.ID.String(), node.GetId()) {
			sessionsChanged = d.remote.drop(node.GetId()) // the ID passed to another meanwhile
		}
		if sessionsChanged || routesChanged {
			d.changes.fire(routesChanged, sessionsChanged)
		}
		if routesChanged {
			d.pokeStatus() // goes on at once
		}
	}
	if from.Trusts && d.router.Ask(node.GetId(), st.GetRoutesWanted(), time.Now()) {
		d.pokeStatus()
	}
}

type peerReports struct {
	mu     sync.Mutex
	from   map[string]meshroute.PeerReport
	putGen uint64
}

// maxLiveReportAge bounds how long a report outlives stateFresh because its
// sender still stands linked: a sender whose state worker stalls must not
// keep its sessions and routes forever.
const maxLiveReportAge = 60 * time.Second

// current reports whether the report p is still taken for what its sender
// says: fresh, or, while its sender still lets this node in, not older than
// maxLiveReportAge.
func current(p meshroute.PeerReport, now time.Time, live bool) bool {
	age := now.Sub(p.At)
	return age <= stateFresh || (live && age <= maxLiveReportAge)
}

func (r *peerReports) put(peer string, said meshroute.PeerReport) (sessionsChanged, hopsChanged bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.from == nil {
		r.from = map[string]meshroute.PeerReport{}
	}
	prev, ok := r.from[peer]
	said.At = time.Now()
	r.from[peer] = said
	fresh := ok && time.Since(prev.At) <= stateFresh
	sessionsChanged = !fresh || !sameSessions(prev.Sessions, said.Sessions)
	hopsChanged = !fresh || !maps.Equal(prev.Hops, said.Hops) || !maps.Equal(prev.Seqs, said.Seqs)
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

func (r *peerReports) pruneExpired(live map[string]bool) (sessionsExpired, routesExpired bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for peer, p := range r.from {
		if !current(p, now, live[peer]) {
			if len(p.Sessions) > 0 {
				sessionsExpired = true
			}
			if len(p.Hops) > 0 {
				routesExpired = true
			}
			delete(r.from, peer)
		}
	}
	return sessionsExpired, routesExpired
}

func (r *peerReports) drop(peer string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.from[peer]
	delete(r.from, peer)
	return ok
}

func (r *peerReports) freshMesh(live map[string]bool) map[string]meshroute.PeerReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]meshroute.PeerReport, len(r.from))
	now := time.Now()
	for peer, p := range r.from {
		if current(p, now, live[peer]) {
			out[peer] = p
		}
	}
	return out
}

func (d *Daemon) liveDirectNodes() map[string]bool {
	h := d.p2pPtr.Load()
	if h == nil {
		h = d.p2p
	}
	if h == nil {
		return nil
	}
	var live map[string]bool
	for _, p := range d.hostStandings(h) {
		if p.TrustedBy && p.Node != "" {
			if live == nil {
				live = make(map[string]bool)
			}
			live[p.Node] = true
		}
	}
	return live
}

func (d *Daemon) routing() map[string]meshroute.Route {
	trusted, reports := d.routesSaid()
	return d.router.Routes(d.config().NodeID, trusted, reports)
}

// tellRoutes is routing, and what this daemon is to tell its peers of it.
func (d *Daemon) tellRoutes() (map[string]meshroute.Route, meshroute.Told) {
	trusted, reports := d.routesSaid()
	return d.router.Tell(d.config().NodeID, trusted, reports, time.Now())
}

// routesSaid is the peers that let this daemon in, by node ID, and what they
// say of how they reach others.
func (d *Daemon) routesSaid() (trusted []string, reports map[string]meshroute.PeerReport) {
	live := d.liveDirectNodes()
	return slices.Collect(maps.Keys(live)), d.known.Carried(d.remote.freshMesh(live))
}

func (d *Daemon) meshSessions(routes map[string]meshroute.Route) []*protocol.SessionInfo {
	return d.held.Sessions(routes, d.known.Carried(d.remote.freshMesh(d.liveDirectNodes())), time.Now(), stateFresh)
}

// relay is what this daemon has to pass on: relayed, the sessions of the
// nodes routes reach. What each peer needs of it goes by what it says it
// reaches, whether or not it may carry requests there.
func (d *Daemon) relay(routes map[string]meshroute.Route, relayed []*protocol.SessionInfo) *meshroute.Relay {
	return meshroute.NewRelay(routes, relayed, d.remote.freshMesh(d.liveDirectNodes()))
}

// partFor is what of relay the peer p is sent.
func (d *Daemon) partFor(relay *meshroute.Relay, p p2p.Peer) meshroute.Part {
	if node, ok := d.peers.get(p.Node); !ok || node.GetRevision() < protocol.RevisionSessionsLeftOut {
		return relay.All()
	}
	return relay.To(p.Node)
}

type peerTable struct {
	known *knownnodes.Book // which peer is which node
	mu    sync.RWMutex
	nodes map[string]*protocol.Node
}

func newPeerTable(known *knownnodes.Book) *peerTable {
	return &peerTable{known: known, nodes: map[string]*protocol.Node{}}
}

// upsert records a node this node observed directly (discovery, an inbound
// link, a peer's own state) and stamps it as seen now. Its hints are folded
// newest-first into those already known for the same peer ID, keeping only
// verified local endpoints. It reports whether the node was new or moved.
func (p *peerTable) upsert(node *protocol.Node) bool {
	if node.GetId() == "" {
		return false
	}
	node = proto.CloneOf(node)
	node.LastSeen = timestamppb.Now()
	if !p.known.Admit(node) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, existed := p.nodes[node.GetId()]
	if existed {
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
	// Hints of the peer as it was before it re-keyed lead to someone else.
	var old []string
	if prev.GetPeerId() == node.GetPeerId() {
		old = prev.GetMultiaddrs()
	}
	node.Multiaddrs = refreshNodeHints(old, node.GetMultiaddrs()...)
	p.nodes[node.GetId()] = node
	return !existed || prev.GetAddr() != node.GetAddr() || prev.GetName() != node.GetName()
}

// merge folds in a node learned second-hand, from a peer's state, keeping
// the sender's LastSeen so relayed records cannot outlive peerTTL. Its hints
// are sanitized like upsert's, and dropped when the peer ID changed.
func (p *peerTable) merge(node *protocol.Node) {
	if node.GetId() == "" || node.GetLastSeen() == nil {
		return
	}
	node = proto.CloneOf(node)
	if now := time.Now(); protocol.TimeOf(node.GetLastSeen()).After(now) {
		node.LastSeen = timestamppb.New(now)
	}
	if !p.known.Admit(node) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, existed := p.nodes[node.GetId()]
	if !existed {
		node.Source = "mesh"
		node.Multiaddrs = refreshNodeHints(nil, node.GetMultiaddrs()...)
		p.nodes[node.GetId()] = node
		return
	}
	if prev.GetOs() == "" && node.GetOs() != "" {
		prev.Os, prev.Arch = node.GetOs(), node.GetArch()
	}
	if protocol.TimeOf(node.GetLastSeen()).After(protocol.TimeOf(prev.GetLastSeen())) {
		prev.LastSeen = node.GetLastSeen()
		if node.GetRevision() != 0 {
			prev.Revision = node.GetRevision()
		}
		if node.GetAgents() != nil {
			prev.Agents = node.GetAgents()
			prev.Projects = node.GetProjects()
		}
		if node.GetPeerId() != "" {
			if prev.GetPeerId() != node.GetPeerId() {
				prev.Multiaddrs = nil
			}
			prev.PeerId = node.GetPeerId()
			prev.Multiaddrs = refreshNodeHints(prev.GetMultiaddrs(), node.GetMultiaddrs()...)
		}
	}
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

func (p *peerTable) prune(ttl time.Duration, linked func(*protocol.Node) bool) bool {
	cutoff := time.Now().Add(-ttl)
	p.mu.Lock()
	defer p.mu.Unlock()
	dropped := false
	for id, node := range p.nodes {
		if node.GetSource() != "self" && protocol.TimeOf(node.GetLastSeen()).Before(cutoff) && !linked(node) {
			delete(p.nodes, id)
			dropped = true
		}
	}
	return dropped
}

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

type approvalTracker struct {
	mu          sync.Mutex
	here        time.Time
	held        int
	secretsHere time.Time
	secretsHeld int
}

func (a *approvalTracker) watch(here bool) {
	if !here {
		return
	}
	a.mu.Lock()
	a.here = time.Now()
	a.mu.Unlock()
}

func (a *approvalTracker) hold() func() {
	a.mu.Lock()
	a.held++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.held--
		a.here = time.Now()
		a.mu.Unlock()
	}
}

func (a *approvalTracker) watchSecrets(here bool) {
	if !here {
		return
	}
	a.mu.Lock()
	a.secretsHere = time.Now()
	a.mu.Unlock()
}

func (a *approvalTracker) holdSecrets() func() {
	a.mu.Lock()
	a.secretsHeld++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.secretsHeld--
		a.secretsHere = time.Now()
		a.mu.Unlock()
	}
}

func (a *approvalTracker) watchedHere() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held > 0 || time.Since(a.here) < approvalGrace
}

func (a *approvalTracker) watchedSecretsHere() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.secretsHeld > 0 || time.Since(a.secretsHere) < approvalGrace
}

type notifier struct {
	mu       sync.Mutex
	watchers map[chan *protocol.Changed]struct{}
}

func (n *notifier) fire(nodes, sessions bool) {
	n.send(&protocol.Changed{Nodes: nodes, Sessions: sessions})
}

func (n *notifier) fireAccess()    { n.send(&protocol.Changed{Access: true}) }
func (n *notifier) fireWorkspace() { n.send(&protocol.Changed{Workspace: true}) }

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

func (n *notifier) watched() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.watchers) > 0
}

func (n *notifier) watch() (<-chan *protocol.Changed, func()) {
	ch := make(chan *protocol.Changed, 1)
	n.mu.Lock()
	if n.watchers == nil {
		n.watchers = map[chan *protocol.Changed]struct{}{}
	}
	n.watchers[ch] = struct{}{}
	n.mu.Unlock()
	return ch, func() {
		n.mu.Lock()
		delete(n.watchers, ch)
		n.mu.Unlock()
	}
}

func (d *Daemon) handleWatch(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) (err error) {
	req, _ := protocol.Body[*protocol.Watch](env)
	if req.GetApprovals() && !fromPeer {
		release := d.approvals.hold()
		defer func() {
			release()
			d.pokeStatus()
		}()
		if req.GetSecrets() {
			releaseSecrets := d.approvals.holdSecrets()
			defer releaseSecrets()
		}
		d.pokeStatus()
	}
	feed, stop := d.changes.watch()
	defer stop()
	if err := stream.Send(protocol.TypeChanged, env.GetId(), &protocol.Changed{
		Nodes: true, Sessions: true, Access: true,
		Workspace: true, Devices: true, Plugins: true, AgentBlocks: true,
	}); err != nil {
		return err
	}
	gone := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, rerr := stream.Recv()
		gone <- rerr
	}()
	defer func() {
		if ctx.Err() == nil && err != nil && !isClosed(err) {
			_ = protocol.WriteError(stream, env.GetId(), err)
		}
		_ = stream.Hangup()
		<-done
		if err == nil {
			err = io.EOF
		} else if !isClosed(err) {
			err = errors.Join(err, net.ErrClosed)
		}
	}()
	for {
		select {
		case c := <-feed:
			if err := stream.Send(protocol.TypeChanged, env.GetId(), c); err != nil {
				return err
			}
		case err := <-gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func meshRecordStale(p config.P2P, dir string) bool {
	if p.Disabled || !p.Mesh.Enabled() {
		return true
	}
	id, ok := p.Mesh.NetIDThatReads()
	if !ok || !config.ValidMeshNetID(id) {
		return false
	}
	rec, err := config.ReadMeshRouterRecord(dir)
	return err == nil && rec.NetID != id
}

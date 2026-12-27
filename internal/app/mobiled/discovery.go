package mobiled

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/mesh/discovery"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (d *Daemon) discover(ctx context.Context) {
	if d.p2p == nil {
		<-ctx.Done()
		return
	}
	defer d.stopAllStaticPeers()
	cfg := d.config()
	for _, addr := range cfg.Peers {
		d.startStaticPeer(addr)
	}

	var backends []discovery.Backend
	var advWG sync.WaitGroup
	advCtx, advCancel := context.WithCancel(ctx)
	defer func() {
		advCancel()
		advWG.Wait()
	}()
	localPort := d.p2p.Port()
	if cfg.Discovery.MDNS {
		mdns := &discovery.MDNS{
			NodeID:        cfg.NodeID,
			Name:          cfg.Name,
			Domain:        cfg.Domain,
			PeerID:        d.peerID(),
			Port:          localPort,
			ServiceType:   config.ServiceType,
			Version:       config.Version,
			Refresh:       d.mdnsBrowseRefresh,
			SocketControl: d.socketControl,
		}
		if localPort > 0 {
			advWG.Go(func() {
				runMDNSAdvertiser(advCtx, d.mdnsAdvRefresh, mdns.Advertise, d.log)
			})
		}
		backends = append(backends, mdns)
	}
	if cfg.Discovery.Tailscale {
		backends = append(backends, &discovery.Tailscale{
			Self:          d.peerID(),
			Linked:        d.p2p.Connected,
			Hosts:         cfg.Discovery.TailnetHosts,
			Port:          config.DefaultP2PPort,
			Interval:      time.Minute,
			Refresh:       d.tailscaleRefresh,
			SocketControl: d.socketControl,
		})
	}
	if len(backends) == 0 {
		<-ctx.Done()
		return
	}

	found := discovery.Run(ctx, backends, func(b discovery.Backend, err error) {
		d.log.Warn("discovery backend failed", "backend", b.Kind(), "err", err)
	})
	for f := range found {
		if f.NodeID == cfg.NodeID || f.PeerID == d.peerID() {
			continue
		}
		if len(f.RouterInfo) > 0 && !cfg.P2P.RelayedOnly && cfg.P2P.LANEnabled() {
			if err := d.p2p.ImportLANRouterInfoFrom(ctx, f.RouterInfo, f.Addr, f.RemoteIP); err != nil {
				d.log.Debug("ignored discovered LAN RouterInfo", "addr", f.Addr, "via", f.Source, "err", err)
			}
		}
		switch {
		case f.NodeID == "":
			d.link(f.Node())
		case d.notePeer(f.Node()):
			d.log.Info("peer discovered", "node", f.Name, "addr", f.Addr, "via", f.Source)
		}
	}
}

const (
	mdnsAdvMinLifetime = 250 * time.Millisecond
	mdnsAdvRetryMin    = 5 * time.Second
	mdnsAdvRetryMax    = 60 * time.Second
)

func runMDNSAdvertiser(ctx context.Context, refresh <-chan struct{}, advertise func() (func(), error), log *slog.Logger) {
	var (
		shutdown func()
		regAt    time.Time
		retry    *time.Timer
		retryCh  <-chan time.Time
		backoff  = mdnsAdvRetryMin
	)
	stopRetry := func() {
		if retry != nil {
			retry.Stop()
			retry = nil
			retryCh = nil
		}
	}
	scheduleRetry := func() {
		stopRetry()
		if ctx.Err() != nil {
			return
		}
		retry = time.NewTimer(backoff)
		retryCh = retry.C
		backoff = min(backoff*2, mdnsAdvRetryMax)
	}
	stopCurrent := func() {
		if shutdown == nil {
			return
		}
		if rem := mdnsAdvMinLifetime - time.Since(regAt); rem > 0 {
			timer := time.NewTimer(rem)
			<-timer.C
		}
		shutdown()
		shutdown = nil
	}
	register := func() {
		stopRetry()
		stopCurrent()
		if ctx.Err() != nil {
			return
		}
		stop, err := advertise()
		if err != nil {
			if log != nil {
				log.Warn("bonjour advertise failed", "err", err)
			}
			scheduleRetry()
			return
		}
		shutdown = stop
		regAt = time.Now()
		backoff = mdnsAdvRetryMin
	}
	defer func() {
		stopRetry()
		stopCurrent()
	}()

	if ctx.Err() != nil {
		return
	}
	select {
	case _, ok := <-refresh:
		if !ok {
			return
		}
	default:
	}

	register()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retryCh:
			retry = nil
			retryCh = nil
			register()
		case _, ok := <-refresh:
			if !ok {
				return
			}
			backoff = mdnsAdvRetryMin
			register()
		}
	}
}

func (d *Daemon) relinkDue(now time.Time) map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	var due map[string]bool
	for id, try := range d.linking {
		if !try.busy && !try.next.IsZero() && !now.Before(try.next) {
			if due == nil {
				due = map[string]bool{}
			}
			due[id] = true
		}
	}
	return due
}

func (d *Daemon) relinkPeers(due map[string]bool) {
	for _, node := range d.linkableNodes() {
		if id := node.GetPeerId(); due[id] {
			delete(due, id)
			d.link(node)
		}
	}
	d.mu.Lock()
	for id := range due {
		if try := d.linking[id]; try != nil && !try.busy {
			delete(d.linking, id)
		}
	}
	d.mu.Unlock()
}

type staticSpec struct {
	addr   string
	cancel context.CancelFunc
	peerID string
	hints  []string
}

func (d *Daemon) isStaticPeer(peerID string) bool {
	if peerID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, spec := range d.staticPeers {
		if spec.peerID == peerID {
			return true
		}
	}
	return false
}

func (d *Daemon) linkableNodes() []*protocol.Node {
	nodes := d.peers.list()
	byPeer := make(map[string]*protocol.Node, len(nodes))
	for _, n := range nodes {
		if pid := n.GetPeerId(); pid != "" {
			byPeer[pid] = n
		}
	}
	d.mu.Lock()
	for _, spec := range d.staticPeers {
		if spec.peerID == "" {
			continue
		}
		if existing, ok := byPeer[spec.peerID]; ok {
			for _, h := range spec.hints {
				if h != "" && !slices.Contains(existing.Multiaddrs, h) {
					existing.Multiaddrs = append(existing.Multiaddrs, h)
				}
			}
			continue
		}
		n := &protocol.Node{
			Name:       spec.addr,
			PeerId:     spec.peerID,
			Source:     "static",
			Multiaddrs: slices.Clone(spec.hints),
		}
		byPeer[spec.peerID] = n
		nodes = append(nodes, n)
	}
	d.mu.Unlock()
	return nodes
}

func (d *Daemon) linkableNodeForPeer(peerID string) *protocol.Node {
	if peerID == "" {
		return nil
	}
	for _, n := range d.linkableNodes() {
		if n.GetPeerId() == peerID {
			return n
		}
	}
	return nil
}

// AddPeer registers a static peer address on the running daemon and begins
// maintaining its link without restarting the IVNP host or dropping streams.
func (d *Daemon) AddPeer(addr string) {
	addr = strings.TrimSpace(addr)
	if d == nil || addr == "" || p2p.IsLegacyMultiaddr(addr) {
		return
	}
	d.updateConfig(func(c *config.Config) {
		updated, _, _ := upsertPeerSpec(c.Peers, addr)
		c.Peers = updated
	})
	d.syncStaticPeers()
	d.wakeStatic()
	d.changes.fire(true, false)
}

// RemovePeer stops maintaining a static peer address on the running daemon
// without restarting the IVNP host or dropping other streams.
func (d *Daemon) RemovePeer(addr string) {
	addr = strings.TrimSpace(addr)
	if d == nil || addr == "" {
		return
	}
	d.updateConfig(func(c *config.Config) {
		filtered := c.Peers[:0]
		for _, p := range c.Peers {
			if strings.TrimSpace(p) != addr {
				filtered = append(filtered, p)
			}
		}
		c.Peers = filtered
	})
	d.syncStaticPeers()
	d.changes.fire(true, false)
}

// Rename updates this node's display name on the running daemon and broadcasts
// the update to peers without restarting the IVNP host.
func (d *Daemon) Rename(name string) {
	name = strings.TrimSpace(name)
	if d == nil {
		return
	}
	d.updateConfig(func(c *config.Config) {
		c.Name = name
	})
	if h := d.p2pPtr.Load(); h != nil {
		h.SetName(name)
	}
	d.changes.fire(true, false)
	d.pokeStatus()
}

func (d *Daemon) wakeStatic() {
	d.mu.Lock()
	if d.staticWake != nil {
		close(d.staticWake)
		d.staticWake = make(chan struct{})
	}
	d.mu.Unlock()
}

func (d *Daemon) syncStaticPeers() {
	cfg := d.config()
	if h := d.p2pPtr.Load(); h != nil {
		h.SetConfigured(cfg.Peers)
	}
	want := make(map[string]struct{}, len(cfg.Peers))
	for _, raw := range cfg.Peers {
		addr := strings.TrimSpace(raw)
		if addr == "" || p2p.IsLegacyMultiaddr(addr) {
			continue
		}
		want[addr] = struct{}{}
	}
	var cancels []context.CancelFunc
	d.mu.Lock()
	for addr, spec := range d.staticPeers {
		if _, ok := want[addr]; !ok {
			if spec.cancel != nil {
				cancels = append(cancels, spec.cancel)
			}
			delete(d.staticPeers, addr)
		}
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	for addr := range want {
		d.startStaticPeer(addr)
	}
}

func (d *Daemon) startStaticPeer(addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" || p2p.IsLegacyMultiaddr(addr) || d.p2pPtr.Load() == nil || d.ctx == nil || d.ctx.Err() != nil {
		return
	}
	if id, hint, ok := p2p.ParsePeerSpec(addr); ok {
		var hints []string
		if hint != "" {
			hints = []string{hint}
		}
		peerID := id.String()
		d.mu.Lock()
		if existing, exists := d.staticPeers[addr]; exists {
			existing.peerID = peerID
			existing.hints = hints
		} else {
			d.staticPeers[addr] = &staticSpec{addr: addr, peerID: peerID, hints: hints}
		}
		d.mu.Unlock()
		if node := d.linkableNodeForPeer(peerID); node != nil {
			d.link(node)
		}
		return
	}
	d.mu.Lock()
	if _, exists := d.staticPeers[addr]; exists {
		d.mu.Unlock()
		return
	}
	peerCtx, cancel := context.WithCancel(d.ctx)
	spec := &staticSpec{addr: addr, cancel: cancel}
	d.staticPeers[addr] = spec
	d.mu.Unlock()
	d.staticWG.Go(func() {
		defer func() {
			cancel()
			d.mu.Lock()
			if cur, ok := d.staticPeers[addr]; ok && cur == spec {
				cur.cancel = nil
				if cur.peerID == "" {
					delete(d.staticPeers, addr)
				}
			}
			d.mu.Unlock()
		}()
		d.keepStatic(peerCtx, spec)
	})
}

func (d *Daemon) stopAllStaticPeers() {
	d.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(d.staticPeers))
	for addr, spec := range d.staticPeers {
		if spec != nil && spec.cancel != nil {
			cancels = append(cancels, spec.cancel)
		}
		delete(d.staticPeers, addr)
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	d.staticWG.Wait()
}

// keepStatic keeps a bare host:port static peer pinned. A host:port names an
// endpoint, not an identity: while the peer it reached is not linked, it is
// resolved again, backing off from relinkFirst to relinkAfter and at once on
// a wake, so a peer that re-keyed or moved is found again. The pinned peer
// is linked by d.link and exempt from peerTTL pruning.
func (d *Daemon) keepStatic(ctx context.Context, spec *staticSpec) {
	h := d.p2pPtr.Load()
	if h == nil {
		h = d.p2p
	}
	if h == nil || p2p.IsLegacyMultiaddr(spec.addr) {
		return
	}
	failures, woke := 0, false
	for ctx.Err() == nil {
		wake := d.staticWakeCh()
		pinned := d.staticPeerID(spec)
		wait := relinkAfter // how often a linked peer is looked at again
		switch {
		case pinned != "" && d.hostConnected(h, pinned):
			failures = 0
		case pinned != "" && !woke && d.linkBusy(pinned):
			// The link to what it resolved to is still being made; a wake
			// resolves it again all the same.
			wait = relinkWait(failures)
		default:
			current := d.currentStaticPeer(spec.addr, "")
			id, hints, err := d.resolveStaticPeer(ctx, h, current)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				level := slog.LevelDebug
				if failures == 0 || failures == 2 || failures == 9 {
					level = slog.LevelWarn
				}
				d.log.Log(ctx, level, "static peer unreachable", "peer", current, "fails", failures+1, "err", err)
			} else if id != "" {
				d.pinStatic(spec, id, hints)
			}
			if _, _, named := p2p.ParsePeerSpec(current); named || (err == nil && id == "") {
				return // its identity is known: the link scheduler keeps it
			}
			failures++
			wait = relinkWait(failures)
		}
		woke = false
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
			failures, woke = 0, true
		case <-timer.C:
		}
	}
}

// staticPeerID is the peer ID spec is pinned to, "" before it resolved.
func (d *Daemon) staticPeerID(spec *staticSpec) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return spec.peerID
}

// pinStatic pins spec to the peer id at hints, in place of the identity it
// had when the peer re-keyed, whose link try is given up, and links to it.
func (d *Daemon) pinStatic(spec *staticSpec, id string, hints []string) {
	d.mu.Lock()
	if d.staticPeers[spec.addr] != spec {
		d.mu.Unlock()
		return // removed meanwhile
	}
	prev := spec.peerID
	spec.peerID, spec.hints = id, slices.Clone(hints)
	var cancelPrev context.CancelFunc
	rekeyed := prev != "" && prev != id
	if rekeyed {
		if try := d.linking[prev]; try != nil {
			cancelPrev = try.cancel
			delete(d.linking, prev)
		}
	}
	d.mu.Unlock()
	if cancelPrev != nil {
		cancelPrev()
	}
	if rekeyed {
		d.log.Info("static peer re-keyed", "peer", spec.addr, "old", prev, "new", id)
	}
	if node := d.linkableNodeForPeer(id); node != nil {
		d.link(node)
	}
}

// linkBusy reports whether a try to link to the peer id is under way.
func (d *Daemon) linkBusy(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	try := d.linking[id]
	return try != nil && try.busy
}

func (d *Daemon) currentStaticPeer(initial, knownID string) string {
	targetID := knownID
	if targetID == "" {
		if id, _, ok := p2p.ParsePeerSpec(initial); ok {
			targetID = id.String()
		}
	}
	if targetID == "" {
		normInitial := config.WithP2PPort(strings.TrimSpace(initial))
		for _, existing := range d.config().Peers {
			if _, exHint, ok := p2p.ParsePeerSpec(existing); ok && exHint != "" && strings.EqualFold(exHint, normInitial) {
				return strings.TrimSpace(existing)
			}
		}
		return initial
	}
	for _, existing := range d.config().Peers {
		if exID, _, ok := p2p.ParsePeerSpec(existing); ok && exID.String() == targetID {
			return strings.TrimSpace(existing)
		}
	}
	return initial
}

func (d *Daemon) resolveStaticPeer(ctx context.Context, h *p2p.Host, addr string) (string, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, linkTimeout)
	defer cancel()
	addr = strings.TrimSpace(addr)
	if addr == "" || p2p.IsLegacyMultiaddr(addr) {
		return "", nil, nil
	}
	if id, hint, ok := p2p.ParsePeerSpec(addr); ok {
		var hints []string
		if hint != "" {
			hints = []string{hint}
		}
		return id.String(), hints, nil
	}
	cfg := d.config()
	if cfg.P2P.RelayedOnly {
		return "", nil, errors.New("direct host:port peer probing disabled in relayed_only mode")
	}
	target := config.WithP2PPort(addr)
	var (
		res   p2p.ProbeResult
		addrs []string
		err   error
	)
	if d.testHooks != nil && d.testHooks.resolveStatic != nil {
		res, addrs, err = d.testHooks.resolveStatic(ctx, target)
	} else {
		res, addrs, err = p2p.ResolveInfoWithControl(ctx, target, d.socketControl)
	}
	if err != nil {
		return "", nil, err
	}
	if len(res.RouterInfo) > 0 && cfg.P2P.LANEnabled() {
		if impErr := h.ImportLANRouterInfoFrom(ctx, res.RouterInfo, target, res.RemoteIP); impErr != nil {
			d.log.Debug("ignored probed static peer RouterInfo", "peer", target, "err", impErr)
		}
	}
	return res.ID.String(), addrs, nil
}

// scheduleDiscoveryRescan queues a coalesced discovery-only rescan (mDNS and
// Tailscale) without canceling or resetting sibling peer dials.
func (d *Daemon) scheduleDiscoveryRescan() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	select {
	case d.rescan <- struct{}{}:
	default:
	}
}

// RefreshDiscovery handles foreground resume: it rescans discovery (mDNS and
// Tailscale) at once, though every peer known is linked, since peers that
// came online while the app slept are known to no one yet; revalidates
// active control links so half-open sessions fail fast without disrupting
// healthy ones; and relinks idle disconnected peers without aborting
// in-flight dials.
func (d *Daemon) RefreshDiscovery() {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	d.log.Info("foreground resume refresh")
	d.rescanDiscovery()
	if h := d.p2pPtr.Load(); h != nil {
		d.hostRevalidateLinks(h)
	}
	d.relinkDisconnected(false)
}

// rescanDiscovery asks the enabled discovery backends to browse again.
func (d *Daemon) rescanDiscovery() {
	cfg := d.config()
	if cfg.Discovery.MDNS {
		select {
		case d.mdnsBrowseRefresh <- struct{}{}:
		default:
		}
	}
	if cfg.Discovery.Tailscale {
		select {
		case d.tailscaleRefresh <- struct{}{}:
		default:
		}
	}
}

// refreshMissingPeers rescans discovery while some peer this node would
// link to is not linked. zeroconf caches already delivered instances until
// a goodbye or resolver restart, and a sleeping or renumbered computer may
// never send a goodbye.
func (d *Daemon) refreshMissingPeers() {
	h := d.p2pPtr.Load()
	if h == nil {
		h = d.p2p
	}
	if h == nil {
		return
	}
	if cfg := d.config(); !cfg.Discovery.MDNS && !cfg.Discovery.Tailscale {
		return
	}
	if d.peersMissing(h) {
		d.rescanDiscovery()
	}
}

// peersMissing reports whether a peer this node would link to is not linked:
// a known or static peer unlinked, a static host:port not yet resolved, or
// no peer known at all.
func (d *Daemon) peersMissing(h *p2p.Host) bool {
	nodes := d.linkableNodes()
	if slices.ContainsFunc(nodes, func(n *protocol.Node) bool {
		return !d.hostConnected(h, n.GetPeerId())
	}) {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, spec := range d.staticPeers {
		if spec.peerID == "" {
			return true
		}
	}
	return len(nodes) == 0
}

func (d *Daemon) maintain(ctx context.Context) {
	// Coalesce drops and foreground events, retaining one pending request
	// during the cooldown so a second transition is never lost.
	var nextScan time.Time
	pending := false
	prune := time.NewTicker(30 * time.Second)
	defer prune.Stop()
	due := time.NewTicker(time.Second)
	defer due.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.rescan:
			pending = true
		case <-prune.C:
			pending = true
			if d.p2p != nil {
				active := make(map[string]bool)
				for _, p := range d.p2p.Standings() {
					active[p.ID.String()] = true
				}
				d.stateSenders.prune(active)
			}
			if d.peers.prune(peerTTL, func(n *protocol.Node) bool {
				return (d.p2p != nil && d.p2p.Connected(n.GetPeerId())) || d.isStaticPeer(n.GetPeerId())
			}) {
				d.changes.fire(true, false)
			}
			for _, node := range d.linkableNodes() {
				d.link(node)
			}
		case now := <-due.C:
			if pending && !now.Before(nextScan) {
				d.refreshMissingPeers()
				nextScan = now.Add(5 * time.Second)
				pending = false
			}
			if due := d.relinkDue(now); len(due) > 0 {
				d.relinkPeers(due)
			}
		}
	}
}

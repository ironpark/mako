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
	for _, node := range d.peers.list() {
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
	d.startStaticPeer(addr)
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
	d.stopStaticPeer(addr)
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

func (d *Daemon) startStaticPeer(addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" || p2p.IsLegacyMultiaddr(addr) || d.p2pPtr.Load() == nil || d.ctx == nil || d.ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	if _, exists := d.staticPeers[addr]; exists {
		d.mu.Unlock()
		return
	}
	peerCtx, cancel := context.WithCancel(d.ctx)
	d.staticPeers[addr] = cancel
	d.mu.Unlock()
	d.staticWG.Go(func() {
		defer func() {
			cancel()
			d.mu.Lock()
			if cur, ok := d.staticPeers[addr]; ok && cur != nil {
				delete(d.staticPeers, addr)
			}
			d.mu.Unlock()
		}()
		d.keepStatic(peerCtx, addr)
	})
}

func (d *Daemon) stopStaticPeer(addr string) {
	addr = strings.TrimSpace(addr)
	d.mu.Lock()
	cancel := d.staticPeers[addr]
	delete(d.staticPeers, addr)
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Daemon) stopAllStaticPeers() {
	d.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(d.staticPeers))
	for addr, cancel := range d.staticPeers {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		delete(d.staticPeers, addr)
	}
	d.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	d.staticWG.Wait()
}

func (d *Daemon) keepStatic(ctx context.Context, addr string) {
	if d.p2p == nil || p2p.IsLegacyMultiaddr(addr) {
		return
	}
	var id string
	for {
		wake := d.staticWakeCh()
		current := d.currentStaticPeer(addr, id)
		wokeDuringLink := false
		if id == "" || !d.p2p.Connected(id) {
			attemptCtx, attemptCancel := context.WithCancel(ctx)
			attemptDone := make(chan struct{})
			go func() {
				select {
				case <-wake:
					attemptCancel()
				case <-attemptDone:
				case <-ctx.Done():
				}
			}()
			got, err := d.linkStatic(attemptCtx, current)
			close(attemptDone)
			attemptCancel()
			select {
			case <-wake:
				wokeDuringLink = true
			default:
			}
			if err != nil && ctx.Err() == nil {
				d.log.Debug("static peer unreachable", "peer", current, "err", err)
			}
			if got != "" {
				id = got
			}
		}
		if ctx.Err() != nil {
			return
		}
		if wokeDuringLink {
			continue
		}
		timer := time.NewTimer(relinkAfter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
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

func (d *Daemon) linkStatic(ctx context.Context, addr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, linkTimeout)
	defer cancel()
	addr = strings.TrimSpace(addr)
	if addr == "" || p2p.IsLegacyMultiaddr(addr) {
		return "", nil
	}
	if id, hint, ok := p2p.ParsePeerSpec(addr); ok {
		var hints []string
		if hint != "" {
			hints = []string{hint}
		}
		return id.String(), d.p2p.Ensure(ctx, id.String(), hints)
	}
	cfg := d.config()
	if cfg.P2P.RelayedOnly {
		return "", errors.New("direct host:port peer probing disabled in relayed_only mode")
	}
	target := config.WithP2PPort(addr)
	res, addrs, err := p2p.ResolveInfoWithControl(ctx, target, d.socketControl)
	if err != nil {
		return "", err
	}
	if len(res.RouterInfo) > 0 && cfg.P2P.LANEnabled() {
		if impErr := d.p2p.ImportLANRouterInfoFrom(ctx, res.RouterInfo, target, res.RemoteIP); impErr != nil {
			d.log.Debug("ignored probed static peer RouterInfo", "peer", target, "err", impErr)
		}
	}
	return res.ID.String(), d.p2p.Ensure(ctx, res.ID.String(), addrs)
}

// RefreshDiscovery requests a fresh mDNS browser without resetting any transport.
func (d *Daemon) RefreshDiscovery() {
	select {
	case d.rescan <- struct{}{}:
	default:
	}
}

// zeroconf caches already delivered instances until a goodbye or resolver
// restart. A sleeping or renumbered computer may never send a goodbye.
func (d *Daemon) refreshMissingPeers() {
	if !d.config().Discovery.MDNS || d.p2p == nil {
		return
	}
	peers := d.peers.list()
	if len(peers) > 0 && !slices.ContainsFunc(peers, func(n *protocol.Node) bool {
		return !d.p2p.Connected(n.GetPeerId())
	}) {
		return
	}
	select {
	case d.mdnsBrowseRefresh <- struct{}{}:
	default:
	}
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
				for _, p := range d.p2p.Peers() {
					active[p.ID.String()] = true
				}
				d.stateSenders.prune(active)
			}
			if d.peers.prune(peerTTL, func(n *protocol.Node) bool { return d.p2p != nil && d.p2p.Connected(n.GetPeerId()) }) {
				d.changes.fire(true, false)
			}
			for _, node := range d.peers.list() {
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

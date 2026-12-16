package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/mesh/discovery"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// discover advertises this daemon and links to the nodes discovery finds,
// and to the configured peers, all over IVNP.
func (d *Daemon) discover(ctx context.Context) {
	if d.p2p == nil {
		<-ctx.Done()
		return
	}
	cfg := d.config()
	for _, addr := range cfg.Peers {
		if p2p.IsLegacyMultiaddr(addr) {
			continue
		}
		go d.keepStatic(ctx, addr)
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
			Refresh:       d.tailscaleRefresh,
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
			d.link(f.Node()) // its record comes as the two introduce themselves
		case d.notePeer(f.Node()):
			d.log.Info("peer discovered", "node", f.Name, "addr", f.Addr, "via", f.Source)
		}
	}
}

// mdnsAdvMinLifetime enforces a brief settle window between zeroconf.Register
// and Server.Shutdown so grandcat/zeroconf's listener goroutines finish starting
// before Shutdown calls WaitGroup.Wait.
var (
	mdnsAdvMinLifetime = 250 * time.Millisecond
	mdnsAdvRetryMin    = 5 * time.Second
	mdnsAdvRetryMax    = 60 * time.Second
)

// runMDNSAdvertiser publishes the daemon's Bonjour record and re-registers it
// whenever refresh fires (such as after an OS interface or LAN IP change) so
// zeroconf binds the updated interface set.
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
		if ctx.Err() != nil || backoff <= 0 {
			return
		}
		retry = time.NewTimer(backoff)
		retryCh = retry.C
		if mdnsAdvRetryMax > 0 {
			backoff = min(backoff*2, mdnsAdvRetryMax)
		}
	}
	stopCurrent := func() {
		if shutdown == nil {
			return
		}
		// Always honor the bounded settle window (even on ctx cancel) so
		// grandcat/zeroconf's recv4/recv6 goroutines finish WaitGroup.Add(1)
		// before Server.Shutdown calls WaitGroup.Wait.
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

	// Drain any stale refresh queued before the initial advertisement.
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

// relinkDue is the peers whose failed link's wait has ended by now.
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

// relinkPeers tries the links to the peers due again, and forgets those
// no longer listed or linked meanwhile.
func (d *Daemon) relinkPeers(due map[string]bool) {
	for _, node := range d.peers.dialTargets() {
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

// keepStatic retries only address resolution. Once pinned, the regular
// link scheduler handles the peer even before its first introduction.
func (d *Daemon) keepStatic(ctx context.Context, addr string) {
	if d.p2p == nil || p2p.IsLegacyMultiaddr(addr) {
		return
	}
	for failures := 1; ctx.Err() == nil; failures++ {
		wake := d.staticWakeCh()
		current := d.currentStaticPeer(addr)
		_, err := d.linkStatic(ctx, current)
		if err == nil || ctx.Err() != nil {
			return
		}
		d.log.Debug("static peer unresolved", "peer", current, "err", err)
		timer := time.NewTimer(relinkWait(failures))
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

// Pairing can upgrade a configured address while resolution is backing off.
func (d *Daemon) currentStaticPeer(initial string) string {
	targetID, _, ok := p2p.ParsePeerSpec(initial)
	if !ok {
		normInitial := config.WithP2PPort(strings.TrimSpace(initial))
		for _, existing := range d.config().Peers {
			if _, exHint, ok := p2p.ParsePeerSpec(existing); ok && exHint != "" && strings.EqualFold(exHint, normInitial) {
				return strings.TrimSpace(existing)
			}
		}
		return initial
	}
	for _, existing := range d.config().Peers {
		if exID, _, ok := p2p.ParsePeerSpec(existing); ok && exID == targetID {
			return strings.TrimSpace(existing)
		}
	}
	return initial
}

// linkStatic links to the configured peer at addr, and returns its .b32.i2p ID.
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
		d.link(d.peers.pin(id.String(), hints))
		return id.String(), nil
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
	d.link(d.peers.pin(res.ID.String(), addrs))
	return res.ID.String(), nil
}

// maintain expires stale peers, keeping those still linked, and links
// again to those whose link dropped, as each one's wait ends.
func (d *Daemon) maintain(ctx context.Context) {
	prune := time.NewTicker(30 * time.Second)
	defer prune.Stop()
	due := time.NewTicker(time.Second)
	defer due.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-prune.C:
			if d.p2p != nil {
				active := make(map[string]bool)
				for _, p := range d.p2p.Standings() {
					active[p.ID.String()] = true
				}
				d.stateSenders.prune(active)
			}
			if d.peers.prune(peerTTL, func(n *protocol.Node) bool { return d.p2p != nil && d.p2p.Connected(n.GetPeerId()) }) {
				d.changes.fire(true, false)
			}
			for _, node := range d.peers.dialTargets() {
				d.link(node) // a link dropped is made again
			}
		case now := <-due.C:
			// A link that failed is tried again as its wait ends.
			if due := d.relinkDue(now); len(due) > 0 {
				d.relinkPeers(due)
			}
		}
	}
}

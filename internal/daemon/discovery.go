package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/discovery"
	"github.com/ironpark/mako/internal/p2p"
	"github.com/ironpark/mako/internal/protocol"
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
	localPort := d.p2p.Port()
	if cfg.Discovery.MDNS {
		mdns := &discovery.MDNS{
			NodeID:      cfg.NodeID,
			Name:        cfg.Name,
			Domain:      cfg.Domain,
			PeerID:      d.peerID(),
			Port:        localPort,
			ServiceType: config.ServiceType,
			Version:     config.Version,
		}
		if localPort > 0 {
			shutdown, err := mdns.Advertise()
			if err != nil {
				d.log.Warn("bonjour advertise failed", "err", err)
			} else {
				defer shutdown()
			}
		}
		backends = append(backends, mdns)
	}
	if cfg.Discovery.Tailscale {
		backends = append(backends, &discovery.Tailscale{
			Self:     d.peerID(),
			Linked:   d.p2p.Connected,
			Hosts:    cfg.Discovery.TailnetHosts,
			Port:     config.DefaultP2PPort,
			Interval: time.Minute,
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
		if len(f.RouterInfo) > 0 {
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

// keepStatic keeps a link to a configured peer: an IVNP .b32.i2p address, or
// a local host with its port probed until linked. The node's record comes as
// the two introduce themselves.
func (d *Daemon) keepStatic(ctx context.Context, addr string) {
	if p2p.IsLegacyMultiaddr(addr) {
		return
	}
	var id string // the peer's .b32.i2p ID, once known
	for {
		if id == "" || !d.p2p.Connected(id) {
			got, err := d.linkStatic(ctx, addr)
			if err != nil && ctx.Err() == nil {
				d.log.Debug("static peer unreachable", "peer", addr, "err", err)
			}
			if got != "" {
				id = got
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(relinkAfter):
		}
	}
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
			if res, pErr := p2p.ProbeInfo(ctx, hint); pErr == nil && res.ID == id && len(res.RouterInfo) > 0 {
				if impErr := d.p2p.ImportLANRouterInfoFrom(ctx, res.RouterInfo, hint, res.RemoteIP); impErr != nil {
					d.log.Debug("ignored probed pinned peer RouterInfo", "peer", hint, "err", impErr)
				}
			}
		}
		return id.String(), d.p2p.Ensure(ctx, id.String(), hints)
	}
	target := config.WithP2PPort(addr)
	res, addrs, err := p2p.ResolveInfo(ctx, target)
	if err != nil {
		return "", err
	}
	if len(res.RouterInfo) > 0 {
		if impErr := d.p2p.ImportLANRouterInfoFrom(ctx, res.RouterInfo, target, res.RemoteIP); impErr != nil {
			d.log.Debug("ignored probed static peer RouterInfo", "peer", target, "err", impErr)
		}
	}
	return res.ID.String(), d.p2p.Ensure(ctx, res.ID.String(), addrs)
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
			if d.peers.prune(peerTTL, func(n *protocol.Node) bool { return d.p2p != nil && d.p2p.Connected(n.GetPeerId()) }) {
				d.changes.fire(true, false)
			}
			for _, node := range d.peers.list() {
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

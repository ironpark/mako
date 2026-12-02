package discovery

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/grandcat/zeroconf"

	"github.com/ironpark/mako/internal/p2p"
)

const (
	defaultServiceType = "_mako._udp"
	defaultVersion     = "0.1.0-dev"
	mdnsProbeTimeout   = 2 * time.Second
	mdnsProbeWorkers   = 4
)

// MDNS advertises this daemon over Bonjour and browses for others.
type MDNS struct {
	// NodeID and Name identify the local daemon in the TXT record.
	NodeID string
	Name   string
	// PeerID and Port are where the daemon is on IVNP.
	PeerID string
	Port   int
	// Domain is the mDNS domain, normally "local.".
	Domain string
	// ServiceType is the Bonjour service type; defaults to "_mako._udp".
	ServiceType string
	// Version is the build version advertised in the TXT record.
	Version string
	// Refresh, when non-nil, restarts the zeroconf browser whenever a signal
	// arrives so newly activated OS interfaces join mDNS browsing immediately.
	Refresh <-chan struct{}
	// SocketControl optionally configures raw TCP sockets opened by mDNS probes.
	SocketControl func(network, address string, c syscall.RawConn) error
}

// Kind identifies the backend.
func (m *MDNS) Kind() string { return "mdns" }

func (m *MDNS) serviceType() string { return cmp.Or(m.ServiceType, defaultServiceType) }
func (m *MDNS) version() string     { return cmp.Or(m.Version, defaultVersion) }

// Advertise publishes the local daemon. The returned shutdown function
// withdraws the record.
func (m *MDNS) Advertise() (func(), error) {
	txt := []string{
		"id=" + m.NodeID,
		"name=" + m.Name,
		"version=" + m.version(),
		"peer=" + m.PeerID,
	}
	server, err := zeroconf.Register(m.instance(), m.serviceType(), m.domain(), m.Port, txt, nil)
	if err != nil {
		return nil, fmt.Errorf("mdns register: %w", err)
	}
	return server.Shutdown, nil
}

// Run browses for peers until ctx is done, probing discovered LAN endpoints
// asynchronously through a bounded worker pool to fetch signed "lan" RouterInfos.
// When Refresh is non-nil, each signal restarts the zeroconf resolver so newly
// active interfaces are browsed without restarting the daemon.
func (m *MDNS) Run(ctx context.Context, out chan<- Found) error {
	for {
		restarted, err := m.runBrowseOnce(ctx, out)
		if !restarted {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (m *MDNS) runBrowseOnce(ctx context.Context, out chan<- Found) (restarted bool, err error) {
	resolver, err := zeroconf.NewResolver(nil)
	if err != nil {
		return false, fmt.Errorf("mdns resolver: %w", err)
	}
	browseCtx, browseCancel := context.WithCancel(ctx)
	defer browseCancel()

	entries := make(chan *zeroconf.ServiceEntry, 8)
	if err := resolver.Browse(browseCtx, m.serviceType(), m.domain(), entries); err != nil {
		return false, fmt.Errorf("mdns browse: %w", err)
	}
	sem := make(chan struct{}, mdnsProbeWorkers)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case _, ok := <-m.Refresh:
			if !ok {
				m.Refresh = nil
				continue
			}
			browseCancel()
			return true, nil
		case entry, ok := <-entries:
			if !ok {
				return false, nil
			}
			found, ok := m.convert(entry)
			if !ok {
				continue
			}
			select {
			case sem <- struct{}{}:
				wg.Add(1)
				go func(f Found) {
					defer wg.Done()
					defer func() { <-sem }()
					f = m.enrichWithProbe(browseCtx, f)
					select {
					case out <- f:
					case <-browseCtx.Done():
					}
				}(found)
			case <-browseCtx.Done():
				return false, ctx.Err()
			}
		}
	}
}

const (
	maxMDNSProbeCandidates = 4
	mdnsTotalProbeBudget   = 4 * time.Second
)

func (m *MDNS) enrichWithProbe(ctx context.Context, f Found) Found {
	candidates := f.Multiaddrs
	if len(candidates) == 0 && f.Addr != "" {
		candidates = []string{f.Addr}
	}
	budgetCtx, budgetCancel := context.WithTimeout(ctx, mdnsTotalProbeBudget)
	defer budgetCancel()
	tried := 0
	for _, addr := range candidates {
		if tried >= maxMDNSProbeCandidates || budgetCtx.Err() != nil {
			return f
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); ip == nil || !p2p.IsPermittedLocalIP(ip) {
			continue
		}
		tried++
		probeCtx, cancel := context.WithTimeout(budgetCtx, mdnsProbeTimeout)
		res, err := p2p.ProbeInfoWithControl(probeCtx, addr, m.SocketControl)
		cancel()
		if err != nil {
			continue
		}
		if f.PeerID != "" && res.ID.String() != f.PeerID {
			continue
		}
		f.PeerID = res.ID.String()
		f.RouterInfo = res.RouterInfo
		f.RemoteIP = res.RemoteIP
		f.Addr = addr
		return f
	}
	return f
}

func (m *MDNS) convert(entry *zeroconf.ServiceEntry) (Found, bool) {
	if entry == nil || entry.Port == 0 {
		return Found{}, false
	}
	id, name := txtLookup(entry.Text, "id"), txtLookup(entry.Text, "name")
	if id == "" || id == m.NodeID {
		return Found{}, false // unidentified, or our own advertisement
	}
	host := firstAddr(entry)
	if host == "" {
		return Found{}, false
	}
	if name == "" {
		name = strings.TrimSuffix(entry.HostName, ".")
	}
	f := Found{
		NodeID: id,
		Name:   name,
		Addr:   net.JoinHostPort(host, fmt.Sprint(entry.Port)),
		Source: "mdns",
	}
	if peer := txtLookup(entry.Text, "peer"); peer != "" {
		f.PeerID = peer
		for _, ip := range entry.AddrIPv4 {
			if p2p.IsPermittedLocalIP(ip) {
				f.Multiaddrs = append(f.Multiaddrs, p2p.AddrsAt(ip.String(), entry.Port)...)
			}
		}
		for _, ip := range entry.AddrIPv6 {
			if p2p.IsPermittedLocalIP(ip) {
				f.Multiaddrs = append(f.Multiaddrs, p2p.AddrsAt(ip.String(), entry.Port)...)
			}
		}
	}
	return f, true
}

func (m *MDNS) instance() string {
	if m.Name != "" {
		return fmt.Sprintf("%s-%s", m.Name, shortID(m.NodeID))
	}
	return "mako-" + shortID(m.NodeID)
}

func (m *MDNS) domain() string {
	if m.Domain == "" {
		return "local."
	}
	return m.Domain
}

func firstAddr(entry *zeroconf.ServiceEntry) string {
	for _, ip := range entry.AddrIPv4 {
		if p2p.IsPermittedLocalIP(ip) {
			return ip.String()
		}
	}
	for _, ip := range entry.AddrIPv6 {
		if p2p.IsPermittedLocalIP(ip) {
			return ip.String()
		}
	}
	for _, ip := range entry.AddrIPv4 {
		if !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
			return ip.String()
		}
	}
	for _, ip := range entry.AddrIPv6 {
		if !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
			return ip.String()
		}
	}
	return strings.TrimSuffix(entry.HostName, ".")
}

func txtLookup(txt []string, key string) string {
	prefix := key + "="
	for _, kv := range txt {
		if after, ok := strings.CutPrefix(kv, prefix); ok {
			return after
		}
	}
	return ""
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

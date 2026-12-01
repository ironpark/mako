package discovery

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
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
func (m *MDNS) Run(ctx context.Context, out chan<- Found) error {
	resolver, err := zeroconf.NewResolver(nil)
	if err != nil {
		return fmt.Errorf("mdns resolver: %w", err)
	}
	entries := make(chan *zeroconf.ServiceEntry, 8)
	if err := resolver.Browse(ctx, m.serviceType(), m.domain(), entries); err != nil {
		return fmt.Errorf("mdns browse: %w", err)
	}
	sem := make(chan struct{}, mdnsProbeWorkers)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case entry, ok := <-entries:
			if !ok {
				return nil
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
					f = m.enrichWithProbe(ctx, f)
					select {
					case out <- f:
					case <-ctx.Done():
					}
				}(found)
			case <-ctx.Done():
				return ctx.Err()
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
		res, err := p2p.ProbeInfo(probeCtx, addr)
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

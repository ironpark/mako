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
	"unicode/utf8"

	"github.com/grandcat/zeroconf"

	"github.com/ironpark/mako/internal/mesh/p2p"
)

const (
	defaultServiceType = "_mako._udp"
	defaultVersion     = "0.1.0-dev"
	mdnsProbeTimeout   = 2 * time.Second
	mdnsProbeWorkers   = 4
	mdnsRetryMin       = 5 * time.Second
	mdnsRetryMax       = 60 * time.Second
)

type mdnsResolver interface {
	Browse(ctx context.Context, service, domain string, entries chan<- *zeroconf.ServiceEntry) error
}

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

	// Unexported test hooks for deterministic browser lifecycle testing.
	newResolver func() (mdnsResolver, error)
	probeFunc   func(ctx context.Context, f Found) Found
	retryMin    time.Duration
	retryMax    time.Duration
}

// Kind identifies the backend.
func (m *MDNS) Kind() string { return "mdns" }

func (m *MDNS) serviceType() string { return cmp.Or(m.ServiceType, defaultServiceType) }
func (m *MDNS) version() string     { return cmp.Or(m.Version, defaultVersion) }
func (m *MDNS) minRetry() time.Duration {
	if m.retryMin > 0 {
		return m.retryMin
	}
	return mdnsRetryMin
}
func (m *MDNS) maxRetry() time.Duration {
	if m.retryMax > 0 {
		return m.retryMax
	}
	return mdnsRetryMax
}

func (m *MDNS) openResolver() (mdnsResolver, error) {
	if m.newResolver != nil {
		return m.newResolver()
	}
	return zeroconf.NewResolver(nil)
}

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
// active interfaces are browsed without restarting the daemon, and transient
// interface-loss errors or zeroconf backoff exits retry instead of killing mDNS.
func (m *MDNS) Run(ctx context.Context, out chan<- Found) error {
	refresh := m.Refresh
	if refresh != nil {
		// Drain any stale refresh queued before the initial browse begins.
		select {
		case _, ok := <-refresh:
			if !ok {
				refresh = nil
			}
		default:
		}
	}
	backoff := m.minRetry()
	for {
		restarted, refreshClosed, err := m.runBrowseOnce(ctx, out, refresh)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if refreshClosed {
			refresh = nil
		}
		if restarted {
			backoff = m.minRetry()
			continue
		}
		if refresh == nil {
			return err
		}
		if err == nil {
			backoff = m.minRetry()
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case _, ok := <-refresh:
			timer.Stop()
			if !ok {
				return err
			}
			backoff = m.minRetry()
		case <-timer.C:
			backoff = min(backoff*2, m.maxRetry())
		}
	}
}

func (m *MDNS) runBrowseOnce(ctx context.Context, out chan<- Found, refresh <-chan struct{}) (restarted, refreshClosed bool, err error) {
	resolver, err := m.openResolver()
	if err != nil {
		return false, false, fmt.Errorf("mdns resolver: %w", err)
	}
	browseCtx, browseCancel := context.WithCancel(ctx)
	entries := make(chan *zeroconf.ServiceEntry, 8)
	if err := resolver.Browse(browseCtx, m.serviceType(), m.domain(), entries); err != nil {
		browseCancel()
		return false, false, fmt.Errorf("mdns browse: %w", err)
	}

	sem := make(chan struct{}, mdnsProbeWorkers)
	var wg sync.WaitGroup
	defer func() {
		browseCancel()
		// Drain entries until zeroconf closes the channel on context cancel:
		// zeroconf@v1.0.0 sends to params.Entries without selecting on ctx.Done(),
		// so leaving entries full would deadlock mainloop and leak UDP sockets.
		for range entries {
		}
		wg.Wait()
	}()

	for {
		select {
		case <-ctx.Done():
			return false, refreshClosed, ctx.Err()
		case _, ok := <-refresh:
			if !ok {
				refresh = nil
				refreshClosed = true
				continue
			}
			return true, false, nil
		case entry, ok := <-entries:
			if !ok {
				return false, refreshClosed, nil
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
					if m.probeFunc != nil {
						f = m.probeFunc(browseCtx, f)
					} else {
						f = m.enrichWithProbe(browseCtx, f)
					}
					select {
					case out <- f:
					case <-browseCtx.Done():
					}
				}(found)
			case _, ok := <-refresh:
				if !ok {
					refresh = nil
					refreshClosed = true
					continue
				}
				return true, false, nil
			case <-browseCtx.Done():
				return false, refreshClosed, ctx.Err()
			}
		}
	}
}

const (
	maxMDNSProbeCandidates = 4
	mdnsTotalProbeBudget   = 4 * time.Second
)

func (m *MDNS) enrichWithProbe(ctx context.Context, f Found) Found {
	raw := f.Multiaddrs
	if len(raw) == 0 && f.Addr != "" {
		raw = []string{f.Addr}
	}
	candidates := make([]string, 0, maxMDNSProbeCandidates)
	seen := make(map[string]struct{}, maxMDNSProbeCandidates)
	for _, addr := range raw {
		if len(candidates) >= maxMDNSProbeCandidates {
			break
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); ip == nil || !p2p.IsPermittedLocalIP(ip) {
			continue
		}
		seen[addr] = struct{}{}
		candidates = append(candidates, addr)
	}
	if len(candidates) == 0 {
		return f
	}
	budgetCtx, budgetCancel := context.WithTimeout(ctx, mdnsTotalProbeBudget)
	defer budgetCancel()

	type probeHit struct {
		addr string
		res  p2p.ProbeResult
	}
	expectedPeerID := f.PeerID
	hitCh := make(chan probeHit, 1)
	var wg sync.WaitGroup
	for _, addr := range candidates {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(budgetCtx, mdnsProbeTimeout)
			res, err := p2p.ProbeInfoWithControl(probeCtx, addr, m.SocketControl)
			cancel()
			if err != nil {
				return
			}
			if expectedPeerID != "" && res.ID.String() != expectedPeerID {
				return
			}
			select {
			case hitCh <- probeHit{addr: addr, res: res}:
				budgetCancel()
			default:
			}
		}(addr)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case hit := <-hitCh:
		<-done
		f.PeerID = hit.res.ID.String()
		f.RouterInfo = hit.res.RouterInfo
		f.RemoteIP = hit.res.RemoteIP
		f.Addr = hit.addr
		return f
	case <-done:
		select {
		case hit := <-hitCh:
			f.PeerID = hit.res.ID.String()
			f.RouterInfo = hit.res.RouterInfo
			f.RemoteIP = hit.res.RemoteIP
			f.Addr = hit.addr
		default:
		}
		return f
	}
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

const maxDNSLabelBytes = 63

func (m *MDNS) instance() string {
	suffix := "-" + shortID(m.NodeID)
	name := strings.TrimSpace(m.Name)
	if name == "" {
		return "mako" + suffix
	}
	maxName := max(maxDNSLabelBytes-len(suffix), 1)
	if len(name) > maxName {
		name = truncateUTF8Bytes(name, maxName)
		name = strings.TrimRight(name, "- ")
		if name == "" {
			return "mako" + suffix
		}
	}
	return name + suffix
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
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

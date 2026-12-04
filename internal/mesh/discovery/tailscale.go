package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

const defaultP2PPort = 4243

// Tailscale discovers daemons across a tailnet. Peers are enumerated from
// MagicDNS names (either the configured list, or whatever the local
// tailscale CLI reports) and each one is probed on the IVNP LAN port.
//
// This is the "ping search" path: a name is only reported once a probe
// learns the peer ID of the daemon there.
type Tailscale struct {
	// Self is this daemon's peer ID, to skip its own address.
	Self string
	// Linked reports whether the daemon is linked to a peer ID, whose
	// host is then not probed again.
	Linked func(peerID string) bool
	// Hosts are MagicDNS names to probe. Empty means ask the tailscale CLI.
	Hosts []string
	// Port is the IVNP LAN probe port on remote daemons.
	Port int
	// Interval is how often the tailnet is re-scanned.
	Interval time.Duration
	// Timeout bounds a single probe.
	Timeout time.Duration
	// Binary is the tailscale CLI to consult; defaults to "tailscale" on
	// the PATH, else the CLI inside the macOS app.
	Binary string
	// SocketControl optionally configures raw TCP sockets opened by tailnet probes.
	SocketControl func(network, address string, c syscall.RawConn) error

	mu    sync.Mutex
	known map[string]string // host -> the peer ID a probe found there
	gate  safeexec.StartGate
}

// skip reports whether host need not be probed: the peer last found there
// is linked.
func (t *Tailscale) skip(host string) bool {
	t.mu.Lock()
	id := t.known[host]
	t.mu.Unlock()
	return id != "" && t.Linked != nil && t.Linked(id)
}

func (t *Tailscale) found(host, id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.known == nil {
		t.known = map[string]string{}
	}
	t.known[host] = id
}

// Kind identifies the backend.
func (t *Tailscale) Kind() string { return "tailscale" }

// Run scans the tailnet until ctx is done.
func (t *Tailscale) Run(ctx context.Context, out chan<- Found) error {
	interval := t.Interval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		t.scan(ctx, out)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (t *Tailscale) scan(ctx context.Context, out chan<- Found) {
	hosts := t.Hosts
	if len(hosts) == 0 {
		var err error
		hosts, err = t.tailnetHosts(ctx)
		if err != nil {
			return // tailscale not installed or not up; nothing to scan
		}
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, host := range hosts {
		if t.skip(host) {
			continue
		}
		addr := net.JoinHostPort(host, fmt.Sprint(t.port()))
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(host, addr string) {
			defer wg.Done()
			defer func() { <-sem }()
			probeCtx, cancel := context.WithTimeout(ctx, timeout)
			res, addrs, err := p2p.ResolveInfoWithControl(probeCtx, addr, t.SocketControl)
			cancel()
			if err != nil || res.ID.String() == t.Self {
				return
			}
			t.found(host, res.ID.String())
			multiaddrs := addrs
			if res.RemoteIP.IsValid() && p2p.IsPermittedLocalIP(res.RemoteIP.AsSlice()) {
				ipAddr := net.JoinHostPort(res.RemoteIP.String(), fmt.Sprint(t.port()))
				seen := false
				for _, a := range multiaddrs {
					if a == ipAddr {
						seen = true
						break
					}
				}
				if !seen {
					multiaddrs = append([]string{ipAddr}, multiaddrs...)
				}
			}
			select {
			case out <- Found{
				Addr:       addr,
				Source:     "tailscale",
				PeerID:     res.ID.String(),
				Multiaddrs: multiaddrs,
				RouterInfo: res.RouterInfo,
				RemoteIP:   res.RemoteIP,
			}:
			case <-ctx.Done():
			}
		}(host, addr)
	}
	wg.Wait()
}

// tailnetHosts asks the local tailscale CLI for peer MagicDNS names.
func (t *Tailscale) tailnetHosts(ctx context.Context) ([]string, error) {
	bin := t.Binary
	if bin == "" {
		bin = tailscaleCLI()
		if bin == "" {
			return nil, exec.ErrNotFound
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "status", "--json")
	if cmd.Err != nil {
		return nil, fmt.Errorf("tailscale status: %w", cmd.Err)
	}
	if !t.gate.Allow(cmd.Path) {
		return nil, fmt.Errorf("tailscale status: %s unavailable", cmd.Path)
	}
	body, err := safeexec.Output(cmd)
	t.gate.Record(cmd.Path, err)
	if err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	var status struct {
		MagicDNSSuffix string `json:"MagicDNSSuffix"`
		Peer           map[string]struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
			Online       bool     `json:"Online"`
		} `json:"Peer"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return nil, fmt.Errorf("parse tailscale status: %w", err)
	}
	hosts := make([]string, 0, len(status.Peer))
	for _, peer := range status.Peer {
		if !peer.Online {
			continue
		}
		if host := trimDot(peer.DNSName); host != "" {
			hosts = append(hosts, host)
			continue
		}
		for _, ip := range peer.TailscaleIPs {
			if ip != "" {
				hosts = append(hosts, ip)
				break
			}
		}
	}
	return hosts, nil
}

// macTailscale is the CLI the macOS app carries, which is not on the PATH
// unless the user linked it there.
const macTailscale = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// tailscaleCLI finds the tailscale CLI: on the PATH, else in the macOS app.
func tailscaleCLI() string {
	if path, err := exec.LookPath("tailscale"); err == nil && safeexec.CheckExecutable(path) == nil {
		return path
	}
	if safeexec.CheckExecutable(macTailscale) == nil {
		return macTailscale
	}
	return ""
}

func (t *Tailscale) port() int {
	if t.Port == 0 {
		return defaultP2PPort
	}
	return t.Port
}

func trimDot(s string) string {
	for len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	return s
}

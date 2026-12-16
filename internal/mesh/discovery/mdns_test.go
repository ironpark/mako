package discovery

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grandcat/zeroconf"

	"github.com/ironpark/mako/internal/mesh/p2p"
)

func TestMDNSDefaultsAndOverrides(t *testing.T) {
	m := &MDNS{}
	if got := m.serviceType(); got != defaultServiceType {
		t.Fatalf("default serviceType = %q, want %q", got, defaultServiceType)
	}
	if got := m.version(); got != defaultVersion {
		t.Fatalf("default version = %q, want %q", got, defaultVersion)
	}

	m.ServiceType = "_custom._udp"
	m.Version = "1.2.3"
	if got := m.serviceType(); got != "_custom._udp" {
		t.Fatalf("override serviceType = %q, want _custom._udp", got)
	}
	if got := m.version(); got != "1.2.3" {
		t.Fatalf("override version = %q, want 1.2.3", got)
	}
}

func TestTailscalePortDefaultsAndOverride(t *testing.T) {
	ts := &Tailscale{}
	if got := ts.port(); got != defaultP2PPort {
		t.Fatalf("default port = %d, want %d", got, defaultP2PPort)
	}
	ts.Port = 5555
	if got := ts.port(); got != 5555 {
		t.Fatalf("override port = %d, want 5555", got)
	}
}

type fakeMDNSResolver struct {
	browseFn func(ctx context.Context, service, domain string, entries chan<- *zeroconf.ServiceEntry) error
}

func (f *fakeMDNSResolver) Browse(ctx context.Context, service, domain string, entries chan<- *zeroconf.ServiceEntry) error {
	return f.browseFn(ctx, service, domain, entries)
}

func TestMDNSRunRefreshRestartsRecoversFromErrorsAndDrainsEntries(t *testing.T) {
	refresh := make(chan struct{}, 2)
	var (
		attempt    atomic.Int32
		started    = make(chan int32, 8)
		leakedSend = make(chan struct{}, 1)
		probeGate  = make(chan struct{})
		probeHit   = make(chan struct{}, 8)
		probing    atomic.Int32
		closeGate  sync.Once
	)
	defer closeGate.Do(func() { close(probeGate) })

	m := &MDNS{
		NodeID:   "self-node",
		Name:     "self",
		Refresh:  refresh,
		retryMin: 15 * time.Millisecond,
		retryMax: 30 * time.Millisecond,
		probeFunc: func(ctx context.Context, f Found) Found {
			if probing.Add(1) <= mdnsProbeWorkers {
				select {
				case probeHit <- struct{}{}:
				default:
				}
				select {
				case <-probeGate:
				case <-ctx.Done():
				}
			}
			return f
		},
		newResolver: func() (mdnsResolver, error) {
			n := attempt.Add(1)
			started <- n
			switch n {
			case 1:
				// Simulate transient interface-down error right after Wi-Fi drop.
				return nil, errors.New("no multicast interfaces available")
			case 2:
				// Simulate zeroconf's 15m exponential backoff closing entries while ctx is alive.
				return &fakeMDNSResolver{
					browseFn: func(ctx context.Context, _, _ string, entries chan<- *zeroconf.ServiceEntry) error {
						go func() {
							close(entries)
						}()
						return nil
					},
				}, nil
			case 3:
				// Fill entries beyond buffer cap while probe workers block, verifying
				// refresh cancels browseCtx and drains entries without deadlocking
				// the zeroconf-style unguarded blocking send.
				return &fakeMDNSResolver{
					browseFn: func(ctx context.Context, _, _ string, entries chan<- *zeroconf.ServiceEntry) error {
						go func() {
							defer close(entries)
							for i := range 20 {
								entries <- &zeroconf.ServiceEntry{
									Instance: "peer",
									HostName: "peer.local.",
									Port:     4243,
									AddrIPv4: []net.IP{net.IPv4(192, 168, 1, byte(10+i))},
									Text:     []string{"id=peer-1", "name=peer-1"},
								}
							}
							select {
							case leakedSend <- struct{}{}:
							default:
							}
							<-ctx.Done()
						}()
						return nil
					},
				}, nil
			default:
				return &fakeMDNSResolver{
					browseFn: func(ctx context.Context, _, _ string, entries chan<- *zeroconf.ServiceEntry) error {
						go func() {
							<-ctx.Done()
							close(entries)
						}()
						return nil
					},
				}, nil
			}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Found, 32)
	errCh := make(chan error, 1)
	go func() {
		errCh <- m.Run(ctx, out)
	}()

	waitAttempt := func(want int32) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("attempt = %d, want %d", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for resolver attempt %d", want)
		}
	}

	// Attempt 1 fails transiently -> retries via backoff into attempt 2.
	waitAttempt(1)
	waitAttempt(2)
	// Attempt 2 closes entries cleanly -> recovers into attempt 3.
	waitAttempt(3)

	// Wait until all 4 probe workers are occupied (creating backpressure on entries).
	for range mdnsProbeWorkers {
		select {
		case <-probeHit:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for probe workers to saturate")
		}
	}

	// Refresh during saturated probe workers must immediately cancel attempt 3,
	// drain all buffered entries so the producer never deadlocks, and start attempt 4.
	refresh <- struct{}{}
	select {
	case <-leakedSend:
	case <-time.After(2 * time.Second):
		t.Fatal("entries producer deadlocked on full channel during refresh")
	}
	waitAttempt(4)

	// Closing m.Refresh must not mutate m.Refresh field and must exit cleanly once ctx cancels.
	close(refresh)
	if m.Refresh == nil {
		t.Fatal("MDNS.Run mutated m.Refresh field to nil")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("MDNS.Run error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for MDNS.Run exit")
	}
}

func TestMDNSRunReturnsErrorWithoutRefreshChannel(t *testing.T) {
	wantErr := errors.New("resolver unavailable")
	m := &MDNS{
		NodeID: "self-node",
		newResolver: func() (mdnsResolver, error) {
			return nil, wantErr
		},
	}
	err := m.Run(context.Background(), make(chan Found, 1))
	if !errors.Is(err, wantErr) {
		t.Fatalf("MDNS.Run error = %v, want %v", err, wantErr)
	}
}

func TestMDNSInstanceCapsDNSLabelLengthAndPreservesUTF8(t *testing.T) {
	longASCII := &MDNS{
		NodeID: "abcdef0123456789",
		Name:   "this-is-an-extremely-long-workstation-node-name-exceeding-sixty-three-octets",
	}
	got := longASCII.instance()
	if len(got) > maxDNSLabelBytes {
		t.Fatalf("len(instance) = %d (%q), want <= %d", len(got), got, maxDNSLabelBytes)
	}
	if wantSuffix := "-abcdef01"; len(got) < len(wantSuffix) || got[len(got)-len(wantSuffix):] != wantSuffix {
		t.Fatalf("instance = %q, want suffix %q", got, wantSuffix)
	}

	longUTF8 := &MDNS{
		NodeID: "1234567890abcdef",
		Name:   "매우긴한국어노드이름테스트매우긴한국어노드이름테스트매우긴한국어노드이름테스트",
	}
	gotUTF8 := longUTF8.instance()
	if len(gotUTF8) > maxDNSLabelBytes {
		t.Fatalf("len(utf8 instance) = %d (%q), want <= %d", len(gotUTF8), gotUTF8, maxDNSLabelBytes)
	}
	for i, r := range gotUTF8 {
		if r == '\uFFFD' {
			t.Fatalf("invalid UTF-8 rune at byte %d in %q", i, gotUTF8)
		}
	}
}

func TestMDNSFilterInterfacesAndIPv4HeadStart(t *testing.T) {
	t.Run("filterMDNSInterfaces_excludes_virtual_ptp_and_refuses_virtual_only", func(t *testing.T) {
		upMC := net.FlagUp | net.FlagMulticast
		ifaces := []net.Interface{
			{Name: "lo0", Flags: upMC | net.FlagLoopback},
			{Name: "utun3", Flags: upMC},
			{Name: "tailscale0", Flags: upMC},
			{Name: "ppp0", Flags: upMC | net.FlagPointToPoint},
			{Name: "vmenet0", Flags: upMC},
			{Name: "pktap0", Flags: upMC},
			{Name: "docker0", Flags: upMC},
			{Name: "bridge100", Flags: upMC},
			{Name: "en1", Flags: net.FlagUp}, // no multicast
			{Name: "en2", Flags: net.FlagMulticast},
			{Name: "en0", Flags: upMC},
			{Name: "bridge0", Flags: upMC},
			{Name: "br0", Flags: upMC},
		}
		if runtime.GOOS == "darwin" {
			ifaces = append(ifaces, net.Interface{Name: "bridge1", Flags: upMC})
		}
		got := filterMDNSInterfaces(ifaces)
		names := make(map[string]bool, len(got))
		for _, iface := range got {
			names[iface.Name] = true
		}
		for _, want := range []string{"en0", "bridge0", "br0"} {
			if !names[want] {
				t.Errorf("filterMDNSInterfaces missing %q: got %+v", want, got)
			}
		}
		for _, forbid := range []string{"lo0", "utun3", "tailscale0", "ppp0", "vmenet0", "pktap0", "docker0", "bridge100", "bridge1", "en1", "en2"} {
			if names[forbid] {
				t.Errorf("filterMDNSInterfaces unexpectedly included %q", forbid)
			}
		}

		// Virtual/PtP-only host must refuse mDNS rather than passing nil to zeroconf.
		onlyVirtual := []net.Interface{
			{Name: "utun0", Flags: upMC},
			{Name: "tailscale0", Flags: upMC},
			{Name: "ppp0", Flags: upMC | net.FlagPointToPoint},
			{Name: "vmenet0", Flags: upMC},
		}
		if res := filterMDNSInterfaces(onlyVirtual); len(res) != 0 {
			t.Fatalf("filterMDNSInterfaces(onlyVirtual) = %v, want empty", res)
		}
		m := &MDNS{
			NodeID: "self-node",
			Name:   "self",
			Port:   4243,
			listInterfaces: func() ([]net.Interface, error) {
				return onlyVirtual, nil
			},
		}
		if _, err := m.openResolver(); !errors.Is(err, errNoMDNSInterfaces) {
			t.Fatalf("openResolver(virtual-only) err = %v, want errNoMDNSInterfaces", err)
		}
		if _, err := m.Advertise(); !errors.Is(err, errNoMDNSInterfaces) {
			t.Fatalf("Advertise(virtual-only) err = %v, want errNoMDNSInterfaces", err)
		}
		if err := m.Run(context.Background(), make(chan Found, 1)); !errors.Is(err, errNoMDNSInterfaces) {
			t.Fatalf("Run(virtual-only, no refresh) err = %v, want errNoMDNSInterfaces", err)
		}

		// With Refresh configured, virtual-only host retries on backoff/refresh until cancelled.
		refresh := make(chan struct{}, 1)
		var checks atomic.Int32
		mRetry := &MDNS{
			NodeID:   "self-node",
			Refresh:  refresh,
			retryMin: 10 * time.Millisecond,
			retryMax: 20 * time.Millisecond,
			listInterfaces: func() ([]net.Interface, error) {
				checks.Add(1)
				return onlyVirtual, nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- mRetry.Run(ctx, make(chan Found, 1))
		}()
		deadline := time.Now().Add(time.Second)
		for checks.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if checks.Load() < 2 {
			cancel()
			t.Fatalf("virtual-only Run with Refresh retried %d times, want >= 2", checks.Load())
		}
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("virtual-only Run exit err = %v, want context.Canceled", err)
		}
	})

	t.Run("enrichWithProbe_prefers_ipv4_over_faster_ipv6", func(t *testing.T) {
		peerID := p2p.PeerID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p")
		var v6Probed atomic.Bool
		m := &MDNS{
			ipv4HeadStart: 200 * time.Millisecond,
			probeAddrFunc: func(ctx context.Context, addr string) (p2p.ProbeResult, error) {
				host, _, _ := net.SplitHostPort(addr)
				ip := netip.MustParseAddr(host)
				if ip.Is6() {
					v6Probed.Store(true)
					return p2p.ProbeResult{ID: peerID, RouterInfo: []byte("v6"), RemoteIP: ip}, nil
				}
				// IPv4 responds after 25ms (slower than instant IPv6, well within head-start).
				select {
				case <-time.After(25 * time.Millisecond):
				case <-ctx.Done():
					return p2p.ProbeResult{}, ctx.Err()
				}
				return p2p.ProbeResult{ID: peerID, RouterInfo: []byte("v4"), RemoteIP: ip}, nil
			},
		}
		got := m.enrichWithProbe(context.Background(), Found{
			PeerID:     peerID.String(),
			Multiaddrs: []string{"[fd7a:115c:a1e0::1]:4243", "192.168.1.20:4243"},
		})
		if got.Addr != "192.168.1.20:4243" || string(got.RouterInfo) != "v4" {
			t.Fatalf("enrichWithProbe picked addr=%q ri=%q, want IPv4", got.Addr, string(got.RouterInfo))
		}
		if v6Probed.Load() {
			t.Fatal("IPv6 candidate was probed despite IPv4 succeeding within head-start")
		}
	})

	t.Run("enrichWithProbe_falls_back_to_ipv6_when_ipv4_fails", func(t *testing.T) {
		peerID := p2p.PeerID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p")
		m := &MDNS{
			ipv4HeadStart: 200 * time.Millisecond,
			probeAddrFunc: func(ctx context.Context, addr string) (p2p.ProbeResult, error) {
				host, _, _ := net.SplitHostPort(addr)
				ip := netip.MustParseAddr(host)
				if ip.Is4() {
					return p2p.ProbeResult{}, errors.New("connection refused")
				}
				return p2p.ProbeResult{ID: peerID, RouterInfo: []byte("v6"), RemoteIP: ip}, nil
			},
		}
		got := m.enrichWithProbe(context.Background(), Found{
			PeerID:     peerID.String(),
			Multiaddrs: []string{"192.168.1.20:4243", "[fd7a:115c:a1e0::1]:4243"},
		})
		if got.Addr != "[fd7a:115c:a1e0::1]:4243" || string(got.RouterInfo) != "v6" {
			t.Fatalf("enrichWithProbe fallback picked addr=%q ri=%q, want IPv6", got.Addr, string(got.RouterInfo))
		}
	})
}

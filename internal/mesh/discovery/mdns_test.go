package discovery

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grandcat/zeroconf"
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
									ServiceRecord: zeroconf.ServiceRecord{Instance: "peer"},
									HostName:      "peer.local.",
									Port:          4243,
									AddrIPv4:      []net.IP{net.IPv4(192, 168, 1, byte(10+i))},
									Text:          []string{"id=peer-1", "name=peer-1"},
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

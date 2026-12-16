package mobiled

import (
	"context"
	"encoding/base32"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDiscoveryOnlyInterruptsDialForNewLANEndpoint(t *testing.T) {
	const old = "192.168.0.2:4243"
	const other = "[fd00::1]:4243"
	for _, busy := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		deadline := time.Now().Add(relinkAfter)
		try := linkTry{hints: []string{old, other}, busy: busy, next: deadline, fails: 5, cancel: cancel}
		n := &protocol.Node{Source: "mdns", Multiaddrs: []string{other, old, old, "192.168.0.3:0", "192.168.0.3:65536", "203.0.113.2:4243"}}
		try.updateHints(n)
		if ctx.Err() != nil || try.relink || try.next != deadline || try.fails != 5 {
			t.Fatal("unchanged or unusable addresses interrupted a retry")
		}
		n.Multiaddrs = []string{"192.168.0.3:4243"}
		try.updateHints(n)
		if (ctx.Err() != nil) != busy || try.relink != busy || !try.next.IsZero() || try.fails != 0 {
			t.Fatalf("new address did not supersede old attempt: %+v", try)
		}
		cancel()
	}
}

func TestRefreshDiscoveryAfterDrop(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.p2p = &p2p.Host{}
	d.onDrop("offline")
	d.RefreshDiscovery()
	if len(d.rescan) != 1 {
		t.Fatal("missing coalesced rediscovery request")
	}
	d.refreshMissingPeers()
	if len(d.mdnsBrowseRefresh) != 1 || len(d.mdnsAdvRefresh) != 0 {
		t.Fatal("expected browse-only refresh")
	}
	if len(d.tailscaleRefresh) != 1 {
		t.Fatal("expected tailscale refresh alongside mDNS browse refresh")
	}
	<-d.mdnsBrowseRefresh
	<-d.tailscaleRefresh
	d.updateConfig(func(c *config.Config) { c.Discovery.MDNS = false })
	d.refreshMissingPeers()
	if len(d.mdnsBrowseRefresh) != 0 {
		t.Fatal("refreshed disabled mDNS")
	}
	if len(d.tailscaleRefresh) != 1 {
		t.Fatal("expected tailscale refresh even when mDNS is disabled")
	}
}

func testPeerID(t *testing.T, label byte) p2p.PeerID {
	t.Helper()
	var hash [32]byte
	for i := range hash {
		hash[i] = label + byte(i)
	}
	encoded := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash[:]))
	id, err := p2p.ParsePeerID(encoded + ".b32.i2p")
	if err != nil {
		t.Fatalf("ParsePeerID: %v", err)
	}
	return id
}

func TestNotifyNetworkChangeWANFallthroughAndScopedRelink(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.ctx = ctx
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)

	peerBusy := testPeerID(t, 1).String()
	peerIdle := testPeerID(t, 2).String()
	d.peers.upsert(&protocol.Node{Id: "node-busy", Name: "busy", PeerId: peerBusy})
	d.peers.upsert(&protocol.Node{Id: "node-idle", Name: "idle", PeerId: peerIdle})

	var (
		mu          sync.Mutex
		nonLAN      []string
		notified    []p2p.NetworkChange
		busyStarted = make(chan struct{}, 4)
		busyCtxDone = make(chan error, 4)
		busyRelease = make(chan struct{})
		idleEnsure  = make(chan struct{}, 8)
	)

	d.testHooks = &hostTestHooks{
		nonLANNetworks: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(nonLAN)
		},
		notifyNetChange: func(_ context.Context, change p2p.NetworkChange) error {
			mu.Lock()
			notified = append(notified, change)
			mu.Unlock()
			return nil
		},
		connected: func(string) bool { return false },
		ensure: func(ectx context.Context, id string, _ []string) error {
			switch id {
			case peerBusy:
				busyStarted <- struct{}{}
				select {
				case <-ectx.Done():
					busyCtxDone <- ectx.Err()
					return ectx.Err()
				case <-busyRelease:
					return nil
				}
			case peerIdle:
				idleEnsure <- struct{}{}
				return errors.New("still offline")
			default:
				return nil
			}
		},
	}

	// Put peerIdle in backoff and start an in-flight Ensure on peerBusy.
	d.mu.Lock()
	d.linking[peerIdle] = &linkTry{fails: 4, next: time.Now().Add(relinkAfter)}
	d.mu.Unlock()
	if n, ok := d.peers.get("node-busy"); ok {
		d.link(n)
	}
	select {
	case <-busyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for peerBusy Ensure to start")
	}

	// 1. Empty @wan returns nil without forwarding, without poking mDNS, and without relinking.
	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{Kind: p2p.NetworkChangeUp, Networks: []string{"@wan"}, ResetConnections: true}); err != nil {
		t.Fatalf("empty @wan NotifyNetworkChange: %v", err)
	}
	mu.Lock()
	if len(notified) != 0 {
		t.Fatalf("empty @wan unexpectedly forwarded: %+v", notified)
	}
	mu.Unlock()
	if len(d.mdnsAdvRefresh) != 0 || len(d.mdnsBrowseRefresh) != 0 || len(d.tailscaleRefresh) != 0 {
		t.Fatal("empty @wan poked discovery channels")
	}
	select {
	case <-idleEnsure:
		t.Fatal("empty @wan unexpectedly relinked peerIdle")
	case <-busyCtxDone:
		t.Fatal("empty @wan unexpectedly canceled peerBusy")
	default:
	}

	// 2. Non-empty @wan with ResetConnections=false falls through, relinks idle peers,
	// wakes tailscale, does NOT poke mDNS, and does NOT cancel busy dials.
	mu.Lock()
	nonLAN = []string{"ivnp_net", "i2p"}
	mu.Unlock()

	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{Kind: p2p.NetworkChangeUp, Networks: []string{"@wan"}, ResetConnections: false}); err != nil {
		t.Fatalf("non-empty soft @wan NotifyNetworkChange: %v", err)
	}
	mu.Lock()
	if len(notified) != 1 || !slices.Equal(notified[0].Networks, []string{"ivnp_net", "i2p"}) || notified[0].ResetConnections {
		t.Fatalf("unexpected forwarded @wan change: %+v", notified)
	}
	mu.Unlock()
	if len(d.mdnsAdvRefresh) != 0 || len(d.mdnsBrowseRefresh) != 0 {
		t.Fatal("WAN-only NotifyNetworkChange poked mDNS channels")
	}
	if len(d.tailscaleRefresh) != 1 {
		t.Fatal("WAN-only NotifyNetworkChange did not wake tailscaleRefresh")
	}
	<-d.tailscaleRefresh
	select {
	case <-idleEnsure:
	case <-time.After(2 * time.Second):
		t.Fatal("non-empty @wan fallthrough did not relink idle peer")
	}
	select {
	case err := <-busyCtxDone:
		t.Fatalf("soft @wan (ResetConnections=false) canceled busy dial: %v", err)
	default:
	}

	// 3. Non-empty @wan with ResetConnections=true cancels busy dial without poking mDNS.
	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{Kind: p2p.NetworkChangeTopology, Networks: []string{"@wan"}, ResetConnections: true}); err != nil {
		t.Fatalf("non-empty hard @wan NotifyNetworkChange: %v", err)
	}
	if len(d.mdnsAdvRefresh) != 0 || len(d.mdnsBrowseRefresh) != 0 {
		t.Fatal("hard WAN-only NotifyNetworkChange poked mDNS channels")
	}
	select {
	case err := <-busyCtxDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("hard @wan cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hard @wan (ResetConnections=true) did not cancel busy dial")
	}
	// Release the immediate retry launched after busy cancellation.
	close(busyRelease)
	select {
	case <-busyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("hard @wan did not immediately retry canceled dial")
	}

	// 4. LAN-scoped Up DOES poke mDNS advertise, browse, and tailscale.
	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{Kind: p2p.NetworkChangeUp, Networks: []string{"lan"}, ResetConnections: false}); err != nil {
		t.Fatalf("lan NotifyNetworkChange: %v", err)
	}
	if len(d.mdnsAdvRefresh) != 1 || len(d.mdnsBrowseRefresh) != 1 || len(d.tailscaleRefresh) != 1 {
		t.Fatalf("lan NotifyNetworkChange channels: adv=%d browse=%d ts=%d, want 1/1/1",
			len(d.mdnsAdvRefresh), len(d.mdnsBrowseRefresh), len(d.tailscaleRefresh))
	}
}

func TestOnDropIsolatedFromSiblingDialsAndGuardsReplacement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.ctx = ctx
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)

	peerA := testPeerID(t, 3)
	peerB := testPeerID(t, 4)
	peerC := testPeerID(t, 5)
	idA, idB, idC := peerA.String(), peerB.String(), peerC.String()

	d.peers.upsert(&protocol.Node{Id: "node-a", Name: "A", PeerId: idA})
	d.peers.upsert(&protocol.Node{Id: "node-b", Name: "B", PeerId: idB})
	d.peers.upsert(&protocol.Node{Id: "node-c", Name: "C", PeerId: idC})

	var (
		connA       atomic.Bool
		revalidated atomic.Int32
		aDialed     = make(chan struct{}, 4)
		bStarted    = make(chan struct{}, 2)
		bCanceled   = make(chan error, 2)
		bRelease    = make(chan struct{})
		cDialed     = make(chan struct{}, 2)
	)
	d.testHooks = &hostTestHooks{
		connected: func(id string) bool {
			return id == idA && connA.Load()
		},
		revalidateLinks: func() {
			revalidated.Add(1)
		},
		ensure: func(ectx context.Context, id string, _ []string) error {
			switch id {
			case idA:
				aDialed <- struct{}{}
				return errors.New("offline")
			case idB:
				bStarted <- struct{}{}
				select {
				case <-ectx.Done():
					bCanceled <- ectx.Err()
					return ectx.Err()
				case <-bRelease:
					return nil
				}
			case idC:
				cDialed <- struct{}{}
				return errors.New("offline")
			default:
				return nil
			}
		},
	}

	// Start in-flight dial for Peer B and set backoff for Peer C.
	cDeadline := time.Now().Add(relinkAfter)
	d.mu.Lock()
	d.linking[idC] = &linkTry{fails: 4, next: cDeadline}
	d.mu.Unlock()
	if n, ok := d.peers.get("node-b"); ok {
		d.link(n)
	}
	select {
	case <-bStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Peer B dial to start")
	}

	// Part 1: Guarded retired-generation drop when replacement session for Peer A is already live.
	workerStarted := make(chan struct{}, 1)
	workerCtxCanceled := make(chan struct{}, 1)
	workerRelease := make(chan struct{})
	connA.Store(true)
	d.stateSenders.enqueue(ctx, p2p.Peer{ID: peerA, Trusts: true, TrustedBy: true}, []byte("state"), func(sctx context.Context, _ p2p.Peer, _ []byte) {
		workerStarted <- struct{}{}
		select {
		case <-sctx.Done():
			workerCtxCanceled <- struct{}{}
		case <-workerRelease:
		}
	})
	select {
	case <-workerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("stateSender worker did not start")
	}

	d.onDrop(idA)
	select {
	case <-workerCtxCanceled:
		t.Fatal("onDrop killed replacement session's stateSender while h.Connected(idA) was true")
	default:
	}
	if len(d.rescan) != 0 {
		t.Fatal("guarded onDrop queued spurious discovery rescan")
	}
	close(workerRelease)

	// Part 2: Real drop on Peer A drops Peer A's stateSender and relinks Peer A,
	// without touching Peer B's busy dial, Peer C's backoff, or calling RevalidateLinks.
	connA.Store(false)
	d.onDrop(idA)
	select {
	case <-aDialed:
	case <-time.After(2 * time.Second):
		t.Fatal("onDrop did not relink Peer A")
	}
	select {
	case err := <-bCanceled:
		t.Fatalf("onDrop(A) canceled sibling Peer B's in-flight dial: %v", err)
	default:
	}
	select {
	case <-cDialed:
		t.Fatal("onDrop(A) spuriously dialed backed-off Peer C")
	default:
	}
	d.mu.Lock()
	cTry := d.linking[idC]
	if cTry == nil || cTry.fails != 4 || !cTry.next.Equal(cDeadline) {
		d.mu.Unlock()
		t.Fatalf("onDrop(A) altered Peer C backoff: %+v", cTry)
	}
	d.mu.Unlock()
	if revalidated.Load() != 0 {
		t.Fatalf("onDrop called RevalidateLinks %d times, want 0", revalidated.Load())
	}
	if len(d.rescan) != 1 {
		t.Fatalf("onDrop did not schedule discovery rescan (len=%d)", len(d.rescan))
	}
	d.stateSenders.mu.Lock()
	_, hasWorkerA := d.stateSenders.workers[idA]
	d.stateSenders.mu.Unlock()
	if hasWorkerA {
		t.Fatal("real onDrop did not drop Peer A's stateSender")
	}

	close(bRelease)
	d.stateSenders.closeAndWait()
}

func TestRefreshDiscoveryForegroundResume(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg := config.Default()
	cfg.Discovery.MDNS = false
	cfg.Discovery.Tailscale = true
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = ctx
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)

	peerBusy := testPeerID(t, 6).String()
	peerIdle := testPeerID(t, 7).String()
	d.peers.upsert(&protocol.Node{Id: "node-busy", Name: "busy", PeerId: peerBusy})
	d.peers.upsert(&protocol.Node{Id: "node-idle", Name: "idle", PeerId: peerIdle})

	var (
		revalidated atomic.Int32
		busyStarted = make(chan struct{}, 2)
		busyErr     = make(chan error, 2)
		busyRelease = make(chan struct{})
		idleDialed  = make(chan struct{}, 4)
	)
	d.testHooks = &hostTestHooks{
		connected:       func(string) bool { return false },
		revalidateLinks: func() { revalidated.Add(1) },
		ensure: func(ectx context.Context, id string, _ []string) error {
			switch id {
			case peerBusy:
				busyStarted <- struct{}{}
				select {
				case <-ectx.Done():
					busyErr <- ectx.Err()
					return ectx.Err()
				case <-busyRelease:
					return nil
				}
			case peerIdle:
				idleDialed <- struct{}{}
				return errors.New("offline")
			default:
				return nil
			}
		},
	}

	d.mu.Lock()
	d.linking[peerIdle] = &linkTry{fails: 3, next: time.Now().Add(relinkAfter)}
	d.mu.Unlock()
	if n, ok := d.peers.get("node-busy"); ok {
		d.link(n)
	}
	select {
	case <-busyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for busy dial")
	}

	wakeBefore := d.staticWakeCh()
	d.RefreshDiscovery()

	if revalidated.Load() != 1 {
		t.Fatalf("RefreshDiscovery RevalidateLinks count = %d, want 1", revalidated.Load())
	}
	select {
	case <-wakeBefore:
	default:
		t.Fatal("RefreshDiscovery did not wake staticWake")
	}
	select {
	case <-idleDialed:
	case <-time.After(2 * time.Second):
		t.Fatal("RefreshDiscovery did not relink idle peer")
	}
	select {
	case err := <-busyErr:
		t.Fatalf("RefreshDiscovery canceled busy dial: %v", err)
	default:
	}
	d.mu.Lock()
	if !d.linking[peerBusy].relink {
		d.mu.Unlock()
		t.Fatal("RefreshDiscovery did not mark busy dial for immediate retry on failure")
	}
	d.mu.Unlock()

	if len(d.rescan) != 1 {
		t.Fatalf("RefreshDiscovery rescan len = %d, want 1", len(d.rescan))
	}
	d.refreshMissingPeers()
	if len(d.mdnsBrowseRefresh) != 0 {
		t.Fatal("refreshMissingPeers poked disabled mDNS")
	}
	if len(d.tailscaleRefresh) != 1 {
		t.Fatal("refreshMissingPeers did not wake Tailscale with mDNS disabled")
	}
	close(busyRelease)
}

func TestPeerReportsLiveStandingExemption(t *testing.T) {
	if stateFresh != 20*time.Second {
		t.Fatalf("stateFresh = %v, want 20s", stateFresh)
	}
	if stateSendTimeout != 15*time.Second {
		t.Fatalf("stateSendTimeout = %v, want 15s", stateSendTimeout)
	}

	d := New(config.Default(), slog.New(slog.DiscardHandler))
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)

	livePeerID := testPeerID(t, 8)
	untrustedPeerID := testPeerID(t, 9)

	var standingsMu sync.Mutex
	curStandings := []p2p.Peer{
		{ID: livePeerID, Node: "node-live", Name: "live", TrustedBy: true},
		{ID: untrustedPeerID, Node: "node-untrusted", Name: "untrusted", TrustedBy: false},
	}
	d.testHooks = &hostTestHooks{
		standings: func() []p2p.Peer {
			standingsMu.Lock()
			defer standingsMu.Unlock()
			return slices.Clone(curStandings)
		},
	}

	staleAt := time.Now().Add(-stateFresh - 5*time.Second)
	d.remote.mu.Lock()
	d.remote.from = map[string]peerReport{
		"node-live": {
			sessions: []*protocol.SessionInfo{{Id: "s-live", NodeId: "node-live"}},
			hops:     map[string]uint32{"node-behind": 1},
			at:       staleAt,
		},
		"node-untrusted": {
			sessions: []*protocol.SessionInfo{{Id: "s-untrusted", NodeId: "node-untrusted"}},
			hops:     map[string]uint32{"node-x": 2},
			at:       staleAt,
		},
		"node-gone": {
			sessions: []*protocol.SessionInfo{{Id: "s-gone", NodeId: "node-gone"}},
			hops:     map[string]uint32{"node-y": 2},
			at:       staleAt,
		},
	}
	d.remote.mu.Unlock()

	expSess, expRoutes := d.remote.pruneExpired(d.liveDirectNodes())
	if !expSess || !expRoutes {
		t.Fatalf("expected non-live stale reports to expire: sessions=%v routes=%v", expSess, expRoutes)
	}

	routes := d.routing()
	if _, ok := routes["node-live"]; !ok {
		t.Fatalf("live direct peer missing from routing: %+v", routes)
	}
	if r, ok := routes["node-behind"]; !ok || r.via != "node-live" || r.hops != 2 {
		t.Fatalf("stale-timestamp route via live direct peer lost: %+v", routes)
	}
	sessions := d.meshSessions(routes)
	if len(sessions) != 1 || sessions[0].GetId() != "s-live" {
		t.Fatalf("sessions = %+v, want only s-live", sessions)
	}

	// Once node-live loses live standing, pruneExpired evicts its stale report.
	standingsMu.Lock()
	curStandings = nil
	standingsMu.Unlock()

	expSess, expRoutes = d.remote.pruneExpired(d.liveDirectNodes())
	if !expSess || !expRoutes {
		t.Fatalf("expected dropped peer report to expire: sessions=%v routes=%v", expSess, expRoutes)
	}
	if got := d.meshSessions(d.routing()); len(got) != 0 {
		t.Fatalf("sessions after standing loss = %+v, want empty", got)
	}
}

func TestPublicSelfAndRelayedOnlyRedaction(t *testing.T) {
	dir, err := os.MkdirTemp("", "mako-mob-redact-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if runDir, err := config.RunDir(dir); err == nil {
			_ = os.RemoveAll(runDir)
		}
		_ = os.RemoveAll(dir)
	})
	cfg := config.Default()
	cfg.Name = "redact-phone"
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	t.Setenv("MAKO_HOME", dir)
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.SetLANOnly(true)
	d.SetMobile(false) // bind loopback listener so HostPort/Addrs are populated
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not become ready")
	}

	self := d.Self()
	if self.GetAddr() == "" || len(self.GetMultiaddrs()) == 0 {
		t.Fatalf("expected non-empty Self Addr/Multiaddrs when RelayedOnly=false, got addr=%q multiaddrs=%v", self.GetAddr(), self.GetMultiaddrs())
	}
	pub := d.publicSelf()
	if pub.GetAddr() != "" || len(pub.GetMultiaddrs()) != 0 {
		t.Fatalf("publicSelf leaked Addr=%q or Multiaddrs=%v", pub.GetAddr(), pub.GetMultiaddrs())
	}

	d.updateConfig(func(c *config.Config) { c.P2P.RelayedOnly = true })
	relayedSelf := d.Self()
	if relayedSelf.GetAddr() != "" || len(relayedSelf.GetMultiaddrs()) != 0 {
		t.Fatalf("Self leaked Addr=%q or Multiaddrs=%v in RelayedOnly mode", relayedSelf.GetAddr(), relayedSelf.GetMultiaddrs())
	}
	relayedPub := d.publicSelf()
	if relayedPub.GetAddr() != "" || len(relayedPub.GetMultiaddrs()) != 0 {
		t.Fatalf("publicSelf leaked Addr=%q or Multiaddrs=%v in RelayedOnly mode", relayedPub.GetAddr(), relayedPub.GetMultiaddrs())
	}
	d.pairing.renew()
	pairCode, err := p2p.ParsePairing(d.accessInfo().GetPairing().GetLink())
	if err != nil {
		t.Fatalf("ParsePairing: %v", err)
	}
	if len(pairCode.Addrs) != 0 {
		t.Fatalf("pairing link leaked local addrs in RelayedOnly mode: %v", pairCode.Addrs)
	}
}

func TestRefreshNodeHintsAndOnPeer(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	pid := testPeerID(t, 10)

	// Rejected entries: network labels, .b32.i2p, loopback, public IP, link-local, port 0, hostname.
	for _, bad := range []string{
		"",
		"lan",
		"ivnp_net",
		"mesh:corp",
		pid.String(),
		"127.0.0.1:4243",
		"[::1]:4243",
		"203.0.113.5:4243",
		"[fe80::1]:4243",
		"192.168.1.2:0",
		"laptop.local:4243",
	} {
		d.onPeer(p2p.Peer{ID: pid, Node: "peer-1", Name: "desk", Addr: bad})
		node, ok := d.peers.get("peer-1")
		if !ok {
			t.Fatal("onPeer did not record peer-1")
		}
		if len(node.GetMultiaddrs()) != 0 {
			t.Fatalf("bad addr %q was accepted into Multiaddrs: %v", bad, node.GetMultiaddrs())
		}
	}

	// Valid local/CGNAT/ULA endpoints: newest-first, deduplicated, capped at 4.
	inputs := []string{
		"192.168.1.10:4243",
		"100.64.0.2:4243",
		"[fd00::1]:4243",
		"10.0.0.5:4243",
		"172.16.0.9:4243", // pushes out 192.168.1.10:4243
		"100.64.0.2:4243", // promoted to newest and deduplicated
		"ivnp_net",        // ignored; existing verified hints kept
	}
	for _, addr := range inputs {
		d.onPeer(p2p.Peer{ID: pid, Node: "peer-1", Name: "desk", Addr: addr})
	}
	node, _ := d.peers.get("peer-1")
	want := []string{
		"100.64.0.2:4243",
		"172.16.0.9:4243",
		"10.0.0.5:4243",
		"[fd00::1]:4243",
	}
	if !slices.Equal(node.GetMultiaddrs(), want) {
		t.Fatalf("Multiaddrs = %v, want %v", node.GetMultiaddrs(), want)
	}
}

func TestKeepStaticUnifiesIntoLinkAndPinsAgainstTTL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Exponential backoff 2s..30s.
	wantWaits := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, want := range wantWaits {
		if got := relinkWait(i + 1); got != want {
			t.Fatalf("relinkWait(%d) = %v, want %v", i+1, got, want)
		}
	}

	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.ctx = ctx
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)

	staticID1 := testPeerID(t, 11)
	staticID2 := testPeerID(t, 12)
	type ensureCall struct {
		id    string
		hints []string
	}
	ensured := make(chan ensureCall, 8)
	var resolveAttempts atomic.Int32
	resolveFailed := make(chan struct{}, 2)

	d.testHooks = &hostTestHooks{
		connected: func(string) bool { return false },
		ensure: func(_ context.Context, id string, hints []string) error {
			ensured <- ensureCall{id: id, hints: slices.Clone(hints)}
			return errors.New("offline")
		},
		resolveStatic: func(_ context.Context, target string) (p2p.ProbeResult, []string, error) {
			n := resolveAttempts.Add(1)
			if n == 1 {
				resolveFailed <- struct{}{}
				return p2p.ProbeResult{}, nil, errors.New("temporary resolve error")
			}
			return p2p.ProbeResult{ID: staticID2}, []string{"192.168.1.30:4243"}, nil
		},
	}

	// Part 1: PeerID spec registers pinned static target and dials via d.link immediately.
	spec1 := staticID1.String() + "@192.168.1.20:4243"
	d.AddPeer(spec1)
	select {
	case call := <-ensured:
		if call.id != staticID1.String() || !slices.Equal(call.hints, []string{"192.168.1.20:4243"}) {
			t.Fatalf("unexpected static PeerID ensure call: %+v", call)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AddPeer(peerID@hint) did not hand off to d.link")
	}

	// Static peer in peerTable is exempt from peerTTL pruning while pinned.
	d.peers.upsert(&protocol.Node{Id: "static-node-1", Name: "s1", PeerId: staticID1.String()})
	d.peers.mu.Lock()
	d.peers.nodes["static-node-1"].LastSeen = timestamppb.New(time.Now().Add(-peerTTL - time.Minute))
	d.peers.mu.Unlock()
	if d.peers.prune(peerTTL, func(n *protocol.Node) bool { return d.isStaticPeer(n.GetPeerId()) }) {
		t.Fatal("pinned static peer was pruned by peerTTL")
	}
	d.RemovePeer(spec1)
	if !d.peers.prune(peerTTL, func(n *protocol.Node) bool { return d.isStaticPeer(n.GetPeerId()) }) {
		t.Fatal("unpinned removed static peer should be pruned after peerTTL")
	}

	// Part 2: Bare host:port resolves via keepStatic with backoff, then unifies into d.link and exits.
	d.AddPeer("192.168.1.30:4243")
	select {
	case <-resolveFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("bare host:port did not attempt resolve")
	}
	d.wakeStatic()
	select {
	case call := <-ensured:
		if call.id != staticID2.String() || !slices.Equal(call.hints, []string{"192.168.1.30:4243"}) {
			t.Fatalf("unexpected resolved static ensure call: %+v", call)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("keepStatic did not hand off resolved peer to d.link")
	}
	if !d.isStaticPeer(staticID2.String()) {
		t.Fatal("resolved bare host:port static peer was not pinned")
	}
	// Resolver goroutine should have already exited cleanly after handoff.
	d.staticWG.Wait()
}

type recordLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *recordLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordLogHandler) has(level slog.Level, msg string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Level == level && r.Message == msg {
			return true
		}
	}
	return false
}

func (h *recordLogHandler) count(level slog.Level, msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level && r.Message == msg {
			n++
		}
	}
	return n
}

func TestRelinkBusyAndMilestoneLogs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	logs := &recordLogHandler{}
	d := New(config.Default(), slog.New(logs))
	d.ctx = ctx
	h := &p2p.Host{}
	d.p2p = h
	d.p2pPtr.Store(h)

	pid := testPeerID(t, 13)
	id := pid.String()

	failDone := make(chan struct{}, 1)
	d.testHooks = &hostTestHooks{
		connected: func(string) bool { return false },
		standings: func() []p2p.Peer { return nil },
		ensure: func(context.Context, string, []string) error {
			defer func() {
				select {
				case failDone <- struct{}{}:
				default:
				}
			}()
			return errors.New("unreachable")
		},
		nonLANNetworks:  func() []string { return []string{"ivnp_net"} },
		notifyNetChange: func(context.Context, p2p.NetworkChange) error { return nil },
		revalidateLinks: func() {},
	}
	t.Cleanup(d.stateSenders.closeAndWait)

	// Milestone INFO logs: onPeer, onDrop, RefreshDiscovery, NotifyNetworkChange.
	d.onPeer(p2p.Peer{ID: pid, Node: "node-log", Name: "desk", Addr: "192.168.1.5:4243", Trusts: false, TrustedBy: false})
	if !logs.has(slog.LevelInfo, "peer link updated") {
		t.Fatal("missing INFO log for onPeer")
	}

	// relink(id) retains try.relink=true when busy and fires changes outside locks.
	busyCtx, busyCancel := context.WithCancel(ctx)
	defer busyCancel()
	d.mu.Lock()
	d.linking[id] = &linkTry{busy: true, cancel: busyCancel, fails: 2, next: time.Now().Add(relinkAfter)}
	d.mu.Unlock()

	feed, stopWatch := d.changes.watch()
	defer stopWatch()
	d.relink(id)
	d.mu.Lock()
	if !d.linking[id].relink || busyCtx.Err() != nil {
		d.mu.Unlock()
		t.Fatalf("relink(busy) state = %+v, ctxErr=%v", d.linking[id], busyCtx.Err())
	}
	d.mu.Unlock()
	select {
	case c := <-feed:
		if !c.GetNodes() {
			t.Fatalf("relink did not fire nodes change: %+v", c)
		}
	default:
		t.Fatal("relink did not fire changes notification")
	}

	// Clear busy entry and drive 10 link failures to verify 1st/3rd/10th WARN milestones.
	d.mu.Lock()
	delete(d.linking, id)
	d.mu.Unlock()
	node, _ := d.peers.get("node-log")
	for i := 1; i <= 10; i++ {
		d.mu.Lock()
		if try := d.linking[id]; try != nil {
			try.next = time.Time{}
		}
		d.mu.Unlock()
		d.link(node)
		select {
		case <-failDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("link attempt %d timed out", i)
		}
		// Wait until link goroutine finishes updating try.busy = false.
		deadline := time.Now().Add(2 * time.Second)
		for {
			d.mu.Lock()
			busy := d.linking[id] != nil && d.linking[id].busy
			d.mu.Unlock()
			if !busy {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("link attempt %d stayed busy", i)
			}
			time.Sleep(time.Millisecond)
		}
	}
	if got := logs.count(slog.LevelWarn, "IVNP link failed"); got != 3 {
		t.Fatalf("IVNP link failed WARN count over 10 failures = %d, want 3 (1st, 3rd, 10th)", got)
	}
	if got := logs.count(slog.LevelDebug, "IVNP link failed"); got != 7 {
		t.Fatalf("IVNP link failed DEBUG count over 10 failures = %d, want 7", got)
	}

	d.onDrop(id)
	if !logs.has(slog.LevelInfo, "peer link dropped") {
		t.Fatal("missing INFO log for onDrop")
	}
	d.RefreshDiscovery()
	if !logs.has(slog.LevelInfo, "foreground resume refresh") {
		t.Fatal("missing INFO log for RefreshDiscovery")
	}
	if err := d.NotifyNetworkChange(ctx, p2p.NetworkChange{Kind: p2p.NetworkChangeDown, Networks: []string{"@wan"}}); err != nil {
		t.Fatalf("NotifyNetworkChange: %v", err)
	}
	if !logs.has(slog.LevelInfo, "network change applied") {
		t.Fatal("missing INFO log for NotifyNetworkChange")
	}
}

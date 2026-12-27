package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestPeerAddressPrivacy(t *testing.T) {
	d := meshDaemon(t, "privacy")
	if d.Self().GetAddr() == "" || len(d.Self().GetMultiaddrs()) == 0 {
		t.Fatal("missing local listener")
	}
	check := func(n *protocol.Node) {
		t.Helper()
		if n.GetAddr() != "" || len(n.GetMultiaddrs()) > 0 {
			t.Fatalf("addresses leaked: %q %v", n.GetAddr(), n.GetMultiaddrs())
		}
	}
	check(d.publicSelf())
	pairingAddrs := func() []string {
		t.Helper()
		d.pairing.renew()
		code, err := p2p.ParsePairing(d.accessInfo().GetPairing().GetLink())
		if err != nil {
			t.Fatalf("ParsePairing: %v", err)
		}
		return code.Addrs
	}
	if len(pairingAddrs()) == 0 {
		t.Fatal("pairing link lacks local addresses outside relayed_only mode")
	}
	d.updateConfig(func(c *config.Config) { c.P2P.RelayedOnly = true })
	check(d.selfForCaller(true))
	if d.Self().GetAddr() == "" {
		t.Fatal("local address redacted")
	}
	if addrs := pairingAddrs(); len(addrs) != 0 {
		t.Fatalf("pairing link leaked local addresses in relayed_only mode: %v", addrs)
	}
}

func TestPeerHintRefresh(t *testing.T) {
	table := newPeerTable(knownnodes.New(slog.New(slog.DiscardHandler)))
	for _, hint := range []string{"10.0.0.1:1", "10.0.0.2:2", "10.0.0.3:3", "10.0.0.4:4", "100.64.0.5:5", "10.0.0.3:3", "ivnp_net", "peer.b32.i2p:1", "8.8.8.8:53", "10.0.0.1:65536", ""} {
		table.upsert(&protocol.Node{Id: "remote", PeerId: "peer", Multiaddrs: []string{hint}})
	}
	n, _ := table.get("remote")
	if want := []string{"10.0.0.3:3", "100.64.0.5:5", "10.0.0.4:4", "10.0.0.2:2"}; !slices.Equal(n.Multiaddrs, want) {
		t.Fatalf("hints %v, want %v", n.Multiaddrs, want)
	}
}

func TestStaticPeerSurvivesExpiryAndRetiredDrop(t *testing.T) {
	b := meshDaemon(t, "b")
	a := meshDaemon(t, "a", p2pAddr(b))
	letIn(t, a, b)
	letIn(t, b, a)
	id := b.peerID()
	worker := func() *peerStateWorker {
		a.stateSenders.mu.Lock()
		defer a.stateSenders.mu.Unlock()
		return a.stateSenders.workers[id]
	}
	waitFor(t, "static link", func() bool { return a.p2p.Connected(id) && worker() != nil })
	before := worker()
	a.onDrop(id)
	if worker() != before {
		t.Fatal("retired drop removed replacement worker")
	}
	a.peers.prune(-time.Second, func(*protocol.Node) bool { return false })
	if _, ok := a.peers.get(b.config().NodeID); !ok {
		t.Fatal("static peer expired")
	}
}

func TestStaticPeerUsesLinkBackoff(t *testing.T) {
	d := meshDaemon(t, "static")
	id := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.b32.i2p"
	d.keepStatic(t.Context(), id+"@10.0.0.1:9")
	d.mu.Lock()
	attempt := d.linking[id]
	d.mu.Unlock()
	if attempt == nil {
		t.Fatal("static dial bypassed shared link tracking")
	}
}

// A bare host:port names an endpoint, not an identity: the peer behind it
// is resolved again while unlinked, and a re-key or move replaces its pin.
func TestStaticHostPortReResolvesOnWake(t *testing.T) {
	d := meshDaemon(t, "static")
	idA, err := p2p.ParsePeerID(strings.Repeat("a", 52) + ".b32.i2p")
	if err != nil {
		t.Fatal(err)
	}
	idB, err := p2p.ParsePeerID(strings.Repeat("b", 51) + "a.b32.i2p")
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		id    p2p.PeerID
		hints []string
	}
	var mu sync.Mutex
	current := answer{idA, []string{"10.0.0.7:4243"}}
	resolved := make(chan string, 16)
	d.resolveStaticInfo = func(_ context.Context, target string) (p2p.ProbeResult, []string, error) {
		mu.Lock()
		defer mu.Unlock()
		resolved <- target
		return p2p.ProbeResult{ID: current.id}, slices.Clone(current.hints), nil
	}
	answerWith := func(a answer) {
		mu.Lock()
		current = a
		mu.Unlock()
	}
	pinned := func() map[string][]string {
		d.peers.mu.RLock()
		defer d.peers.mu.RUnlock()
		out := map[string][]string{}
		for id, n := range d.peers.pinned {
			out[id] = slices.Clone(n.GetMultiaddrs())
		}
		return out
	}
	awaitResolve := func() {
		t.Helper()
		select {
		case target := <-resolved:
			if target != "10.0.0.7:4243" {
				t.Fatalf("resolved %q", target)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("static host:port not resolved")
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.keepStatic(ctx, "10.0.0.7:4243")
	}()
	awaitResolve()
	waitFor(t, "pin to first identity", func() bool {
		p := pinned()
		return len(p) == 1 && slices.Equal(p[idA.String()], []string{"10.0.0.7:4243"})
	})

	staleTry := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, ok := d.linking[idA.String()]
		return ok
	}

	// The peer re-keyed: a wake resolves it again even while the link to
	// the old identity is still being tried, and that try, though asked to
	// retry at once, is not made again.
	answerWith(answer{idB, []string{"10.0.0.7:4243"}})
	d.mu.Lock()
	if try := d.linking[idA.String()]; try != nil {
		try.relink = true
	}
	d.mu.Unlock()
	d.wakeStatic()
	awaitResolve()
	waitFor(t, "re-keyed pin", func() bool {
		p := pinned()
		_, old := p[idA.String()]
		return len(p) == 1 && !old && p[idB.String()] != nil
	})
	waitFor(t, "retired link try dropped", func() bool { return !staleTry() })
	for range 20 {
		time.Sleep(25 * time.Millisecond)
		if staleTry() {
			t.Fatal("retired identity linked again")
		}
	}

	// The peer moved: its pin follows the new address.
	answerWith(answer{idB, []string{"10.0.0.8:4243"}})
	d.wakeStatic()
	awaitResolve()
	waitFor(t, "moved pin", func() bool {
		return slices.Equal(pinned()[idB.String()], []string{"10.0.0.8:4243"})
	})

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("keepStatic outlived its context")
	}
}

func TestNetworkChangeRefreshesDiscoveryAndOfflineSSH(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	for _, state := range []string{protocol.LinkUp, protocol.LinkDown, protocol.LinkLinking} {
		d.ssh.entries[state] = &sshEntry{link: state, networkCh: make(chan struct{}, 1), reconnectCh: make(chan struct{}, 1)}
	}
	d.notifyLANChange()
	if len(d.tailscaleRefresh) != 1 || len(d.mdnsBrowseRefresh) != 1 {
		t.Fatal("missing LAN refresh")
	}
	<-d.tailscaleRefresh
	d.onNetworkChange()
	if len(d.tailscaleRefresh) != 1 || len(d.mdnsBrowseRefresh) != 1 {
		t.Fatal("refresh channels not independent")
	}
	for state, e := range d.ssh.entries {
		if (len(e.networkCh) > 0) != (state != protocol.LinkUp) || len(e.reconnectCh) > 0 {
			t.Fatalf("incorrect SSH wake for %s", state)
		}
	}
}

func TestDirectProbeRetriesOnce(t *testing.T) {
	for _, recover := range []bool{true, false} {
		calls := 0
		_, err := probeDirect(t.Context(), func(ctx context.Context) (sshremote.ProbeResult, error) {
			calls++
			if calls == 2 {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
					t.Fatal("retry lacks fast deadline")
				}
				if recover {
					return sshremote.ProbeResult{}, nil
				}
			}
			return sshremote.ProbeResult{}, errors.New("unreachable")
		})
		if calls != 2 || (err == nil) != recover {
			t.Fatalf("recover=%v calls=%d err=%v", recover, calls, err)
		}
	}
}

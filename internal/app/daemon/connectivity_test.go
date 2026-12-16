package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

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
	d.updateConfig(func(c *config.Config) { c.P2P.RelayedOnly = true })
	check(d.selfForCaller(true))
	if d.Self().GetAddr() == "" {
		t.Fatal("local address redacted")
	}
}

func TestPeerHintRefresh(t *testing.T) {
	table := newPeerTable()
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

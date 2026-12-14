package mobiled

import (
	"context"
	"testing"
	"time"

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
	d := New(config.Default(), nil)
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
	<-d.mdnsBrowseRefresh
	d.updateConfig(func(c *config.Config) { c.Discovery.MDNS = false })
	d.refreshMissingPeers()
	if len(d.mdnsBrowseRefresh) != 0 {
		t.Fatal("refreshed disabled mDNS")
	}
}

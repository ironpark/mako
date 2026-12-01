package relayaddr

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	const (
		peer1 = "12D3KooWDpJ7As7BWAwRMfu1VU2WCqNjvq387JEYKDBj4kx6nXTN"
		peer2 = "12D3KooWSoLXv7n7s4S8c6S7k7bW9K3rQ1p2mN8xY5zA2bC3dE4F"
	)

	t.Run("empty", func(t *testing.T) {
		got, err := Parse(nil)
		if err != nil {
			t.Fatalf("Parse(nil) error = %v, want nil", err)
		}
		if len(got) != 0 {
			t.Fatalf("Parse(nil) len = %d, want 0", len(got))
		}
	})

	t.Run("valid multiaddrs", func(t *testing.T) {
		addrs := []string{
			"/ip4/192.0.2.1/tcp/4001/p2p/" + peer1,
			"/dns4/relay.example.com/udp/4001/quic-v1/p2p/" + peer2,
		}
		got, err := Parse(addrs)
		if err != nil {
			t.Fatalf("Parse(%v) error = %v", addrs, err)
		}
		if len(got) != 2 {
			t.Fatalf("Parse len = %d, want 2", len(got))
		}
		if got[0].ID.String() != peer1 {
			t.Errorf("got[0].ID = %q, want %q", got[0].ID, peer1)
		}
		if len(got[0].Addrs) != 1 || got[0].Addrs[0].String() != "/ip4/192.0.2.1/tcp/4001" {
			t.Errorf("got[0].Addrs = %v, want [/ip4/192.0.2.1/tcp/4001]", got[0].Addrs)
		}
		if got[1].ID.String() != peer2 {
			t.Errorf("got[1].ID = %q, want %q", got[1].ID, peer2)
		}
	})

	t.Run("invalid multiaddr", func(t *testing.T) {
		bad := "not-a-multiaddr"
		_, err := Parse([]string{bad})
		if err == nil {
			t.Fatalf("Parse(%q) succeeded, want error", bad)
		}
		if !strings.Contains(err.Error(), `relay "not-a-multiaddr":`) {
			t.Errorf("error = %q, want prefix %q", err.Error(), `relay "not-a-multiaddr":`)
		}
	})

	t.Run("missing p2p id", func(t *testing.T) {
		bad := "/ip4/192.0.2.1/tcp/4001"
		_, err := Parse([]string{bad})
		if err == nil {
			t.Fatalf("Parse(%q) succeeded, want error", bad)
		}
		if !strings.Contains(err.Error(), `relay "/ip4/192.0.2.1/tcp/4001":`) {
			t.Errorf("error = %q, want prefix %q", err.Error(), `relay "/ip4/192.0.2.1/tcp/4001":`)
		}
	})
}

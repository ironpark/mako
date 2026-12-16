package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestTailscaleSuppressesBrokenBinaryAndRecoversWhenFixed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tailscale")

	// A binary with a broken #! interpreter must fail preflight without fork
	// and be suppressed by the StartGate on subsequent scans until fixed.
	if err := os.WriteFile(bin, []byte("#!/nonexistent/interp\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := &Tailscale{Binary: bin}
	if _, err := ts.tailnetHosts(context.Background()); err == nil {
		t.Fatal("expected error for broken tailscale binary")
	}
	if ts.gate.Allow(bin) {
		t.Fatal("expected StartGate to suppress unchanged broken binary")
	}

	// Replace with a valid script returning valid tailscale status JSON.
	script := "#!/bin/sh\nprintf '%s' '{\"Peer\":{\"p1\":{\"DNSName\":\"peer.ts.net.\",\"Online\":true}}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	hosts, err := ts.tailnetHosts(context.Background())
	if err != nil {
		t.Fatalf("fixed tailscale binary failed: %v", err)
	}
	if len(hosts) != 1 || hosts[0] != "peer.ts.net" {
		t.Fatalf("hosts = %v, want [peer.ts.net]", hosts)
	}
}

func TestTailscaleRefreshCoalescesAndPreservesExplicitHosts(t *testing.T) {
	refresh := make(chan struct{}, 8)
	var scans atomic.Int32
	scanStarted := make(chan int32, 8)
	releaseFirst := make(chan struct{})

	ts := &Tailscale{
		Hosts:    []string{"explicit.ts.net"},
		Interval: time.Hour,
		Refresh:  refresh,
		scanFunc: func(ctx context.Context, _ chan<- Found) {
			n := scans.Add(1)
			scanStarted <- n
			if n == 1 {
				select {
				case <-releaseFirst:
				case <-ctx.Done():
				}
			}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Found, 4)
	errCh := make(chan error, 1)
	go func() {
		errCh <- ts.Run(ctx, out)
	}()

	select {
	case n := <-scanStarted:
		if n != 1 {
			t.Fatalf("first scan = %d, want 1", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial tailscale scan")
	}

	// Send a burst of refresh signals while scan 1 is running; they must
	// coalesce into a single follow-up scan (scan 2).
	for range 5 {
		refresh <- struct{}{}
	}
	close(releaseFirst)

	select {
	case n := <-scanStarted:
		if n != 2 {
			t.Fatalf("second scan = %d, want 2", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced refresh scan")
	}

	select {
	case extra := <-scanStarted:
		t.Fatalf("unexpected extra scan %d from coalesced burst", extra)
	case <-time.After(80 * time.Millisecond):
	}

	// Trigger one more refresh while idle.
	refresh <- struct{}{}
	select {
	case n := <-scanStarted:
		if n != 3 {
			t.Fatalf("third scan = %d, want 3", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle refresh scan")
	}

	// Closing Refresh must not mutate ts.Refresh or trigger a spurious scan.
	close(refresh)
	select {
	case extra := <-scanStarted:
		t.Fatalf("unexpected scan %d after closing Refresh", extra)
	case <-time.After(80 * time.Millisecond):
	}
	if ts.Refresh == nil {
		t.Fatal("Tailscale.Run mutated ts.Refresh to nil")
	}
	if len(ts.Hosts) != 1 || ts.Hosts[0] != "explicit.ts.net" {
		t.Fatalf("ts.Hosts = %v, want [explicit.ts.net]", ts.Hosts)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Tailscale.Run error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Tailscale.Run exit")
	}
}

func TestTailnetHostsPrefersCGNATIPv4OverIPv6AndDNSName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tailscale")
	// Include:
	// - p1: IPv6 listed before Tailscale CGNAT IPv4 + non-CGNAT IPv4 + DNSName -> must pick CGNAT IPv4
	// - p2: only Tailscale IPv6 + non-CGNAT IPv4 + DNSName -> must pick IPv6
	// - p3: only DNSName (trailing dot) -> must pick trimmed DNSName
	// - p4: offline peer -> must be skipped
	script := "#!/bin/sh\nprintf '%s' '{" +
		"\"Peer\":{" +
		"\"p1\":{\"DNSName\":\"both.ts.net.\",\"TailscaleIPs\":[\"192.168.1.5\",\"fd7a:115c:a1e0::1\",\"100.100.1.2\"],\"Online\":true}," +
		"\"p2\":{\"DNSName\":\"v6only.ts.net.\",\"TailscaleIPs\":[\"10.0.0.5\",\"fd7a:115c:a1e0::2\"],\"Online\":true}," +
		"\"p3\":{\"DNSName\":\"dnsonly.ts.net.\",\"TailscaleIPs\":[],\"Online\":true}," +
		"\"p4\":{\"DNSName\":\"offline.ts.net.\",\"TailscaleIPs\":[\"100.64.0.9\"],\"Online\":false}" +
		"}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := &Tailscale{Binary: bin}
	hosts, err := ts.tailnetHosts(context.Background())
	if err != nil {
		t.Fatalf("tailnetHosts: %v", err)
	}
	if len(hosts) != 3 {
		t.Fatalf("hosts = %v, want 3 online peers", hosts)
	}
	got := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		got[h] = true
	}
	for _, want := range []string{"100.100.1.2", "fd7a:115c:a1e0::2", "dnsonly.ts.net"} {
		if !got[want] {
			t.Fatalf("hosts = %v, missing %q", hosts, want)
		}
	}
	for _, forbid := range []string{"192.168.1.5", "fd7a:115c:a1e0::1", "both.ts.net", "10.0.0.5", "v6only.ts.net", "100.64.0.9", "offline.ts.net"} {
		if got[forbid] {
			t.Fatalf("hosts = %v, unexpectedly included %q", hosts, forbid)
		}
	}
}

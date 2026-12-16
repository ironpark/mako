package discovery

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestTailscalePrefersIPv4ThenIPv6ThenDNSName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tailscale")
	script := "#!/bin/sh\nprintf '%s' '{\"Peer\":{\"p1\":{\"DNSName\":\"v4.ts.net.\",\"TailscaleIPs\":[\"fd7a:115c:a1e0::1\",\"100.64.0.10\"],\"Online\":true},\"p2\":{\"DNSName\":\"v6.ts.net.\",\"TailscaleIPs\":[\"fd7a:115c:a1e0::2\"],\"Online\":true},\"p3\":{\"DNSName\":\"dns.ts.net.\",\"TailscaleIPs\":[],\"Online\":true}}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := &Tailscale{Binary: bin}
	hosts, err := ts.tailnetHosts(context.Background())
	if err != nil {
		t.Fatalf("tailnetHosts: %v", err)
	}
	if len(hosts) != 3 {
		t.Fatalf("hosts = %v, want 3 entries", hosts)
	}
	got := map[string]bool{}
	for _, h := range hosts {
		got[h] = true
	}
	if !got["100.64.0.10"] || !got["fd7a:115c:a1e0::2"] || !got["dns.ts.net"] {
		t.Fatalf("hosts = %v, want 100.64.0.10, fd7a:115c:a1e0::2, and dns.ts.net", hosts)
	}
}

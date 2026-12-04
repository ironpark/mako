package discovery

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestTailscaleFallsBackToTailscaleIPsWhenDNSNameEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tailscale")
	script := "#!/bin/sh\nprintf '%s' '{\"Peer\":{\"p1\":{\"DNSName\":\"\",\"TailscaleIPs\":[\"100.64.0.10\"],\"Online\":true},\"p2\":{\"DNSName\":\"named.ts.net.\",\"TailscaleIPs\":[\"100.64.0.11\"],\"Online\":true}}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := &Tailscale{Binary: bin}
	hosts, err := ts.tailnetHosts(context.Background())
	if err != nil {
		t.Fatalf("tailnetHosts: %v", err)
	}
	if len(hosts) != 2 {
		t.Fatalf("hosts = %v, want 2 entries", hosts)
	}
	got := map[string]bool{}
	for _, h := range hosts {
		got[h] = true
	}
	if !got["100.64.0.10"] || !got["named.ts.net"] {
		t.Fatalf("hosts = %v, want 100.64.0.10 and named.ts.net", hosts)
	}
}

package discovery

import "testing"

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

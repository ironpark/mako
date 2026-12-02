package listenaddr

import (
	"net"
	"testing"
)

// With allowRemote, the endpoint listens on one IP address that is not
// loopback, on a fixed port, but never on every interface or a host name.
func TestCheckAllowRemote(t *testing.T) {
	for _, addr := range []string{
		"100.65.234.119:8787",
		"[fd7a:115c:a1e0::1]:8787",
		"192.168.1.2:8787",
		"127.0.0.1:8787",
		"[::1]:8787",
		"localhost:8787",
	} {
		if err := Check(addr, true); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{
		"0.0.0.0:8787",
		"0.0.0.0:443",
		"[::]:8787",
		":8787",
		"example.com:8787",
		"studio.ts.net:443",
		"224.0.0.1:8787",
		"[ff02::1]:8787",
		"[fe80::1]:8787",
		"nonsense",
		"",
		// A port that the sandbox policy cannot know before the endpoint
		// listens, or that is not a port.
		"100.65.234.119:0",
		"127.0.0.1:0",
		"localhost:0",
		"100.65.234.119:",
		"100.65.234.119:http",
		"100.65.234.119:65536",
	} {
		if Check(addr, true) == nil {
			t.Errorf("%s was accepted with allowRemote", addr)
		}
	}
	if Check("100.65.234.119:8787", false) == nil {
		t.Error("an address that is not loopback was accepted without allowRemote")
	}
	if err := Check("127.0.0.1:0", false); err != nil {
		t.Errorf("a loopback address on port 0 was refused without allowRemote: %v", err)
	}
}

// The endpoint serves only on the IP address it was asked for. localhost
// binds loopback even with allowRemote, whatever it resolves to.
func TestCheckBound(t *testing.T) {
	for _, tc := range []struct {
		addr  string
		bound string
		want  bool
	}{
		{"localhost:8787", "127.0.0.1", true},
		{"localhost:8787", "::1", true},
		{"localhost:8787", "100.65.234.119", false},
		{"localhost:8787", "", false},
		{"127.0.0.1:8787", "127.0.0.1", true},
		{"127.0.0.1:8787", "100.65.234.119", false},
		{"[::1]:8787", "::1", true},
		{"[::1]:8787", "127.0.0.1", false},
		{"100.65.234.119:8787", "100.65.234.119", true},
		{"100.65.234.119:8787", "100.65.234.120", false},
		{"100.65.234.119:8787", "127.0.0.1", false},
		{"[fd7a:115c:a1e0::1]:8787", "fd7a:115c:a1e0::1", true},
		{"[fd7a:115c:a1e0::1]:8787", "fd7a:115c:a1e0::2", false},
		{"nonsense", "127.0.0.1", false},
	} {
		if got := CheckBound(tc.addr, net.ParseIP(tc.bound)) == nil; got != tc.want {
			t.Errorf("CheckBound(%q, %q) passed = %v, want %v", tc.addr, tc.bound, got, tc.want)
		}
	}
}

// RemotePort is the port that workspace sandboxes close on every host: that
// of an address that is not loopback, where the endpoint listens with
// allowRemote, and of no other address.
func TestRemotePort(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want int
	}{
		{"100.65.234.119:8788", 8788},
		{"[fd7a:115c:a1e0::1]:8788", 8788},
		{"127.0.0.1:8788", 0},
		{"[::1]:8788", 0},
		{"localhost:8788", 0},
		{"0.0.0.0:443", 0},
		{"[::]:443", 0},
		{"studio.ts.net:443", 0},
		{"224.0.0.1:8788", 0},
		{"100.65.234.119:0", 0},
		{"nonsense", 0},
		{"", 0},
	} {
		if got := RemotePort(tc.addr); got != tc.want {
			t.Errorf("RemotePort(%q) = %d, want %d", tc.addr, got, tc.want)
		}
	}
}

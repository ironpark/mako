package openforward

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoopbackWebPortClassification(t *testing.T) {
	cases := []struct {
		raw      string
		wantOK   bool
		wantPort int
	}{
		{"http://localhost:3000/oauth/callback?code=123", true, 3000},
		{"http://127.0.0.1:8080/auth", true, 8080},
		{"http://[::1]:9000/cb", true, 9000},
		{"https://app.localhost/login", true, 443},
		{"http://localhost/welcome", true, 80},
		{"https://github.com/login/oauth/authorize", false, 0},
		{"https://example.com:3000/callback", false, 0},
		{"mailto:user@localhost", false, 0},
		{"/tmp/local/file.pdf", false, 0},
	}
	for _, tc := range cases {
		_, port, ok := LoopbackWebPort(tc.raw)
		if ok != tc.wantOK || port != tc.wantPort {
			t.Errorf("LoopbackWebPort(%q) = (_, %d, %v), want (_, %d, %v)", tc.raw, port, ok, tc.wantPort, tc.wantOK)
		}
	}
}

func TestForwarderSamePortFallbackAndIdleExpiry(t *testing.T) {
	// Start a backend HTTP server simulating the remote OAuth callback server.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "oauth-ok:%s?%s", r.URL.Path, r.URL.RawQuery)
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().String()

	dialer := func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", backendAddr)
	}

	// Pick a free loopback port for testing exact same-port binding.
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	fwd := New(Options{
		Dial:        dialer,
		IdleTimeout: 150 * time.Millisecond,
		CheckPeriod: 25 * time.Millisecond,
	})
	defer fwd.Close()

	httpClient := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	// 1. Same-port binding keeps redirect_uri unchanged when freePort is free.
	origURL := fmt.Sprintf("http://localhost:%d/callback?code=abc&state=xyz", freePort)
	res, err := fwd.ForwardURL(t.Context(), "node-local", "node-remote", origURL, false)
	if err != nil {
		t.Fatalf("ForwardURL same-port: %v", err)
	}
	if !res.Tunneled {
		t.Fatal("expected Tunneled=true")
	}
	if res.LocalPort == freePort && res.URL != origURL {
		t.Fatalf("expected unchanged URL %q when same port %d bound, got %q", origURL, freePort, res.URL)
	}

	resp, err := httpClient.Get(res.URL)
	if err != nil {
		t.Fatalf("GET forwarded same-port URL %s: %v", res.URL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "oauth-ok:/callback?code=abc&state=xyz" {
		t.Fatalf("forwarded response = %q", body)
	}

	// 2. Occupied port falls back to 127.0.0.1:0 and rewrites URL port.
	busyLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busyLn.Close()
	busyPort := busyLn.Addr().(*net.TCPAddr).Port

	busyURL := fmt.Sprintf("http://localhost:%d/oauth?token=99", busyPort)
	res2, err := fwd.ForwardURL(t.Context(), "node-local", "node-remote", busyURL, false)
	if err != nil {
		t.Fatalf("ForwardURL fallback: %v", err)
	}
	if !res2.Tunneled || res2.LocalPort == busyPort || res2.LocalPort <= 0 {
		t.Fatalf("expected fallback ephemeral port != %d, got %+v", busyPort, res2)
	}
	wantRewritten := fmt.Sprintf("http://localhost:%d/oauth?token=99", res2.LocalPort)
	if res2.URL != wantRewritten {
		t.Fatalf("rewritten URL = %q, want %q", res2.URL, wantRewritten)
	}

	resp2, err := httpClient.Get(res2.URL)
	if err != nil {
		t.Fatalf("GET forwarded fallback URL %s: %v", res2.URL, err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if string(body2) != "oauth-ok:/oauth?token=99" {
		t.Fatalf("fallback response = %q", body2)
	}

	// 3. Idle timeout closes inactive tunnels automatically.
	waitCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := fwd.Wait(waitCtx); err != nil {
		t.Fatalf("Wait for idle tunnel expiry: %v (active=%d)", err, fwd.ActiveCount())
	}
	if fwd.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0", fwd.ActiveCount())
	}
}

func TestSanitizeOpenerEnvStripsBrowser(t *testing.T) {
	in := []string{"PATH=/usr/bin", "BROWSER=mako open", "browser=firefox", "HOME=/tmp"}
	got := SanitizeOpenerEnv(in)
	for _, kv := range got {
		if strings.HasPrefix(strings.ToUpper(kv), "BROWSER=") {
			t.Fatalf("BROWSER was not stripped: %v", got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("SanitizeOpenerEnv = %v, want 2 entries", got)
	}
}

func TestRemoteBaseName(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"/home/user/docs/report.pdf", "report.pdf", false},
		{`C:\Users\alice\build\app.zip`, "app.zip", false},
		{"/", "", true},
		{`C:\`, "", true},
		{"", "", true},
	} {
		got, err := RemoteBaseName(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("RemoteBaseName(%q) = (%q, %v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
	_ = strconv.Itoa(os.Getpid())
}

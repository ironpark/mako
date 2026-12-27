package openforward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		{"http://127.0.0.2:8081/auth", true, 8081},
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "oauth-ok:%s?%s", r.URL.Path, r.URL.RawQuery)
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().String()

	dialer := func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", backendAddr)
	}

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

	// 3. 127.0.0.2 host is rewritten to 127.0.0.1 since listeners bind 127.0.0.1.
	altURL := fmt.Sprintf("http://127.0.0.2:%d/alt", freePort)
	resAlt, err := fwd.ForwardURL(t.Context(), "node-local", "node-remote", altURL, false)
	if err != nil {
		t.Fatalf("ForwardURL 127.0.0.2: %v", err)
	}
	parsedAlt, err := url.Parse(resAlt.URL)
	if err != nil || parsedAlt.Hostname() != "127.0.0.1" {
		t.Fatalf("expected 127.0.0.2 rewritten to 127.0.0.1, got %q", resAlt.URL)
	}

	// 4. Idle timeout closes inactive tunnels automatically.
	waitCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := fwd.Wait(waitCtx); err != nil {
		t.Fatalf("Wait for idle tunnel expiry: %v (active=%d)", err, fwd.ActiveCount())
	}
	if fwd.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0", fwd.ActiveCount())
	}
}

// TestPreferPortHeldOnIPv6 has another program on the port of [::1] alone:
// localhost may reach that one, so the port is not taken for a tunnel.
func TestPreferPortHeldOnIPv6(t *testing.T) {
	other, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	defer other.Close()
	held := other.Addr().(*net.TCPAddr).Port
	if ln, err := net.Listen("tcp6", other.Addr().String()); err == nil || !errors.Is(err, errAddrInUse) {
		if err == nil {
			ln.Close()
		}
		t.Fatalf("listening on a port in use: %v, want %v", err, errAddrInUse)
	}
	listeners, port, _, err := listenLoopbackPreferPort(net.Listen, held)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range listeners {
		ln.Close()
	}
	if port == held {
		t.Errorf("took port %d, which [::1] has another program on", held)
	}
}

func TestForwardURLOAuthCallbackQueryParameter(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "idp-cb:%s?%s", r.URL.Path, r.URL.RawQuery)
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().String()

	fwd := New(Options{
		Dial: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", backendAddr)
		},
		IdleTimeout: time.Minute,
	})
	defer fwd.Close()

	httpClient := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	// 1. Free port: outer Google/GitHub-style OAuth authorize URL remains byte-for-byte
	// unchanged while the localhost redirect_uri port is tunneled automatically!
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	cbExact := fmt.Sprintf("http://localhost:%d/oauth2callback", freePort)
	authURL := "https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=gcloud-cli&redirect_uri=" +
		url.QueryEscape(cbExact) + "&scope=openid%20email&state=keep+exact"

	res, err := fwd.ForwardURL(t.Context(), "local", "remote-dev", authURL, false)
	if err != nil {
		t.Fatalf("ForwardURL OAuth exact: %v", err)
	}
	if !res.Tunneled || res.RemotePort != freePort {
		t.Fatalf("expected OAuth redirect_uri tunnel for port %d, got %+v", freePort, res)
	}
	if res.LocalPort == freePort && res.URL != authURL {
		t.Fatalf("expected OAuth URL byte-for-byte unchanged, got:\n%s\nwant:\n%s", res.URL, authURL)
	}

	cbTarget := fmt.Sprintf("http://localhost:%d/oauth2callback?code=auth123", res.LocalPort)
	resp, err := httpClient.Get(cbTarget)
	if err != nil {
		t.Fatalf("GET tunneled OAuth callback %s: %v", cbTarget, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "idp-cb:/oauth2callback?code=auth123" {
		t.Fatalf("OAuth callback body = %q", body)
	}

	// 2. Occupied local port: only redirect_uri's port is rewritten; surrounding
	// query parameter ordering and raw encoding remain intact.
	busyLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busyLn.Close()
	busyPort := busyLn.Addr().(*net.TCPAddr).Port

	busyAuthURL := "https://github.com/login/oauth/authorize?client_id=gh&redirect_uri=" +
		url.QueryEscape(fmt.Sprintf("http://127.0.0.1:%d/callback", busyPort)) + "&scope=repo%20read:org"
	res2, err := fwd.ForwardURL(t.Context(), "local", "remote-dev", busyAuthURL, false)
	if err != nil {
		t.Fatalf("ForwardURL OAuth fallback: %v", err)
	}
	if !res2.Tunneled || res2.LocalPort == busyPort || res2.LocalPort <= 0 {
		t.Fatalf("expected fallback ephemeral port != %d, got %+v", busyPort, res2)
	}
	wantBusyRewritten := "https://github.com/login/oauth/authorize?client_id=gh&redirect_uri=" +
		url.QueryEscape(fmt.Sprintf("http://127.0.0.1:%d/callback", res2.LocalPort)) + "&scope=repo%20read:org"
	if res2.URL != wantBusyRewritten {
		t.Fatalf("rewritten OAuth URL:\n got: %s\nwant: %s", res2.URL, wantBusyRewritten)
	}

	// 3. Non-callback query parameters (like ?q=http://localhost:8080) must NOT open tunnels.
	searchURL := "https://www.google.com/search?q=" + url.QueryEscape("http://localhost:9999/test")
	resSearch, err := fwd.ForwardURL(t.Context(), "local", "remote-dev", searchURL, false)
	if err != nil {
		t.Fatalf("ForwardURL non-callback query: %v", err)
	}
	if resSearch.Tunneled {
		t.Fatalf("search query parameter must not open a loopback tunnel: %+v", resSearch)
	}
}

func TestForwarderEnsureTunnelReapIdleRace(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().String()

	fwd := New(Options{
		Dial: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", backendAddr)
		},
		IdleTimeout: 2 * time.Millisecond,
		CheckPeriod: time.Millisecond,
	})
	defer fwd.Close()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 40 {
				port := 31000 + (i % 4)
				localPort, _, err := fwd.EnsureTunnel(t.Context(), "race-node", port)
				if err != nil {
					t.Errorf("EnsureTunnel: %v", err)
					return
				}
				if localPort <= 0 {
					t.Errorf("invalid localPort %d", localPort)
					return
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	wg.Wait()
}

func TestForwarderTunnelCapAndCloseCancelsInFlightDial(t *testing.T) {
	dialStarted := make(chan struct{}, 1)
	fwd := New(Options{
		Dial: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			select {
			case dialStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
		DisableIdle: true,
		DialTimeout: 10 * time.Second,
		MaxTunnels:  2,
	})

	p1, _, err := fwd.EnsureTunnel(t.Context(), "node-a", 41001)
	if err != nil {
		t.Fatalf("tunnel 1: %v", err)
	}
	if _, _, err := fwd.EnsureTunnel(t.Context(), "node-a", 41002); err != nil {
		t.Fatalf("tunnel 2: %v", err)
	}
	if _, _, err := fwd.EnsureTunnel(t.Context(), "node-a", 41003); err == nil {
		t.Fatal("expected 3rd distinct tunnel to fail when MaxTunnels=2")
	}

	// Trigger an in-flight dial and verify Close() cancels it promptly instead of waiting 10s.
	conn, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", p1))
	if err != nil {
		t.Fatalf("dial local forwarder: %v", err)
	}
	defer conn.Close()

	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream dial did not start")
	}

	start := time.Now()
	if err := fwd.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close() took %v, expected immediate dialCtx cancellation", elapsed)
	}
}

func TestSanitizeOpenerEnvStripsBrowser(t *testing.T) {
	in := []string{"PATH=/usr/bin", "BROWSER=mako-open", "browser=firefox", "MAKO_OPEN_ACTIVE=1", "HOME=/tmp"}
	got := SanitizeOpenerEnv(in)
	for _, kv := range got {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "BROWSER=") || strings.HasPrefix(upper, "MAKO_OPEN_ACTIVE=") {
			t.Fatalf("sensitive opener env was not stripped: %v", got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("SanitizeOpenerEnv = %v, want 2 entries", got)
	}
}

func TestIsSafeRemoteFileAllowlistAndStageCleanup(t *testing.T) {
	safe := []string{"report.pdf", "diagram.PNG", "notes.md", "trace.log", "data.json", "table.csv", "clip.mp4"}
	for _, name := range safe {
		if !IsSafeRemoteFile(name) {
			t.Errorf("IsSafeRemoteFile(%q) = false, want true", name)
		}
	}
	unsafe := []string{
		"exploit.terminal", "run.command", "setup.exe", "script.bat", "script.cmd",
		"payload.vbs", "payload.hta", "shortcut.lnk", "launcher.desktop", "install.sh",
		"hook.py", "index.js", "page.html", "vector.svg", "archive.jar", "noext",
	}
	for _, name := range unsafe {
		if IsSafeRemoteFile(name) {
			t.Errorf("IsSafeRemoteFile(%q) = true, want false", name)
		}
	}

	tempRoot := t.TempDir()
	staleDir, err := os.MkdirTemp(tempRoot, "mako-open-*")
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	trackStagedDir(staleDir, oldTime)
	_ = os.Chtimes(staleDir, oldTime, oldTime)

	SweepExpiredStagedDirs(tempRoot, time.Hour)
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected expired staged dir %s to be removed, stat err = %v", staleDir, err)
	}

	freshDir, err := os.MkdirTemp(tempRoot, "mako-open-*")
	if err != nil {
		t.Fatal(err)
	}
	trackStagedDir(freshDir, time.Now())
	CleanupAllStagedDirs()
	if _, err := os.Stat(freshDir); !os.IsNotExist(err) {
		t.Fatalf("expected CleanupAllStagedDirs to remove %s, stat err = %v", freshDir, err)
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
		{"/tmp/file:ads", "", true},
		{"/tmp/bad\x00name.txt", "", true},
	} {
		got, err := RemoteBaseName(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("RemoteBaseName(%q) = (%q, %v), want (%q, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func FuzzRemoteBaseName(f *testing.F) {
	for _, seed := range []string{
		"/home/user/report.pdf",
		`C:\Users\alice\notes.txt`,
		"../../etc/passwd",
		"C:evil.exe",
		"file.txt:Zone.Identifier",
		"/",
		"",
		"a\x00b",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got, err := RemoteBaseName(in)
		if err != nil {
			return
		}
		if got == "" || got == "." || got == ".." || strings.ContainsAny(got, "/\\:\x00") {
			t.Fatalf("RemoteBaseName(%q) returned unsafe base %q", in, got)
		}
		if filepath.Base(got) != got {
			t.Fatalf("RemoteBaseName(%q) = %q != filepath.Base(%q)", in, got, filepath.Base(got))
		}
	})
}

func FuzzForwardURL(f *testing.F) {
	for _, seed := range []string{
		"http://localhost:8080/cb?code=1",
		"http://127.0.0.2:3000/test",
		"http://[::1]:9000/auth",
		"https://accounts.google.com/o/oauth2/auth?client_id=x&redirect_uri=http%3A%2F%2Flocalhost%3A8085%2Fcb",
		"https://example.com/path?next=http://127.0.0.1:4000/done",
		"mailto:test@example.com",
		"search-ms://evil",
		"",
	} {
		f.Add(seed)
	}
	fwd := New(Options{
		Dial: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			return nil, context.Canceled
		},
		DisableIdle: true,
		MaxTunnels:  4,
	})
	defer fwd.Close()

	f.Fuzz(func(t *testing.T, raw string) {
		_, _ = fwd.ForwardURL(context.Background(), "local", "local", raw, false)
		_, _ = fwd.ForwardURL(context.Background(), "local", "remote", raw, true)
		_ = IsSafeRemoteURL(raw)
		_, _, _ = LoopbackWebPort(raw)
	})
}

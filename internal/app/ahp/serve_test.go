package ahp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ironpark/mako/internal/app/ahp/listenaddr"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/transport"
)

// The endpoint listens on loopback alone, and its token is made atomically
// with mode 0600, verifying existing permissions and supporting rotation.
func TestEndpointIsLocal(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8787", "[::1]:8787", "localhost:0"} {
		if err := listenaddr.Check(addr, false); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{"0.0.0.0:8787", ":8787", "192.168.1.2:8787", "example.com:80", "nonsense"} {
		if listenaddr.Check(addr, false) == nil {
			t.Errorf("%s was taken as loopback", addr)
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "ahp-token")
	first, err := Token(path)
	if err != nil || len(first) != 64 {
		t.Fatalf("Token = %q, %v", first, err)
	}
	if again, err := Token(path); err != nil || again != first {
		t.Fatalf("Token changed: %q, %v", again, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("token mode: %v, %v", fi.Mode(), err)
		}
		// Loose permissions must be rejected.
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Token(path); err == nil {
			t.Fatal("Token accepted 0644 file")
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		// Symlinks must be rejected.
		link := filepath.Join(dir, "token-link")
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if _, err := Token(link); err == nil {
			t.Fatal("Token accepted symlink")
		}
	}

	// RotateToken produces a fresh 0600 token atomically.
	rotated, err := RotateToken(path)
	if err != nil || len(rotated) != 64 || rotated == first {
		t.Fatalf("RotateToken = %q, %v", rotated, err)
	}
	if read, err := Token(path); err != nil || read != rotated {
		t.Fatalf("Token after rotate = %q, %v", read, err)
	}
}

// With AllowRemote, the endpoint listens on one address of this machine that
// is not loopback, such as its Tailscale IP, on a fixed port. A Host header
// must name that address or loopback, with the bound port.
func TestEndpointAllowRemote(t *testing.T) {
	bound := net.ParseIP("100.65.234.119")
	bound6 := net.ParseIP("fd7a:115c:a1e0::1")
	for _, tc := range []struct {
		host string
		ip   net.IP
		port int
		want bool
	}{
		{"100.65.234.119:8787", bound, 8787, true},
		{"127.0.0.1:8787", bound, 8787, true},
		{"localhost:8787", bound, 8787, true},
		{"100.65.234.119:9999", bound, 8787, false},
		{"100.65.234.120:8787", bound, 8787, false},
		{"evil.example:8787", bound, 8787, false},
		{"100.65.234.119:8787", nil, 8787, false},
		{"127.0.0.1:8787", nil, 8787, true},
		{"[fd7a:115c:a1e0::1]:8787", bound6, 8787, true},
		{"[::1]:8787", bound6, 8787, true},
		{"[::1]:8787", nil, 8787, true},
		{"[fd7a:115c:a1e0::2]:8787", bound6, 8787, false},
		{"[fd7a:115c:a1e0::1]:9999", bound6, 8787, false},
		{"[fd7a:115c:a1e0::1]:8787", nil, 8787, false},
		{"fd7a:115c:a1e0::1:8787", bound6, 8787, false},
		// Without a port, the endpoint must be on port 80, and an IPv6
		// address keeps its brackets.
		{"100.65.234.119", bound, 80, true},
		{"localhost", nil, 80, true},
		{"localhost", nil, 8787, false},
		{"[::1]", nil, 80, true},
		{"::1", nil, 80, false},
		{"[fd7a:115c:a1e0::1]", bound6, 80, true},
		{"fd7a:115c:a1e0::1", bound6, 80, false},
		{"[localhost]", nil, 80, false},
		{"[::1", nil, 80, false},
	} {
		if got := validHostHeader(tc.host, tc.ip, tc.port); got != tc.want {
			t.Errorf("validHostHeader(%q, %v, %d) = %v, want %v", tc.host, tc.ip, tc.port, got, tc.want)
		}
	}

	ip := firstNonLoopbackIP(t)
	b, err := New(Options{Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	tok := strings.Repeat("a", 64)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Serve returns nil at once with an ended context, if it listened.
	ended, end := context.WithCancel(ctx)
	end()
	if err := Serve(ended, b, Endpoint{Listen: net.JoinHostPort(ip, "0"), AllowRemote: true, Token: tok}); err == nil {
		t.Fatalf("Serve listened on %s port 0 with AllowRemote", ip)
	}
	listen := net.JoinHostPort(ip, freePort(t, ip))
	if err := Serve(ended, b, Endpoint{Listen: listen, Token: tok}); err == nil {
		t.Fatalf("Serve listened on %s without AllowRemote", listen)
	}
	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, b, Endpoint{Listen: listen, AllowRemote: true, Token: tok, OnListen: func(a string) { addrCh <- a }})
	}()
	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("Serve with AllowRemote: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Serve to listen")
	}
	// hc goes to the endpoint directly. The default client would go
	// through HTTP_PROXY, which does not reach this address.
	hc := &http.Client{Transport: &http.Transport{}}
	defer hc.CloseIdleConnections()
	c, _, err := websocket.Dial(ctx, "ws://"+addr+Path+"?tkn="+tok, &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+Path+"?tkn="+tok, nil)
	_, port, _ := net.SplitHostPort(addr)
	req.Host = net.JoinHostPort("evil.example", port)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign Host status = %d, want 403", resp.StatusCode)
	}
}

// The endpoint warns when it listens on an address that is neither private
// nor on a tailnet, because ws:// has no TLS.
func TestPrivateOrTailnet(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"10.1.2.3", true},
		{"172.16.0.1", true},
		{"192.168.1.2", true},
		{"100.64.0.10", true},
		{"100.127.255.254", true},
		{"fd7a:115c:a1e0::1", true},
		{"fd00::1", true},
		{"100.128.0.1", false},
		{"100.63.255.255", false},
		{"8.8.8.8", false},
		{"2606:4700::1111", false},
	} {
		if got := privateOrTailnet(net.ParseIP(tc.ip)); got != tc.want {
			t.Errorf("privateOrTailnet(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

// freePort is a TCP port on ip that nothing listens on now.
func freePort(t *testing.T, ip string) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

// firstNonLoopbackIP is an IPv4 address of this machine that is not
// loopback, or skips the test when there is none.
func firstNonLoopbackIP(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skip(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.String()
		}
	}
	t.Skip("no address that is not loopback")
	return ""
}

func TestParseOriginPatternsRequiresScheme(t *testing.T) {
	if _, err := parseOriginPatterns([]string{
		"https://app.example.com",
		"http://localhost:*",
		"http://[::1]:*",
		"http://[::1]:3000",
		"https://[2001:db8::1]:8443",
		"http://[::ffff:127.0.0.1]:5173",
	}); err != nil {
		t.Fatalf("valid origins rejected: %v", err)
	}
	for _, bad := range []string{
		"localhost:*",
		"example.com",
		"ws://localhost:3000",
		"https://example.com/path",
		"https://user@example.com",
		"http://[::1:3000",
		"http://[127.0.0.1]:3000",
		"http://[not-an-ip]:3000",
		"http://foo[a-z].example",
		`http://local\host:3000`,
		"http://[::1]extra",
	} {
		if _, err := parseOriginPatterns([]string{bad}); err == nil {
			t.Errorf("bad origin %q was accepted", bad)
		}
	}

	pats, err := parseOriginPatterns([]string{"http://[::1]:*", "https://[2001:DB8::1]:8443"})
	if err != nil {
		t.Fatal(err)
	}
	h := &wsHandler{origins: pats, checkHost: false}
	for _, tc := range []struct {
		origin string
		want   bool
	}{
		{"http://[::1]:5173", true},
		{"http://[::1]:3000", true},
		{"https://[2001:db8::1]:8443", true},
		{"http://1:5173", false},
		{"http://::5173", false},
		{"https://[::1]:5173", false},
		{"https://[2001:db8::1]:8444", false},
		{"vscode-file://vscode-app", true},
		{"vscode-file://other-app", false},
		{"vscode-webview://vscode-app", false},
	} {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8787"+Path, nil)
		req.Header.Set("Origin", tc.origin)
		if got := h.originAllowed(req); got != tc.want {
			t.Errorf("originAllowed(%q) = %v, want %v", tc.origin, got, tc.want)
		}
	}
}

// startServe runs Serve on 127.0.0.1:0 with a bridge that has no daemon. It
// returns the TCP address and a stop func that cancels Serve and returns its
// result; stop also runs when the test ends.
func startServe(t *testing.T, ep Endpoint) (addr string, stop func() error) {
	t.Helper()
	b, err := New(Options{Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	addrCh := make(chan string, 1)
	serveDone := make(chan error, 1)
	ep.Listen = "127.0.0.1:0"
	ep.OnListen = func(addr string) { addrCh <- addr }
	go func() { serveDone <- Serve(ctx, b, ep) }()
	stop = sync.OnceValue(func() error {
		cancel()
		select {
		case err := <-serveDone:
			return err
		case <-time.After(5 * time.Second):
			return errors.New("Serve did not shut down promptly")
		}
	})
	t.Cleanup(func() { _ = stop() })

	select {
	case addr = <-addrCh:
	case err := <-serveDone:
		t.Fatalf("Serve exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Serve to listen")
	}
	return addr, stop
}

func TestServeAuthOriginsHostAndRotation(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "ahp-token")
	tok1, err := Token(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	addr, _ := startServe(t, Endpoint{
		TokenFile: tokenPath,
		Origins:   []string{"https://trusted.example"},
		ReadLimit: 4096,
	})

	wsURL := "ws://" + addr + Path

	// 1. Query-param ?token= is ALWAYS rejected (even with valid token).
	_, resp, err := websocket.Dial(ctx, wsURL+"?token="+tok1, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("?token= auth: err=%v resp=%v, want 401", err, resp)
	}
	// Even alongside a valid Authorization header, ?token= is refused.
	_, resp, err = websocket.Dial(ctx, wsURL+"?token="+tok1, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok1}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("?token= with header: err=%v resp=%v, want 401", err, resp)
	}

	// The VS Code ?tkn= parameter counts only when it is given once, and an
	// invalid Authorization header or bearer subprotocol must not fall back to it.
	_, resp, err = websocket.Dial(ctx, wsURL+"?tkn="+tok1+"&tkn="+tok1, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("repeated ?tkn=: err=%v resp=%v, want 401", err, resp)
	}
	_, resp, err = websocket.Dial(ctx, wsURL+"?tkn="+tok1, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer wrong"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong Authorization with valid ?tkn=: err=%v resp=%v, want 401", err, resp)
	}
	_, resp, err = websocket.Dial(ctx, wsURL+"?tkn="+tok1, &websocket.DialOptions{
		Subprotocols: []string{Subprotocol, BearerSubprotocolPrefix + "wrong"},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong subprotocol bearer with valid ?tkn=: err=%v resp=%v, want 401", err, resp)
	}
	cTkn, _, err := websocket.Dial(ctx, wsURL+"?tkn="+tok1, nil)
	if err != nil {
		t.Fatalf("?tkn= auth failed: %v", err)
	}
	_ = cTkn.Close(websocket.StatusNormalClosure, "")

	// 2. DNS rebinding Host header is rejected with 403.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+Path, nil)
	req.Host = "evil.example:8787"
	req.Header.Set("Origin", "http://evil.example:8787")
	req.Header.Set("Authorization", "Bearer "+tok1)
	httpResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusForbidden {
		t.Fatalf("DNS rebinding Host status = %d, want 403", httpResp.StatusCode)
	}

	// 3. Scheme mismatch on Origin is rejected with 403; matching scheme succeeds.
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + tok1},
			"Origin":        {"http://trusted.example"}, // wrong scheme
		},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong origin scheme: err=%v resp=%v, want 403", err, resp)
	}

	// 4. WebSocket subprotocol auth (Sec-WebSocket-Protocol: ahp, ahp-bearer.<tok>)
	// works and negotiates "ahp" without echoing the token.
	cSub, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{Subprotocol, BearerSubprotocolPrefix + tok1},
		HTTPHeader:   http.Header{"Origin": {"https://trusted.example"}},
	})
	if err != nil {
		t.Fatalf("subprotocol auth failed: %v", err)
	}
	if got := cSub.Subprotocol(); got != Subprotocol {
		t.Fatalf("negotiated subprotocol = %q, want %q", got, Subprotocol)
	}
	_ = cSub.Close(websocket.StatusNormalClosure, "")

	// 5. Live token rotation: old token fails, new token succeeds immediately.
	tok2, err := RotateToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok1}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token after rotate: err=%v resp=%v, want 401", err, resp)
	}
	c1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok2}},
	})
	if err != nil {
		t.Fatalf("rotated token failed: %v", err)
	}
	_ = c1.Close(websocket.StatusNormalClosure, "")
}

// The unix socket needs no token and shares the MaxConns budget with TCP.
// A connection the client closed keeps its slot until the server's handler
// returns, so the test holds every connection it counts open.
func TestServeSocketAndMaxConns(t *testing.T) {
	// Use /tmp for short Unix socket path on macOS.
	sockDir, err := os.MkdirTemp("", "ahp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ahp.sock")
	tok := strings.Repeat("b", 64)
	ctx := t.Context()
	addr, stop := startServe(t, Endpoint{
		Socket:    sockPath,
		Token:     tok,
		MaxConns:  2,
		ReadLimit: 4096,
	})
	wsURL := "ws://" + addr + Path

	c1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
	})
	if err != nil {
		t.Fatalf("token dial failed: %v", err)
	}
	defer c1.CloseNow()

	unixHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dctx, "unix", sockPath)
			},
		},
	}
	c2, _, err := websocket.Dial(ctx, "ws://localhost"+Path, &websocket.DialOptions{HTTPClient: unixHTTP})
	if err != nil {
		t.Fatalf("ahp.sock dial failed: %v", err)
	}
	defer c2.CloseNow()

	// 3rd concurrent connection exceeds MaxConns=2 -> 503.
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("MaxConns exceeded: err=%v resp=%v, want 503", err, resp)
	}

	// Cancelling ctx cancels BaseContext, closing active connections cleanly.
	if err := stop(); err != nil {
		t.Fatalf("Serve on shutdown: %v", err)
	}
}

// OwnListener prevents a shutting-down Serve from unlinking a newer daemon's
// socket at the same path.
func TestServeDoesNotUnlinkNewerSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	b, err := New(Options{Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	sockDir, err := os.MkdirTemp("", "ahpown")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ahp.sock")

	ctx, cancel := context.WithCancel(t.Context())
	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, b, Endpoint{
			Listen:   "127.0.0.1:0",
			Socket:   sockPath,
			Token:    strings.Repeat("a", 64),
			OnListen: func(addr string) { addrCh <- addr },
		})
	}()
	<-addrCh

	// Simulate a newer daemon replacing ahp.sock before the older one finishes shutdown.
	if err := os.Remove(sockPath); err != nil {
		t.Fatal(err)
	}
	newer, err := transport.Listen(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close()

	cancel()
	<-done

	if _, err := os.Lstat(sockPath); err != nil {
		t.Fatalf("older Serve unlinked newer daemon's socket: %v", err)
	}
}

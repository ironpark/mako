package webproxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func proxyAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func startCanaryHTTP(t *testing.T, tag string, seenAuth *atomic.Value) (*httptest.Server, int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seenAuth != nil {
			seenAuth.Store(r.Header.Get("Proxy-Authorization"))
		}
		if r.URL.Path == "/origin-401" {
			w.Header().Set("WWW-Authenticate", `Basic realm="origin"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "origin-401:"+tag)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "%s|%s|%s", tag, r.Host, r.URL.RequestURI())
	}))
	t.Cleanup(srv.Close)
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return srv, port
}

func dialLocalPort(port int) func(ctx context.Context, nodeID string, reqPort int) (io.ReadWriteCloser, error) {
	return func(ctx context.Context, _ string, reqPort int) (io.ReadWriteCloser, error) {
		if reqPort != port {
			return nil, fmt.Errorf("unexpected port %d (want %d)", reqPort, port)
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
}

func TestProxyAuth407AndNoOriginLeak(t *testing.T) {
	var seenProxyAuth atomic.Value
	_, canaryPort := startCanaryHTTP(t, "node-a", &seenProxyAuth)

	p, err := New(Config{
		NodeID:   "node-a",
		Policy:   PolicyDevBrowser,
		DialNode: dialLocalPort(canaryPort),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	targetURL := fmt.Sprintf("http://%s:%d/hello?x=1", SyntheticHost("node-a"), canaryPort)

	// 1. Missing Proxy-Authorization -> 407 + Proxy-Authenticate: Basic (never 403).
	rawClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p.Addr()}),
		},
	}
	resp, err := rawClient.Get(targetURL)
	if err != nil {
		t.Fatalf("unauth GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("unauth status = %d, want 407", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Proxy-Authenticate"), "Basic ") {
		t.Fatalf("missing Basic Proxy-Authenticate header: %q", resp.Header.Get("Proxy-Authenticate"))
	}

	// 2. Wrong credentials -> 407.
	badClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{
				Scheme: "http",
				Host:   p.Addr(),
				User:   url.UserPassword("wrong", "creds"),
			}),
		},
	}
	resp, err = badClient.Get(targetURL)
	if err != nil {
		t.Fatalf("wrong-auth GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("wrong-auth status = %d, want 407", resp.StatusCode)
	}

	// 3. Valid credentials -> 200 and Proxy-Authorization stripped upstream.
	user, pass := p.Credentials()
	authClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{
				Scheme: "http",
				Host:   p.Addr(),
				User:   url.UserPassword(user, pass),
			}),
		},
	}
	resp, err = authClient.Get(targetURL)
	if err != nil {
		t.Fatalf("auth GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth status = %d, want 200 (body=%s)", resp.StatusCode, body)
	}
	if !strings.HasPrefix(string(body), "node-a|") {
		t.Fatalf("unexpected body %q", body)
	}
	if got, _ := seenProxyAuth.Load().(string); got != "" {
		t.Fatalf("Proxy-Authorization leaked upstream: %q", got)
	}

	// 4. Origin 401 does NOT leak Proxy-Authorization upstream.
	seenProxyAuth.Store("")
	resp, err = authClient.Get(fmt.Sprintf("http://%s:%d/origin-401", SyntheticHost("node-a"), canaryPort))
	if err != nil {
		t.Fatalf("origin-401 GET failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || string(body) != "origin-401:node-a" {
		t.Fatalf("origin-401 got %d %q", resp.StatusCode, body)
	}
	if got, _ := seenProxyAuth.Load().(string); got != "" {
		t.Fatalf("Proxy-Authorization leaked to origin 401: %q", got)
	}
}

func TestProxyCrossNodeAndLiteralLoopbackIsolation(t *testing.T) {
	var localHits atomic.Int32
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		localHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer localSrv.Close()
	_, localPortStr, _ := net.SplitHostPort(localSrv.Listener.Addr().String())
	localPort, _ := strconv.Atoi(localPortStr)

	_, nodeAPort := startCanaryHTTP(t, "canary-A", nil)
	_, nodeBPort := startCanaryHTTP(t, "canary-B", nil)

	// Two proxies for Node A and Node B sharing the same logical port 3000.
	pA, err := New(Config{
		NodeID: "node-A",
		Policy: PolicyDevBrowser,
		DialNode: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			if nodeID != "node-A" || port != 3000 {
				return nil, fmt.Errorf("unexpected dial %s:%d", nodeID, port)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nodeAPort)))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pA.Close()

	pB, err := New(Config{
		NodeID: "node-B",
		Policy: PolicyDevBrowser,
		DialNode: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			if nodeID != "node-B" || port != 3000 {
				return nil, fmt.Errorf("unexpected dial %s:%d", nodeID, port)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nodeBPort)))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pB.Close()

	clientFor := func(p *Server) *http.Client {
		u, pw := p.Credentials()
		return &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: p.Addr(), User: url.UserPassword(u, pw)}),
			},
		}
	}

	// Same logical port 3000 hits distinct nodes via their synthetic hosts.
	respA, err := clientFor(pA).Get(fmt.Sprintf("http://%s:3000/ping", SyntheticHost("node-A")))
	if err != nil {
		t.Fatal(err)
	}
	bodyA, _ := io.ReadAll(respA.Body)
	respA.Body.Close()
	if !strings.HasPrefix(string(bodyA), "canary-A|") {
		t.Fatalf("node-A got %q", bodyA)
	}

	respB, err := clientFor(pB).Get(fmt.Sprintf("http://%s:3000/ping", SyntheticHost("node-B")))
	if err != nil {
		t.Fatal(err)
	}
	bodyB, _ := io.ReadAll(respB.Body)
	respB.Body.Close()
	if !strings.HasPrefix(string(bodyB), "canary-B|") {
		t.Fatalf("node-B got %q", bodyB)
	}

	// Proxy A MUST reject Node B's synthetic host and ALL literal loopback forms.
	blockedHosts := []string{
		SyntheticHost("node-B"),
		"localhost",
		"localhost.",
		"127.0.0.1",
		"127.1",
		"0177.0.0.1",
		"0x7f000001",
		"2130706433",
		"[::1]",
		"0.0.0.0",
	}
	cA := clientFor(pA)
	for _, h := range blockedHosts {
		target := fmt.Sprintf("http://%s:%d/secret", h, localPort)
		resp, err := cA.Get(target)
		if err != nil {
			t.Fatalf("request to %s failed unexpectedly: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("target %s returned %d, want 403", target, resp.StatusCode)
		}
	}
	if localHits.Load() != 0 {
		t.Fatalf("local canary was hit %d times, want 0", localHits.Load())
	}
}

func TestProxyHostHeaderTamperingPinned(t *testing.T) {
	_, canaryPort := startCanaryHTTP(t, "pinned-node", nil)
	p, err := New(Config{
		NodeID:   "node-pin",
		Policy:   PolicyDevBrowser,
		DialNode: dialLocalPort(canaryPort),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Send raw HTTP proxy request with mismatched Host header pointing to localhost.
	conn, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	u, pw := p.Credentials()
	synHost := fmt.Sprintf("%s:%d", SyntheticHost("node-pin"), canaryPort)
	rawReq := fmt.Sprintf("GET http://%s/check HTTP/1.1\r\nHost: localhost:9999\r\nProxy-Authorization: %s\r\nConnection: close\r\n\r\n",
		synHost, proxyAuthHeader(u, pw))
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Upstream must see the pinned synthetic Host, NOT the tampered localhost:9999.
	if want := "pinned-node|" + synHost + "|/check"; string(body) != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

func TestProxyConnectAndFailClosedDisconnect(t *testing.T) {
	// Echo TCP server representing a remote node service.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	var dialCount atomic.Int32
	p, err := New(Config{
		NodeID: "remote-1",
		Policy: PolicyDevBrowser,
		DialNode: func(ctx context.Context, _ string, port int) (io.ReadWriteCloser, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Unauthenticated CONNECT must return 407.
	unauthConn, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(unauthConn, "CONNECT %s:%d HTTP/1.1\r\nHost: %s:%d\r\n\r\n", SyntheticHost("remote-1"), echoPort, SyntheticHost("remote-1"), echoPort)
	unauthResp, err := http.ReadResponse(bufio.NewReader(unauthConn), &http.Request{Method: http.MethodConnect})
	unauthConn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if unauthResp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("unauth CONNECT status = %d, want 407", unauthResp.StatusCode)
	}

	// Authenticated CONNECT succeeds and echoes bytes.
	conn, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u, pw := p.Credentials()
	_, _ = fmt.Fprintf(conn, "CONNECT %s:%d HTTP/1.1\r\nHost: %s:%d\r\nProxy-Authorization: %s\r\n\r\n",
		SyntheticHost("remote-1"), echoPort, SyntheticHost("remote-1"), echoPort, proxyAuthHeader(u, pw))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth CONNECT status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo got %q err=%v", buf, err)
	}

	// Disconnect tears down the active tunnel immediately and blocks new dials.
	dialsBefore := dialCount.Load()
	p.SetDisconnected(true)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, readErr := br.ReadByte()
	if readErr == nil {
		t.Fatal("expected active CONNECT tunnel to close on SetDisconnected(true)")
	}

	conn2, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	_, _ = fmt.Fprintf(conn2, "CONNECT %s:%d HTTP/1.1\r\nHost: %s:%d\r\nProxy-Authorization: %s\r\n\r\n",
		SyntheticHost("remote-1"), echoPort, SyntheticHost("remote-1"), echoPort, proxyAuthHeader(u, pw))
	resp2, err := http.ReadResponse(bufio.NewReader(conn2), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("disconnected CONNECT status = %d, want 502", resp2.StatusCode)
	}
	if dialCount.Load() != dialsBefore {
		t.Fatalf("DialNode was invoked while disconnected (%d -> %d)", dialsBefore, dialCount.Load())
	}
}

func TestProxyWebSocketUpgradeStripsProxyAuth(t *testing.T) {
	// Minimal HTTP 101 WebSocket upgrade server.
	wsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wsLn.Close()
	var sawProxyAuth atomic.Value
	go func() {
		c, err := wsLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		sawProxyAuth.Store(req.Header.Get("Proxy-Authorization"))
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = io.Copy(c, br)
	}()
	wsPort := wsLn.Addr().(*net.TCPAddr).Port

	p, err := New(Config{
		NodeID:   "ws-node",
		Policy:   PolicyDevBrowser,
		DialNode: dialLocalPort(wsPort),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	conn, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	u, pw := p.Credentials()
	synHost := fmt.Sprintf("%s:%d", SyntheticHost("ws-node"), wsPort)
	_, _ = fmt.Fprintf(conn, "GET http://%s/ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nProxy-Authorization: %s\r\n\r\n",
		synHost, synHost, proxyAuthHeader(u, pw))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d, want 101", resp.StatusCode)
	}
	if got, _ := sawProxyAuth.Load().(string); got != "" {
		t.Fatalf("Proxy-Authorization leaked on WS upgrade: %q", got)
	}
	_, _ = io.WriteString(conn, "frame!")
	got := make([]byte, 6)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "frame!" {
		t.Fatalf("ws echo = %q, err=%v", got, err)
	}
}

func TestProxyRestrictedPolicies(t *testing.T) {
	_, allowedPort := startCanaryHTTP(t, "verify-ok", nil)

	var directDials atomic.Int32
	verifyProxy, err := New(Config{
		NodeID:       "agent-node",
		Policy:       PolicyAgentVerify,
		AllowedPorts: map[int]bool{allowedPort: true},
		DialNode:     dialLocalPort(allowedPort),
		DirectDial: func(context.Context, string, string) (net.Conn, error) {
			directDials.Add(1)
			return nil, errors.New("should never direct-dial")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer verifyProxy.Close()

	u, pw := verifyProxy.Credentials()
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: verifyProxy.Addr(), User: url.UserPassword(u, pw)}),
		},
	}

	// Allowed port on bound node succeeds.
	resp, err := cl.Get(fmt.Sprintf("http://%s:%d/app", SyntheticHost("agent-node"), allowedPort))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed port got %d, want 200", resp.StatusCode)
	}

	// Unlisted port on bound node -> 403.
	resp, err = cl.Get(fmt.Sprintf("http://%s:%d/app", SyntheticHost("agent-node"), allowedPort+1))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unlisted port got %d, want 403", resp.StatusCode)
	}

	// External internet -> 403 and zero direct dials.
	resp, err = cl.Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("external host in agent-verify got %d, want 403", resp.StatusCode)
	}
	if directDials.Load() != 0 {
		t.Fatalf("direct dial called %d times under PolicyAgentVerify", directDials.Load())
	}

	// PolicyArtifact default-denies bound node ports too.
	artProxy, err := New(Config{
		NodeID:   "agent-node",
		Policy:   PolicyArtifact,
		DialNode: dialLocalPort(allowedPort),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer artProxy.Close()
	au, ap := artProxy.Credentials()
	artClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: artProxy.Addr(), User: url.UserPassword(au, ap)}),
		},
	}
	resp, err = artClient.Get(fmt.Sprintf("http://%s:%d/", SyntheticHost("agent-node"), allowedPort))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("artifact default-deny got %d, want 403", resp.StatusCode)
	}
}

func TestNodeSlugAndSyntheticHostProperty(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		nodeA := t.Draw("nodeA", gen.String())
		nodeB := t.Draw("nodeB", gen.String())
		port := t.Draw("port", gen.IntRange(1, 65535))

		hostA := SyntheticHost(nodeA)
		if !IsSyntheticHost(hostA) {
			t.Fatalf("SyntheticHost(%q) = %q failed IsSyntheticHost", nodeA, hostA)
		}
		if IsLiteralLoopback(hostA) {
			t.Fatalf("SyntheticHost(%q) = %q reported as literal loopback", nodeA, hostA)
		}
		label := strings.TrimSuffix(hostA, ".localhost")
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			t.Fatalf("invalid DNS label %q for %q", label, nodeA)
		}
		if strings.TrimSpace(nodeA) != strings.TrimSpace(nodeB) && hostA == SyntheticHost(nodeB) {
			t.Fatalf("collision: %q and %q both mapped to %q", nodeA, nodeB, hostA)
		}

		// MapToSynthetic must be idempotent on loopback URLs.
		raw := fmt.Sprintf("http://localhost:%d/path?ok=1", port)
		m1, rew1, err := MapToSynthetic(raw, nodeA)
		if err != nil || !rew1 {
			t.Fatalf("MapToSynthetic(%q, %q) = %q, %v, %v", raw, nodeA, m1, rew1, err)
		}
		m2, rew2, err := MapToSynthetic(m1, nodeA)
		if err != nil || rew2 || m2 != m1 {
			t.Fatalf("MapToSynthetic not idempotent: %q -> %q (%v, %v)", m1, m2, rew2, err)
		}
	}, homun.WithPropID("webproxy_synthetic_host"))
}

func TestSanitizeURLForPersistenceProperty(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		scheme := t.Draw("scheme", gen.OneOf("http", "https"))
		host := t.Draw("host", gen.OneOf("example.com", "localhost:3000", SyntheticHost("dev-box")+":8080"))
		user := t.Draw("user", gen.StringAlphaNum(1, 12))
		pass := t.Draw("pass", gen.StringAlphaNum(1, 12))
		sensKey := t.Draw("sensKey", gen.OneOf(
			"token", "access_token", "refresh_token", "id_token", "api_key", "apikey",
			"secret", "password", "code", "state", "x-amz-security-token", "auth_token",
		))
		sensVal := "SECRET_" + strconv.Itoa(t.Draw("sensNum", gen.IntRange(1000, 9999)))
		safeVal := strconv.Itoa(t.Draw("page", gen.IntRange(1, 99)))

		u := &url.URL{
			Scheme: scheme,
			User:   url.UserPassword(user, pass),
			Host:   host,
			Path:   "/dashboard",
			RawQuery: url.Values{
				"page":  {safeVal},
				sensKey: {sensVal},
			}.Encode(),
			Fragment: url.Values{
				"access_token": {sensVal},
			}.Encode(),
		}
		clean, ok := SanitizeURLForPersistence(u.String())
		if !ok {
			t.Fatalf("expected valid http(s) URL to sanitize: %q", u.String())
		}
		parsed, err := url.Parse(clean)
		if err != nil {
			t.Fatalf("sanitized URL %q did not parse: %v", clean, err)
		}
		if parsed.User != nil {
			t.Fatalf("userinfo survived sanitization in %q", clean)
		}
		if parsed.Query().Get(sensKey) != "" {
			t.Fatalf("sensitive query key %q survived in %q", sensKey, clean)
		}
		if parsed.Query().Get("page") != safeVal {
			t.Fatalf("safe query param lost: got %q, want %q", parsed.Query().Get("page"), safeVal)
		}
		if strings.Contains(clean, sensVal) {
			t.Fatalf("sensitive value %q leaked in %q", sensVal, clean)
		}
	}, homun.WithPropID("webproxy_sanitize_url"))
}

func FuzzSanitizeURLForPersistence(f *testing.F) {
	f.Add("https://user:pass@example.com/a?token=abc&page=1#access_token=xyz")
	f.Add("javascript:alert(1)")
	f.Add("file:///etc/passwd")
	f.Add("http://localhost:3000/?api_key=123&x-amz-signature=sig")
	f.Fuzz(func(t *testing.T, raw string) {
		clean, ok := SanitizeURLForPersistence(raw)
		if !ok {
			return
		}
		u, err := url.Parse(clean)
		if err != nil {
			t.Fatalf("SanitizeURLForPersistence produced unparseable URL %q: %v", clean, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			t.Fatalf("non-http(s) scheme survived: %q", clean)
		}
		if u.User != nil {
			t.Fatalf("userinfo survived: %q", clean)
		}
		for k := range u.Query() {
			if isSensitiveParam(k) {
				t.Fatalf("sensitive query param %q survived in %q", k, clean)
			}
		}
	})
}

func FuzzMapToSynthetic(f *testing.F) {
	f.Add("http://localhost:3000/app", "node-1")
	f.Add("http://127.0.0.1:8080", "ssh:devbox")
	f.Add("http://[::1]:5173/test", "NODE_UPPER")
	f.Add("https://example.com/docs", "node-1")
	f.Fuzz(func(t *testing.T, raw, nodeID string) {
		mapped, _, err := MapToSynthetic(raw, nodeID)
		if err != nil {
			return
		}
		if mapped == "" {
			t.Fatalf("empty mapped URL without error for %q", raw)
		}
	})
}

func FuzzNormalizeAddressInput(f *testing.F) {
	f.Add("localhost:3000")
	f.Add("example.com/docs")
	f.Add("https://example.com")
	f.Add("javascript:alert(1)")
	f.Add("file:///tmp/a")
	f.Fuzz(func(t *testing.T, raw string) {
		out, err := NormalizeAddressInput(raw)
		if err != nil {
			return
		}
		u, perr := url.Parse(out)
		if perr != nil {
			t.Fatalf("NormalizeAddressInput produced unparseable %q: %v", out, perr)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			t.Fatalf("NormalizeAddressInput allowed scheme %q in %q", u.Scheme, out)
		}
	})
}

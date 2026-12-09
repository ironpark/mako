package acpbridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/corewire"
)

func startTestACPEndpoint(t *testing.T, transport string) string {
	t.Helper()
	acpSrv := acphttp.NewServer(func(ctx context.Context, tr acpgo.Transport) error {
		conn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			return &replayV2Agent{conn: c}
		}, tr)
		return conn.Start(ctx)
	})
	srv := httptest.NewServer(acpSrv)
	t.Cleanup(func() {
		acpSrv.Close()
		srv.CloseClientConnections()
		srv.Close()
	})
	if transport == agentspec.ACPTransportWS {
		return "ws" + strings.TrimPrefix(srv.URL, "http")
	}
	return srv.URL
}

func TestLoopbackACPEndpointTransportNoRedirectOrProxy(t *testing.T) {
	var elsewhere atomic.Int64
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere.Add(1)
		http.Error(w, "not here", http.StatusTeapot)
	}))
	t.Cleanup(away.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	// WebSocket loopback redirect refusal.
	wsRedirect := "ws" + strings.TrimPrefix(redirecting.URL, "http")
	if _, err := dialACPEndpoint(t.Context(), corewire.ACPMeta{Transport: "acpws", Endpoint: wsRedirect}); err == nil {
		t.Fatal("dialing a redirecting loopback WebSocket endpoint succeeded")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the WebSocket client followed the redirect %d times", n)
	}

	// Proxy bypass on loopback HTTP and WebSocket endpoints.
	var proxyHits atomic.Int64
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy should never be used", http.StatusTeapot)
	}))
	t.Cleanup(trapProxy.Close)
	t.Setenv("HTTP_PROXY", trapProxy.URL)
	t.Setenv("http_proxy", trapProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	wsURL := startTestACPEndpoint(t, agentspec.ACPTransportWS)
	tr, err := dialACPEndpoint(t.Context(), corewire.ACPMeta{Transport: "acpws", Endpoint: wsURL})
	if err != nil {
		t.Fatalf("dial loopback WS with HTTP_PROXY set: %v", err)
	}
	_ = tr.Close()
	if n := proxyHits.Load(); n != 0 {
		t.Fatalf("loopback WS dial hit HTTP_PROXY %d times", n)
	}

	for _, endpoint := range []string{"http://127.0.0.1:9/acp", "ws://[::1]:9/acp"} {
		c := acpEndpointClient(endpoint)
		if c == nil || c.CheckRedirect == nil {
			t.Fatalf("%s: client %+v follows redirects", endpoint, c)
		}
		if tr, ok := c.Transport.(*http.Transport); !ok || tr.Proxy != nil {
			t.Fatalf("%s: client transport %+v may use a proxy", endpoint, c.Transport)
		}
	}
	if c := acpEndpointClient("https://agents.example/acp"); c != nil {
		t.Fatalf("an endpoint elsewhere got the loopback client: %+v", c)
	}
}

// Hardening #1 (§6.2): local --mode exec endpoints enforce a no-proxy,
// no-redirect, loopback-verified HTTP/WS client even when "localhost" is
// advertised, and normalize "localhost" to the verified literal loopback IP.
func TestLocalExecACPEndpointLoopbackHardening(t *testing.T) {
	var proxyHits, redirectHits atomic.Int64
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy trap", http.StatusTeapot)
	}))
	t.Cleanup(trapProxy.Close)
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		http.Error(w, "redirect trap", http.StatusTeapot)
	}))
	t.Cleanup(away.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	t.Setenv("HTTP_PROXY", trapProxy.URL)
	t.Setenv("http_proxy", trapProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// 1. Local HTTP endpoint advertised as "localhost": bypasses proxy,
	// normalizes m.Endpoint to a literal loopback IP, and refuses redirects.
	httpURL := startTestACPEndpoint(t, agentspec.ACPTransportHTTP)
	httpLocalhost := strings.Replace(httpURL, "127.0.0.1", "localhost", 1)
	httpMeta := corewire.ACPMeta{Transport: "acphttp", Endpoint: httpLocalhost}
	tr, err := dialLocalACPEndpoint(t.Context(), &httpMeta, nil)
	if err != nil {
		t.Fatalf("dialLocalACPEndpoint(http localhost): %v", err)
	}
	_ = tr.Close()
	if !agentspec.LoopbackURL(httpMeta.Endpoint) {
		t.Fatalf("http localhost endpoint was not normalized to literal loopback IP: %q", httpMeta.Endpoint)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("local HTTP dial hit HTTP_PROXY %d times", proxyHits.Load())
	}

	// Local HTTP endpoint responding with 307 redirect must fail and never hit away.
	redirLocalhost := strings.Replace(redirecting.URL, "127.0.0.1", "localhost", 1)
	redirMeta := corewire.ACPMeta{Transport: "acphttp", Endpoint: redirLocalhost}
	rtr, err := dialLocalACPEndpoint(t.Context(), &redirMeta, nil)
	if err != nil {
		t.Fatalf("dialLocalACPEndpoint(redirecting http): %v", err)
	}
	defer rtr.Close()
	if err := rtr.WriteMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)); err == nil {
		t.Fatal("local HTTP transport followed 307 redirect")
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("local HTTP transport hit redirect target %d times", redirectHits.Load())
	}

	// 2. Local WebSocket endpoint advertised as "localhost": bypasses proxy,
	// normalizes m.Endpoint to a literal loopback IP, and rejects 3xx upgrade.
	wsURL := startTestACPEndpoint(t, agentspec.ACPTransportWS)
	wsLocalhost := strings.Replace(wsURL, "127.0.0.1", "localhost", 1)
	wsMeta := corewire.ACPMeta{Transport: "acpws", Endpoint: wsLocalhost}
	wstr, err := dialLocalACPEndpoint(t.Context(), &wsMeta, nil)
	if err != nil {
		t.Fatalf("dialLocalACPEndpoint(ws localhost): %v", err)
	}
	_ = wstr.Close()
	if !agentspec.LoopbackURL(wsMeta.Endpoint) {
		t.Fatalf("ws localhost endpoint was not normalized to literal loopback IP: %q", wsMeta.Endpoint)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("local WS dial hit HTTP_PROXY %d times", proxyHits.Load())
	}

	wsRedirLocalhost := "ws" + strings.TrimPrefix(redirLocalhost, "http")
	wsRedirMeta := corewire.ACPMeta{Transport: "acpws", Endpoint: wsRedirLocalhost}
	if _, err := dialLocalACPEndpoint(t.Context(), &wsRedirMeta, nil); err == nil {
		t.Fatal("local WS dial followed 307 upgrade redirect")
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("local WS dial hit redirect target %d times", redirectHits.Load())
	}

	// 3. loopbackDialControl rejects non-loopback remote IPs before connect.
	for _, bad := range []string{"192.0.2.1:80", "10.0.0.1:8080", "0.0.0.0:80", "[2001:db8::1]:80", "not-an-addr"} {
		if err := loopbackDialControl("tcp", bad, nil); !errors.Is(err, errACPNonLoopback) {
			t.Errorf("loopbackDialControl(%q) = %v, want errACPNonLoopback", bad, err)
		}
	}
	for _, good := range []string{"127.0.0.1:8080", "127.8.9.10:443", "[::1]:8080", "[::ffff:127.0.0.1]:8080"} {
		if err := loopbackDialControl("tcp", good, nil); err != nil {
			t.Errorf("loopbackDialControl(%q) = %v, want nil", good, err)
		}
	}

	// 4. AdvertisedEndpoint accepts normalized literal loopback IP when
	// configured with localhost:0 (for reattach validation) and preserves
	// literal loopback IP when configured with 127.0.0.1:0.
	cfgLocalhost, _ := url.Parse("http://localhost:0/acp")
	if got := AdvertisedEndpoint("http://127.0.0.1:4321/acp", "acphttp", cfgLocalhost); got != "http://127.0.0.1:4321/acp" {
		t.Fatalf("AdvertisedEndpoint(127.0.0.1 vs localhost:0) = %q", got)
	}
	cfgIP, _ := url.Parse("http://127.0.0.1:0/acp")
	if got := AdvertisedEndpoint("http://localhost:4321/acp", "acphttp", cfgIP); got != "http://127.0.0.1:4321/acp" {
		t.Fatalf("AdvertisedEndpoint(localhost vs 127.0.0.1:0) = %q", got)
	}

	// 5. Relative unix / unix-http endpoints are rejected fail-closed by dialers too.
	for _, transport := range []string{"unix", "unix-http"} {
		for _, bad := range []string{"../acp.sock", "rel.sock", "unix://../acp.sock"} {
			if _, err := dialACPEndpoint(t.Context(), corewire.ACPMeta{Transport: transport, Endpoint: bad}); err == nil {
				t.Errorf("dialACPEndpoint(%s %q) = nil, want error", transport, bad)
			}
			m := corewire.ACPMeta{Transport: transport, Endpoint: bad}
			if _, err := dialLocalACPEndpoint(t.Context(), &m, nil); err == nil {
				t.Errorf("dialLocalACPEndpoint(%s %q) = nil, want error", transport, bad)
			}
		}
	}
}

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOpenEnvAllShellsAndOffline(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir()) // no daemon running in this home

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--env"}, `export BROWSER="mako open"`},
		{[]string{"--env", "--shell", "sh"}, `export BROWSER="mako open"`},
		{[]string{"--env", "--shell", "zsh"}, `export BROWSER="mako open"`},
		{[]string{"--env", "--shell", "fish"}, `set -gx BROWSER "mako open"`},
		{[]string{"--env", "--shell", "pwsh"}, `$env:BROWSER = "mako open"`},
	}
	for _, tc := range cases {
		if !openIsOfflineArgs(tc.args) {
			t.Fatalf("expected openIsOfflineArgs(%v) = true", tc.args)
		}
		var out, errBuf bytes.Buffer
		if err := openOfflineCmd(tc.args, &out, &errBuf); err != nil {
			t.Fatalf("openOfflineCmd(%v): %v", tc.args, err)
		}
		if got := strings.TrimSpace(out.String()); got != tc.want {
			t.Errorf("openOfflineCmd(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}

	var out, errBuf bytes.Buffer
	if err := openOfflineCmd([]string{"--env", "--shell", "csh"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unsupported shell")
	}
}

func TestClassifyOpenTarget(t *testing.T) {
	nodes := []*protocol.Node{
		{Id: "node-local-1111", Name: "laptop"},
		{Id: "node-remote-2222", Name: "prod"},
	}
	load := func() ([]*protocol.Node, error) { return nodes, nil }

	cases := []struct {
		raw      string
		wantKind string
		wantNode string
		wantVal  string
	}{
		{"https://github.com/login/oauth", protocol.OpenKindURL, "", "https://github.com/login/oauth"},
		{"http://localhost:3000/callback?code=1", protocol.OpenKindURL, "", "http://localhost:3000/callback?code=1"},
		{"mailto:ops@example.com", protocol.OpenKindURL, "", "mailto:ops@example.com"},
		{"./report.pdf", protocol.OpenKindFile, "", "./report.pdf"},
		{`C:\Users\alice\report.pdf`, protocol.OpenKindFile, "", `C:\Users\alice\report.pdf`},
		{"prod:/var/log/app.html", protocol.OpenKindFile, "node-remote-2222", "/var/log/app.html"},
		{"prod:~/artifacts/out.pdf", protocol.OpenKindFile, "node-remote-2222", "~/artifacts/out.pdf"},
	}
	for _, tc := range cases {
		got, err := classifyOpenTarget(tc.raw, "node-local-1111", load)
		if err != nil {
			t.Fatalf("classifyOpenTarget(%q): %v", tc.raw, err)
		}
		if got.kind != tc.wantKind || got.nodeID != tc.wantNode || got.value != tc.wantVal {
			t.Errorf("classifyOpenTarget(%q) = %+v, want kind=%q node=%q val=%q",
				tc.raw, got, tc.wantKind, tc.wantNode, tc.wantVal)
		}
	}
}

func TestOpenRemoteBrowserForwardingAndLocalhostAutoTunnelEndToEnd(t *testing.T) {
	server := startLinkedMeshNode(t, "remote-srv", nil)
	laptop := startLinkedMeshNode(t, "client-mac", server.client.Node().DialAddrs())
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, server, laptop)
	waitMeshReachable(t, ctx, laptop, server.nodeID)

	// Start a real HTTP server representing the remote node's OAuth callback listener.
	oauthLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	remotePort := oauthLn.Addr().(*net.TCPAddr).Port
	httpSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "remote-oauth-ok:%s?%s", r.URL.Path, r.URL.RawQuery)
		}),
	}
	go func() { _ = httpSrv.Serve(oauthLn) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	httpClient := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	// Occupy remotePort on the local test machine as well (since both daemons run
	// on the same test host, oauthLn already holds 127.0.0.1:remotePort!). That
	// exercises automatic port rewrite fallback while tunneling through Mako's
	// protocol.TypeTunnel stream across the two linked daemons!
	type openedEvent struct {
		target string
		body   string
		err    error
	}
	openedCh := make(chan openedEvent, 4)
	listenReady := make(chan struct{})
	listenCtx, stopListen := context.WithCancel(ctx)
	defer stopListen()

	listenDone := make(chan error, 1)
	go func() {
		var lOut, lErr bytes.Buffer
		listenDone <- runOpen(listenCtx, laptop.client, openOptions{
			tempRoot: t.TempDir(),
			onListenReady: func() {
				close(listenReady)
			},
			opener: func(_ context.Context, target string) error {
				ev := openedEvent{target: target}
				if strings.HasPrefix(target, "http://") {
					resp, gerr := httpClient.Get(target)
					if gerr != nil {
						ev.err = gerr
					} else {
						b, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						ev.body = string(b)
					}
				}
				openedCh <- ev
				return nil
			},
		}, []string{"--listen", "--session", "sess-oauth-99"}, &lOut, &lErr)
	}()

	select {
	case <-listenReady:
	case <-ctx.Done():
		t.Fatal("mako open --listen did not become ready")
	}

	// 1. Simulate `$BROWSER` (`mako open <localhost-oauth-url>`) inside remote session on `server`.
	remoteOAuthURL := fmt.Sprintf("http://localhost:%d/oauth/callback?code=mako99&state=xyz", remotePort)
	var sOut, sErr bytes.Buffer
	headless := false
	err = runOpen(ctx, server.client, openOptions{
		hasDesktop: &headless,
		getenv: func(k string) string {
			if k == "AGENT_MAKO_SESSION" {
				return "sess-oauth-99"
			}
			return ""
		},
		opener: func(context.Context, string) error {
			t.Error("server opener must NOT be called when forwarded to watching client")
			return nil
		},
	}, []string{"--json", remoteOAuthURL}, &sOut, &sErr)
	if err != nil {
		t.Fatalf("remote session mako open failed: %v (stderr=%s)", err, sErr.String())
	}
	if !strings.Contains(sOut.String(), `"forwarded_to_client"`) {
		t.Fatalf("expected forwarded_to_client JSON report, got:\n%s", sOut.String())
	}

	select {
	case got := <-openedCh:
		if got.err != nil {
			t.Fatalf("HTTP GET through auto-forwarded localhost tunnel (%s) failed: %v", got.target, got.err)
		}
		if got.body != "remote-oauth-ok:/oauth/callback?code=mako99&state=xyz" {
			t.Fatalf("auto-tunneled HTTP body = %q", got.body)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for laptop listener to open & tunnel remote OAuth URL")
	}

	stopListen()
	if lerr := <-listenDone; lerr != nil {
		t.Fatalf("listen exited with error: %v", lerr)
	}

	// 2. Standalone `mako open --node remote-srv --tunnel-timeout 120ms http://localhost:<port>/standalone?ok=1`
	// keeps the tunnel alive until idle timeout expires after the HTTP request finishes.
	standaloneURL := fmt.Sprintf("http://localhost:%d/standalone?ok=1", remotePort)
	var gotStandaloneBody string
	var stOut, stErr bytes.Buffer
	err = runOpen(ctx, laptop.client, openOptions{
		checkPeriod: 20 * time.Millisecond,
		opener: func(_ context.Context, target string) error {
			resp, gerr := httpClient.Get(target)
			if gerr != nil {
				return gerr
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			gotStandaloneBody = string(b)
			return nil
		},
	}, []string{"--node", "remote-srv", "--tunnel-timeout", "120ms", standaloneURL}, &stOut, &stErr)
	if err != nil {
		t.Fatalf("standalone mako open --node failed: %v", err)
	}
	if gotStandaloneBody != "remote-oauth-ok:/standalone?ok=1" {
		t.Fatalf("standalone auto-tunneled HTTP body = %q", gotStandaloneBody)
	}
}

func TestOpenRemoteFileDirectAndForwardedAcrossMesh(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", fakeHome)
	}

	server := startLinkedMeshNode(t, "artifact-srv", nil)
	laptop := startLinkedMeshNode(t, "dev-laptop", server.client.Node().DialAddrs())
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, server, laptop)
	waitMeshReachable(t, ctx, laptop, server.nodeID)

	docsDir := filepath.Join(fakeHome, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pdfBytes := bytes.Repeat([]byte("%PDF-1.7-chunked-content\n"), 80) // 2000 bytes
	remotePDF := filepath.Join(docsDir, "design.pdf")
	if err := os.WriteFile(remotePDF, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	tempRoot := t.TempDir()

	// 1. Direct `mako open artifact-srv:~/docs/design.pdf` on laptop.
	var openedDirect string
	var out, errBuf bytes.Buffer
	err := runOpen(ctx, laptop.client, openOptions{
		tempRoot:  tempRoot,
		chunkSize: 300, // multi-chunk ReadFile(raw=true)
		opener: func(_ context.Context, target string) error {
			openedDirect = target
			return nil
		},
	}, []string{"artifact-srv:~/docs/design.pdf"}, &out, &errBuf)
	if err != nil {
		t.Fatalf("direct remote file open: %v", err)
	}
	if filepath.Base(openedDirect) != "design.pdf" {
		t.Fatalf("staged filename = %q, want design.pdf", filepath.Base(openedDirect))
	}
	gotBytes, err := os.ReadFile(openedDirect)
	if err != nil || !bytes.Equal(gotBytes, pdfBytes) {
		t.Fatalf("staged file bytes mismatch (err=%v, len=%d)", err, len(gotBytes))
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(openedDirect))
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("staged temp dir mode = %04o, want 0700", perm)
		}
	}

	// 2. Inside remote session: `mako open ./report.html` forwards to listening client,
	// which downloads into 0700 temp dir preserving base filename and opens locally.
	remoteWork := t.TempDir()
	htmlBytes := []byte("<html><body>coverage 98%</body></html>")
	if err := os.WriteFile(filepath.Join(remoteWork, "report.html"), htmlBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		forwardedLocal string
	)
	forwardedDone := make(chan struct{})
	listenReady := make(chan struct{})
	listenCtx, stopListen := context.WithCancel(ctx)
	defer stopListen()
	go func() {
		var lOut, lErr bytes.Buffer
		_ = runOpen(listenCtx, laptop.client, openOptions{
			tempRoot:  tempRoot,
			chunkSize: 16,
			onListenReady: func() {
				close(listenReady)
			},
			opener: func(_ context.Context, target string) error {
				mu.Lock()
				forwardedLocal = target
				mu.Unlock()
				close(forwardedDone)
				return nil
			},
		}, []string{"--listen"}, &lOut, &lErr)
	}()

	select {
	case <-listenReady:
	case <-ctx.Done():
		t.Fatal("listener did not become ready")
	}

	headless := false
	if err := runOpen(ctx, server.client, openOptions{
		cwd:        remoteWork,
		hasDesktop: &headless,
		getenv: func(k string) string {
			if k == "MAKO_SESSION" {
				return "sess-build"
			}
			return ""
		},
	}, []string{"./report.html"}, &out, &errBuf); err != nil {
		t.Fatalf("remote session relative file open: %v", err)
	}

	select {
	case <-forwardedDone:
	case <-ctx.Done():
		t.Fatal("laptop listener did not open forwarded remote file")
	}
	stopListen()

	mu.Lock()
	stagedHTML := forwardedLocal
	mu.Unlock()
	if filepath.Base(stagedHTML) != "report.html" {
		t.Fatalf("forwarded staged filename = %q, want report.html", filepath.Base(stagedHTML))
	}
	gotHTML, err := os.ReadFile(stagedHTML)
	if err != nil || !bytes.Equal(gotHTML, htmlBytes) {
		t.Fatalf("forwarded staged HTML mismatch (err=%v, got=%q)", err, gotHTML)
	}
}

func TestOpenHeadlessErrorWhenNoWatcherConnected(t *testing.T) {
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	headless := false
	var out, errBuf bytes.Buffer
	err := runOpen(ctx, c, openOptions{
		hasDesktop: &headless,
		getenv:     func(string) string { return "" },
		opener: func(context.Context, string) error {
			t.Fatal("opener must not run when hasDesktop=false")
			return nil
		},
	}, []string{"https://example.com"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "no connected Mako client") {
		t.Fatalf("expected actionable headless error, got %v", err)
	}

	// With local desktop available, falls back to local opener cleanly.
	hasGUI := true
	var opened string
	err = runOpen(ctx, c, openOptions{
		hasDesktop: &hasGUI,
		getenv:     func(string) string { return "" },
		opener: func(_ context.Context, target string) error {
			opened = target
			return nil
		},
	}, []string{"https://example.com/local"}, &out, &errBuf)
	if err != nil {
		t.Fatalf("desktop fallback open: %v", err)
	}
	if opened != "https://example.com/local" {
		t.Fatalf("opened = %q, want https://example.com/local", opened)
	}
}

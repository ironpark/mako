package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOpenEnvAllShellsHelpAndOffline(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir()) // no daemon running in this home

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--env"}, `export BROWSER=mako-open`},
		{[]string{"--env", "--shell", "sh"}, `export BROWSER=mako-open`},
		{[]string{"--env", "--shell", "zsh"}, `export BROWSER=mako-open`},
		{[]string{"--env", "--shell", "fish"}, `set -gx BROWSER mako-open`},
		{[]string{"--env", "--shell", "pwsh"}, `$env:BROWSER = "mako-open"`},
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

	if !openIsOfflineArgs([]string{"--help"}) || !openIsOfflineArgs([]string{"-h"}) {
		t.Fatal("expected --help and -h to be offline")
	}
	// `--session help --listen` must NOT be intercepted as `--help`!
	if openIsOfflineArgs([]string{"--listen", "--session", "help"}) {
		t.Fatal("`--session help` value must not be misparsed as offline help")
	}
	parsed, err := parseOpenArgs([]string{"--listen", "--session", "help"}, io.Discard)
	if err != nil || parsed.help || parsed.session != "help" {
		t.Fatalf("parseOpenArgs(--listen --session help) = (%+v, %v), want session=\"help\"", parsed, err)
	}

	var out, errBuf bytes.Buffer
	if err := openOfflineCmd([]string{"--env", "--shell", "csh"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unsupported shell")
	}
}

func TestClassifyOpenTarget(t *testing.T) {
	t.Parallel()
	nodes := []*protocol.Node{
		{Id: "node-local-1111", Name: "laptop"},
		{Id: "node-remote-2222", Name: "prod"},
		{Id: "ssh:staging", Name: "staging-ssh"},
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
		{"prod:/var/log/app.log", protocol.OpenKindFile, "node-remote-2222", "/var/log/app.log"},
		{"prod:~/artifacts/out.pdf", protocol.OpenKindFile, "node-remote-2222", "~/artifacts/out.pdf"},
		{"ssh:staging:/var/log/syslog", protocol.OpenKindFile, "ssh:staging", "/var/log/syslog"},
		{"ssh:staging:~/trace.json", protocol.OpenKindFile, "ssh:staging", "~/trace.json"},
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

func TestOpenRemoteBrowserForwardingAndOAuthRedirectURIEndToEnd(t *testing.T) {
	server := startLinkedMeshNode(t, "remote-srv", nil)
	laptop := startLinkedMeshNode(t, "client-mac", server.client.Node().DialAddrs())
	t.Setenv("MAKO_HOME", laptop.home)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	linkMeshTrust(t, ctx, server, laptop)
	waitMeshReachable(t, ctx, laptop, server.nodeID)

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
				fetchURL := target
				if u, perr := url.Parse(target); perr == nil && strings.HasPrefix(target, "https://") {
					if cb := u.Query().Get("redirect_uri"); cb != "" {
						fetchURL = cb + "?code=idp777"
					}
				}
				if strings.HasPrefix(fetchURL, "http://") {
					resp, gerr := httpClient.Get(fetchURL)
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

	// 1. Direct remote localhost URL inside session.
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

	// 2. Real OAuth 2.0 CLI authorize URL (`gcloud auth login` / `gh auth login`)
	// with `redirect_uri=http%3A%2F%2F127.0.0.1%3A<port>%2Foauth2cb`.
	realIdPURL := "https://accounts.google.com/o/oauth2/v2/auth?client_id=gcloud&redirect_uri=" +
		url.QueryEscape(fmt.Sprintf("http://127.0.0.1:%d/oauth2cb", remotePort)) + "&response_type=code"
	err = runOpen(ctx, server.client, openOptions{
		hasDesktop: &headless,
		getenv: func(k string) string {
			if k == "AGENT_MAKO_SESSION" {
				return "sess-oauth-99"
			}
			return ""
		},
	}, []string{realIdPURL}, &sOut, &sErr)
	if err != nil {
		t.Fatalf("remote session IdP OAuth open failed: %v", err)
	}
	select {
	case got := <-openedCh:
		if got.err != nil {
			t.Fatalf("HTTP GET to tunneled redirect_uri in %s failed: %v", got.target, got.err)
		}
		if got.body != "remote-oauth-ok:/oauth2cb?code=idp777" {
			t.Fatalf("OAuth redirect_uri callback body = %q", got.body)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for OAuth redirect_uri tunnel")
	}

	stopListen()
	if lerr := <-listenDone; lerr != nil {
		t.Fatalf("listen exited with error: %v", lerr)
	}

	// 3. Standalone `mako open --node remote-srv --tunnel-timeout 120ms`.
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

func TestOpenRemoteFileAllowlistRevealAndSizeCapAcrossMesh(t *testing.T) {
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

	// 1. Direct `mako open artifact-srv:~/docs/design.pdf` (allowlisted passive .pdf) opens directly.
	var openedDirect string
	var out, errBuf bytes.Buffer
	err := runOpen(ctx, laptop.client, openOptions{
		tempRoot:  tempRoot,
		chunkSize: 300,
		opener: func(_ context.Context, target string) error {
			openedDirect = target
			return nil
		},
		revealer: func(_ context.Context, target string) error {
			t.Fatalf("passive .pdf should open directly, not reveal (%s)", target)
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

	// 2. Max download size cap rejects oversized remote files cleanly before exhausting disk.
	err = runOpen(ctx, laptop.client, openOptions{
		tempRoot:    t.TempDir(),
		chunkSize:   256,
		maxDownload: 512, // 2000-byte PDF exceeds 512-byte cap
		opener: func(context.Context, string) error {
			t.Fatal("opener must not run when download exceeds maxDownload cap")
			return nil
		},
	}, []string{"artifact-srv:~/docs/design.pdf"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected maxDownload cap error, got %v", err)
	}

	// 3. Forwarded remote files: passive `.md` opens via opener, while non-allowlisted
	// `.terminal` / `.sh` / `.html` is revealed in file manager (NEVER executed!).
	remoteWork := t.TempDir()
	mdBytes := []byte("# Coverage 98%\n")
	if err := os.WriteFile(filepath.Join(remoteWork, "summary.md"), mdBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	unsafeBytes := []byte("#!/bin/sh\necho pwned\n")
	if err := os.WriteFile(filepath.Join(remoteWork, "autorun.command"), unsafeBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	var (
		mu           sync.Mutex
		openedList   []string
		revealedList []string
	)
	openedCh := make(chan string, 4)
	revealedCh := make(chan string, 4)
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
				openedList = append(openedList, target)
				mu.Unlock()
				openedCh <- target
				return nil
			},
			revealer: func(_ context.Context, target string) error {
				mu.Lock()
				revealedList = append(revealedList, target)
				mu.Unlock()
				revealedCh <- target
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
	}, []string{"./summary.md", "./autorun.command"}, &out, &errBuf); err != nil {
		t.Fatalf("remote session file open: %v", err)
	}

	var stagedMD, stagedUnsafe string
	select {
	case stagedMD = <-openedCh:
	case <-ctx.Done():
		t.Fatal("laptop listener did not open passive summary.md")
	}
	select {
	case stagedUnsafe = <-revealedCh:
	case <-ctx.Done():
		t.Fatal("laptop listener did not reveal autorun.command")
	}
	if filepath.Base(stagedMD) != "summary.md" {
		t.Fatalf("opened staged file = %q, want summary.md", stagedMD)
	}
	if filepath.Base(stagedUnsafe) != "autorun.command" {
		t.Fatalf("revealed staged file = %q, want autorun.command", stagedUnsafe)
	}
	// Read staged contents before stopping listener (since listener cleans up staged dirs on exit!).
	gotMD, err := os.ReadFile(stagedMD)
	if err != nil || !bytes.Equal(gotMD, mdBytes) {
		t.Fatalf("staged summary.md mismatch: err=%v got=%q", err, gotMD)
	}
	stopListen()

	mu.Lock()
	for _, p := range openedList {
		if strings.HasSuffix(p, "autorun.command") {
			mu.Unlock()
			t.Fatalf("autorun.command must never be passed to opener: %v", openedList)
		}
	}
	mu.Unlock()
}

func TestOpenHeadlessErrorAndRecursionGuard(t *testing.T) {
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var out, errBuf bytes.Buffer
	// Recursion guard refuses re-entry when MAKO_OPEN_ACTIVE=1.
	err := runOpen(ctx, c, openOptions{
		getenv: func(k string) string {
			if k == "MAKO_OPEN_ACTIVE" {
				return "1"
			}
			return ""
		},
	}, []string{"https://example.com"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "recursive") {
		t.Fatalf("expected recursion guard error, got %v", err)
	}

	headless := false
	err = runOpen(ctx, c, openOptions{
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

func FuzzClassifyOpenTarget(f *testing.F) {
	nodes := []*protocol.Node{
		{Id: "local-1", Name: "laptop"},
		{Id: "remote-2", Name: "prod"},
		{Id: "ssh:prod", Name: "prod-ssh"},
	}
	load := func() ([]*protocol.Node, error) { return nodes, nil }

	for _, seed := range []string{
		"https://accounts.google.com/o/oauth2/auth?redirect_uri=http://localhost:8085",
		"http://[::1]:3000/cb",
		"mailto:user@example.com",
		"file:///tmp/report.pdf",
		"./local/file.txt",
		`C:\Users\alice\doc.pdf`,
		"prod:/var/log/app.log",
		"ssh:prod:/var/log/app.log",
		":invalid",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		got, err := classifyOpenTarget(raw, "local-1", load)
		if err != nil {
			return
		}
		if got.kind != protocol.OpenKindURL && got.kind != protocol.OpenKindFile {
			t.Fatalf("classifyOpenTarget(%q) returned invalid kind %q", raw, got.kind)
		}
	})
}

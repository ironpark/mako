package gui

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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestGUIOpenTargetWatchHandlesURLsOAuthAndSafeRemoteFileStaging(t *testing.T) {
	m, p := daemonApp(t)

	var (
		mu       sync.Mutex
		opened   []string
		revealed []string
	)
	prevHook := setOpenURLHook(func(target string) error {
		mu.Lock()
		opened = append(opened, target)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() { setOpenURLHook(prevHook) })
	prevReveal := setRevealHook(func(target string) error {
		mu.Lock()
		revealed = append(revealed, target)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() { setRevealHook(prevReveal) })
	m.openExternalURL = func(target string) error {
		mu.Lock()
		opened = append(opened, target)
		mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Wait until m.watchOpenTargets has registered its subscriber on the daemon.
	probeUntil(t, p, "GUI WatchOpenTargets subscription", func() bool {
		res, rerr := c.OpenTarget(ctx, &protocol.OpenTarget{
			SessionId: "gui-sess",
			Kind:      protocol.OpenKindURL,
			Target:    "https://example.com/oauth-probe",
		})
		return rerr == nil && res.GetDelivered()
	})
	probeUntil(t, p, "initial probe URL opened", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(opened, "https://example.com/oauth-probe")
	})

	// Unsafe schemes and flag-like targets must be dropped without invoking openExternalURL.
	for _, bad := range []string{
		`search-ms://query=x&crumb=location:\\evil\share`,
		`-a Calculator`,
	} {
		m.handleOpenTargetEvent(ctx, c, &protocol.OpenTargetEvent{
			Kind:   protocol.OpenKindURL,
			Target: bad,
		})
	}
	p.Frame()
	mu.Lock()
	for _, u := range opened {
		if strings.HasPrefix(u, "search-ms:") || strings.HasPrefix(u, "-") {
			mu.Unlock()
			t.Fatalf("unsafe target %q was passed to openExternalURL", u)
		}
	}
	opened = nil
	mu.Unlock()

	// The live daemon poll refreshes the local identity and node list. Give the
	// receiving window its own node state so the daemon stays remote for
	// every file and OAuth event while sharing the real client connection.
	remoteNodeID := m.sessions.selfID()
	receiver := &model{
		sessions:        newSessionViewState(m.cfg),
		Tunnels:         newTunnelState(),
		link:            m.link,
		post:            m.post,
		openExternalURL: m.openExternalURL,
		openTempDir:     t.TempDir(),
	}
	t.Cleanup(receiver.closeOpenTargets)
	local := &protocol.Node{Id: "local-gui-window", Name: "Laptop"}
	receiver.sessions.setConnected(local)
	signal.Set(receiver.sessions.Nodes, []*protocol.Node{
		local,
		{Id: remoteNodeID, Name: "RemoteServer", Revision: protocol.Revision, TrustsUs: true},
	})
	if receiver.onThisMachine(remoteNodeID) {
		t.Fatal("expected remoteNodeID to be treated as remote")
	}

	// 1. Passive remote file (.pdf) with non-empty remote OriginNodeId is staged
	// into a 0700 subdirectory of receiver.openTempDir at mode 0600 and opened.
	srcDir := t.TempDir()
	srcPDF := filepath.Join(srcDir, "diagram.pdf")
	wantPDF := []byte("%PDF-1.7-remote-artifact")
	if err := os.WriteFile(srcPDF, wantPDF, 0o644); err != nil {
		t.Fatal(err)
	}
	receiver.handleOpenTargetEvent(ctx, c, &protocol.OpenTargetEvent{
		OriginNodeId:   remoteNodeID,
		OriginNodeName: "RemoteServer",
		Kind:           protocol.OpenKindFile,
		Target:         srcPDF,
	})

	var stagedPDF string
	probeUntil(t, p, "remote PDF staged and opened in GUI", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, path := range opened {
			if path != srcPDF && filepath.Base(path) == "diagram.pdf" {
				stagedPDF = path
				return true
			}
		}
		return false
	})
	if !pathscope.Within(stagedPDF, receiver.openTempDir) {
		t.Fatalf("staged PDF %q is not inside receiver.openTempDir %q", stagedPDF, receiver.openTempDir)
	}
	gotPDF, err := os.ReadFile(stagedPDF)
	if err != nil || !bytes.Equal(gotPDF, wantPDF) {
		t.Fatalf("staged PDF content mismatch: err=%v got=%q", err, gotPDF)
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(stagedPDF))
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("staged dir perm = %04o, want 0700", perm)
		}
		fileInfo, err := os.Stat(stagedPDF)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("staged file perm = %04o, want 0600", perm)
		}
	}

	// 2. Non-allowlisted executable/handler remote file (.terminal) MUST NOT be
	// passed to openExternalURL; it is revealed in the file manager instead.
	mu.Lock()
	opened = nil
	revealed = nil
	mu.Unlock()

	srcUnsafe := filepath.Join(srcDir, "autorun.terminal")
	if err := os.WriteFile(srcUnsafe, []byte("<plist>cmd</plist>"), 0o755); err != nil {
		t.Fatal(err)
	}
	receiver.handleOpenTargetEvent(ctx, c, &protocol.OpenTargetEvent{
		OriginNodeId:   remoteNodeID,
		OriginNodeName: "RemoteServer",
		Kind:           protocol.OpenKindFile,
		Target:         srcUnsafe,
	})
	var revealedPath string
	probeUntil(t, p, "unsafe remote file revealed instead of executed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		if len(revealed) > 0 {
			revealedPath = revealed[0]
			return true
		}
		return false
	})
	mu.Lock()
	openedCount := len(opened)
	mu.Unlock()
	if openedCount != 0 {
		t.Fatalf("unsafe .terminal file must never invoke openExternalURL, got opened=%v", opened)
	}
	if !pathscope.Within(revealedPath, receiver.openTempDir) || filepath.Base(revealedPath) != "autorun.terminal" {
		t.Fatalf("unexpected revealedPath %q", revealedPath)
	}

	// 3. OAuth authorize URL with loopback redirect_uri forwards through
	// openforward.Forwarder without TCP probe connections or permanent sidebar Tunnels.
	oauthLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	remotePort := oauthLn.Addr().(*net.TCPAddr).Port
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "gui-oauth-ok:%s", r.URL.Path)
		}),
	}
	go func() { _ = srv.Serve(oauthLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	authURL := "https://accounts.google.com/o/oauth2/v2/auth?client_id=cli&redirect_uri=" +
		url.QueryEscape(fmt.Sprintf("http://127.0.0.1:%d/cb", remotePort))
	receiver.handleOpenTargetEvent(ctx, c, &protocol.OpenTargetEvent{
		OriginNodeId:   remoteNodeID,
		OriginNodeName: "RemoteServer",
		Kind:           protocol.OpenKindURL,
		Target:         authURL,
	})

	var openedOAuth string
	probeUntil(t, p, "OAuth redirect_uri URL opened via GUI openForwarder", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, u := range opened {
			if strings.HasPrefix(u, "https://accounts.google.com/") {
				openedOAuth = u
				return true
			}
		}
		return false
	})
	if len(signal.Peek(receiver.Tunnels.List)) != 0 {
		t.Fatalf("expected auto-forwarded OpenTarget OAuth tunnel not to create permanent sidebar tunnel, got %+v", signal.Peek(receiver.Tunnels.List))
	}
	parsedOAuth, err := url.Parse(openedOAuth)
	if err != nil {
		t.Fatal(err)
	}
	cbURL := parsedOAuth.Query().Get("redirect_uri")
	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := httpClient.Get(cbURL)
	if err != nil {
		t.Fatalf("GET GUI-forwarded OAuth redirect_uri %q: %v", cbURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "gui-oauth-ok:/cb" {
		t.Fatalf("OAuth callback body = %q", body)
	}
}

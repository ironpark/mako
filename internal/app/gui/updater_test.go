package gui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ship/updater"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
)

type stubApplier struct {
	mu      sync.Mutex
	applied []*updater.DownloadedUpdate
	onApply func(ctx context.Context, upd *updater.DownloadedUpdate, opts updater.ApplyOptions) error
}

func (a *stubApplier) Apply(ctx context.Context, upd *updater.DownloadedUpdate, opts updater.ApplyOptions) error {
	a.mu.Lock()
	a.applied = append(a.applied, upd)
	fn := a.onApply
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, upd, opts)
	}
	if opts.QuitFunc != nil {
		opts.QuitFunc()
	}
	return nil
}

func newTestAppcastServer(t *testing.T) (feedURL, pubKey string) {
	t.Helper()
	pub, priv, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	stablePayload := bytes.Repeat([]byte("MAKO-0.19.0-RELEASE-ARCHIVE-"), 256)
	betaPayload := bytes.Repeat([]byte("MAKO-0.20.0-BETA-ARCHIVE-"), 256)

	stableSig, err := updater.SignBytes(priv, stablePayload)
	if err != nil {
		t.Fatalf("SignBytes stable: %v", err)
	}
	betaSig, err := updater.SignBytes(priv, betaPayload)
	if err != nil {
		t.Fatalf("SignBytes beta: %v", err)
	}
	stableSum := sha256.Sum256(stablePayload)
	betaSum := sha256.Sum256(betaPayload)

	enclosures := func(rawURL string, length int64, sig, sha string) []updater.Enclosure {
		return []updater.Enclosure{
			{URL: rawURL, Length: length, Type: "application/octet-stream", EdSignature: sig, SHA256: sha, OS: "macos"},
			{URL: rawURL, Length: length, Type: "application/octet-stream", EdSignature: sig, SHA256: sha, OS: "linux"},
			{URL: rawURL, Length: length, Type: "application/octet-stream", EdSignature: sig, SHA256: sha, OS: "windows"},
		}
	}

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/appcast.xml", func(w http.ResponseWriter, r *http.Request) {
		feed := &updater.Appcast{
			Title: "mako Updates",
			Items: []updater.Item{
				{
					Title:        "mako 0.19.0",
					Version:      "0.19.0",
					ShortVersion: "0.19.0",
					PubDate:      time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC),
					ReleaseNotes: "## What's New\n- Auto-update support",
					Enclosures:   enclosures(srv.URL+"/mako-0.19.0.zip", int64(len(stablePayload)), stableSig, hex.EncodeToString(stableSum[:])),
				},
				{
					Title:        "mako 0.20.0-beta.1",
					Version:      "0.20.0-beta.1",
					ShortVersion: "0.20.0-beta.1",
					Channel:      "beta",
					PubDate:      time.Date(2026, time.December, 2, 12, 0, 0, 0, time.UTC),
					ReleaseNotes: "## Beta Preview\n- Experimental features",
					Enclosures:   enclosures(srv.URL+"/mako-0.20.0-beta.1.zip", int64(len(betaPayload)), betaSig, hex.EncodeToString(betaSum[:])),
				},
			},
		}
		data, err := updater.MarshalAppcast(feed)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/mako-0.19.0.zip", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(stablePayload)
	})
	mux.HandleFunc("/mako-0.20.0-beta.1.zip", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(betaPayload)
	})

	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/appcast.xml", pub
}

func TestUpdaterEndToEndCheckDownloadBeforeInstallAndChannelSwitch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	sock, err := config.SocketPath(home)
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}
	feedURL, pubKey := newTestAppcastServer(t)

	var (
		mu             sync.Mutex
		events         []string
		stopCallOpts   []daemonctl.StopOptions
		applyCompleted atomic.Bool
	)
	prevStopper := SetDetachedDaemonStopper(func(_ context.Context, opts daemonctl.StopOptions) error {
		mu.Lock()
		events = append(events, "stop-daemon")
		stopCallOpts = append(stopCallOpts, opts)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonStopper(prevStopper) })

	applier := &stubApplier{
		onApply: func(_ context.Context, upd *updater.DownloadedUpdate, opts updater.ApplyOptions) error {
			mu.Lock()
			events = append(events, "apply")
			mu.Unlock()
			applyCompleted.Store(true)
			if opts.QuitFunc != nil {
				opts.QuitFunc()
			}
			return nil
		},
	}

	m := newModel(config.Default(), sock)
	signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: sock})
	signal.Set(m.sessions.Conn, connState{OK: true})
	m.updater.selfExeHook = func() string { return "/Applications/mako.app/Contents/MacOS/mako-gui" }
	m.updater.configHook = func(channel string) (updater.Config, bool) {
		stateDir := filepath.Join(home, "updater")
		return updater.Config{
			FeedURL:           feedURL,
			PublicKey:         pubKey,
			CurrentVersion:    "0.18.0",
			Channel:           updaterChannelValue(channel),
			AppID:             appInstanceID,
			AppName:           "mako",
			StateDir:          stateDir,
			CacheDir:          filepath.Join(stateDir, "cache"),
			AllowInsecureHTTP: true,
			Applier:           applier,
		}, true
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	defer p.Close()
	p.Setup(func() {
		m.post = p.Post
		setup(m)
		m.initUpdater()
	})
	p.Frame()

	ctrl := m.updaterController()
	if ctrl == nil {
		t.Fatal("updater controller was nil after initUpdater")
	}

	// 1. Manual check opens the dialog and finds stable 0.19.0.
	m.checkForUpdates()
	probeUntil(t, p, "stable update available", func() bool {
		return signal.Peek(ctrl.Phase) == updater.PhaseAvailable
	})
	if !signal.Peek(ctrl.Open) {
		t.Fatal("manual checkForUpdates did not open updater dialog")
	}
	if rel := signal.Peek(ctrl.Release); rel == nil || rel.DisplayVersion() != "0.19.0" {
		t.Fatalf("release = %+v, want 0.19.0", rel)
	}

	// 2. Download and verify Ed25519 signature.
	ctrl.Download()
	probeUntil(t, p, "update downloaded and verified", func() bool {
		return signal.Peek(ctrl.Phase) == updater.PhaseReadyToInstall
	})
	upd := signal.Peek(ctrl.Downloaded)
	if upd == nil || !upd.Verified {
		t.Fatalf("downloaded update = %+v, want Verified=true", upd)
	}

	// 3. Install stops the local daemon (keeping sessions) BEFORE applying the update,
	// and calls quitForUpdate so shutdown does not double-stop or kill sessions.
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.DaemonOnQuit = daemonOnQuitStopAll
		return pr
	})
	ctrl.Install()
	probeUntil(t, p, "update applied and quitForUpdate called", func() bool {
		return applyCompleted.Load() && m.chrome.quitting
	})
	m.shutdown()

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	gotStops := append([]daemonctl.StopOptions(nil), stopCallOpts...)
	mu.Unlock()

	if len(gotEvents) != 2 || gotEvents[0] != "stop-daemon" || gotEvents[1] != "apply" {
		t.Fatalf("install event order = %v, want [stop-daemon apply]", gotEvents)
	}
	if len(gotStops) != 1 {
		t.Fatalf("stop calls = %d, want 1 (shutdown must not double-stop after BeforeInstall)", len(gotStops))
	}
	if gotStops[0].KillSessions {
		t.Fatal("BeforeInstall stopped daemon with KillSessions=true, want false so sessions survive upgrade")
	}

	// 4. Switching UpdateChannel to beta switches the live controller in place and discovers 0.20.0-beta.1.
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.UpdateChannel = updateChannelBeta
		return pr
	})
	p.Frame()
	betaCtrl := m.updaterController()
	if betaCtrl != ctrl {
		t.Fatal("switching update channel recreated updater controller instead of using live SetChannel")
	}
	if got := betaCtrl.Channel(); got != updateChannelBeta {
		t.Fatalf("updater channel = %q, want %q", got, updateChannelBeta)
	}
	betaCtrl.CheckNow()
	probeUntil(t, p, "beta update available", func() bool {
		return signal.Peek(betaCtrl.Phase) == updater.PhaseAvailable
	})
	if rel := signal.Peek(betaCtrl.Release); rel == nil || rel.DisplayVersion() != "0.20.0-beta.1" {
		t.Fatalf("beta release = %+v, want 0.20.0-beta.1", rel)
	}
}

func TestUpdaterBackgroundCheckToastsWithoutOpeningModal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	feedURL, pubKey := newTestAppcastServer(t)

	m := newModel(config.Default(), "")
	m.updater.selfExeHook = func() string { return "/Applications/mako.app/Contents/MacOS/mako-gui" }
	m.updater.configHook = func(channel string) (updater.Config, bool) {
		stateDir := filepath.Join(home, "updater")
		return updater.Config{
			FeedURL:           feedURL,
			PublicKey:         pubKey,
			CurrentVersion:    "0.18.0",
			Channel:           updaterChannelValue(channel),
			AppID:             appInstanceID,
			AppName:           "mako",
			StateDir:          stateDir,
			CacheDir:          filepath.Join(stateDir, "cache"),
			AllowInsecureHTTP: true,
		}, true
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	defer p.Close()
	defer m.shutdown()
	p.Setup(func() {
		m.post = p.Post
		setup(m)
		m.initUpdater()
	})
	p.Frame()

	ctrl := m.updaterController()
	ctrl.CheckSilent()
	probeUntil(t, p, "silent background check discovers update", func() bool {
		return signal.Peek(ctrl.Phase) == updater.PhaseAvailable && m.toaster.Len() == 1
	})
	if signal.Peek(ctrl.Open) {
		t.Fatal("background check auto-opened modal dialog; want non-intrusive toast")
	}
}

func TestUpdaterBeforeInstallAsksWhenDocsAreDirty(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()

	signal.Set(m.layout.Docs, map[string]docInfo{
		"doc:1": {Path: "/tmp/notes.md", Dirty: true},
	})

	proceeded := false
	m.beforeUpdateInstall(&updater.Release{}, func() { proceeded = true })
	if proceeded {
		t.Fatal("beforeUpdateInstall proceeded immediately despite dirty documents")
	}
	c := signal.Peek(m.overlays.Confirmation)
	if c.Title != T("Install update without saving?") || c.Run == nil {
		t.Fatalf("unexpected confirmation dialog: %+v", c)
	}
	c.Run()
	if !proceeded {
		t.Fatal("confirming dirty-doc dialog did not call proceed")
	}
}

func TestUpdaterUnconfiguredBuildOpensAboutAndRenders(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.updater.configHook = func(string) (updater.Config, bool) { return updater.Config{}, false }

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	defer p.Close()
	defer m.shutdown()
	p.Setup(func() {
		m.post = p.Post
		setup(m)
		m.initUpdater()
	})
	p.Frame()

	m.checkForUpdates()
	p.Frame()
	if signal.Peek(m.settings.Page) != "settings" || signal.Peek(m.settings.Section) != "about" {
		t.Fatalf("page=%q section=%q, want settings/about", signal.Peek(m.settings.Page), signal.Peek(m.settings.Section))
	}
	if m.toaster.Len() == 0 {
		t.Fatal("expected notice toast when updates are unconfigured in build")
	}
}

func TestResolveExternalUpdateForPlatforms(t *testing.T) {
	rel := &updater.Release{Item: updater.Item{Version: "0.19.0", ShortVersion: "0.19.0"}}
	var openedURL string
	openURL := func(u string) { openedURL = u }

	if ext := resolveExternalUpdateFor("darwin", "/Applications/mako.app/Contents/MacOS/mako-gui", rel, openURL); ext != nil {
		t.Fatalf("standard macOS .app bundle got external update %+v, want nil (self-update)", ext)
	}
	if ext := resolveExternalUpdateFor("darwin", "/opt/homebrew/Caskroom/mako/0.18.0/mako.app/Contents/MacOS/mako-gui", rel, openURL); ext == nil || !strings.Contains(ext.Command, "brew upgrade") {
		t.Fatalf("Homebrew cask got %+v, want brew upgrade command", ext)
	}
	if ext := resolveExternalUpdateFor("darwin", "/tmp/go-build/mako-gui", rel, openURL); ext == nil {
		t.Fatal("non-bundle macOS dev binary got nil, want external update")
	} else {
		ext.OnAction()
		if openedURL != "https://github.com/ironpark/mako/releases/tag/v0.19.0" {
			t.Fatalf("opened URL = %q, want release tag URL", openedURL)
		}
	}
	if ext := resolveExternalUpdateFor("linux", "/usr/bin/mako", rel, openURL); ext == nil {
		t.Fatal("system /usr/bin/mako on Linux got nil, want external package manager notice")
	}
	if ext := resolveExternalUpdateFor("linux", "/home/user/.local/bin/mako", rel, openURL); ext != nil {
		t.Fatalf("portable Linux binary got %+v, want nil (self-update)", ext)
	}
	if ext := resolveExternalUpdateFor("windows", `C:\Users\alice\AppData\Local\mako\mako.exe`, rel, openURL); ext != nil {
		t.Fatalf("Windows binary got %+v, want nil (self-update)", ext)
	}
}

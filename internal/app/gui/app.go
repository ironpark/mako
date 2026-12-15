// Package gui is mako's desktop front-end, built with ggui: a window onto
// the daemon mesh laid out after Paseo, with every session's terminal drawn
// in place.
package gui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"maps"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/texmath"
	"github.com/ironpark/mako/internal/wire/config"
)

// appInstanceID matches [app].id in ggui.toml so dev runs and packaged apps
// share the same single-instance identity.
const appInstanceID = "dev.ironpark.mako"

// instanceID returns the single-instance lock ID for this launch. Default
// launches share appInstanceID; launches with an explicit MAKO_HOME or -daemon
// address get a deterministic scoped ID so isolated dev instances can coexist.
func instanceID(addr string) string {
	home := os.Getenv("MAKO_HOME")
	if home == "" && addr == "" {
		return appInstanceID
	}
	sum := sha256.Sum256([]byte(home + "\x00" + addr))
	return appInstanceID + "." + hex.EncodeToString(sum[:8])
}

// Run opens the window and blocks until it closes. addr is the daemon to
// talk through; empty means the local one, unless the settings name another.
func Run(cfg *config.Config, addr string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := newModel(cfg, addr)
	defer m.shutdown()

	idleMotion := ggui.IdleMotion{Unfocused: true, After: 10 * time.Second}
	app := ggui.New(ggui.Config{
		Title:     "mako",
		Width:     1280,
		Height:    800,
		MinWidth:  720,
		MinHeight: 480,
		Resizable: true,
		// On macOS the headers stand for the title bar; see titlebar.go.
		TitlebarHidden: titlebarHidden,
		TrafficLights:  trafficLights(),
		IdleMotion:     idleMotion,
	}, func() ggui.Widget { return skin.ScrollControls(build(m)) })
	app.SetIdleMotion(idleMotion)
	m.app = app
	if err := app.SingleInstance(instanceID(addr), func(platform.Launch) {
		// ggui forwards deep-link URLs and file paths from Launch.Args to
		// OnOpenURL and OnOpenFiles automatically; bring the window forward here.
		m.showWindow()
	}); errors.Is(err, platform.ErrRunning) {
		return nil
	} else if err != nil {
		log.Printf("mako: single instance: %v", err)
	}
	app.Setup(func() {
		go findEditors()
		// setup's effects already fetch, and a call that fails at once
		// hands its result back before start would have set post.
		m.post = app.Post
		go m.loadSystemFonts(false)
		setup(m)
		m.initUpdater()
		m.startUpdaterBackground(ctx)
		appMenu(app, m)
		trayMode(app, m)
		m.start(ctx, app.Post)
	})
	shortcuts(app, m)
	app.OnDrop(m.dropFolder)
	app.OnOpenURL(func(rawURL string) { m.openDeepLink(rawURL) })
	app.OnOpenFiles(m.openOSFiles)
	app.OnPowerEvent(m.handlePowerEvent)
	// In tray mode the window hides; otherwise unsaved files or the
	// daemon-on-quit prompt may ask before closing.
	app.OnCloseRequest(m.handleCloseRequest)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	// The typesetter of mathematics takes a while to be ready: before the
	// first formula is, rather than when it is shown.
	go texmath.Warm()
	go func() {
		select {
		case <-sigs:
			app.Quit()
		case <-ctx.Done():
		}
	}()
	return app.Run()
}

// setup wires the settings to what follows them: the theme, the saved file
// and the daemon link. It runs under the app's (or a probe's) owner.
func setup(m *model) {
	m.window = ggui.CurrentWindow()
	m.host = ggui.CurrentHost()
	if m.window != nil {
		ggui.OnCleanup(m.bindTransferTracker())
	}
	// A click on a notification opens what it was about.
	m.host.OnNotification(func(r ggui.NotificationResponse) {
		if r.Action == "" {
			m.reveal(r.Data)
		}
	})
	followAttention(m)
	followFiles(m)
	followDiffChanges(m)
	followWindowFocus(m)
	followUpdater(m)
	setupWorkspace(m)
	m.syncClientActionsState()
	ggui.Effect(func() ggui.Cleanup {
		reduced := ggui.SystemReducedMotion().Get()
		if cur := ggui.Untrack(ggui.UseEnv); cur.ReducedMotion() != reduced {
			ggui.SetEnv(cur.With(ggui.ReducedMotionKey, reduced))
		}
		return nil
	})
	ggui.Effect(func() ggui.Cleanup {
		m.sessions.list()
		m.Spaces.Get()
		ggui.UntrackDo(func() { m.flushPendingDeepLink() })
		return nil
	})
	ggui.Effect(func() ggui.Cleanup {
		p := m.Prefs.Get()
		pal := m.themePalette()
		scale := p.uiScaleFactor()
		var cat fontCatalog
		if m.Fonts != nil {
			cat = m.Fonts.Get()
		}
		var gen uint64
		if m.FontsGen != nil {
			gen = m.FontsGen.Get()
		}
		var uiFont, codeFont, termFont *ggui.Font
		if m.fontLoader != nil {
			m.fontLoader.resetCatalog(gen)
			uiFont = m.fontLoader.resolve(cat, p.UIFont)
			codeFont = m.fontLoader.resolve(cat, p.CodeFont)
			termFont = m.fontLoader.resolve(cat, p.TerminalFont)
			m.fontLoader.retain(p.UIFont, p.CodeFont, p.TerminalFont)
			ggui.SetDefaultFont(uiFont)
			// Code draws in ggui's default monospaced font, which every
			// view of code takes; a terminal in its own, or else that one.
			ggui.SetDefaultMonoFont(codeFont)
		}
		m.termFont = termFont
		uitheme.Set(skin.ThemeScaled(pal, scale))
		cur := ggui.Untrack(ggui.UseEnv)
		next := cur.With(skin.AlwaysShowScrollbars, p.AlwaysShowScrollbars).With(ggui.TextScaleKey, scale).With(fontEnvKey, fontEnvSig{ui: uiFont, code: codeFont, term: termFont})
		if next != cur {
			ggui.SetEnv(next)
		}
		return nil
	})
	last := ggui.Peek(m.Prefs)
	ggui.Watch(m.Prefs, func(p prefs) {
		if path, body, err := prefsFile(p); err != nil {
			log.Printf("mako: save settings: %v", err)
		} else {
			m.prefsWriter.write(path, body)
		}
		prev := last
		last = p
		m.link.setApproveInApp(p.ApproveInApp)
		m.recorder.on.Store(p.RecordStreams)
		if p.Daemon != prev.Daemon {
			m.reconnect(p.Daemon)
		}
		if p.DaemonMode != prev.DaemonMode || p.Daemon != prev.Daemon {
			m.applyDaemonMode()
		}
		if !maps.Equal(p.Shortcuts, prev.Shortcuts) ||
			!maps.Equal(p.KeySequences, prev.KeySequences) ||
			!reflect.DeepEqual(p.KeyModes, prev.KeyModes) ||
			p.SequenceTimeoutMs != prev.SequenceTimeoutMs {
			m.syncShortcuts()
		}
		if p.UpdateChannel != prev.UpdateChannel {
			m.setUpdaterChannel(p.UpdateChannel)
		}
		m.syncClientActionsState()
	})
	ggui.Watch(m.remoteControl, func(bool) { m.syncClientActionsState() })
	ggui.Watch(m.layout.Selected, func(string) { m.syncClientActionsState() })
	ggui.Watch(m.layout.Layout, func(*layoutNode) { m.syncClientActionsState() })
	ggui.Watch(m.spaceSet, func(spaceSet) { m.syncClientActionsState() })
	ggui.Watch(m.settings.Page, func(page string) {
		if page != "settings" {
			m.stopRecordingShortcut()
		}
	})
	ggui.Watch(m.settings.Section, func(section string) {
		if section != "shortcuts" {
			m.stopRecordingShortcut()
		}
	})
	ggui.Effect(func() ggui.Cleanup {
		return func() { m.cleanupShortcuts() }
	})
}

func shortcuts(host ggui.Host, m *model) {
	bindShortcuts(host, m)
}

// notify tells the desktop of what target is about, as the platform shows
// notifications, with its sound; a later one about the same target takes
// its place, and a click on it reveals target. It may be called from any
// goroutine, and returns at once.
func (m *model) notify(title, body, target string) {
	if m.host == nil {
		return
	}
	if err := m.host.Notify(ggui.Notification{ID: target, Title: title, Body: body, Sound: true, Data: target}); err != nil {
		m.notifyFailed.Do(func() { log.Printf("mako: notifications: %v", err) })
	}
}

// handlePowerEvent reacts to OS power transitions. On wake from sleep, it
// clears terminal redial backoffs, restarts any stalled daemon watch stream,
// triggers an immediate daemon/mesh poll, and refreshes account usage when
// connected.
func (m *model) handlePowerEvent(ev ggui.PowerEvent) {
	if m == nil || ev.Kind != ggui.PowerResume {
		return
	}
	m.sessions.clearRedials()
	if m.link == nil {
		return
	}
	m.link.stale()
	if !m.link.isLinked() {
		return
	}
	if end := m.link.endWatch.Load(); end != nil {
		(*end)()
	}
	if end := m.link.endClientActionsWatch.Load(); end != nil {
		(*end)()
	}
	m.clientActions.wake()
	m.link.pollNow()
	if m.sessions.Conn != nil && m.sessions.peekConn().OK {
		m.attachVisible()
		if ggui.Peek(m.Prefs).AccountUsageAutoRefresh {
			m.loadAccountUsage(false)
		} else if ggui.Peek(m.AccountUsage.Data) == nil {
			m.loadAccountUsageCached()
		}
	}
}

type deepLink struct {
	kind string // "session" or "project"
	id   string
}

const (
	maxDeepLinkLen   = 512
	maxDeepLinkIDLen = 256
)

// parseDeepLink validates a mako:// deep link of the form:
//
//	mako://session/<id>
//	mako://project/<id>
func parseDeepLink(rawURL string) (deepLink, bool) {
	if len(rawURL) == 0 || len(rawURL) > maxDeepLinkLen {
		return deepLink{}, false
	}
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c <= 0x20 || c == 0x7f {
			return deepLink{}, false
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "mako") {
		return deepLink{}, false
	}
	if u.Opaque != "" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return deepLink{}, false
	}
	kind := strings.ToLower(u.Hostname())
	if kind != "session" && kind != "project" {
		return deepLink{}, false
	}
	escaped := u.EscapedPath()
	if !strings.HasPrefix(escaped, "/") {
		return deepLink{}, false
	}
	seg := strings.TrimPrefix(escaped, "/")
	seg = strings.TrimSuffix(seg, "/")
	if seg == "" || strings.Contains(seg, "/") {
		return deepLink{}, false
	}
	id, err := url.PathUnescape(seg)
	if err != nil || !validDeepLinkID(kind, id) {
		return deepLink{}, false
	}
	return deepLink{kind: kind, id: id}, true
}

func validDeepLinkID(kind, id string) bool {
	if len(id) == 0 || len(id) > maxDeepLinkIDLen || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return false
		}
	}
	switch kind {
	case "session":
		for i := 0; i < len(id); i++ {
			c := id[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
			if !ok {
				return false
			}
		}
		return isSessionTab(id)
	case "project":
		if strings.Contains(id, "/") {
			if slices.ContainsFunc(strings.Split(id, "/"), func(part string) bool {
				return part == "" || part == "." || part == ".."
			}) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// openDeepLink handles an OS-delivered mako:// URL. Invalid URLs are ignored.
// If the target session or project is not yet present before the first daemon
// poll completes, the link is queued until Sessions/Spaces populate.
func (m *model) openDeepLink(rawURL string) bool {
	if m == nil {
		return false
	}
	dl, ok := parseDeepLink(rawURL)
	if !ok {
		return false
	}
	m.showWindow()
	if m.applyDeepLink(dl) {
		m.pendingDeepLink = nil
		return true
	}
	if !m.layout.isSessionsPolled() {
		m.pendingDeepLink = &dl
		return true
	}
	m.pendingDeepLink = nil
	return false
}

func (m *model) flushPendingDeepLink() {
	if m == nil || m.pendingDeepLink == nil {
		return
	}
	dl := *m.pendingDeepLink
	if m.applyDeepLink(dl) || m.layout.isSessionsPolled() {
		m.pendingDeepLink = nil
	}
}

func (m *model) applyDeepLink(dl deepLink) bool {
	switch dl.kind {
	case "session":
		if _, ok := m.session(dl.id); !ok {
			return false
		}
		m.settings.Page.Set("workspace")
		m.clearSidebarPage()
		m.selectSession(dl.id)
		return true
	case "project":
		section, ok := m.resolveProjectSection(dl.id)
		if !ok {
			return false
		}
		m.settings.Page.Set("workspace")
		m.setScope(scopeKey{Section: section})
		return true
	default:
		return false
	}
}

func (m *model) resolveProjectSection(id string) (string, bool) {
	projects := m.projectsNow()
	if projectByID(projects, id) >= 0 {
		return id, true
	}
	for _, s := range m.sessions.peekList() {
		if sectionID(projects, s) == id {
			return id, true
		}
	}
	return "", false
}

// openOSFiles handles files and folders delivered by the OS (Finder, file
// associations, or SingleInstance handoff) through the same path as desktop
// drops, ignoring nonexistent or non-regular/non-directory paths (such as
// Unix sockets).
func (m *model) openOSFiles(paths []string) {
	if m == nil || len(paths) == 0 {
		return
	}
	files := make([]ggui.DroppedFile, 0, len(paths))
	for _, p := range paths {
		if p == "" || strings.IndexByte(p, 0) >= 0 {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		files = append(files, ggui.DroppedFile{Path: p, Dir: info.IsDir()})
	}
	if len(files) == 0 {
		return
	}
	m.showWindow()
	m.dropFolder(ggui.DropEvent{Files: files})
}

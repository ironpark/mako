package gui

import (
	"context"
	"image/color"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestPlatformV16BadgeFollowsAttention(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	var badges []string
	m.setBadgeHook = func(label string) {
		badges = append(badges, label)
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()

	s1 := &protocol.SessionInfo{Id: "s1", State: protocol.StateRunning, Status: protocol.AgentDone}
	s2 := &protocol.SessionInfo{Id: "s2", State: protocol.StateRunning, Approval: &protocol.Approval{Id: "a1", Tool: "Bash"}}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s1, s2})
	signal.Set(m.sessions.Unread, map[string]bool{"s1": true})
	p.Frame()

	if len(badges) == 0 || badges[len(badges)-1] != "2" {
		t.Fatalf("badges after 2 attending sessions = %v, want last \"2\"", badges)
	}
	if m.chrome.badge != "2" {
		t.Fatalf("m.badge = %q, want \"2\"", m.chrome.badge)
	}

	// Clearing unread leaves only the approval.
	signal.Set(m.sessions.Unread, map[string]bool{})
	p.Frame()
	if badges[len(badges)-1] != "1" {
		t.Fatalf("badges after 1 attending session = %v, want last \"1\"", badges)
	}

	// Clearing all attention clears the badge to "".
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s1", State: protocol.StateRunning, Status: protocol.AgentIdle}})
	p.Frame()
	if badges[len(badges)-1] != "" {
		t.Fatalf("badges after clearing attention = %v, want last \"\"", badges)
	}
}

func TestPlatformV16TransferTrackerProgressAndConcurrency(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	type progressUpdate struct {
		state ggui.ProgressState
		value float64
	}
	var (
		mu      sync.Mutex
		updates []progressUpdate
	)
	m.setProgressHook = func(state ggui.ProgressState, value float64) {
		mu.Lock()
		updates = append(updates, progressUpdate{state, value})
		mu.Unlock()
	}

	// 1. Indeterminate -> determinate -> clear.
	t1 := &transfer{tracker: m.transfers}
	done1 := m.transfers.begin(t1)
	mu.Lock()
	if len(updates) == 0 || updates[len(updates)-1].state != ggui.ProgressIndeterminate {
		mu.Unlock()
		t.Fatalf("updates after indeterminate start = %+v, want ProgressIndeterminate", updates)
	}
	mu.Unlock()

	t1.addTotal(1000)
	t1.addDone(500)
	mu.Lock()
	last := updates[len(updates)-1]
	mu.Unlock()
	if last.state != ggui.ProgressNormal || last.value != 0.5 {
		t.Fatalf("update at 500/1000 = %+v, want Normal 0.5", last)
	}

	// 2. Concurrent second transfer aggregates progress and keeps indicator
	// alive until both finish.
	t2 := &transfer{tracker: m.transfers}
	t2.total.Store(1000)
	done2 := m.transfers.begin(t2)
	mu.Lock()
	last = updates[len(updates)-1]
	mu.Unlock()
	if last.state != ggui.ProgressNormal || last.value != 0.25 {
		t.Fatalf("aggregated update 500/2000 = %+v, want Normal 0.25", last)
	}

	done1()
	mu.Lock()
	last = updates[len(updates)-1]
	mu.Unlock()
	if last.state != ggui.ProgressNormal || last.value != 0 {
		t.Fatalf("update after first transfer finished = %+v, want Normal 0 (second still active)", last)
	}

	done2()
	done2() // idempotent
	mu.Lock()
	last = updates[len(updates)-1]
	mu.Unlock()
	if last.state != ggui.ProgressNone || last.value != 0 {
		t.Fatalf("update after all transfers finished = %+v, want None 0", last)
	}

	// 3. Concurrent stress under -race: final state must always be ProgressNone.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			tr := &transfer{tracker: m.transfers}
			tr.total.Store(100)
			end := m.transfers.begin(tr)
			for range 10 {
				tr.addDone(10)
			}
			end()
		})
	}
	wg.Wait()
	mu.Lock()
	final := updates[len(updates)-1]
	mu.Unlock()
	if final.state != ggui.ProgressNone || final.value != 0 {
		t.Fatalf("final update after concurrent stress = %+v, want None 0", final)
	}
}

func TestPlatformV16PowerResumeRecovery(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	// Safe when unlinked / disconnected / nil post.
	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerSuspend})
	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerResume})

	// Safe with nil model or nil link.
	var nilModel *model
	nilModel.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerResume})

	// Linked model: resume clears redials, marks stale, restarts watch, kicks poll.
	m.link.setLinked(true)
	m.link.accessStale.Store(false)
	m.link.wsStale.Store(false)
	m.link.pluginsStale.Store(false)
	m.link.agentBlocksStale.Store(false)
	// Drain any pending kick.
	select {
	case <-m.link.kick:
	default:
	}

	var watchCanceled atomic.Bool
	cancelWatch := context.CancelFunc(func() { watchCanceled.Store(true) })
	m.link.endWatch.Store(&cancelWatch)
	m.sessions.redials["s1"] = redial{next: time.Now().Add(time.Minute), delay: time.Minute}

	// Non-resume events must not disturb state.
	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerSuspend})
	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerLockScreen})
	if len(m.sessions.redials) != 1 || watchCanceled.Load() {
		t.Fatal("non-resume power event unexpectedly triggered wake recovery")
	}

	// PowerResume triggers recovery cleanly.
	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerResume})
	if len(m.sessions.redials) != 0 {
		t.Fatalf("redials after resume = %v, want empty", m.sessions.redials)
	}
	if !watchCanceled.Load() {
		t.Fatal("watch stream was not restarted on PowerResume")
	}
	if !m.link.accessStale.Load() || !m.link.wsStale.Load() || !m.link.pluginsStale.Load() || !m.link.agentBlocksStale.Load() {
		t.Fatal("daemonLink stale flags were not set on PowerResume")
	}
	select {
	case <-m.link.kick:
	default:
		t.Fatal("daemonLink.pollNow was not triggered on PowerResume")
	}
}

func TestPlatformV16SystemReducedMotionAndHighContrast(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p })

	var env ggui.Env
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return m.themed(ggui.WithEnv(func(e ggui.Env) ggui.Env { env = e; return e }, widget.EmptyBox()))
	}, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()

	if env.ReducedMotion() {
		t.Fatal("ReducedMotion = true initially, want false")
	}
	if env.Motion(150*time.Millisecond) != 150*time.Millisecond {
		t.Fatalf("Motion(150ms) = %v, want 150ms", env.Motion(150*time.Millisecond))
	}
	normalBorder := uitheme.Of(env).Border

	p.SetReducedMotion(true)
	p.SetHighContrast(true)
	p.Frame()

	if !env.ReducedMotion() {
		t.Fatal("ReducedMotion = false after SystemReducedMotion became true")
	}
	if env.Motion(150*time.Millisecond) != 0 {
		t.Fatalf("Motion(150ms) under reduced motion = %v, want 0", env.Motion(150*time.Millisecond))
	}
	hcTheme := uitheme.Of(env)
	if hcTheme.Border == normalBorder {
		t.Fatalf("HighContrast did not increase border contrast (%v)", hcTheme.Border)
	}
	if hcTheme.Fg != skin.Hex(0xFFFFFF) {
		t.Fatalf("HighContrast dark Fg = %v, want #FFFFFF", hcTheme.Fg)
	}

	p.SetReducedMotion(false)
	p.SetHighContrast(false)
	p.Frame()

	if env.ReducedMotion() {
		t.Fatal("ReducedMotion stayed true after returning to false")
	}
	if uitheme.Of(env).Border != normalBorder {
		t.Fatalf("Border did not revert after HighContrast disabled: got %v, want %v", uitheme.Of(env).Border, normalBorder)
	}
}

func TestPlatformV16ParseDeepLinkValidation(t *testing.T) {
	valid := []struct {
		raw  string
		kind string
		id   string
	}{
		{"mako://session/abc-123", "session", "abc-123"},
		{"MAKO://SESSION/s_1.2/", "session", "s_1.2"},
		{"mako://project/proj-42", "project", "proj-42"},
		{"mako://project/repo%3Agithub.com%2Fironpark%2Fmako", "project", "repo:github.com/ironpark/mako"},
	}
	for _, tc := range valid {
		got, ok := parseDeepLink(tc.raw)
		if !ok || got.kind != tc.kind || got.id != tc.id {
			t.Errorf("parseDeepLink(%q) = (%+v, %v), want ({%s %s}, true)", tc.raw, got, ok, tc.kind, tc.id)
		}
	}

	invalid := []string{
		"",
		"http://session/abc",
		"file:///etc/passwd",
		"mako://unknown/abc",
		"mako://session/",
		"mako://session",
		"mako://session/a/b",
		"mako://session/.",
		"mako://session/..",
		"mako://session/a?foo=bar",
		"mako://session/a#frag",
		"mako://user@session/abc",
		"mako://session:8080/abc",
		"mako://session/bad id",
		"mako://session/bad\nid",
		"mako://session/bad%00id",
		"mako://session/file%00x",
		"mako://session/a%2Fb",
		"mako://project/..",
		"mako://project/a%2F..%2Fb",
		"mako://project/bad%5Cslash",
		"mako://session/" + strings.Repeat("a", maxDeepLinkIDLen+1),
	}
	for _, raw := range invalid {
		if got, ok := parseDeepLink(raw); ok {
			t.Errorf("parseDeepLink(%q) = (%+v, true), want rejected", raw, got)
		}
	}
}

func FuzzParseDeepLink(f *testing.F) {
	for _, seed := range []string{
		"mako://session/abc-123",
		"mako://project/proj_1",
		"mako://project/repo%3Agithub.com%2Fironpark%2Fmako",
		"mako://session/../secret",
		"mako://session/a/b",
		"mako://session/%00",
		"http://example.com",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		dl, ok := parseDeepLink(raw)
		if !ok {
			return
		}
		if dl.kind != "session" && dl.kind != "project" {
			t.Fatalf("invalid kind %q for %q", dl.kind, raw)
		}
		if len(dl.id) == 0 || len(dl.id) > maxDeepLinkIDLen || dl.id == "." || dl.id == ".." {
			t.Fatalf("invalid id %q for %q", dl.id, raw)
		}
		if strings.ContainsAny(dl.id, "\\\x00\r\n\t ") {
			t.Fatalf("unsafe character in id %q for %q", dl.id, raw)
		}
		if dl.kind == "session" && !isSessionTab(dl.id) {
			t.Fatalf("session id %q failed isSessionTab", dl.id)
		}
	})
}

func TestPlatformV16DeepLinkRoutingAndColdStart(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()

	// Cold-start session link before first poll is deferred and applied once
	// the session appears in Sessions.
	signal.Set(m.settings.Page, "settings")
	if !m.openDeepLink("mako://session/s-cold") {
		t.Fatal("cold-start deep link was not accepted")
	}
	if m.pendingDeepLink == nil || m.pendingDeepLink.id != "s-cold" {
		t.Fatalf("pendingDeepLink = %+v, want s-cold", m.pendingDeepLink)
	}

	signal.Set(m.Spaces, spaceList{
		Projects: []project{
			{ID: "proj-a", Name: "Alpha", Roots: []projectRoot{{Locations: []fileRoot{{Path: "/tmp/alpha"}}}}},
			{ID: "proj-b", Name: "Beta", Roots: []projectRoot{{Locations: []fileRoot{{Path: "/tmp/beta"}}}}},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-cold", State: protocol.StateRunning, Project: "/tmp/alpha"},
	})
	m.layout.sessionsPolled = true
	p.Frame()

	if m.pendingDeepLink != nil {
		t.Fatalf("pendingDeepLink not cleared after resolution: %+v", m.pendingDeepLink)
	}
	if signal.Peek(m.settings.Page) != "workspace" || m.layout.peekActiveTab() != "s-cold" {
		t.Fatalf("after cold-start resolve: Page=%q Selected=%q, want workspace/s-cold", signal.Peek(m.settings.Page), m.layout.peekActiveTab())
	}

	// Project deep link switches scope & workspace layout to proj-b.
	signal.Set(m.settings.Page, "settings")
	if !m.openDeepLink("mako://project/proj-b") {
		t.Fatal("project deep link failed")
	}
	if signal.Peek(m.settings.Page) != "workspace" || signal.Peek(m.chrome.Scope).Section != "proj-b" {
		t.Fatalf("after project link: Page=%q Scope=%+v", signal.Peek(m.settings.Page), signal.Peek(m.chrome.Scope))
	}

	// Unknown session after initial poll must not create a ghost tab.
	beforeTabs := len(m.layout.peekTabs())
	if m.openDeepLink("mako://session/does-not-exist") {
		t.Fatal("unknown session deep link unexpectedly succeeded after poll")
	}
	if len(m.layout.peekTabs()) != beforeTabs {
		t.Fatalf("unknown session link created a ghost tab: %v", m.layout.peekTabs())
	}
}

func TestPlatformV16OpenOSFilesAndInstanceID(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	dir := t.TempDir()
	file := filepath.Join(dir, "readme.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unix sockets must be ignored (e.g. a -daemon socket path in os.Args).
	if runtime.GOOS != "windows" {
		sockDir, err := os.MkdirTemp("/tmp", "mako-sock-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(sockDir)
		sockPath := filepath.Join(sockDir, "m.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		m.openOSFiles([]string{sockPath, filepath.Join(dir, "missing"), "bad\x00path"})
		if m.launching() || len(signal.Peek(m.layout.Docs)) != 0 {
			t.Fatal("non-regular/missing paths unexpectedly opened a launch tab or doc")
		}
	}

	// Opening a directory opens a New Session launch tab for that folder.
	m.openOSFiles([]string{dir})
	if !m.launching() {
		t.Fatal("openOSFiles on directory did not open a launch tab")
	}
	foundDir := false
	for _, l := range m.sessions.launches {
		if signal.Peek(l.Form).Project == dir {
			foundDir = true
		}
	}
	if !foundDir {
		t.Fatalf("no launch tab prefilled with project %q", dir)
	}

	// instanceID matches ggui.toml default when MAKO_HOME and addr are empty,
	// and scopes deterministically otherwise.
	t.Setenv("MAKO_HOME", "")
	if got := instanceID(""); got != appInstanceID {
		t.Fatalf("default instanceID = %q, want %q", got, appInstanceID)
	}
	scoped1 := instanceID("/tmp/custom.sock")
	scoped2 := instanceID("/tmp/other.sock")
	if scoped1 == appInstanceID || scoped1 == scoped2 || !strings.HasPrefix(scoped1, appInstanceID+".") {
		t.Fatalf("scoped instanceIDs = %q, %q", scoped1, scoped2)
	}
}

func TestPlatformV16ThemeSetColorAndBackdropClear(t *testing.T) {
	for _, pal := range []skin.Palette{skin.Dark, skin.Light} {
		th := skin.Theme(pal)
		env := th.Apply(ggui.Env{})
		checks := []struct {
			name string
			tok  uitheme.Color
			want color.RGBA
		}{
			{"Surface0", skin.Surface0, pal.Surface0},
			{"Sidebar", skin.Sidebar, pal.Sidebar},
			{"Surface3", skin.Surface3, pal.Surface3},
			{"SidebarSel", skin.SidebarSel, pal.SidebarSelected},
			{"ExtraMuted", skin.ExtraMuted, pal.ExtraMuted},
			{"AccentBright", skin.AccentBright, pal.AccentBright},
			{"DotRunning", skin.DotRunning, pal.DotRunning},
			{"DotExited", skin.DotExited, pal.DotExited},
			{"DotDown", skin.DotDown, pal.DotDown},
			{"DotWaiting", skin.DotWaiting, pal.DotWaiting},
			{"DotDone", skin.DotDone, pal.DotDone},
			{"DiffAdded", skin.DiffAdded, pal.DiffAdded},
			{"DiffRemoved", skin.DiffRemoved, pal.DiffRemoved},
			{"DiffModified", skin.DiffModified, pal.DiffModified},
			{"DiffAddedBg", skin.DiffAddedBg, pal.DiffAddedBg},
			{"DiffRemovedBg", skin.DiffRemovedBg, pal.DiffRemovedBg},
		}
		for _, tc := range checks {
			got := ggui.ResolveColor(tc.tok, env)
			if got != tc.want {
				t.Errorf("%s/%s = %v, want %v", pal.Name, tc.name, got, tc.want)
			}
		}

		bv := &backdropView{}
		clearedEnv := bv.clearSurfaces(env)
		if got := ggui.ResolveColor(skin.Surface0, clearedEnv); got != (color.RGBA{}) {
			t.Errorf("%s clearSurfaces Surface0 = %v, want transparent", pal.Name, got)
		}
		if got := ggui.ResolveColor(skin.Sidebar, clearedEnv); got != (color.RGBA{}) {
			t.Errorf("%s clearSurfaces Sidebar = %v, want transparent", pal.Name, got)
		}
		if got := ggui.ResolveColor(skin.DotRunning, clearedEnv); got != pal.DotRunning {
			t.Errorf("%s clearSurfaces altered DotRunning = %v, want %v", pal.Name, got, pal.DotRunning)
		}
	}
}

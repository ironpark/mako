package gui

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestLaunchablesGroupProfilesUnderTheirAgent(t *testing.T) {
	got := launchables([]string{"aider", "claude", "claude:opus", "claude:work", "codex", "shell"})
	want := []launchable{
		{Agent: "shell"},
		{Agent: "claude", Profiles: []string{"opus", "work"}},
		{Agent: "codex"},
		{Agent: "aider"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("launchables = %+v, want %+v", got, want)
	}
}

// launcherApp opens the window on a daemon of its own, with claude as a
// shell with an opus profile, and waits for it to connect.
func launcherApp(t *testing.T, pr prefs) (*model, *ggui.Probe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Command: []string{"sh"}, Profiles: []agentspec.Profile{{Name: "opus"}}},
	}
	// A plain sh, not the login shell, whose startup may run commands in
	// the foreground and so seem busy at random. The shell is configured
	// apart from the agents: an agent named shell is replaced by it.
	cfg.Shell = agentspec.Shell{Command: []string{"/bin/sh"}}
	pr.DaemonMode, pr.Language = "auto", "en"
	if err := savePrefs(pr.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx, cancel := context.WithCancel(context.Background())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	t.Cleanup(func() {
		m.shutdown()
		p.Close()
		cancel()
	})
	probeUntil(t, p, "the window to reach the app's daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	return m, p
}

// The + fans out launchers that start an agent with a click, without
// asking where: an agent with profiles first offers them in a menu.
func TestQuickLauncherStartsAProfileWithoutAsking(t *testing.T) {
	home := t.TempDir()
	m, p := launcherApp(t, prefs{DefaultProject: home})

	if _, ok := p.Find("New claude session"); ok {
		t.Fatal("the launchers show before the pointer comes to the +")
	}
	plus, ok := p.Find("New session…")
	if !ok {
		t.Fatal("no + after the tabs")
	}
	p.Move(plus.Center())
	p.Frame()
	p.Advance(time.Second)
	menu, ok := p.Find("New claude session")
	if !ok {
		t.Fatal("the + fans out no launcher for claude")
	}
	p.Click(menu.Center())
	p.Frame()
	item, ok := p.Find("claude · opus")
	if !ok {
		t.Fatal("the launcher shows no menu of claude's profiles")
	}
	p.Click(item.Center())
	probeUntil(t, p, "the session", func() bool { return m.layout.peekActiveTab() != "" })
	s, _ := m.session(m.layout.peekActiveTab())
	if s.GetAgent() != "claude" || s.GetProfile() != "opus" || s.GetProject() != home {
		t.Fatalf("started %s:%s in %q, want claude:opus in %q", s.GetAgent(), s.GetProfile(), s.GetProject(), home)
	}
	if m.launching() {
		t.Fatal("the launcher opened the new session's tab")
	}
}

// A click on the + opens the new session's tab; the
// launchers it fans out go back in once the pointer leaves.
func TestPlusOpensTheDialogAndFoldsItsLaunchers(t *testing.T) {
	m, p := launcherApp(t, prefs{DefaultProject: t.TempDir()})
	plus, ok := p.Find("New session…")
	if !ok {
		t.Fatal("no + after the tabs")
	}
	p.Move(plus.Center())
	p.Frame()
	p.Advance(time.Second)
	launcher, ok := p.Find("New terminal")
	if !ok {
		t.Fatal("the + fans out no terminal launcher")
	}
	if launcher.Rect.Origin.X <= plus.Rect.Origin.X {
		t.Fatalf("launcher at %v, want right of the + at %v", launcher.Rect, plus.Rect)
	}
	p.Move(ggui.Pt(600, 600))
	p.Frame()
	p.Advance(time.Second)
	p.Frame()
	if _, ok := p.Find("New terminal"); ok {
		t.Fatal("the launchers stay out after the pointer left")
	}
	p.Click(plus.Center())
	p.Frame()
	if !isLaunchTab(m.layout.peekActiveTab()) {
		t.Fatal("a click on the + did not show the new session's tab")
	}
}

// A session asked for without a working directory starts in the node's home.
func TestSessionWithoutADirectoryStartsAtHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, p := launcherApp(t, prefs{})
	m.launch("shell", "", "")
	probeUntil(t, p, "the session", func() bool { return m.layout.peekActiveTab() != "" })
	if s, _ := m.session(m.layout.peekActiveTab()); s.GetProject() != home {
		t.Fatalf("started in %q, want the home folder %q", s.GetProject(), home)
	}
}

// Closing a tab ends its session, after asking while a command runs in
// it; a shell at its prompt closes at once.
func TestClosingATabEndsItsSession(t *testing.T) {
	m, p := launcherApp(t, prefs{DefaultProject: t.TempDir(), ConfirmKill: true})
	idle := func(want bool) func() bool {
		return func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c, err := m.link.client(ctx)
			if err != nil {
				return false
			}
			list, err := c.Sessions(ctx)
			s, ok := sessionIn(list, m.layout.peekActiveTab())
			return err == nil && ok && s.GetIdle() == want
		}
	}
	// At its prompt, drawn: a shell still starting is idle too, and a
	// command typed then may be lost.
	prompt := func() bool {
		conn := m.sessions.conns[m.layout.peekActiveTab()]
		if conn == nil {
			return false
		}
		text, _ := conn.PlainText()
		return strings.TrimSpace(text) != "" && idle(true)()
	}
	m.launch("shell", "", "")
	probeUntil(t, p, "the session", func() bool { return len(m.layout.peekTabs()) == 1 && m.sessions.conns[m.layout.peekActiveTab()] != nil })
	probeUntil(t, p, "its prompt", prompt)
	m.sessions.conns[m.layout.peekActiveTab()].SendText("sleep 30")
	probeUntil(t, p, "the command", idle(false))
	// The tab goes by the title the shell gives its terminal, where its
	// rc file sets one, as bash's on Ubuntu does.
	// The title may come while the test looks, so it looks again, with a
	// frame between, until the tab drawn goes by the title it has now.
	// Its close button shows once the pointer is over the tab.
	id := m.layout.peekActiveTab()
	var x ggui.Found
	probeUntil(t, p, "a close button on the tab", func() bool {
		s, _ := m.session(id)
		label := sessionTitle(s, signal.Peek(m.sessions.Titles)[id])
		// The sidebar names the session too; the tab is one of those.
		for _, f := range p.FindAll("") {
			if f.Label != label {
				continue
			}
			p.Move(f.Center())
			if r, ok := p.Find(Tf("Close %s", label)); ok {
				x = r
				return true
			}
		}
		return false
	})
	p.Click(x.Center())
	probeUntil(t, p, "the question", func() bool { return signal.Peek(m.overlays.Confirmation).Title != "" })
	answerConfirm(m) // as the dialog's button does
	probeUntil(t, p, "the session to end", func() bool {
		return len(m.layout.peekTabs()) == 0 && len(signal.Peek(m.sessions.Sessions)) == 0
	})

	m.launch("shell", "", "")
	probeUntil(t, p, "another session", func() bool { return len(m.layout.peekTabs()) == 1 })
	probeUntil(t, p, "its prompt", prompt)
	m.askKill(m.layout.peekActiveTab())
	probeUntil(t, p, "the idle shell to end", func() bool {
		return len(m.layout.peekTabs()) == 0 && len(signal.Peek(m.sessions.Sessions)) == 0
	})
	if signal.Peek(m.overlays.Confirmation).Title != "" {
		t.Fatal("asked before closing a shell at its prompt")
	}
}

// The usage card over a live terminal, which holds the keyboard, opens its
// detail on hover alone, wherever the layout puts the card.
func TestUsageDetailOverTheTerminalOpensOnHoverAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m, p := launcherApp(t, prefs{DefaultProject: t.TempDir(), UsageOverlay: true})
	m.launch("claude", "", "")
	probeUntil(t, p, "the session", func() bool {
		id := m.layout.peekActiveTab()
		_, listed := m.session(id)
		return listed && m.sessions.conns[id] != nil
	})
	state := m.usageState(m.layout.peekActiveTab())
	state.loading = true
	u := &protocol.Usage{Input: 1000, Output: 500, Context: 50000, Window: 200000}
	signal.Set(state.usage, u)
	p.Frame()
	p.Advance(2 * time.Second)
	p.Frame()
	card, ok := p.Semantics().Find(ggui.RoleText, Tf("%d%%", 25))
	if !ok {
		t.Fatal("no usage card over the terminal")
	}
	detail := func() bool {
		_, ok := p.Semantics().Find(ggui.RoleText, usageDetail(u, signal.Peek(m.sessions.Minute)))
		return ok
	}
	if detail() {
		t.Fatal("the terminal's focus opened the card's detail")
	}
	p.Move(card.Rect.Origin.Add(ggui.Pt(card.Rect.Size.W/2, card.Rect.Size.H/2)))
	p.Frame()
	p.Advance(time.Second)
	if !detail() {
		t.Fatal("hover does not open the card's detail")
	}
}

func TestQuickLaunchersWrapInEvenRowsOfFour(t *testing.T) {
	for n, want := range map[int][2]int{1: {1, 1}, 4: {4, 1}, 5: {3, 2}, 6: {3, 2}, 7: {4, 2}, 8: {4, 2}, 9: {3, 3}, 10: {4, 3}, 13: {4, 4}} {
		if cols, rows := launchGrid(n); cols != want[0] || rows != want[1] {
			t.Errorf("%d launchers set out %d×%d; want %d×%d", n, rows, cols, want[1], want[0])
		}
	}
}

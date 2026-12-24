package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestFollowUpBehaviorSaves(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return generalSettings(m) }, ggui.Sz(1000, 4000))
	defer p.Close()
	p.Frame()
	for _, c := range []struct{ label, want string }{{"Queue", config.FollowUpQueue}, {"Steer", config.FollowUpSteer}} {
		at, ok := p.Find(T(c.label))
		if !ok {
			t.Fatalf("no %s on the General page:\n%s", c.label, p.Semantics().String())
		}
		p.Click(at.Center())
		p.Frame()
		m.persist.sync()
		loaded, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if followUpOf(loaded) != c.want || followUpOf(m.cfg) != c.want {
			t.Fatalf("saved %q, held %q, want %q", loaded.FollowUp, m.cfg.FollowUp, c.want)
		}
	}
}

func TestFollowUpMode(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	for _, c := range []struct {
		setting string
		other   bool
		want    protocol.SubmitMode
	}{
		{config.FollowUpSteer, false, protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED},
		{config.FollowUpSteer, true, protocol.SubmitMode_SUBMIT_MODE_QUEUE},
		{config.FollowUpQueue, false, protocol.SubmitMode_SUBMIT_MODE_QUEUE},
		{config.FollowUpQueue, true, protocol.SubmitMode_SUBMIT_MODE_STEER},
	} {
		signal.Set(m.settings.FollowUp, c.setting)
		if got := m.followUpMode(c.other); got != c.want {
			t.Errorf("%s, other %v: %v, want %v", c.setting, c.other, got, c.want)
		}
	}
}

// ⌘Enter, Ctrl+Enter off macOS, reaches a working agent's terminal ahead of
// the window's shortcut on it, which it is left to while an approval waits.
func TestOtherSubmitInTheTerminal(t *testing.T) {
	m := newShortcutsTestModel(t)
	p := newShortcutsProbe(t, m)
	link := attachFakeShellSession(t, m, "s1", "")
	set := func(status protocol.AgentStatus, approval *protocol.Approval) {
		s := proto.CloneOf(m.sessions.peekList()[0])
		s.Agent, s.Status, s.Approval = "codex", status, approval
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		p.Frame()
	}
	set(protocol.AgentWorking, nil)
	m.showTab("s1")
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	p.Frame()
	p.Frame()

	p.Key("cmd+enter")
	if got := link.typed(); got != "\t" {
		t.Fatalf("while working it typed %q, want Codex's queue key", got)
	}
	set(protocol.AgentIdle, nil)
	p.Key("cmd+enter")
	if got := link.typed(); got != "\r" {
		t.Fatalf("at rest it typed %q, want Enter", got)
	}
	set(protocol.AgentWaiting, &protocol.Approval{Id: "a1", Tool: "Bash"})
	if keys := m.otherSubmitKeys("s1"); keys != nil {
		t.Fatalf("with an approval waiting it types %q", keys)
	}
}

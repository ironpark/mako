package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestGoalBannerDisplaysAndOpensEditDialog(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	old := i18n.Current()
	i18n.Set("en")
	t.Cleanup(func() { i18n.Set(old) })

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:    "s1",
		State: protocol.StateRunning,
		Agent: "codex",
		Goal: &protocol.GoalStatus{
			Source:         "codex",
			Status:         protocol.GoalActive,
			Text:           "ship unified goal status",
			ProviderStatus: "paused",
			CanEdit:        true,
			CanClear:       true,
		},
	}})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(widget.Column(goalBanner(m, "s1")).Stretch(), goalDialog(m)).Expand()
	}, ggui.Sz(700, 600))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	sem := p.Semantics()
	if _, ok := sem.Find(ggui.RoleText, "Goal · Paused"); !ok {
		t.Fatal("expected Goal · Paused label in goalBanner")
	}
	if _, ok := sem.Find(ggui.RoleText, "ship unified goal status"); !ok {
		t.Fatal("expected goal objective text in goalBanner")
	}
	editBtn, ok := sem.Find(ggui.RoleButton, "Edit goal")
	if !ok {
		t.Fatal("expected Edit goal button")
	}
	if _, ok := sem.Find(ggui.RoleButton, "Clear goal"); !ok {
		t.Fatal("expected Clear goal button")
	}

	p.Click(editBtn.Rect.Center())
	p.Frame()
	if !signal.Peek(m.overlays.GoalOpen) || signal.Peek(m.overlays.GoalText) != "ship unified goal status" {
		t.Fatalf("goalDialog did not open prefilled: open=%v text=%q", signal.Peek(m.overlays.GoalOpen), signal.Peek(m.overlays.GoalText))
	}

	// Empty submission sets a validation error without closing.
	signal.Set(m.overlays.GoalText, "   ")
	m.submitGoal()
	if signal.Peek(m.overlays.GoalErr) == "" || !signal.Peek(m.overlays.GoalOpen) {
		t.Fatalf("expected empty objective error, open=%v err=%q", signal.Peek(m.overlays.GoalOpen), signal.Peek(m.overlays.GoalErr))
	}

	// Inactive goal hides the banner.
	signal.Set(m.overlays.GoalOpen, false)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:    "s1",
		State: protocol.StateRunning,
		Agent: "codex",
		Goal: &protocol.GoalStatus{
			Source: "codex",
			Status: protocol.GoalInactive,
			Reason: protocol.GoalReasonCleared,
		},
	}})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, "ship unified goal status"); ok {
		t.Fatal("cleared goal should not remain visible in goalBanner")
	}
}

func TestGoalBannerReactsToConnAndNodesUpdates(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	old := i18n.Current()
	i18n.Set("en")
	t.Cleanup(func() { i18n.Set(old) })

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:            "s-omp",
		NodeId:        "peer-1",
		State:         protocol.StateRunning,
		Agent:         "omp",
		Headless:      true,
		AgentProtocol: "omp_rpc",
		Goal: &protocol.GoalStatus{
			Source:         "omp_rpc",
			Status:         protocol.GoalActive,
			Text:           "run parity check",
			ProviderStatus: "active",
			SourceRevision: "rev-1",
			CanPause:       true,
			CanDrop:        true,
		},
	}})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(goalBanner(m, "s-omp")).Stretch()
	}, ggui.Sz(700, 120))
	defer p.Close()
	p.Frame()

	// Initially Conn/Nodes are empty: neither parity nor legacy OMP controls are shown.
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Pause goal"); ok {
		t.Fatal("Pause goal should not appear before Conn/Nodes report node revision")
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Drop goal"); ok {
		t.Fatal("Drop goal should not appear before Conn/Nodes report node revision")
	}

	// Updating Conn and Nodes while the goal is displayed must reactively show Pause & Drop.
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "self", Revision: protocol.RevisionProviderParity}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "peer-1", Revision: protocol.RevisionProviderParity}})
	p.Frame()

	if _, ok := p.Semantics().Find(ggui.RoleButton, "Pause goal"); !ok {
		t.Fatalf("expected Pause goal after Conn/Nodes updated:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Drop goal"); !ok {
		t.Fatalf("expected Drop goal after Conn/Nodes updated:\n%s", p.Semantics().String())
	}
}

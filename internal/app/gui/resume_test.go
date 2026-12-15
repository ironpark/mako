package gui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestShouldDropConnOnTransition(t *testing.T) {
	cases := []struct {
		prev, next protocol.SessionState
		want       bool
	}{
		{protocol.StateRunning, protocol.StateStopped, true},
		{protocol.StateExited, protocol.StateRunning, true},
		{protocol.StateExited, protocol.StateStarting, true},
		{protocol.StateExited, protocol.StateStopped, true},
		{protocol.StateRunning, protocol.StateExited, false},
		{protocol.StateRunning, protocol.StateRunning, false},
		{protocol.StateExited, protocol.StateExited, false},
		{protocol.StateStopped, protocol.StateStopped, false},
		{protocol.StateStopped, protocol.StateRunning, false},
	}
	for _, tc := range cases {
		if got := shouldDropConnOnTransition(tc.prev, tc.next); got != tc.want {
			t.Errorf("shouldDropConnOnTransition(%q, %q) = %v, want %v", tc.prev, tc.next, got, tc.want)
		}
	}
}

func TestExitedCardAndBarRenderAndRespectRevision(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:             "s1",
		NodeId:         "n1",
		Agent:          "agy",
		State:          protocol.StateExited,
		ExitCode:       proto.Int64(134),
		ConversationId: "conv-123",
	}})

	p := ggui.ProbeBuilder(func() ggui.Widget { return exitedCard(m, "s1") }, ggui.Sz(640, 260))
	defer p.Close()
	p.Frame()
	sem := p.Semantics().String()
	if !strings.Contains(sem, Tf("Process exited with code %d", 134)) {
		t.Fatalf("exitedCard missing exit code title:\n%s", sem)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Resume session")); !ok {
		t.Fatalf("exitedCard missing Resume session button:\n%s", sem)
	}

	// Terminal view exitedBar renders the same action.
	pb := ggui.ProbeBuilder(func() ggui.Widget { return exitedBar(m, "s1") }, ggui.Sz(640, 80))
	defer pb.Close()
	pb.Frame()
	if _, ok := pb.Semantics().Find(ggui.RoleButton, T("Resume session")); !ok {
		t.Fatalf("exitedBar missing Resume session button:\n%s", pb.Semantics().String())
	}

	// Without a conversation ID, the button offers Restart session.
	p.Post(func() {
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
			Id:     "s1",
			NodeId: "n1",
			Agent:  "shell",
			State:  protocol.StateExited,
		}})
	})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Restart session")); !ok {
		t.Fatalf("exitedCard missing Restart session button for shell:\n%s", p.Semantics().String())
	}

	// An older daemon hides the Resume button while still showing the exited note.
	p.Post(func() {
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession - 1}})
	})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Restart session")); ok {
		t.Fatalf("exitedCard should hide Restart session on older daemon:\n%s", p.Semantics().String())
	}

	// Returning to StateRunning collapses the card cleanly.
	p.Post(func() {
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession}})
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
			Id:     "s1",
			NodeId: "n1",
			Agent:  "agy",
			State:  protocol.StateRunning,
		}})
	})
	p.Frame()
	if strings.Contains(p.Semantics().String(), T("Session exited")) {
		t.Fatalf("exitedCard still shown after resuming:\n%s", p.Semantics().String())
	}
}

func TestApplyResumedSessionDropsExitedConnAndRedials(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(func()) {}
	m.link.setDaemon(filepath.Join(t.TempDir(), "none"))

	link := newFakeLink()
	conn, err := newTermConn("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	close(link.in)
	for !conn.Failed() {
		time.Sleep(time.Millisecond)
	}
	defer conn.Close()

	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s1", State: protocol.StateExited}})
	m.sessions.dialing["s1"] = true
	m.showTab("s1")
	delete(m.sessions.dialing, "s1")
	m.sessions.conns["s1"] = conn
	signal.Set(m.sessions.Attached, []string{"s1"})
	m.sessions.redials["s1"] = redial{next: time.Now().Add(time.Minute), delay: time.Minute}

	m.applyResumedSession(&protocol.SessionInfo{Id: "s1", State: protocol.StateRunning})

	if m.sessions.conns["s1"] != nil {
		t.Fatal("stale exited terminal connection was not dropped")
	}
	if !m.sessions.dialing["s1"] {
		t.Fatal("resumed visible tab did not start re-attaching immediately")
	}
	if _, hasBackoff := m.sessions.redials["s1"]; hasBackoff && m.sessions.redials["s1"].delay >= time.Minute {
		t.Fatalf("old redial backoff was not cleared: %+v", m.sessions.redials["s1"])
	}
	if s, ok := m.session("s1"); !ok || s.GetState() != protocol.StateRunning {
		t.Fatalf("session state = %+v, want running", s)
	}
}

func TestExitedCardRevisionRequiresLocalAndPeer(t *testing.T) {
	const rev = protocol.RevisionResumeSession
	cases := []struct {
		name   string
		self   *protocol.Node
		nodes  []*protocol.Node
		nodeID string
		want   bool
	}{
		{
			name:   "local_supported",
			self:   &protocol.Node{Id: "local", Revision: rev},
			nodeID: "local",
			want:   true,
		},
		{
			name:   "local_too_old",
			self:   &protocol.Node{Id: "local", Revision: rev - 1},
			nodeID: "local",
			want:   false,
		},
		{
			name:   "local_nil_remote_supported",
			self:   nil,
			nodes:  []*protocol.Node{{Id: "peer", Revision: rev}},
			nodeID: "peer",
			want:   false,
		},
		{
			name:   "local_old_remote_supported",
			self:   &protocol.Node{Id: "local", Revision: rev - 1},
			nodes:  []*protocol.Node{{Id: "peer", Revision: rev}},
			nodeID: "peer",
			want:   false,
		},
		{
			name:   "local_supported_remote_old",
			self:   &protocol.Node{Id: "local", Revision: rev},
			nodes:  []*protocol.Node{{Id: "peer", Revision: rev - 1}},
			nodeID: "peer",
			want:   false,
		},
		{
			name:   "local_supported_remote_supported",
			self:   &protocol.Node{Id: "local", Revision: rev},
			nodes:  []*protocol.Node{{Id: "peer", Revision: rev}},
			nodeID: "peer",
			want:   true,
		},
		{
			name:   "local_supported_unknown_peer",
			self:   &protocol.Node{Id: "local", Revision: rev},
			nodes:  []*protocol.Node{{Id: "other", Revision: rev}},
			nodeID: "peer",
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nodeSupportsRevision(connState{OK: tc.self != nil, Self: tc.self}, tc.nodes, tc.nodeID, rev)
			if got != tc.want {
				t.Fatalf("nodeSupportsRevision = %v, want %v", got, tc.want)
			}
		})
	}

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:     "s-remote",
		NodeId: "peer",
		Agent:  "agy",
		State:  protocol.StateExited,
	}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "peer", Revision: rev}})
	signal.Set(m.layout.Selected, "s-remote")

	findResumeCmd := func() command {
		for _, c := range m.commands() {
			if c.ID == "Resume session" {
				return c
			}
		}
		t.Fatal("Resume session command not found in palette")
		return command{}
	}

	// Local daemon too old to forward ResumeSession even though remote peer supports it.
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Revision: rev - 1}})
	if m.canResume("s-remote") {
		t.Fatal("canResume = true when local daemon revision < RevisionResumeSession")
	}
	if !findResumeCmd().Disabled {
		t.Fatal("palette Resume session should be disabled when local daemon is too old")
	}

	// Both local daemon and remote peer support ResumeSession.
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Revision: rev}})
	if !m.canResume("s-remote") {
		t.Fatal("canResume = false when both local and peer support RevisionResumeSession")
	}
	if findResumeCmd().Disabled {
		t.Fatal("palette Resume session should be enabled when resumable and not resuming")
	}

	// Command palette disables Resume session while a resume RPC is in flight.
	m.setResuming("s-remote", true)
	if !findResumeCmd().Disabled {
		t.Fatal("palette Resume session should be disabled while ResumeSession is in flight")
	}
}

func TestExitedCardTransientStoppedWhileResuming(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:             "s1",
		NodeId:         "n1",
		Agent:          "agy",
		State:          protocol.StateExited,
		ConversationId: "conv-1",
	}})

	p := ggui.ProbeBuilder(func() ggui.Widget { return exitedCard(m, "s1") }, ggui.Sz(640, 260))
	defer p.Close()
	p.Frame()

	// While resuming, a transient StateStopped poll must keep showing "Resuming…".
	p.Post(func() {
		m.setResuming("s1", true)
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
			Id:             "s1",
			NodeId:         "n1",
			Agent:          "agy",
			State:          protocol.StateStopped,
			ConversationId: "conv-1",
		}})
	})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Resuming…")); !ok {
		t.Fatalf("exitedCard lost Resuming… button during transient StateStopped:\n%s", p.Semantics().String())
	}

	// Clearing resuming while still stopped collapses the card.
	p.Post(func() {
		m.setResuming("s1", false)
	})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Resuming…")); ok {
		t.Fatalf("exitedCard still shown after resuming cleared in StateStopped:\n%s", p.Semantics().String())
	}
}

func TestApplyResumedAttachVisibleSkipsWhileResuming(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(func()) {}
	m.link.setDaemon(filepath.Join(t.TempDir(), "none"))

	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", State: protocol.StateStopped},
		{Id: "s2", NodeId: "n1", State: protocol.StateStopped},
	})
	m.sessions.dialing["s1"] = true
	m.showTab("s1")
	delete(m.sessions.dialing, "s1")

	otherKey := layoutKey(allSpaceID, "project:/work/other")
	m.ws.layouts[otherKey] = &layoutNode{
		ID:    1,
		Group: &tabGroup{ID: 7, Tabs: []string{"s2"}, Active: "s2"},
	}
	signal.Set(m.layout.DetachedPanes, map[paneRef]bool{{Key: otherKey, GroupID: 7}: true})

	m.setResuming("s1", true)
	m.setResuming("s2", true)
	m.attachVisible()

	if m.sessions.dialing["s1"] {
		t.Fatal("attachVisible dialed main-window tab s1 while ResumeSession was in flight")
	}
	if m.sessions.dialing["s2"] {
		t.Fatal("attachVisibleMultiWindow dialed detached pane tab s2 while ResumeSession was in flight")
	}
	if _, has := m.sessions.redials["s1"]; has {
		t.Fatalf("attachVisible consumed redial backoff for resuming tab s1: %+v", m.sessions.redials["s1"])
	}
	if _, has := m.sessions.redials["s2"]; has {
		t.Fatalf("attachVisibleMultiWindow consumed redial backoff for resuming tab s2: %+v", m.sessions.redials["s2"])
	}

	// Once ResumeSession finishes, attachVisible dials both tabs.
	m.setResuming("s1", false)
	m.setResuming("s2", false)
	m.attachVisible()
	if !m.sessions.dialing["s1"] {
		t.Fatal("attachVisible did not dial s1 after resuming finished")
	}
	if !m.sessions.dialing["s2"] {
		t.Fatal("attachVisibleMultiWindow did not dial s2 after resuming finished")
	}
}

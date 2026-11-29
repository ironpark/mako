package gui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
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
	m.Conn.Set(connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession}})
	m.Sessions.Set([]*protocol.SessionInfo{{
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
		m.Sessions.Set([]*protocol.SessionInfo{{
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
		m.Conn.Set(connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession - 1}})
	})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Restart session")); ok {
		t.Fatalf("exitedCard should hide Restart session on older daemon:\n%s", p.Semantics().String())
	}

	// Returning to StateRunning collapses the card cleanly.
	p.Post(func() {
		m.Conn.Set(connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionResumeSession}})
		m.Sessions.Set([]*protocol.SessionInfo{{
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
	for !conn.failed() {
		time.Sleep(time.Millisecond)
	}
	defer conn.close()

	m.Sessions.Set([]*protocol.SessionInfo{{Id: "s1", State: protocol.StateExited}})
	m.dialing["s1"] = true
	m.showTab("s1")
	delete(m.dialing, "s1")
	m.conns["s1"] = conn
	m.Attached.Set([]string{"s1"})
	m.redials["s1"] = redial{next: time.Now().Add(time.Minute), delay: time.Minute}

	m.applyResumedSession(&protocol.SessionInfo{Id: "s1", State: protocol.StateRunning})

	if m.conns["s1"] != nil {
		t.Fatal("stale exited terminal connection was not dropped")
	}
	if !m.dialing["s1"] {
		t.Fatal("resumed visible tab did not start re-attaching immediately")
	}
	if _, hasBackoff := m.redials["s1"]; hasBackoff && m.redials["s1"].delay >= time.Minute {
		t.Fatalf("old redial backoff was not cleared: %+v", m.redials["s1"])
	}
	if s, ok := m.session("s1"); !ok || s.GetState() != protocol.StateRunning {
		t.Fatalf("session state = %+v, want running", s)
	}
}

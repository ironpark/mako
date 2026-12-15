package gui

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func attachMockDaemonClient(t *testing.T, m *model, node *protocol.Node, onSend func(*protocol.Send) (*protocol.SessionInfo, error)) {
	t.Helper()
	cli, err := client.DialFunc(t.Context(), func(context.Context) (net.Conn, error) {
		cConn, sConn := net.Pipe()
		go func() {
			defer sConn.Close()
			s := transport.NewStream(sConn)
			if _, err := s.Recv(); err != nil {
				return
			}
			if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: node}); err != nil {
				return
			}
			env, err := s.Recv()
			if err != nil {
				return
			}
			switch env.Type() {
			case protocol.TypeSend:
				req, err := protocol.Body[*protocol.Send](env)
				if err != nil {
					_ = protocol.WriteError(s, env.GetId(), err)
					return
				}
				info, err := onSend(req)
				if err != nil {
					_ = protocol.WriteError(s, env.GetId(), err)
					return
				}
				if info == nil {
					info = &protocol.SessionInfo{Id: req.GetSessionId()}
				}
				_ = s.Send(protocol.TypeSessionInfo, env.GetId(), info)
			}
		}()
		return cConn, nil
	})
	if err != nil {
		t.Fatalf("DialFunc: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	m.link.mu.Lock()
	m.link.cli = cli
	m.link.mu.Unlock()
	m.link.statusMu.Lock()
	m.link.linked = true
	m.link.statusMu.Unlock()
}

func TestQueueSteerComposerButtonsAndSubmissionModes(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	ht := newHostTest(t)
	m := ht.m
	state := ht.state

	// Set session s to running + CapQueueSteer + Idle initially.
	setSession := func(status protocol.AgentStatus, caps uint32) {
		m.sessions.Sessions.Set([]*protocol.SessionInfo{{
			Id:      "s",
			NodeId:  "n",
			Agent:   "codex",
			Project: "/tmp",
			State:   protocol.StateRunning,
			Status:  status,
			Caps:    protocol.CapChat | caps,
		}})
	}
	setSession(protocol.AgentIdle, protocol.CapQueueSteer)
	m.sessions.Attached.Set([]string{"s"})
	m.link.statusMu.Lock()
	m.link.linked = true
	m.link.statusMu.Unlock()

	p := ggui.ProbeBuilder(func() ggui.Widget { return composer(m, "s", state) }, ggui.Sz(700, 320))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	waitPrompts := func(wantCount int) []*protocol.HostSendPrompt {
		t.Helper()
		var out []*protocol.HostSendPrompt
		probeUntil(t, p, "sent prompts", func() bool {
			ht.mu.Lock()
			defer ht.mu.Unlock()
			out = out[:0]
			for _, act := range ht.sent {
				if sp := act.GetSendPrompt(); sp != nil {
					out = append(out, sp)
				}
			}
			return len(out) >= wantCount
		})
		return out
	}

	// 1. Idle: primary button is "Send", no "Steer with draft" button.
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Send"); !ok {
		t.Fatalf("idle session missing Send button:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Steer with draft"); ok {
		t.Fatal("idle session unexpectedly showed Steer with draft button")
	}

	// 2. Working + empty draft: primary button is "Stop", no "Steer with draft" button.
	setSession(protocol.AgentWorking, protocol.CapQueueSteer)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Stop"); !ok {
		t.Fatalf("working empty-draft session missing Stop button:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Steer with draft"); ok {
		t.Fatal("working empty-draft session unexpectedly showed Steer with draft button")
	}

	// 3. Working + non-empty draft on CapQueueSteer session: shows BOTH "Steer with draft" AND "Queue".
	m.setComposerDraft("s", "queue this next")
	p.Frame()
	steerBtn, hasSteer := p.Semantics().Find(ggui.RoleButton, "Steer with draft")
	queueBtn, hasQueue := p.Semantics().Find(ggui.RoleButton, "Queue")
	if !hasSteer || !hasQueue {
		t.Fatalf("working CapQueueSteer composer missing Steer (%v) or Queue (%v):\n%s", hasSteer, hasQueue, p.Semantics().String())
	}
	if steerBtn.Rect.Origin.X >= queueBtn.Rect.Origin.X {
		t.Fatalf("expected Steer button (x=%.1f) to sit left of Queue button (x=%.1f)", steerBtn.Rect.Origin.X, queueBtn.Rect.Origin.X)
	}

	// Clicking Queue submits HostSendPrompt with SUBMIT_MODE_QUEUE.
	p.Click(queueBtn.Rect.Center())
	prompts := waitPrompts(1)
	if prompts[0].GetText() != "queue this next" || prompts[0].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_QUEUE {
		t.Fatalf("after Queue click: prompts = %+v, want text='queue this next' mode=SUBMIT_MODE_QUEUE", prompts)
	}

	// 4. Clicking Steer with draft submits HostSendPrompt with SUBMIT_MODE_STEER.
	m.setComposerDraft("s", "steer mid-turn")
	p.Frame()
	steerBtn, _ = p.Semantics().Find(ggui.RoleButton, "Steer with draft")
	p.Click(steerBtn.Rect.Center())
	prompts = waitPrompts(2)
	if prompts[1].GetText() != "steer mid-turn" || prompts[1].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_STEER {
		t.Fatalf("after Steer click: prompts = %+v, want second mode=SUBMIT_MODE_STEER", prompts)
	}

	// 5. Ctrl+Enter while working triggers STEER; plain Enter triggers QUEUE.
	field, ok := p.Semantics().Find(ggui.RoleTextField, "Message")
	if !ok {
		t.Fatal("missing Message field")
	}
	p.Click(field.Rect.Center())
	m.setComposerDraft("s", "ctrl-enter steer")
	p.Frame()
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyEnter)
	_ = waitPrompts(3)

	m.setComposerDraft("s", "plain-enter queue")
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	prompts = waitPrompts(4)

	if prompts[2].GetText() != "ctrl-enter steer" || prompts[2].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_STEER {
		t.Fatalf("Ctrl+Enter prompt = %+v, want SUBMIT_MODE_STEER", prompts[2])
	}
	if prompts[3].GetText() != "plain-enter queue" || prompts[3].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_QUEUE {
		t.Fatalf("plain Enter while working = %+v, want SUBMIT_MODE_QUEUE", prompts[3])
	}

	// 6. Without CapQueueSteer (e.g. single-submit TUI), working + draft shows regular Send (SUBMIT_MODE_UNSPECIFIED).
	setSession(protocol.AgentWorking, 0)
	m.setComposerDraft("s", "normal send")
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Send"); !ok {
		t.Fatal("expected regular Send button when CapQueueSteer is absent")
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Steer with draft"); ok {
		t.Fatal("unexpected Steer button when CapQueueSteer is absent")
	}
}

func TestTUIActionsInPaletteAndSlashMenu(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	selfNode := &protocol.Node{Id: "n1", Revision: protocol.RevisionQueueSteer}
	m.sessions.Conn.Set(connState{OK: true, Self: selfNode})
	m.sessions.Nodes.Set([]*protocol.Node{selfNode})
	m.sessions.Sessions.Set([]*protocol.SessionInfo{{
		Id:      "s1",
		NodeId:  "n1",
		Agent:   "claude",
		Project: "/work",
		State:   protocol.StateRunning,
		Caps:    protocol.CapChat | protocol.CapQueueSteer,
		Controls: &protocol.AgentControls{
			TuiActions: []string{
				agent.TUIActionToggleTranscript,
				agent.TUIActionBackgroundTasks,
				agent.TUIActionRewind,
			},
		},
	}})
	m.selectSession("s1")
	m.setChatMode("s1", true)

	var (
		mu          sync.Mutex
		sentActions []string
	)
	attachMockDaemonClient(t, m, selfNode, func(req *protocol.Send) (*protocol.SessionInfo, error) {
		mu.Lock()
		if req.GetTuiAction() != "" {
			sentActions = append(sentActions, req.GetTuiAction())
		}
		mu.Unlock()
		return &protocol.SessionInfo{Id: req.GetSessionId()}, nil
	})

	// 1. Verify palette lists advertised actions as enabled and unadvertised artifact_review as disabled.
	cmds := m.commands()
	byID := map[string]command{}
	for _, c := range cmds {
		byID[c.ID] = c
	}
	if c, ok := byID["Toggle terminal transcript"]; !ok || c.Disabled {
		t.Fatalf("Toggle terminal transcript palette command = %+v (ok=%v), want enabled", c, ok)
	}
	if c, ok := byID["Open terminal rewind picker"]; !ok || c.Disabled {
		t.Fatalf("Open terminal rewind picker palette command = %+v (ok=%v), want enabled", c, ok)
	}
	if c, ok := byID["Open terminal artifact review"]; !ok || !c.Disabled {
		t.Fatalf("Open terminal artifact review palette command = %+v (ok=%v), want disabled when not in Controls.TuiActions", c, ok)
	}

	// 2. Running Toggle terminal transcript switches Chat -> Terminal and sends Send{TuiAction: "toggle_transcript"}.
	byID["Toggle terminal transcript"].Run()
	if m.chatOn("s1") {
		t.Fatal("expected runTUIAction to switch session tab from Chat to Terminal view")
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Equal(sentActions, []string{agent.TUIActionToggleTranscript})
	})

	// 3. Slash menu exposes /transcript and /tui-rewind, and typing /tui-rewind + sendComposer triggers "rewind".
	m.setChatMode("s1", true)
	state := m.chatState("s1")
	m.setComposerDraft("s1", "/tui-")
	items := m.menuItems("s1", state)
	if !slices.ContainsFunc(items, func(it menuItem) bool { return it.name == "/tui-rewind" }) {
		t.Fatalf("expected /tui-rewind in composer slash menu items, got %+v", items)
	}
	m.setComposerDraft("s1", "/tui-rewind")
	m.sendComposer("s1")
	if got := m.composerDraft("s1"); got != "" {
		t.Fatalf("expected /tui-rewind cleared from composer draft, got %q", got)
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Equal(sentActions, []string{agent.TUIActionToggleTranscript, agent.TUIActionRewind})
	})
}

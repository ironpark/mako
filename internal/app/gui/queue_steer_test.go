package gui

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/gui/signal"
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
			for {
				env, err := s.Recv()
				if err != nil {
					return
				}
				switch env.Type() {
				case protocol.TypeSend:
					req, err := protocol.Body[*protocol.Send](env)
					if err != nil {
						_ = protocol.WriteError(s, env.GetId(), err)
						continue
					}
					info, err := onSend(req)
					if err != nil {
						_ = protocol.WriteError(s, env.GetId(), err)
						continue
					}
					if info == nil {
						info = &protocol.SessionInfo{Id: req.GetSessionId()}
					}
					_ = s.Send(protocol.TypeSessionInfo, env.GetId(), info)
				case protocol.TypeSessionAction:
					act, err := protocol.Body[*protocol.SessionAction](env)
					if err != nil {
						_ = protocol.WriteError(s, env.GetId(), err)
						continue
					}
					if sp := act.GetSendPrompt(); sp != nil {
						_, _ = onSend(&protocol.Send{
							NodeId:     act.GetNodeId(),
							SessionId:  act.GetSessionId(),
							Text:       sp.GetText(),
							Keys:       sp.GetKeys(),
							SubmitMode: sp.GetSubmitMode(),
						})
					}
					_ = s.Send(protocol.TypeSessionActionResult, env.GetId(), &protocol.SessionActionResult{})
				}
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
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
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
	signal.Set(m.sessions.Attached, []string{"s"})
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

	// Ctrl+Enter while working with an EMPTY draft must be a clean no-op (no RPC, no error note).
	field, ok := p.Semantics().Find(ggui.RoleTextField, "Message")
	if !ok {
		t.Fatal("missing Message field")
	}
	p.Click(field.Rect.Center())
	p.Frame()
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyEnter)
	p.Frame()
	ht.mu.Lock()
	sentAfterEmptyCtrlEnter := len(ht.sent)
	ht.mu.Unlock()
	if sentAfterEmptyCtrlEnter != 0 {
		t.Fatalf("Ctrl+Enter on empty draft sent %d actions, want 0", sentAfterEmptyCtrlEnter)
	}
	if note := signal.Peek(state.host.note); note != "" {
		t.Fatalf("Ctrl+Enter on empty draft set sendNote = %q, want empty", note)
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

	// Clicking Queue submits HostSendPrompt with SUBMIT_MODE_QUEUE and empty Keys.
	p.Click(queueBtn.Rect.Center())
	prompts := waitPrompts(1)
	if prompts[0].GetText() != "queue this next" || prompts[0].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_QUEUE || len(prompts[0].GetKeys()) != 0 {
		t.Fatalf("after Queue click: prompt = %+v, want text='queue this next' mode=SUBMIT_MODE_QUEUE keys=nil", prompts[0])
	}

	// 4. Clicking Steer with draft submits HostSendPrompt with SUBMIT_MODE_STEER and empty Keys.
	m.setComposerDraft("s", "steer mid-turn")
	p.Frame()
	steerBtn, _ = p.Semantics().Find(ggui.RoleButton, "Steer with draft")
	p.Click(steerBtn.Rect.Center())
	prompts = waitPrompts(2)
	if prompts[1].GetText() != "steer mid-turn" || prompts[1].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_STEER || len(prompts[1].GetKeys()) != 0 {
		t.Fatalf("after Steer click: prompt = %+v, want mode=SUBMIT_MODE_STEER keys=nil", prompts[1])
	}

	// 5. Ctrl+Enter while working sends SUBMIT_MODE_QUEUE; plain Enter stays SUBMIT_MODE_UNSPECIFIED!
	field, _ = p.Semantics().Find(ggui.RoleTextField, "Message")
	p.Click(field.Rect.Center())
	m.setComposerDraft("s", "ctrl-enter queue")
	p.Frame()
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyEnter)
	_ = waitPrompts(3)

	m.setComposerDraft("s", "plain-enter standard")
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	prompts = waitPrompts(4)

	if prompts[2].GetText() != "ctrl-enter queue" || prompts[2].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_QUEUE || len(prompts[2].GetKeys()) != 0 {
		t.Fatalf("Ctrl+Enter prompt = %+v, want SUBMIT_MODE_QUEUE keys=nil", prompts[2])
	}
	if prompts[3].GetText() != "plain-enter standard" || prompts[3].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED || len(prompts[3].GetKeys()) == 0 {
		t.Fatalf("plain Enter while working = %+v, want SUBMIT_MODE_UNSPECIFIED with Enter keys", prompts[3])
	}

	// 6. Clicking Queue or Steer on a slash/! command draft (e.g. "/compact") downgrades to SUBMIT_MODE_UNSPECIFIED.
	m.setComposerDraft("s", "/compact")
	p.Frame()
	queueBtn, _ = p.Semantics().Find(ggui.RoleButton, "Queue")
	p.Click(queueBtn.Rect.Center())
	prompts = waitPrompts(5)
	if prompts[4].GetText() != "/compact" || prompts[4].GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED {
		t.Fatalf("Queue click on /compact = %+v, want SUBMIT_MODE_UNSPECIFIED (never Tab/Queue)", prompts[4])
	}

	// 7. Stop button surfaces unbound-interrupt errors via setSendNote instead of swallowing them.
	selfNode := &protocol.Node{Id: "n", Revision: protocol.RevisionQueueSteer}
	attachMockDaemonClient(t, m, selfNode, func(req *protocol.Send) (*protocol.SessionInfo, error) {
		return nil, errors.New("interrupt shortcut is unbound in the agent's keybindings")
	})
	m.setComposerDraft("s", "")
	p.Frame()
	stopBtn, ok := p.Semantics().Find(ggui.RoleButton, "Stop")
	if !ok {
		t.Fatal("missing Stop button when working with empty draft")
	}
	p.Click(stopBtn.Rect.Center())
	probeUntil(t, p, "stopTurn error note", func() bool {
		return strings.Contains(signal.Peek(state.host.note), "interrupt shortcut is unbound")
	})

	// 8. Without CapQueueSteer (e.g. single-submit TUI), working + draft shows regular Send (SUBMIT_MODE_UNSPECIFIED).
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

func TestTUIActionsInPaletteSlashMenuIdleGateAndCollisionCheck(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	selfNode := &protocol.Node{Id: "n1", Revision: protocol.RevisionQueueSteer}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: selfNode})
	signal.Set(m.sessions.Nodes, []*protocol.Node{selfNode})

	setClaudeSession := func(status protocol.AgentStatus) {
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
			Id:      "s1",
			NodeId:  "n1",
			Agent:   "claude",
			Project: "/work",
			State:   protocol.StateRunning,
			Status:  status,
			Caps:    protocol.CapChat | protocol.CapQueueSteer,
			Controls: &protocol.AgentControls{
				TuiActions: []string{
					agent.TUIActionToggleTranscript,
					agent.TUIActionBackgroundTasks,
					agent.TUIActionRewind,
				},
			},
		}})
	}
	setClaudeSession(protocol.AgentIdle)
	m.selectSession("s1")
	m.setChatMode("s1", true)

	var (
		mu          sync.Mutex
		sentActions []string
		sentTexts   []string
		failNextTUI error
	)
	attachMockDaemonClient(t, m, selfNode, func(req *protocol.Send) (*protocol.SessionInfo, error) {
		mu.Lock()
		if req.GetTuiAction() != "" {
			if err := failNextTUI; err != nil {
				failNextTUI = nil
				mu.Unlock()
				return nil, err
			}
			sentActions = append(sentActions, req.GetTuiAction())
		}
		if req.GetText() != "" {
			sentTexts = append(sentTexts, req.GetText())
		}
		mu.Unlock()
		return &protocol.SessionInfo{Id: req.GetSessionId()}, nil
	})

	// 1. While idle, palette lists advertised actions as enabled and unadvertised artifact_review as disabled.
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

	// 2. While AgentWorking (T9), key-bound TUI actions MUST be disabled in palette and not matched on Enter.
	setClaudeSession(protocol.AgentWorking)
	for _, c := range m.commands() {
		if c.ID == "Open terminal rewind picker" && !c.Disabled {
			t.Fatal("expected Open terminal rewind picker to be disabled while session is AgentWorking")
		}
	}
	if act, ok := m.matchTUIActionCommand("s1", m.chatState("s1"), "/tui-rewind"); ok {
		t.Fatalf("expected /tui-rewind not to match TUI action while working, got %q", act)
	}
	setClaudeSession(protocol.AgentIdle)

	// 3. When RunTUIAction fails while in Chat view, tab stays in Chat view and surfaces setSendNote!
	mu.Lock()
	failNextTUI = errors.New("action failed on daemon")
	mu.Unlock()
	byID["Toggle terminal transcript"].Run()
	state := m.chatState("s1")
	waitFor(t, func() bool {
		return strings.Contains(signal.Peek(state.host.note), "action failed on daemon")
	})
	if !m.chatOn("s1") {
		t.Fatal("expected runTUIAction failure to keep session tab in Chat view so setSendNote is visible")
	}

	// 4. When RunTUIAction succeeds, switches Chat -> Terminal and sends Send{TuiAction: "toggle_transcript"}.
	byID["Toggle terminal transcript"].Run()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return !m.chatOn("s1") && slices.Equal(sentActions, []string{agent.TUIActionToggleTranscript})
	})

	// 5. Slash menu exposes /transcript and /tui-rewind (without hardcoded "(Esc Esc)"),
	// and typing /tui-rewind + sendComposer triggers "rewind".
	m.setChatMode("s1", true)
	m.setComposerDraft("s1", "/tui-")
	items := m.menuItems("s1", state)
	var rewindItem *menuItem
	for i := range items {
		if items[i].name == "/tui-rewind" {
			rewindItem = &items[i]
			break
		}
	}
	if rewindItem == nil {
		t.Fatalf("expected /tui-rewind in composer slash menu items, got %+v", items)
	}
	if strings.Contains(rewindItem.description, "Esc Esc") {
		t.Fatalf("expected rewind description without hardcoded '(Esc Esc)', got %q", rewindItem.description)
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

	// 6. Collision check (T10):
	// (a) When Claude's session commands contain "tasks", "/tasks" MUST NOT be hijacked by matchTUIActionCommand
	// and pressing Enter in the composer sends "/tasks" as a regular prompt instead of TUIActionBackgroundTasks.
	m.setChatMode("s1", true)
	signal.Set(m.sessions.Attached, []string{"s1", "s-agy"})
	p := ggui.ProbeBuilder(func() ggui.Widget { return composer(m, "s1", state) }, ggui.Sz(700, 320))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	signal.Set(state.menu.commands, []*protocol.Command{{Name: "tasks", Description: "Claude tasks"}})
	if act, ok := m.matchTUIActionCommand("s1", state, "/tasks"); ok {
		t.Fatalf("expected Claude's own /tasks command not to be hijacked as TUI action %q", act)
	}
	m.setComposerDraft("s1", "/tasks")
	// Close menu so plain Enter hits sendComposer directly (just as pasting + Enter or closed menu does).
	signal.Set(state.menu.closed, "/tasks")
	p.Frame()
	if field, ok := p.Semantics().Find(ggui.RoleTextField, "Message"); ok {
		p.Click(field.Rect.Center())
		p.Type(ggui.Mods{}, ggui.KeyEnter)
	}
	probeUntil(t, p, "Claude /tasks sent as text prompt", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(sentTexts, "/tasks")
	})
	mu.Lock()
	if slices.Contains(sentActions, agent.TUIActionBackgroundTasks) {
		mu.Unlock()
		t.Fatal("Claude /tasks unexpectedly triggered TUIActionBackgroundTasks")
	}
	mu.Unlock()

	// (b) On agy, where "artifact" is a static builtin in agy/commands.go, "/artifact" MUST NOT be hijacked
	// even before ListCommands populates state.menu.commands, while "/transcript" still triggers toggle_transcript!
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:      "s-agy",
		NodeId:  "n1",
		Agent:   "agy",
		Project: "/work",
		State:   protocol.StateRunning,
		Status:  protocol.AgentIdle,
		Caps:    protocol.CapChat,
		Controls: &protocol.AgentControls{
			TuiActions: []string{
				agent.TUIActionToggleTranscript,
				agent.TUIActionArtifactReview,
			},
		},
	}})
	m.selectSession("s-agy")
	m.setChatMode("s-agy", true)
	agyState := m.chatState("s-agy")
	if act, ok := m.matchTUIActionCommand("s-agy", agyState, "/artifact"); ok {
		t.Fatalf("expected agy builtin /artifact not to be hijacked as TUI action %q", act)
	}
	m.setComposerDraft("s-agy", "/art")
	for _, it := range m.menuItems("s-agy", agyState) {
		if it.name == "/artifact" && it.tag == commandSource("mako") {
			t.Fatalf("expected agy /artifact not to be shadowed by Mako TUI action menu item: %+v", it)
		}
	}
	if act, ok := m.matchTUIActionCommand("s-agy", agyState, "/transcript"); !ok || act != agent.TUIActionToggleTranscript {
		t.Fatalf("expected non-colliding /transcript on agy to match toggle_transcript, got (%q, %v)", act, ok)
	}
}

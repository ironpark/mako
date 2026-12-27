package gui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/botavatar"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseSwitchCommand(t *testing.T) {
	cases := []struct {
		draft      string
		wantTarget string
		wantNote   string
		wantHit    bool
	}{
		{"/switch", "", "", true},
		{"  /SWITCH  ", "", "", true},
		{"/switch codex", "codex", "", true},
		{"/switch codex:fast implement the retry fix", "codex:fast", "implement the retry fix", true},
		{"normal text /switch codex", "", "", false},
		{"/side question", "", "", false},
	}
	for _, tc := range cases {
		tgt, note, ok := parseSwitchCommand(tc.draft)
		if ok != tc.wantHit || tgt != tc.wantTarget || note != tc.wantNote {
			t.Errorf("parseSwitchCommand(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.draft, tgt, note, ok, tc.wantTarget, tc.wantNote, tc.wantHit)
		}
	}
}

// The agent menu under a chat shows the avatar picked in Settings, a
// profile's its agent's while it has none, and follows it as it changes.
func TestSwitchAgentMenuShowsThePickedAvatar(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	withBot := func(bot string) *config.Config {
		return &config.Config{NodeID: "n1", Agents: map[string]agentspec.Agent{
			"claude": {Avatar: agentspec.Avatar{Bot: bot, Color: "#d97757"}, Profiles: []agentspec.Profile{{Name: "opus"}}},
		}}
	}
	egg, _ := botavatar.Lookup("egg")
	cloud, _ := botavatar.Lookup("cloud")
	m := newModel(withBot("egg"), "")
	defer m.shutdown()
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "n1", Revision: protocol.RevisionAgentHandoff},
		{Id: "n-old", Revision: protocol.RevisionAgentHandoff - 1},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Agent: "claude", State: protocol.StateRunning},
		{Id: "s-old", NodeId: "n-old", Agent: "claude", State: protocol.StateRunning},
	})

	for _, tc := range []struct{ id, profile string }{{"s1", ""}, {"s1", "opus"}, {"s-old", ""}} {
		p := ggui.ProbeBuilder(func() ggui.Widget { return agentSwitchMenu(m, tc.id, "claude", tc.profile) }, ggui.Sz(240, 40))
		shows := func(name string) bool {
			_, ok := p.Semantics().Find(ggui.RoleImage, name)
			return ok
		}
		m.settings.reconcileAvatars(withBot("egg"))
		p.Frame()
		if !shows(egg.Name) {
			t.Errorf("%s %q: no %s avatar:\n%s", tc.id, tc.profile, egg.Name, p.Semantics())
		}
		m.settings.reconcileAvatars(withBot("cloud"))
		p.Frame()
		if !shows(cloud.Name) || shows(egg.Name) {
			t.Errorf("%s %q: the avatar did not follow Settings:\n%s", tc.id, tc.profile, p.Semantics())
		}
		signal.Update(m.Prefs, func(p prefs) prefs { p.BotAvatar.Enabled = false; return p })
		p.Frame()
		if shows(cloud.Name) {
			t.Errorf("%s %q: an avatar while avatars are off", tc.id, tc.profile)
		}
		signal.Update(m.Prefs, func(p prefs) prefs { p.BotAvatar.Enabled = true; return p })
		p.Close()
	}
}

func TestSwitchAgentCommandGatingAndHandoffDivider(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{
			Id:       "n1",
			Revision: protocol.RevisionAgentHandoff,
			Agents: []*protocol.AgentInfo{
				{Name: "claude", Profiles: []string{"opus"}},
				{Name: "codex"},
			},
		},
		{
			Id:       "n-old",
			Revision: protocol.RevisionAgentHandoff - 1,
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Agent: "claude", Project: "/work/app", State: protocol.StateRunning, Caps: protocol.CapChat},
		{Id: "s-old", NodeId: "n-old", Agent: "claude", Project: "/work/app", State: protocol.StateRunning, Caps: protocol.CapChat},
		{Id: "s-shell", NodeId: "n1", Agent: "shell", Project: "/work/app", State: protocol.StateRunning},
	})

	if ok, _ := m.canSwitchAgent("s1"); !ok {
		t.Fatal("expected s1 to support agent switching")
	}
	if ok, reason := m.canSwitchAgent("s-old"); ok || reason == "" {
		t.Fatalf("expected outdated node to block switching with reason, got (%v, %q)", ok, reason)
	}
	if ok, _ := m.canSwitchAgent("s-shell"); ok {
		t.Fatal("expected shell session to disallow agent switching")
	}

	// Typing `/switch codex implement it` opens the switch dialog with codex and note prefilled.
	m.setComposerDraft("s1", "/switch codex implement it")
	m.sendComposer("s1")
	if !signal.Peek(m.overlays.SwitchAgent.Open) {
		t.Fatal("expected /switch command to open switchAgentDialog")
	}
	if got := signal.Peek(m.overlays.SwitchAgent.Target); got != "codex" {
		t.Fatalf("target = %q, want codex", got)
	}
	if got := signal.Peek(m.overlays.SwitchAgent.Note); got != "implement it" {
		t.Fatalf("note = %q, want 'implement it'", got)
	}
	if got := m.composerDraft("s1"); got != "" {
		t.Fatalf("expected /switch cleared from draft, got %q", got)
	}

	// Verify handoff divider renders in chatView and pre-handoff user messages
	// do not receive a current-segment UserTurnIndex.
	state := m.chatState("s1")
	msgs := []*protocol.ChatMessage{
		{Role: "user", Text: "Old claude question"},
		{Role: "assistant", Text: "Old claude answer"},
		{Role: "handoff", Id: "handoff-0", Kind: "handoff", Tool: "claude", Detail: "codex", Text: "Switched from claude to codex · 1 turn · ~400 tokens handed off"},
		{Role: "user", Text: "New codex question"},
	}
	turns := chatTurns(msgs, nil)
	if len(turns) != 4 {
		t.Fatalf("len(turns) = %d, want 4", len(turns))
	}
	if turns[0].UserTurnIndex != -1 {
		t.Fatalf("pre-handoff user turn got UserTurnIndex=%d, want -1", turns[0].UserTurnIndex)
	}
	if turns[3].UserTurnIndex != 0 {
		t.Fatalf("post-handoff user turn got UserTurnIndex=%d, want 0", turns[3].UserTurnIndex)
	}

	signal.Set(state.result, chatResult{
		Loaded: true,
		Chat: &protocol.Chat{
			Supported:    true,
			Conversation: "handoff:s1",
			Messages:     msgs,
		},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s1", 1) }, ggui.Sz(1000, 700))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	if !strings.Contains(sem, "Switched from claude to codex") {
		t.Fatalf("chatView did not render handoff divider:\n%s", sem)
	}
	if !strings.Contains(sem, T("Switch agent")) {
		t.Fatalf("composer bar missing Switch agent menu trigger:\n%s", sem)
	}
}

func TestRewindPostHandoffUsesPostHandoffTurnPrompt(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	msgs := []*protocol.ChatMessage{
		{Role: "user", Text: "pre-handoff first"},
		{Role: "assistant", Text: "old reply 1"},
		{Role: "user", Text: "shared prompt"},
		{Role: "assistant", Text: "old reply 2"},
		{Role: "handoff", Id: "handoff-0", Kind: "handoff", Tool: "claude", Detail: "codex"},
		{Role: "user", Text: "post-handoff first"},
		{Role: "assistant", Text: "new reply 1"},
		{Role: "user", Text: "shared prompt"},
		{Role: "assistant", Text: "new reply 2"},
	}

	turns := chatTurns(msgs, nil)
	if turns[0].UserTurnIndex != -1 || turns[2].UserTurnIndex != -1 {
		t.Fatalf("pre-handoff user turns got indices (%d, %d), want (-1, -1)", turns[0].UserTurnIndex, turns[2].UserTurnIndex)
	}
	if turns[5].UserTurnIndex != 0 || turns[7].UserTurnIndex != 1 {
		t.Fatalf("post-handoff user turns got indices (%d, %d), want (0, 1)", turns[5].UserTurnIndex, turns[7].UserTurnIndex)
	}

	// Checkpoints are ordered newest first.
	list := []gitops.CheckpointEntry{
		turnCP("cp-post-1", "shared prompt"),
		turnCP("cp-post-0", "post-handoff first"),
		turnCP("cp-pre-1", "shared prompt"),
		turnCP("cp-pre-0", "pre-handoff first"),
	}

	tp0, ok := userTurnPrompt(msgs, nil, 0)
	if !ok {
		t.Fatal("userTurnPrompt(0) returned !ok")
	}
	if tp0.Key != gitops.PromptKey("post-handoff first") {
		t.Fatalf("userTurnPrompt(0).Key = %q, want post-handoff key %q", tp0.Key, gitops.PromptKey("post-handoff first"))
	}
	if got := turnCheckpoint(list, tp0); got != "cp-post-0" {
		t.Fatalf("turnCheckpoint(0) = %q, want cp-post-0", got)
	}

	tp1, ok := userTurnPrompt(msgs, nil, 1)
	if !ok {
		t.Fatal("userTurnPrompt(1) returned !ok")
	}
	if tp1.Key != gitops.PromptKey("shared prompt") || tp1.Later != 0 {
		t.Fatalf("userTurnPrompt(1) = %+v, want shared prompt with Later=0", tp1)
	}
	if got := turnCheckpoint(list, tp1); got != "cp-post-1" {
		t.Fatalf("turnCheckpoint(1) = %q, want cp-post-1 (must not pick pre-handoff cp-pre-1)", got)
	}

	if _, ok := userTurnPrompt(msgs, nil, 2); ok {
		t.Fatal("userTurnPrompt(2) should return !ok past post-handoff turns")
	}

	// Verify openRewindDialog wires post-handoff turn 0 to cp-post-0.
	m, info := rewindModel(t)
	signal.Set(m.chatState("s1").result, chatResult{Chat: &protocol.Chat{Messages: msgs}, Loaded: true})
	m.openRewindDialog("s1", info, msgs[5], 0, true)
	m.rewindListed(m.overlays.Rewind.gen, listing(t, list...), nil)
	if got := signal.Peek(m.overlays.Rewind.Selected); got != "cp-post-0" {
		t.Fatalf("openRewindDialog selected checkpoint %q, want cp-post-0", got)
	}
}

func TestSwitchAgentDialogScopedToSpaceWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.Language = "en"; return p })
	signal.Set(m.sessions.Nodes, []*protocol.Node{{
		Id:       "n1",
		Revision: protocol.RevisionAgentHandoff,
		Agents: []*protocol.AgentInfo{
			{Name: "claude"},
			{Name: "codex"},
		},
	}})
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-oss", Name: "OSS", Color: "teal", Owners: []string{"github.com/oss"}},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:      "s-oss",
		NodeId:  "n1",
		Agent:   "claude",
		Project: "/oss/mako",
		Owner:   "github.com/oss",
		State:   protocol.StateRunning,
		Caps:    protocol.CapChat,
	}})
	signal.Set(m.sessions.Attached, []string{"s-oss"})
	m.setChatMode("s-oss", true)

	sw := m.openSpaceWindow("sp-oss")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	m.spaceWindowSelectSession(sw, "s-oss")

	mainProbe := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1040, 720))
	defer mainProbe.Close()
	spaceProbe := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowView(m, sw) }, ggui.Sz(1040, 720))
	defer spaceProbe.Close()
	mainProbe.Frame()
	spaceProbe.Frame()

	// Space window header should expose the Session actions menu.
	if _, ok := spaceProbe.Semantics().Find(ggui.RoleMenu, T("Session actions")); !ok {
		t.Fatalf("spaceWindowHeader missing Session actions menu:\n%s", spaceProbe.Semantics().String())
	}

	// Opening via `/switch` for a session owned by the Space window opens the
	// dialog inside spaceWindowView and NOT in the main window.
	m.setComposerDraft("s-oss", "/switch codex finish tests")
	m.sendComposer("s-oss")
	mainProbe.Frame()
	spaceProbe.Frame()

	if !signal.Peek(m.overlays.SwitchAgent.Open) {
		t.Fatal("expected SwitchAgent dialog to open")
	}
	if got := signal.Peek(m.overlays.SwitchAgent.WindowID); got != "sp-oss" {
		t.Fatalf("SwitchAgent.WindowID = %q, want sp-oss", got)
	}
	if !strings.Contains(spaceProbe.Semantics().String(), T("Switch agent mid-session")) {
		t.Fatalf("switchAgentDialog did not render in spaceWindowView:\n%s", spaceProbe.Semantics().String())
	}
	if strings.Contains(mainProbe.Semantics().String(), T("Switch agent mid-session")) {
		t.Fatalf("switchAgentDialog should not render in main window when scoped to space window:\n%s", mainProbe.Semantics().String())
	}

	// Closing the Space window closes its scoped dialog.
	m.closeSpaceWindow("sp-oss")
	if signal.Peek(m.overlays.SwitchAgent.Open) || signal.Peek(m.overlays.SwitchAgent.WindowID) != "" {
		t.Fatalf("closing space window left SwitchAgent open=%v windowID=%q",
			signal.Peek(m.overlays.SwitchAgent.Open), signal.Peek(m.overlays.SwitchAgent.WindowID))
	}
}

func TestSwitchAgentApplyResultResetsUIState(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:             "s1",
		NodeId:         "n1",
		Agent:          "claude",
		ConversationId: "old-conv",
		Project:        "/work/app",
		State:          protocol.StateRunning,
		Caps:           protocol.CapChat,
		Approval:       &protocol.Approval{Tool: "bash"},
		Dialog:         &protocol.ScreenDialog{Id: "d1", Text: "confirm"},
		AuthError:      &protocol.AuthError{Kind: "oauth_expired"},
		Tasks:          []*protocol.BackgroundTask{{Id: "t1", Command: "go test"}},
	}})
	signal.Set(m.sessions.Attached, []string{"s0", "s1", "s2"})

	state := m.chatState("s1")
	signal.Set(state.agent, "subagent-1")
	signal.Set(state.menu.commands, []*protocol.Command{{Name: "claude-only"}})
	state.menu.read = time.Now()
	signal.Set(state.pending, []pendingMessage{{Text: "pending"}})
	signal.Set(state.live, []*protocol.LiveBlock{{Text: "streaming"}})
	state.loading = true
	state.reread = false

	m.applySwitchAgentResult("s1", "", "codex", "fast", &protocol.SwitchSessionAgentResult{
		Session: &protocol.SessionInfo{
			Id:             "s1",
			NodeId:         "n1",
			Agent:          "codex",
			Profile:        "fast",
			ConversationId: "new-conv",
			State:          protocol.StateRunning,
			Caps:           protocol.CapChat,
		},
	})

	s, ok := m.session("s1")
	if !ok {
		t.Fatal("session s1 missing after switch")
	}
	if s.GetAgent() != "codex" || s.GetProfile() != "fast" || s.GetConversationId() != "new-conv" {
		t.Fatalf("session not updated: agent=%q profile=%q conv=%q", s.GetAgent(), s.GetProfile(), s.GetConversationId())
	}
	if s.GetApproval() != nil || s.GetDialog() != nil || s.GetAuthError() != nil || len(s.GetTasks()) != 0 {
		t.Fatalf("stale session overlays not cleared: approval=%v dialog=%v authErr=%v tasks=%d",
			s.GetApproval(), s.GetDialog(), s.GetAuthError(), len(s.GetTasks()))
	}
	if got := signal.Peek(state.agent); got != "" {
		t.Fatalf("state.agent = %q, want empty", got)
	}
	if got := len(signal.Peek(state.menu.commands)); got != 0 {
		t.Fatalf("state.menu.commands len = %d, want 0", got)
	}
	if !state.menu.read.IsZero() {
		t.Fatal("state.menu.read was not reset")
	}
	if !state.whole || !state.reread {
		t.Fatalf("expected whole=true reread=true when loading in flight, got whole=%v reread=%v", state.whole, state.reread)
	}
	if got := signal.Peek(m.sessions.Attached); !slices.Equal(got, []string{"s0", "s1", "s2"}) {
		t.Fatalf("m.Attached reordered to %v, want [s0 s1 s2]", got)
	}
}

func TestSwitchAgentHandoffDividerLocalization(t *testing.T) {
	prev := i18n.Current()
	t.Cleanup(func() { i18n.Set(prev) })

	msgSingle := &protocol.ChatMessage{
		Role:   "handoff",
		Tool:   "claude",
		Detail: "codex",
		Result: `{"turns":1,"tokens":400}`,
		Text:   "Switched from claude to codex · 1 turn · ~400 tokens handed off",
	}
	msgMulti := &protocol.ChatMessage{
		Role:   "handoff",
		Tool:   "claude:opus",
		Detail: "codex:fast",
		Result: `{"turns":3,"tokens":1250}`,
	}
	msgFallback := &protocol.ChatMessage{
		Role: "handoff",
		Text: "Custom handoff fallback",
	}

	i18n.Set("en")
	if got := handoffDividerText(msgSingle); got != "Switched from claude to codex · 1 turn · ~400 tokens handed off" {
		t.Fatalf("en single = %q", got)
	}
	if got := handoffDividerText(msgMulti); got != "Switched from claude · opus to codex · fast · 3 turns · ~1250 tokens handed off" {
		t.Fatalf("en multi = %q", got)
	}
	if got := handoffDividerText(msgFallback); got != "Custom handoff fallback" {
		t.Fatalf("en fallback = %q", got)
	}

	i18n.Set("ko")
	if got := handoffDividerText(msgSingle); got != "claude에서 codex(으)로 전환됨 · 1개 턴 · 약 400 토큰 인수인계됨" {
		t.Fatalf("ko single = %q", got)
	}
	if got := handoffDividerText(msgMulti); got != "claude · opus에서 codex · fast(으)로 전환됨 · 3개 턴 · 약 1250 토큰 인수인계됨" {
		t.Fatalf("ko multi = %q", got)
	}
	if got := handoffDividerText(&protocol.ChatMessage{Role: "handoff"}); got != "에이전트 전환됨" {
		t.Fatalf("ko empty = %q", got)
	}
}

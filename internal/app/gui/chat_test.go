package gui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestChatSwitchKeepsLiveSessionAndComposer(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	project, logs := t.TempDir(), t.TempDir()
	dir := filepath.Join(logs, "projects", "project")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	record, _ := json.Marshal(map[string]any{"type": "user", "cwd": project, "sessionId": "conversation", "message": map[string]any{"role": "user", "content": "hello from the log"}})
	path := filepath.Join(dir, "conversation.jsonl")
	if err := os.WriteFile(path, append(record, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	cfg.Agents = map[string]agentspec.Agent{"claude": {Command: []string{"/bin/sh", "-c", `exec 3>>"$TEST_LOG_PATH"; exec cat`}, Env: map[string]string{"CLAUDE_CONFIG_DIR": logs, "TEST_LOG_PATH": path}}}
	if err := savePrefs(prefs{DaemonMode: "auto", Language: "en"}.normalized()); err != nil {
		t.Fatal(err)
	}
	useTestDaemon(t, cfg)
	m := newModel(cfg, "")
	ctx, cancel := context.WithCancel(t.Context())
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1100, 760))
	p.Setup(func() { setup(m); m.start(ctx, p.Post) })
	t.Cleanup(func() { cancel(); m.shutdown(); p.Close() })
	probeUntil(t, p, "daemon", func() bool { return signal.Peek(m.sessions.Conn).OK })
	m.launch("claude", "", project)
	probeUntil(t, p, "attachment", func() bool { return len(signal.Peek(m.sessions.Attached)) == 1 })
	id := m.layout.peekActiveTab()
	conn := m.sessions.conns[id]
	m.setComposerDraft(id, "draft survives switching")
	p.Frame()
	p.Tap(T("Chat"))
	probeUntil(t, p, "conversations", func() bool {
		return m.sessions.chats[id] != nil && len(signal.Peek(m.sessions.chats[id].result).Chat.GetMessages()) == 1
	})
	result := signal.Peek(m.sessions.chats[id].result)
	if result.Err != "" || result.Chat.GetConversation() != "conversation" {
		t.Fatalf("discovery: %+v", result)
	}
	if _, ok := p.Find(T("Message")); !ok {
		t.Fatal("chat must show its composer")
	}
	if _, ok := p.Find(T("Conversation")); ok {
		t.Fatal("chat still requires a conversation picker")
	}
	if m.composerDraft(id) != "draft survives switching" {
		t.Fatal("lost draft")
	}
	m.setComposerDraft(id, "live input")
	m.sendComposer(id)
	probeUntil(t, p, "live terminal output in chat mode", func() bool {
		text, _ := conn.PlainText()
		return strings.Contains(text, "live input")
	})
	// A template's JavaScript runs off the UI goroutine, and what it makes
	// is sent once it has.
	tdir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(tdir, 0o700)
	_ = os.WriteFile(filepath.Join(tdir, "calc.md"), []byte("---\nargs: [{name: n, type: integer}]\n---\n```js\nargs.n * 3 + \" apples\"\n```\n"), 0o600)
	m.setComposerDraft(id, "//calc 7")
	m.sendComposer(id)
	probeUntil(t, p, "a template's script sent", func() bool {
		text, _ := conn.PlainText()
		return strings.Contains(text, "21 apples")
	})
	if m.composerDraft(id) != "" {
		t.Fatalf("the draft stayed: %q", m.composerDraft(id))
	}
	p.Tap(T("Terminal"))
	p.Frame()
	if m.sessions.conns[id] != conn || signal.Peek(m.sessions.ChatModes)[id] {
		t.Fatal("switch replaced the connection")
	}
	if _, ok := p.Find(T("Message")); ok {
		t.Fatal("terminal mode must not show the chat composer")
	}
	m.setChatMode(id, true)
	p.Frame()
	if got := signal.Peek(m.sessions.chats[id].result).Chat.GetConversation(); got != "conversation" {
		t.Fatalf("lost conversation: %q", got)
	}
	// A document cannot be changed into a session view by the shortcut.
	signal.Set(m.layout.Selected, docTabID("node", "/example.txt"))
	m.toggleChat()
	if signal.Peek(m.sessions.ChatModes)[docTabID("node", "/example.txt")] {
		t.Fatal("toggled a document")
	}
}

func TestChatModesArePerSession(t *testing.T) {
	m := newModel(config.Default(), "")
	m.showTab("a")
	m.showTab("b")
	m.setChatMode("a", true)
	m.splitTab("a", m.layout.peekFocusGroup(), dropRight)
	if !signal.Peek(m.sessions.ChatModes)["a"] || signal.Peek(m.sessions.ChatModes)["b"] {
		t.Fatal("mode followed the pane rather than session")
	}
	m.closeTab("a")
	if _, ok := signal.Peek(m.sessions.ChatModes)["a"]; ok {
		t.Fatal("closed tab retained view state")
	}
}

// The composer keeps its own height; the feed above it gets the rest of the
// pane instead of collapsing to nothing.
func TestChatComposerLeavesRoomForTheFeed(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(widget.Expanded(widget.Text("FEEDMARKER")), composer(m, "s", m.chatState("s"))).Stretch()
	}, ggui.Sz(900, 600))
	defer p.Close()
	p.Frame()
	feed, ok := p.Semantics().Find(ggui.RoleText, "FEEDMARKER")
	if !ok || feed.Rect.Size.H < 300 {
		t.Fatalf("feed height %v, want the pane above the composer", feed.Rect.Size)
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, T("Message")); !ok {
		t.Fatal("the composer is missing")
	}
}

// Tool rows name the tool and its argument, fold their output away, and
// fold independently of one another.
func TestChatToolRowsFold(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	signal.Set(state.activity, activityVerbose)
	state.loading = true
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c",
		Messages: []*protocol.ChatMessage{
			{Role: "assistant", Text: "Running the tool."},
			{Role: "tool", Id: "t1", Tool: "Bash", Detail: "go test ./...", Text: `{"command":"go test ./..."}`, Result: "OUTPUT_MARKER"},
			{Role: "tool", Id: "t2", Tool: "Read", Detail: "main.go", Text: `{"file_path":"main.go"}`, Result: "SECOND_MARKER"},
			{Role: "user", Text: "thanks"},
		}}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	p.Frame()
	page := p.Semantics().String()
	if !strings.Contains(page, "Bash") || !strings.Contains(page, "go test ./...") || !strings.Contains(page, "Read") {
		t.Fatalf("tool rows missing:\n%s", page)
	}
	if strings.Contains(page, "OUTPUT_MARKER") || strings.Contains(page, "SECOND_MARKER") {
		t.Fatal("a folded tool showed its output")
	}
	row, ok := p.Find("Bash  go test ./...")
	if !ok {
		t.Fatalf("no Bash row:\n%s", page)
	}
	p.Click(row.Center())
	p.Frame()
	page = p.Semantics().String()
	if !strings.Contains(page, "OUTPUT_MARKER") {
		t.Fatal("the opened tool hid its output")
	}
	if strings.Contains(page, "SECOND_MARKER") {
		t.Fatal("opening one tool opened another")
	}
}

// The calls an agent makes between two things it says are one work log, a
// row a call shown as it is. Calls of a sort that read as one share a row.
func TestAWorkLogHoldsTheCallsBetweenTwoThingsSaid(t *testing.T) {
	msgs := []*protocol.ChatMessage{
		{Role: "tool", Id: "r1", Tool: "Read", Kind: protocol.ToolRead, Detail: "a.go", Text: `{"path":"a.go"}`, Result: "READ_A"},
		{Role: "tool", Id: "r2", Tool: "Read", Kind: protocol.ToolRead, Detail: "b.go", Text: `{"path":"b.go","offset":3,"limit":4}`},
		{Role: "tool", Id: "e1", Tool: "Edit", Kind: protocol.ToolEdit, Detail: "a.go", Text: `{"path":"a.go","old":"x\n","new":"y\n"}`},
		{Role: "tool", Id: "b1", Tool: "Bash", Kind: protocol.ToolShell, Detail: "go test ./...", Text: `{"command":"go test ./..."}`},
		{Role: "tool", Id: "b2", Tool: "Bash", Kind: protocol.ToolShell, Detail: "git status", Text: `{"command":"git status"}`},
		{Role: "assistant", Text: "Tests pass."},
		{Role: "tool", Id: "b3", Tool: "Bash", Kind: protocol.ToolShell, Detail: "git diff", Text: `{"command":"git diff"}`},
	}
	turns := chatTurns(msgs, nil)
	if len(turns) != 3 || len(turns[0].Messages) != 5 || len(turns[2].Messages) != 1 {
		t.Fatalf("turns %+v, want a log of 5, the prose, a log of 1", turns)
	}
	rows := workRows(turns[0].Messages, turns[0].Agents)
	if len(rows) != 3 || len(rows[0].msgs) != 2 || len(rows[2].msgs) != 2 {
		t.Fatalf("want two reads, an edit, and two Bash calls grouped separately, got %+v", rows)
	}

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	signal.Set(state.activity, activityVerbose)
	state.loading = true
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: msgs}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 1400))
	defer p.Close()
	p.Frame()
	for _, row := range []string{"Edit  a.go", "Bash  git diff"} {
		if _, ok := p.Find(row); !ok {
			t.Fatalf("no row %q:\n%s", row, p.Semantics().String())
		}
	}
	if strings.Contains(p.Semantics().String(), "READ_A") {
		t.Fatal("a read showed what it read before its chip was tapped")
	}
	chip, ok := p.Find("a.go")
	if !ok {
		t.Fatalf("no chip for the file read:\n%s", p.Semantics().String())
	}
	p.Click(chip.Center())
	p.Settle(time.Second)
	if !strings.Contains(p.Semantics().String(), "READ_A") {
		t.Fatalf("the read's chip did not open what it read:\n%s", p.Semantics().String())
	}
}

func TestChatTurnsCoalesceSwarmCoordinationRuns(t *testing.T) {
	msgs := []*protocol.ChatMessage{
		{Role: "tool", Id: "1", Tool: "read_board", Text: `{"since":60}`},
		{Role: "tool", Id: "2", Tool: "read_board", Text: `{"status":true}`},
		{Role: "tool", Id: "3", Tool: "swarm_wait", Text: `{"since":60}`},
		{Role: "tool", Id: "4", Tool: "manage_task", Text: `{"Action":"kill","TaskId":"t1"}`},
		{Role: "tool", Id: "5", Tool: "swarm_wait", Text: `{"since":62}`},
		{Role: "tool", Id: "6", Tool: "manage_task", Text: `{"Action":"list"}`},
		{Role: "tool", Id: "7", Tool: "read_board", Text: `{"since":62}`},
		{Role: "tool", Id: "8", Tool: "schedule", Text: `{"CronExpression":"*/3 * * * *","Prompt":"Check stall"}`},
		{Role: "tool", Id: "9", Tool: "swarm_wait", Text: `{"since":65}`, Pending: true},
	}
	turns := chatTurns(msgs, nil)
	if len(turns) != 1 || len(turns[0].Messages) != 9 || len(workRows(turns[0].Messages, turns[0].Agents)) != 1 {
		t.Fatalf("got %d turns (%+v), want 1 log of 9 calls in one row", len(turns), turns)
	}

	// Substantive tools like post_message or Edit stay separate from sync runs.
	withPost := append(slices.Clone(msgs),
		&protocol.ChatMessage{Role: "tool", Id: "10", Tool: "post_message", Text: `{"text":"@coordinator [done] ready"}`},
		&protocol.ChatMessage{Role: "tool", Id: "11", Tool: "read_board", Text: `{"since":66}`},
	)
	split := chatTurns(withPost, nil)
	if len(split) != 1 {
		t.Fatalf("got %d turns, want one log", len(split))
	}
	if rows := workRows(split[0].Messages, split[0].Agents); len(rows) != 3 || len(rows[0].msgs) != 9 || len(rows[1].msgs) != 1 || len(rows[2].msgs) != 1 {
		t.Fatalf("rows %+v, want [sync(9), post_message(1), sync(1)]", rows)
	}

	// Render the coalesced 9-call run: collapsed by default even though it is
	// the last run and waiting on swarm_wait, then expands cleanly on click.
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "agy", Project: "/tmp", State: protocol.StateRunning, Status: protocol.AgentWorking}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	signal.Set(state.activity, activityVerbose)
	state.loading = true
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: msgs}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	p.Frame()

	wantHeader := Tf("Swarm sync · %d calls", 9)
	hdr, ok := p.Find(wantHeader)
	if !ok {
		t.Fatalf("missing coalesced header %q:\n%s", wantHeader, p.Semantics().String())
	}
	page := p.Semantics().String()
	if strings.Contains(page, "kill t1") {
		t.Fatalf("coalesced swarm sync run should be collapsed by default:\n%s", page)
	}
	p.Click(hdr.Center())
	p.Frame()
	page = p.Semantics().String()
	if !strings.Contains(page, "kill t1") || !strings.Contains(page, "*/3 * * * * · Check stall") {
		t.Fatalf("expanded swarm sync run missing readable details:\n%s", page)
	}
}

// A plain shell has no conversation, so the shortcut leaves it in Terminal.
func TestShellHasNoChat(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "shell"}})
	signal.Set(m.layout.Selected, "s")
	if m.chatCapable("s") {
		t.Fatal("a shell counts as chat-capable")
	}
	m.toggleChat()
	if signal.Peek(m.sessions.ChatModes)["s"] {
		t.Fatal("the shortcut switched a shell to chat")
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "c", Agent: "claude"}})
	if !m.chatCapable("c") {
		t.Fatal("a claude session does not count as chat-capable")
	}
}

// Property under attack: A session running on a direct-SSH node (no remote
// makod) or carrying per-session CapDirectSSH (retained locally even after its
// host upgrades to daemon-tunneled SSH) must never count as chat-capable or
// open Chat view, even when openChat is enabled or ChatModes was previously
// true; new daemon-tunneled sessions on the upgraded host have Chat enabled.
// Scope and seam: sessionChatCapable, model.chatCapable, model.chatOn, model.toggleChat, model.sideQuestionCapable.
// Independent oracle: direct-SSH has no remote transcript reader; daemon-mode
// SSH forwards ReadChat/WatchChat to remote makod.
// Distinct fault: GUI opening broken Chat UI over working Terminal on direct-SSH
// or re-enabling Chat on old direct sessions after host auto-upgrade.
func TestDirectSSHSessionStaysInTerminalNotChat(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.OpenView = openChat; return p })
	signal.Set(m.sessions.Nodes, []*protocol.Node{{
		Id:       "ssh:mac",
		Name:     "mac",
		Source:   "ssh",
		Revision: protocol.RevisionSideQuestion,
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDirect},
	}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{
			Id:     "s-direct-old",
			NodeId: "ssh:mac",
			Agent:  "claude",
			Caps:   protocol.CapDirectSSH | protocol.CapSideQuestion,
		},
		{
			Id:     "s-direct-legacy",
			NodeId: "ssh:mac",
			Agent:  "codex",
			Caps:   protocol.CapChat | protocol.CapHooks,
		},
	})
	signal.Set(m.layout.Selected, "s-direct-old")
	m.setChatMode("s-direct-old", true)
	m.setChatMode("s-direct-legacy", true)

	for _, id := range []string{"s-direct-old", "s-direct-legacy"} {
		if m.chatCapable(id) {
			t.Fatalf("%s must not be chat-capable on direct SSH", id)
		}
		if m.chatOn(id) {
			t.Fatalf("%s must show Terminal even with ChatModes override", id)
		}
	}
	m.toggleChat()
	if m.chatOn("s-direct-old") {
		t.Fatal("toggleChat must not enable Chat on a direct-SSH session")
	}
	// Native PTY side questions stay allowed on s-direct-old, while
	// transcript-only side chats are disallowed on s-direct-legacy.
	if ok, reason := m.sideQuestionCapable("s-direct-old"); !ok {
		t.Fatalf("native PTY CapSideQuestion on direct SSH was blocked: %s", reason)
	}
	if ok, _ := m.sideQuestionCapable("s-direct-legacy"); ok {
		t.Fatal("transcript-only side chat must be disallowed on direct SSH")
	}

	// After the SSH host upgrades to daemon-tunneled mode, the retained old
	// direct-SSH session (CapDirectSSH) STILL stays Terminal-only, while a new
	// daemon-tunneled session on the same host gets full Chat capability.
	signal.Set(m.sessions.Nodes, []*protocol.Node{{
		Id:       "ssh:mac",
		Name:     "mac",
		Source:   "ssh",
		Revision: protocol.RevisionSideQuestion,
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
	}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{
			Id:     "s-direct-old",
			NodeId: "ssh:mac",
			Agent:  "claude",
			Caps:   protocol.CapDirectSSH | protocol.CapSideQuestion,
		},
		{
			Id:     "s-daemon-new",
			NodeId: "ssh:mac",
			Agent:  "claude",
			Caps:   protocol.CapChat | protocol.CapHooks,
		},
	})
	if m.chatCapable("s-direct-old") || m.chatOn("s-direct-old") {
		t.Fatal("retained direct-SSH session must remain Terminal-only after host upgrade")
	}
	if !m.chatCapable("s-daemon-new") {
		t.Fatal("daemon-tunneled SSH session should be chat-capable")
	}
	if !m.chatOn("s-daemon-new") {
		t.Fatal("daemon-tunneled SSH session should allow Chat view")
	}
}

func TestViewSwitchSelectedColors(t *testing.T) {
	toggle := &viewToggle{child: ggui.Empty()}
	for _, pal := range []skin.Palette{skin.Dark, skin.Light} {
		env := skin.Theme(pal).Apply(ggui.Env{})
		toggle.Layout(ggui.Constraints{}, env)
		fill, ink := pal.Surface0, pal.Fg
		if pal.Dark {
			fill, ink = pal.Fg, pal.Surface0
		}
		if toggle.thumb != fill {
			t.Errorf("%s selected background = %v, want %v", pal.Name, toggle.thumb, fill)
		}
		if got := ggui.ResolveColor(thumbInk{}, env); got != ink {
			t.Errorf("%s selected icon = %v, want %v", pal.Name, got, ink)
		}
	}
}

// A click anywhere on the view switch switches to the other view, on the
// side in view as much as on the other.
func TestViewSwitchTogglesWhereverClicked(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Center(viewSwitch(m, "s", 0)) }, ggui.Sz(200, 60))
	defer p.Close()
	p.Frame()
	sw, ok := p.Find(T("Chat"))
	if !ok {
		t.Fatal("the switch is not named for the view it goes to")
	}
	r := sw.Rect
	for i, at := range []ggui.Point{
		{X: r.Origin.X + r.Size.W/4, Y: r.Origin.Y + r.Size.H/2},   // the terminal's side, in view
		{X: r.Origin.X + r.Size.W/4, Y: r.Origin.Y + r.Size.H/2},   // again, now the other side
		{X: r.Origin.X + r.Size.W*3/4, Y: r.Origin.Y + r.Size.H/2}, // the chat's side, not in view
		{X: r.Origin.X + r.Size.W/2, Y: r.Origin.Y + 1},            // the track's edge
	} {
		before := signal.Peek(m.sessions.ChatModes)["s"]
		p.Click(at)
		p.Frame()
		if signal.Peek(m.sessions.ChatModes)["s"] == before {
			t.Fatalf("click %d at %v did not switch the view", i, at)
		}
	}
}

func TestMessageActionsBelowHoveredTurn(t *testing.T) {
	for _, role := range []string{"user", "assistant"} {
		t.Run(role, func(t *testing.T) {
			msg := &protocol.ChatMessage{Role: role, Text: "copy me please"}
			p := ggui.ProbeBuilder(func() ggui.Widget {
				turn := chatTurn(nil, "s", nil, msg, nil, mdview.Column(mdview.Base{}, msg.Text))
				return widget.Scroll(widget.Column(turn, widget.Text("next turn")).Stretch())
			}, ggui.Sz(400, 200))
			defer p.Close()
			p.Move(ggui.Pt(390, 190))
			p.Frame()
			if _, ok := p.Find(T("Copy")); ok {
				t.Fatal("button visible before hover")
			}
			text, ok := p.Semantics().Find(ggui.RoleText, msg.Text)
			if !ok {
				t.Fatalf("missing message: %s", p.Semantics())
			}
			next, _ := p.Semantics().Find(ggui.RoleText, "next turn")
			p.Move(text.Rect.Center())
			p.Frame()
			btn, ok := p.Find(T("Copy"))
			if !ok {
				t.Fatal("no actions over selectable text")
			}
			b := btn.Rect
			if b.Origin.Y <= text.Rect.Origin.Y+text.Rect.Size.H || b.Origin.Y+b.Size.H > next.Rect.Origin.Y {
				t.Fatalf("actions %v should be below text %v and above next turn %v", b, text.Rect, next.Rect)
			}
			if role == "user" && b.Origin.X+b.Size.W != 400 || role == "assistant" && b.Origin.X != 0 {
				t.Fatalf("wrong action alignment: %v", b)
			}
			for _, pt := range []ggui.Point{ggui.Pt(b.Center().X, b.Origin.Y-2), b.Center()} {
				p.Move(pt)
				p.Frame()
				if _, ok := p.Find(T("Copy")); !ok {
					t.Fatalf("actions disappeared at %v", pt)
				}
				if after, _ := p.Semantics().Find(ggui.RoleText, "next turn"); after.Rect != next.Rect {
					t.Fatal("hover moved the next turn")
				}
			}
			p.Move(next.Rect.Center())
			p.Frame()
			if _, ok := p.Find(T("Copy")); ok {
				t.Fatal("actions stayed visible outside the turn")
			}
		})
	}
}

func TestALongChatDrawsOnlyTheTurnsInView(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	var messages []*protocol.ChatMessage
	for i := range 2000 {
		messages = append(messages, &protocol.ChatMessage{Role: "user", Text: fmt.Sprintf("turn %d", i)})
	}
	// The same words twice, with no ID to tell them apart, are two turns.
	messages = append(messages, &protocol.ChatMessage{Role: "user", Text: "again"}, &protocol.ChatMessage{Role: "user", Text: "again"})
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: messages}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	for range 3 {
		p.Frame()
	}
	page := p.Semantics().String()
	if n := strings.Count(page, "turn "); n == 0 || n > 60 {
		t.Fatalf("%d of 2000 turns drawn, want only those near the window:\n%s", n, page)
	}
	if strings.Count(page, "again") != 2 {
		t.Fatalf("the latest turns, said alike, are not both at the foot of the feed:\n%s", page)
	}
}

// A message names the images it hands over by their paths, as words of
// their own: a relative one is the project's.
func TestImagesAreNamedByTheirPaths(t *testing.T) {
	got := imageRefs("look at shots/a.png and (/tmp/b.JPG), not notes.md or a.png.txt; shots/a.png again", "/repo")
	want := []string{"/repo/shots/a.png", "/tmp/b.JPG"}
	if !slices.Equal(got, want) {
		t.Fatalf("named %q, want %q", got, want)
	}
}

// A subagent at work, a chip in the dock, opens its own conversation in
// the pane, which the bar over it leaves for the session's again.
func TestASubagentOpensItsConversation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n", Revision: protocol.Revision}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "n", Agent: "claude", Project: "/tmp", State: protocol.StateRunning}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c",
		Messages: []*protocol.ChatMessage{{Role: "user", Text: "look around"}},
		Agents:   []*protocol.SubAgent{{Id: "a1", Running: true, Description: "Find the tests", Log: "/logs/agent-a1.jsonl"}},
	}})
	sub := m.agentState("s", "a1")
	sub.loading = true // the test has no daemon
	signal.Set(sub.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Messages: []*protocol.ChatMessage{{Role: "user", Text: "Find the tests."}}}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	p.Frame()
	chip, ok := p.Semantics().Find(ggui.RoleButton, "Find the tests")
	if !ok {
		t.Fatalf("no running subagent:\n%s", p.Semantics().String())
	}
	p.Click(chip.Rect.Center())
	p.Frame()
	if got := signal.Peek(state.agent); got != "a1" {
		t.Fatalf("the pane shows agent %q, want a1", got)
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, "Find the tests."); !ok {
		t.Fatalf("the subagent's conversation is not shown:\n%s", p.Semantics().String())
	}
	back, ok := p.Semantics().Find(ggui.RoleButton, T("Back to the session"))
	if !ok {
		t.Fatalf("no way back:\n%s", p.Semantics().String())
	}
	p.Click(back.Rect.Origin.Add(ggui.Pt(back.Rect.Size.W/2, back.Rect.Size.H/2)))
	p.Frame()
	if signal.Peek(state.agent) != "" {
		t.Fatal("Back left the subagent's conversation")
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, "look around"); !ok {
		t.Fatalf("the session's conversation is not back:\n%s", p.Semantics().String())
	}
}

// A message sent shows at once, as sent, until the log has it: said after
// the latest user message of when it was sent, or followed there by as
// many as were waiting before it. One the log never has goes in time.
func TestASentMessageShowsUntilTheLogHasIt(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	read := func(texts ...string) {
		var msgs []*protocol.ChatMessage
		for _, text := range texts {
			msgs = append(msgs, &protocol.ChatMessage{Role: "user", Text: text}, &protocol.ChatMessage{Role: "assistant", Text: "ok"})
		}
		signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Messages: msgs}})
		settlePending(state)
	}
	shown := func() []string {
		var out []string
		for _, p := range signal.Peek(state.pending) {
			out = append(out, p.Text)
		}
		return out
	}
	read("yes")
	m.notePending("s", "yes")
	m.notePending("s", "then this")
	if got := shown(); !slices.Equal(got, []string{"yes", "then this"}) {
		t.Fatalf("pending %q", got)
	}
	if turns := pendingTurns(signal.Peek(state.pending)); len(turns) != 2 || !turns[0].Sending {
		t.Fatalf("turns %+v", turns)
	}
	read("yes", "yes") // the same words again: the first is in
	if got := shown(); !slices.Equal(got, []string{"then this"}) {
		t.Fatalf("after the first was logged, pending %q", got)
	}
	read("yes", "yes", "then this, as the agent wrote it down")
	if got := shown(); len(got) != 0 {
		t.Fatalf("after both were logged, pending %q", got)
	}
	m.notePending("s", "/model")
	p := signal.Peek(state.pending)
	p[0].At = time.Now().Add(-time.Minute)
	settlePending(state)
	if got := shown(); len(got) != 0 {
		t.Fatalf("a command the log never has is still pending: %q", got)
	}
}

func TestADragCopiesAcrossTheTurnsOfAChat(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c",
		Messages: []*protocol.ChatMessage{
			{Role: "user", Text: "Why does it fail"},
			{Role: "assistant", Text: "Because the path is wrong."},
		}}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	p.Frame()
	p.Frame()
	sem := p.Semantics()
	question, ok := sem.Find(ggui.RoleText, "Why does it fail")
	if !ok {
		t.Fatalf("no question:\n%s", sem)
	}
	answer, ok := sem.Find(ggui.RoleText, "Because the path is wrong.")
	if !ok {
		t.Fatalf("no answer:\n%s", sem)
	}
	q, a := question.Rect, answer.Rect
	from := ggui.Pt(q.Origin.X+1, q.Origin.Y+q.Size.H/2)
	to := ggui.Pt(a.Origin.X+a.Size.W-1, a.Origin.Y+a.Size.H/2)
	p.Press(from)
	p.Move(to)
	p.Release(to)
	p.Key("cmd+c")
	if got := p.Clipboard().Read(); !strings.Contains(got, "Why does it fail") || !strings.Contains(got, "Because the path is wrong") {
		t.Fatalf("a drag from the question to the answer copied %q", got)
	}
}

// A conversation selects as one: a drag runs from one message into the
// next, and a click in the feed's room below a short conversation drops
// all of it.
func TestAChatSelectsAsOne(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude"}})
	state := m.chatState("s")
	turns := ggui.State(chatTurns([]*protocol.ChatMessage{
		{Role: "assistant", Text: "First reply here.", Id: "a"},
		{Role: "user", Text: "A question.", Id: "b"},
		{Role: "assistant", Text: "Last reply.", Id: "c"},
	}, nil))
	p := ggui.ProbeBuilder(func() ggui.Widget {
		_, feed := chatFeed(m, "s", state, turns, widget.EmptyBox(), nil, nil)
		return feed
	}, ggui.Sz(800, 700))
	defer p.Close()
	p.Frame()
	find := func(name string) ggui.SemNode {
		t.Helper()
		n, ok := p.Semantics().Find(ggui.RoleText, name)
		if !ok {
			t.Fatalf("no %q:\n%s", name, p.Semantics().String())
		}
		return n
	}
	selected := func() int {
		n := 0
		for _, name := range []string{"First reply here.", "Last reply."} {
			if s := find(name); s.SelEnd > s.SelStart {
				n++
			}
		}
		return n
	}
	first, last := find("First reply here."), find("Last reply.")
	p.Press(first.Rect.Origin.Add(ggui.Pt(2, 5)))
	p.Move(last.Rect.Origin.Add(ggui.Pt(20, 5)))
	p.Release(last.Rect.Origin.Add(ggui.Pt(20, 5)))
	p.Frame()
	if n := selected(); n != 2 {
		t.Fatalf("a drag across the conversation selected %d replies", n)
	}
	p.Click(ggui.Pt(400, 650)) // below the last message
	p.Frame()
	if n := selected(); n != 0 {
		t.Fatalf("a click below the conversation left %d replies selected", n)
	}
}

// At the top of a conversation, the first message clears the floating view
// switch and host badge, and scrolling over the top band between them still
// moves the feed so messages pass under the controls instead of hitting a
// deadzone.
func TestChatStartsBelowItsFloatingControls(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "host", Name: "host"}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "host", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	m.setChatMode("s", true)
	state := m.chatState("s")
	state.loading = true
	messages := make([]*protocol.ChatMessage, 60)
	for i := range messages {
		messages[i] = &protocol.ChatMessage{Role: "user", Text: fmt.Sprintf("turn %d", i)}
	}
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{
		Supported:    true,
		Conversation: "c",
		Messages:     messages,
	}})

	size := ggui.Sz(420, 700)
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, size)
	defer p.Close()
	for range 3 {
		p.Frame()
	}

	// Scroll back to the top of the conversation so turn 0 is at rest.
	mid := ggui.Pt(size.W/2, size.H/2)
	prevY := -1.0
	for range 30 {
		p.ScrollPixels(mid, ggui.Pt(0, 1000), ggui.Mods{})
		p.Frame()
		if first, ok := p.Semantics().Find(ggui.RoleText, "turn 0"); ok && !first.Rect.Empty() {
			if first.Rect.Origin.Y == prevY {
				break
			}
			prevY = first.Rect.Origin.Y
		}
	}

	sw, ok := p.Semantics().Find(ggui.RoleButton, T("Terminal"))
	if !ok || sw.Rect.Empty() {
		t.Fatalf("missing view switch:\n%s", p.Semantics().String())
	}
	host, ok := p.Semantics().Find(ggui.RoleText, "host")
	if !ok || host.Rect.Empty() {
		t.Fatalf("missing host badge:\n%s", p.Semantics().String())
	}
	first, ok := p.Semantics().Find(ggui.RoleText, "turn 0")
	if !ok || first.Rect.Empty() {
		t.Fatalf("missing turn 0 at top of feed:\n%s", p.Semantics().String())
	}

	swBottom := sw.Rect.Origin.Y + sw.Rect.Size.H
	hostBottom := host.Rect.Origin.Y + host.Rect.Size.H
	if first.Rect.Origin.Y < swBottom || first.Rect.Origin.Y < hostBottom {
		t.Fatalf("turn 0 top %.1f overlaps floating controls (switch bottom %.1f, host bottom %.1f)",
			first.Rect.Origin.Y, swBottom, hostBottom)
	}

	// Scrolling over the top band between the floating controls must scroll
	// the feed so turn 0 passes upward under the view switch.
	band := ggui.Pt(size.W/2, sessionControlsBottom/2)
	p.ScrollPixels(band, ggui.Pt(0, -sessionControlsBottom), ggui.Mods{})
	p.Frame()

	after, ok := p.Semantics().Find(ggui.RoleText, "turn 0")
	if !ok || after.Rect.Empty() {
		t.Fatalf("missing turn 0 after scrolling from top band:\n%s", p.Semantics().String())
	}
	if after.Rect.Origin.Y >= first.Rect.Origin.Y || after.Rect.Origin.Y >= swBottom {
		t.Fatalf("turn 0 top after top-band scroll = %.1f (was %.1f), want < %.1f",
			after.Rect.Origin.Y, first.Rect.Origin.Y, swBottom)
	}
}

func TestChatFontSizeRelayout(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", State: protocol.StateRunning}})
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	signal.Set(state.draft, "keep this draft")
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c",
		Messages: []*protocol.ChatMessage{{Role: "user", Text: "Question"}, {Role: "assistant", Text: "Answer"}}}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return ggui.Provide(ggui.TextScaleKey, 1.25, chatView(m, "s", 1)) }, ggui.Sz(900, 700))
	defer p.Close()
	heights := func() [3]float64 {
		p.Frame()
		p.Frame()
		var h [3]float64
		for i, name := range []string{"Question", "Answer", T("Message")} {
			role := ggui.RoleText
			if i == 2 {
				role = ggui.RoleTextField
			}
			n, ok := p.Semantics().Find(role, name)
			if !ok {
				t.Fatalf("missing %s: %s", name, p.Semantics().String())
			}
			h[i] = n.Rect.Size.H
		}
		return h
	}
	before := heights()
	signal.Update(m.Prefs, func(v prefs) prefs { v.ChatFontSize = 21; return v })
	after := heights()
	for i, h := range before {
		if after[i] <= h {
			t.Fatalf("expected larger question, answer and composer: %v -> %v", before, after)
		}
	}
	signal.Update(m.Prefs, func(v prefs) prefs { v.ChatFontSize = defaultChatFontSize; return v })
	if reset := heights(); reset != before || m.composerDraft("s") != "keep this draft" {
		t.Fatalf("reset heights %v, want %v, draft %q", reset, before, m.composerDraft("s"))
	}
}

func TestChatMaxWidthRelayout(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp", State: protocol.StateRunning}})
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	signal.Set(state.draft, "keep this draft")
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(1400, 700))
	defer p.Close()
	field := func() ggui.Rect {
		p.Frame()
		f, ok := p.Semantics().Find(ggui.RoleTextField, T("Message"))
		if !ok {
			t.Fatal("missing composer")
		}
		return f.Rect
	}
	for _, compact := range []bool{false, true} {
		signal.Update(m.Prefs, func(v prefs) prefs { v.CompactChat = compact; v.ChatMaxWidth = defaultChatMaxWidth; return v })
		initial := field()
		for _, limit := range []int{1200, 600, 1800, defaultChatMaxWidth} {
			signal.Update(m.Prefs, func(v prefs) prefs { v.ChatMaxWidth = limit; return v })
			got := field()
			delta := float64(min(limit, 1400) - defaultChatMaxWidth)
			if got.Size.W != initial.Size.W+delta || got.Origin.X != initial.Origin.X-delta/2 || m.composerDraft("s") != "keep this draft" {
				t.Fatalf("compact=%v width=%d: initial %v, got %v, draft %q", compact, limit, initial, got, m.composerDraft("s"))
			}
		}
	}
}

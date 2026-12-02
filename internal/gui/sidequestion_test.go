package gui

import (
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseSideQuestionCommand(t *testing.T) {
	cases := []struct {
		agent   string
		draft   string
		wantQ   string
		wantHit bool
	}{
		{"claude", "/btw which file holds retry?", "which file holds retry?", true},
		{"claude", "/btw", "", true},
		{"claude", "  /BTW   why this approach?  ", "why this approach?", true},
		{"claude", "/side hello", "hello", true},
		{"claude", "/side", "", true},
		{"codex", "/side which file?", "which file?", true},
		{"codex", "/btw which file?", "which file?", true},
		{"agy", "/side which file owns the retry logic?", "which file owns the retry logic?", true},
		{"agy", "/btw what does this error mean?", "what does this error mean?", true},
		{"claude", "normal message about /btw", "", false},
		{"claude", "normal message about /side", "", false},
		{"claude", "/compact now", "", false},
	}
	for _, tc := range cases {
		q, ok := parseSideQuestionCommand(tc.agent, tc.draft)
		if ok != tc.wantHit || q != tc.wantQ {
			t.Errorf("parseSideQuestionCommand(%q, %q) = (%q, %v), want (%q, %v)", tc.agent, tc.draft, q, ok, tc.wantQ, tc.wantHit)
		}
	}
}

func TestSideQuestionPreservesDraftAndHistory(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	link := newFakeLink()
	conn, err := newTermConn("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.close() }()

	m.conns["s1"] = conn
	m.Attached.Set([]string{"s1"})
	m.Sessions.Set([]*protocol.SessionInfo{{
		Id:      "s1",
		NodeId:  "n1",
		Agent:   "claude",
		Project: "/work/app",
		State:   protocol.StateRunning,
		Status:  protocol.AgentWorking,
		Caps:    protocol.CapChat | protocol.CapSideQuestion,
	}})

	state := m.chatState("s1")
	state.draft.Set("my unfinished main draft")
	state.result.Set(chatResult{
		Loaded: true,
		Chat: &protocol.Chat{
			Supported:    true,
			Conversation: "conv-1",
			Messages: []*protocol.ChatMessage{
				{Role: "user", Text: "Refactor the daemon"},
			},
		},
	})

	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s1", 1) }, ggui.Sz(1100, 720))
	defer p.Close()
	p.Frame()

	// 1. Clicking /side opens the side chat panel without changing the main draft.
	btn, ok := p.Semantics().Find(ggui.RoleButton, T("Open side chat"))
	if !ok {
		t.Fatalf("missing /side button in composer bar:\n%s", p.Semantics().String())
	}
	p.Click(btn.Rect.Center())
	p.Frame()

	if !ggui.Peek(state.side.open) {
		t.Fatal("expected side chat panel to be open")
	}
	if got := m.composerDraft("s1"); got != "my unfinished main draft" {
		t.Fatalf("main composer draft mutated to %q", got)
	}

	// 2. Populating a multi-turn thread displays answers with Copy and Send to composer,
	// without adding anything to chat messages, pending turns, or composer history.
	state.side.entries.Set([]sideChatEntry{
		{
			ID:       1,
			Question: "which file owns the retry logic?",
			Answer:   "It lives in `internal/daemon/codex_appserver.go`.",
			Mode:     protocol.SideQuestionModeNative,
		},
		{
			ID:       2,
			Question: "what is the max retry count?",
			Answer:   "It retries up to 3 times with backoff.",
			Mode:     protocol.SideQuestionModeFallback,
		},
	})
	p.Frame()

	if _, ok := p.Semantics().Find(ggui.RoleText, T("Side chat")); !ok {
		t.Fatalf("side chat panel heading not rendered:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Copy")); !ok {
		t.Fatalf("Copy button missing in side chat panel:\n%s", p.Semantics().String())
	}
	sendBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Send to composer"))
	if !ok {
		t.Fatalf("Send to composer button missing in side chat panel:\n%s", p.Semantics().String())
	}

	// Main chat history and pending turns remain completely untouched.
	if got := len(ggui.Peek(state.result).Chat.GetMessages()); got != 1 {
		t.Fatalf("chat history length changed to %d, want 1", got)
	}
	if got := len(ggui.Peek(state.pending)); got != 0 {
		t.Fatalf("pending messages = %d, want 0", got)
	}
	if got := len(state.sent); got != 0 {
		t.Fatalf("composer sent history = %d, want 0", got)
	}

	// 3. Clicking "Send to composer" appends the answer to the existing main draft.
	p.Click(sendBtn.Rect.Center())
	p.Frame()
	wantDraft := "my unfinished main draft\n\nIt lives in `internal/daemon/codex_appserver.go`."
	if got := m.composerDraft("s1"); got != wantDraft {
		t.Fatalf("composer draft = %q, want %q", got, wantDraft)
	}

	// 4. Closing the panel preserves completed side-chat entries; clearing drops them.
	closeBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Close side chat"))
	if !ok {
		t.Fatalf("Close side chat button missing:\n%s", p.Semantics().String())
	}
	p.Click(closeBtn.Rect.Center())
	p.Frame()
	if ggui.Peek(state.side.open) {
		t.Fatal("side chat panel stayed open after close")
	}
	if got := len(ggui.Peek(state.side.entries)); got != 2 {
		t.Fatalf("closing side chat dropped %d entries", 2-got)
	}
	m.clearSideChat("s1")
	if got := len(ggui.Peek(state.side.entries)); got != 0 {
		t.Fatalf("clearSideChat left %d entries", got)
	}

	// 5. Typing `/side ...` directly in the composer intercepts it without writing
	// to the PTY or queueing a pending turn.
	m.setComposerDraft("s1", "/side what port does makod use?")
	m.sendComposer("s1")
	p.Frame()
	if got := link.typed(); got != "" {
		t.Fatalf("/side leaked to PTY: %q", got)
	}
	if got := m.composerDraft("s1"); got != "" {
		t.Fatalf("expected /side command cleared from composer draft, got %q", got)
	}
	if got := len(ggui.Peek(state.pending)); got != 0 {
		t.Fatalf("/side added %d pending turns, want 0", got)
	}
	if got := ggui.Peek(state.side.question); got != "what port does makod use?" {
		t.Fatalf("side question = %q", got)
	}
}

func TestSideQuestionWorksInSpaceWindowAndHidesForUnsupported(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.Spaces.Set(spaceList{
		Spaces: []space{
			{ID: "sp-oss", Name: "OSS", Color: "teal", Owners: []string{"github.com/oss"}},
		},
	})
	m.Sessions.Set([]*protocol.SessionInfo{
		{
			Id: "s-oss", NodeId: "n1", Agent: "claude", Project: "/oss/mako", Owner: "github.com/oss",
			State: protocol.StateRunning, Status: protocol.AgentWorking,
			Caps: protocol.CapChat | protocol.CapSideQuestion,
		},
		{
			Id: "s-shell", NodeId: "n1", Agent: "shell", Project: "/oss/mako", Owner: "github.com/oss",
			State: protocol.StateRunning, Caps: 0,
		},
	})
	m.Attached.Set([]string{"s-oss", "s-shell"})
	m.setChatMode("s-oss", true)
	m.chatState("s-oss").side.open.Set(true)
	m.chatState("s-oss").side.question.Set("why is it slow?")
	m.chatState("s-oss").side.answer.Set("It is indexing large files.")

	sw := m.openSpaceWindow("sp-oss")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	m.spaceWindowSelectSession(sw, "s-oss")

	spaceProbe := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowView(m, sw) }, ggui.Sz(1040, 720))
	defer spaceProbe.Close()
	spaceProbe.Frame()

	sem := spaceProbe.Semantics().String()
	if !strings.Contains(sem, T("Side chat")) || !strings.Contains(sem, T("Send to composer")) {
		t.Fatalf("Space window did not render side chat panel:\n%s", sem)
	}

	// Plain shell session has no side-chat capability -> button is hidden.
	if ok, reason := m.sideQuestionCapable("s-shell"); ok || reason == "" {
		t.Fatalf("sideQuestionCapable(shell) = (%v, %q), want (false, reason)", ok, reason)
	}
}

func TestSideQuestionGatingEscapeAndTabCloseCancel(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.Nodes.Set([]*protocol.Node{
		{Id: "n-old", Revision: protocol.RevisionSideQuestion - 1},
		{Id: "n-new", Revision: protocol.RevisionSideQuestion},
	})
	m.Sessions.Set([]*protocol.SessionInfo{
		{Id: "s-old", NodeId: "n-old", Agent: "claude", Project: "/work", State: protocol.StateRunning, Caps: protocol.CapChat | protocol.CapSideQuestion},
		{Id: "s-new", NodeId: "n-new", Agent: "claude", Project: "/work", State: protocol.StateRunning, Caps: protocol.CapChat | protocol.CapSideQuestion},
	})

	// 1. Outdated daemon must NOT intercept /side in sendComposer or clear the draft.
	m.setComposerDraft("s-old", "/side hello?")
	m.sendComposer("s-old")
	if got := m.composerDraft("s-old"); got != "/side hello?" {
		t.Fatalf("outdated daemon cleared /side draft to %q", got)
	}
	if ggui.Peek(m.chatState("s-old").side.open) {
		t.Fatal("outdated daemon opened side chat panel")
	}

	// 2. Escape closes an open side chat panel via handleEscape.
	m.setChatMode("s-new", true)
	m.Selected.Set("s-new")
	m.Page.Set("workspace")
	sq := m.chatState("s-new").side
	sq.open.Set(true)
	sq.question.Set("q")
	sq.answer.Set("a")
	m.handleEscape(nil)
	if ggui.Peek(sq.open) {
		t.Fatal("handleEscape did not close open side chat panel")
	}

	// 3. Closing/forgetting a session tab cancels an in-flight side-chat request.
	cancelled := false
	sq.open.Set(true)
	sq.loading.Set(true)
	sq.cancel = func() { cancelled = true }
	m.forgetTab("s-new")
	if !cancelled {
		t.Fatal("forgetTab did not cancel in-flight side-chat request")
	}
}

func TestSideQuestionPanelClampsWidthInNarrowPane(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	// Verify clampSidePanelWidth math across wide, narrow, and unbounded panes.
	cases := []struct {
		desired, parent, want float64
	}{
		{340, 1200, 340},
		{520, 1200, 520},
		{520, 800, 360}, // 800 * 0.45
		{340, 500, 225}, // 500 * 0.45
		{420, 500, 225}, // clamped to 45% of narrow 500px pane
		{340, 400, 200}, // minClampedSidePanelWidth floor
		{340, 150, 150}, // never exceeds parent width
		{340, math.Inf(1), 340},
	}
	for _, tc := range cases {
		if got := clampSidePanelWidth(tc.desired, tc.parent); got != tc.want {
			t.Errorf("clampSidePanelWidth(%v, %v) = %v, want %v", tc.desired, tc.parent, got, tc.want)
		}
	}

	// Render chatView in a narrow 500px pane with desired panelWidth=420 and
	// verify the side chat panel clamps cleanly without overflowing or crushing
	// the main chat pane.
	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.Sessions.Set([]*protocol.SessionInfo{{
		Id:      "s1",
		NodeId:  "n1",
		Agent:   "claude",
		Project: "/work/app",
		State:   protocol.StateRunning,
		Caps:    protocol.CapChat | protocol.CapSideQuestion,
	}})
	m.Attached.Set([]string{"s1"})
	state := m.chatState("s1")
	state.side.open.Set(true)
	state.side.panelWidth.Set(420)
	state.side.entries.Set([]sideChatEntry{{
		ID:       1,
		Question: "where is the parser?",
		Answer:   "It is in parser.go.",
		Mode:     protocol.SideQuestionModeNative,
	}})

	const paneW = 500.0
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s1", 1) }, ggui.Sz(paneW, 600))
	defer p.Close()
	p.Frame()

	sideInput, ok := p.Semantics().Find(ggui.RoleTextField, T("Side chat input"))
	if !ok {
		t.Fatalf("Side chat input not found in narrow pane:\n%s", p.Semantics().String())
	}
	wantSideW := clampSidePanelWidth(420, paneW) // 225
	minSideLeft := paneW - wantSideW - 1         // 274 (1px tolerance)
	if sideInput.Rect.Origin.X < minSideLeft {
		t.Fatalf("side chat panel overflowed left into main chat: input left=%v < %v (rect=%+v)",
			sideInput.Rect.Origin.X, minSideLeft, sideInput.Rect)
	}
	if sideInput.Rect.Origin.X+sideInput.Rect.Size.W > paneW+1 {
		t.Fatalf("side chat panel overflowed right edge: right=%v > %v (rect=%+v)",
			sideInput.Rect.Origin.X+sideInput.Rect.Size.W, paneW, sideInput.Rect)
	}

	mainComposer, ok := p.Semantics().Find(ggui.RoleTextField, T("Message"))
	if !ok {
		t.Fatalf("main composer not found in narrow pane:\n%s", p.Semantics().String())
	}
	if mainComposer.Rect.Size.W < 150 {
		t.Fatalf("main chat composer crushed to width %v in 500px pane", mainComposer.Rect.Size.W)
	}
}

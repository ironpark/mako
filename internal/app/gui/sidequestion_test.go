package gui

import (
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseSideQuestionCommand(t *testing.T) {
	cases := []struct {
		draft   string
		wantQ   string
		wantHit bool
	}{
		{"/btw which file holds retry?", "which file holds retry?", true},
		{"/btw", "", true},
		{"  /BTW   why this approach?  ", "why this approach?", true},
		{"/btw\twhich file?\nAnd why?", "which file?\nAnd why?", true},
		{"/btw\nwhy?", "why?", true},
		{"/side hello", "hello", true},
		{"/side", "", true},
		{"normal message about /btw", "", false},
		{"normal message about /side", "", false},
		{"/btw-later", "", false},
		{"/compact now", "", false},
	}
	for _, tc := range cases {
		q, ok := parseSideQuestionCommand(tc.draft)
		if ok != tc.wantHit || q != tc.wantQ {
			t.Errorf("parseSideQuestionCommand(%q) = (%q, %v), want (%q, %v)", tc.draft, q, ok, tc.wantQ, tc.wantHit)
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
	defer func() { close(link.in); conn.Close() }()

	m.sessions.conns["s1"] = conn
	signal.Set(m.sessions.Attached, []string{"s1"})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:      "s1",
		NodeId:  "n1",
		Agent:   "claude",
		Project: "/work/app",
		State:   protocol.StateRunning,
		Status:  protocol.AgentWorking,
		Caps:    protocol.CapChat | protocol.CapSideQuestion,
	}})

	state := m.chatState("s1")
	signal.Set(state.draft, "my unfinished main draft")
	signal.Set(state.result, chatResult{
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

	// 1. Composer bar omits the redundant /side button; opening side chat via
	// action/command slides the panel open without changing the main draft.
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Open side chat")); ok {
		t.Fatalf("unexpected /side button in composer bar:\n%s", p.Semantics().String())
	}
	m.openSideQuestion("s1")
	partlyOpen := false
	for range 6 {
		p.Advance(drawerDuration / 4)
		partlyOpen = partlyOpen || (state.side.lastShownW > 0 && state.side.lastShownW < defaultSidePanelWidth)
	}
	if !partlyOpen || state.side.lastShownW < minSidePanelWidth {
		t.Fatalf("side chat panel did not slide smoothly open: partly=%v width=%v", partlyOpen, state.side.lastShownW)
	}

	if !signal.Peek(state.side.open) {
		t.Fatal("expected side chat panel to be open")
	}
	if got := m.composerDraft("s1"); got != "my unfinished main draft" {
		t.Fatalf("main composer draft mutated to %q", got)
	}

	// 2. Populating a multi-turn thread displays answers with Copy and Send to composer,
	// without adding anything to chat messages, pending turns, or composer history.
	signal.Set(state.side.entries, []sideChatEntry{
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
	if got := len(signal.Peek(state.result).Chat.GetMessages()); got != 1 {
		t.Fatalf("chat history length changed to %d, want 1", got)
	}
	if got := len(signal.Peek(state.pending)); got != 0 {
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
	partlyClosed := false
	for range 6 {
		p.Advance(drawerDuration / 4)
		partlyClosed = partlyClosed || (state.side.lastShownW > 0 && state.side.lastShownW < defaultSidePanelWidth)
	}
	if !partlyClosed || state.side.lastShownW != 0 {
		t.Fatalf("side chat panel did not slide smoothly closed: partly=%v width=%v", partlyClosed, state.side.lastShownW)
	}
	if signal.Peek(state.side.open) {
		t.Fatal("side chat panel stayed open after close")
	}
	if got := len(signal.Peek(state.side.entries)); got != 2 {
		t.Fatalf("closing side chat dropped %d entries", 2-got)
	}
	m.clearSideChat("s1")
	if got := len(signal.Peek(state.side.entries)); got != 0 {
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
	if got := len(signal.Peek(state.pending)); got != 0 {
		t.Fatalf("/side added %d pending turns, want 0", got)
	}
	if got := signal.Peek(state.side.question); got != "what port does makod use?" {
		t.Fatalf("side question = %q", got)
	}
}

func TestSideQuestionWorksInSpaceWindowAndHidesForUnsupported(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-oss", Name: "OSS", Color: "teal", Owners: []string{"github.com/oss"}},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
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
	signal.Set(m.sessions.Attached, []string{"s-oss", "s-shell"})
	m.setChatMode("s-oss", true)
	signal.Set(m.chatState("s-oss").side.open, true)
	signal.Set(m.chatState("s-oss").side.question, "why is it slow?")
	signal.Set(m.chatState("s-oss").side.answer, "It is indexing large files.")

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
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "n-old", Revision: protocol.RevisionSideQuestion - 1},
		{Id: "n-new", Revision: protocol.RevisionSideQuestion},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-old", NodeId: "n-old", Agent: "claude", Project: "/work", State: protocol.StateRunning, Caps: protocol.CapChat | protocol.CapSideQuestion},
		{Id: "s-new", NodeId: "n-new", Agent: "claude", Project: "/work", State: protocol.StateRunning, Caps: protocol.CapChat | protocol.CapSideQuestion},
	})

	// 1. Outdated daemon must NOT intercept /side in sendComposer or clear the draft.
	m.setComposerDraft("s-old", "/side hello?")
	m.sendComposer("s-old")
	if got := m.composerDraft("s-old"); got != "/side hello?" {
		t.Fatalf("outdated daemon cleared /side draft to %q", got)
	}
	if signal.Peek(m.chatState("s-old").side.open) {
		t.Fatal("outdated daemon opened side chat panel")
	}

	// 2. Escape closes an open side chat panel via handleEscape.
	m.setChatMode("s-new", true)
	signal.Set(m.layout.Selected, "s-new")
	signal.Set(m.settings.Page, "workspace")
	sq := m.chatState("s-new").side
	signal.Set(sq.open, true)
	signal.Set(sq.question, "q")
	signal.Set(sq.answer, "a")
	m.handleEscape(nil)
	if signal.Peek(sq.open) {
		t.Fatal("handleEscape did not close open side chat panel")
	}

	// 3. Closing/forgetting a session tab cancels an in-flight side-chat request.
	cancelled := false
	signal.Set(sq.open, true)
	signal.Set(sq.loading, true)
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:      "s1",
		NodeId:  "n1",
		Agent:   "claude",
		Project: "/work/app",
		State:   protocol.StateRunning,
		Caps:    protocol.CapChat | protocol.CapSideQuestion,
	}})
	signal.Set(m.sessions.Attached, []string{"s1"})
	state := m.chatState("s1")
	signal.Set(state.side.open, true)
	signal.Set(state.side.panelWidth, 420)
	signal.Set(state.side.entries, []sideChatEntry{{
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

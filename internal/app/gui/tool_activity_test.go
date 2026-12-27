package gui

import (
	"cmp"
	"image"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestActivityBoundaries(t *testing.T) {
	a := &protocol.SubAgent{Running: true}
	msgs := []*protocol.ChatMessage{
		{Role: "user", Text: "first"},
		{Role: "tool", Id: "r", Kind: protocol.ToolRead},
		{Role: "assistant", Text: "looking"},
		{Role: "tool", Id: "task", Kind: protocol.ToolTask, Pending: true},
		{Role: "assistant", Text: "answer"},
		{Role: "user", Text: "second"},
		{Role: "tool", Id: "bad", Error: true},
		{Role: "tool", Id: "ask", Kind: protocol.ToolQuestion},
		{Role: "tool", Id: "ok"},
		{Role: "handoff"},
		{Role: "tool", Id: "new"},
	}
	raw := chatTurns(msgs, map[string]*protocol.SubAgent{"task": a})
	quiet := presentActivity(raw, activityQuiet, true)
	if len(quiet) != 10 || quiet[2].Messages[0] != msgs[4] || len(quiet[3].Messages) != 2 || quiet[3].Agents[1] != a || quiet[5].Messages[0] != msgs[6] || quiet[6].Messages[0] != msgs[7] || quiet[8].Messages[0] != msgs[9] {
		t.Fatalf("quiet misplaced a request or prompt: %+v", quiet)
	}
	ghost := presentActivity(raw, activityGhost, true)
	if len(ghost) != 7 || ghost[4].Messages[0] != msgs[6] || ghost[5].Messages[0] != msgs[7] || ghost[5].Activity != activityVerbose {
		t.Fatalf("ghost lost an exception: %+v", ghost)
	}
	balanced := presentActivity(raw, activityBalanced, true)
	if len(balanced) != 11 || balanced[3].Agents[0] != a || len(raw[6].Messages) != 3 || raw[1].Activity != "" {
		t.Fatal("projection changed source or merged across prose")
	}
}

func TestActivityShellExit(t *testing.T) {
	for _, cmd := range []string{"rg needle", "grep needle", "rg needle | sort", "! grep needle", "go test ./...", "rg needle; exit 1", "grep needle 2>err"} {
		msg := &protocol.ChatMessage{Role: "tool", Kind: protocol.ToolShell, Text: `{"command":"` + cmd + `"}`, ExitCode: new(int32(1))}
		want := cmd != "rg needle" && cmd != "grep needle"
		if activityWarning(msg) != want {
			t.Errorf("unexpected warning for %q", cmd)
		}
		msg.Result = "permission denied"
		if !activityWarning(msg) {
			t.Errorf("lost diagnostic for %q", cmd)
		}
	}
}

func TestActivityFindHiddenCall(t *testing.T) {
	raw := chatTurns([]*protocol.ChatMessage{{Role: "tool", Id: "1"}, {Role: "tool", Id: "2", Result: "unique_marker"}, {Role: "tool", Id: "3", Kind: protocol.ToolSecret, Text: "unique_marker"}}, nil)
	hits := toolMatches(raw, "UNIQUE_marker")
	if len(hits) != 1 {
		t.Fatalf("matches %v", hits)
	}
	shown := presentActivity(revealToolMatch(raw, hits[0]), activityGhost, true)
	if len(shown) != 2 || shown[0].Excerpt != "unique_marker" || shown[0].Messages[0].Id != "2" || len(presentActivity(raw, activityGhost, true)) != 1 {
		t.Fatal("selected call should be visible only during search")
	}
}

func TestActivityChatLevels(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "codex", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	s := m.chatState("s")
	s.loading = true
	msgs := []*protocol.ChatMessage{
		{Role: "tool", Id: "a", Kind: protocol.ToolShell, Tool: "Bash", Text: `{"command":"go test ./private"}`, Detail: "go test ./private"},
		{Role: "tool", Id: "b", Kind: protocol.ToolShell, Tool: "Bash", Text: `{"command":"git status"}`, Detail: "git status"},
	}
	signal.Set(s.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: msgs}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(430, 600))
	defer p.Close()
	p.Frame()
	row, ok := p.Find(Tf("%d tool calls", 2) + "  " + T("Command") + " 2")
	if !ok || strings.Contains(p.Semantics().String(), "private") {
		t.Fatalf("expected collapsed summary: %s", p.Semantics().String())
	}
	p.Click(row.Center())
	p.Settle(time.Second)
	if !strings.Contains(p.Semantics().String(), "private") {
		t.Fatal("summary did not reveal commands")
	}
	signal.Set(s.activity, activityGhost)
	p.Settle(time.Second)
	if strings.Contains(p.Semantics().String(), "private") || strings.Contains(p.Semantics().String(), Tf("%d tool calls", 2)) {
		t.Fatal("ghost kept ordinary calls")
	}
	signal.Set(m.overlays.FindText, "tool:private")
	m.openFind()
	for range 8 {
		p.Frame()
	}
	if !strings.Contains(p.Semantics().String(), "private") {
		t.Fatalf("missing search excerpt: %s", p.Semantics().String())
	}
	p.Key("escape")
	p.Settle(time.Second)
	if strings.Contains(p.Semantics().String(), "private") {
		t.Fatal("search did not restore Ghost")
	}
	signal.Set(s.activity, activityCompact)
	p.Settle(time.Second)
	if _, ok := p.Find(T("Command") + " ×2  git"); !ok {
		t.Fatalf("missing compact header: %s", p.Semantics().String())
	}
	signal.Set(s.activity, "")
	p.Settle(time.Second)
	if !strings.Contains(p.Semantics().String(), "private") {
		t.Fatal("lost expanded state")
	}
}

func TestActivityMenuOverride(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	s := m.chatState("s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return activityMenu(m, s) }, ggui.Sz(430, 600))
	defer p.Close()
	p.Frame()
	click := func(name string) {
		t.Helper()
		item, ok := p.Find(name)
		if !ok {
			t.Fatalf("missing %q in %s", name, p.Semantics().String())
		}
		p.Click(item.Center())
		p.Settle(time.Second)
	}
	click(T("Tool activity"))
	click(activityLabel(activityGhost))
	if signal.Peek(s.activity) != activityGhost || signal.Peek(m.Prefs).ToolActivity != activityBalanced {
		t.Fatal("menu must only override this chat")
	}
	click(T("Tool activity"))
	click(T("Use appearance setting"))
	if signal.Peek(s.activity) != "" {
		t.Fatal("menu didn't clear override")
	}
}

func TestActivityQuietEditCount(t *testing.T) {
	edits := []*protocol.ChatMessage{
		{Kind: protocol.ToolEdit, Text: `{"path":"./main.go"}`},
		{Kind: protocol.ToolWrite, Text: `{"path":"main.go"}`},
	}
	if _, detail := activitySummary(edits, activityQuiet); detail != Tf("Files edited ×%d", 1) {
		t.Fatalf("repeated edit counted twice: %q", detail)
	}
	edits[1].Pending = true
	if _, detail := activitySummary(edits, activityQuiet); detail != T("Edit")+" ×2" {
		t.Fatalf("unconfirmed edit counted as a file: %q", detail)
	}
}

func TestActivityCallsContinueOnSummarySpine(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	calls := []*protocol.ChatMessage{
		{Role: "tool", Id: "a", Tool: "shell", Kind: protocol.ToolShell, Text: `{"command":"git status"}`, Detail: "git status", Result: "STATUS_RESULT"},
		{Role: "tool", Id: "b", Tool: "shell", Kind: protocol.ToolShell, Text: `{"command":"git diff"}`, Detail: "git diff", Result: "DIFF_RESULT"},
	}
	for _, level := range []string{activityCompact, activityBalanced} {
		t.Run(level, func(t *testing.T) {
			s := m.chatState(level)
			turn := presentActivity(chatTurns(calls, nil), level, true)[0]
			p := ggui.ProbeBuilder(func() ggui.Widget { return activityLog(m, level, s, turn) }, ggui.Sz(380, 520))
			defer p.Close()
			p.Frame()
			title, detail := activitySummary(calls, level)
			summary := title + "  " + detail
			find := func(label string) ggui.Rect {
				t.Helper()
				r, ok := p.Find(label)
				if !ok {
					t.Fatalf("missing %q in %s", label, p.Semantics().String())
				}
				return r.Rect
			}
			click := func(label string) {
				p.Click(find(label).Center())
				p.Settle(time.Second)
			}
			click(summary)
			head := find(summary)
			first, second := find("shell  git status"), find("shell  git diff")
			if first.Origin.X != head.Origin.X || second.Origin.X != head.Origin.X || !(head.Origin.Y < first.Origin.Y && first.Origin.Y < second.Origin.Y) {
				t.Fatalf("nested calls: %v %v %v", head, first, second)
			}
			if _, ok := p.Find(Tf("Collapse %s", "shell · "+Tf("%d tool calls", 2))); ok {
				t.Fatal("second group toggle under summary")
			}
			click("shell  git diff")
			page := p.Semantics().String()
			if !strings.Contains(page, "DIFF_RESULT") || strings.Contains(page, "STATUS_RESULT") {
				t.Fatalf("wrong output expanded: %s", page)
			}
			click(summary)
			if _, ok := p.Find("shell  git diff"); ok {
				t.Fatal("call remained after summary collapsed")
			}
		})
	}
}

// A screenshot shows under its call at every level without opening
// anything. With the setting off its call folds away like any other, and
// opening the call shows it.
func TestToolImagesSetting(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	calls := []*protocol.ChatMessage{
		{Role: "tool", Id: "a", Tool: "shell", Kind: protocol.ToolShell},
		{Role: "tool", Id: "b", Tool: "screenshot", Images: []string{"/tmp/shot.png"}},
		{Role: "tool", Id: "c", Tool: "shell", Kind: protocol.ToolShell},
	}
	for _, level := range []string{activityCompact, activityBalanced, activityQuiet, activityGhost} {
		alone := func(images bool) bool {
			return slices.ContainsFunc(presentActivity(chatTurns(calls, nil), level, images), func(t chatTurnItem) bool {
				return len(t.Messages) == 1 && t.Messages[0] == calls[1] && t.Activity == activityVerbose
			})
		}
		if !alone(true) || alone(false) {
			t.Errorf("%s: screenshot in view %v with the setting on, %v with it off", level, alone(true), alone(false))
		}
	}

	m := newModel(config.Default(), "")
	defer m.shutdown()
	if !signal.Peek(m.Prefs).ToolImages {
		t.Fatal("tool images are off by default")
	}
	m.cachedImage("\x00/tmp/shot.png", func(done func(decodedImage, error)) {
		done(decodedImage{Img: image.NewRGBA(image.Rect(0, 0, 480, 300))}, nil)
	})
	s := m.chatState("s")
	turn := chatTurns(calls[1:2], nil)[0]
	p := ggui.ProbeBuilder(func() ggui.Widget { return workLog(m, "s", s, turn) }, ggui.Sz(600, 600))
	defer p.Close()
	shows := func() bool {
		p.Settle(time.Second)
		return strings.Contains(p.Semantics().String(), `image "shot.png"`)
	}
	if !shows() {
		t.Fatalf("no screenshot under its call: %s", p.Semantics().String())
	}
	signal.Update(m.Prefs, func(p prefs) prefs { p.ToolImages = false; return p })
	if shows() {
		t.Fatal("the screenshot still shows with the setting off")
	}
	call, ok := p.Find("screenshot")
	if !ok {
		t.Fatalf("no call: %s", p.Semantics().String())
	}
	p.Click(call.Center())
	if !shows() {
		t.Fatalf("no screenshot in the opened call: %s", p.Semantics().String())
	}
}

// A slash command and what it printed are one row, which says both; the
// turns are still counted as the log has them.
func TestCommandAndItsOutputAreOneTurn(t *testing.T) {
	said := func(id, text string) *protocol.ChatMessage {
		return &protocol.ChatMessage{Role: "user", Id: id, Text: text}
	}
	printed := func(id, name, text string) *protocol.ChatMessage {
		return &protocol.ChatMessage{Role: "tool", Id: id, Tool: name, Kind: protocol.ToolCommand, Detail: text, Text: text, Output: true}
	}
	long := "/goal " + strings.Repeat("every test passes ", 10)
	msgs := []*protocol.ChatMessage{
		said("1", "/effort medium"), printed("2", "/effort", "Set effort level to medium"),
		said("3", "/effort high"), printed("4", "/effort", "Set effort level to high"),
		said("5", "/simplify"), {Role: "assistant", Id: "6", Text: "Looking."},
		said("7", long), printed("8", "/goal", "Goal set"),
		said("9", "/tmp/log is full"), {Role: "tool", Id: "10", Tool: "Bash", Kind: protocol.ToolShell},
	}
	state := newModel(config.Default(), "").chatState("s")
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: msgs}})
	_, turns := conversationTurns(state, false)
	var got []string
	for _, turn := range signal.Peek(turns) {
		msg := turn.Messages[0]
		got = append(got, msg.GetRole()+" "+cmp.Or(msg.GetTool(), msg.GetText()))
	}
	want := []string{"tool /effort medium", "tool /effort high", "user /simplify", "assistant Looking.", "user " + long, "tool /goal", "user /tmp/log is full", "tool Bash"}
	if !slices.Equal(got, want) {
		t.Fatalf("the turns are %q, want %q", got, want)
	}
	if n := signal.Peek(turns)[2].UserTurnIndex; n != 2 {
		t.Errorf("the third prompt is counted as %d", n)
	}
	if msgs[1].GetTool() != "/effort" {
		t.Error("the log's own message was changed")
	}
	find := &chatFinder{turns: turns, scroll: &widget.ScrollController{}, marks: map[string]rowMark{}}
	signal.Set(state.seek, chatSeek{Words: chatWords{Role: "user", ID: "3"}, Until: time.Now().Add(time.Minute)})
	newModel(config.Default(), "").seekMessage("s", state, find)
	if find.pending == nil || find.pending.key != signal.Peek(turns)[1].Key {
		t.Errorf("a command found by a search is not gone to: %+v", find.pending)
	}
}

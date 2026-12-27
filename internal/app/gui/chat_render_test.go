package gui

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestStreamingMarkdownKeepsCodeColors(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.hl.close()
	posts := make(chan func(), 8)
	m.post = func(f func()) { posts <- f }
	host := pageHost{m: m, code: make(codeBlocks)}
	const src = "```go\npackage main\n```\n\n```go\nvar n = 1"
	text := ggui.State(src)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.View(text, func(s string) ggui.Widget { return mdview.Column(host, s) })
	}, ggui.Sz(480, 340))
	defer p.Close()
	p.Frame()
	wait := func() {
		t.Helper()
		select {
		case f := <-posts:
			f()
		case <-time.After(10 * time.Second):
			t.Fatal("missing syntax update")
		}
	}
	wait()
	wait()
	p.Frame()
	first, second := host.code[0], host.code[1]
	if first == nil || second == nil || first == second || len(first.painted.out) == 0 || len(second.painted.out) == 0 {
		t.Fatal("expected independent highlighted blocks")
	}
	signal.Set(text, src+"\nvar m = 2")
	p.Frame()
	if host.code[0] != first || host.code[1] != second || len(second.painted.out) == 0 || !strings.HasSuffix(second.painted.text, "var m = 2") {
		t.Fatal("lost syntax colors on the first frame of a streaming edit")
	}
	wait()
	p.Frame()
	if second.painted.from.src != second.painted.text {
		t.Fatal("updated highlights did not reach the rebuilt block")
	}
}

// streamedAnswer is a feed of one answer, the text of which say sets.
func streamedAnswer(t testing.TB) (p *ggui.Probe, say func(text string)) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	m.post = func(func()) {}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude"}})
	turns := ggui.State([]chatTurnItem(nil))
	say = func(text string) {
		signal.Set(turns, chatTurns([]*protocol.ChatMessage{{Role: "assistant", Text: text, Id: "a"}}, nil))
	}
	p = ggui.ProbeBuilder(func() ggui.Widget {
		_, feed := chatFeed(m, "s", m.chatState("s"), turns, widget.EmptyBox(), nil, nil)
		return feed
	}, ggui.Sz(800, 900))
	t.Cleanup(p.Close)
	return p, say
}

// An answer still being written leaves what is above its end alone: a fold
// the reader opened there stays open.
func TestAStreamedAnswerKeepsAFoldOpen(t *testing.T) {
	p, say := streamedAnswer(t)
	const src = "<details>\n<summary>More</summary>\n\nTucked away.\n\n</details>\n\nThen"
	say(src)
	p.Frame()
	fold, ok := p.Find("More")
	if !ok {
		t.Fatalf("no fold:\n%s", p.Semantics())
	}
	p.Click(fold.Center())
	p.Settle(time.Second)
	for i := range 5 {
		say(src + strings.Repeat(" and then", i+1))
		p.Frame()
		if page := p.Semantics().String(); !strings.Contains(page, "Tucked away.") || strings.Count(page, "and then") == 0 {
			t.Fatalf("the fold closed, or the answer did not go on:\n%s", page)
		}
	}
}

func BenchmarkStreamedAnswer(b *testing.B) {
	for _, size := range []int{2 << 10, 8 << 10, 32 << 10, 128 << 10} {
		b.Run(fmt.Sprint(size>>10, "KB"), func(b *testing.B) {
			var text strings.Builder
			for i := 0; text.Len() < size; i++ {
				fmt.Fprintf(&text, "## Part %d\n\nSome **bold** text with `code` and a [link](https://example.com/%d), long enough to wrap over a line or two of the page as prose does.\n\n- one\n- two with *emphasis*\n\n```go\nfunc f%d() int { return %d }\n```\n\n", i, i, i, i)
			}
			p, say := streamedAnswer(b)
			say(text.String())
			p.Frame()
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				say(text.String() + strings.Repeat("word ", i%20+1))
				p.Frame()
			}
		})
	}
}

func TestReadChipBounds(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	path := "/Users/test/" + strings.Repeat("긴경로/project/", 12) + "file.go"
	msg := &protocol.ChatMessage{Role: "tool", Tool: "Read", Text: `{"path":"` + path + `"}`}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		r := workRow{msgs: []*protocol.ChatMessage{msg}, agents: []*protocol.SubAgent{nil}}
		return readRow(m, "s", r, workTile(m, "s", r, workTileSize))
	}, ggui.Sz(320, 180))
	defer p.Close()
	p.Frame()
	btn, ok := p.Semantics().Find(ggui.RoleButton, path)
	if !ok || btn.Rect.Size.W <= 0 || btn.Rect.Origin.X+btn.Rect.Size.W > 320 {
		t.Fatalf("long path should remain accessible inside the row: %s", p.Semantics().String())
	}
	p.Click(btn.Rect.Origin.Add(ggui.Pt(btn.Rect.Size.W/2, btn.Rect.Size.H/2)))
	p.Settle(time.Second)
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Open file")); !ok {
		t.Fatal("truncated path did not open the read result")
	}
}

func TestRepeatedShellCallsFoldIndependently(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	shell := func(cmd string) *protocol.ChatMessage {
		return &protocol.ChatMessage{Id: cmd, Role: "tool", Tool: "shell", Kind: protocol.ToolShell, Text: `{"command":"` + cmd + `"}`, Detail: cmd, Result: "result-" + cmd}
	}
	calls := []*protocol.ChatMessage{shell("one"), shell("two"), shell("three")}
	tail := []*protocol.ChatMessage{{Id: "other", Role: "tool", Tool: "other", Kind: protocol.ToolShell, Detail: "different"}, shell("separate")}
	messages := ggui.State(slices.Concat(calls, tail))
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.View(messages, func(msgs []*protocol.ChatMessage) ggui.Widget {
			return workLog(m, "s", state, chatTurnItem{Messages: msgs})
		})
	}, ggui.Sz(720, 800))
	defer p.Close()
	p.Frame()
	click := func(label string) {
		t.Helper()
		rect, ok := p.Find(label)
		if !ok {
			t.Fatalf("missing %q in %s", label, p.Semantics().String())
		}
		p.Click(rect.Center())
		p.Settle(time.Second)
	}
	click("shell  two")
	if !strings.Contains(p.Semantics().String(), "result-two") {
		t.Fatalf("missing individual output: %s", p.Semantics().String())
	}
	collapse := Tf("Collapse %s", "shell · "+Tf("%d tool calls", 3))
	icon, ok := p.Find(collapse)
	if !ok {
		t.Fatalf("missing group toggle: %s", p.Semantics().String())
	}
	nextY := func() float64 {
		t.Helper()
		rect, ok := p.Find("shell  separate")
		if !ok {
			t.Fatal("missing following row")
		}
		return rect.Center().Y
	}
	checkPointer := func(at ggui.Point) {
		t.Helper()
		p.Move(at)
		if p.Cursor() != ggui.CursorShapePointer {
			t.Fatalf("expected hand cursor at %v, got %v", at, p.Cursor())
		}
	}
	top := nextY()
	checkPointer(icon.Center())
	p.Advance(switchDuration)
	if hovered, ok := p.Find(collapse); !ok || hovered != icon || nextY() != top {
		t.Fatal("hover moved the group button or subsequent calls")
	}
	p.Click(icon.Center())
	p.Frame()
	p.Advance(motionDuration / 2)
	mid := nextY()
	p.Settle(time.Second)
	bottom := nextY()
	if !(top > mid && mid > bottom) {
		t.Fatalf("collapse must move following row progressively: %v -> %v -> %v", top, mid, bottom)
	}
	if _, ok := p.Find("shell  one"); ok {
		t.Fatal("clicking the top icon did not fold the group")
	}
	signal.Set(messages, slices.Concat(calls, []*protocol.ChatMessage{shell("four")}, tail))
	p.Settle(time.Second)
	for _, cmd := range []string{"one", "two", "three", "four"} {
		if _, ok := p.Find("shell  " + cmd); ok {
			t.Fatalf("%s visible after collapse", cmd)
		}
	}
	if _, ok := p.Find("shell  separate"); !ok {
		t.Fatal("collapsed across a different tool")
	}
	summary, ok := p.Find(Tf("Expand %s", "shell · "+Tf("%d tool calls", 4)))
	if !ok {
		t.Fatal("collapsed count did not update")
	}
	checkPointer(summary.Center())
	checkPointer(icon.Center())
	p.Click(icon.Center())
	p.Frame()
	p.Advance(motionDuration / 2)
	mid = nextY()
	p.Settle(time.Second)
	if !(bottom < mid && mid < nextY()) {
		t.Fatalf("expand must move following row progressively: %v -> %v -> %v", bottom, mid, nextY())
	}
	if _, ok := p.Find("shell  four"); !ok || !strings.Contains(p.Semantics().String(), "result-two") || strings.Contains(p.Semantics().String(), "result-one") {
		t.Fatalf("individual folds lost: %s", p.Semantics().String())
	}
}

package gui

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// panelBoxProbe is the window with two sessions open and, in the right
// panel, a plugin's block with a text box.
func panelBoxProbe(t *testing.T) (m *model, p *ggui.Probe, s1, s2 *fakeLink) {
	t.Helper()
	prev := watchBlockFunc
	watchBlockFunc = func(ctx context.Context, block, scope, _ string, _ bool, fn func(*protocol.BlockUpdate)) error {
		fn(&protocol.BlockUpdate{Block: block, Scope: scope, State: protocol.PluginRunning, Tree: &protocol.UiNode{
			Id: "/root", Kind: "column", Children: []*protocol.UiNode{{Id: "/q", Kind: "input", Text: "Search"}},
		}})
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { watchBlockFunc = prev })
	m = newShortcutsTestModel(t)
	p = newShortcutsProbe(t, m)
	m.post = p.Post // the block comes on a goroutine of its own
	const block = "plugin:music/player"
	m.setPlugins([]*protocol.PluginInfo{{Id: "music", State: protocol.PluginRunning, Blocks: []*protocol.PluginBlock{{Name: block, Title: "Player"}}}})
	src := `{"version":1,"root":{"id":"window","row":[
		{"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
		{"id":"workspace","column":[{"id":"header","block":"mako.header"},{"panes":"main","grow":1}],"grow":1},
		{"id":"details","stack":["` + block + `","mako.files"],"size":320,"collapsible":true}]}}`
	m.setWindowLayout(layoutdoc.DefaultName, []byte(src))
	m.showWindowLayout(winSource{body: src})
	signal.Set(m.chrome.DetailsOpen, true)
	s1, s2 = attachFakeShellSession(t, m, "s1", ""), attachFakeShellSession(t, m, "s2", "")
	m.showTab("s2")
	m.showTab("s1")
	if !p.WaitFor(func() bool { _, ok := p.FindSemantics(ggui.RoleTextField, "Search"); return ok }, 3*time.Second) {
		t.Fatalf("the plugin's box is not drawn:\n%s", p.Semantics())
	}
	return m, p, s1, s2
}

func typeInBox(t *testing.T, p *ggui.Probe, text, want string) {
	t.Helper()
	p.Text(text)
	probeFrames(p, 3)
	if n, _ := p.FindSemantics(ggui.RoleTextField, "Search"); n.Value != want {
		t.Fatalf("the box holds %q after typing, want %q", n.Value, want)
	}
}

func focusBox(p *ggui.Probe) {
	n, _ := p.FindSemantics(ggui.RoleTextField, "Search")
	p.Click(ggui.Pt(n.Rect.Origin.X+n.Rect.Size.W/2, n.Rect.Origin.Y+n.Rect.Size.H/2))
	probeFrames(p, 3)
}

func probeFrames(p *ggui.Probe, n int) {
	for range n {
		p.Frame()
	}
}

// A terminal dialed again, as every one shown is once a poll of a busy
// daemon times out, leaves the keyboard with the box being typed in: what
// was typed for the box went to the agent.
func TestReattachedTerminalLeavesTheKeysToAPanel(t *testing.T) {
	m, p, s1, _ := panelBoxProbe(t)
	reattach := func() {
		m.sessions.unmarkAttached("s1")
		probeFrames(p, 3)
		m.sessions.markAttached("s1")
		probeFrames(p, 3)
	}
	focusBox(p)
	typeInBox(t, p, "ab", "ab")
	reattach()
	typeInBox(t, p, "cd", "abcd")
	if got := s1.typed(); got != "" {
		t.Fatalf("the terminal was sent %q", got)
	}

	// One that had the keys has them again.
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	probeFrames(p, 3)
	reattach()
	p.Text("ls")
	probeFrames(p, 3)
	if got := s1.typed(); got != "ls" {
		t.Fatalf("the terminal was sent %q, want what was typed", got)
	}
}

// A frame painted in part, as the dot of an agent at work asks for, has no
// key handlers to look through, and does not lose who has the keyboard.
func TestFramePaintedInPartKeepsWhoHasTheKeys(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	inPart := 0
	loop := ggui.NextNativeLoopID()
	dot := ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size {
		return c.Constrain(ggui.Sz(20, 20))
	}, func(dst *ggui.Canvas, r ggui.Rect) {
		if !dst.TakesInput() {
			inPart++
		}
		dst.NativeLoop(r, ggui.NativeLoopSpec{ID: loop, Color: color.White, Kind: ggui.NativeLoopPulse, Period: time.Second})
	})
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return trackWindowKeyFocus(m, "", widget.Column(widget.TextInput(ggui.State("")), dot))
	}, ggui.Sz(640, 480))
	t.Cleanup(p.Close)
	p.Step(0)
	p.Key("tab")
	p.Run(16*time.Millisecond, 5)
	had := shortcutStateFor(m, "").focusedHandler
	inPart = 0
	p.Run(100*time.Millisecond, 5)
	if had == nil || inPart == 0 {
		t.Fatalf("the box has the keyboard: %v; frames painted in part: %d", had != nil, inPart)
	}
	if got := shortcutStateFor(m, "").focusedHandler; got != had {
		t.Fatalf("after a frame painted in part %v has the keyboard, want the box", got)
	}
}

// The tab that takes a closed one's place does not take the keyboard from
// a panel.
func TestNextTabLeavesTheKeysToAPanel(t *testing.T) {
	m, p, _, s2 := panelBoxProbe(t)
	focusBox(p)
	m.closeTab("s1")
	probeFrames(p, 3)
	typeInBox(t, p, "ab", "ab")
	if got := s2.typed(); got != "" {
		t.Fatalf("the terminal was sent %q", got)
	}
}

// A session the user opens takes the keyboard, from a panel or from the
// palette it was picked in.
func TestOpenedSessionTakesTheKeys(t *testing.T) {
	for name, open := range map[string]func(*testing.T, *model, *ggui.Probe){
		"next tab":     func(_ *testing.T, m *model, _ *ggui.Probe) { m.stepPaneTab(1) },
		"next waiting": func(_ *testing.T, m *model, _ *ggui.Probe) { m.nextWaiting() },
		"palette": func(t *testing.T, m *model, p *ggui.Probe) {
			m.openPalette()
			probeFrames(p, 3)
			p.Text("waiting one")
			probeFrames(p, 3)
			p.Key("enter")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, p, _, s2 := panelBoxProbe(t)
			list := slices.Clone(m.sessions.peekList())
			for i, s := range list {
				if s.GetId() == "s2" {
					list[i] = proto.CloneOf(s)
					list[i].Status = protocol.AgentWaiting
				}
			}
			signal.Set(m.sessions.Sessions, list)
			signal.Set(m.sessions.Titles, map[string]string{"s2": "waiting one"})
			focusBox(p)
			open(t, m, p)
			probeFrames(p, 3)
			if got := m.layout.peekActiveTab(); got != "s2" {
				t.Fatalf("shows %q, want s2:\n%s", got, p.Semantics())
			}
			p.Text("ls")
			probeFrames(p, 3)
			if got := s2.typed(); got != "ls" {
				t.Fatalf("the session opened was sent %q, want what was typed", got)
			}
		})
	}
}

// A page in a panel, as a plugin's, holds the keyboard natively, and keeps
// it as a terminal comes up.
func TestReattachedTerminalLeavesTheKeysToAPage(t *testing.T) {
	m, p, _, _ := panelBoxProbe(t)
	wt := m.ensureBlockBrowserTab("plugin:music/web", "plugin:music/web", "", "http://localhost:4173")
	if wt == nil {
		t.Fatal("no page")
	}
	t.Cleanup(m.web.closeAll)
	probeFrames(p, 3)
	ref := paneRef{Key: m.ws.layoutKey, GroupID: m.layout.peekFocusGroup()}
	m.layout.panesWithKeys = nil
	shortcutStateFor(m, "").focusedHandler = nil
	if !m.mayTakeKeys("", ref, "s1") {
		t.Fatal("a terminal may not take the keyboard nothing has")
	}
	signal.Set(wt.Ctrl.Focused().(*ggui.StateValue[bool]), true)
	if m.mayTakeKeys("", ref, "s1") {
		t.Fatal("a terminal may take the keyboard from a page being typed in")
	}
}

// An open file an agent writes anew, gone for a moment, comes back without
// taking the keyboard.
func TestRewrittenFileLeavesTheKeysToAPanel(t *testing.T) {
	m, p, _, _ := panelBoxProbe(t)
	path := filepath.Join(t.TempDir(), "a.go")
	if err := os.WriteFile(path, []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := seedDocTab(m, path, "package a\n", false)
	m.showTab(id)
	probeFrames(p, 3)
	focusBox(p)
	m.updateDoc(id, func(d *docInfo) { d.Err = "no such file" })
	probeFrames(p, 3)
	m.updateDoc(id, func(d *docInfo) { d.Err = "" })
	probeFrames(p, 3)
	typeInBox(t, p, "ab", "ab")
	if got := signal.Peek(m.layout.docModel(id).text); got != "package a\n" {
		t.Fatalf("the file was typed in: %q", got)
	}
}

// A frame's scrolls reach a widget as one, in the phase of the last: with
// the window slow, all of a swipe can come with its lift.
func TestSwipeInOneSlowFrameMoves(t *testing.T) {
	at := 0
	t.Setenv("MAKO_HOME", t.TempDir())
	s := newSpaceSwipe(newModel(config.Default(), ""))
	s.can = func(by int) bool { return at+by >= 0 && at+by <= 2 }
	s.move = func(by int) { at += by }
	p := ggui.NewWindowProbe(func() ggui.Widget {
		list := widget.EmptyBox()
		return s.area(s.slide(list, list, list))
	}, ggui.Sz(200, 300))
	t.Cleanup(p.Close)
	s.post = p.Window().Post
	p.Step(16 * time.Millisecond)
	swipe := func(dx, dy float64, steps ...ggui.ScrollPhase) {
		for _, phase := range steps {
			d := ggui.Pt(dx, dy)
			if phase == ggui.ScrollPhaseEnded {
				d = ggui.Point{}
			}
			p.TrackpadGesture(ggui.Pt(100, 100), d, phase)
		}
		p.Run(16*time.Millisecond, 2)
	}
	swipe(-30, 0, ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded)
	if at != 1 {
		t.Fatalf("at %d after a swipe in one frame, want 1", at)
	}
	p.Run(16*time.Millisecond, 60) // the list comes to rest
	// Begun in a frame of its own, the rest comes with the lift.
	swipe(-10, 0, ggui.ScrollPhaseBegan)
	swipe(-30, 0, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded)
	if at != 2 {
		t.Fatalf("at %d after a swipe that ended in one frame, want 2", at)
	}
	p.Run(16*time.Millisecond, 60)
	// Down the list, or too short, it stays.
	swipe(0, 40, ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded)
	swipe(5, 0, ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded)
	if at != 2 {
		t.Fatalf("at %d, moved by a scroll down or a short swipe", at)
	}
	// Down the list and drifting across, as a flick does, it scrolls the
	// list; across and drifting down, it moves.
	s.last = time.Time{} // after a pause
	swipe(40, 120, ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded)
	if at != 2 {
		t.Fatalf("at %d, moved by a slanted scroll down", at)
	}
	swipe(40, 10, ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded)
	if at != 1 {
		t.Fatalf("at %d after a slanted swipe across, want 1", at)
	}
}

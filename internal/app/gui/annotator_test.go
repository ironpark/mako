package gui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// markable writes a w×h screenshot named name, all of one grey.
func markable(t *testing.T, name string, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0x99
		if i%4 == 3 {
			img.Pix[i] = 0xFF
		}
	}
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// dotMarks stands in for annotate.Render, which needs a GPU: a red pixel at
// each item's first point.
func dotMarks(items []annotate.Item, _ ggui.Size) []annotate.Layer {
	var out []annotate.Layer
	for _, it := range items {
		dot := image.NewRGBA(image.Rect(0, 0, 1, 1))
		dot.Set(0, 0, color.RGBA{0xFF, 0, 0, 0xFF})
		out = append(out, annotate.Layer{At: image.Pt(int(it.Points[0].X), int(it.Points[0].Y)), Pixels: dot})
	}
	return out
}

// markEditor drives the editor of an image, by places on the image.
type markEditor struct {
	t *testing.T
	m *model
	p *ggui.Probe
}

// openMarks opens the image shown as name to be drawn on.
func openMarks(t *testing.T, m *model, p *ggui.Probe, name string) markEditor {
	t.Helper()
	var pic ggui.SemNode
	probeUntil(t, p, "the thumbnail of "+name, func() (ok bool) {
		pic, ok = p.Semantics().Find(ggui.RoleImage, name)
		return ok
	})
	p.Click(pic.Rect.Center())
	return openedMarks(t, m, p)
}

// openedMarks waits for the image being opened to take marks.
func openedMarks(t *testing.T, m *model, p *ggui.Probe) markEditor {
	t.Helper()
	probeUntil(t, p, "the image to draw on", func() bool {
		v := signal.Peek(m.files.Viewer)
		return v != nil && v.annotator != nil && v.annotator.ready
	})
	p.Frame()
	return markEditor{t, m, p}
}

func (e markEditor) canvas() *imageCanvas { return signal.Peek(e.m.files.Viewer) }

func (e markEditor) at(x, y float64) ggui.Point { return e.canvas().view.To(ggui.Pt(x, y)) }

func (e markEditor) click(x, y float64) { e.p.Click(e.at(x, y)); e.p.Frame() }

func (e markEditor) drag(points ...float64) {
	e.p.Press(e.at(points[0], points[1]))
	e.p.Frame()
	for i := 2; i < len(points); i += 2 {
		e.p.Move(e.at(points[i], points[i+1]))
		e.p.Frame()
	}
	e.p.Release(e.at(points[len(points)-2], points[len(points)-1]))
	e.p.Frame()
}

func (e markEditor) comment(text string) {
	e.p.Frame()
	e.p.Text(text)
	e.p.Key("enter")
	e.p.Frame()
}

func (e markEditor) want(what string, kinds ...annotate.Kind) []annotate.Item {
	e.t.Helper()
	items := signal.Peek(e.canvas().annotator.image.history).Items()
	var got []annotate.Kind
	for _, it := range items {
		got = append(got, it.Kind)
	}
	if !slices.Equal(got, kinds) {
		e.t.Fatalf("%s: drawn %v, want %v", what, got, kinds)
	}
	return items
}

// attachedEditor is a chat's draft with a 1000×800 screenshot attached,
// opened to be drawn on, in a window of 1280×900.
func attachedEditor(t *testing.T) (markEditor, *chatState) {
	t.Helper()
	m, _, _ := linkedTestModel(t)
	path := markable(t, "shot.png", 1000, 800)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	state := m.chatState("s")
	signal.Set(state.attached, []string{path})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(attachmentStrip(m, m.attachments("s", state)), imageViewer(m))
	}, ggui.Sz(1280, 900))
	t.Cleanup(p.Close)
	p.SetReducedMotion(true)
	m.post = p.Post
	p.Frame()
	return openMarks(t, m, p, "shot.png"), state
}

// An image attached opens ready to be commented, each tool is a key away,
// and every key and press does what its tool says.
func TestMarkingAnImage(t *testing.T) {
	e, _ := attachedEditor(t)
	p, a := e.p, e.canvas().annotator

	e.click(400, 300)
	e.comment("too close cr") // the tools' keys are letters while typing
	e.drag(600, 500, 700, 550, 800, 700)
	e.comment("align this")
	items := e.want("two comments, with the tool it opened with", annotate.Comment, annotate.Comment)
	if items[0].Text != "too close cr" || items[0].Region() || !items[1].Region() {
		t.Fatalf("a click and a drag made %+v", items)
	}
	for i, want := range []string{"(400, 300)", "area (600, 500) 200×200"} {
		if got := placeOf(items[i], e.canvas().view.Size); got != want {
			t.Errorf("comment %d is at %s, want %s", i+1, got, want)
		}
	}
	e.click(100, 100)
	e.comment("")
	e.want("a comment left empty", annotate.Comment, annotate.Comment)

	for key, tool := range map[string]annotateTool{
		"c": toolComment, "v": toolSelect, "p": toolPen, "h": toolHighlight, "a": toolArrow,
		"r": toolRect, "o": toolEllipse, "t": toolText, "e": toolErase,
	} {
		p.Key(key)
		if got := signal.Peek(a.tool); got != tool {
			t.Fatalf("%s picks tool %d, want %d", key, got, tool)
		}
	}
	p.Key("a")
	e.click(200, 200) // draws nothing
	e.drag(100, 100, 200, 150)
	p.Key("p")
	e.drag(50, 700, 80, 720, 120, 690)
	p.Key("t")
	e.click(300, 600)
	e.comment("here")
	e.want("an arrow, a stroke and a text", annotate.Comment, annotate.Comment, annotate.Arrow, annotate.Pen, annotate.Text)

	p.Key("e")
	e.drag(150, 60, 150, 200) // across the arrow
	e.want("the arrow erased", annotate.Comment, annotate.Comment, annotate.Pen, annotate.Text)
	p.Key("v")
	e.drag(80, 720, 180, 620)
	moved := e.want("the stroke moved", annotate.Comment, annotate.Comment, annotate.Pen, annotate.Text)[2]
	if d := moved.Points[0].Sub(ggui.Pt(50, 700)); !near(d.X, 100) || !near(d.Y, -100) {
		t.Fatalf("the stroke moved by %v", d)
	}
	p.Key("backspace")
	e.want("the stroke deleted", annotate.Comment, annotate.Comment, annotate.Text)
	for range 3 {
		p.Key("cmd+z")
	}
	e.want("three steps undone", annotate.Comment, annotate.Comment, annotate.Arrow, annotate.Pen, annotate.Text)
	p.Key("cmd+shift+z")
	e.want("one redone", annotate.Comment, annotate.Comment, annotate.Pen, annotate.Text)
}

func near(a, b float64) bool { return a-b < 1.5 && b-a < 1.5 }

// Comments are listed beside the image, which has all the room while there
// are none.
func TestCommentsTakeNoRoomUntilThereAreSome(t *testing.T) {
	e, _ := attachedEditor(t)
	width := func() float64 { e.p.Frame(); return e.canvas().rect.Size.W }
	dialog, ok := e.p.Semantics().Find(ggui.RoleDialog, T("Image"))
	if !ok {
		t.Fatalf("no dialog:\n%s", e.p.Semantics())
	}
	all := width()
	if left := dialog.Rect.Size.W - all; left > 14 {
		t.Fatalf("%.0f of the dialog's %.0f is beside the image with no comments", left, dialog.Rect.Size.W)
	}
	e.p.Key("r")
	e.drag(100, 100, 300, 300)
	if got := width(); got != all {
		t.Fatalf("a rectangle leaves the image %.0f wide, of %.0f", got, all)
	}
	e.p.Key("c")
	e.click(400, 400)
	e.comment("here")
	if got := width(); got != all-commentsWidth {
		t.Fatalf("a comment leaves the image %.0f wide, want %.0f", got, all-commentsWidth)
	}
	e.p.Key("cmd+z")
	if got := width(); got != all {
		t.Fatalf("with the comment undone the image is %.0f wide, of %.0f", got, all)
	}
}

// What is drawn, and its undoing, stays with the image for as long as it is
// attached: across closing it, and across taking it off and putting it back.
func TestMarksStayWithTheAttachedImage(t *testing.T) {
	e, state := attachedEditor(t)
	path := signal.Peek(state.attached)[0]
	e.click(400, 300)
	e.p.Frame()
	e.p.Text("kept as it closes")
	e.p.Tap(T("Done"))
	e.p.Frame()
	if e.canvas() != nil {
		t.Fatal("still open")
	}
	e = openMarks(t, e.m, e.p, "shot.png")
	e.want("reopened", annotate.Comment)
	e.p.Key("cmd+z")
	e.want("undone after it was reopened")
	e.p.Key("cmd+shift+z")
	e.p.Tap(T("Done"))
	e.p.Frame()

	files := e.m.attachments("s", state)
	files.detach(e.m, path)
	if state.marks.has(path) || len(signal.Peek(state.attached)) != 0 {
		t.Fatal("taken off, and still there")
	}
	e.p.Frame()
	signal.Set(state.attached, []string{path})
	if state.marks.has(path) {
		t.Fatal("attached afresh with what was drawn on it before")
	}
}

// The shortcut that closes a tab closes the image open over it first, keeping
// a comment half typed, and leaves the tab for the next press.
func TestCloseTabShortcutClosesTheImageFirst(t *testing.T) {
	for _, chord := range []string{"cmd+w", "cmd+shift+y"} {
		t.Run(chord, func(t *testing.T) {
			m, _, _ := linkedTestModel(t)
			signal.Update(m.Prefs, func(pr prefs) prefs {
				pr.Shortcuts = map[string]string{"close_tab": chord}
				return pr
			})
			p := newShortcutsProbe(t, m)
			m.post = p.Post
			m.openNew("", "")
			tab := m.layout.peekActiveTab()
			p.Frame()
			path := markable(t, "shot.png", 1000, 800)
			state := m.chatState("s")
			m.attachments("s", state).annotate(m, "", path, mdview.Image{})
			e := openedMarks(t, m, p)
			e.click(400, 300)
			p.Frame()
			p.Text("half typed")
			p.Key(chord)
			p.Frame()
			if e.canvas() != nil {
				t.Fatal("the image is still open")
			}
			if got := m.layout.peekActiveTab(); tab == "" || got != tab {
				t.Fatalf("the tab behind the image is %q, was %q", got, tab)
			}
			if !state.marks.has(path) {
				t.Fatal("the comment being typed is lost")
			}
			p.Key(chord)
			p.Frame()
			if got := m.layout.peekActiveTab(); got == tab {
				t.Fatal("with no image open, the shortcut leaves the tab")
			}
		})
	}
}

// An image in the conversation, sent already, only opens to be looked at.
func TestAnImageSentIsNotDrawnOn(t *testing.T) {
	m, _, _ := linkedTestModel(t)
	path := markable(t, "sent.png", 1000, 800)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(chatImages(m, "", []string{path}, nil), imageViewer(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	m.post = p.Post
	var pic ggui.SemNode
	probeUntil(t, p, "the image", func() (ok bool) { pic, ok = p.Semantics().Find(ggui.RoleImage, "sent.png"); return })
	p.Click(pic.Rect.Center())
	p.Frame()
	if v := signal.Peek(m.files.Viewer); v == nil || v.annotator != nil {
		t.Fatalf("opened %+v, want it with no tools", v)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Eraser")); ok {
		t.Fatal("an eraser over an image sent")
	}
}

// A new session's first prompt names the copy with the marks painted in
// where the image was attached, then the image and where each comment
// points: as its node has them, wherever that is.
func TestANewSessionStartsWithTheMarkedImage(t *testing.T) {
	for _, node := range []string{"local", "studio"} {
		t.Run(node, func(t *testing.T) {
			m, opened := launchTestModel(t)
			isolateTemp(t)
			addStudio(m)
			m.renderMarks = dotMarks
			shot := markable(t, "my shot.png", 1000, 800)
			before, err := os.ReadFile(shot)
			if err != nil {
				t.Fatal(err)
			}
			l := m.openNew(node, t.TempDir())
			id := m.layout.peekActiveTab()
			extra := markable(t, "plain.png", 40, 40)
			l.attach([]string{shot, extra})
			p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Stack(launchView(m, id), imageViewer(m)).Expand() }, ggui.Sz(1280, 900))
			defer p.Close()
			p.SetReducedMotion(true)
			m.post = p.Post
			p.Frame()

			e := openMarks(t, m, p, "my shot.png")
			e.click(400, 300)
			e.comment("too\nclose")
			e.drag(600, 500, 800, 700)
			e.comment("align")
			p.Tap(T("Done"))
			p.Frame()
			m.submitLaunch(id)
			m.submitLaunch(id) // as a second Enter does
			req := nextOpen(t, p, opened)

			lines := strings.Split(req.GetPrompt(), "\n")
			if len(lines) != 5 || lines[1] != "" {
				t.Fatalf("prompt %q", req.GetPrompt())
			}
			var copied, other string
			if node == "local" {
				copied = strings.Trim(strings.TrimSuffix(lines[0], " "+shellQuote(extra)), "'")
				other = shot
				got := decodePNG(t, copied)
				for _, dot := range []image.Point{{400, 300}, {600, 500}} {
					if r, g, _, _ := got.At(dot.X, dot.Y).RGBA(); r>>8 != 0xFF || g != 0 {
						t.Errorf("no mark at %v in the copy", dot)
					}
				}
				if r, _, _, _ := got.At(10, 10).RGBA(); got.Bounds().Size() != image.Pt(1000, 800) || r>>8 != 0x99 {
					t.Errorf("the copy is %v, with %x where nothing is drawn", got.Bounds(), r>>8)
				}
			} else {
				want := "'/staged/studio/my shot.annotated.png' /staged/studio/plain.png"
				if lines[0] != want {
					t.Fatalf("files %q, want %q", lines[0], want)
				}
				copied, other = "/staged/studio/my shot.annotated.png", "/staged/studio/my shot.png"
			}
			want := []string{
				fmt.Sprintf("“my shot.annotated.png” is “%s” with my marks on it (1000×800 px, positions from the top left).", other),
				"[1] (400, 300): too close",
				"[2] area (600, 500) 200×200: align",
			}
			if filepath.Base(copied) != "my shot.annotated.png" || !slices.Equal(lines[2:], want) {
				t.Fatalf("copy %q, notes %q, want %q", copied, lines[2:], want)
			}
			if after, err := os.ReadFile(shot); err != nil || !slices.Equal(after, before) {
				t.Fatalf("the image itself was changed (%v)", err)
			}
			if shown := imageRefs(strings.Join(lines[2:], "\n"), "/tmp"); len(shown) != 0 {
				t.Fatalf("the notes show %q in Chat over again", shown)
			}
		})
	}
}

func decodePNG(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// sendingEditor is an attachedEditor, on a session whose messages go to its
// host, with one comment on the image, closed again. Its host answers a
// message with what refuse gives.
func sendingEditor(t *testing.T, refuse func() error) (e markEditor, state *chatState, sent chan string) {
	t.Helper()
	e, state = attachedEditor(t)
	isolateTemp(t)
	m := e.m
	m.renderMarks = dotMarks
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n", Revision: protocol.Revision}})
	// A project the image is not in, wherever the temporary folder is: the
	// path of a file in the project is sent relative to it.
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "n", Agent: "claude", Project: t.TempDir()}})
	sent = make(chan string, 4)
	m.hostDial = func(context.Context) (hostActor, error) {
		return hostActorFunc(func(_ context.Context, a *protocol.SessionAction) (*protocol.SessionActionResult, error) {
			if prompt := a.GetSendPrompt(); prompt != nil {
				if err := refuse(); err != nil {
					return nil, err
				}
				sent <- prompt.GetText()
			}
			return &protocol.SessionActionResult{Seq: 1}, nil
		}), nil
	}
	e.click(400, 300)
	e.comment("here")
	e.p.Tap(T("Done"))
	e.p.Frame()
	return e, state, sent
}

func nextSent(t *testing.T, p *ggui.Probe, sent chan string) string {
	t.Helper()
	probeUntil(t, p, "a message", func() bool { return len(sent) > 0 })
	return <-sent
}

// What a message is sent with goes once: what is written, attached or drawn
// while its images are made ready is the next one's.
func TestAMarkedImageGoesWithOneMessage(t *testing.T) {
	e, state, sent := sendingEditor(t, func() error { return nil })
	m, p := e.m, e.p
	path := signal.Peek(state.attached)[0]
	m.setComposerDraft("s", "first")
	m.sendComposer("s")
	m.sendComposer("s") // as a second Enter does
	if !state.sendingMarks || len(signal.Peek(state.attached)) != 0 {
		t.Fatalf("attached %q while its message is being sent", signal.Peek(state.attached))
	}
	m.setComposerDraft("s", "second")
	m.attachTo("s", []string{path})
	if got := nextSent(t, p, sent); !strings.HasPrefix(got, "first ") || !strings.Contains(got, "shot.annotated.png") || !strings.Contains(got, "[1] (400, 300): here") {
		t.Fatalf("sent %q", got)
	}
	probeUntil(t, p, "the first to be done", func() bool { return !state.sendingMarks })
	if got := m.composerDraft("s"); got != "second" {
		t.Fatalf("draft %q, want what was written meanwhile", got)
	}
	m.sendComposer("s")
	if got := nextSent(t, p, sent); got != "second "+path {
		t.Fatalf("then sent %q, want the image as it is", got)
	}
	if len(sent) != 0 || len(signal.Peek(state.attached)) != 0 || m.composerDraft("s") != "" {
		t.Fatalf("left %q and %q, with %d messages more", m.composerDraft("s"), signal.Peek(state.attached), len(sent))
	}
}

// A message that does not go gives back what it was made of, to be edited
// on and sent again: the words, the image, and every step of its marks.
func TestAMessageNotSentGivesItsMarksBack(t *testing.T) {
	for _, why := range []string{"refused", "unreadable", "saved again"} {
		t.Run(why, func(t *testing.T) {
			refuse := why == "refused"
			e, state, sent := sendingEditor(t, func() error {
				if refuse {
					return &protocol.CodedError{Code: protocol.CodeNotTaken, Message: "busy"}
				}
				return nil
			})
			m, p := e.m, e.p
			path := signal.Peek(state.attached)[0]
			was, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch why {
			case "unreadable":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "saved again":
				other := decodePNG(t, path).(*image.RGBA) // another image, of the same size
				other.Set(10, 10, color.White)
				writeTestPNG(t, path, other)
			}
			m.setComposerDraft("s", "look")
			m.sendComposer("s")
			probeUntil(t, p, "the refusal", func() bool {
				return !state.sendingMarks && state.host.sendNote != "" && len(signal.Peek(state.attached)) > 0
			})
			if len(sent) != 0 || m.composerDraft("s") != "look" || !slices.Equal(signal.Peek(state.attached), []string{path}) {
				t.Fatalf("%d sent; draft %q with %q", len(sent), m.composerDraft("s"), signal.Peek(state.attached))
			}
			refuse = false
			if why == "unreadable" {
				if err := os.WriteFile(path, was, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p.Frame()
			if why == "unreadable" { // its name shows, which opens it as well
				m.attachments("s", state).annotate(m, "n", path, mdview.Image{Err: "gone"})
				e = openedMarks(t, m, p)
			} else {
				e = openMarks(t, m, p, "shot.png") // as it is now
			}
			e.want("given back", annotate.Comment)
			p.Key("cmd+z")
			e.want("its undoing, too")
			p.Key("cmd+shift+z")
			p.Tap(T("Done"))
			p.Frame()
			m.sendComposer("s")
			if got := nextSent(t, p, sent); !strings.HasPrefix(got, "look ") || !strings.Contains(got, "[1] (400, 300): here") {
				t.Fatalf("sent again as %q", got)
			}
		})
	}
}

func writeTestPNG(t *testing.T, path string, img image.Image) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// An OMP session is sent the marked copy itself, with the notes, and what
// is attached and drawn while it answers stays; refused, all comes back.
func TestOMPTakesTheMarkedCopy(t *testing.T) {
	type request struct {
		input  string
		answer chan bool // whether it is taken
	}
	asked := make(chan request, 2)
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeOMPAction {
			return false
		}
		a, _ := protocol.Body[*protocol.OMPAction](env)
		r := request{string(a.GetInput()), make(chan bool)}
		asked <- r
		if <-r.answer {
			_ = s.Send(protocol.TypeOMPActionResult, env.GetId(), &protocol.OMPActionResult{Data: []byte("{}")})
		} else {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "no"})
		}
		return true
	})
	isolateTemp(t)
	m.renderMarks = dotMarks
	path := markable(t, "shot.png", 1000, 800)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "omp", Caps: protocol.CapOMPRPC, State: protocol.StateRunning}})
	state := m.chatState("s")
	signal.Set(state.attached, []string{path})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(attachmentStrip(m, m.attachments("s", state)), imageViewer(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.SetReducedMotion(true)
	m.post = p.Post
	e := openMarks(t, m, p, "shot.png")
	e.click(400, 300)
	e.comment("first")
	p.Tap(T("Done"))
	for _, taken := range []bool{false, true} {
		p.Frame()
		m.setComposerDraft("s", "look")
		m.sendComposer("s")
		var r request
		probeUntil(t, p, "the request", func() bool {
			select {
			case r = <-asked:
				return true
			default:
				return false
			}
		})
		if !strings.Contains(r.input, "[1] (400, 300): first") || strings.Contains(r.input, "second") {
			t.Fatalf("asked %.300q", r.input)
		}
		if taken {
			m.attachTo("s", []string{path})
			p.Frame()
			e = openMarks(t, m, p, "shot.png")
			e.want("attached afresh")
			e.click(130, 200)
			e.comment("second")
			p.Tap(T("Done"))
			p.Frame()
		}
		r.answer <- taken
		probeUntil(t, p, "the answer", func() bool { return !signal.Peek(state.ompSteering) })
		items := state.marks.of(path).items()
		want := pick(taken, "second", "first")
		if len(items) != 1 || items[0].Text != want || !slices.Equal(signal.Peek(state.attached), []string{path}) {
			t.Fatalf("taken %v: attached %q with %+v, want the comment %q", taken, signal.Peek(state.attached), items, want)
		}
		if got := m.composerDraft("s"); got != pick(taken, "", "look") {
			t.Fatalf("taken %v: draft %q", taken, got)
		}
	}
}

// The keys the image has are only the image's while it is open: the window
// has its own on some, and ggui would run both.
func TestAnOpenImageKeepsItsKeys(t *testing.T) {
	e, _ := attachedEditor(t)
	m, p := e.m, e.p
	shortcuts(p, m)
	m.noteClosing(&protocol.SessionInfo{Id: "closed"})
	p.Frame()
	scale := signal.Peek(m.Prefs).UIScale
	e.click(400, 300)
	e.comment("first")
	pressUndoClose(p)
	e.want("undone")
	e.click(400, 300) // a field with nothing to undo in it
	pressUndoClose(p)
	p.Key("escape")
	p.Key("cmd+=")
	p.Frame()
	if len(m.sessions.closed) != 1 {
		t.Fatal("undoing on the image brought a closed session back")
	}
	if got := signal.Peek(m.Prefs).UIScale; got != scale || signal.Peek(e.canvas().zoom) <= 1 {
		t.Fatalf("zooming the image to %v took the window from %v to %v", signal.Peek(e.canvas().zoom), scale, got)
	}
	p.Tap(T("Done"))
	p.Frame()
	p.Key("cmd+=")
	p.Frame()
	if signal.Peek(m.Prefs).UIScale == scale || !m.takesUndoClose() {
		t.Fatal("the window's shortcuts did not come back as the image closed")
	}
}

// composingIME is an input method with a syllable not ended yet, as Hangul
// always has at the end of a word.
type composingIME struct {
	h       ggui.IMEHandler
	pending string
}

func (c *composingIME) Update(image.Rectangle) (bool, error) { return false, nil }
func (c *composingIME) Confirm() {
	if s := c.pending; s != "" {
		c.pending = ""
		c.h.Composition("", 0)
		c.h.Commit(s)
	}
}
func (c *composingIME) Cancel()               { c.pending = ""; c.h.Composition("", 0) }
func (c *composingIME) Rebase(string, string) {}
func (c *composingIME) Typed(s string)        { c.h.Commit(s) }

// The last syllable, still being composed, is kept however typing ends.
func TestASyllableBeingComposedIsKept(t *testing.T) {
	for how, end := range map[string]func(markEditor){
		"press on the image": func(e markEditor) { e.click(100, 700) },
		"press outside":      func(e markEditor) { e.p.Click(ggui.Pt(5, 5)) },
		"done":               func(e markEditor) { e.p.Tap(T("Done")) },
		"a tool":             func(e markEditor) { e.p.Tap(T("Pen")) },
		"zoom":               func(e markEditor) { e.p.ScrollWith(e.at(200, 200), ggui.Pt(0, 1), ggui.Mods{}) },
	} {
		t.Run(how, func(t *testing.T) {
			var ime *composingIME
			t.Cleanup(ggui.SetIME(func(h ggui.IMEHandler) ggui.IME { ime = &composingIME{h: h}; return ime }))
			e, _ := attachedEditor(t)
			img := e.canvas().annotator.image
			if how == "zoom" {
				e.p.Key("t")
			}
			e.click(400, 300)
			e.p.Frame()
			e.p.Text("안")
			e.p.Frame()
			ime.pending = "녕"
			ime.h.Composition("녕", len("녕"))
			e.p.Frame()
			end(e)
			e.p.Frame()
			if items := img.items(); len(items) != 1 || items[0].Text != "안녕" {
				t.Fatalf("kept %+v", items)
			}
		})
	}
}

// The pointer is only seen once a frame, and let go of somewhere else.
func TestQuickAndSmallDrags(t *testing.T) {
	e, _ := attachedEditor(t)
	quick := func(from, to ggui.Point, by ...ggui.Point) {
		e.p.Press(e.at(from.X, from.Y))
		e.p.Frame()
		for _, q := range by {
			e.p.Move(e.at(q.X, q.Y))
			e.p.Frame()
		}
		e.p.Release(e.at(to.X, to.Y))
		e.p.Frame()
	}
	quick(ggui.Pt(400, 300), ggui.Pt(600, 500))
	e.comment("an area")
	if it := e.want("a quick drag", annotate.Comment)[0]; placeOf(it, e.canvas().view.Size) != "area (400, 300) 200×200" {
		t.Fatalf("a quick drag made a comment at %s", placeOf(it, e.canvas().view.Size))
	}
	e.p.Key("p")
	quick(ggui.Pt(100, 100), ggui.Pt(300, 200), ggui.Pt(110, 110))
	quick(ggui.Pt(700, 100), ggui.Pt(703, 102), ggui.Pt(701, 101))
	for i, it := range e.want("two strokes", annotate.Comment, annotate.Pen, annotate.Pen)[1:] {
		if end, want := it.Points[len(it.Points)-1], []ggui.Point{{X: 300, Y: 200}, {X: 703, Y: 102}}[i]; !near(end.X, want.X) || !near(end.Y, want.Y) {
			t.Errorf("stroke %d ends at %v, want %v", i+1, end, want)
		}
	}
	e.p.TouchDown(e.at(100, 600))
	for i := range 8 {
		e.p.TouchMove(e.at(100+float64(i)*40, 600+float64(i)*10))
		e.p.Frame()
	}
	e.p.TouchUp(e.at(380, 670))
	e.p.Frame()
	if it := e.want("a finger's", annotate.Comment, annotate.Pen, annotate.Pen, annotate.Pen)[3]; len(it.Points) < 6 {
		t.Errorf("a finger drew %v", it.Points)
	}
}

// Nothing is put, moved or told of off the image.
func TestMarksStayOnTheImage(t *testing.T) {
	e, _ := attachedEditor(t)
	r := e.canvas().rect
	e.p.Click(ggui.Pt(r.Origin.X+4, r.Center().Y)) // beside it
	e.p.Frame()
	if signal.Peek(e.canvas().annotator.typing) != nil {
		t.Fatal("a press beside the image comments on it")
	}
	e.click(400, 300)
	e.comment("a pin")
	e.drag(300, 300, 600, 500)
	e.comment("an area")
	e.p.Key("v")
	e.drag(400, 275, 400, 790)
	e.drag(600, 400, 500, 400, 10, 400)
	e.p.Key("t")
	e.click(500, 2)
	e.comment("at the top")
	size := e.canvas().view.Size
	items := e.want("moved", annotate.Comment, annotate.Comment, annotate.Text)
	if got := placeOf(items[0], size); got != "(400, 799)" {
		t.Errorf("a pin moved to the bottom is told of at %s, want the last pixel", got)
	}
	for _, it := range items {
		b := it.Box(size)
		if b.Origin.X < 0 || b.Origin.Y < 0 || b.Origin.X+b.Size.W > size.W || b.Origin.Y+b.Size.H > size.H {
			t.Errorf("%q is at %v, off the image", it.Text, b)
		}
	}
}

// Clearing takes away what was being typed as well, to be brought back with
// the rest; and a tool clicked leaves the keys with the image.
func TestTheBarsButtons(t *testing.T) {
	e, _ := attachedEditor(t)
	e.click(400, 300)
	e.comment("first")
	e.click(200, 600)
	e.p.Frame()
	e.p.Text("second")
	e.p.Tap(T("Clear all marks"))
	e.p.Frame()
	e.want("cleared")
	e.p.Key("cmd+z")
	e.want("cleared, and undone", annotate.Comment, annotate.Comment)

	for range 3 {
		e.p.Key("cmd+=")
	}
	e.p.Frame()
	e.p.Tap(T("Pen"))
	e.p.Frame()
	before := e.canvas().view.Origin
	e.p.Type(ggui.Mods{}, ggui.KeySpace)
	c := e.canvas().rect.Center()
	e.p.Press(c)
	e.p.Move(c.Add(ggui.Pt(-60, -30)))
	e.p.Frame()
	e.p.Release(c.Add(ggui.Pt(-60, -30)))
	e.p.KeyRelease(ggui.Mods{}, ggui.KeySpace)
	e.p.Frame()
	e.want("Space held", annotate.Comment, annotate.Comment)
	if d := e.canvas().view.Origin.Sub(before); !near(d.X, -60) || !near(d.Y, -30) {
		t.Fatalf("dragging with Space moved the image by %v", d)
	}
}

// An image saved again at the same path is drawn on as it is now, however
// it was when its thumbnail was read, and marks stay where they pointed.
func TestAnImageSavedAgainIsReadAgain(t *testing.T) {
	e, state := attachedEditor(t)
	path := signal.Peek(state.attached)[0]
	e.click(500, 400)
	e.comment("the middle")
	e.p.Tap(T("Done"))
	e.p.Frame()
	writeTestPNG(t, path, image.NewRGBA(image.Rect(0, 0, 1400, 600)))
	e = openMarks(t, e.m, e.p, "shot.png")
	if got := e.canvas().view.Size; got != ggui.Sz(1400, 600) {
		t.Fatalf("shown as %v", got)
	}
	if got := placeOf(e.want("read again", annotate.Comment)[0], e.canvas().view.Size); got != "(700, 300)" {
		t.Fatalf("the comment is at %s, want the middle still", got)
	}
}

// Clearing out what was pasted long ago leaves what a draft still goes
// with, and what the window did not write.
func TestOldPastesAttachedAreKept(t *testing.T) {
	isolateTemp(t)
	m := newModel(config.Default(), "")
	old := time.Now().Add(-2 * clipboardFor)
	dir := clipboardDir()
	write := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{path, filepath.Dir(path)} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	chat, launch, copied := write("clipboard-1.png"), write("clipboard-2.png"), write("marked-1/a.annotated.png")
	kept := []string{chat, launch, copied, write("other/notes.txt"), write("mine.png")}
	gone := []string{write("clipboard-3.png"), write("marked-2/b.annotated.png")}
	signal.Set(m.chatState("s").attached, []string{chat, copied})
	_, l := m.sessions.nextLaunch(newSession{})
	l.attach([]string{launch})
	if err := clearClipboard(m.sessions.attachedFiles()); err != nil {
		t.Fatal(err)
	}
	for _, p := range kept {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("cleared away %s", p)
		}
	}
	for _, p := range gone {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("left %s", p)
		}
	}
}

// The copy of an image with as long a name as a file can have has one too.
func TestTheCopyOfALongName(t *testing.T) {
	isolateTemp(t)
	if err := clearClipboard(nil); err != nil {
		t.Fatal(err)
	}
	path, err := saveMarked("/x/"+strings.Repeat("가", 83)+".png", image.NewRGBA(image.Rect(0, 0, 2, 2)))
	if err != nil {
		t.Fatal(err)
	}
	if name := filepath.Base(path); !utf8.ValidString(name) || !strings.HasSuffix(name, "가.annotated.png") {
		t.Fatalf("saved as %q", name)
	}
}

// An image on another node, larger than one reply holds, is read whole to be
// drawn on; its copy is sent there, and named by its path there.
func TestALargeImageOnAnotherNode(t *testing.T) {
	big := image.NewRGBA(image.Rect(0, 0, 1500, 1200))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range big.Pix {
		big.Pix[i] = byte(rng.Uint32()) | byte(255*(i%4/3)) // noise, which a PNG keeps as large as it is
	}
	var file bytes.Buffer
	if err := png.Encode(&file, big); err != nil {
		t.Fatal(err)
	}
	if file.Len() <= stageChunk {
		t.Fatalf("%d bytes go in one piece", file.Len())
	}
	const path = "/home/there/shot.png"
	var pieces atomic.Int32
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeReadFile {
			return false
		}
		req, _ := protocol.Body[*protocol.ReadFile](env)
		if !req.GetRaw() || req.GetNodeId() != "there" || req.GetPath() != path {
			return false // as too large
		}
		pieces.Add(1)
		rest := file.Bytes()[req.GetOffset():]
		n := min(len(rest), int(req.GetMax()))
		_ = s.Send(protocol.TypeFile, env.GetId(), &protocol.File{Path: path, Data: rest[:n], Truncated: n < len(rest)})
		return true
	})
	isolateTemp(t)
	m.renderMarks = dotMarks
	signal.Update(m.sessions.Nodes, func(v []*protocol.Node) []*protocol.Node {
		return append(slices.Clone(v), &protocol.Node{Id: "there", Name: "there", Revision: protocol.Revision})
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "there", Agent: "claude", Project: "/home/there"}})
	sent := make(chan string, 1)
	m.hostDial = func(context.Context) (hostActor, error) {
		return hostActorFunc(func(_ context.Context, a *protocol.SessionAction) (*protocol.SessionActionResult, error) {
			if prompt := a.GetSendPrompt(); prompt != nil {
				sent <- prompt.GetText()
			}
			return &protocol.SessionActionResult{Seq: 1}, nil
		}), nil
	}
	state := m.chatState("s")
	signal.Set(state.attached, []string{path})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(attachmentStrip(m, m.attachments("s", state)), imageViewer(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.SetReducedMotion(true)
	m.post = p.Post
	p.Frame()
	m.attachments("s", state).annotate(m, "there", path, mdview.Image{Loading: true})
	e := openedMarks(t, m, p)
	if got := e.canvas().view.Size; got != ggui.Sz(1500, 1200) || pieces.Load() < 2 {
		t.Fatalf("read as %v in %d pieces", got, pieces.Load())
	}
	e.click(400, 300)
	e.comment("here")
	p.Tap(T("Done"))
	p.Frame()
	m.setComposerDraft("s", "look")
	m.sendComposer("s")
	if got := nextSent(t, p, sent); !strings.Contains(got, "/staged/there/shot.annotated.png") || !strings.Contains(got, "[1] (400, 300): here") {
		t.Fatalf("sent %q", got)
	}
}

// An image of this machine needs no daemon to be drawn on.
func TestALocalImageOpensWithNoDaemon(t *testing.T) {
	m := newModel(config.Default(), "")
	path := markable(t, "shot.png", 300, 200)
	state := m.chatState("s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return imageViewer(m) }, ggui.Sz(1280, 900))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	m.attachments("s", state).annotate(m, "", path, mdview.Image{Loading: true})
	if e := openedMarks(t, m, p); e.canvas().view.Size != ggui.Sz(300, 200) {
		t.Fatalf("opened as %v", e.canvas().view.Size)
	}
}

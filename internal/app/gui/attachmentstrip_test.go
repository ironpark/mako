package gui

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// stripProbe is a draft's attachments over a line of text, 600 wide.
func stripProbe(t *testing.T, paths ...string) (*ggui.Probe, *chatState) {
	t.Helper()
	m, _, _ := linkedTestModel(t)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	state := m.chatState("s")
	signal.Set(state.attached, paths)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(attachmentStrip(m, m.attachments("s", state)), widget.Text("the draft")).Stretch()
	}, ggui.Sz(600, 700))
	t.Cleanup(p.Close)
	p.SetReducedMotion(true)
	m.post = p.Post
	p.Frame()
	return p, state
}

// inStrip reports whether the image shown as name is wholly in view.
func inStrip(p *ggui.Probe, name string) bool {
	n, ok := p.Semantics().Find(ggui.RoleImage, name)
	return ok && n.Rect.Origin.X >= 0 && n.Rect.Origin.X+n.Rect.Size.W <= 600
}

// However many images a draft goes with, they take the height of one, and
// the row goes to the ones just attached, not to where one was taken off.
func TestAttachmentsStayOneRow(t *testing.T) {
	var shots []string
	for i := range 14 {
		shots = append(shots, markable(t, fmt.Sprintf("shot%d.png", i), 1600, 900))
	}
	p, state := stripProbe(t, shots[0])
	probeUntil(t, p, "the first image", func() bool { return inStrip(p, "shot0.png") })
	draftAt := func() float64 {
		t.Helper()
		n, ok := p.FindText("the draft")
		if !ok {
			t.Fatal("the draft is not in view")
		}
		return n.Rect.Origin.Y
	}
	one := draftAt()
	for i := 2; i < len(shots); i++ {
		signal.Set(state.attached, shots[:i])
		last := fmt.Sprintf("shot%d.png", i-1)
		probeUntil(t, p, last, func() bool { return inStrip(p, last) })
		if y := draftAt(); y != one {
			t.Fatalf("with %d images the draft is at %v, want %v as with one", i, y, one)
		}
	}

	back := func() {
		t.Helper()
		p.Scroll(ggui.Pt(300, 30), ggui.Pt(10000, 0))
		probeUntil(t, p, "the start of the row", func() bool { return inStrip(p, "shot0.png") })
	}
	back()
	withoutFirst := slices.Clone(shots[1:13])
	signal.Set(state.attached, withoutFirst)
	for range 5 {
		p.Frame()
	}
	if !inStrip(p, "shot1.png") {
		t.Fatal("the row moved as an image was taken off")
	}
	// Restoring an image at its earlier index (e.g. Undo) keeps the row where it is.
	signal.Set(state.attached, shots[:13])
	for range 5 {
		p.Frame()
	}
	if !inStrip(p, "shot0.png") {
		t.Fatal("restoring the first image jumped away from it")
	}
	signal.Set(state.attached, shots)
	probeUntil(t, p, "the image attached last", func() bool { return inStrip(p, "shot13.png") })

	// The keyboard reaches those out of view, the first of them first.
	p.Key("tab")
	probeUntil(t, p, "the image the focus went to", func() bool { return inStrip(p, "shot0.png") })
}

// An image too thin to hold the button that takes it off still has it.
func TestThinAttachmentsCanBeTakenOff(t *testing.T) {
	for _, size := range [][2]int{{3000, 20}, {20, 3000}, {4, 4}} {
		p, state := stripProbe(t, markable(t, "thin.png", size[0], size[1]))
		probeUntil(t, p, "the image", func() bool { return inStrip(p, "thin.png") })
		remove, ok := p.Semantics().Find(ggui.RoleButton, Tf("Remove %s", "thin.png"))
		if !ok {
			t.Fatalf("%v: no button takes it off", size)
		}
		p.Click(remove.Rect.Center())
		p.Frame()
		if left := signal.Peek(state.attached); len(left) != 0 {
			t.Fatalf("%v: still attached: %v", size, left)
		}
	}
}

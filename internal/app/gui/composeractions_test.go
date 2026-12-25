package gui

import (
	"math"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestTheCompactComposersButtonsStayAtTheBottom(t *testing.T) {
	useEnglish(t)
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", State: protocol.StateRunning}})
	signal.Set(m.sessions.Attached, []string{"s"})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(composerBody(m, "s", m.chatState("s"), true, true)).Stretch()
	}, ggui.Sz(800, 500))
	t.Cleanup(p.Close)
	m.post = p.Post
	rects := func(draft string) (text, attach, send ggui.Rect) {
		m.setComposerDraft("s", draft)
		p.Frame()
		p.Frame()
		find := func(role ggui.Role, name string) ggui.Rect {
			n, ok := p.Semantics().Find(role, name)
			if !ok {
				t.Fatalf("no %q:\n%s", name, p.Semantics())
			}
			return n.Rect
		}
		return find(ggui.RoleTextField, "Message"), find(ggui.RoleButton, "Attach files"), find(ggui.RoleButton, "Send")
	}
	bottom := func(r ggui.Rect) float64 { return r.Origin.Y + r.Size.H }

	text, attach, send := rects("one line")
	if send.Size.H != roundButtonSize {
		t.Errorf("Send is %v high, not %v", send.Size.H, roundButtonSize)
	}
	for name, r := range map[string]ggui.Rect{"the text": text, "Attach": attach} {
		if off := math.Abs(r.Center().Y - send.Center().Y); off > 1 {
			t.Errorf("%s is %v off Send beside one line", name, off)
		}
	}
	text, attach, send = rects(strings.Repeat("line\n", 6) + "line")
	if text.Size.H < 2*roundButtonSize {
		t.Fatalf("the text did not grow: %v", text)
	}
	if off := math.Abs(bottom(text) - bottom(send)); off > 1 {
		t.Errorf("Send ends %v from the bottom of the text", off)
	}
	if off := math.Abs(attach.Center().Y - send.Center().Y); off > 1 {
		t.Errorf("Attach is %v off Send beside many lines", off)
	}
}

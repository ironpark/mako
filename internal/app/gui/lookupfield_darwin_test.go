//go:build darwin && !ios

package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's own composer looks its words up.
func TestTheComposerLooksWordsUp(t *testing.T) {
	var state *chatState
	w := newLookUpWindow(t, func(w *lookUpWindow) ggui.Widget {
		signal.Set(w.m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude"}})
		signal.Set(w.m.sessions.Attached, []string{"s"})
		state = w.m.chatState("s")
		signal.Set(state.draft, "hello my name is")
		return widget.Column(composer(w.m, "s", state)).Stretch()
	})
	node, ok := w.Find(T("Message"))
	if !ok {
		t.Fatal("the message box is not shown")
	}
	var looked []string
	for x := node.Rect.Origin.X; x < node.Rect.Origin.X+200; x += 4 {
		for _, word := range w.forceClick(ggui.Pt(x, node.Rect.Origin.Y+18)) {
			if !slices.Contains(looked, word) {
				looked = append(looked, word)
			}
		}
	}
	if want := []string{"hello", "my", "name", "is"}; !slices.Equal(looked, want) {
		t.Errorf("pressing along the box looked up %q, want %q", looked, want)
	}
}

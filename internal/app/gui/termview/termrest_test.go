package termview

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (f *fakeLink) saidPaused(c *Conn) []bool {
	c.Flush()
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pauses)
}

// The output of a terminal shown nowhere is paused after a while and goes
// on once a view paints it; until then what it holds of the session is not
// given out as the session's.
func TestATerminalShownNowhereRests(t *testing.T) {
	const after = 30 * time.Millisecond
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(link.in); conn.Close() })
	link.in <- &protocol.StreamEvent{Kind: protocol.EventSnapshot, Snapshot: &protocol.Snapshot{Cols: 80, Rows: 24, Title: "building"}}
	waitUntil := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not %s; paused was said %v", what, link.saidPaused(conn))
			}
		}
	}
	waitUntil("titled", func() bool { title, known := conn.WindowTitle(); return known && title == "building" })
	time.Sleep(2 * after)
	if said := link.saidPaused(conn); len(said) != 0 {
		t.Fatalf("a terminal of this node said %v", said)
	}

	conn.restUnshown(after) // dialed, and never shown
	waitUntil("at rest", func() bool { return slices.Equal(link.saidPaused(conn), []bool{true}) })
	if _, known := conn.WindowTitle(); known || conn.Enter() != nil {
		t.Fatal("a terminal at rest speaks for its session")
	}

	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 500))
	t.Cleanup(p.Close)
	p.Frame()
	waitUntil("going on", func() bool { return slices.Equal(link.saidPaused(conn), []bool{true, false}) })
	if _, known := conn.WindowTitle(); !known || conn.Enter() == nil {
		t.Fatal("a terminal shown again still rests")
	}
	time.Sleep(3 * after)
	if said := link.saidPaused(conn); len(said) != 2 {
		t.Fatalf("a terminal shown, and still, said %v", said)
	}

	view.Release()
	waitUntil("at rest again", func() bool { return slices.Equal(link.saidPaused(conn), []bool{true, false, true}) })
}

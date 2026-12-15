package termview

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// size is the terminal's size, cols by rows.
func (t *Conn) size() [2]uint16 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return [2]uint16{t.cols, t.rows}
}

// A session shown in two panes of different sizes keeps one size: the
// view that last had the keyboard's, or the first to paint it. Each view
// telling the session its own had the program redraw for one and then
// the other, a SIGWINCH every resizeSettle, for as long as both showed it.
func TestTermSharedByTwoViewsKeepsOneSize(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	big, small := NewView(conn, defaultStyle, false), NewView(conn, defaultStyle, false)
	pb := ggui.NewProbe(surface.Widget(big), ggui.Sz(1000, 600))
	ps := ggui.NewProbe(surface.Widget(small), ggui.Sz(420, 220))
	t.Cleanup(func() { pb.Close(); ps.Close(); close(link.in); conn.Close() })

	pb.Click(ggui.Pt(500, 300)) // the big view has its window's keyboard throughout
	pb.Frame()
	bigSize := conn.size()
	for range 10 {
		for _, p := range []*ggui.Probe{ps, pb} {
			p.Frame()
			if got := conn.size(); got != bigSize {
				t.Fatalf("the terminal went to %v, the other view's size; want %v kept", got, bigSize)
			}
		}
	}
	time.Sleep(2 * resizeSettle) // a size held back is sent by now
	sent := func() [][4]uint16 {
		link.flushed()
		link.mu.Lock()
		defer link.mu.Unlock()
		out := link.resizes
		link.resizes = nil
		return out
	}
	for _, r := range sent() {
		if [2]uint16{r[0], r[1]} != bigSize {
			t.Fatalf("the session was sized %v; want only %v", r, bigSize)
		}
	}

	// Typed in, the small view takes the size, and keeps it.
	ps.Click(ggui.Pt(200, 100))
	ps.Frame()
	smallSize := conn.size()
	if smallSize == bigSize || smallSize[0] >= bigSize[0] {
		t.Fatalf("after the small view took the keyboard the size is %v; want it smaller than %v", smallSize, bigSize)
	}
	for range 10 {
		for _, p := range []*ggui.Probe{pb, ps} {
			p.Frame()
			if got := conn.size(); got != smallSize {
				t.Fatalf("the terminal went to %v; want the focused view's %v kept", got, smallSize)
			}
		}
	}
	time.Sleep(2 * resizeSettle)
	if rs := sent(); len(rs) == 0 || [2]uint16{rs[len(rs)-1][0], rs[len(rs)-1][1]} != smallSize {
		t.Fatalf("the session was last sized %v; want %v", rs, smallSize)
	}

	// Typed in again, the big view takes it back, though it kept the
	// keyboard in its window all along and gains no focus.
	pb.Type(ggui.Mods{}, ggui.KeyA)
	pb.Frame()
	if got := conn.size(); got != bigSize {
		t.Fatalf("after typing in the big view the size is %v; want %v", got, bigSize)
	}
	ps.Click(ggui.Pt(200, 100)) // and a click in the small one, back
	ps.Frame()
	if got := conn.size(); got != smallSize {
		t.Fatalf("after a click in the small view the size is %v; want %v", got, smallSize)
	}

	// No longer shown, the small view lets the other have it back.
	small.Release()
	pb.Frame()
	if got := conn.size(); got != bigSize {
		t.Fatalf("after the small view was let go of the size is %v; want %v", got, bigSize)
	}
}

// Output is painted again where every view showing the terminal painted
// it, not only where the last one did; a view let go of is not asked.
func TestTermRepaintsEveryViewShowingIt(t *testing.T) {
	var mu sync.Mutex
	var asked []ggui.Rect
	var wakes atomic.Int32
	conn := &Conn{wake: func() { wakes.Add(1) }}
	defer func() {
		if timer := conn.overdue.Load(); timer != nil {
			timer.Stop()
		}
	}()
	repaint := func(r ggui.Rect) { mu.Lock(); asked = append(asked, r); mu.Unlock() }
	conn.repaint.Store(&repaint)
	a, b := &View{conn: conn}, &View{conn: conn}
	ra := ggui.Rct(ggui.Pt(0, 0), ggui.Sz(400, 300))
	rb := ggui.Rct(ggui.Pt(500, 0), ggui.Sz(300, 200))
	conn.setPaintedAt(a, nil, ra, true)
	conn.setPaintedAt(b, nil, rb, true)

	conn.requestPaint()
	mu.Lock()
	if len(asked) != 2 || asked[0] != ra || asked[1] != rb {
		t.Fatalf("asked %v; want %v and %v", asked, ra, rb)
	}
	asked = nil
	mu.Unlock()

	conn.pending.Store(false) // painted
	conn.setPaintedAt(b, nil, ggui.Rect{}, false)
	conn.requestPaint()
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != ra {
		t.Fatalf("asked %v; want %v alone", asked, ra)
	}
	if n := wakes.Load(); n != 0 {
		t.Fatalf("the windows were woken whole %d times", n)
	}
}

// A view built where it can be swapped out, as a pane's switches between
// a session's terminal and its chat, lets go of the size once swapped out:
// the other view showing the session takes it.
func TestTermViewSwappedOutHandsBackTheSize(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	terminal := ggui.State(true)
	pb := ggui.NewProbe(surface.Widget(NewView(conn, defaultStyle, false)), ggui.Sz(1000, 600))
	ps := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Remount(terminal, func(build ggui.Build, on bool) ggui.Widget {
			if !on {
				return widget.EmptyBox()
			}
			v := NewView(conn, defaultStyle, false)
			build.OnCleanup(v.Release)
			return surface.Widget(v)
		})
	}, ggui.Sz(420, 220))
	t.Cleanup(func() { pb.Close(); ps.Close(); close(link.in); conn.Close() })

	pb.Frame()
	bigSize := conn.size()
	ps.Click(ggui.Pt(200, 100))
	ps.Frame()
	if conn.size() == bigSize {
		t.Fatal("the small view did not take the size")
	}
	signal.Set(terminal, false) // the pane shows the chat
	ps.Frame()
	pb.Frame()
	if got := conn.size(); got != bigSize {
		t.Fatalf("after the small view was swapped out the size is %v; want %v", got, bigSize)
	}
}

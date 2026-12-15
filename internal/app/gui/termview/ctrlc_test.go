package termview

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func withCtrlCCopies(tb testing.TB, on bool) {
	tb.Helper()
	prev := ctrlCCopies
	ctrlCCopies = on
	tb.Cleanup(func() { ctrlCCopies = prev })
}

func hasScreenSelection(c *Conn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.vt.Terminal().ActiveScreen().HasSelection()
}

func screenSelection(c *Conn) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return "", false, nil
	}
	return c.vt.Terminal().ActiveScreen().SelectionString()
}

func newCtrlCTerminal(tb testing.TB, output string) (*fakeLink, *Conn, *View, *ggui.Probe) {
	tb.Helper()
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		tb.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(widget.Column(
		otherTarget(),
		widget.Expanded(surface.Widget(view)),
	).Stretch(), ggui.Sz(800, 500))
	tb.Cleanup(func() {
		p.Close()
		close(link.in)
		conn.Close()
	})
	p.Click(ggui.Pt(400, 300))
	if output != "" {
		link.in <- &protocol.StreamEvent{Kind: protocol.EventOutput, Data: []byte(output)}
		want := strings.TrimSpace(output)
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.Frame()
			if strings.Contains(screenText(conn), want) {
				break
			}
			if time.Now().After(deadline) {
				tb.Fatalf("screen never showed %q (got %q)", want, screenText(conn))
			}
			time.Sleep(5 * time.Millisecond)
		}
	} else {
		p.Frame()
	}
	link.typed()
	return link, conn, view, p
}

func cellPos(view *View, col, row int, frac float64) ggui.Point {
	return ggui.Pt(
		view.origin.X+(float64(col)+frac)*view.cellW,
		view.origin.Y+(float64(row)+0.5)*view.cellH,
	)
}

func TestCtrlCIsCtrlAndCAlone(t *testing.T) {
	for mask := range 16 {
		mods := ggui.Mods{
			Shift: mask&1 != 0,
			Ctrl:  mask&2 != 0,
			Alt:   mask&4 != 0,
			Meta:  mask&8 != 0,
		}
		ev := ggui.KeyEvent{Kind: ggui.KeyPress, Key: ggui.KeyC, Mods: mods}
		want := mods == (ggui.Mods{Ctrl: true})
		if got := isCtrlC(ev); got != want {
			t.Errorf("isCtrlC(KeyPress, KeyC, %+v) = %v, want %v", mods, got, want)
		}
	}

	for _, key := range []ggui.KeyboardKey{
		ggui.KeyA,
		ggui.KeyV,
		ggui.KeyX,
		ggui.KeyEnter,
		ggui.KeyEscape,
		ggui.KeyArrowUp,
		ggui.KeyArrowRight,
	} {
		ev := ggui.KeyEvent{Kind: ggui.KeyPress, Key: key, Mods: ggui.Mods{Ctrl: true}}
		if isCtrlC(ev) {
			t.Errorf("isCtrlC(KeyPress, %v, Ctrl) = true, want false", key)
		}
	}

	for _, kind := range []ggui.KeyKind{
		ggui.KeyText,
		ggui.KeyFocus,
		ggui.KeyBlur,
		ggui.KeyRelease,
	} {
		ev := ggui.KeyEvent{Kind: kind, Key: ggui.KeyC, Mods: ggui.Mods{Ctrl: true}}
		if isCtrlC(ev) {
			t.Errorf("isCtrlC(%v, KeyC, Ctrl) = true, want false", kind)
		}
	}
}

func TestCtrlCCopiesASelectionThenInterrupts(t *testing.T) {
	withCtrlCCopies(t, true)
	link, conn, view, p := newCtrlCTerminal(t, "hello world\r\n")

	// Clicking without dragging must not create a ghost selection across a
	// frame/tick (autoscroll must see the pressed cell, not zero lastDrag).
	pt := cellPos(view, 3, 0, 0.5)
	p.Press(pt)
	p.Advance(autoscrollRate)
	p.Frame()
	p.Release(pt)
	p.Frame()
	if hasScreenSelection(conn) {
		t.Fatalf("click without drag left ghost selection %q", conn.Selection())
	}
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "\x03" {
		t.Fatalf("Ctrl+C after plain click sent %q, want ETX", got)
	}
	p.KeyRelease(ggui.Mods{Ctrl: true}, ggui.KeyC)
	conn.clearSelection()

	// Drag to select "hello".
	p.Press(cellPos(view, 0, 0, 0.1))
	p.Move(cellPos(view, 4, 0, 0.75))
	p.Release(cellPos(view, 4, 0, 0.75))
	if got := conn.Selection(); got != "hello" {
		t.Fatalf("selected %q, want %q", got, "hello")
	}

	// First Ctrl+C copies the selection, clears it, and sends nothing to the PTY.
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := p.Clipboard().Read(); got != "hello" {
		t.Fatalf("clipboard = %q, want %q", got, "hello")
	}
	if hasScreenSelection(conn) {
		t.Fatalf("selection %q survived Ctrl+C copy", conn.Selection())
	}
	if got := link.typed(); got != "" {
		t.Fatalf("Ctrl+C copy sent %q to PTY, want nothing", got)
	}

	// Repeating Ctrl+C while C is still held must not interrupt.
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "" {
		t.Fatalf("repeated Ctrl+C while held sent %q to PTY, want nothing", got)
	}
	if got := p.Clipboard().Read(); got != "hello" {
		t.Fatalf("clipboard changed on repeat to %q, want %q", got, "hello")
	}

	// Releasing C and pressing Ctrl+C again interrupts the program.
	p.KeyRelease(ggui.Mods{Ctrl: true}, ggui.KeyC)
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "\x03" {
		t.Fatalf("Ctrl+C after release sent %q, want ETX", got)
	}
}

func TestCtrlCTakesABlankSelection(t *testing.T) {
	withCtrlCCopies(t, true)
	link, conn, view, p := newCtrlCTerminal(t, "")
	p.Clipboard().Write("keep")

	// Drag across blank cells so the screen has an empty-text selection.
	p.Press(cellPos(view, 1, 0, 0.1))
	p.Move(cellPos(view, 5, 0, 0.75))
	p.Release(cellPos(view, 5, 0, 0.75))
	text, ok, err := screenSelection(conn)
	if err != nil || !ok || text != "" {
		t.Fatalf("precondition failed: SelectionString() = (%q, %v, %v), want (\"\", true, nil)", text, ok, err)
	}

	// Ctrl+C consumes the blank selection without overwriting the clipboard or interrupting.
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := p.Clipboard().Read(); got != "keep" {
		t.Fatalf("clipboard = %q, want %q", got, "keep")
	}
	if hasScreenSelection(conn) {
		t.Fatal("blank selection survived Ctrl+C")
	}
	if got := link.typed(); got != "" {
		t.Fatalf("Ctrl+C on blank selection sent %q to PTY, want nothing", got)
	}

	// Still held: repeat must stay swallowed.
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "" {
		t.Fatalf("repeated Ctrl+C after blank selection sent %q, want nothing", got)
	}

	// After releasing C, Ctrl+C interrupts and leaves clipboard intact.
	p.KeyRelease(ggui.Mods{Ctrl: true}, ggui.KeyC)
	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "\x03" {
		t.Fatalf("Ctrl+C after release sent %q, want ETX", got)
	}
	if got := p.Clipboard().Read(); got != "keep" {
		t.Fatalf("clipboard = %q after interrupt, want %q", got, "keep")
	}
}

func TestCtrlCInterruptsWhereItDoesNotCopy(t *testing.T) {
	withCtrlCCopies(t, false)
	link, conn, view, p := newCtrlCTerminal(t, "hello world\r\n")
	p.Clipboard().Write("keep")

	p.Press(cellPos(view, 0, 0, 0.1))
	p.Move(cellPos(view, 4, 0, 0.75))
	p.Release(cellPos(view, 4, 0, 0.75))
	if got := conn.Selection(); got != "hello" {
		t.Fatalf("selected %q, want %q", got, "hello")
	}

	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "\x03" {
		t.Fatalf("Ctrl+C with ctrlCCopies=false sent %q, want ETX", got)
	}
	if got := p.Clipboard().Read(); got != "keep" {
		t.Fatalf("clipboard = %q, want %q", got, "keep")
	}
	if hasScreenSelection(conn) {
		t.Fatal("selection survived Ctrl+C interrupt")
	}
}

func FuzzCtrlCCopiesOrInterrupts(f *testing.F) {
	withCtrlCCopies(f, true)
	link, conn, view, p := newCtrlCTerminal(f, "hello world\r\n")

	conn.selectAll()
	wantText := conn.Selection()
	if wantText == "" {
		f.Fatal("selectAll produced empty text")
	}
	conn.clearSelection()

	// Seed corpus covering key state transitions:
	//   0: select text
	//   1: press Ctrl+C
	//   2: release C
	//   3: view refocus (blur + focus)
	//   4: window blur + focus
	//   5: arrow key (clears selection, sends escape, does not clear copied)
	f.Add([]byte{0, 1, 4, 1})          // window blur/focus clears stale copied
	f.Add([]byte{0, 1, 1, 2, 1})       // key repeat swallowed until release, then interrupts
	f.Add([]byte{0, 1, 5, 1, 2, 1})    // arrow after copy keeps copied armed until release
	f.Add([]byte{0, 5, 1})             // arrow clears selection so Ctrl+C interrupts
	f.Add([]byte{0, 1, 3, 1})          // view refocus clears copied
	f.Add([]byte{0, 3, 1})             // view refocus keeps selection so Ctrl+C copies
	f.Add([]byte{0, 4, 1})             // window blur/focus keeps selection so Ctrl+C copies
	f.Add([]byte{0, 1, 0, 1, 1, 2, 1}) // re-selecting while C held copies again
	f.Add([]byte{0, 1, 4, 5, 1})       // arrow settles window leave before Ctrl+C
	f.Add([]byte{1, 1, 2, 1})          // interrupts without selection

	const sentinel = "keep"

	f.Fuzz(func(t *testing.T, ops []byte) {
		// Reset to a clean initial state (selected=false, copied=false, view focused).
		conn.clearSelection()
		conn.focusWindow(false)
		conn.focusWindow(true)
		p.KeyRelease(ggui.Mods{}, ggui.KeyC)
		if !view.focused {
			p.Click(ggui.Pt(400, 20))
			p.Type(ggui.Mods{}, ggui.KeyTab)
		}
		if !view.focused {
			t.Fatal("failed to focus terminal view at start of iteration")
		}
		link.typed()

		selected := false
		copied := false

		for i, raw := range ops {
			op := raw % 6
			switch op {
			case 0: // select text
				conn.selectAll()
				selected = true
				if got := link.typed(); got != "" {
					t.Fatalf("step %d (select): unexpected PTY output %q", i, got)
				}

			case 1: // press Ctrl+C
				p.Clipboard().Write(sentinel)
				p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
				gotPTY := link.typed()
				gotClip := p.Clipboard().Read()

				switch {
				case selected:
					if gotPTY != "" {
						t.Fatalf("step %d (Ctrl+C with selection): PTY got %q, want nothing", i, gotPTY)
					}
					if gotClip != wantText {
						t.Fatalf("step %d (Ctrl+C with selection): clipboard = %q, want %q", i, gotClip, wantText)
					}
					selected = false
					copied = true
				case copied:
					if gotPTY != "" {
						t.Fatalf("step %d (Ctrl+C repeat while held): PTY got %q, want nothing", i, gotPTY)
					}
					if gotClip != sentinel {
						t.Fatalf("step %d (Ctrl+C repeat while held): clipboard = %q, want %q", i, gotClip, sentinel)
					}
				default:
					if gotPTY != "\x03" {
						t.Fatalf("step %d (Ctrl+C interrupt): PTY got %q, want ETX", i, gotPTY)
					}
					if gotClip != sentinel {
						t.Fatalf("step %d (Ctrl+C interrupt): clipboard = %q, want %q", i, gotClip, sentinel)
					}
				}

			case 2: // release C
				p.KeyRelease(ggui.Mods{Ctrl: true}, ggui.KeyC)
				copied = false
				if got := link.typed(); got != "" {
					t.Fatalf("step %d (release C): unexpected PTY output %q", i, got)
				}

			case 3: // view refocus (blur + focus without clicking into the grid)
				p.Click(ggui.Pt(400, 20))
				p.Type(ggui.Mods{}, ggui.KeyTab)
				if !view.focused {
					t.Fatalf("step %d (view refocus): view did not regain focus", i)
				}
				copied = false
				if got := link.typed(); got != "" {
					t.Fatalf("step %d (view refocus): unexpected PTY output %q", i, got)
				}

			case 4: // window blur + focus
				conn.focusWindow(false)
				conn.focusWindow(true)
				copied = false
				if got := link.typed(); got != "" {
					t.Fatalf("step %d (window refocus): unexpected PTY output %q", i, got)
				}

			case 5: // arrow key: clears selection and sends escape, does not clear copied
				p.Type(ggui.Mods{}, ggui.KeyArrowRight)
				selected = false
				if got := link.typed(); got != "\x1b[C" {
					t.Fatalf("step %d (arrow right): PTY got %q, want %q", i, got, "\x1b[C")
				}
			}

			if got := hasScreenSelection(conn); got != selected {
				t.Fatalf("step %d (op=%d): hasScreenSelection = %v, want %v", i, op, got, selected)
			}
		}
	})
}

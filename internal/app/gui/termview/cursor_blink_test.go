package termview

import (
	"image"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

func TestTerminalCursorBlinkStopsAfterTimeoutAndUnfocus(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	link := newFakeLink()
	conn, err := New("blink-s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(640, 320))
	t.Cleanup(func() {
		view.Release()
		p.Close()
		close(link.in)
		conn.Close()
	})

	// Unfocused terminal draws hollow cursor and schedules no wake.
	fr := p.Step(0)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("unfocused terminal asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}

	// Click focuses the terminal and starts cursor blinking.
	p.Click(ggui.Pt(200, 150))
	fr = p.Step(16 * time.Millisecond)
	if !view.focused {
		t.Fatal("click did not focus terminal view")
	}
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("focused terminal frame Next=%v Wake=%v, want scheduled blink wake", fr.Next, fr.Wake)
	}
	if got := fr.Wake.Sub(fr.At); got != cursorRate {
		t.Fatalf("first blink wake delta = %v, want %v", got, cursorRate)
	}

	// Follow wakes for 12 s without input: blinks while < 10 s, then settles solid lit with no wake.
	frames := p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected cursor blink wake frames before 10 s timeout")
	}
	last := frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("terminal cursor still waking after 10 s timeout: last=%+v", last)
	}
	if elapsed := last.At.Sub(view.blink); elapsed < cursorBlinkTimeout {
		t.Fatalf("cursor stopped blinking too early: elapsed=%v < %v", elapsed, cursorBlinkTimeout)
	}

	// Further idle time schedules nothing.
	if more := p.Idle(16*time.Millisecond, 5*time.Second); len(more) != 0 {
		t.Fatalf("idle terminal ran %d unexpected frames after timeout", len(more))
	}

	// Typing a key resumes blinking immediately and stops again after 10 s.
	p.Key("a")
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("key press did not resume cursor blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected blink frames after key press resume")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("cursor did not stop blinking 10 s after key press: last=%+v", last)
	}

	// Typing text directly (KeyText) also resumes blinking.
	p.Text("b")
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("text input did not resume cursor blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}

	// Losing OS window focus stops wakes immediately (hollow outline, 0 FPS).
	p.SetFocused(false)
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("blurred OS window terminal still asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
	if !view.winBlurred {
		t.Fatal("expected winBlurred=true while OS window is unfocused")
	}
	if more := p.Idle(16*time.Millisecond, 5*time.Second); len(more) != 0 {
		t.Fatalf("blurred terminal ran %d unexpected frames", len(more))
	}

	// Regaining OS window focus resumes blinking cleanly for 10 s, then stops again.
	p.SetFocused(true)
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("regaining OS window focus did not resume cursor blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
	if view.winBlurred {
		t.Fatal("expected winBlurred=false after OS window regained focus")
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected blink frames after OS window focus returned")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("cursor did not stop 10 s after OS window focus returned: last=%+v", last)
	}

	// PointerDown inside an already-focused terminal also resumes blinking.
	p.Click(ggui.Pt(200, 150))
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("pointer click did not resume cursor blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
}

func TestTerminalCursorBlinkDisabledSchedulesNoWakes(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	link := newFakeLink()
	conn, err := New("blink-off", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	noBlink := func() Style {
		s := defaultStyle()
		s.CursorBlink = false
		return s
	}
	view := NewView(conn, noBlink, false)
	p := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(640, 320))
	t.Cleanup(func() {
		view.Release()
		p.Close()
		close(link.in)
		conn.Close()
	})

	p.Step(0)
	p.Click(ggui.Pt(200, 150))
	fr := p.Step(16 * time.Millisecond)
	if !view.focused {
		t.Fatal("click did not focus terminal view")
	}
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("non-blinking terminal cursor asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
}

type fakeTermIME struct {
	h          ggui.IMEHandler
	compose    string
	idleHandle bool
}

func (f *fakeTermIME) Update(image.Rectangle) (bool, error) {
	if f.compose == "" {
		return false, nil
	}
	f.h.Composition(f.compose, len(f.compose))
	return f.idleHandle, nil
}

func (f *fakeTermIME) Confirm()              { f.compose = "" }
func (f *fakeTermIME) Cancel()               { f.compose = "" }
func (f *fakeTermIME) Rebase(string, string) {}
func (f *fakeTermIME) Typed(text string)     { f.h.Commit(text) }

func TestTerminalCursorBlinkStopsDuringIdleIMEComposition(t *testing.T) {
	var ime *fakeTermIME
	t.Cleanup(ggui.SetIME(func(h ggui.IMEHandler) ggui.IME {
		ime = &fakeTermIME{h: h, idleHandle: true}
		return ime
	}))

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	link := newFakeLink()
	conn, err := New("blink-ime", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(640, 320))
	t.Cleanup(func() {
		view.Release()
		p.Close()
		close(link.in)
		conn.Close()
	})

	p.Step(0)
	p.Click(ggui.Pt(200, 150))
	p.Step(16 * time.Millisecond)
	if ime == nil {
		t.Fatal("expected fake IME to be created")
	}

	// Active Korean preedit ("한") with platformIME returning handled=true on every tick.
	ime.compose = "한"
	fr := p.Step(16 * time.Millisecond)
	if !view.composing() {
		t.Fatal("expected active IME composition")
	}
	if fr.Wake.IsZero() {
		t.Fatalf("expected blink wake on composition start: %+v", fr)
	}

	// Sitting idle for >10s with "한" unchanged must settle to 0 FPS.
	frames := p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected blink frames before timeout")
	}
	last := frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("terminal cursor kept waking during idle IME composition: last=%+v", last)
	}
	if !view.composing() {
		t.Fatal("expected IME composition to remain active at idle")
	}

	// Updating preedit ("한" -> "하") resumes blinking, then settles again after 10s.
	ime.compose = "하"
	p.Move(ggui.Pt(200, 150))
	fr = p.Step(16 * time.Millisecond)
	if fr.Wake.IsZero() {
		t.Fatalf("updating IME preedit did not resume terminal cursor blink: %+v", fr)
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected blink frames after preedit update")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("terminal cursor did not re-settle 10 s after preedit update: last=%+v", last)
	}
}

// Where the compositor runs motion, a cursor that only fills, as a block
// over an empty cell does, blinks there with the window drawing nothing;
// a block over a glyph draws the glyph again, so it blinks by frames.
func TestTerminalCursorBlinksInTheCompositorWhereItOnlyFills(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	link := newFakeLink()
	conn, err := New("blink-offload", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(640, 320))
	t.Cleanup(func() {
		view.Release()
		p.Close()
		close(link.in)
		conn.Close()
	})
	var layers []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool { layers = append(layers[:0], l...); return true })

	p.Step(0)
	p.Click(ggui.Pt(200, 150))
	fr := p.Step(16 * time.Millisecond)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("a cursor over an empty cell asked Next=%v Wake=%v, want no frames", fr.Next, fr.Wake)
	}
	if len(layers) != 1 || layers[0].Tracks[0].Property != ggui.MotionOpacity || !layers[0].Tracks[0].Begin.Equal(view.blink) {
		t.Fatalf("layers %+v, want the cursor's blink from %v", layers, view.blink)
	}

	// Back over the b it printed, the block draws the b again.
	link.output(t, "ab\x1b[D")
	waitFor(t, func() bool { p.Step(16 * time.Millisecond); return strings.Contains(screenText(conn), "ab") })
	fr = p.Step(16 * time.Millisecond)
	if len(layers) != 0 || fr.Wake.IsZero() {
		t.Fatalf("a block over a glyph left %d layers and asked Wake=%v, want it blinking by frames", len(layers), fr.Wake)
	}
}

package termview

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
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
	p := ggui.NewWindowProbe(func() ggui.Widget { return view }, ggui.Sz(640, 320))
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
	p := ggui.NewWindowProbe(func() ggui.Widget { return view }, ggui.Sz(640, 320))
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

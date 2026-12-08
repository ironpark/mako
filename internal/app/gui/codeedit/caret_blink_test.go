package codeedit

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
)

func TestEditorCaretBlinkStopsAfterTimeoutAndUnfocus(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	val := ggui.State("hello world\nsecond line")
	ed := New(val, defaultStyle)
	p := ggui.NewWindowProbe(func() ggui.Widget { return ed }, ggui.Sz(600, 400))
	t.Cleanup(p.Close)

	// Unfocused editor schedules no caret blink wake.
	fr := p.Step(0)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("unfocused editor asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}

	// Click focuses the editor and starts caret blinking.
	p.Click(ggui.Pt(200, 100))
	fr = p.Step(16 * time.Millisecond)
	if !ed.focused {
		t.Fatal("click did not focus editor")
	}
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("focused editor frame Next=%v Wake=%v, want scheduled blink wake", fr.Next, fr.Wake)
	}
	if got := fr.Wake.Sub(fr.At); got != cursorRate {
		t.Fatalf("first blink wake delta = %v, want %v", got, cursorRate)
	}

	// Follow wakes for 12 s without input: blinks while < 10 s, then settles solid visible with no wake.
	frames := p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected caret blink wake frames before 10 s timeout")
	}
	last := frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("editor caret still waking after 10 s timeout: last=%+v", last)
	}
	if elapsed := last.At.Sub(ed.blinkFrom); elapsed < caretBlinkTimeout {
		t.Fatalf("caret stopped blinking too early: elapsed=%v < %v", elapsed, caretBlinkTimeout)
	}

	// Further idle time schedules nothing.
	if more := p.Idle(16*time.Millisecond, 5*time.Second); len(more) != 0 {
		t.Fatalf("idle editor ran %d unexpected frames after timeout", len(more))
	}

	// Typing a key resumes blinking immediately and stops again after 10 s.
	p.Key("right")
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("key press did not resume caret blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected blink frames after key press resume")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("caret did not stop blinking 10 s after key press: last=%+v", last)
	}

	// Text input (KeyText) also resumes blinking.
	p.Text("!")
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("text input did not resume caret blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}

	// Losing OS window focus stops wakes immediately while keeping caret solid visible.
	p.SetFocused(false)
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("blurred OS window editor still asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
	if !ed.winBlurred {
		t.Fatal("expected winBlurred=true while OS window is unfocused")
	}
	if more := p.Idle(16*time.Millisecond, 5*time.Second); len(more) != 0 {
		t.Fatalf("blurred editor ran %d unexpected frames", len(more))
	}

	// Regaining OS window focus resumes blinking cleanly for 10 s, then stops again.
	p.SetFocused(true)
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("regaining OS window focus did not resume caret blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
	if ed.winBlurred {
		t.Fatal("expected winBlurred=false after OS window regained focus")
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected blink frames after OS window focus returned")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("caret did not stop 10 s after OS window focus returned: last=%+v", last)
	}

	// Clicking inside an already-focused editor resumes blinking.
	p.Click(ggui.Pt(120, 100))
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("pointer click did not resume caret blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
}

func TestEditorCaretBlinkDisabledSchedulesNoWakes(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	val := ggui.State("hello")
	noBlink := func() Style { return Style{FontSize: 13, LineHeight: 1.4, CursorBlink: false} }
	ed := New(val, noBlink)
	p := ggui.NewWindowProbe(func() ggui.Widget { return ed }, ggui.Sz(600, 400))
	t.Cleanup(p.Close)

	p.Step(0)
	p.Click(ggui.Pt(200, 100))
	fr := p.Step(16 * time.Millisecond)
	if !ed.focused {
		t.Fatal("click did not focus editor")
	}
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("non-blinking editor caret asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
}

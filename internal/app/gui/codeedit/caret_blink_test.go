package codeedit

import (
	"image"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

func TestEditorCaretBlinkStopsAfterTimeoutAndUnfocus(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	val := ggui.State("hello world\nsecond line")
	ed := New(val, defaultStyle)
	p := ggui.NewWindowProbe(func() ggui.Widget { return ed.Widget() }, ggui.Sz(600, 400))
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
	p := ggui.NewWindowProbe(func() ggui.Widget { return ed.Widget() }, ggui.Sz(600, 400))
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

type fakeCodeEditIME struct {
	h           ggui.IMEHandler
	idleHandled bool

	pendingComp bool
	compText    string
	compCaret   int
	composing   bool
	lastHandled bool
}

func (f *fakeCodeEditIME) setComposition(text string, caret int) {
	f.compText = text
	f.compCaret = caret
	f.pendingComp = true
}

func (f *fakeCodeEditIME) Update(image.Rectangle) (bool, error) {
	if f.pendingComp {
		f.pendingComp = false
		f.composing = f.compText != ""
		f.h.Composition(f.compText, f.compCaret)
		f.lastHandled = true
		return true, nil
	}
	if f.composing && f.idleHandled {
		// Mirror ggui's platformIME (ime.Composer.Update): re-dispatches the
		// unchanged preedit and returns handled=true while preedit is non-empty.
		f.h.Composition(f.compText, f.compCaret)
		f.lastHandled = true
		return true, nil
	}
	f.lastHandled = false
	return false, nil
}

func (f *fakeCodeEditIME) Confirm() {
	if f.composing {
		f.h.Session()
		f.h.Commit(f.compText)
	}
	f.composing = false
	f.pendingComp = false
	f.compText = ""
	f.compCaret = 0
	f.h.Composition("", 0)
}

func (f *fakeCodeEditIME) Cancel() {
	f.composing = false
	f.pendingComp = false
	f.compText = ""
	f.compCaret = 0
	f.h.Composition("", 0)
}

func (f *fakeCodeEditIME) Rebase(string, string) {}
func (f *fakeCodeEditIME) Typed(text string)     { f.h.Commit(text) }

func TestEditorCaretBlinkStopsDuringIdleIMEComposition(t *testing.T) {
	cases := []struct {
		name        string
		idleHandled bool
	}{
		{name: "idle_unhandled", idleHandled: false},
		{name: "platform_ime_idle_handled", idleHandled: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			defer ggui.SetClock(func() time.Time { return now })()

			var ime *fakeCodeEditIME
			defer ggui.SetIME(func(h ggui.IMEHandler) ggui.IME {
				ime = &fakeCodeEditIME{h: h, idleHandled: tc.idleHandled}
				return ime
			})()

			val := ggui.State("hello ")
			ed := New(val, defaultStyle)
			if ime == nil {
				t.Fatal("SetIME factory was not invoked when constructing Editor")
			}

			p := ggui.NewWindowProbe(func() ggui.Widget { return ed.Widget() }, ggui.Sz(600, 400))
			t.Cleanup(p.Close)

			p.Step(0)
			p.Click(ggui.Pt(200, 100))
			fr := p.Step(16 * time.Millisecond)
			if !ed.focused {
				t.Fatal("click did not focus editor")
			}
			if fr.Next || fr.Wake.IsZero() {
				t.Fatalf("focused editor Next=%v Wake=%v, want blink wake", fr.Next, fr.Wake)
			}

			// Deliver Korean IME preedit "한" (as on macOS 두벌식, stays composing until next key/click).
			colBefore := signal.Peek(ed.Caret).Col
			ime.setComposition("한", len("한"))
			fr = p.Step(16 * time.Millisecond)
			if !ime.lastHandled {
				t.Fatal("expected IME Update to return handled=true on composition change")
			}
			st := ed.input.EditingState()
			if !st.Composing || !strings.Contains(st.Text, "한") {
				t.Fatalf("expected active IME composition %q, got state=%+v", "한", st)
			}
			if gotCol := signal.Peek(ed.Caret).Col; gotCol != colBefore+1 {
				t.Fatalf("published caret col after composition = %d, want %d", gotCol, colBefore+1)
			}
			if fr.Next || fr.Wake.IsZero() {
				t.Fatalf("composition change did not schedule blink wake: Next=%v Wake=%v", fr.Next, fr.Wake)
			}
			if got := fr.Wake.Sub(fr.At); got != cursorRate {
				t.Fatalf("blink wake delta after composition = %v, want %v", got, cursorRate)
			}
			compStartBlink := ed.blinkFrom

			// First idle wake (530 ms later) must NOT reset blinkFrom while "한" stays unchanged.
			fr = p.Step(cursorRate)
			if ime.lastHandled != tc.idleHandled {
				t.Fatalf("idle composing tick handled=%v, want %v", ime.lastHandled, tc.idleHandled)
			}
			if !ed.blinkFrom.Equal(compStartBlink) {
				t.Fatalf("idle composing tick reset blinkFrom from %v to %v", compStartBlink, ed.blinkFrom)
			}

			// Step forward past 10 s with "한" still composing: must settle to 0 FPS.
			frames := p.Idle(16*time.Millisecond, 12*time.Second)
			if len(frames) == 0 {
				t.Fatal("expected caret blink frames before 10 s timeout while composing")
			}
			last := frames[len(frames)-1]
			if last.Next || !last.Wake.IsZero() {
				t.Fatalf("editor still waking after 10 s with idle IME composition: last=%+v", last)
			}
			if elapsed := last.At.Sub(ed.blinkFrom); elapsed < caretBlinkTimeout {
				t.Fatalf("caret stopped blinking too early: elapsed=%v < %v", elapsed, caretBlinkTimeout)
			}
			if st = ed.input.EditingState(); !st.Composing || !strings.Contains(st.Text, "한") {
				t.Fatalf("composition should still be active after timeout, got %+v", st)
			}
			if more := p.Idle(16*time.Millisecond, 5*time.Second); len(more) != 0 {
				t.Fatalf("idle composing editor ran %d unexpected frames after timeout", len(more))
			}

			// Updating composition text ("한" -> "하") resets blinkFrom and resumes blinking,
			// then settles back to 0 FPS 10 s later.
			ime.setComposition("하", len("하"))
			fr = p.Step(16 * time.Millisecond)
			if !ime.lastHandled {
				t.Fatal("expected IME Update to return handled=true on composition text update")
			}
			if fr.Next || fr.Wake.IsZero() {
				t.Fatalf("composition text update did not resume blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
			}
			if got := fr.Wake.Sub(fr.At); got != cursorRate {
				t.Fatalf("blink wake delta after text update = %v, want %v", got, cursorRate)
			}
			if st = ed.input.EditingState(); !st.Composing || !strings.Contains(st.Text, "하") {
				t.Fatalf("expected updated composition %q, got %+v", "하", st)
			}
			frames = p.Idle(16*time.Millisecond, 12*time.Second)
			if len(frames) == 0 {
				t.Fatal("expected blink frames after composition text update")
			}
			last = frames[len(frames)-1]
			if last.Next || !last.Wake.IsZero() {
				t.Fatalf("caret did not settle to 0 FPS 10 s after composition text update: last=%+v", last)
			}
			if more := p.Idle(16*time.Millisecond, 5*time.Second); len(more) != 0 {
				t.Fatalf("idle composing editor ran %d unexpected frames after second timeout", len(more))
			}

			// Updating only the composition caret offset ("하" caret 3 -> 0) also resets blinkFrom
			// and resumes blinking, then settles back to 0 FPS 10 s later.
			ime.setComposition("하", 0)
			fr = p.Step(16 * time.Millisecond)
			if fr.Next || fr.Wake.IsZero() {
				t.Fatalf("composition caret update did not resume blinking: Next=%v Wake=%v", fr.Next, fr.Wake)
			}
			if gotCol := signal.Peek(ed.Caret).Col; gotCol != colBefore {
				t.Fatalf("published caret col after composition caret move = %d, want %d", gotCol, colBefore)
			}
			frames = p.Idle(16*time.Millisecond, 12*time.Second)
			if len(frames) == 0 {
				t.Fatal("expected blink frames after composition caret update")
			}
			last = frames[len(frames)-1]
			if last.Next || !last.Wake.IsZero() {
				t.Fatalf("caret did not settle to 0 FPS 10 s after composition caret update: last=%+v", last)
			}
		})
	}
}

// Where the compositor runs motion, the caret blinks there from where it
// last moved, with the window drawing nothing.
func TestEditorCaretBlinksInTheCompositor(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	ed := New(ggui.State("hello world\nsecond line"), defaultStyle)
	p := ggui.NewWindowProbe(func() ggui.Widget { return ed.Widget() }, ggui.Sz(600, 400))
	t.Cleanup(p.Close)
	var layers []ggui.MotionLayer
	p.SetMotionHook(func(l []ggui.MotionLayer) bool { layers = append(layers[:0], l...); return true })

	p.Step(0)
	p.Click(ggui.Pt(200, 100))
	fr := p.Step(16 * time.Millisecond)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("a caret blinking in the compositor asked Next=%v Wake=%v, want no frames", fr.Next, fr.Wake)
	}
	if len(layers) != 1 || layers[0].Tracks[0].Property != ggui.MotionOpacity || !layers[0].Tracks[0].Begin.Equal(ed.blinkFrom) {
		t.Fatalf("layers %+v, want the caret's blink from %v", layers, ed.blinkFrom)
	}
}

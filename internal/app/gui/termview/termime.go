package termview

import (
	"image"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/gostty/input"
)

// imeText is what the platform input method edits for a terminal: the
// text it committed, how much of that the program has, and what it
// composes after it. Its caret is always at its end, since the terminal's
// keys move the program's cursor rather than the IME's.
type imeText struct {
	text        string
	sent        int // bytes of text the program has
	composition string
}

// unsent is what shows at the cursor as not yet the program's: the text
// not sent and the composition after it.
func (b imeText) unsent() string { return b.text[b.sent:] + b.composition }

// newIME starts the terminal's session with the platform input method,
// which edits t.ime through the handler. Every edit it makes reaches the
// screen at once: the IME's events come after the frame's tick, so the
// tick cannot tell what they changed.
func (t *View) newIME() ggui.IME {
	return ggui.NewIME(ggui.IMEHandler{
		Session: func() (image.Rectangle, string, string) {
			return t.caretBounds, t.ime.text, ""
		},
		Composition: func(text string, _ int) {
			if text != t.ime.composition {
				t.ime.composition = text
				t.imeChanged()
			}
		},
		Commit: func(text string) {
			if t.shouldSuppressText() {
				return
			}
			if t.routeText(text, t.commitDirectText) {
				return
			}
			t.setIMEText(t.ime.text + text)
		},
		Replace: func(before, text, after string) {
			t.setIMEText(before + text + after)
		},
		CancelComposition: func() {
			if t.ime.composition != "" {
				t.ime.composition = ""
				t.imeChanged()
			}
		},
	})
}

// setIMEText makes s the text committed. What it rewrites of the text sent
// is taken back from the program first, a Backspace a character, as the
// user would. The Korean IME rewrites the syllable before the caret as the
// next jamo joins it, which the last syllable is held back from the
// program for (see rewritable), so this is for one that rewrites more.
func (t *View) setIMEText(s string) {
	if s == t.ime.text {
		return
	}
	keep, erase := retract(t.ime.text[:t.ime.sent], s)
	bs := input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyBackspace}
	for range erase {
		t.conn.key(bs, "")
	}
	t.ime.text, t.ime.sent = s, keep
	t.imeChanged()
}

// retract is how much of sent, the text the program has, the IME's new
// text s keeps, the longest prefix of both that ends on a rune boundary of
// each, and how many characters past it the program is to erase.
func retract(sent, s string) (keep, erase int) {
	for keep < len(sent) && keep < len(s) && sent[keep] == s[keep] {
		keep++
	}
	for keep > 0 && ((keep < len(sent) && !utf8.RuneStart(sent[keep])) || (keep < len(s) && !utf8.RuneStart(s[keep]))) {
		keep--
	}
	return keep, utf8.RuneCountInString(sent[keep:])
}

// editIME edits the IME's text from outside the input method, as sending
// it or taking a held syllable back does, and tells the IME, whose next
// edit applies to the text it was last told about.
func (t *View) editIME(text string, sent int) {
	t.imeSession.Confirm()
	t.ime.text, t.ime.sent = text, sent
	t.imeSession.Rebase(text, "")
	t.imeChanged()
}

// markSent records that the program has the text up to end.
func (t *View) markSent(end int) {
	if end != t.ime.sent {
		t.ime.sent = end
		t.conn.requestPaint()
	}
}

// imeChanged shows a change to what the IME holds, restarting the cursor's
// blink.
func (t *View) imeChanged() {
	t.blink = time.Time{}
	t.conn.requestPaint()
}

// composing reports whether the IME is composing.
func (t *View) composing() bool { return t.ime.composition != "" }

// reportCaret tells the IME where the caret shows, the cursor's cell, in
// the visible part of r, for its candidate and indicator windows.
func (t *View) reportCaret(dst *ggui.Canvas, r, caret ggui.Rect) {
	c := caret.Intersect(dst.Visible(r))
	if c.Empty() {
		t.caretBounds = image.Rectangle{}
	} else {
		x0, y0 := int(c.Origin.X), int(c.Origin.Y)
		t.caretBounds = image.Rect(x0, y0, max(x0+1, int(c.Origin.X+c.Size.W)), max(y0+1, int(c.Origin.Y+c.Size.H)))
	}
	if t.focused {
		dst.ReportCaret(c)
	}
}

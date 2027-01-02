// Package termview implements the ghostty-backed terminal widget and stream connection.
package termview

import (
	"cmp"
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"

	"github.com/ironpark/ggui/boxdraw"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// View draws a Conn's screen and sends it keyboard, mouse and
// wheel input. It claims Tab and the Ctrl and Alt chords so the shell gets
// them unless the terminal handles them as local shortcuts.
//
// Text reaches it through the platform IME, which it holds a session with
// of its own (see newIME): a syllable is shown at the cursor while it is
// composed and sent once committed, even as the next one composes. The
// macOS Korean IME may also compose without marked text: it commits each
// jamo and rewrites the syllable before the caret as the next joins it, so
// the last Hangul syllable committed is held, shown as it is composed,
// until the next key shows it is done; see overHeldSyllable.
// Style configures terminal font, cursor, scrollback, and status formatting.
type Style struct {
	// Font is the terminal's monospaced font; nil is ggui's default one.
	Font         *ggui.Font
	FontSize     float64
	LineHeight   float64
	CursorStyle  string
	CursorBlink  bool
	CopyOnSelect bool
	Scrollback   int
	FormatExit   func(code int) string
	FormatErr    func(err error) string
	// YieldChord reports whether ev belongs to a window-level key sequence or
	// active modal key mode rather than the terminal.
	YieldChord func(ev ggui.KeyEvent) bool
	// InterceptKey offers a claimed key press (such as a bound Tab chord that
	// ClaimsChord kept away from ggui's Tab focus traversal) to the window
	// keymap before terminal input handling; returning true consumes it.
	InterceptKey func(ev ggui.KeyEvent) bool
	// KeyGrabbed reports whether a temporary window-level sequence or modal
	// capture holds focus so transient focus transitions are not reported to PTY.
	KeyGrabbed func() bool
	// SuppressIME reports whether native platform IME composition should be
	// disabled while a sequence is pending or a bare-key modal mode is active.
	SuppressIME func() bool
	// SuppressText reports whether a paired KeyText / IME commit from a key
	// press just consumed by the window keymap should be dropped.
	SuppressText func() bool
	// RouteText coordinates KeyText / IME commits with window-level keymap
	// handling while SuppressIME is active (including ordered streams where
	// KeyText arrives ahead of KeyPress). Returning true means RouteText owned
	// the text (either dropping it, committing it immediately via commit, or
	// deferring commit until the paired KeyPress).
	RouteText func(text string, commit func(string)) bool
}

func defaultStyle() Style {
	return Style{
		FontSize:    13,
		LineHeight:  1.4,
		CursorStyle: "block",
		CursorBlink: true,
		Scrollback:  10000,
	}
}

func fillGround(dst *ggui.Canvas, r ggui.Rect, c color.Color) {
	if c == nil {
		return
	}
	if _, _, _, a := c.RGBA(); a > 0 {
		dst.FillRect(r, c)
	}
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+=:,@%~", r) || r > 0x7f)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellPaths(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString(shellQuote(p))
		b.WriteByte(' ')
	}
	return b.String()
}

type View struct {
	conn      *Conn
	Style     func() Style
	autoFocus bool // take the keyboard on first paint, as a new tab does
	// onDrop hands over files dropped from the desktop, by their paths
	// here, and types what it gives back; nil types the paths as they are.
	onDrop func(paths []string, typed func([]string))
	// onPasteImage hands over an image pasted, as a file to type the path of
	onPasteImage func(png []byte, typed func([]string))
	// onRiskyPaste asks before a paste whose lines would run as typed, and
	// calls paste if it is to go ahead; nil pastes at once.
	onRiskyPaste func(text string, paste func())
	// onOtherSubmit gives what ⌘Enter, or Ctrl+Enter elsewhere, types; with
	// none, the key goes as it is.
	onOtherSubmit func() []byte
	// onLink follows a link ⌘-clicked, as written, with where the program
	// said it was.
	onLink func(target, cwd string)
	// onCursor reports the terminal cursor's window rectangle and color on
	// each paint for cursor-reactive post-processing shaders.
	onCursor func(CursorState)
	// link is the link under the pointer while ⌘ is held, underlined;
	// probed is the cell it was last looked for at.
	link   *termLink
	probed [2]int

	focused     bool
	heldByGrab  bool      // focus-out was deferred while KeyGrabbed held temporary focus
	winBlurred  bool      // tracks OS window blur to restart cursor blink on focus return
	wheelAcc    float64   // lines turned, not yet scrolled; see turnLines
	wheelAt     time.Time // the last scroll
	wheelDy     float64   // its turn, kept for the way it went
	blink       time.Time // when the cursor last started a lit phase
	cursorLayer uint64    // the compositor's layer for the cursor's blink, once asked

	// imeSession is the session with the platform IME, which edits ime;
	// caretBounds is the caret it places its windows by, from the last
	// paint.
	imeSession  ggui.IME
	ime         imeText
	caretBounds image.Rectangle
	// held are keys pressed while the IME composes, which it may take for
	// itself; see settleHeld.
	held []input.KeyEvent
	// down are the keys sent as keys and not yet let go of: a press of one
	// is a repeat, and its release is reported to a program that asks.
	down map[ggui.KeyboardKey]input.KeyEvent
	// copied is whether Ctrl+C copied a selection and is still held, so its
	// repeats do not interrupt once the selection is cleared.
	copied bool
	// left is the conn.windowLeaves count last seen; a change means the
	// window lost focus and key releases were missed (see settleWindow).
	left uint64
	// typed are the keys that type text, pressed while the program wants
	// them as keys, waiting for the text they typed; pairing is whether it
	// does, as of this frame's tick. See pairTyped.
	typed   []typedKey
	pairing bool
	// tickText is the IME's text before this frame's IME edits.
	tickText string
	// dropOver is whether files are dragged over the terminal, which
	// outlines itself to say it takes them.
	dropOver bool

	// Mouse reporting: a press the program took owns the drag and the
	// release that follow it.
	grabbed   bool
	grabBtn   input.MouseButton
	lastCell  [2]int
	dragMods  ggui.Mods
	selecting bool
	lastDrag  pointerCell // where a selecting drag last was
	scrolled  time.Time   // when a held drag last scrolled the view

	// From the last layout and paint, in logical pixels.
	pal          skin.Palette
	ground       color.Color // the fill under the cells: the theme's, clear over a background image
	origin       ggui.Point  // the grid's top-left
	rect         ggui.Rect   // the whole widget
	cellW, cellH float64
	cols, rows   int
	runBuf       []byte // the text of a run of cells, kept between paints
	paintMemo    paintMemo
}

const (
	termPad            = 10
	wheelLines         = 3
	cursorRate         = 530 * time.Millisecond
	cursorBlinkTimeout = 10 * time.Second
)

func NewView(conn *Conn, Style func() Style, autoFocus bool) *View {
	t := &View{
		conn: conn, Style: Style, autoFocus: autoFocus,
		pal: skin.Dark, lastCell: [2]int{-1, -1}, probed: [2]int{-1, -1},
	}
	t.imeSession = t.newIME()
	return t
}

// Release tells the terminal the view is no longer shown: it is not asked
// to paint again, and another view showing the terminal takes its size.
// Call it when the view is let go of, as from ggui.OnCleanup where it is
// built.
func (t *View) Release() {
	if t.heldByGrab {
		t.heldByGrab = false
		t.conn.focusView(false)
	}
	t.conn.forgetView(t)
}

func (t *View) isKeyGrabbed() bool {
	if t.Style != nil {
		if st := t.Style(); st.KeyGrabbed != nil && st.KeyGrabbed() {
			return true
		}
	}
	return false
}

func (t *View) shouldSuppressIME() bool {
	if t.Style != nil {
		if st := t.Style(); st.SuppressIME != nil && st.SuppressIME() {
			return true
		}
	}
	return false
}

func (t *View) shouldSuppressText() bool {
	if t.Style != nil {
		if st := t.Style(); st.SuppressText != nil && st.SuppressText() {
			return true
		}
	}
	return false
}

func (t *View) routeText(text string, commit func(string)) bool {
	if t.Style != nil {
		if st := t.Style(); st.RouteText != nil {
			return st.RouteText(text, commit)
		}
	}
	return false
}

func (t *View) commitDirectText(text string) {
	if text == "" {
		return
	}
	t.setIMEText(t.ime.text + text)
	t.pairTyped()
	t.flushText(false)
}

// OnPasteImage takes a paste of a clipboard holding an image and no text:
// fn hands the image over and calls typed with the path to type.
func (t *View) OnPasteImage(fn func(png []byte, typed func([]string))) *View {
	t.onPasteImage = fn
	return t
}

// OnRiskyPaste asks with fn before a paste whose lines would run as
// typed, the program not having asked for bracketed pastes.
func (t *View) OnRiskyPaste(fn func(text string, paste func())) *View {
	t.onRiskyPaste = fn
	return t
}

// OnOtherSubmit has ⌘Enter, or Ctrl+Enter elsewhere, type what fn gives.
func (t *View) OnOtherSubmit(fn func() []byte) *View {
	t.onOtherSubmit = fn
	return t
}

// otherSubmit is what ev types as the chord that submits the other way, nil
// where it is not that chord or there is nothing for it to type.
func (t *View) otherSubmit(ev ggui.KeyEvent) []byte {
	if !isOtherSubmit(ev) || t.onOtherSubmit == nil || t.composing() {
		return nil
	}
	return t.onOtherSubmit()
}

// OnDrop hands over the files dropped on the terminal from the desktop
// before their paths are typed, as to a session that cannot read them
// where they are.
func (t *View) OnDrop(fn func(paths []string, typed func([]string))) *View {
	t.onDrop = fn
	return t
}

// CursorState describes the terminal cursor's logical window rect, cell size,
// focus state, and color observed during a paint pass.
type CursorState struct {
	Visible  bool
	Focused  bool
	Rect     ggui.Rect
	CellSize ggui.Size
	Color    color.RGBA
}

// OnLink follows the links ⌘-clicked in the terminal.
func (t *View) OnLink(fn func(target, cwd string)) *View {
	t.onLink = fn
	return t
}

// OnCursor registers a callback invoked during Paint with the active terminal
// cursor's window rect and foreground color.
func (t *View) OnCursor(fn func(CursorState)) *View {
	t.onCursor = fn
	return t
}

func (t *View) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if p, ok := uitheme.Of(env).Get(skin.Key); ok {
		t.pal = p
	}
	t.ground = ggui.ResolveColor(skin.Surface0, env)
	return c.Max()
}

func (t *View) Paint(dst *ggui.Canvas, r ggui.Rect) {
	p := t.Style()
	t.conn.configure(termOptionsFor(p, t.pal))
	t.rect = r
	at, placed := dst.WindowRect(r)
	t.conn.setPaintedAt(t, dst.Window(), at, placed)
	t.conn.setPaintedRows(t, at.Origin.Y+termPad/2, math.Ceil(p.FontSize*p.LineHeight), placed)
	fillGround(dst, r, t.ground)
	dst.HitKey(r, t)
	dst.HitPointer(r, t)
	dst.HitCursor(r, ggui.CursorShapeText)
	if t.autoFocus {
		t.autoFocus = false
		dst.RequestFocus(t)
	}

	// The terminal's font, or else the default mono font; ggui resolves its
	// italic face (from WithItalic or the platform's italic mono) when TextStyle.Italic is set, and falls back
	// to the system fonts for symbols agents print (❯ ⏵ ⏺ ⎿).
	font := cmp.Or(p.Font, ggui.DefaultMonoFont())
	t.cellW = cellWidth(dst.TextWidth("M", font, p.FontSize), dst.Scale())
	t.cellH = math.Ceil(p.FontSize * p.LineHeight)
	if t.cellW <= 0 {
		return
	}
	t.origin = ggui.Pt(r.Origin.X+termPad, r.Origin.Y+termPad/2)
	t.cols = int((r.Size.W - 2*termPad) / t.cellW)
	t.rows = int((r.Size.H - termPad) / t.cellH)
	if t.cols < 2 || t.rows < 2 {
		return
	}
	// A cell in device pixels, as a program sizes the images it shows.
	t.conn.resize(t, uint16(t.cols), uint16(t.rows), uint16(math.Round(t.cellW*dst.Scale())), uint16(math.Round(t.cellH*dst.Scale())))

	// A frame painted in part elsewhere, around a chat's scroll say, paints
	// the terminal from the screen last copied rather than copying it again
	// for drawing nobody sees. Only a paint known to fall outside what is
	// drawn does; one into no image, as a test's probe paints, may not know.
	// The copy is the terminal's latest, whichever view made it, so a view
	// never paints from cells another's paint has since rewritten.
	t.conn.shown()
	f, ok := t.conn.lastFrame()
	if !ok || dst.Image == nil || dst.Shows(r) {
		var err error
		f, err = t.conn.Frame()
		if err != nil && f.cols == 0 {
			return
		}
	}
	g := grid{origin: t.origin, cellW: t.cellW, cellH: t.cellH, size: p.FontSize, font: font, pal: t.pal, scale: dst.Scale(), runBuf: &t.runBuf, memo: &t.paintMemo}
	clip := dst.Clip(r)
	g.paint(clip, f)

	caret := g.cellRect(int(f.cursor.X), int(f.cursor.Y), 1)
	if t.onCursor != nil {
		t.reportShaderCursor(g, f)
	}
	if !f.exited {
		// Painted as a widget of its own, at the cursor's cell, so that its
		// blink, which asks for a frame now and then, repaints the cursor
		// alone, in its off phase as well, when it draws nothing.
		clip.Paint(ggui.FromFuncs(nil, func(dst *ggui.Canvas, _ ggui.Rect) { t.paintCursor(dst, g, f, p) }), caret)
	}
	// A composition, or a syllable held for one; what was sent already
	// shows on the screen.
	if unsent := t.ime.unsent(); unsent != "" {
		g.paintPreedit(clip, caret.Origin, unsent)
	}
	t.reportCaret(clip, r, caret)
	if f.exited || f.err != nil {
		t.paintBanner(clip, r, f)
	}
	if t.link != nil {
		if pt, ok := dst.Pointer(); !ok || !r.Contains(pt) {
			t.link = nil
		} else {
			t.link.spans(f.cols, func(row, col0, col1 int) {
				at := g.cellRect(col0, row, col1-col0)
				clip.FillRect(ggui.Rct(ggui.Pt(at.Origin.X, at.Origin.Y+at.Size.H-1), ggui.Sz(at.Size.W, 1)), t.pal.AccentBright)
				dst.HitCursor(at, ggui.CursorShapePointer)
			})
		}
	}
	if t.dropOver {
		dst.StrokeRoundRect(ggui.Rct(r.Origin.Add(ggui.Pt(3, 3)), ggui.Sz(r.Size.W-6, r.Size.H-6)), 6, 2, t.pal.Ring)
	}
}

// reportShaderCursor emits the current cursor shape rectangle and foreground
// color for post-processing shaders (independent of cursor blink phase).
func (t *View) reportShaderCursor(g grid, f frameSnapshot) {
	c := f.cursor
	cellSz := ggui.Sz(g.cellW, g.cellH)
	if f.exited || !c.Visible || !c.ViewportHasValue || int(c.X) >= f.cols || int(c.Y) >= f.rows {
		t.onCursor(CursorState{Focused: t.focused, CellSize: cellSz})
		return
	}
	col, width := int(c.X), 1
	if c.WideTail {
		col, width = col-1, 2
	}
	idx := int(c.Y)*f.cols + col
	if idx >= 0 && idx < len(f.cells) && f.cells[idx].Flags.Wide == gostty.CellWidthWide {
		width = 2
	}
	cellR := g.cellRect(col, int(c.Y), width)
	glyph := idx >= 0 && idx < len(f.cells) && !c.PasswordInput && !skipGlyph(f.cells[idx])
	fill, _ := cursorFill(c.Style, cellR, glyph)
	t.onCursor(CursorState{
		Visible:  true,
		Focused:  t.focused,
		Rect:     fill,
		CellSize: cellSz,
		Color:    t.pal.Fg,
	})
}

// paintCursor draws the cursor in the shape the program asked for, lit or
// dark in its blink. Unfocused (or while the OS window is unfocused), it is
// an outline that does not blink. After cursorBlinkTimeout without input, it
// rests solid lit without scheduling further wakes.
func (t *View) paintCursor(dst *ggui.Canvas, g grid, f frameSnapshot, p Style) {
	c := f.cursor
	if !c.Visible || !c.ViewportHasValue || int(c.X) >= f.cols || int(c.Y) >= f.rows {
		return
	}
	col, width := int(c.X), 1
	if c.WideTail {
		col, width = col-1, 2
	}
	idx := int(c.Y)*f.cols + col
	if idx >= 0 && idx < len(f.cells) && f.cells[idx].Flags.Wide == gostty.CellWidthWide {
		width = 2
	}
	r := g.cellRect(col, int(c.Y), width)
	// A block is lit over a glyph by drawing the glyph again in the
	// background colour, but while the program reads a password.
	glyph := idx >= 0 && idx < len(f.cells) && !c.PasswordInput && !skipGlyph(f.cells[idx])
	fill, plain := cursorFill(c.Style, r, glyph)
	if !t.focused {
		strokeRect(dst, r, t.pal.Fg)
		return
	}
	if !ggui.WindowFocused() {
		t.winBlurred = true
		strokeRect(dst, r, t.pal.Fg)
		return
	}
	if t.winBlurred {
		t.winBlurred = false
		t.blink = ggui.FrameTime()
	}
	if c.Blinking && p.CursorBlink {
		now := ggui.FrameTime()
		if t.blink.IsZero() || now.Before(t.blink) {
			t.blink = now
		}
		if now.Sub(t.blink) < cursorBlinkTimeout {
			if plain && t.offloadCursor(dst, fill) {
				return
			}
			phase := now.Sub(t.blink) / cursorRate
			ggui.WakeAt(t.blink.Add((phase + 1) * cursorRate))
			if phase%2 == 1 {
				return
			}
		}
	}
	if c.Style == gostty.CursorStyleBlockHollow {
		strokeRect(dst, r, t.pal.Fg)
		return
	}
	dst.FillRect(fill, t.pal.Fg)
	if !plain {
		g.cellGlyph(dst, f.cells[idx], f.textAt(idx), r, t.pal.Surface0)
	}
}

// cursorFill is what a cursor of style fills at the cell r, and whether
// filling it is all it draws: a hollow block is stroked, and a block over
// a glyph draws the glyph again.
func cursorFill(style gostty.CursorStyle, r ggui.Rect, glyph bool) (ggui.Rect, bool) {
	switch style {
	case gostty.CursorStyleBar:
		return ggui.Rect{Origin: r.Origin, Size: ggui.Sz(2, r.Size.H)}, true
	case gostty.CursorStyleUnderline:
		return ggui.Rect{Origin: ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-2), Size: ggui.Sz(r.Size.W, 2)}, true
	case gostty.CursorStyleBlockHollow:
		return r, false
	default:
		return r, !glyph
	}
}

// offloadCursor hands the cursor's blink, a plain fill, to the OS
// compositor, which blinks it while the window draws nothing.
func (t *View) offloadCursor(dst *ggui.Canvas, fill ggui.Rect) bool {
	if !dst.SupportsOffload() {
		return false
	}
	if t.cursorLayer == 0 {
		t.cursorLayer = ggui.NextNativeLoopID()
	}
	return dst.Offload(fill, ggui.OffloadSpec{
		ID:     t.cursorLayer,
		Layers: []ggui.MotionLayer{ggui.BlinkLayer(t.cursorLayer, t.pal.Fg, t.blink, cursorRate, cursorBlinkTimeout)},
	})
}

// paintBanner states why the screen has stopped changing.
func (t *View) paintBanner(dst *ggui.Canvas, r ggui.Rect, f frameSnapshot) {
	p := t.Style()
	var msg string
	if !f.exited && f.err != nil {
		if p.FormatErr != nil {
			msg = p.FormatErr(f.err)
		} else {
			msg = fmt.Sprintf("Disconnected: %v", f.err)
		}
	} else {
		if p.FormatExit != nil {
			msg = p.FormatExit(f.exitCode)
		} else {
			msg = fmt.Sprintf("Process exited with code %d", f.exitCode)
		}
	}
	h := t.cellH + 12
	band := ggui.Rect{Origin: ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-h), Size: ggui.Sz(r.Size.W, h)}
	dst.FillRect(band, t.pal.Surface2)
	dst.FillRect(ggui.Rect{Origin: band.Origin, Size: ggui.Sz(band.Size.W, 1)}, t.pal.Border)
	dst.DrawText(msg, nil, 12, ggui.Pt(band.Origin.X+termPad, band.Origin.Y+(h-12*1.2)/2), t.pal.Muted)
}

// Keyboard --------------------------------------------------------------------

// HandleKey implements ggui.KeyHandler.
func (t *View) HandleKey(ev ggui.KeyEvent) {
	// The session takes the size of the view typed in. Each window keeps
	// its own focused widget, so going back to a window whose view had the
	// keyboard all along brings no focus event: a key does.
	if ev.Kind == ggui.KeyFocus || ev.Kind == ggui.KeyPress || ev.Kind == ggui.KeyText {
		t.conn.claimSize(t)
		t.blink = time.Time{}
	}
	switch ev.Kind {
	case ggui.KeyFocus, ggui.KeyBlur:
		t.focused = ev.Kind == ggui.KeyFocus
		grabbed := t.isKeyGrabbed()
		if t.focused {
			t.heldByGrab = false
			if !grabbed {
				t.conn.focusView(true)
			}
		} else if grabbed {
			t.heldByGrab = true
		} else {
			t.heldByGrab = false
			t.conn.focusView(false)
		}
		t.blink = time.Time{}
		if !t.focused {
			t.imeSession.Confirm()
		}
		t.flushText(true)
		t.releaseAll()
		t.conn.requestPaint()
	case ggui.KeyText:
		if t.shouldSuppressText() {
			return
		}
		if t.routeText(ev.Text, t.commitDirectText) {
			return
		}
		// While native IME is suppressed (for example during a bare-key
		// non-exclusive modal mode), nativeIME.Typed is a no-op in running
		// desktop apps (appRunning == true), so commit directly.
		if t.shouldSuppressIME() {
			t.commitDirectText(ev.Text)
			return
		}
		// The IME session commits typed text itself where there is no
		// platform IME, and leaves it to the IME where there is, so text is
		// sent from one place either way.
		t.imeSession.Typed(ev.Text)
		t.pairTyped()
		t.flushText(false)
	case ggui.KeyPress:
		t.settleWindow()
		if t.Style != nil {
			if st := t.Style(); st.InterceptKey != nil && st.InterceptKey(ev) {
				return
			}
		}
		if t.chord(ev) {
			return
		}
		// A word or line edit goes as the node's shell reads it, after the
		// text typed before it.
		if e := editKeyOf(ev, runtime.GOOS); e != editNone && !t.composing() {
			t.flushText(true)
			if t.conn.edit(e) {
				t.conn.clearSelection()
				return
			}
		}
		if keys := t.otherSubmit(ev); len(keys) > 0 {
			t.flushText(true)
			t.conn.clearSelection()
			t.conn.Send(keys)
			return
		}
		if ev.Mods.Meta && runtime.GOOS == "darwin" {
			return // the other ⌘ chords are the app's
		}
		code, ok := terminalKey(ev.Key)
		if !ok || code.Modifier() {
			return
		}
		unshifted, _ := code.Codepoint()
		key := input.KeyEvent{
			Action:             input.KeyActionPress,
			Key:                code,
			Mods:               keyMods(ev.Mods),
			UnshiftedCodepoint: unshifted,
		}
		// A printable key arrives again as text, already through the layout,
		// dead keys and the IME; it is described as a key only when a
		// modifier took its text away, or with the text it typed when the
		// program wants keys that type as keys.
		if code.Printable() && code != input.KeyTab && !ev.Mods.Ctrl && (!ev.Mods.Alt || altMakesText) {
			if t.pairing && !t.composing() {
				t.typed = append(t.typed, typedKey{ev.Key, key})
				t.pairTyped()
			}
			return
		}
		if t.composing() {
			t.held = append(t.held, key)
			return
		}
		if t.overHeldSyllable(key) {
			return
		}
		t.conn.clearSelection()
		t.sendKey(ev.Key, key, "")
	}
}

// HandleKeyRelease implements ggui.KeyReleaseHandler: a key sent as one is
// reported let go of, to a program that asks.
func (t *View) HandleKeyRelease(ev ggui.KeyEvent) {
	t.settleWindow()
	if ev.Key == ggui.KeyC {
		t.copied = false
	}
	key, ok := t.down[ev.Key]
	if !ok {
		return
	}
	delete(t.down, ev.Key)
	key.Action, key.Mods = input.KeyActionRelease, keyMods(ev.Mods)
	t.conn.key(key, "")
}

// settleWindow releases held key state once the window has lost focus since
// the last key event, whose releases went elsewhere.
func (t *View) settleWindow() {
	if n := t.conn.windowLeaves(); n != t.left {
		t.left = n
		t.releaseAll()
	}
}

// releaseAll lets go of the keys held as focus comes or goes, whose
// releases would go elsewhere.
func (t *View) releaseAll() {
	t.copied = false
	for k, key := range t.down {
		delete(t.down, k)
		key.Action = input.KeyActionRelease
		t.conn.key(key, "")
	}
}

// sendKey sends key k, which typed text, if any: as a repeat while it is
// held, as a press otherwise.
func (t *View) sendKey(k ggui.KeyboardKey, key input.KeyEvent, text string) {
	if _, held := t.down[k]; held {
		key.Action = input.KeyActionRepeat
	}
	t.conn.key(key, text)
	if t.down == nil {
		t.down = map[ggui.KeyboardKey]input.KeyEvent{}
	}
	key.Action = input.KeyActionPress
	t.down[k] = key
}

// typedKey is a key that typed text, for pairTyped.
type typedKey struct {
	k   ggui.KeyboardKey
	key input.KeyEvent
}

// pairTyped sends the keys in typed with the text they typed, which the
// IME holds unsent: before its press, where the platform IME put it
// there in this frame's tick, or after, as the KeyText that follows. The
// last keys typed the last characters, so they are matched from the end;
// the text before them, the IME's own, goes as text. A syllable the IME
// may still rewrite is no key's, and nor is Hangul: it is the IME's.
func (t *View) pairTyped() {
	if len(t.typed) == 0 || t.composing() {
		return
	}
	text := t.ime.text
	end := len(text) - len(t.rewritable())
	if end <= t.ime.sent {
		return
	}
	unsent := []rune(text[t.ime.sent:end])
	n := 0
	for n < len(t.typed) && n < len(unsent) && !isHangul(unsent[len(unsent)-1-n]) {
		n++
	}
	if n == 0 {
		return
	}
	keys := t.typed[len(t.typed)-n:]
	t.typed = t.typed[:0]
	t.conn.clearSelection()
	if plain := string(unsent[:len(unsent)-n]); plain != "" {
		t.conn.key(input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyUnidentified}, plain)
	}
	for i, tk := range keys {
		r := unsent[len(unsent)-n+i]
		key := tk.key
		if key.Mods.Shift && r != key.UnshiftedCodepoint {
			key.ConsumedMods.Shift = true
		}
		if key.Mods.Alt && altMakesText && r > 0x7e {
			key.ConsumedMods.Alt = true
		}
		t.sendKey(tk.k, key, string(r))
	}
	t.markSent(end)
}

func isHangul(r rune) bool {
	return (r >= 0x1100 && r <= 0x11ff) || (r >= 0x3131 && r <= 0x318e) || (r >= 0xac00 && r <= 0xd7a3)
}

// settleHeld decides the keys pressed while the IME composed, once it has
// seen them. One that ended the composition with a commit, as Enter or an
// arrow does, goes to the program after the committed text, so the last
// syllable is not typed after the Enter that ended it. One the IME kept
// composing through, or that took the composition back to nothing, as
// Backspace does, was the IME's own and goes nowhere. What the IME holds
// from before the composition was sent already and is no commit.
func (t *View) settleHeld() {
	defer func() { t.held = t.held[:0] }()
	if len(t.held) == 0 || t.composing() {
		return
	}
	committed := len(t.ime.text) > t.ime.sent
	t.flushText(true)
	if committed {
		t.sendKeys(t.held)
	}
}

// overHeldSyllable handles a key pressed over a syllable held for the IME,
// and reports whether there was one. The key reaches here only when the
// IME passed it on. Backspace takes the syllable back, unless the IME
// rewrote it in the same keystroke; any other key sends the syllable
// first, so Enter runs the line it ends.
func (t *View) overHeldSyllable(key input.KeyEvent) bool {
	rw := t.rewritable()
	if rw == "" {
		return false
	}
	if key.Key == input.KeyBackspace {
		if text := t.ime.text; text == t.tickText {
			t.editIME(text[:len(text)-len(rw)], t.ime.sent)
		}
		return true
	}
	t.flushText(true)
	t.sendKeys([]input.KeyEvent{key})
	return true
}

func (t *View) sendKeys(keys []input.KeyEvent) {
	for _, key := range keys {
		t.conn.clearSelection()
		t.conn.key(key, "")
	}
}

// HandleTick implements ggui.TickHandler: it runs the platform IME while
// focused, and sends whatever the IME committed.
//
// While the program wants keys that type text as keys, the text is kept a
// frame for the presses that typed it, which come after the tick; what no
// press took goes at the next tick, as text.
func (t *View) HandleTick() bool {
	t.typed = t.typed[:0] // presses whose text never came, as a dead key's
	if t.pairing {
		t.flushText(false)
	}
	t.tickText = t.ime.text
	handled := false
	suppressIME := t.shouldSuppressIME()
	if suppressIME && t.composing() {
		t.imeSession.Confirm()
		t.flushText(true)
	}
	if t.focused && !suppressIME {
		// The IME's own edits show as they are made; see newIME.
		handled, _ = t.imeSession.Update(t.caretBounds)
	}
	if handled && !t.composing() {
		t.blink = time.Time{}
	}
	t.settleHeld()
	t.pairing = !handled && t.conn.keyFlags().NeedsKeys()
	if t.pairing && len(t.ime.text) > t.ime.sent {
		ggui.WakeAt(ggui.Now()) // the next tick sends what no press takes
	} else {
		t.flushText(false)
	}
	t.autoscroll()
	return handled
}

// autoscrollRate is how often a drag held above or below the grid scrolls
// the view by a row.
const autoscrollRate = 50 * time.Millisecond

// autoscroll keeps a selecting drag held past the top or bottom of the grid
// scrolling, as it would were the pointer moving.
func (t *View) autoscroll() {
	pc := t.lastDrag
	if !t.selecting || (pc.ypos >= 0 && pc.ypos < pc.height) {
		return
	}
	now := ggui.FrameTime()
	if now.Sub(t.scrolled) >= autoscrollRate {
		t.scrolled = now
		t.conn.selectDrag(pc, t.dragMods.Alt)
		t.conn.requestPaint()
	}
	ggui.WakeAt(t.scrolled.Add(autoscrollRate))
}

// flushText sends the text the IME committed. While it composes, that is
// all of it, which the composition after it leaves alone: a marked-text
// IME commits a syllable and marks the next in one keystroke, so typing on
// never leaves a moment with nothing composed. Otherwise it is all of it
// but a syllable the IME may still rewrite, unless all is set. The IME's
// text is emptied once all of it is sent and nothing composes.
func (t *View) flushText(all bool) {
	text := t.ime.text
	end := len(text)
	if !t.composing() && !all {
		end -= len(t.rewritable())
	}
	if end > t.ime.sent {
		t.conn.clearSelection()
		t.conn.key(input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyUnidentified}, text[t.ime.sent:end])
		t.markSent(end)
	}
	if !t.composing() && t.ime.sent == len(text) && text != "" {
		t.editIME("", 0)
	}
}

// holdsSyllables is whether the IME rewrites syllables it committed, as
// the macOS Korean one does; elsewhere they are composed in marked text.
var holdsSyllables = runtime.GOOS == "darwin"

// rewritable is the Hangul syllable or jamo the IME's text ends in,
// which the Korean IME may still rewrite as the next jamo joins it, or "".
// One sent already is the program's, as a marked-text IME's commit is.
func (t *View) rewritable() string {
	if !holdsSyllables {
		return ""
	}
	text := t.ime.text
	r, n := utf8.DecodeLastRuneInString(text)
	if isHangul(r) && len(text)-n >= t.ime.sent {
		return text[len(text)-n:]
	}
	return ""
}

// HandleDrop implements ggui.DropHandler: files dropped on the terminal
// are typed as their paths, quoted for a shell, as a terminal does.
func (t *View) HandleDrop(ev ggui.DropEvent) bool {
	t.SetDropOver(false)
	paths := ev.Paths()
	if len(paths) == 0 {
		return false
	}
	if t.onDrop != nil {
		t.onDrop(paths, t.TypePaths)
		return true
	}
	t.TypePaths(paths)
	return true
}

// HandleDrag implements ggui.DragHandler.
func (t *View) HandleDrag(ev ggui.DragEvent) bool {
	t.SetDropOver(ev.Kind == ggui.DragOver)
	return true
}

func (t *View) SetDropOver(over bool) {
	if t.dropOver != over {
		t.dropOver = over
		t.conn.requestPaint()
	}
}

// TypePaths types paths at the prompt, after what the IME still holds.
func (t *View) TypePaths(paths []string) {
	t.flushText(true)
	t.conn.clearSelection()
	t.conn.Paste(shellPaths(paths))
}

// chord runs the terminal's own chords -- paste, copy, select all -- and
// reports whether ev was one.
func (t *View) chord(ev ggui.KeyEvent) bool {
	switch {
	case isPaste(ev):
		t.conn.clearSelection()
		clip := ggui.CurrentClipboard()
		text := clip.Read()
		if png, ok := platform.ReadImage(clip); text == "" && ok && t.onPasteImage != nil {
			t.onPasteImage(png, t.TypePaths)
		} else if t.onRiskyPaste != nil && t.conn.RunsLines(text) {
			t.onRiskyPaste(text, func() { t.conn.Paste(text) })
		} else {
			t.conn.Paste(text)
		}
	case isCopy(ev):
		if text := t.conn.Selection(); text != "" {
			ggui.CurrentClipboard().Write(text)
		}
	case ctrlCCopies && isCtrlC(ev):
		// The copy takes the selection with it, so the next Ctrl+C
		// interrupts; held, the key repeats the copy and not that.
		text, ok := t.conn.takeSelection()
		if !ok {
			return t.copied
		}
		if text != "" {
			ggui.CurrentClipboard().Write(text)
		}
		t.copied = true
		t.conn.requestPaint()
	case isSelectAll(ev):
		t.conn.selectAll()
		t.conn.requestPaint()
	default:
		return false
	}
	return true
}

// ConsumesKey implements ggui.KeyConsumer: every bare key is the program's,
// Escape included, so a dialog behind the terminal does not close on it.
func (t *View) ConsumesKey(ev ggui.KeyEvent) bool { return ev.Kind == ggui.KeyPress }

// ClaimsChord implements ggui.ChordClaimer: Tab, the Ctrl and Alt chords and
// the terminal's own chords reach it ahead of focus traversal and any
// shortcut, so the terminal can decide whether Ctrl+C copies or interrupts.
// Dedicated copy is claimed only with selected text, leaving ⌘C to the app otherwise.
func (t *View) ClaimsChord(ev ggui.KeyEvent) bool {
	if t.Style != nil {
		if st := t.Style(); st.YieldChord != nil && st.YieldChord(ev) {
			return ev.Key == ggui.KeyTab
		}
	}
	if len(t.otherSubmit(ev)) > 0 {
		return true // ahead of the app's own ⌘Enter, which allows an approval
	}
	switch {
	case ev.Key == ggui.KeyTab, isPaste(ev), isSelectAll(ev):
		return true
	case isCopy(ev):
		return t.conn.Selection() != ""
	case editKeyOf(ev, runtime.GOOS) != editNone:
		return true
	}
	if runtime.GOOS == "darwin" && ev.Mods.Meta {
		return false
	}
	return ev.Mods.Ctrl || ev.Mods.Alt
}

// Pointer ---------------------------------------------------------------------

// HandlePointer implements ggui.PointerHandler. A program that asked for the
// mouse gets presses, drags, motion and the wheel; Shift takes them back for
// selection, as in every terminal. Otherwise a drag selects, two clicks a
// word and three a line, and the wheel scrolls the scrollback.
func (t *View) HandlePointer(ev ggui.PointerEvent) bool {
	pc := t.cellAt(ev.Pos)
	switch ev.Kind {
	case ggui.PointerDown:
		t.conn.claimSize(t) // as a key does
		t.blink = time.Time{}
		t.dragMods = ev.Mods
		// A link is followed before the program hears of the click.
		if ev.Button == ggui.MouseButtonLeft && linkMods(ev.Mods) && t.onLink != nil {
			if l, ok := t.conn.linkAt(pc.col, pc.row); ok {
				t.onLink(l.target, t.conn.pwd())
				return true
			}
		}
		if !ev.Mods.Shift && t.conn.mouseReported() {
			btn := mouseButton(ev.Button)
			if t.reportMouse(input.MouseActionPress, btn, true, ev.Pos, ev.Mods, true) {
				t.grabbed, t.grabBtn = true, btn
				return true
			}
		}
		if ev.Button == ggui.MouseButtonLeft {
			t.selecting, t.lastDrag = true, pc
			t.conn.selectPress(pc)
			t.conn.requestPaint()
		}
		return true
	case ggui.PointerDrag:
		if t.grabbed {
			if t.moved(pc) {
				t.reportMouse(input.MouseActionMotion, t.grabBtn, true, ev.Pos, t.dragMods, true)
			}
			return true
		}
		if t.selecting {
			t.lastDrag = pc
			t.conn.selectDrag(pc, t.dragMods.Alt)
			t.conn.requestPaint()
		}
		return true
	case ggui.PointerUp:
		if t.grabbed {
			t.grabbed = false
			t.reportMouse(input.MouseActionRelease, t.grabBtn, true, ev.Pos, ev.Mods, false)
			return true
		}
		if t.selecting {
			t.selecting = false
			if text := t.conn.selectRelease(pc); text != "" && t.Style().CopyOnSelect {
				ggui.CurrentClipboard().Write(text)
			}
		}
		return true
	case ggui.PointerCancel:
		if t.grabbed {
			t.grabbed = false
			t.reportMouse(input.MouseActionRelease, t.grabBtn, true, ev.Pos, ev.Mods, false)
			return true
		}
		if t.selecting {
			t.selecting = false
			t.conn.selectRelease(t.lastDrag)
			return true
		}
		return false
	case ggui.PointerMove:
		t.hoverLink(pc, ev.Mods)
		// Motion without a button is reported only in any-event mode, which
		// the encoder decides from the program's modes. A drag's moves come
		// as PointerDrag too, which reports them with the button held, so
		// they are not reported here as well, buttonless and first.
		if !t.grabbed && !t.selecting && t.conn.mouseReported() && t.moved(pc) {
			t.reportMouse(input.MouseActionMotion, input.MouseButtonUnknown, false, ev.Pos, ggui.Mods{}, false)
		}
		return false
	case ggui.PointerScroll:
		dy := t.scrollLines(ev)
		lines := t.turnLines(dy, time.Now())
		if lines == 0 {
			return true
		}
		if !ev.Mods.Shift && t.conn.mouseReported() {
			btn := input.MouseButtonFour // up
			n := lines
			if n < 0 {
				btn, n = input.MouseButtonFive, -n
			}
			mev, size := t.mouseEvent(input.MouseActionPress, btn, true, ev.Pos, ev.Mods)
			t.conn.mouseWheel(mev, size, n)
			return true
		}
		t.conn.wheel(lines)
		return true
	}
	return false
}

// scrollLines is the lines a scroll event turns: a trackpad's pixels by
// the cell's height, a wheel's notches wheelLines each.
func (t *View) scrollLines(ev ggui.PointerEvent) float64 {
	if ev.ScrollPixels && t.cellH > 0 {
		return ev.Scroll.Y / t.cellH
	}
	return ev.Scroll.Y * wheelLines
}

// A trackpad scrolls by pixels, a cell's worth over a few events, and the
// wheel's lines are counted from them. A scroll moves at its first event,
// though less than a line has turned, owing the rest of that line: waiting
// a line out made every scroll start a beat late. What is left of a scroll
// the other way, or one past wheelGap ago, is let go of, so it neither
// holds a new one back nor adds to it.
const wheelGap = 150 * time.Millisecond

// turnLines is the lines a scroll of dy at now turns, counted from those
// before it.
func (t *View) turnLines(dy float64, now time.Time) int {
	// The way it turns, by the last event's sign: the count left may be
	// below zero, the line owed for a scroll's first.
	fresh := now.Sub(t.wheelAt) > wheelGap || t.wheelDy*dy < 0
	t.wheelAt, t.wheelDy = now, dy
	if fresh {
		t.wheelAcc = 0
	}
	t.wheelAcc += dy
	lines := int(t.wheelAcc)
	if fresh && lines == 0 && dy != 0 {
		lines = int(math.Copysign(1, dy)) // at once, owing the rest of the line
	}
	t.wheelAcc -= float64(lines)
	return lines
}

// hoverLink underlines the link under the pointer while the keys that
// follow it are held.
func (t *View) hoverLink(pc pointerCell, mods ggui.Mods) {
	was := t.link
	switch {
	case t.onLink == nil || !linkMods(mods):
		t.link, t.probed = nil, [2]int{-1, -1}
	case was != nil && was.covers(pc.col, pc.row):
	case t.probed != [2]int{pc.col, pc.row}:
		t.probed = [2]int{pc.col, pc.row}
		t.link = nil
		if l, ok := t.conn.linkAt(pc.col, pc.row); ok {
			t.link = &l
		}
	}
	if (was == nil) != (t.link == nil) || was != nil && t.link != nil && *was != *t.link {
		t.conn.requestPaint()
	}
}

// moved reports whether the pointer entered another cell since the last
// report: the protocol has nothing finer.
func (t *View) moved(pc pointerCell) bool {
	if pc.col == t.lastCell[0] && pc.row == t.lastCell[1] {
		return false
	}
	t.lastCell = [2]int{pc.col, pc.row}
	return true
}

func (t *View) reportMouse(action input.MouseAction, btn input.MouseButton, hasButton bool, pos ggui.Point, mods ggui.Mods, anyPressed bool) bool {
	ev, size := t.mouseEvent(action, btn, hasButton, pos, mods)
	return t.conn.mouse(ev, size, anyPressed)
}

// mouseEvent is a mouse event at pos, in the terms the program's modes
// encode it in.
func (t *View) mouseEvent(action input.MouseAction, btn input.MouseButton, hasButton bool, pos ggui.Point, mods ggui.Mods) (input.MouseEvent, input.RenderSize) {
	x, cw := wholeCells(pos.X-t.origin.X, t.cellW)
	ev := input.MouseEvent{
		Action: action, Button: btn, HasButton: hasButton, Mods: keyMods(mods),
		X: float32(x + termPad), Y: float32(pos.Y - t.rect.Origin.Y),
	}
	size := input.RenderSize{
		ScreenWidth: uint32(t.rect.Size.W), ScreenHeight: uint32(t.rect.Size.H),
		CellWidth: uint32(cw), CellHeight: uint32(t.cellH),
		PaddingLeft: termPad, PaddingTop: termPad / 2,
	}
	return ev, size
}

// cellAt maps a window position onto the grid, clamped to it.
func (t *View) cellAt(p ggui.Point) pointerCell {
	x, y := p.X-t.origin.X, p.Y-t.origin.Y
	col, row := 0, 0
	if t.cellW > 0 && t.cellH > 0 {
		col = min(max(int(x/t.cellW), 0), max(t.cols-1, 0))
		row = min(max(int(y/t.cellH), 0), max(t.rows-1, 0))
	}
	xpos, cw := wholeCells(x, t.cellW)
	return pointerCell{col: col, row: row, xpos: xpos, ypos: y, cellW: cw, cols: t.cols, height: float64(t.rows) * t.cellH}
}

func mouseButton(b ggui.MouseButton) input.MouseButton {
	switch b {
	case ggui.MouseButtonRight:
		return input.MouseButtonRight
	case ggui.MouseButtonMiddle:
		return input.MouseButtonMiddle
	}
	return input.MouseButtonLeft
}

// Grid painting -----------------------------------------------------------------

// grid is the geometry and style one paint draws a screen with.
type grid struct {
	origin       ggui.Point
	cellW, cellH float64
	size         float64
	font         *ggui.Font
	pal          skin.Palette
	scale        float64 // device pixels per logical pixel
	runBuf       *[]byte
	memo         *paintMemo
}

// cellWidth is a cell as wide as the font's advance, rounded to whole device
// pixels as Ghostty does, so that every column starts on a pixel and fills
// in neighbouring cells meet. Glyphs are placed on the cells, not at the
// font's own advance, so a row does not drift from the grid.
func cellWidth(advance, scale float64) float64 {
	if advance <= 0 || scale <= 0 {
		return advance
	}
	return max(math.Round(advance*scale), 1) / scale
}

// cellRect is the rect of width cells at (col, row), its edges on device
// pixels. A cell's right edge is its neighbour's left, rounded the same
// way, so fills in adjacent cells meet without a seam or an overlap.
func (g grid) cellRect(col, row, width int) ggui.Rect {
	x0, x1 := g.snap(g.origin.X+float64(col)*g.cellW), g.snap(g.origin.X+float64(col+width)*g.cellW)
	y0, y1 := g.snap(g.origin.Y+float64(row)*g.cellH), g.snap(g.origin.Y+float64(row+1)*g.cellH)
	return ggui.Rect{Origin: ggui.Pt(x0, y0), Size: ggui.Sz(x1-x0, y1-y0)}
}

func (g grid) snap(v float64) float64 { return boxdraw.Snap(g.scale, v) }

// textTop is how far below a cell's top its text is drawn, centring the
// font's line in the cell.
func (g grid) textTop() float64 { return (g.cellH - g.size*1.2) / 2 }

// paint draws the screen: the images placed under everything, the cells'
// backgrounds, the images between those and the text, the text, and the
// images over it.
func (g grid) paint(dst *ggui.Canvas, f frameSnapshot) {
	g.paintImages(dst, f, gostty.KittyLayerBelowBg)
	g.paintBackgrounds(dst, f)
	g.paintImages(dst, f, gostty.KittyLayerBelowText)
	g.paintText(dst, f)
	g.paintImages(dst, f, gostty.KittyLayerAboveText)
}

// rowShows is whether a frame paints anything of a row, or of what its
// glyphs draw past it: one painted in part, for the rows output changed or
// a spinner beside the terminal, leaves the rest as they were.
func (g grid) rowShows(dst *ggui.Canvas, row, cols int) bool {
	return dst.Image == nil || dst.Shows(g.cellRect(0, row, cols).Grow(g.cellH/2))
}

func (g grid) paintBackgrounds(dst *ggui.Canvas, f frameSnapshot) {
	for row := 0; row < f.rows; row++ {
		base := row * f.cols
		if base+f.cols > len(f.cells) {
			break
		}
		if !g.rowShows(dst, row, f.cols) {
			continue
		}
		line := f.cells[base : base+f.cols]

		// Backgrounds in runs: a row is usually one colour.
		for start := 0; start < f.cols; {
			bg, def := g.background(line[start], f.colors)
			end := start + 1
			for end < f.cols {
				if b, _ := g.background(line[end], f.colors); b != bg {
					break
				}
				end++
			}
			if !def {
				dst.FillRect(g.cellRect(start, row, end-start), g.memo.color(bg))
			}
			start = end
		}
	}
}

func (g grid) paintText(dst *ggui.Canvas, f frameSnapshot) {
	for row := 0; row < f.rows; row++ {
		base := row * f.cols
		if base+f.cols > len(f.cells) {
			break
		}
		if !g.rowShows(dst, row, f.cols) {
			continue
		}
		line := f.cells[base : base+f.cols]

		// Glyphs in runs of one style. A run breaks at anything that is not
		// plain ASCII, which is drawn in its own cell so a wide character or
		// a fallback font's advance cannot push the rest of the row off grid.
		for start := 0; start < f.cols; {
			cell := line[start]
			if skipGlyph(cell) {
				start++
				continue
			}
			fg := g.foreground(cell, f.colors)
			rect := g.cellRect(start, row, 1)
			if f.clusters[base+start] != "" || cell.Codepoint > 0x7e {
				g.cellGlyph(dst, cell, f.clusters[base+start], rect, fg)
				g.decorate(dst, cell, start, row, fg)
				start++
				continue
			}
			end := start + 1
			for end < f.cols && sameRun(cell, line[end], f.clusters[base+end], fg, g.foreground(line[end], f.colors)) {
				end++
			}
			b := (*g.runBuf)[:0]
			for _, c := range line[start:end] {
				if c.Codepoint <= ' ' || c.Flags.Invisible {
					b = append(b, ' ')
				} else {
					b = append(b, byte(c.Codepoint)) // the run is ASCII
				}
			}
			*g.runBuf = b
			g.glyph(dst, g.memo.run(b), rect.Origin, fg, cell.Flags.Bold, cell.Flags.Italic)
			for i := start; i < end; i++ {
				g.decorate(dst, line[i], i, row, fg)
			}
			start = end
		}
	}
}

// sameRun reports whether next can be drawn in the same call as the run
// that cell started: plain ASCII, or a blank, in the same style.
func sameRun(cell, next gostty.RenderCell, cluster string, fg, nextFg color.RGBA) bool {
	if next.Codepoint > 0x7e || cluster != "" || next.Flags.Invisible {
		return false
	}
	if next.Codepoint <= ' ' {
		return true // a blank draws nothing, whatever its colour
	}
	return next.Flags.Bold == cell.Flags.Bold && next.Flags.Italic == cell.Flags.Italic && nextFg == fg &&
		next.Flags.Underline == cell.Flags.Underline && next.Flags.Strikethrough == cell.Flags.Strikethrough
}

// background is a cell's fill, and whether it is the default the widget
// already painted. A selected cell takes the selection colour.
func (g grid) background(c gostty.RenderCell, colors gostty.RenderColors) (color.RGBA, bool) {
	if c.Flags.Selected {
		return g.pal.Selection, false
	}
	if c.Bg == colors.Background {
		return g.pal.Surface0, true
	}
	return color.RGBA{R: c.Bg.R(), G: c.Bg.G(), B: c.Bg.B(), A: 0xff}, false
}

func (g grid) foreground(c gostty.RenderCell, colors gostty.RenderColors) color.RGBA {
	fg := g.pal.Fg
	if c.Fg != colors.Foreground {
		fg = color.RGBA{R: c.Fg.R(), G: c.Fg.G(), B: c.Fg.B(), A: 0xff}
	}
	if c.Flags.Faint {
		bg := g.pal.Surface0
		fg = color.RGBA{R: uint8((int(fg.R) + int(bg.R)) / 2), G: uint8((int(fg.G) + int(bg.G)) / 2), B: uint8((int(fg.B) + int(bg.B)) / 2), A: 0xff}
	}
	return fg
}

// cellGlyph draws one cell's character: as shapes if it is a box or block
// character, else as text, its grapheme cluster when it has one.
func (g grid) cellGlyph(dst *ggui.Canvas, c gostty.RenderCell, cluster string, rect ggui.Rect, fg color.RGBA) {
	if boxdraw.Draw(dst, c.Codepoint, rect, g.memo.color(fg)) {
		return
	}
	text := cluster
	if text == "" {
		text = g.memo.rune(c.Codepoint)
	}
	g.glyph(dst, text, rect.Origin, fg, c.Flags.Bold, c.Flags.Italic)
}

// glyph draws text from a cell's top-left in the mono face, a grapheme to a
// cell: bold along its weight axis, italic in the font's italic face where
// there is one.
func (g grid) glyph(dst *ggui.Canvas, s string, at ggui.Point, fg color.RGBA, bold, italic bool) {
	st := ggui.TextStyle{Font: g.font, Size: g.size, Color: g.memo.color(fg)}
	if italic {
		st.Italic = ggui.ItalicOn
	}
	if bold {
		st.Weight = ggui.WeightBold
	}
	dst.DrawTextCells(s, st, ggui.Pt(at.X, at.Y+g.textTop()), g.cellW)
}

func (g grid) decorate(dst *ggui.Canvas, c gostty.RenderCell, col, row int, fg color.RGBA) {
	width := 1
	if c.Flags.Wide == gostty.CellWidthWide {
		width = 2
	}
	r := g.cellRect(col, row, width)
	if c.Flags.Underline != gostty.UnderlineNone {
		dst.FillRect(ggui.Rect{Origin: ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-3), Size: ggui.Sz(r.Size.W, 1)}, g.memo.color(fg))
	}
	if c.Flags.Strikethrough {
		dst.FillRect(ggui.Rect{Origin: ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H/2), Size: ggui.Sz(r.Size.W, 1)}, g.memo.color(fg))
	}
}

// paintPreedit shows the IME's composition at the cursor: on a raised
// surface, underlined, so it reads as not yet sent.
func (g grid) paintPreedit(dst *ggui.Canvas, at ggui.Point, text string) {
	x := at.X
	for _, r := range text {
		w := g.cellW
		if n, err := gostty.CodepointWidth(r); err == nil && n == 2 {
			w *= 2
		}
		dst.FillRect(ggui.Rect{Origin: ggui.Pt(x, at.Y), Size: ggui.Sz(w, g.cellH)}, g.pal.Surface2)
		dst.DrawTextStyle(string(r), ggui.TextStyle{Font: g.font, Size: g.size, Color: g.pal.Fg}, ggui.Pt(x, at.Y+g.textTop()))
		dst.FillRect(ggui.Rect{Origin: ggui.Pt(x, at.Y+g.cellH-2), Size: ggui.Sz(w, 1)}, g.pal.Fg)
		x += w
	}
}

// skipGlyph reports a cell with nothing to draw: a blank, the spacer behind
// a wide character, hidden text, or a cell an image is placed by.
func skipGlyph(c gostty.RenderCell) bool {
	return c.Codepoint <= ' ' || c.Flags.Invisible || c.Codepoint == placeholder ||
		c.Flags.Wide == gostty.CellWidthSpacerTail || c.Flags.Wide == gostty.CellWidthSpacerHead
}

func strokeRect(dst *ggui.Canvas, r ggui.Rect, c color.Color) {
	x, y, w, h := r.Origin.X, r.Origin.Y, r.Size.W, r.Size.H
	dst.FillRect(ggui.Rect{Origin: ggui.Pt(x, y), Size: ggui.Sz(w, 1)}, c)
	dst.FillRect(ggui.Rect{Origin: ggui.Pt(x, y+h-1), Size: ggui.Sz(w, 1)}, c)
	dst.FillRect(ggui.Rect{Origin: ggui.Pt(x, y), Size: ggui.Sz(1, h)}, c)
	dst.FillRect(ggui.Rect{Origin: ggui.Pt(x+w-1, y), Size: ggui.Sz(1, h)}, c)
}

// paintMemo is what a terminal's paint keeps from paint to paint so as not
// to make it again for every cell: its colors boxed as color.Color, which
// a color.RGBA passed as one is each time, the text of its runs of ASCII,
// and its characters as strings. A screen paints mostly what it painted
// last time, so nearly every lookup finds what it needs. It belongs to the
// UI goroutine.
type paintMemo struct {
	lastRGBA  color.RGBA
	lastColor color.Color
	colors    map[color.RGBA]color.Color
	runs      map[string]string
	runes     map[rune]string
}

// mostMemoized is how many of each a paintMemo keeps before starting
// over: enough for a screen of runs, little next to the screen itself.
const mostMemoized = 4096

// color returns c boxed, boxing it only the first time.
func (m *paintMemo) color(c color.RGBA) color.Color {
	if m.lastColor != nil && c == m.lastRGBA {
		return m.lastColor
	}
	boxed, ok := m.colors[c]
	if !ok {
		if m.colors == nil || len(m.colors) >= mostMemoized {
			m.colors = make(map[color.RGBA]color.Color)
		}
		boxed = c
		m.colors[c] = boxed
	}
	m.lastRGBA, m.lastColor = c, boxed
	return boxed
}

// run returns b as a string, which the text caches may keep as a key, so
// it is never b's bytes: the same string as last time when b reads the same.
func (m *paintMemo) run(b []byte) string {
	if s, ok := m.runs[string(b)]; ok {
		return s
	}
	if m.runs == nil || len(m.runs) >= mostMemoized {
		m.runs = make(map[string]string)
	}
	s := string(b)
	m.runs[s] = s
	return s
}

// rune returns r as a string, made once.
func (m *paintMemo) rune(r rune) string {
	if s, ok := m.runes[r]; ok {
		return s
	}
	if m.runes == nil || len(m.runes) >= mostMemoized {
		m.runes = make(map[rune]string)
	}
	s := string(r)
	m.runes[r] = s
	return s
}

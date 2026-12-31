package termview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent/activity"
	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Conn is one attached session as the GUI sees it. The daemon streams
// raw PTY bytes; a terminal here parses them again, so the screen is drawn
// and input encoded locally, from the same modes the program set.
//
// The daemon's own terminal answers the program's queries, so replies from
// this one are discarded rather than written back a second time.
// StreamTap receives raw terminal PTY bytes for developer stream recording.
type StreamTap interface {
	WriteTap(p []byte)
	Close()
}

type Conn struct {
	id  string
	att SessionLink
	out *outbox // what goes to the session: input, sizes, colours

	mu        sync.Mutex // guards everything below, the terminal included
	vt        *gostty.Session
	state     *gostty.RenderState
	cells     []gostty.RenderCell
	clusters  []string
	dirtyRows []uint16
	// changed marks the rows output changed, and runs holds them as runs,
	// kept from output to output; see changedRowsLocked.
	changed  []bool
	runs     []rowRun
	hasFrame bool // cells and clusters hold a complete screen
	// held is set while the program draws its next screen inside a render
	// hold, synchronized output's, from heldSince; frame keeps showing last,
	// the screen it last copied, until the hold ends or renderHoldLimit
	// passes, so a screen sent in more than one piece is never shown half
	// drawn. holdTimer paints once the limit passes.
	held      bool
	heldSince time.Time
	holdTimer *time.Timer
	last      frameSnapshot
	// next is output held back from the terminal: the start of the
	// program's next screen, behind one it just finished; see
	// feedOutputLocked. nextTimer feeds it where no paint comes to.
	next      []byte
	nextTimer *time.Timer
	join      []byte // next and the output after it, fed together
	// unpainted lets go of cells and clusters once no view painted the
	// terminal for shownFor (see frame).
	unpainted *time.Timer
	// rest pauses the output once no view showed the terminal for
	// restAfter, nil for a session whose output costs nothing to follow.
	// showing is that a view does, and resting that the output is paused, so
	// that the title, the progress and the modes held here may be behind the
	// session's.
	rest             *time.Timer
	restAfter        time.Duration
	showing, resting bool
	// compressTimer runs the compression of the scrollback (see
	// termcompress.go). It is made, stopped, before the terminal is shared
	// and never replaced, as compressPass resets it without the lock.
	// compressSeen is ghostty's activity as of the last
	// pass, and compressUnsupported is set where the system cannot.
	compressTimer       *time.Timer
	compressSeen        uint64
	compressUnsupported bool
	title               string
	titleKnown          bool
	titleChanged        func() // immutable; posts UI work without acquiring mu
	exited              bool
	exitCode            int
	err                 error
	cols                uint16
	rows                uint16
	cellW, cellH        uint16 // a cell in device pixels, zero until a view paints it
	closed              bool   // vt and state are released; nothing may touch them
	opts                termOptions
	told                *skin.Palette   // the palette the daemon was last told
	viewFocused         bool            // the view has the keyboard
	windowAway          bool            // its window does not
	windowLeft          uint64          // how often it lost it; see View.settleWindow
	focusIn             bool            // what the program was last told of focus
	nodeOS              string          // the GOOS of the session's node, "" for unknown; see edit
	tap                 StreamTap       // records what it receives, for the developer option; nil for none
	gesture             *gostty.Gesture // click counting and drag selection
	dragging            bool
	search              *gostty.Search // the find bar's, for searched, while it is open
	searched            string

	// The daemon is told of a size once a burst of them settles, as a
	// sliding panel resizes the terminal every frame, so the program is
	// not made to redraw for each one. sentAt is when it was last told;
	// settle sends the latest size later.
	sentAt time.Time
	settle *time.Timer

	// wake asks the UI for a frame. Output arrives in bursts, so requests
	// are coalesced until the frame that drew them has run.
	wake    func()
	pending atomic.Bool
	// asked counts the paints asked for; overdue, when one asked has not
	// been painted for paintOverdue, asks for the window whole.
	asked   atomic.Uint64
	overdue atomic.Pointer[time.Timer]
	// repaint, once the window gives one, asks for the terminal's region
	// alone to be painted again; places are where (and in which window)
	// the views showing it last painted it, the latest last. A view whose
	// place could not be told has none.
	repaint  atomic.Pointer[func(ggui.Rect)]
	placesMu sync.Mutex
	places   []viewPlace
	// whole is that the paint pending was asked of all of the terminal,
	// not of the rows output changed alone.
	whole atomic.Bool
	// sizer is the view whose size the session takes, when more than one
	// shows it (under mu): two panes of different sizes, each telling the
	// session its own, would have the program redraw for one and then the
	// other without end. See resize.
	sizer *View

	progress activity.Progress // what the program says of its work
	// copied takes text the program puts on the clipboard, nil for nowhere.
	// It is set before read runs, and posts UI work without acquiring mu.
	copied func(text string)

	// unread is the bytes of mouse reports, the wheel's and the pointer's
	// moves, sent since the program last printed; wheelAt is when the
	// wheel's last went, and owed its turn not yet sent. See mouseWheel.
	unread  int
	wheelAt time.Time
	owed    owedWheel

	// The images the program placed, as the last frame found them, and the
	// textures they are drawn from; see termimages.go.
	placements []gostty.RenderImagePlacement
	images     []placedImage
	textures   map[uint32]*imageTexture
}

// restAfter is how long a terminal is shown nowhere before its output is
// paused: longer than going through a few tabs and back takes.
const restAfter = 30 * time.Second

// RestUnshown has the session's output paused while no view shows the
// terminal: for one of another node, whose output crosses the network. A
// terminal dialed and never shown rests too, as behind its session's chat.
func (t *Conn) RestUnshown() { t.restUnshown(restAfter) }

func (t *Conn) restUnshown(after time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rest == nil && !t.closed {
		t.rest = time.AfterFunc(after, t.restNow)
		t.restAfter = after
	}
}

// restNow pauses the output, unless a view shows the terminal by now.
func (t *Conn) restNow() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.exited || t.err != nil || t.resting || t.showing {
		return
	}
	t.resting = true
	t.out.sendPaused(true)
}

// shown has the output go on, as a view paints the terminal.
func (t *Conn) shown() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rest == nil || t.closed {
		return
	}
	t.showing = true
	t.rest.Stop()
	if t.resting {
		t.resting = false
		t.out.sendPaused(false)
	}
}

// Dial attaches to a session and starts reading its stream.
// goos is the system of the session's node, "" for one not known.
// tap, if not nil, records what it receives. copied takes what the program
// puts on the clipboard, as it does so, whether or not a view shows the
// terminal.
func Dial(ctx context.Context, c *client.Client, info *protocol.SessionInfo, goos string, tap StreamTap, wake func(), titleChanged func(), copied func(text string)) (*Conn, error) {
	att, err := c.AttachStream(ctx, &protocol.Attach{SessionId: info.GetId(), NodeId: info.GetNodeId(), Replay: true})
	if err != nil {
		return nil, err
	}
	t, err := open(info.GetId(), att, uint16(info.GetCols()), uint16(info.GetRows()), wake, titleChanged)
	if err != nil {
		_ = att.Close()
		return nil, err
	}
	t.nodeOS, t.tap, t.copied = goos, tap, copied
	go t.read()
	return t, nil
}

// New starts reading an attached link into a fresh terminal.
func New(id string, link SessionLink, cols, rows uint16, wake func(), titleChanged ...func()) (*Conn, error) {
	t, err := open(id, link, cols, rows, wake, titleChanged...)
	if err != nil {
		return nil, err
	}
	go t.read()
	return t, nil
}

// open is a fresh terminal on an attached link, which read is yet to
// follow.
func open(id string, link SessionLink, cols, rows uint16, wake func(), titleChanged ...func()) (*Conn, error) {
	cols, rows = max(cols, 2), max(rows, 2)
	vt, err := gostty.New(cols, rows,
		gostty.WithTerminalOptions(gostty.WithScrollbackMaxLines(10000)),
		gostty.WithStreamOptions(gostty.WithVersionReport("mako", "gui")),
	)
	if err != nil {
		return nil, err
	}
	state, err := gostty.NewRenderState()
	if err != nil {
		vt.Close()
		return nil, err
	}
	gesture := vt.Terminal().NewGesture()
	vt.AddGesture(gesture) // closed with the terminal, and before it
	_ = gesture.SetWordBoundaries(wordBoundaries)
	// One click places the anchor a drag grows from, two select a word,
	// three the line.
	gesture.SetBehaviors(gostty.GestureBehaviorCell, gostty.GestureBehaviorWord, gostty.GestureBehaviorLine)
	t := &Conn{id: id, att: link, vt: vt, state: state, gesture: gesture, cols: cols, rows: rows, wake: wake}
	t.out = newOutbox(link, t.sendFailed)
	t.compressTimer = time.AfterFunc(time.Hour, t.compressPass)
	t.compressTimer.Stop()
	liveTerms.Store(t, struct{}{})
	if len(titleChanged) > 0 {
		t.titleChanged = titleChanged[0]
	}
	// A program that selects text itself, as claude does with the mouse,
	// copies it with OSC 52, as the daemon does what an agent's hook copies.
	// It is handed over at once, not when the terminal is next painted: the
	// tab may be hidden, and by the time it is shown the clipboard may hold
	// what the user copied since. One asking to read the clipboard is
	// refused.
	vt.Stream().OnClipboardWriteRequest(func(req *gostty.ClipboardRequest) {
		if text, ok := clipboardText(req); ok && t.copied != nil {
			t.copied(text)
		}
		req.Allow(false)
	})
	t.mu.Lock()
	t.applyOptionsLocked(defaultTermOptions())
	t.mu.Unlock()
	return t, nil
}

// termOptions are the settings a terminal takes from the window: its
// colours, how much it remembers, and the cursor shown until a program asks
// for another.
type termOptions struct {
	palette     skin.Palette
	scrollback  int
	cursorStyle gostty.CursorStyle
	cursorBlink bool
}

func defaultTermOptions() termOptions {
	return termOptionsFor(defaultStyle(), skin.Dark)
}

func termOptionsFor(p Style, pal skin.Palette) termOptions {
	style := gostty.CursorStyleBlock
	switch p.CursorStyle {
	case "bar":
		style = gostty.CursorStyleBar
	case "underline":
		style = gostty.CursorStyleUnderline
	}
	return termOptions{palette: pal, scrollback: p.Scrollback, cursorStyle: style, cursorBlink: p.CursorBlink}
}

// configure applies options that changed since the last call. It runs on
// every paint, so it is cheap when nothing did.
func (t *Conn) configure(o termOptions) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	if o != t.opts {
		t.applyOptionsLocked(o)
	}
	tell := t.told == nil || *t.told != o.palette
	if tell {
		told := o.palette
		t.told = &told
	}
	t.mu.Unlock()
	if tell {
		// The daemon's terminal answers the program's questions, so it
		// must know the colours this one draws with.
		t.out.sendColors(terminalColors(o.palette))
	}
}

// terminalColors are a palette's terminal colours as the daemon takes them.
func terminalColors(p skin.Palette) *protocol.TerminalColors {
	return &protocol.TerminalColors{
		Foreground: rgbOf(p.Fg), Background: rgbOf(p.Surface0),
		Palette: p.ANSI[:], Dark: p.Dark,
	}
}

func rgbOf(c color.RGBA) uint32 { return uint32(c.R)<<16 | uint32(c.G)<<8 | uint32(c.B) }

func (t *Conn) applyOptionsLocked(o termOptions) {
	vt := t.vt.Terminal()
	if o.palette != t.opts.palette {
		applyPalette(vt, o.palette)
		// A cell keeps the palette index it was written with, but nothing on
		// screen changed, so the old render state would hand back the colours
		// it resolved before. A fresh one resolves them again.
		if fresh, err := gostty.NewRenderState(); err == nil {
			_ = t.state.Close()
			t.state = fresh
			t.hasFrame = false
		}
	}
	vt.SetScrollbackMaxLines(uint(o.scrollback))
	vt.SetDefaultCursorStyle(o.cursorStyle)
	vt.SetDefaultCursorBlink(o.cursorBlink)
	t.opts = o
}

// wordBoundaries end a word for double-click selection.
var wordBoundaries = []rune{
	0, ' ', '\t', '\'', '"', '`', '|', ':', ';', ',',
	'(', ')', '[', ']', '{', '}', '<', '>', '$', '│',
}

// read feeds the stream into the terminal until the session ends or the
// attachment is closed.
func (t *Conn) read() {
	defer t.requestPaint()
	for {
		ev, err := t.att.Recv()
		if err != nil {
			t.mu.Lock()
			if !t.exited && t.err == nil {
				t.err = err
			}
			t.mu.Unlock()
			return
		}
		switch ev.Kind {
		case protocol.EventSnapshot:
			snap := ev.Snapshot
			t.mu.Lock()
			if t.closed {
				t.mu.Unlock()
				return
			}
			// A snapshot replaces whatever this terminal held; it is the
			// daemon's screen at the moment of attach. The screen text
			// follows as output frames.
			t.vt.Terminal().FullReset()
			t.next = t.next[:0] // of the screen replaced
			t.holdLocked(false, time.Time{})
			opts := t.opts
			t.opts = termOptions{}
			t.applyOptionsLocked(opts)
			cols, rows := uint16(max(snap.GetCols(), 2)), uint16(max(snap.GetRows(), 2))
			_ = t.vt.Terminal().ResizeCells(cols, rows, uint32(t.cellW), uint32(t.cellH))
			t.cols, t.rows = cols, rows
			t.setTitleLocked(snap.GetTitle())
			t.progress.Restore(snap.GetProgress(), time.Now())
			t.hasFrame = false
			t.mu.Unlock()
			t.wakeShown()
		case protocol.EventOutput:
			t.mu.Lock()
			t.feedOutputLocked(ev.Data)
			owed := t.wheelLocked()
			tap := t.tap
			t.mu.Unlock()
			if tap != nil {
				tap.WriteTap(ev.Data)
			}
			if len(owed) > 0 {
				t.write(owed) // what the wheel turned while the program was busy
			}
			t.paintOutput()
			continue
		case protocol.EventExited:
			t.mu.Lock()
			t.exited, t.exitCode = true, ev.ExitCode
			t.mu.Unlock()
			return
		case protocol.EventError:
			t.mu.Lock()
			t.err = errors.New(ev.Err)
			t.mu.Unlock()
			return
		}
		t.requestPaint()
	}
}

func (t *Conn) feedLocked(p []byte) {
	if t.closed {
		return
	}
	_, _ = t.vt.Write(p)
	t.fedLocked()
}

// fedLocked takes in what feeding the terminal did: the replies it made,
// to discard, and its events.
func (t *Conn) fedLocked() {
	if t.closed {
		return
	}
	t.unread = 0
	stream := t.vt.Stream()
	_ = stream.WriteReplies(io.Discard)
	now := time.Now()
	for ev, err := range stream.EventValues() {
		if err != nil {
			break
		}
		if ev.Kind == gostty.StreamEventTitleChanged {
			t.setTitleLocked(ev.Title)
		}
		busy, known := t.progress.Busy(now), t.progress.Known()
		t.progress.Report(ev, now)
		if busy != t.progress.Busy(now) || known != t.progress.Known() {
			// What the windows show of the session's work, the sidebar's
			// dot say, changed: they are all asked, as a hidden terminal
			// may have an outstanding paint forever. A report that changes
			// nothing, a spinner's, wakes nothing.
			t.wake()
		}
		if ev.Kind == gostty.StreamEventRenderHold {
			t.holdLocked(ev.Held, now)
		}
	}
	t.noteCompressionLocked()
}

// A program that draws screen after screen, each in a render hold, as
// Claude Code does while it scrolls, begins the next in the same piece of
// output that ends the last: fed whole, the terminal is always amid one
// when it is painted, and the last screen stays up until the program
// stops, then jumps. So output is fed through the end of the last hold it
// ends, the parser saying where (FeedThroughHoldEnd), and what follows
// waits, in next, for the screen to be painted, for more output or for
// paintOverdue to pass, whichever comes first. A paint may never come, the
// terminal's tab or its window being hidden, and what waits may be more
// than a screen: the title, or that the work is done.

// holdEnd is how a hold ends, looked for only to tell whether another
// may end further on; the parser says where one does.
var holdEnd = []byte("\x1b[?2026l")

// feedOutputLocked feeds the program's output p through the end of the
// last render hold it ends, holding back the rest.
func (t *Conn) feedOutputLocked(p []byte) {
	if len(t.next) > 0 {
		t.join = append(append(t.join[:0], t.next...), p...)
		t.next = t.next[:0]
		p = t.join
	}
	if t.closed {
		return
	}
	stream := t.vt.Stream()
	for len(p) > 0 {
		n := int(stream.FeedThroughHoldEnd(p))
		p = p[n:]
		if !bytes.Contains(p, holdEnd) {
			break
		}
	}
	if len(p) > 0 {
		t.next = append(t.next, p...)
		if t.nextTimer == nil {
			t.nextTimer = time.AfterFunc(paintOverdue, t.feedOverdue)
		} else {
			t.nextTimer.Reset(paintOverdue)
		}
	}
	t.fedLocked()
}

// feedOverdue feeds what feedOutputLocked held back for a paint that did
// not come.
func (t *Conn) feedOverdue() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		t.feedNextLocked()
	}
}

// feedNextLocked feeds what feedOutputLocked held back, once the screen
// before it is painted, or its paint overdue.
func (t *Conn) feedNextLocked() {
	if len(t.next) == 0 {
		return
	}
	t.join = append(t.join[:0], t.next...)
	t.next = t.next[:0]
	t.feedOutputLocked(t.join)
	t.paintOutputLocked()
}

// renderHoldLimit is how long a render hold may keep the last screen
// shown: a program that never ends one is drawn regardless after it.
const renderHoldLimit = time.Second

// holdLocked starts or ends a render hold.
func (t *Conn) holdLocked(held bool, now time.Time) {
	if held == t.held {
		return
	}
	t.held = held
	if !held {
		if t.holdTimer != nil {
			t.holdTimer.Stop()
		}
		return
	}
	t.heldSince = now
	if t.holdTimer == nil {
		t.holdTimer = time.AfterFunc(renderHoldLimit, t.wakeShown)
	} else {
		t.holdTimer.Reset(renderHoldLimit)
	}
}

// holdingLocked reports whether a render hold keeps the last screen shown.
// One past renderHoldLimit does not: the screen shows as it is drawn, until
// the program ends the hold.
func (t *Conn) holdingLocked() bool {
	return t.held && time.Since(t.heldSince) < renderHoldLimit
}

// Title notifications are independent of paint coalescing: hidden tabs may
// never paint but must still update their labels.
func (t *Conn) setTitleLocked(title string) {
	changed := !t.titleKnown || t.title != title
	t.title, t.titleKnown = title, true
	if changed && t.titleChanged != nil {
		t.titleChanged()
	}
}

// requestPaint asks for the terminal to be painted again: where the views
// showing it last painted it, and only there, when their windows can do
// that; else the windows whole.
func (t *Conn) requestPaint() {
	if was := t.pending.Swap(true); t.whole.Swap(true) && was {
		return
	}
	places := t.placesNow()
	repaint := t.repaint.Load()
	if !reachable(places, repaint) {
		t.wake()
		return
	}
	for _, at := range places {
		if at.win != nil {
			at.win.RepaintRect(at.rect)
		} else {
			(*repaint)(at.rect)
		}
	}
	t.watchPaint()
}

// reachable reports whether every place can be asked to paint again in
// part: by its window, or by the repaint callback.
func reachable(places []viewPlace, repaint *func(ggui.Rect)) bool {
	if len(places) == 0 {
		return false
	}
	for _, at := range places {
		if at.win == nil && repaint == nil {
			return false
		}
	}
	return true
}

// wakeShown asks for the windows showing the terminal to be painted whole,
// for a change of all of it, a new screen say; every window when which
// they are cannot be told.
func (t *Conn) wakeShown() {
	places := t.placesNow()
	if len(places) == 0 || slices.ContainsFunc(places, func(at viewPlace) bool { return at.win == nil }) {
		t.wake()
		return
	}
	for _, at := range places {
		at.win.Repaint()
	}
}

// viewPlace is where a view last painted the terminal: the window, nil
// when the view paints off screen, the rectangle in it, and its rows.
type viewPlace struct {
	view *View
	win  *ggui.Window
	rect ggui.Rect
	rows termRows
}

// termRows is where a view painted a terminal's rows: the top of the
// first in the window, and how tall each is, zero when not known.
type termRows struct{ top, height float64 }

// placesNow is a copy of where the views last painted the terminal.
func (t *Conn) placesNow() []viewPlace {
	t.placesMu.Lock()
	defer t.placesMu.Unlock()
	return slices.Clone(t.places)
}

// paintOutput asks for what output changed to be painted again: the runs
// of rows it wrote and those the cursor left and came to, when they are
// few and the views' places for them are known, so that an agent's spinner
// turning at the foot of a terminal that fills the window, and the line it
// writes at the top, do not have the window painted whole; else all of the
// terminal, as requestPaint does. Inside a render hold it asks for nothing,
// as a paint would show the last screen again: the rows the hold changed
// are asked for with the output that ends it, or all by holdTimer.
func (t *Conn) paintOutput() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.paintOutputLocked()
}

func (t *Conn) paintOutputLocked() {
	if t.holdingLocked() {
		return
	}
	repaint, places := t.repaint.Load(), t.placesNow()
	if !reachable(places, repaint) || t.pending.Load() && t.whole.Load() ||
		slices.ContainsFunc(places, func(at viewPlace) bool { return at.rows.height <= 0 }) {
		t.requestPaint()
		return
	}
	runs, ok := t.changedRowsLocked()
	if !ok {
		t.requestPaint()
		return
	}
	bands := make([]ggui.Rect, 0, len(places)*len(runs))
	for _, at := range places {
		for _, run := range runs {
			// A row more each way, for what a glyph draws past its cell.
			top := at.rows.top + float64(run.first-1)*at.rows.height
			band := ggui.Rct(ggui.Pt(at.rect.Origin.X, top), ggui.Sz(at.rect.Size.W, float64(run.last-run.first+3)*at.rows.height)).Intersect(at.rect)
			if band.Empty() {
				t.requestPaint()
				return
			}
			bands = append(bands, band)
		}
	}
	was := t.pending.Swap(true)
	for i, at := range places {
		for _, band := range bands[i*len(runs) : (i+1)*len(runs)] {
			if at.win != nil {
				at.win.RepaintRect(band)
			} else {
				(*repaint)(band)
			}
		}
	}
	if !was {
		t.watchPaint()
	}
}

// changedRowsLocked is the runs of rows of the screen that differ from the
// copy last painted, and false when that cannot be told by rows or they
// are half the screen: nothing painted yet, images, a scroll, the colours
// changed. The runs are t's, until the next call.
func (t *Conn) changedRowsLocked() (runs []rowRun, ok bool) {
	if t.closed || !t.hasFrame || t.exited || t.err != nil || len(t.placements) > 0 {
		return nil, false
	}
	if t.state.Update(t.vt.Terminal()) != nil {
		return nil, false
	}
	cols, rows := int(t.state.Cols()), int(t.state.Rows())
	if cols != t.last.cols || rows != t.last.rows || t.state.Colors() != t.last.colors {
		return nil, false
	}
	if cap(t.changed) < rows {
		t.changed = make([]bool, rows)
	}
	changed := t.changed[:rows]
	clear(changed)
	note := func(y int) {
		if y >= 0 && y < rows {
			changed[y] = true
		}
	}
	switch t.state.Dirty() {
	case gostty.RenderDirtyClean:
	case gostty.RenderDirtyPartial:
		if cap(t.dirtyRows) < rows {
			t.dirtyRows = make([]uint16, rows)
		}
		dst := t.dirtyRows[:rows]
		n, err := t.state.DirtyRows(dst)
		if err != nil {
			return nil, false
		}
		for _, y := range dst[:n] {
			note(int(y))
		}
	default:
		return nil, false
	}
	if c := t.state.Cursor(); c != t.last.cursor {
		note(int(c.Y))
		note(int(t.last.cursor.Y))
	}
	t.runs = rowRuns(t.runs[:0], changed)
	if len(t.runs) == 0 || paintedRows(t.runs)*2 >= rows {
		return nil, false
	}
	return t.runs, true
}

// rowRun is rows first to last of a screen, both painted.
type rowRun struct{ first, last int }

// runGap is how many unchanged rows a run takes in rather than end: a
// band is painted a row past its run each way, so runs this close would
// paint what lies between them anyway, and as two.
const runGap = 2

// mostRuns is how many runs of rows output asks a window to paint; past
// it the runs nearest each other are joined.
const mostRuns = 4

// rowRuns appends to runs the runs of the rows changed marks, joining those
// within runGap of each other, and, while more than mostRuns are left,
// the two with the fewest rows between them.
func rowRuns(runs []rowRun, changed []bool) []rowRun {
	for y, c := range changed {
		if !c {
			continue
		}
		if n := len(runs); n > 0 && y-runs[n-1].last-1 <= runGap {
			runs[n-1].last = y
		} else {
			runs = append(runs, rowRun{y, y})
		}
	}
	for len(runs) > mostRuns {
		k := 0
		for i := 1; i < len(runs)-1; i++ {
			if runs[i+1].first-runs[i].last < runs[k+1].first-runs[k].last {
				k = i
			}
		}
		runs[k].last = runs[k+1].last
		runs = slices.Delete(runs, k+1, k+2)
	}
	return runs
}

// paintedRows is how many rows runs paint.
func paintedRows(runs []rowRun) int {
	n := 0
	for _, r := range runs {
		n += r.last - r.first + 1
	}
	return n
}

const paintOverdue = 250 * time.Millisecond

// watchPaint makes sure the paint just asked for of the terminal's region
// comes. It may not: the region is where a view last painted the
// terminal, and a view elsewhere, or none, may show it now. Until a paint
// copies the screen, every later output only waits on it, and the
// terminal would show nothing new, the keys typed included, until
// something painted the window whole, as a resize does.
func (t *Conn) watchPaint() {
	n := t.asked.Add(1)
	check := func() {
		if t.pending.Load() && t.asked.Load() == n {
			t.wake()
		}
	}
	timer := time.AfterFunc(paintOverdue, check)
	if old := t.overdue.Swap(timer); old != nil {
		old.Stop()
	}
}

// painted notes where a view painted the terminal, in the window, or that
// it cannot be told.
func (t *Conn) painted(at ggui.Rect, known bool) {
	t.setPaintedAt(nil, nil, at, known)
}

// setPaintedAt notes where view v painted the terminal, in window win, or
// that it cannot be told, which forgets its place.
func (t *Conn) setPaintedAt(v *View, win *ggui.Window, at ggui.Rect, known bool) {
	t.placesMu.Lock()
	defer t.placesMu.Unlock()
	i := slices.IndexFunc(t.places, func(p viewPlace) bool { return p.view == v })
	if !known {
		if i >= 0 {
			t.places = slices.Delete(t.places, i, i+1)
		}
		return
	}
	place := viewPlace{view: v, win: win, rect: at}
	if i >= 0 {
		place.rows = t.places[i].rows
		if i == len(t.places)-1 {
			t.places[i] = place
			return
		}
		t.places = slices.Delete(t.places, i, i+1)
	}
	t.places = append(t.places, place)
}

// PaintedWindow returns the window that most recently painted the terminal at
// a known window rectangle, or nil when unpainted or painted offscreen.
func (t *Conn) PaintedWindow() *ggui.Window {
	t.placesMu.Lock()
	defer t.placesMu.Unlock()
	if n := len(t.places); n > 0 {
		return t.places[n-1].win
	}
	return nil
}

// paintedRows notes where a view painted the terminal's rows, in the
// window: the top of the first and the height of each, none when that
// cannot be told.
func (t *Conn) paintedRows(top, height float64, known bool) {
	t.setPaintedRows(nil, top, height, known)
}

func (t *Conn) setPaintedRows(v *View, top, height float64, known bool) {
	t.placesMu.Lock()
	defer t.placesMu.Unlock()
	i := slices.IndexFunc(t.places, func(p viewPlace) bool { return p.view == v })
	switch {
	case i < 0:
	case !known || height <= 0:
		t.places[i].rows = termRows{}
	default:
		t.places[i].rows = termRows{top, height}
	}
}

// forgetView forgets where v painted the terminal, and lets go of the
// session's size if v held it: v is no longer shown.
func (t *Conn) forgetView(v *View) {
	t.setPaintedAt(v, nil, ggui.Rect{}, false)
	t.mu.Lock()
	if t.rest != nil && !t.closed && len(t.placesNow()) == 0 {
		t.showing = false
		t.rest.Reset(t.restAfter)
	}
	released := t.sizer == v
	if released {
		t.sizer = nil
	}
	t.mu.Unlock()
	if released {
		t.wake() // another view showing it may take the size
	}
}

// frame copies the screen for one paint. It runs on the UI goroutine.
func (t *Conn) Frame() (frameSnapshot, error) {
	t.pending.Store(false)
	t.whole.Store(false)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return frameSnapshot{}, errors.New("detached")
	}
	// Inside a render hold the screen is half drawn: the last one shows.
	if t.holdingLocked() && t.hasFrame && !t.exited {
		t.feedNextLocked()
		return t.last, nil
	}
	if err := t.state.Update(t.vt.Terminal()); err != nil {
		return frameSnapshot{}, err
	}
	if t.unpainted == nil {
		t.unpainted = time.AfterFunc(shownFor, t.forgetFrame)
	} else {
		t.unpainted.Reset(shownFor)
	}
	cols, rows := int(t.state.Cols()), int(t.state.Rows())
	n := cols * rows
	if len(t.cells) != n {
		// Fresh, not regrown in place: a copy handed out before, at the old
		// size, keeps the cells it was made of.
		t.cells = make([]gostty.RenderCell, n)
		t.clusters = make([]string, n)
		t.hasFrame = false
	}

	// Only what changed since the last paint is copied out of the native
	// state: a frame drawn for a cursor blink or an animation need not touch
	// it at all.
	dirty := t.state.Dirty()
	full := !t.hasFrame || dirty == gostty.RenderDirtyFull
	if !full && dirty == gostty.RenderDirtyPartial {
		if cap(t.dirtyRows) < rows {
			t.dirtyRows = make([]uint16, rows)
		}
		dst := t.dirtyRows[:rows]
		count, err := t.state.DirtyRows(dst)
		if err != nil {
			return frameSnapshot{}, err
		}
		changed := int(count)
		// Copying the whole screen is cheaper than many row copies.
		full = changed*2 >= rows
		if !full {
			for _, y := range dst[:changed] {
				if int(y) >= rows {
					continue
				}
				row := t.cells[int(y)*cols : (int(y)+1)*cols]
				if _, err := t.state.RowCells(y, row); err != nil {
					return frameSnapshot{}, err
				}
				t.refreshClustersLocked(int(y), int(y)+1, cols)
			}
		}
	}
	if full {
		if _, err := t.state.Cells(t.cells); err != nil {
			return frameSnapshot{}, err
		}
		t.refreshClustersLocked(0, rows, cols)
	}
	t.hasFrame = true
	t.state.Clean()
	// A scroll or a search shown may have restored pages.
	t.noteCompressionLocked()
	colors, cursor := t.state.Colors(), t.state.Cursor()
	t.updatePlacementsLocked()
	t.last = frameSnapshot{
		cells:    t.cells,
		clusters: t.clusters,
		cols:     cols,
		rows:     rows,
		colors:   colors,
		cursor:   cursor,
		exited:   t.exited,
		exitCode: t.exitCode,
		err:      t.err,
		images:   t.images,
		cellPxW:  t.cellW,
		cellPxH:  t.cellH,
	}
	t.feedNextLocked() // the screen copied, what follows it
	return t.last, nil
}

// lastFrame is the screen as the last paint copied it, false when there is
// none to paint from.
func (t *Conn) lastFrame() (frameSnapshot, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last, !t.closed && t.hasFrame && t.last.cols > 0
}

// shownFor is how long a terminal keeps a copy of its screen after a view
// last painted it: every session's terminal is followed, and a screen of
// 300 by 80 cells is 900 KB of cells and their clusters, which only the
// one shown needs. The native state keeps the screen, and the next paint
// copies all of it again.
const shownFor = 30 * time.Second

// forgetFrame lets go of the copy of the screen, for a terminal no view
// painted for shownFor.
func (t *Conn) forgetFrame() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cells, t.clusters, t.dirtyRows, t.hasFrame = nil, nil, nil, false
	t.last = frameSnapshot{}
	t.placements, t.images = nil, nil
	// ghostty's copy of the cells the state hands them through, as large.
	t.state.ReleaseScratch()
}

// refreshClustersLocked rebuilds the grapheme clusters of rows [y0, y1) from
// the cells already copied for them.
func (t *Conn) refreshClustersLocked(y0, y1, cols int) {
	if cols <= 0 {
		return
	}
	var buf [32]rune
	for y := y0; y < y1; y++ {
		base := y * cols
		for x := range cols {
			i := base + x
			cell := t.cells[i]
			t.clusters[i] = ""
			if !cell.Flags.HasGrapheme || cell.Codepoint <= ' ' {
				continue
			}
			if k, err := t.state.Graphemes(uint16(x), uint16(y), buf[:]); err == nil && k > 1 {
				t.clusters[i] = string(buf[:min(k, uint(len(buf)))])
			}
		}
	}
}

// resize follows view v's size, cols by rows of cells cellW by cellH
// device pixels: the local terminal at once, the session PTY by a message
// to the daemon. A terminal has one size, and more than one view may show
// it, in two panes or windows: the size is the sizer's, the view that last
// had the keyboard or, before any did, the first to paint it, until it is
// no longer shown (see Release). The others show the screen at that size.
func (t *Conn) resize(v *View, cols, rows, cellW, cellH uint16) {
	cols, rows = max(cols, 2), max(rows, 2)
	t.mu.Lock()
	if t.sizer == nil {
		t.sizer = v
	}
	if t.closed || t.sizer != v || (cols == t.cols && rows == t.rows && cellW == t.cellW && cellH == t.cellH) {
		t.mu.Unlock()
		return
	}
	t.cols, t.rows, t.cellW, t.cellH = cols, rows, cellW, cellH
	_ = t.vt.Terminal().ResizeCells(cols, rows, uint32(cellW), uint32(cellH))
	// A resize through the terminal ends a hold the stream does not know of.
	t.holdLocked(false, time.Time{})
	live := !t.exited && t.err == nil
	now := time.Now()
	send := live && t.settle == nil && now.Sub(t.sentAt) >= resizeSettle
	if send {
		t.sentAt = now
	} else if live && t.settle == nil {
		t.settle = time.AfterFunc(resizeSettle, t.sendSize)
	}
	t.mu.Unlock()
	if send {
		t.out.sendSize(cols, rows, cellW, cellH)
	}
}

// claimSize makes v the view whose size the terminal takes; its next
// paint sizes it.
func (t *Conn) claimSize(v *View) {
	t.mu.Lock()
	t.sizer = v
	t.mu.Unlock()
}

// resizeSettle is how long the size must hold before the daemon hears of
// it again.
const resizeSettle = 120 * time.Millisecond

// sendSize tells the daemon the size the terminal settled on.
func (t *Conn) sendSize() {
	t.mu.Lock()
	t.settle = nil
	t.sentAt = time.Now()
	cols, rows, cellW, cellH := t.cols, t.rows, t.cellW, t.cellH
	live := !t.closed && !t.exited && t.err == nil
	t.mu.Unlock()
	if live {
		t.out.sendSize(cols, rows, cellW, cellH)
	}
}

// key encodes one key event with the terminal's current modes and sends it.
func (t *Conn) key(ev input.KeyEvent, text string) error {
	var buf frameBuffer
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return errDetached
	}
	var err error
	if seq, ok := consoleKey(ev, t.nodeOS, kitty.Flags(t.vt.Terminal())); ok {
		buf = append(buf, seq...)
	} else {
		err = input.EncodeKey(&buf, t.vt.Terminal(), ev, text)
	}
	if err == nil && len(buf) > 0 {
		// Typing snaps the viewport back to the bottom, as every terminal does.
		t.vt.Terminal().ScrollViewport(gostty.ScrollViewportBottom())
	}
	t.mu.Unlock()
	if err != nil {
		return err
	}
	if len(buf) > 0 {
		return t.Send(buf)
	}
	return nil
}

// consoleKey is ev as a Windows console's own key event, for a session on
// goos "windows" whose program asked for no Kitty keys, and whether it is
// one. A Windows console makes key events of the bytes typed into it, and
// no byte a terminal sends for Enter carries its modifiers: Shift+Enter,
// which Codex takes as a new line, would arrive as Enter and submit. The
// console reads a key event whole in win32-input-mode's form,
// ESC [ Vk ; Sc ; Uc ; Kd ; Cs ; Rc _, which keeps them. A release goes
// with its press, so one sent alone is none.
func consoleKey(ev input.KeyEvent, goos string, flags kitty.KeyFlags) (string, bool) {
	m := ev.Mods
	if goos != "windows" || flags != 0 || ev.Key != input.KeyEnter || !(m.Shift || m.Ctrl || m.Alt) {
		return "", false
	}
	if ev.Action == input.KeyActionRelease {
		return "", true
	}
	const (
		vkReturn, scReturn = 13, 28
		shiftPressed       = 0x10
		leftCtrlPressed    = 0x08
		leftAltPressed     = 0x02
	)
	state := 0
	if m.Shift {
		state |= shiftPressed
	}
	if m.Ctrl {
		state |= leftCtrlPressed
	}
	if m.Alt {
		state |= leftAltPressed
	}
	key := func(down int) string {
		return fmt.Sprintf("\x1b[%d;%d;%d;%d;%d;1_", vkReturn, scReturn, '\r', down, state)
	}
	return key(1) + key(0), true
}

// keyFlags are the Kitty keyboard flags the program set.
func (t *Conn) keyFlags() kitty.KeyFlags {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0
	}
	return kitty.Flags(t.vt.Terminal())
}

// runsLines reports whether text pasted would run line by line, as if
// typed: it breaks lines, and the program did not ask for bracketed
// pastes, which a shell holds until Enter.
func (t *Conn) RunsLines(text string) bool {
	if !strings.ContainsAny(text, "\r\n") {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.closed && !t.vt.Terminal().ModeEnabled(gostty.ModeBracketedPaste)
}

// Paste sends text the way the program asked for it: bracketed when it
// enabled bracketed paste, plain otherwise, its line breaks and all, as a
// paste from the clipboard or the composer's lines. Only a paste's own end
// marker, which would let the rest run as if typed, is refused.
func (t *Conn) Paste(text string) error {
	if text == "" {
		return nil
	}
	if strings.Contains(text, "\x1b[201~") {
		return errors.New("paste contains bracketed paste end marker")
	}
	var buf frameBuffer
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return errDetached
	}
	err := input.EncodePaste(&buf, t.vt.Terminal(), []byte(text))
	t.mu.Unlock()
	if err != nil {
		return err
	}
	return t.Send(buf)
}

// SendText writes text followed by Enter, as the composer does, its line
// breaks in it.
func (t *Conn) SendText(text string) error {
	if err := t.Paste(text); err != nil {
		return err
	}
	return t.key(input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyEnter}, "")
}

// enter is Enter as the program asked for keys, nil once closed.
func (t *Conn) Enter() []byte {
	var buf frameBuffer
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.resting || input.EncodeKey(&buf, t.vt.Terminal(), input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyEnter}, "") != nil {
		return nil
	}
	t.vt.Terminal().ScrollViewport(gostty.ScrollViewportBottom())
	return buf
}

// wheel scrolls the scrollback, or on the alternate screen, where there is
// none, sends the arrows a pager understands.
func (t *Conn) wheel(lines int) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	alt := t.vt.Terminal().ActiveScreenKey() == gostty.ScreenKeyAlternate
	if !alt {
		t.vt.Terminal().ScrollViewport(gostty.ScrollViewportDelta(-lines))
	}
	t.mu.Unlock()
	if !alt {
		t.requestPaint()
		return
	}
	key := input.KeyArrowUp
	if lines < 0 {
		key, lines = input.KeyArrowDown, -lines
	}
	for range lines {
		t.key(input.KeyEvent{Action: input.KeyActionPress, Key: key}, "")
	}
}

// Send sends the user's input p to the program, ending a turn of the
// wheel still owed.
func (t *Conn) Send(p []byte) error {
	t.mu.Lock()
	t.owed = owedWheel{} // the user did something else: the turn is over
	t.mu.Unlock()
	return t.write(p)
}

// write sends p to the program as it is. It queues p and returns at
// once: what fails to go later fails the terminal (see sendFailed). A
// stream already known broken, its reader or a send having found it so,
// refuses p at once, so a caller can send it another way.
func (t *Conn) write(p []byte) error {
	t.mu.Lock()
	closed, err := t.closed, t.err
	t.mu.Unlock()
	switch {
	case closed:
		return errDetached
	case err != nil:
		return err
	}
	return t.out.sendInput(p)
}

// sendFailed takes in that the stream did not take what was sent: the
// terminal shows it broke off.
func (t *Conn) sendFailed(err error) {
	t.mu.Lock()
	if t.err == nil && !t.exited {
		t.err = err
	}
	t.mu.Unlock()
	t.requestPaint()
}

// Flush waits until the input, size and colours given so far have gone to
// the session, or will not, the terminal having closed or failed.
func (t *Conn) Flush() { t.out.flush() }

// Selection -----------------------------------------------------------------
//
// The gesture counts clicks, applies the granularity, and works out what a
// drag covers across soft wraps, wide characters and the scrollback; this
// only feeds it the pointer and puts what it hands back on the screen.

// Double-click policy: how close in time and space two presses have to be.
const (
	multiClickInterval = 400 * time.Millisecond
	multiClickCells    = 2
)

// pointerCell is a pointer position in a terminal: the cell under it and
// the pixel position within the grid, which the gesture needs at the edges.
type pointerCell struct {
	col, row   int
	xpos, ypos float64 // xpos in wholeCells units
	cellW      float64 // whole pixels
	cols       int
	height     float64
}

// wholeCells maps x, from the grid's left edge, into cells of a whole
// width, which is what libghostty measures in: a cell is whole in device
// pixels, so on a display of two per point it may be 8.5 points wide.
// Where the pointer sits within a cell, which decides whether a drag takes
// it, survives the rounding.
func wholeCells(x, cellW float64) (xpos, width float64) {
	width = max(math.Round(cellW), 1)
	if cellW <= 0 {
		return x, width
	}
	return x / cellW * width, width
}

func (t *Conn) selectPress(p pointerCell) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.gesture.SetGeometry(gostty.GestureGeometry{
		Columns: uint32(p.cols), CellWidth: uint32(p.cellW), ScreenHeight: uint32(p.height),
	})
	sel, ok, err := t.gesture.Press(gostty.GesturePressEvent{
		X: uint16(p.col), Y: uint16(p.row), Xpos: p.xpos, Ypos: p.ypos,
		MaxDistance:      multiClickCells * p.cellW,
		RepeatIntervalNs: uint64(multiClickInterval),
		TimeNs:           time.Now().UnixNano(),
	})
	if err == nil {
		t.dragging = true
		t.applySelectionLocked(sel, ok)
	}
}

// selectDrag grows the selection to the pointer; alt selects the block
// between the corners rather than the flow of text.
func (t *Conn) selectDrag(p pointerCell, rectangle bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || !t.dragging {
		return
	}
	ev := gostty.GestureDragEvent{X: uint16(p.col), Y: uint16(p.row), Xpos: p.xpos, Ypos: p.ypos, Rectangle: rectangle}
	t.applySelectionLocked(t.gesture.Drag(ev))
	// Held past the top or bottom, the view scrolls and the selection grows
	// with it, a row a frame.
	if dir := t.gesture.Autoscroll(); dir != gostty.GestureAutoscrollDirectionNone {
		delta := 1
		if dir == gostty.GestureAutoscrollDirectionUp {
			delta = -1
		}
		t.vt.Terminal().ScrollViewport(gostty.ScrollViewportDelta(delta))
		t.applySelectionLocked(t.gesture.AutoscrollTick(ev))
	}
}

// selectRelease ends a drag and reports the selected text, for
// copy-on-select.
func (t *Conn) selectRelease(p pointerCell) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || !t.dragging {
		return ""
	}
	t.dragging = false
	t.gesture.Release(uint16(p.col), uint16(p.row))
	return t.selectionLocked()
}

func (t *Conn) applySelectionLocked(sel gostty.Selection, ok bool) {
	screen := t.vt.Terminal().ActiveScreen()
	if !ok {
		screen.ClearSelection()
		return
	}
	_, _ = screen.SetSelection(sel)
}

// takeSelection is the selected text, which it deselects, and whether there
// was a selection: one of blank cells has no text and is one all the same.
func (t *Conn) takeSelection() (text string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return "", false
	}
	text, ok, err := t.vt.Terminal().ActiveScreen().SelectionString()
	if err != nil || !ok {
		return "", false
	}
	t.clearSelectionLocked()
	return text, true
}

// selection is the selected text, or "" when nothing is selected.
func (t *Conn) Selection() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ""
	}
	return t.selectionLocked()
}

func (t *Conn) selectionLocked() string {
	text, ok, err := t.vt.Terminal().ActiveScreen().SelectionString()
	if err != nil || !ok {
		return ""
	}
	return text
}

func (t *Conn) clearSelection() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.clearSelectionLocked()
}

func (t *Conn) clearSelectionLocked() {
	t.vt.Terminal().ActiveScreen().ClearSelection()
	t.gesture.Reset()
	t.dragging = false
}

// selectAll selects the whole scrollback, not only what is on screen.
func (t *Conn) selectAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	_, _ = t.vt.Terminal().ActiveScreen().SelectAll()
}

// Find --------------------------------------------------------------------------

// find selects the match of needle in the scrollback before the one
// selected, further up, or the one after with back, wrapping at the ends,
// and scrolls it into view: the selection draws it. It reports which match that is, from 1, and how many
// there are; at is 0 when there are none.
func (t *Conn) Find(needle string, back bool) (at, count int) {
	defer t.requestPaint()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0, 0
	}
	if t.search == nil || t.searched != needle {
		t.endFindLocked()
		if needle == "" {
			t.vt.Terminal().ActiveScreen().ClearSelection()
			return 0, 0
		}
		s, err := t.vt.Terminal().NewSearch(needle)
		if err != nil {
			return 0, 0
		}
		t.search, t.searched = s, needle
	}
	// The whole scrollback, which mako keeps to Scrollback lines.
	t.search.All()
	dir := gostty.SearchDirectionNext
	if back {
		dir = gostty.SearchDirectionPrev
	}
	ok, err := t.search.Select(dir, gostty.SearchScrollIfNeeded)
	count = int(t.search.MatchCount())
	if err != nil || !ok {
		return 0, count
	}
	// The search keeps its match apart from the screen's selection; made
	// the selection, the match is drawn as one, and ⌘C copies it.
	if sel, ok := t.search.SelectedMatch(); ok {
		t.applySelectionLocked(sel, true)
	}
	i, _ := t.search.SelectedIndex()
	return int(i) + 1, count
}

// endFind closes the find, and the match it selected.
func (t *Conn) EndFind() {
	defer t.requestPaint()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.search == nil {
		return
	}
	t.endFindLocked()
	t.vt.Terminal().ActiveScreen().ClearSelection()
}

func (t *Conn) endFindLocked() {
	if t.search != nil {
		_ = t.search.Close()
		t.search, t.searched = nil, ""
	}
}

// Mouse reporting -------------------------------------------------------------

// mouseReported reports whether the program asked for the mouse (DECSET
// 1000 and friends), in which case presses, drags and the wheel are its.
func (t *Conn) mouseReported() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	return t.vt.Terminal().MouseTracking() != gostty.MouseTrackingNone
}

// mouse encodes one mouse event under the program's modes and sends it,
// reporting whether the modes produced anything.
//
// A move is a report like the wheel's, as many as the pointer crosses
// cells, and keeps to the same budget (see wheelBudget): past it the
// program, not reading, misses moves it would have had only the last of.
// Other input lets go of a turn of the wheel still owed; a move does not,
// the pointer drifting as the fingers scroll.
func (t *Conn) mouse(ev input.MouseEvent, size input.RenderSize, anyPressed bool) bool {
	t.mu.Lock()
	buf := t.encodeMouseLocked(ev, size, anyPressed)
	move := ev.Action == input.MouseActionMotion
	if move && len(buf) > 0 {
		if t.unread+len(buf) > wheelBudget {
			buf = nil
		} else {
			t.unread += len(buf)
		}
	}
	t.mu.Unlock()
	switch {
	case len(buf) == 0:
		return move
	case move:
		t.write(buf)
	default:
		t.Send(buf)
	}
	return true
}

// encodeMouseLocked is ev as the program's modes report it: nothing when
// they report none, or the terminal is closed.
func (t *Conn) encodeMouseLocked(ev input.MouseEvent, size input.RenderSize, anyPressed bool) frameBuffer {
	var buf frameBuffer
	if t.closed || input.EncodeMouse(&buf, t.vt.Terminal(), ev, size, anyPressed) != nil {
		return nil
	}
	return buf
}

// A program that stops reading, busy or stuck, must not be sent wheel
// reports past what the terminal's input queue holds, a kilobyte on macOS:
// the queue can end a read in the middle of one, and a program that reads
// an Escape at the end of its input as the key interrupts its agent and
// types the rest. So reports go as the wheel turns while those sent since
// the program last printed come to less than wheelBudget, half the queue.
// Past it they are owed, not lost, and go as the program prints again:
// Claude Code goes quiet for a moment mid-flick, loading what it scrolls
// to, and a scroll that dropped what turned meanwhile stopped, then
// jumped. What is owed is let go of past wheelOwed lines, after
// wheelStale, or once the user does anything else but move the pointer
// (see send); turned the other way, the turn starts afresh, as a program
// at the end of what it scrolls prints nothing to show it read the last.
// One a wheelPatience still goes to a program that stays silent. The
// pointer's moves keep to the same budget (see mouse).
const (
	wheelBudget   = 512
	wheelPatience = 250 * time.Millisecond
	wheelOwed     = 64
	wheelStale    = time.Second
)

// owedWheel is a turn of the wheel not yet sent: n reports of ev, the
// latest, turned at the latest at.
type owedWheel struct {
	ev   input.MouseEvent
	size input.RenderSize
	n    int
	at   time.Time
}

// mouseWheel sends n reports of ev, a wheel's turn, under the program's
// modes, as many of them as it is keeping up with, owing it the rest.
func (t *Conn) mouseWheel(ev input.MouseEvent, size input.RenderSize, n int) {
	t.mu.Lock()
	owed := t.owed.n
	if t.owed.ev.Button != ev.Button {
		owed, t.unread = 0, 0 // turned back: afresh
	}
	t.owed = owedWheel{ev: ev, size: size, n: min(owed+n, wheelOwed), at: time.Now()}
	buf := t.wheelLocked()
	t.mu.Unlock()
	if len(buf) > 0 {
		t.write(buf) // whole, so no write of ours ends inside a report
	}
}

// wheelLocked is the reports of the turn owed that the program is to be
// sent now: those within wheelBudget, one once it has been silent past
// wheelPatience, or none.
func (t *Conn) wheelLocked() frameBuffer {
	w := &t.owed
	if w.n == 0 {
		return nil
	}
	var one frameBuffer
	if time.Since(w.at) <= wheelStale {
		one = t.encodeMouseLocked(w.ev, w.size, false)
	}
	if len(one) == 0 {
		*w = owedWheel{} // stale, or no longer the program's to report
		return nil
	}
	k := min(w.n, (wheelBudget-t.unread)/len(one))
	if k <= 0 {
		if time.Since(t.wheelAt) < wheelPatience {
			return nil
		}
		k = 1
	}
	t.unread += k * len(one)
	t.wheelAt = time.Now()
	w.n -= k
	return bytes.Repeat(one, k)
}

// clipboardText is the plain text of a clipboard write, the standard
// clipboard's only.
func clipboardText(req *gostty.ClipboardRequest) (string, bool) {
	if req.Location() != gostty.ClipboardLocationStandard {
		return "", false
	}
	n := req.ContentCount()
	for i := range n {
		if !strings.HasPrefix(req.ContentMime(i), "text/plain") {
			continue
		}
		return string(req.ContentData(i)), true
	}
	return "", false
}

// busy reports whether the program says it is at work.
func (t *Conn) busy() bool {
	busy, _ := t.BusyState()
	return busy
}

// A received clear/error/pause overrides old polling data just as a busy
// report does. A disconnected link falls back to the daemon's metadata.
func (t *Conn) BusyState() (bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exited {
		return false, true
	}
	if t.closed || t.err != nil || t.resting {
		return false, false
	}
	return t.progress.Busy(time.Now()), t.progress.Known()
}

// failed reports whether the terminal's stream broke off or it was closed,
// rather than its session having ended.
func (t *Conn) Failed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err != nil || t.closed
}

func (t *Conn) WindowTitle() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.title, t.titleKnown && !t.resting
}

// close detaches and releases the terminal. The session keeps running.
// What was not yet sent is let go of; a send under way ends as the link
// closes, and is not waited on.
func (t *Conn) Close() {
	_ = t.att.Close()
	t.out.close()
	t.mu.Lock()
	tap := t.tap
	if tap != nil {
		defer tap.Close()
	}
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	if timer := t.overdue.Load(); timer != nil {
		timer.Stop()
	}
	if t.settle != nil {
		t.settle.Stop()
	}
	if t.holdTimer != nil {
		t.holdTimer.Stop()
	}
	if t.nextTimer != nil {
		t.nextTimer.Stop()
	}
	if t.unpainted != nil {
		t.unpainted.Stop()
	}
	if t.rest != nil {
		t.rest.Stop()
	}
	t.compressTimer.Stop()
	liveTerms.Delete(t)
	t.endFindLocked()
	_ = t.state.Close()
	_ = t.vt.Close()
}

// SessionLink is the daemon side of a Conn: a client.Attachment, or a
// recorder in tests.
type SessionLink interface {
	Recv() (*protocol.StreamEvent, error)
	Input(p []byte) error
	// Resize sizes the session's window, with a cell's size in pixels.
	Resize(cols, rows, cellW, cellH uint16) error
	// Colors tells the session's terminal the window's colours.
	Colors(c *protocol.TerminalColors) error
	// PauseOutput has the session's output wait, or sends it on.
	PauseOutput(paused bool) error
	Close() error
}

// frameSnapshot is what one paint reads. Its slices are reused by the next
// frame, so they are valid only during the paint that asked for them.
type frameSnapshot struct {
	cells      []gostty.RenderCell
	clusters   []string
	cols, rows int
	colors     gostty.RenderColors
	cursor     gostty.RenderCursor
	exited     bool
	exitCode   int
	err        error
	images     []placedImage // in drawing order
	// cellPxW and cellPxH are a cell in the pixels images are placed in,
	// zero when not yet told.
	cellPxW, cellPxH uint16
}

// frameBuffer collects encoder output for one write.
type frameBuffer []byte

func (b *frameBuffer) Write(p []byte) (int, error) { *b = append(*b, p...); return len(p), nil }

// textAt is a cell's text: its grapheme cluster when it has one, otherwise
// its codepoint.
func (f frameSnapshot) textAt(i int) string {
	if i < 0 || i >= len(f.cells) {
		return ""
	}
	if s := f.clusters[i]; s != "" {
		return s
	}
	return string(f.cells[i].Codepoint)
}

// applyPalette gives a terminal the window's colours: its defaults and the
// sixteen ANSI entries. The 256-colour cube and grays stay standard.
func applyPalette(vt *gostty.Terminal, p skin.Palette) {
	for i, c := range p.ANSI {
		_ = vt.SetDefaultPaletteColor(uint8(i), gostty.RGBFromUint32(c))
	}
	vt.ResetPalette()
	vt.SetDefaultBackgroundColor(rgb(p.Surface0))
	vt.SetDefaultForegroundColor(rgb(p.Fg))
}

func rgb(c color.RGBA) gostty.RGB { return gostty.NewRGB(c.R, c.G, c.B) }

// SetRepaint installs a region-repaint callback used when terminal rows change.
func (t *Conn) SetRepaint(fn func(ggui.Rect)) {
	if fn == nil {
		t.repaint.Store(nil)
		return
	}
	t.repaint.Store(&fn)
}

// BracketedPasteEnabled reports whether the program currently enabled bracketed
// paste mode.
func (t *Conn) BracketedPasteEnabled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.vt == nil {
		return false
	}
	return t.vt.Terminal().ModeEnabled(gostty.ModeBracketedPaste)
}

// Closed reports whether Close has released the terminal.
func (t *Conn) Closed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// PlainText returns the terminal screen formatted as plain text.
func (t *Conn) PlainText() (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.vt == nil {
		return "", nil
	}
	return t.vt.FormatString(gostty.FormatOptions{Format: gostty.FormatterFormatPlain})
}

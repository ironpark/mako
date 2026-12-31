package termview

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeLink stands in for a daemon attachment: frames pushed into in are
// received, input and resizes are recorded.
type fakeLink struct {
	in chan *protocol.StreamEvent

	mu      sync.Mutex
	input   bytes.Buffer
	resizes [][4]uint16 // cols, rows, and a cell in pixels
	colors  []*protocol.TerminalColors
	pauses  []bool // whether the output was to wait, each time it was said
}

func newFakeLink() *fakeLink { return &fakeLink{in: make(chan *protocol.StreamEvent, 16)} }

func (f *fakeLink) Recv() (*protocol.StreamEvent, error) {
	ev, ok := <-f.in
	if !ok {
		return nil, io.EOF
	}
	return ev, nil
}

func (f *fakeLink) Input(p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.input.Write(p)
	return nil
}

func (f *fakeLink) Resize(cols, rows, cellW, cellH uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resizes = append(f.resizes, [4]uint16{cols, rows, cellW, cellH})
	return nil
}

func (f *fakeLink) Colors(c *protocol.TerminalColors) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.colors = append(f.colors, c)
	return nil
}

func (f *fakeLink) PauseOutput(paused bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses = append(f.pauses, paused)
	return nil
}

func (f *fakeLink) Close() error { return nil }

// flushed waits until what the terminals on f queued has reached it: their
// sends go on a goroutine of their own.
func (f *fakeLink) flushed() {
	liveTerms.Range(func(k, _ any) bool {
		if c := k.(*Conn); c.att == SessionLink(f) {
			c.Flush()
		}
		return true
	})
}

func (f *fakeLink) typed() string {
	f.flushed()
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.input.String()
	f.input.Reset()
	return s
}

func (f *fakeLink) output(t *testing.T, s string) {
	t.Helper()
	f.in <- &protocol.StreamEvent{Kind: protocol.EventOutput, Data: []byte(s)}
}

func newTestTerminal(t *testing.T) (*fakeLink, *Conn, *ggui.Probe) {
	t.Helper()
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	p := ggui.NewProbe(widget.Column(
		otherTarget(), // a second focus target, which Tab must not reach
		widget.Expanded(surface.Widget(NewView(conn, defaultStyle, false))),
	).Stretch(), ggui.Sz(800, 500))
	t.Cleanup(func() {
		p.Close()
		close(link.in)
		conn.Close()
	})
	p.Click(ggui.Pt(400, 300))
	return link, conn, p
}

// otherTarget is a focusable widget above the terminal.
func otherTarget() ggui.Widget {
	return widget.Focus(widget.EmptyBox().Size(800, 40))
}

func TestTypingReachesThePTY(t *testing.T) {
	link, _, p := newTestTerminal(t)

	p.Text("ls")
	p.Type(ggui.Mods{}, ggui.KeyTab)
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if got := link.typed(); got != "ls\t\r" {
		t.Fatalf("typed %q, want %q", got, "ls\t\r")
	}
	if !p.Focused() {
		t.Fatal("Tab moved focus off the terminal")
	}

	// A printable key is sent once, as its text; the KeyPress that comes
	// with it is not described again.
	p.Type(ggui.Mods{}, ggui.KeyA)
	p.Text("a")
	if got := link.typed(); got != "a" {
		t.Fatalf("typed %q, want %q", got, "a")
	}

	p.Type(ggui.Mods{Ctrl: true}, ggui.KeyC)
	if got := link.typed(); got != "\x03" {
		t.Fatalf("Ctrl+C sent %q, want ETX", got)
	}

	p.Type(ggui.Mods{}, ggui.KeyArrowUp)
	if got := link.typed(); got != "\x1b[A" {
		t.Fatalf("Up sent %q", got)
	}

	// Where the IME may rewrite the last syllable, it is held until the
	// next key, which sends it first.
	p.Text("안녕")
	want, held := "안녕", ""
	if holdsSyllables {
		want, held = "안", "녕"
	}
	if got := link.typed(); got != want {
		t.Fatalf("Hangul sent %q, want %q", got, want)
	}

	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if got := link.typed(); got != held+"\x1b" {
		t.Fatalf("Escape sent %q", got)
	}
}

// The encoder follows the modes the program set: application cursor keys
// change what the arrows send.
func TestKeysFollowTerminalModes(t *testing.T) {
	link, _, p := newTestTerminal(t)
	link.output(t, "\x1b[?1h") // DECCKM
	waitFor(t, func() bool {
		p.Type(ggui.Mods{}, ggui.KeyArrowUp)
		return link.typed() == "\x1bOA"
	})
}

func TestPasteIsBracketedWhenAsked(t *testing.T) {
	link, _, p := newTestTerminal(t)
	// Inside a frame the clipboard is the probe's own, not the system's.
	p.Post(func() { ggui.CurrentClipboard().Write("echo hi") })
	p.Frame()
	link.output(t, "\x1b[?2004h")
	mods := ggui.Mods{Meta: true}
	if runtime.GOOS != "darwin" {
		mods = ggui.Mods{Ctrl: true, Shift: true}
	}
	waitFor(t, func() bool {
		p.Type(mods, ggui.KeyV)
		return strings.Contains(link.typed(), "\x1b[200~echo hi\x1b[201~")
	})
}

func TestResizeFollowsTheWidget(t *testing.T) {
	link, _, p := newTestTerminal(t)
	p.Frame()
	link.flushed()
	link.mu.Lock()
	defer link.mu.Unlock()
	if len(link.resizes) == 0 {
		t.Fatal("no resize sent for the widget's size")
	}
	last := link.resizes[len(link.resizes)-1]
	if last[0] < 40 || last[1] < 10 {
		t.Fatalf("resized to %v, too small for an 800x460 view", last)
	}
	// A program sizes the images it shows by a cell's pixels.
	if last[2] == 0 || last[3] == 0 {
		t.Fatalf("resized to %v, without a cell's size in pixels", last)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// gridPoint is the window position of a cell's centre in the test terminal:
// the view sits under a 40px focus target, its grid inset by the padding.
func gridPoint(p *ggui.Probe, view *View, col, row int) ggui.Point {
	return ggui.Pt(view.origin.X+(float64(col)+0.5)*view.cellW, view.origin.Y+(float64(row)+0.5)*view.cellH)
}

func TestDragSelectsAndCopies(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 400))
	defer func() { p.Close(); close(link.in); conn.Close() }()
	link.output(t, "hello world\r\n")
	waitFor(t, func() bool { p.Frame(); return strings.Contains(screenText(conn), "hello world") })

	// A drag takes the last cell once the pointer is past its middle, and
	// not before.
	at := func(col int, frac float64) ggui.Point {
		pt := gridPoint(p, view, col, 0)
		return ggui.Pt(view.origin.X+(float64(col)+frac)*view.cellW, pt.Y)
	}
	p.Press(at(0, 0.1))
	p.Move(at(4, 0.25))
	p.Release(at(4, 0.25))
	if got := conn.Selection(); got != "hell" {
		t.Fatalf("selected %q short of the middle of the o, want %q", got, "hell")
	}
	conn.clearSelection() // a fresh press, not the second of a double-click
	p.Press(at(0, 0.1))
	p.Move(at(4, 0.75))
	p.Release(at(4, 0.75))
	if got := conn.Selection(); got != "hello" {
		t.Fatalf("selected %q, want %q", got, "hello")
	}
	copyChord := ggui.Mods{Meta: true}
	if runtime.GOOS != "darwin" {
		copyChord = ggui.Mods{Ctrl: true, Shift: true}
	}
	p.Type(copyChord, ggui.KeyC)
	var clip string
	p.Post(func() { clip = ggui.CurrentClipboard().Read() })
	p.Frame()
	if clip != "hello" {
		t.Fatalf("clipboard %q after copy, want %q", clip, "hello")
	}
	if got := link.typed(); got != "" {
		t.Fatalf("copy sent %q to the program", got)
	}
	// Typing clears the selection.
	p.Text("x")
	if conn.Selection() != "" {
		t.Fatal("selection survived typing")
	}
}

func TestMouseGoesToAProgramThatAsks(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 400))
	defer func() { p.Close(); close(link.in); conn.Close() }()
	link.output(t, "\x1b[?1000h\x1b[?1006h") // button events, SGR encoding
	waitFor(t, func() bool { return conn.mouseReported() })
	p.Frame()

	p.Click(gridPoint(p, view, 2, 3))
	if got := link.typed(); got != "\x1b[<0;3;4M\x1b[<0;3;4m" {
		t.Fatalf("click sent %q, want an SGR press and release at column 3, row 4", got)
	}
	if conn.Selection() != "" {
		t.Fatal("a click the program took also selected")
	}
}

// screenText is the terminal's screen as plain text.
func screenText(c *Conn) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, _ := c.vt.PlainText()
	return s
}

// A Hangul syllable held for the IME to rewrite is taken back by
// Backspace, which the program does not see.
func TestBackspaceTakesAHeldSyllableBack(t *testing.T) {
	if !holdsSyllables {
		t.Skip("syllables are not held here")
	}
	link, _, p := newTestTerminal(t)
	p.Text("가나")
	p.Type(ggui.Mods{}, ggui.KeyBackspace)
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if got := link.typed(); got != "가\r" {
		t.Fatalf("typed %q, want %q", got, "가\r")
	}
}

// A program is at work while it says so with a progress report.
func TestTerminalIsBusyWhileItReportsProgress(t *testing.T) {
	link, conn, _ := newTestTerminal(t)
	link.output(t, "printing on its own")
	waitFor := func(what string, want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for conn.busy() != want {
			if time.Now().After(deadline) {
				t.Fatalf("busy is not %v %s", want, what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	time.Sleep(50 * time.Millisecond)
	waitFor("with only output", false)
	link.output(t, "\x1b]9;4;3\x07")
	waitFor("after an indeterminate report", true)
	link.output(t, "\x1b]9;4;0\x07")
	waitFor("once it is removed", false)
}

// A program that took the mouse, as claude does, sees a drag with the
// button held, not as motion without one.
func TestDragReachesAProgramWithTheButtonHeld(t *testing.T) {
	link, conn, p := newTestTerminal(t)
	link.output(t, "\x1b[?1049h\x1b[?1002h\x1b[?1003h\x1b[?1006h")
	for !conn.mouseReported() {
		time.Sleep(5 * time.Millisecond)
	}
	link.typed()
	p.Press(ggui.Pt(100, 200))
	if got := link.typed(); !strings.HasSuffix(got, "\x1b[<0;9;9M") { // after the move there
		t.Fatalf("press sent %q", got)
	}
	p.Move(ggui.Pt(160, 200))
	if got := link.typed(); got != "\x1b[<32;14;9M" {
		t.Fatalf("drag sent %q, want motion with the left button", got)
	}
	p.Release(ggui.Pt(160, 200))
	if got := link.typed(); got != "\x1b[<0;14;9m" {
		t.Fatalf("release sent %q", got)
	}
}

// What a program copies with OSC 52 is handed over as it comes, though no
// view shows the terminal, and a view shown later does not copy it again
// over what the user copied since.
func TestProgramCopiesToTheClipboard(t *testing.T) {
	link := newFakeLink()
	conn, err := open("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	copied := make(chan string, 4)
	conn.copied = func(text string) { copied <- text }
	go conn.read()
	p := ggui.NewProbe(surface.Widget(NewView(conn, defaultStyle, false)), ggui.Sz(800, 400))
	clip := &platform.MemoryClipboard{}
	p.SetClipboard(clip)
	t.Cleanup(func() { p.Close(); close(link.in); conn.Close() })

	clip.Write("copied by the user")
	link.output(t, "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte("copied by claude"))+"\x07")
	select {
	case got := <-copied:
		if got != "copied by claude" {
			t.Fatalf("%q was copied", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("what a terminal not shown copied was not handed over")
	}
	p.Frame()
	p.Frame()
	if got := clip.Read(); got != "copied by the user" {
		t.Fatalf("the clipboard holds %q once the terminal is shown, want what the user copied", got)
	}
}

// The wheel over a TUI that asked for the mouse, as Claude Code and Codex
// do, is the program's: live, and after attaching to it again, when the
// daemon's screen brings the modes along.
func TestTheWheelGoesToATUIThatAsked(t *testing.T) {
	for _, replay := range []bool{false, true} {
		link := newFakeLink()
		conn, err := New("s1", link, 80, 24, func() {})
		if err != nil {
			t.Fatal(err)
		}
		view := NewView(conn, defaultStyle, false)
		p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 400))
		if replay {
			// A snapshot resets the terminal, then its text follows.
			link.in <- &protocol.StreamEvent{Kind: protocol.EventSnapshot, Snapshot: &protocol.Snapshot{Cols: 80, Rows: 24}}
			link.output(t, "\x1b[?1049hthe agent's screen\x1b[?1003h\x1b[?1006h")
		} else {
			link.output(t, "\x1b[?1049h\x1b[?1003h\x1b[?1006hthe agent's screen")
		}
		waitFor(t, func() bool { return conn.mouseReported() })
		p.Frame()
		link.typed()
		p.Scroll(gridPoint(p, view, 2, 3), ggui.Pt(0, 1))
		if got := link.typed(); !strings.Contains(got, "\x1b[<64;3;4M") {
			t.Fatalf("replay %v: the wheel sent %q, want SGR wheel-up presses", replay, got)
		}
		p.Close()
		close(link.in)
		conn.Close()
	}
}

// A program that stops reading must not be flooded with wheel reports: the
// terminal's input queue would cut one, and its Escape would interrupt the
// agent. Reports go as the wheel turns, up to a budget until the program
// prints again; the rest is owed, and goes as it does.
func TestTheWheelWaitsForTheProgram(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer close(link.in)
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 400))
	defer p.Close()
	link.output(t, "\x1b[?1049h\x1b[?1003h\x1b[?1006hthe agent's screen")
	waitFor(t, func() bool { return conn.mouseReported() })
	p.Frame()
	link.typed()
	at := gridPoint(p, view, 2, 3)
	const report = "\x1b[<64;3;4M"
	most := wheelBudget / len(report)
	reports := func() int { return strings.Count(link.typed(), report) }
	p.Scroll(at, ggui.Pt(0, 10)) // 30 lines
	p.Scroll(at, ggui.Pt(0, 10)) // 30 more, past the budget
	if got := reports(); got != most {
		t.Fatalf("a silent program was sent %d reports, want %d", got, most)
	}
	link.output(t, "scrolled") // it read them: what is owed goes
	sent := 0
	waitFor(t, func() bool { sent += reports(); return sent >= 60-most })
	if sent != 60-most {
		t.Fatalf("once it printed, it was sent %d reports, want the %d owed", sent, 60-most)
	}
}

// A turn back the other way starts afresh, as a program at the end of what
// it scrolls prints nothing for the turn that ran into it; typing lets go
// of what is owed, and so does a second without a redraw. One report a
// wheelPatience still goes to a program that stays silent.
func TestTheWheelOwesOnlyTheLatestTurn(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer close(link.in)
	link.output(t, "\x1b[?1049h\x1b[?1003h\x1b[?1006hthe agent's screen")
	waitFor(t, func() bool { return conn.mouseReported() })
	size := input.RenderSize{ScreenWidth: 800, ScreenHeight: 400, CellWidth: 10, CellHeight: 16}
	up := input.MouseEvent{Action: input.MouseActionPress, Button: input.MouseButtonFour, HasButton: true, X: 50, Y: 50}
	down := up
	down.Button = input.MouseButtonFive
	state := func() (owedWheel, int) { conn.mu.Lock(); defer conn.mu.Unlock(); return conn.owed, conn.unread }

	conn.mouseWheel(up, size, 60) // past the budget: some owed
	if w, sent := state(); w.n == 0 || sent == 0 {
		t.Fatalf("owed %d with %d sent", w.n, sent)
	}
	link.typed()
	conn.mouseWheel(down, size, 2)
	if w, _ := state(); w.n != 0 || !strings.Contains(link.typed(), "\x1b[<65;") {
		t.Fatalf("turned back, %d still owed, or the turn back did not go", w.n)
	}

	conn.mu.Lock()
	conn.unread, conn.wheelAt = wheelBudget, time.Now()
	conn.owed = owedWheel{ev: up, size: size, n: 3, at: time.Now()}
	if buf := conn.wheelLocked(); len(buf) > 0 {
		t.Fatal("a report went past the budget at once")
	}
	conn.wheelAt = time.Now().Add(-wheelPatience)
	one := conn.encodeMouseLocked(up, size, false)
	if buf := conn.wheelLocked(); len(buf) != len(one) {
		t.Fatalf("a silent program was sent %q", buf)
	}
	conn.owed.at = time.Now().Add(-2 * wheelStale)
	if buf := conn.wheelLocked(); len(buf) > 0 || conn.owed.n != 0 {
		t.Fatal("a stale turn was sent")
	}
	conn.owed = owedWheel{ev: up, size: size, n: 3, at: time.Now()}
	conn.mu.Unlock()
	conn.key(input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyEnter}, "")
	if w, _ := state(); w.n != 0 {
		t.Fatal("a turn was still owed after typing")
	}
}

// A frame that paints elsewhere, around a chat's scroll say, paints the
// terminal from the screen it last copied; one that shows it copies the
// screen again.
func TestATerminalNotShownKeepsTheScreenItCopied(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(widget.Column(otherTarget(), widget.Expanded(surface.Widget(view))).Stretch(), ggui.Sz(800, 400))
	defer func() { p.Close(); close(link.in); conn.Close() }()
	img := ggfx.NewImage(800, 400)
	p.Draw(img)
	link.output(t, "hello world\r\n")
	waitFor(t, func() bool { return strings.Contains(screenText(conn), "hello world") })

	shownHello := func() bool {
		f, _ := conn.lastFrame()
		for i := range min(11, len(f.cells)) {
			if f.textAt(i) == "h" {
				return true
			}
		}
		return false
	}
	// Above the terminal only.
	p.Draw(img.SubImage(image.Rect(0, 0, 800, 40)).(*ggfx.Image))
	if _, ok := conn.lastFrame(); !ok || shownHello() {
		t.Fatal("a frame that did not show the terminal copied its screen")
	}
	p.Draw(img)
	if !shownHello() {
		t.Fatal("a frame that showed the terminal did not copy its screen")
	}
}

// A scroll moves at its first event, though less than a line has turned,
// and moves as far as it turned in all; one the other way, or after a
// pause, starts afresh.
func TestAScrollMovesAtOnce(t *testing.T) {
	var v View
	now := time.Now()
	step := func(dy float64) int { now = now.Add(10 * time.Millisecond); return v.turnLines(dy, now) }
	if got := step(0.25); got != 1 {
		t.Fatalf("a scroll's first quarter line moved %d", got)
	}
	total := 1
	for range 11 {
		total += step(0.25)
	}
	if total != 3 {
		t.Fatalf("three lines' turn moved %d", total)
	}
	if got := step(-0.25); got != -1 {
		t.Fatalf("turned back, moved %d", got)
	}
	now = now.Add(time.Second)
	if got := step(-0.25); got != -1 {
		t.Fatalf("after a pause, moved %d", got)
	}
}

// A trackpad's scroll, in pixels, turns lines by the cell's height; a
// wheel's notch, three.
func TestATrackpadScrollsByPixels(t *testing.T) {
	v := View{cellH: 16}
	pad := ggui.PointerEvent{Scroll: ggui.Pt(0, 32), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseChanged}
	if got := v.scrollLines(pad); got != 2 {
		t.Fatalf("32 points turned %v lines", got)
	}
	if got := v.scrollLines(ggui.PointerEvent{Scroll: ggui.Pt(0, 1)}); got != 3 {
		t.Fatalf("a notch turned %v lines", got)
	}
}

func TestProbeScrollPixelsScrollsViewportAndMouseTUI(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 10, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer close(link.in)

	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(640, 260))
	defer p.Close()

	var b strings.Builder
	for i := range 40 {
		fmt.Fprintf(&b, "line-%02d\r\n", i)
	}
	link.output(t, b.String())
	waitFor(t, func() bool {
		p.Frame()
		return strings.Contains(screenText(conn), "line-39")
	})
	if view.cellH <= 0 {
		t.Fatalf("expected positive cellH after layout/paint, got %v", view.cellH)
	}
	if got := conn.PaintedWindow(); got != nil {
		t.Fatalf("PaintedWindow under headless Probe = %v, want nil", got)
	}

	viewportText := func() string {
		f, err := conn.Frame()
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		for i := range f.cells {
			out.WriteString(f.textAt(i))
			if (i+1)%f.cols == 0 {
				out.WriteByte('\n')
			}
		}
		return out.String()
	}
	if strings.Contains(viewportText(), "line-00") {
		t.Fatal("expected line-00 to have scrolled off the initial viewport")
	}

	at := gridPoint(p, view, 2, 2)
	// Scroll up into scrollback by pixel deltas across trackpad events.
	for range 8 {
		p.ScrollPixels(at, ggui.Pt(0, 5*view.cellH), ggui.Mods{})
	}
	if !strings.Contains(viewportText(), "line-00") {
		t.Fatalf("expected trackpad ScrollPixels to scroll back to line-00; viewport:\n%s", viewportText())
	}

	// Scroll back down to the bottom via negative pixel deltas.
	for range 8 {
		p.ScrollPixels(at, ggui.Pt(0, -5*view.cellH), ggui.Mods{})
	}
	if !strings.Contains(viewportText(), "line-39") {
		t.Fatalf("expected negative ScrollPixels to return to line-39; viewport:\n%s", viewportText())
	}

	// Over a TUI with mouse reporting enabled, 2*cellH pixels turns exactly 2 wheel reports (not 2*wheelLines).
	link.output(t, "\x1b[?1049h\x1b[?1003h\x1b[?1006htui")
	waitFor(t, func() bool { return conn.mouseReported() })
	p.Frame()
	link.typed()
	time.Sleep(wheelGap + 10*time.Millisecond)
	p.ScrollPixels(at, ggui.Pt(0, 2*view.cellH), ggui.Mods{})
	got := link.typed()
	if n := strings.Count(got, "\x1b[<64;3;3M"); n != 2 {
		t.Fatalf("ScrollPixels(2*cellH) sent %d wheel-up reports (%q), want 2", n, got)
	}
}

// The pointer's moves keep to the wheel's budget, and do not end its turn;
// a click does.
func TestMovesKeepToTheBudgetAndClicksEndATurn(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer close(link.in)
	link.output(t, "\x1b[?1049h\x1b[?1003h\x1b[?1006hthe agent's screen")
	waitFor(t, func() bool { return conn.mouseReported() })
	size := input.RenderSize{ScreenWidth: 800, ScreenHeight: 400, CellWidth: 10, CellHeight: 16}
	move := input.MouseEvent{Action: input.MouseActionMotion, X: 50, Y: 50}
	link.typed()
	conn.mu.Lock()
	conn.unread = wheelBudget
	conn.owed = owedWheel{ev: move, size: size, n: 3, at: time.Now()}
	conn.mu.Unlock()
	conn.mouse(move, size, false)
	if got := link.typed(); got != "" {
		t.Fatalf("a move past the budget was sent: %q", got)
	}
	conn.mu.Lock()
	owed := conn.owed.n
	conn.mu.Unlock()
	if owed != 3 {
		t.Fatal("a move ended the wheel's turn")
	}
	conn.mouse(input.MouseEvent{Action: input.MouseActionPress, Button: input.MouseButtonLeft, HasButton: true, X: 50, Y: 50}, size, false)
	conn.mu.Lock()
	owed = conn.owed.n
	conn.mu.Unlock()
	if owed != 0 {
		t.Fatal("a click left the wheel's turn owed")
	}
}

// stepIME is an input method run by hand: each tick applies the next of
// its steps, as a keystroke would. passes is whether it leaves the
// frame's keys to the terminal, as the platform's does key by key.
type stepIME struct {
	h      ggui.IMEHandler
	steps  []func(ggui.IMEHandler)
	passes bool
}

func (f *stepIME) Update(image.Rectangle) (bool, error) {
	if len(f.steps) == 0 {
		return false, nil
	}
	step := f.steps[0]
	f.steps = f.steps[1:]
	step(f.h)
	return !f.passes, nil
}

// newStepTerminal is a focused terminal whose IME is a stepIME.
func newStepTerminal(t *testing.T, style func() Style) (*fakeLink, *View, *ggui.WindowProbe, *stepIME) {
	t.Helper()
	var ime *stepIME
	t.Cleanup(ggui.SetIME(func(h ggui.IMEHandler) ggui.IME { ime = &stepIME{h: h}; return ime }))
	link := newFakeLink()
	conn, err := New("step", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, style, false)
	p := ggui.NewWindowProbe(func() ggui.Widget { return surface.Widget(view) }, ggui.Sz(640, 320))
	t.Cleanup(func() { view.Release(); p.Close(); close(link.in); conn.Close() })
	p.Step(0)
	p.Click(ggui.Pt(200, 150))
	p.Step(16 * time.Millisecond)
	return link, view, p, ime
}
func (f *stepIME) Confirm()              {}
func (f *stepIME) Cancel()               {}
func (f *stepIME) Rebase(string, string) {}
func (f *stepIME) Typed(text string)     { f.h.Commit(text) }

// A marked-text IME commits a syllable and marks the next in the same
// keystroke, so while typing goes on something is always composed: what it
// committed reaches the program meanwhile, and only the composition waits.
func TestCommittedTextGoesWhileTheNextSyllableComposes(t *testing.T) {
	link, view, p, ime := newStepTerminal(t, defaultStyle)

	next := func(h ggui.IMEHandler, commit, mark string) {
		h.Commit(commit)
		h.Composition("", 0)
		if mark != "" {
			h.Composition(mark, len(mark))
		}
	}
	ime.steps = []func(ggui.IMEHandler){
		func(h ggui.IMEHandler) { h.Composition("안", len("안")) },
		func(h ggui.IMEHandler) { next(h, "안", "ㅁ") },
		func(h ggui.IMEHandler) { next(h, "ㅁ", "ㄴ") },
	}
	for range 3 {
		p.Step(16 * time.Millisecond)
	}
	if got := link.typed(); got != "안ㅁ" {
		t.Fatalf("typed %q while composing, want the committed %q", got, "안ㅁ")
	}
	if unsent := view.ime.unsent(); !view.composing() || unsent != "ㄴ" {
		t.Fatalf("unsent %q composing=%v, want only the composition %q", unsent, view.composing(), "ㄴ")
	}

	ime.steps = []func(ggui.IMEHandler){func(h ggui.IMEHandler) { next(h, "ㄴ ", "") }}
	p.Step(16 * time.Millisecond)
	if got := link.typed(); got != "ㄴ " {
		t.Fatalf("typed %q once the composition ended, want %q", got, "ㄴ ")
	}
	if view.ime.text != "" {
		t.Fatalf("IME kept %q after all of it was sent", view.ime.text)
	}
}

// What a marked-text IME committed before its composition went to the
// program as the next syllable began composing, and stays in the editor
// until the composition ends. A key that comes before then, as a second
// Backspace in the frame the first took the composition back, is the
// program's: the syllable it would take back is no longer the IME's.
func TestSentSyllableIsNoLongerHeld(t *testing.T) {
	if !holdsSyllables {
		t.Skip("syllables are not held here")
	}
	link := newFakeLink()
	conn, err := New("sent", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(640, 320))
	t.Cleanup(func() { p.Close(); close(link.in); conn.Close() })
	p.Click(ggui.Pt(200, 150))
	p.Post(func() {
		view.ime, view.tickText = imeText{text: "안", sent: len("안")}, "안"
		if rw := view.rewritable(); rw != "" {
			t.Errorf("rewritable %q, a syllable already sent", rw)
		}
		bs := input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyBackspace}
		if view.overHeldSyllable(bs) {
			t.Error("Backspace taken back a syllable the program has")
		}
		// A key held over the composition that ended with nothing
		// committed was the IME's.
		view.ime = imeText{text: "안", sent: len("안")}
		view.held = append(view.held, bs)
		view.settleHeld()
	})
	p.Frame()
	if got := link.typed(); got != "" {
		t.Fatalf("typed %q: a key the IME took reached the program", got)
	}
}

// The macOS Korean IME, composing without marked text, takes the last jamo
// back in two steps, as it did when traced: a Backspace over "가" rewrites
// it to "ㄱ", and the next commits the "ㄱ" as it is and passes the
// Backspace on. That one takes the held "ㄱ" back, which the program never
// had, and the screen shows it gone in the frame the key came in.
func TestBackspaceTakesTheLastJamoBack(t *testing.T) {
	if !holdsSyllables {
		t.Skip("syllables are not held here")
	}
	link, view, p, ime := newStepTerminal(t, defaultStyle)
	ime.passes = true
	ime.steps = []func(ggui.IMEHandler){
		func(h ggui.IMEHandler) { h.Commit("ㅌ") },
		func(h ggui.IMEHandler) { h.Commit("가") },
		func(h ggui.IMEHandler) { h.Replace("ㅌ", "ㄱ", "") },
	}
	for range 3 {
		p.Step(16 * time.Millisecond)
	}
	if got := link.typed(); got != "ㅌ" {
		t.Fatalf("typed %q, want %q with the syllable held", got, "ㅌ")
	}
	ime.steps = []func(ggui.IMEHandler){func(h ggui.IMEHandler) { h.Replace("ㅌ", "ㄱ", "") }}
	p.Key("Backspace")
	p.Step(16 * time.Millisecond)
	if unsent := view.ime.unsent(); unsent != "" {
		t.Fatalf("%q still shown after the Backspace that took it back", unsent)
	}
	if got := link.typed(); got != "" {
		t.Fatalf("typed %q: the Backspace that took the jamo back reached the program", got)
	}
	p.Key("Backspace")
	p.Step(16 * time.Millisecond)
	if got := link.typed(); got != "\x7f" {
		t.Fatalf("typed %q, want the next Backspace to reach the program", got)
	}
}

// The platform IME edits the terminal in the frame's event dispatch, after
// its tick, so nothing the tick sees changes: the edit itself asks for the
// terminal to be painted again, all of what it showed included, not only
// the cursor's cell, which is all a frame for a blinking cursor paints.
func TestIMEEditAfterTheTickIsPainted(t *testing.T) {
	steady := func() Style { s := defaultStyle(); s.CursorBlink = false; return s }
	_, view, p, ime := newStepTerminal(t, steady)
	ime.h.Composition("안녕하세요", 0)
	p.Step(16 * time.Millisecond)
	p.Idle(16*time.Millisecond, 200*time.Millisecond)

	ime.h.Composition("", 0) // as a platform IME does, outside the tick
	fr := p.Step(16 * time.Millisecond)
	shown := ggui.Rct(view.origin, ggui.Sz(10*view.cellW, view.cellH))
	covered := false
	for _, d := range fr.Damage {
		if d.Contains(shown.Origin) && d.Contains(ggui.Pt(shown.Origin.X+shown.Size.W-1, shown.Origin.Y+shown.Size.H-1)) {
			covered = true
		}
	}
	if !covered {
		t.Fatalf("frame painted %v (%v), not the composition it cleared at %v", fr.Damage, fr.Painted, shown)
	}
}

func TestViewOnCursorReportsMovement(t *testing.T) {
	link := newFakeLink()
	conn, err := New("cursor-test", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu  sync.Mutex
		got []CursorState
	)
	view := NewView(conn, defaultStyle, false).OnCursor(func(cs CursorState) {
		mu.Lock()
		got = append(got, cs)
		mu.Unlock()
	})
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(400, 200))
	t.Cleanup(func() {
		p.Close()
		close(link.in)
		conn.Close()
	})
	p.Frame()

	link.output(t, "hello")
	deadline := time.Now().Add(2 * time.Second)
	var first ggui.Rect
	for time.Now().Before(deadline) {
		p.Frame()
		mu.Lock()
		if len(got) > 0 && got[len(got)-1].Visible && got[len(got)-1].Rect.Origin.X > view.origin.X {
			first = got[len(got)-1].Rect
			mu.Unlock()
			break
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if first.Empty() {
		t.Fatalf("expected visible cursor after first output, got %+v", got)
	}

	link.output(t, " world")
	var second ggui.Rect
	for time.Now().Before(deadline) {
		p.Frame()
		mu.Lock()
		if len(got) > 0 && got[len(got)-1].Visible && got[len(got)-1].Rect.Origin.X > first.Origin.X {
			second = got[len(got)-1].Rect
			mu.Unlock()
			break
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if second.Origin.X <= first.Origin.X {
		t.Fatalf("expected cursor X to advance after second output: first=%+v second=%+v", first, second)
	}
}

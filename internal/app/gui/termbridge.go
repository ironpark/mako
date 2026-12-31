package gui

import (
	"context"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/termview"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TerminalMemory is what the terminals followed hold in ghostty's pages.
type TerminalMemory = termview.Memory

// ReadTerminalMemory sums what the terminals followed hold. It is safe to
// call from any goroutine.
func ReadTerminalMemory() TerminalMemory { return termview.ReadMemory() }

type (
	termConn     = termview.Conn
	terminalView = termview.View
	sessionLink  = termview.SessionLink
)

func termStyleOf(p prefs, font *ggui.Font) termview.Style {
	return termview.Style{
		Font:         font,
		FontSize:     p.FontSize * p.uiScaleFactor(),
		LineHeight:   p.LineHeight,
		CursorStyle:  p.CursorStyle,
		CursorBlink:  p.CursorBlink,
		CopyOnSelect: p.CopyOnSelect,
		Scrollback:   p.Scrollback,
		FormatExit:   func(code int) string { return Tf("Process exited with code %d", code) },
		FormatErr:    func(err error) string { return Tf("Disconnected: %v", err) },
	}
}

// dialTerm attaches to a session. One of another node, remote, rests while
// nothing shows it: every tab opened once stays attached, and each would
// have its program's output sent over the network for no one to see.
func dialTerm(ctx context.Context, c *client.Client, info *protocol.SessionInfo, goos string, remote bool, tap *streamTap, wake func(), titleChanged func(), copied func(text string)) (*termConn, error) {
	var tapIf termview.StreamTap
	if tap != nil {
		tapIf = tap
	}
	conn, err := termview.Dial(ctx, c, info, goos, tapIf, wake, titleChanged, copied)
	if err == nil && remote {
		conn.RestUnshown()
	}
	return conn, err
}

// clipboardWriter puts text a session's program copies on the clipboard,
// from the UI thread, which post hands work to.
func clipboardWriter(post func(func())) func(text string) {
	return func(text string) { post(func() { ggui.CurrentClipboard().Write(text) }) }
}

func newTerminalView(conn *termConn, style func() termview.Style, autoFocus bool) *terminalView {
	return termview.NewView(conn, style, autoFocus)
}

// termStyle is how the window's terminals draw, as the settings say.
func (m *model) termStyle() termview.Style {
	s := termStyleOf(signal.Peek(m.Prefs), m.termFont)
	s.YieldChord = m.yieldKeyToKeymap
	s.InterceptKey = m.interceptKeymapTabFromWidget
	s.KeyGrabbed = m.isKeymapGrabbingKeys
	s.SuppressIME = m.shouldSuppressKeymapIME
	s.RouteText = m.routeKeymapText
	return s
}

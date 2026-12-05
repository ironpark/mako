package session

import (
	"fmt"
	"strings"

	"github.com/ironpark/gostty"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// maxCaptureFrameHeadroom reserves framing bytes for the enclosing
	// protocol.Envelope around CapturedScreen.
	maxCaptureFrameHeadroom = 4096
	maxCapturePayloadSize   = protocol.MaxFrameSize - maxCaptureFrameHeadroom
)

// NormalizeCaptureFormat validates format and maps it to its canonical wire
// name and gostty FormatterFormat.
func NormalizeCaptureFormat(format string) (string, gostty.FormatterFormat, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", protocol.CaptureFormatText, "plain":
		return protocol.CaptureFormatText, gostty.FormatterFormatPlain, nil
	case protocol.CaptureFormatHTML:
		return protocol.CaptureFormatHTML, gostty.FormatterFormatHtml, nil
	case protocol.CaptureFormatVT, "ansi":
		return protocol.CaptureFormatVT, gostty.FormatterFormatVt, nil
	default:
		return "", 0, fmt.Errorf("unsupported capture format %q (use text, html, or vt)", format)
	}
}

// Capture renders the session's terminal screen and optional scrollback in
// text, html, or vt format. Exited sessions lazily replay their final VT
// snapshot into a temporary terminal outside the session lock so screen-only,
// unwrap, and all formats behave identically to live sessions.
func (s *Session) Capture(format string, screenOnly, unwrap bool) (*protocol.CapturedScreen, error) {
	canonical, fmtKind, err := NormalizeCaptureFormat(format)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.state == protocol.StateExited {
		vt := s.finalCaptureVT
		cols := s.spec.Cols
		rows := s.spec.Rows
		id := s.spec.ID
		title := s.title
		colors := s.colors
		s.mu.Unlock()

		text, err := replayCaptureVT(vt, cols, rows, colors, fmtKind, screenOnly, unwrap)
		if err != nil {
			return nil, err
		}
		res := &protocol.CapturedScreen{
			SessionId: id,
			Format:    canonical,
			Cols:      uint32(cols),
			Rows:      uint32(rows),
			Text:      text,
			Title:     title,
		}
		if err := checkCaptureSize(res); err != nil {
			return nil, err
		}
		return res, nil
	}

	text, err := formatTerminal(s.term, fmtKind, screenOnly, unwrap)
	id := s.spec.ID
	cols := s.spec.Cols
	rows := s.spec.Rows
	title := s.title
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}

	res := &protocol.CapturedScreen{
		SessionId: id,
		Format:    canonical,
		Cols:      uint32(cols),
		Rows:      uint32(rows),
		Text:      text,
		Title:     title,
	}
	if err := checkCaptureSize(res); err != nil {
		return nil, err
	}
	return res, nil
}

func formatTerminal(term *gostty.Session, fmtKind gostty.FormatterFormat, screenOnly, unwrap bool) (string, error) {
	opts := gostty.FormatOptions{
		Format:         fmtKind,
		Unwrap:         unwrap,
		ResolvePalette: fmtKind == gostty.FormatterFormatHtml,
	}
	if !screenOnly {
		return term.FormatString(opts)
	}
	t := term.Terminal()
	total := t.ActiveScreen().Scrollbar().Total
	rows := min(uint64(t.Rows()), total)
	if rows == 0 || t.Cols() == 0 {
		return "", nil
	}
	var b strings.Builder
	sel := gostty.Selection{
		StartY: uint32(total - rows),
		EndX:   t.Cols() - 1,
		EndY:   uint32(total - 1),
	}
	if _, err := t.FormatSelection(opts, sel, &b); err != nil {
		return "", err
	}
	return b.String(), nil
}

func captureFinalVTLocked(term *gostty.Session) (string, error) {
	return term.FormatString(gostty.FormatOptions{
		Format:                 gostty.FormatterFormatVt,
		Unwrap:                 true,
		KeepTrailingWhitespace: true,
	})
}

func replayCaptureVT(vt string, cols, rows uint16, colors *protocol.TerminalColors, fmtKind gostty.FormatterFormat, screenOnly, unwrap bool) (string, error) {
	if vt == "" {
		return "", nil
	}
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	tmp, err := gostty.New(cols, rows)
	if err != nil {
		return "", err
	}
	defer tmp.Close()
	if colors != nil {
		applyTerminalColors(tmp.Terminal(), colors)
	}
	if _, err := tmp.WriteString(vt); err != nil {
		return "", err
	}
	return formatTerminal(tmp, fmtKind, screenOnly, unwrap)
}

func applyTerminalColors(term *gostty.Terminal, c *protocol.TerminalColors) {
	for i, rgb := range c.GetPalette() {
		if i < 16 {
			_ = term.SetDefaultPaletteColor(uint8(i), gostty.RGBFromUint32(rgb))
		}
	}
	term.SetDefaultForegroundColor(gostty.RGBFromUint32(c.GetForeground()))
	term.SetDefaultBackgroundColor(gostty.RGBFromUint32(c.GetBackground()))
}

func checkCaptureSize(res *protocol.CapturedScreen) error {
	if size := proto.Size(res); size > maxCapturePayloadSize {
		return fmt.Errorf("captured output (%d bytes) exceeds maximum frame size; retry with -screen or -format text", size)
	}
	return nil
}

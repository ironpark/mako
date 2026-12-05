package session

import (
	"fmt"
	"strings"

	"github.com/ironpark/gostty"
	"github.com/ironpark/mako/internal/wire/protocol"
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
// text, html, or vt format. Exited sessions return their final saved snapshot.
func (s *Session) Capture(format string, screenOnly, unwrap bool) (*protocol.CapturedScreen, error) {
	canonical, fmtKind, err := NormalizeCaptureFormat(format)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.state == protocol.StateExited {
		var text string
		switch canonical {
		case protocol.CaptureFormatText:
			text = s.finalPlain.GetText()
		case protocol.CaptureFormatHTML:
			text = s.finalHTML.GetText()
		case protocol.CaptureFormatVT:
			if s.finalVT != nil {
				text = s.finalVT.GetText()
			} else {
				text = s.finalStyled.GetText()
			}
		}
		return &protocol.CapturedScreen{
			SessionId: s.spec.ID,
			Format:    canonical,
			Cols:      uint32(s.spec.Cols),
			Rows:      uint32(s.spec.Rows),
			Text:      text,
			Title:     s.title,
		}, nil
	}

	opts := gostty.FormatOptions{
		Format:         fmtKind,
		Unwrap:         unwrap,
		ResolvePalette: fmtKind == gostty.FormatterFormatHtml,
	}

	var text string
	if screenOnly {
		t := s.term.Terminal()
		total := t.ActiveScreen().Scrollbar().Total
		rows := min(uint64(t.Rows()), total)
		if rows > 0 && t.Cols() > 0 {
			var b strings.Builder
			sel := gostty.Selection{
				StartY: uint32(total - rows),
				EndX:   t.Cols() - 1,
				EndY:   uint32(total - 1),
			}
			if _, err := t.FormatSelection(opts, sel, &b); err != nil {
				return nil, err
			}
			text = b.String()
		}
	} else {
		if text, err = s.term.FormatString(opts); err != nil {
			return nil, err
		}
	}

	return &protocol.CapturedScreen{
		SessionId: s.spec.ID,
		Format:    canonical,
		Cols:      uint32(s.spec.Cols),
		Rows:      uint32(s.spec.Rows),
		Text:      text,
		Title:     s.title,
	}, nil
}

// captureFinalSnapshotsLocked saves plain, styled, VT, and HTML snapshots
// right before s.term is closed on session exit.
func (s *Session) captureFinalSnapshotsLocked() {
	s.finalPlain, _ = s.snapshotLocked(false)
	s.finalStyled, _ = s.snapshotLocked(true)
	if text, err := s.term.FormatString(gostty.FormatOptions{
		Format: gostty.FormatterFormatVt,
	}); err == nil {
		s.finalVT = &protocol.Snapshot{
			SessionId: s.spec.ID,
			Cols:      uint32(s.spec.Cols),
			Rows:      uint32(s.spec.Rows),
			Text:      text,
			Styled:    true,
			Title:     s.title,
		}
	}
	if text, err := s.term.FormatString(gostty.FormatOptions{
		Format:         gostty.FormatterFormatHtml,
		ResolvePalette: true,
	}); err == nil {
		s.finalHTML = &protocol.Snapshot{
			SessionId: s.spec.ID,
			Cols:      uint32(s.spec.Cols),
			Rows:      uint32(s.spec.Rows),
			Text:      text,
			Styled:    true,
			Title:     s.title,
		}
	}
}

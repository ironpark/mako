package runner

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// key is what the editor makes of the bytes it is fed, besides text.
type key int

const (
	keyNone   key = iota
	keySubmit     // Enter: the text is a message
	keyCancel     // Ctrl-C
	keyEOF        // Ctrl-D on an empty line
)

// editor is the message being typed. It takes a terminal's bytes in raw
// mode, with pastes bracketed: a line break in one is text, where Enter
// submits. The cursor stays at the end.
type editor struct {
	text      []rune
	pasting   bool
	pendingCR bool   // a '\r' at the end of the prior paste chunk, waiting to see if '\n' follows
	pending   []byte // an escape sequence or rune not whole yet
}

// hasLoneEsc reports whether only a single ESC byte is waiting for a sequence.
func (e *editor) hasLoneEsc() bool {
	return len(e.pending) == 1 && e.pending[0] == 0x1b
}

// dropLoneEsc discards a lone pending ESC byte after a short idle timeout.
func (e *editor) dropLoneEsc() {
	if e.hasLoneEsc() {
		e.pending = nil
	}
}

// feed takes bytes up to the first key that is not text, and returns it
// with the bytes after it.
func (e *editor) feed(b []byte) (key, []byte) {
	b = append(e.pending, b...)
	e.pending = nil
	for len(b) > 0 {
		if b[0] == 0x1b {
			n := escapeLen(b)
			if n == 0 {
				e.pending = bytes.Clone(b)
				return keyNone, nil
			}
			switch string(b[:n]) {
			case pasteStart:
				e.pasting = true
				e.pendingCR = false
			case pasteEnd:
				e.pasting = false
				e.pendingCR = false
			}
			b = b[n:]
			continue
		}
		if !utf8.FullRune(b) {
			e.pending = bytes.Clone(b)
			return keyNone, nil
		}
		r, n := utf8.DecodeRune(b)
		b = b[n:]
		switch {
		case e.pasting:
			if e.pendingCR {
				e.pendingCR = false
				if r == '\n' {
					continue
				}
			}
			switch {
			case r == '\r':
				r = '\n'
				if len(b) > 0 {
					if b[0] == '\n' {
						b = b[1:]
					}
				} else {
					e.pendingCR = true
				}
			case r != '\n' && r != '\t' && unicode.IsControl(r):
				continue
			}
			e.text = append(e.text, r)
		case r == '\r':
			return keySubmit, b
		case r == '\n':
			e.text = append(e.text, '\n') // Ctrl-J, as agents take it
		case r == 0x03:
			return keyCancel, b
		case r == 0x04:
			if len(e.text) == 0 {
				return keyEOF, b
			}
		case r == 0x7f || r == 0x08:
			if len(e.text) > 0 {
				e.text = e.text[:len(e.text)-1]
			}
		case r == 0x15: // Ctrl-U
			e.text = nil
		case !unicode.IsControl(r):
			e.text = append(e.text, r)
		}
	}
	return keyNone, nil
}

// take is the message, and empties the editor.
func (e *editor) take() string {
	s := strings.TrimSpace(string(e.text))
	e.text = nil
	return s
}

// line shows the message in one row of width cells: its end, or how long
// it is when it has more than one line.
func (e *editor) line(width int) string {
	s := string(e.text)
	if n := strings.Count(strings.TrimSpace(s), "\n"); n > 0 {
		return fmt.Sprintf("[%d lines]", n+1)
	}
	s = strings.NewReplacer("\t", " ", "\n", " ").Replace(s)
	runes, cells := []rune(s), 0
	for i := len(runes) - 1; i >= 0; i-- {
		if cells += cellsOf(runes[i]); cells > width {
			return string(runes[i+1:])
		}
	}
	return s
}

// cellsOf is how wide r may be drawn: two cells from Hangul on, where the
// wide scripts start. Too wide a guess only shows less of a long line.
func cellsOf(r rune) int {
	if r >= 0x1100 {
		return 2
	}
	return 1
}

// escapeLen is how long the escape sequence b starts with is, 0 while it
// is not whole. A lone ESC followed by another ESC (such as a bracketed paste
// arriving after a stray Esc), a non-ASCII UTF-8 byte, or a control key like
// Enter/Ctrl-C/Ctrl-D consumes only the stray ESC byte. An embedded ESC inside
// an unfinished CSI sequence ends the malformed sequence right before it.
func escapeLen(b []byte) int {
	if len(b) == 1 {
		return 0
	}
	if b[1] >= 0x80 {
		return 1
	}
	switch b[1] {
	case 0x1b, '\r', '\n', 0x03, 0x04:
		return 1
	case '[':
		for i := 2; i < len(b); i++ {
			if b[i] == 0x1b {
				return i
			}
			if b[i] >= 0x40 && b[i] <= 0x7e {
				return i + 1
			}
		}
		return 0
	case 'O':
		if len(b) < 3 {
			return 0
		}
		if b[2] == 0x1b {
			return 2
		}
		return 3
	}
	return 2
}

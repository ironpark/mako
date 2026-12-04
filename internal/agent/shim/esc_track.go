package shim

import "github.com/ironpark/mako/internal/wire/shimwire"

type vtState uint8

const (
	vtGround vtState = iota
	vtEscape
	vtCSI
	vtString
)

type escTracker struct {
	state      vtState
	escInterm  bool
	isOSC      bool
	stringEsc  bool
	utf8Remain uint8
	csiLen     int
	csiBuf     [64]byte
	modes      shimwire.TrackedModes
}

func (t *escTracker) feedByte(b byte) bool {
	if b == 0x18 || b == 0x1a { // CAN / SUB cancel any in-flight sequence.
		t.resetSeq()
		return true
	}
	switch t.state {
	case vtGround:
		if b == 0x1b {
			t.state = vtEscape
			t.escInterm = false
			t.utf8Remain = 0
			return false
		}
		return t.feedUTF8(b)
	case vtEscape:
		if b == 0x1b {
			t.escInterm = false
			return false
		}
		if b >= 0x20 && b <= 0x2f {
			t.escInterm = true
			return false
		}
		if !t.escInterm {
			switch b {
			case '[':
				t.state, t.csiLen = vtCSI, 0
				return false
			case ']', 'P', '_', '^', 'X':
				t.state, t.isOSC, t.stringEsc = vtString, b == ']', false
				return false
			}
		}
		if b >= 0x30 && b <= 0x7e {
			if !t.escInterm && b == 'c' {
				t.modes = shimwire.TrackedModes{}
			}
			t.state = vtGround
			return true
		}
		return false
	case vtCSI:
		if b == 0x1b {
			t.state, t.escInterm = vtEscape, false
			return false
		}
		if b >= 0x20 && b <= 0x3f {
			if t.csiLen < len(t.csiBuf) {
				t.csiBuf[t.csiLen] = b
				t.csiLen++
			}
			return false
		}
		if b >= 0x40 && b <= 0x7e {
			t.applyCSI(t.csiBuf[:t.csiLen], b)
			t.state = vtGround
			return true
		}
		return false
	case vtString:
		if t.stringEsc {
			if b == '\\' {
				t.state, t.stringEsc = vtGround, false
				return true
			}
			// ESC followed by a non-backslash byte aborts the string sequence
			// and begins a fresh escape sequence instead of trapping in vtString.
			t.state = vtEscape
			t.stringEsc = false
			t.escInterm = false
			return t.feedByte(b)
		}
		if b == 0x07 && t.isOSC {
			t.state = vtGround
			return true
		}
		if b == 0x1b {
			t.stringEsc = true
		}
		return false
	}
	return false
}

func (t *escTracker) resetSeq() {
	t.state = vtGround
	t.escInterm = false
	t.stringEsc = false
	t.utf8Remain = 0
	t.csiLen = 0
}

func (t *escTracker) feedUTF8(b byte) bool {
	if t.utf8Remain > 0 {
		if b&0xC0 == 0x80 {
			t.utf8Remain--
			return t.utf8Remain == 0
		}
		t.utf8Remain = 0
	}
	switch {
	case b < 0x80:
		return true
	case b >= 0xC2 && b <= 0xDF:
		t.utf8Remain = 1
	case b >= 0xE0 && b <= 0xEF:
		t.utf8Remain = 2
	case b >= 0xF0 && b <= 0xF4:
		t.utf8Remain = 3
	default:
		return true
	}
	return false
}

func (t *escTracker) applyCSI(params []byte, final byte) {
	if (final == 'h' || final == 'l') && len(params) > 1 && params[0] == '?' {
		enable := final == 'h'
		cur := 0
		hasDigit := false
		for _, c := range append(params[1:], ';') {
			if c >= '0' && c <= '9' {
				cur = cur*10 + int(c-'0')
				hasDigit = true
				continue
			}
			if hasDigit {
				switch cur {
				case 1049, 1047, 47:
					t.modes.AltScreen = enable
				case 2004:
					t.modes.BracketedPaste = enable
				}
			}
			cur, hasDigit = 0, false
		}
		return
	}
	if final == 'u' && len(params) > 0 {
		switch params[0] {
		case '>':
			t.modes.KittyKbdDepth++
		case '<':
			n := 0
			for _, c := range params[1:] {
				if c >= '0' && c <= '9' {
					n = n*10 + int(c-'0')
				} else {
					break
				}
			}
			t.modes.KittyKbdDepth = max(0, t.modes.KittyKbdDepth-max(1, n))
		}
	}
}

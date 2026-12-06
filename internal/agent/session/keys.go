package session

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"
	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var errNoKeyEncoding = errors.New("key has no encoding in the terminal's current keyboard mode")

var namedKeyTable = map[string]input.Key{
	"enter":      input.KeyEnter,
	"return":     input.KeyEnter,
	"cr":         input.KeyEnter,
	"kpenter":    input.KeyNumpadEnter,
	"tab":        input.KeyTab,
	"esc":        input.KeyEscape,
	"escape":     input.KeyEscape,
	"space":      input.KeySpace,
	"spc":        input.KeySpace,
	"backspace":  input.KeyBackspace,
	"bs":         input.KeyBackspace,
	"bspace":     input.KeyBackspace,
	"delete":     input.KeyDelete,
	"del":        input.KeyDelete,
	"dc":         input.KeyDelete,
	"insert":     input.KeyInsert,
	"ins":        input.KeyInsert,
	"ic":         input.KeyInsert,
	"home":       input.KeyHome,
	"end":        input.KeyEnd,
	"pageup":     input.KeyPageUp,
	"pgup":       input.KeyPageUp,
	"ppage":      input.KeyPageUp,
	"pagedown":   input.KeyPageDown,
	"pgdn":       input.KeyPageDown,
	"pgdown":     input.KeyPageDown,
	"npage":      input.KeyPageDown,
	"up":         input.KeyArrowUp,
	"arrowup":    input.KeyArrowUp,
	"down":       input.KeyArrowDown,
	"arrowdown":  input.KeyArrowDown,
	"left":       input.KeyArrowLeft,
	"arrowleft":  input.KeyArrowLeft,
	"right":      input.KeyArrowRight,
	"arrowright": input.KeyArrowRight,
	"f1":         input.KeyF1,
	"f2":         input.KeyF2,
	"f3":         input.KeyF3,
	"f4":         input.KeyF4,
	"f5":         input.KeyF5,
	"f6":         input.KeyF6,
	"f7":         input.KeyF7,
	"f8":         input.KeyF8,
	"f9":         input.KeyF9,
	"f10":        input.KeyF10,
	"f11":        input.KeyF11,
	"f12":        input.KeyF12,
	"f13":        input.KeyF13,
	"f14":        input.KeyF14,
	"f15":        input.KeyF15,
	"f16":        input.KeyF16,
	"f17":        input.KeyF17,
	"f18":        input.KeyF18,
	"f19":        input.KeyF19,
	"f20":        input.KeyF20,
	"f21":        input.KeyF21,
	"f22":        input.KeyF22,
	"f23":        input.KeyF23,
	"f24":        input.KeyF24,
}

var shiftedASCIIBase = map[byte]byte{
	'!': '1', '@': '2', '#': '3', '$': '4', '%': '5',
	'^': '6', '&': '7', '*': '8', '(': '9', ')': '0',
	'_': '-', '+': '=', '{': '[', '}': ']', '|': '\\',
	':': ';', '"': '\'', '<': ',', '>': '.', '?': '/',
	'~': '`',
}

var unshiftedASCIIShifted = func() map[byte]byte {
	m := make(map[byte]byte, len(shiftedASCIIBase))
	for shifted, base := range shiftedASCIIBase {
		m[base] = shifted
	}
	return m
}()

// ParseKeyToken parses a CLI key token such as "Enter", "Ctrl+C", "C-d",
// "Shift+Tab", "Alt+x", or a single ASCII character into a KeyEvent and UTF-8 text.
func ParseKeyToken(tok string) (input.KeyEvent, string, error) {
	if tok == "" {
		return input.KeyEvent{}, "", errors.New("empty key token")
	}
	if tok == " " {
		return input.KeyEvent{
			Action:             input.KeyActionPress,
			Key:                input.KeySpace,
			UnshiftedCodepoint: ' ',
		}, " ", nil
	}

	raw := strings.TrimSpace(tok)
	if raw == "" {
		return input.KeyEvent{}, "", errors.New("empty key token")
	}

	// Caret notation ("^@".."^_" and "^?") maps to the corresponding C0/DEL control key.
	if len(raw) == 2 && raw[0] == '^' {
		ch := raw[1]
		if ch >= 'a' && ch <= 'z' {
			ch = ch - 'a' + 'A'
		}
		switch {
		case ch == '@':
			return parseSingleKeyWithMods("space", input.KeyMods{Ctrl: true})
		case ch == 'I':
			return input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyTab}, "", nil
		case ch == 'M':
			return input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyEnter}, "", nil
		case ch == '[':
			return input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyEscape}, "", nil
		case ch == '?':
			return input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyBackspace}, "", nil
		case (ch >= 'A' && ch <= 'Z') || ch == '\\' || ch == ']' || ch == '^' || ch == '_':
			return parseSingleKeyWithMods(string(ch), input.KeyMods{Ctrl: true})
		}
	}

	mods, keyPart, err := splitKeyModifiers(raw)
	if err != nil {
		return input.KeyEvent{}, "", fmt.Errorf("invalid key %q: %w", tok, err)
	}
	ev, text, err := parseSingleKeyWithMods(keyPart, mods)
	if err != nil {
		return input.KeyEvent{}, "", fmt.Errorf("invalid key %q: %w", tok, err)
	}
	return ev, text, nil
}

func splitKeyModifiers(raw string) (input.KeyMods, string, error) {
	var mods input.KeyMods
	rest := raw
	for len(rest) > 1 {
		prefix, after, sep, ok := cutModifierPrefix(rest)
		if !ok {
			break
		}
		if after == "" {
			// Trailing separator means the separator itself is the key (for example "ctrl++").
			break
		}
		if !applyModifier(&mods, prefix, sep == '-') {
			break
		}
		rest = after
	}
	if rest == "" {
		return mods, "", errors.New("missing key name")
	}
	return mods, rest, nil
}

func cutModifierPrefix(s string) (prefix, after string, sep byte, ok bool) {
	idx := strings.IndexAny(s, "+-")
	if idx <= 0 {
		return "", "", 0, false
	}
	return s[:idx], s[idx+1:], s[idx], true
}

func applyModifier(mods *input.KeyMods, token string, hyphen bool) bool {
	switch strings.ToLower(token) {
	case "ctrl", "control":
		mods.Ctrl = true
		return true
	case "alt", "opt", "option", "meta":
		mods.Alt = true
		return true
	case "shift":
		mods.Shift = true
		return true
	case "super", "cmd", "command", "win":
		mods.Super = true
		return true
	case "c":
		if hyphen {
			mods.Ctrl = true
			return true
		}
	case "m":
		if hyphen {
			mods.Alt = true
			return true
		}
	case "s":
		if hyphen {
			mods.Shift = true
			return true
		}
	}
	return false
}

func parseSingleKeyWithMods(keyPart string, mods input.KeyMods) (input.KeyEvent, string, error) {
	lower := strings.ToLower(keyPart)
	if lower == "btab" || lower == "backtab" {
		mods.Shift = true
		return input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    input.KeyTab,
			Mods:   mods,
		}, "", nil
	}
	if lower == "plus" {
		keyPart = "+"
	} else if lower == "minus" {
		keyPart = "-"
	} else if k, ok := namedKeyTable[lower]; ok {
		ev := input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    k,
			Mods:   mods,
		}
		text := ""
		if k == input.KeySpace {
			ev.UnshiftedCodepoint = ' '
			if !mods.Super {
				text = " "
			}
		}
		return ev, text, nil
	}

	if len(keyPart) == 1 && keyPart[0] >= 0x21 && keyPart[0] <= 0x7e {
		ch := keyPart[0]
		unshifted := ch
		if ch >= 'A' && ch <= 'Z' {
			unshifted = byte(unicode.ToLower(rune(ch)))
			if !mods.Ctrl && !mods.Super {
				mods.Shift = true
			}
		} else if base, shifted := shiftedASCIIBase[ch]; shifted {
			unshifted = base
			mods.Shift = true
		}
		k, ok := input.KeyFromASCII(unshifted)
		if !ok {
			return input.KeyEvent{}, "", fmt.Errorf("unsupported character %q", keyPart)
		}
		ev := input.KeyEvent{
			Action:             input.KeyActionPress,
			Key:                k,
			Mods:               mods,
			UnshiftedCodepoint: rune(unshifted),
		}
		text := ""
		if !mods.Super {
			if mods.Shift {
				ev.ConsumedMods.Shift = true
				if ch >= 'a' && ch <= 'z' {
					text = string(rune(unicode.ToUpper(rune(ch))))
				} else if shifted, ok := unshiftedASCIIShifted[ch]; ok {
					text = string(shifted)
				} else {
					text = string(ch)
				}
			} else {
				text = string(unshifted)
			}
		}
		return ev, text, nil
	}

	if k, err := input.ParseKey(lower); err == nil && k != input.KeyUnidentified {
		return input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    k,
			Mods:   mods,
		}, "", nil
	}
	return input.KeyEvent{}, "", fmt.Errorf("unknown key %q", keyPart)
}

// EncodeNamedKeys encodes CLI key names against the session's live terminal
// keyboard modes.
func (s *Session) EncodeNamedKeys(names []string) ([]byte, error) {
	if len(names) == 0 {
		return nil, nil
	}
	type parsedKey struct {
		name string
		ev   input.KeyEvent
		text string
	}
	parsed := make([]parsedKey, 0, len(names))
	for _, name := range names {
		ev, text, err := ParseKeyToken(name)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, parsedKey{name: name, ev: ev, text: text})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != protocol.StateRunning {
		return nil, errors.New("session: exited")
	}
	var buf bytes.Buffer
	term := s.term.Terminal()
	for _, pk := range parsed {
		if err := encodeKeyToken(&buf, term, pk.ev, pk.text); err != nil {
			if errors.Is(err, errNoKeyEncoding) {
				return nil, fmt.Errorf("key %q has no encoding in the terminal's current keyboard mode", pk.name)
			}
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func encodeKeyToken(dst *bytes.Buffer, term *gostty.Terminal, ev input.KeyEvent, text string) error {
	var tmp bytes.Buffer
	if err := input.EncodeKey(&tmp, term, ev, text); err != nil {
		return err
	}
	encoded := tmp.Bytes()
	if len(encoded) == 0 {
		return errNoKeyEncoding
	}
	// In legacy mode (Kitty keyboard protocol off), ghostty emits CSI 64;5u for
	// Ctrl+@ / Ctrl+Shift+2 instead of the C0 NUL byte expected by legacy shells
	// and editors. Preserve Kitty sequences whenever Kitty flags are active.
	if ev.Mods == (input.KeyMods{Ctrl: true, Shift: true}) && text == "@" && string(encoded) == "\x1b[64;5u" && kitty.Flags(term) == 0 {
		dst.WriteByte(0x00)
		return nil
	}
	// libghostty built for macOS takes Alt for the Option key, which types
	// text, so under the Kitty associated-text flag it names the text of an
	// Alt chord (CSI 120;3;120u) where every other build leaves it out
	// (CSI 120;3u). A key token's Alt is the modifier: drop the text so a
	// token encodes to the same bytes on every node.
	if ev.Mods.Alt && text != "" {
		encoded = dropKittyAssociatedText(encoded)
	}
	// In legacy mode when alt_esc_prefix is off, gostty drops the Alt modifier on
	// printable text. Prepend ESC so Alt+<char> / M-<char> works in shells and REPLs
	// while preserving Kitty keyboard protocol sequences unchanged.
	if ev.Mods.Alt && !ev.Mods.Ctrl && !ev.Mods.Super && text != "" && string(encoded) == text {
		dst.WriteByte('\x1b')
	}
	dst.Write(encoded)
	return nil
}

// dropKittyAssociatedText returns the Kitty CSI u sequence seq without its
// third parameter, the text the key types. Any other sequence is returned
// as it is.
func dropKittyAssociatedText(seq []byte) []byte {
	const csi = "\x1b["
	if !bytes.HasPrefix(seq, []byte(csi)) || !bytes.HasSuffix(seq, []byte("u")) {
		return seq
	}
	params := seq[len(csi) : len(seq)-1]
	mods := bytes.IndexByte(params, ';')
	if mods < 0 {
		return seq
	}
	text := bytes.IndexByte(params[mods+1:], ';')
	if text < 0 {
		return seq
	}
	end := len(csi) + mods + 1 + text
	return append(seq[:end:end], 'u')
}

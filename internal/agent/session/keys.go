package session

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"
	"github.com/ironpark/mako/internal/agent"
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != protocol.StateRunning || s.term == nil {
		return nil, errors.New("session: exited")
	}
	return encodeNamedKeysWithTerm(s.term.Terminal(), names)
}

func encodeNamedKeysWithTerm(term *gostty.Terminal, names []string) ([]byte, error) {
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
	var buf bytes.Buffer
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

var keymapEnvKeys = []string{
	"HOME",
	"USERPROFILE",
	"XDG_CONFIG_HOME",
	"CLAUDE_CONFIG_DIR",
	"CODEX_HOME",
}

func (s *Session) keymapEnvLocked() map[string]string {
	if len(s.env) == 0 && len(s.spec.Env) == 0 {
		return nil
	}
	out := make(map[string]string, len(keymapEnvKeys))
	if len(s.env) > 0 {
		// Seed explicit empty strings so unset agent home overrides in the
		// child environment do not fall back to the daemon's os.Getenv.
		for _, k := range keymapEnvKeys {
			out[k] = ""
		}
		for _, kv := range s.env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			for _, want := range keymapEnvKeys {
				if k == want {
					out[k] = v
					break
				}
			}
		}
	}
	for _, k := range keymapEnvKeys {
		if v, ok := s.spec.Env[k]; ok {
			out[k] = v
		}
	}
	return out
}

// KeymapContext builds an agent.KeymapContext for this session using its
// effective environment, project directory, and live terminal key encoder.
func (s *Session) KeymapContext() agent.KeymapContext {
	s.mu.Lock()
	env := s.keymapEnvLocked()
	project := s.spec.Project
	hasTerm := s.state == protocol.StateRunning && s.term != nil && !s.headless
	s.mu.Unlock()

	var enc agent.KeyEncoder
	if hasTerm {
		enc = s.EncodeNamedKeys
	}
	return agent.KeymapContext{
		Env:     env,
		Project: project,
		Encode:  enc,
	}
}

// keymapContextLocked builds a lock-free agent.KeymapContext while s.mu is held.
func (s *Session) keymapContextLocked() agent.KeymapContext {
	var enc agent.KeyEncoder
	if s.state == protocol.StateRunning && s.term != nil && !s.headless {
		term := s.term.Terminal()
		enc = func(names []string) ([]byte, error) {
			return encodeNamedKeysWithTerm(term, names)
		}
	}
	return agent.KeymapContext{
		Env:     s.keymapEnvLocked(),
		Project: s.spec.Project,
		Encode:  enc,
	}
}

// libghostty on darwin fixes macos_option_as_alt = .false in
// Options.fromTerminal, which makes Alt-modified key encoding diverge from
// Linux in three places:
//  1. Kitty + AssociatedText (flag 16): darwin treats Option as text-composing
//     and appends a 3rd ;text parameter (e.g. CSI 120;3;120u), whereas Linux
//     omits it (CSI 120;3u).
//  2. modifyOtherKeys 2 (CSI > 4 ; 2 m): darwin drops the Alt modifier on
//     printable keys instead of emitting CSI 27;<mod>;<codepoint>~.
//  3. Legacy Alt+Super+<printable>: darwin outputs 0 bytes, whereas Linux with
//     mode 1036 enabled drops Super and emits ESC + UnshiftedCodepoint.
//
// We normalize all three by terminal mode and output shape without runtime.GOOS
// branching so key encoding is identical across platforms.

// kittyWithoutText strips the 3rd semicolon-separated parameter (;text) from a
// Kitty CSI keyboard sequence ending in 'u' or '~'. Sequences that are not
// Kitty CSI sequences or have 2 or fewer parameters are returned unchanged.
// When the 2nd (modifier) parameter is empty (e.g. "ESC[120;;120u"), the
// trailing empty separator is also removed ("ESC[120u").
func kittyWithoutText(seq []byte) []byte {
	if len(seq) < 4 || seq[0] != '\x1b' || seq[1] != '[' {
		return seq
	}
	final := seq[len(seq)-1]
	if final != 'u' && final != '~' {
		return seq
	}
	params := seq[2 : len(seq)-1]
	for _, b := range params {
		if (b < '0' || b > '9') && b != ';' && b != ':' {
			return seq
		}
	}
	semi1 := bytes.IndexByte(params, ';')
	if semi1 < 0 {
		return seq
	}
	relSemi2 := bytes.IndexByte(params[semi1+1:], ';')
	if relSemi2 < 0 {
		return seq
	}
	semi2 := semi1 + 1 + relSemi2
	keep := params[:semi2]
	if semi2 == semi1+1 {
		keep = params[:semi1]
	}
	out := make([]byte, 0, 2+len(keep)+1)
	out = append(out, '\x1b', '[')
	out = append(out, keep...)
	out = append(out, final)
	return out
}

// modifyOtherKeys2 reports whether term is currently in xterm modifyOtherKeys
// level 2 mode by probing how Shift+Space encodes. Encoding does not mutate
// terminal state.
func modifyOtherKeys2(term *gostty.Terminal) bool {
	var b bytes.Buffer
	err := input.EncodeKey(&b, term, input.KeyEvent{
		Action:             input.KeyActionPress,
		Key:                input.KeySpace,
		Mods:               input.KeyMods{Shift: true},
		UnshiftedCodepoint: ' ',
	}, " ")
	return err == nil && b.String() == "\x1b[27;2;32~"
}

func singleCodepoint(ev input.KeyEvent, text string) (rune, bool) {
	if text != "" {
		r, size := utf8.DecodeRuneInString(text)
		if r != utf8.RuneError && size == len(text) {
			return r, true
		}
		return 0, false
	}
	if ev.Mods.Ctrl && ev.UnshiftedCodepoint != 0 {
		return ev.UnshiftedCodepoint, true
	}
	return 0, false
}

func encodeKeyToken(dst *bytes.Buffer, term *gostty.Terminal, ev input.KeyEvent, text string) error {
	var tmp bytes.Buffer
	if err := input.EncodeKey(&tmp, term, ev, text); err != nil {
		return err
	}
	encoded := tmp.Bytes()

	var kittyFlags kitty.KeyFlags
	if ev.Mods.Alt || ev.Mods.Super || (ev.Mods.Ctrl && ev.Mods.Shift) {
		kittyFlags = kitty.Flags(term)
	}

	// Printable keys with Super have no portable legacy encoding; return
	// errNoKeyEncoding uniformly before the 0-byte check so Linux (mode 1036)
	// and darwin agree on Alt+Super+<printable>.
	if ev.Mods.Super && (ev.UnshiftedCodepoint != 0 || text != "") && kittyFlags == 0 {
		return errNoKeyEncoding
	}

	if ev.Mods.Alt && !ev.Mods.Super && kittyFlags == 0 && modifyOtherKeys2(term) {
		if cp, ok := singleCodepoint(ev, text); ok {
			mod := 1
			if ev.Mods.Shift {
				mod += 1
			}
			if ev.Mods.Alt {
				mod += 2
			}
			if ev.Mods.Ctrl {
				mod += 4
			}
			fmt.Fprintf(dst, "\x1b[27;%d;%d~", mod, cp)
			return nil
		}
	}

	if len(encoded) == 0 {
		return errNoKeyEncoding
	}

	if ev.Mods.Alt && kittyFlags != 0 {
		encoded = kittyWithoutText(encoded)
	}

	// In legacy mode (Kitty keyboard protocol off), ghostty emits CSI 64;5u for
	// Ctrl+@ / Ctrl+Shift+2 instead of the C0 NUL byte expected by legacy shells
	// and editors. Preserve Kitty sequences whenever Kitty flags are active.
	if ev.Mods == (input.KeyMods{Ctrl: true, Shift: true}) && text == "@" && string(encoded) == "\x1b[64;5u" && kittyFlags == 0 {
		dst.WriteByte(0x00)
		return nil
	}

	// In legacy mode when alt_esc_prefix is off (or on darwin where
	// macos_option_as_alt is false), gostty drops the Alt modifier on printable
	// text. Prepend ESC so Alt+<char> / M-<char> works in shells and REPLs
	// without double-prefixing when mode 1036 already emitted ESC+<char>.
	if ev.Mods.Alt && !ev.Mods.Ctrl && !ev.Mods.Super && kittyFlags == 0 && text != "" && string(encoded) == text {
		dst.WriteByte('\x1b')
	}
	dst.Write(encoded)
	return nil
}

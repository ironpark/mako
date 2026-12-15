// Package keymap parses, normalizes, resolves, validates, and matches GUI
// keyboard chords, multi-step key sequences, and named modal key modes.
//
// It is a pure stdlib-only L1 wire package shared by internal/app/gui and
// cmd/mako so CLI inspection (`mako keymap`) and live GUI dispatch evaluate
// the exact same key grammar, platform defaults, and conflict rules.
package keymap

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

// Key identifies a physical keyboard key using the same US-layout key names as
// ggui / ggwd.
type Key uint16

const (
	KeyNone Key = iota
	KeyA
	KeyB
	KeyC
	KeyD
	KeyE
	KeyF
	KeyG
	KeyH
	KeyI
	KeyJ
	KeyK
	KeyL
	KeyM
	KeyN
	KeyO
	KeyP
	KeyQ
	KeyR
	KeyS
	KeyT
	KeyU
	KeyV
	KeyW
	KeyX
	KeyY
	KeyZ
	KeyArrowDown
	KeyArrowLeft
	KeyArrowRight
	KeyArrowUp
	KeyBackquote
	KeyBackslash
	KeyBackspace
	KeyBracketLeft
	KeyBracketRight
	KeyComma
	KeyContextMenu
	KeyDelete
	KeyDigit0
	KeyDigit1
	KeyDigit2
	KeyDigit3
	KeyDigit4
	KeyDigit5
	KeyDigit6
	KeyDigit7
	KeyDigit8
	KeyDigit9
	KeyEnd
	KeyEnter
	KeyEqual
	KeyEscape
	KeyF1
	KeyF2
	KeyF3
	KeyF4
	KeyF5
	KeyF6
	KeyF7
	KeyF8
	KeyF9
	KeyF10
	KeyF11
	KeyF12
	KeyF13
	KeyF14
	KeyF15
	KeyF16
	KeyF17
	KeyF18
	KeyF19
	KeyF20
	KeyF21
	KeyF22
	KeyF23
	KeyF24
	KeyHome
	KeyInsert
	KeyIntlBackslash
	KeyMinus
	KeyNumpad0
	KeyNumpad1
	KeyNumpad2
	KeyNumpad3
	KeyNumpad4
	KeyNumpad5
	KeyNumpad6
	KeyNumpad7
	KeyNumpad8
	KeyNumpad9
	KeyNumpadAdd
	KeyNumpadDecimal
	KeyNumpadDivide
	KeyNumpadEnter
	KeyNumpadEqual
	KeyNumpadMultiply
	KeyNumpadSubtract
	KeyPageDown
	KeyPageUp
	KeyPause
	KeyPeriod
	KeyPrintScreen
	KeyQuote
	KeySemicolon
	KeySlash
	KeySpace
	KeyTab
)

var keyCanonicalNames = map[Key]string{
	KeyA:              "A",
	KeyB:              "B",
	KeyC:              "C",
	KeyD:              "D",
	KeyE:              "E",
	KeyF:              "F",
	KeyG:              "G",
	KeyH:              "H",
	KeyI:              "I",
	KeyJ:              "J",
	KeyK:              "K",
	KeyL:              "L",
	KeyM:              "M",
	KeyN:              "N",
	KeyO:              "O",
	KeyP:              "P",
	KeyQ:              "Q",
	KeyR:              "R",
	KeyS:              "S",
	KeyT:              "T",
	KeyU:              "U",
	KeyV:              "V",
	KeyW:              "W",
	KeyX:              "X",
	KeyY:              "Y",
	KeyZ:              "Z",
	KeyArrowDown:      "ArrowDown",
	KeyArrowLeft:      "ArrowLeft",
	KeyArrowRight:     "ArrowRight",
	KeyArrowUp:        "ArrowUp",
	KeyBackquote:      "Backquote",
	KeyBackslash:      "Backslash",
	KeyBackspace:      "Backspace",
	KeyBracketLeft:    "BracketLeft",
	KeyBracketRight:   "BracketRight",
	KeyComma:          "Comma",
	KeyContextMenu:    "ContextMenu",
	KeyDelete:         "Delete",
	KeyDigit0:         "Digit0",
	KeyDigit1:         "Digit1",
	KeyDigit2:         "Digit2",
	KeyDigit3:         "Digit3",
	KeyDigit4:         "Digit4",
	KeyDigit5:         "Digit5",
	KeyDigit6:         "Digit6",
	KeyDigit7:         "Digit7",
	KeyDigit8:         "Digit8",
	KeyDigit9:         "Digit9",
	KeyEnd:            "End",
	KeyEnter:          "Enter",
	KeyEqual:          "Equal",
	KeyEscape:         "Escape",
	KeyF1:             "F1",
	KeyF2:             "F2",
	KeyF3:             "F3",
	KeyF4:             "F4",
	KeyF5:             "F5",
	KeyF6:             "F6",
	KeyF7:             "F7",
	KeyF8:             "F8",
	KeyF9:             "F9",
	KeyF10:            "F10",
	KeyF11:            "F11",
	KeyF12:            "F12",
	KeyF13:            "F13",
	KeyF14:            "F14",
	KeyF15:            "F15",
	KeyF16:            "F16",
	KeyF17:            "F17",
	KeyF18:            "F18",
	KeyF19:            "F19",
	KeyF20:            "F20",
	KeyF21:            "F21",
	KeyF22:            "F22",
	KeyF23:            "F23",
	KeyF24:            "F24",
	KeyHome:           "Home",
	KeyInsert:         "Insert",
	KeyIntlBackslash:  "IntlBackslash",
	KeyMinus:          "Minus",
	KeyNumpad0:        "Numpad0",
	KeyNumpad1:        "Numpad1",
	KeyNumpad2:        "Numpad2",
	KeyNumpad3:        "Numpad3",
	KeyNumpad4:        "Numpad4",
	KeyNumpad5:        "Numpad5",
	KeyNumpad6:        "Numpad6",
	KeyNumpad7:        "Numpad7",
	KeyNumpad8:        "Numpad8",
	KeyNumpad9:        "Numpad9",
	KeyNumpadAdd:      "NumpadAdd",
	KeyNumpadDecimal:  "NumpadDecimal",
	KeyNumpadDivide:   "NumpadDivide",
	KeyNumpadEnter:    "NumpadEnter",
	KeyNumpadEqual:    "NumpadEqual",
	KeyNumpadMultiply: "NumpadMultiply",
	KeyNumpadSubtract: "NumpadSubtract",
	KeyPageDown:       "PageDown",
	KeyPageUp:         "PageUp",
	KeyPause:          "Pause",
	KeyPeriod:         "Period",
	KeyPrintScreen:    "PrintScreen",
	KeyQuote:          "Quote",
	KeySemicolon:      "Semicolon",
	KeySlash:          "Slash",
	KeySpace:          "Space",
	KeyTab:            "Tab",
}

var keyByLowerName = func() map[string]Key {
	m := make(map[string]Key, len(keyCanonicalNames))
	for k, name := range keyCanonicalNames {
		m[strings.ToLower(name)] = k
	}
	return m
}()

var keyAliases = map[string]Key{
	"esc":    KeyEscape,
	"return": KeyEnter,
	"up":     KeyArrowUp,
	"down":   KeyArrowDown,
	"left":   KeyArrowLeft,
	"right":  KeyArrowRight,
	"plus":   KeyEqual,
	"minus":  KeyMinus,
	"del":    KeyDelete,
	"pgup":   KeyPageUp,
	"pgdn":   KeyPageDown,
	"bksp":   KeyBackspace,
	"-":      KeyMinus,
	"=":      KeyEqual,
	"+":      KeyEqual,
	",":      KeyComma,
	".":      KeyPeriod,
	"/":      KeySlash,
	";":      KeySemicolon,
	"'":      KeyQuote,
	"[":      KeyBracketLeft,
	"]":      KeyBracketRight,
	"\\":     KeyBackslash,
	"`":      KeyBackquote,
	"0":      KeyDigit0,
	"1":      KeyDigit1,
	"2":      KeyDigit2,
	"3":      KeyDigit3,
	"4":      KeyDigit4,
	"5":      KeyDigit5,
	"6":      KeyDigit6,
	"7":      KeyDigit7,
	"8":      KeyDigit8,
	"9":      KeyDigit9,
}

// shiftedKeyAliases maps US-layout shifted punctuation characters (such as `%`
// or `"` used in tmux bindings) to their underlying physical key + Shift.
var shiftedKeyAliases = map[string]Key{
	"!":       KeyDigit1,
	"@":       KeyDigit2,
	"#":       KeyDigit3,
	"$":       KeyDigit4,
	"%":       KeyDigit5,
	"^":       KeyDigit6,
	"&":       KeyDigit7,
	"*":       KeyDigit8,
	"(":       KeyDigit9,
	")":       KeyDigit0,
	"_":       KeyMinus,
	"{":       KeyBracketLeft,
	"}":       KeyBracketRight,
	"|":       KeyBackslash,
	":":       KeySemicolon,
	"\"":      KeyQuote,
	"<":       KeyComma,
	"lt":      KeyComma,
	"less":    KeyComma,
	">":       KeyPeriod,
	"\\>":     KeyPeriod,
	"gt":      KeyPeriod,
	"greater": KeyPeriod,
	"?":       KeySlash,
	"~":       KeyBackquote,
}

// modifierOnlyKeyNames are physical modifier/lock keys that cannot stand as the
// terminal key of a shortcut chord.
var modifierOnlyKeyNames = map[string]bool{
	"alt":          true,
	"altleft":      true,
	"altright":     true,
	"capslock":     true,
	"control":      true,
	"controlleft":  true,
	"controlright": true,
	"meta":         true,
	"metaleft":     true,
	"metaright":    true,
	"numlock":      true,
	"scrolllock":   true,
	"shift":        true,
	"shiftleft":    true,
	"shiftright":   true,
}

var keySymbols = map[Key][2]string{
	KeyEnter:        {"Enter", "↩"},
	KeyEscape:       {"Esc", "⎋"},
	KeyTab:          {"Tab", "⇥"},
	KeyBackspace:    {"Backspace", "⌫"},
	KeyDelete:       {"Del", "⌦"},
	KeySpace:        {"Space", "Space"},
	KeyArrowUp:      {"Up", "↑"},
	KeyArrowDown:    {"Down", "↓"},
	KeyArrowLeft:    {"Left", "←"},
	KeyArrowRight:   {"Right", "→"},
	KeyPageUp:       {"PgUp", "⇞"},
	KeyPageDown:     {"PgDn", "⇟"},
	KeyHome:         {"Home", "↖"},
	KeyEnd:          {"End", "↘"},
	KeyComma:        {",", ","},
	KeyPeriod:       {".", "."},
	KeySlash:        {"/", "/"},
	KeySemicolon:    {";", ";"},
	KeyQuote:        {"'", "'"},
	KeyBracketLeft:  {"[", "["},
	KeyBracketRight: {"]", "]"},
	KeyBackslash:    {"\\", "\\"},
	KeyMinus:        {"-", "-"},
	KeyEqual:        {"=", "="},
	KeyBackquote:    {"`", "`"},
}

// String returns the canonical ggwd key name (for example "A", "Digit5", "F1").
func (k Key) String() string {
	return keyCanonicalNames[k]
}

// IsFunction reports whether k is F1 through F24.
func (k Key) IsFunction() bool {
	return k >= KeyF1 && k <= KeyF24
}

// KeyFromName resolves a key by its canonical name (case-insensitive).
func KeyFromName(name string) (Key, bool) {
	k, ok := keyByLowerName[strings.ToLower(strings.TrimSpace(name))]
	return k, ok
}

// NormalizePlatform normalizes a GOOS / --platform identifier ("darwin",
// "linux", "windows"). Empty defaults to runtime.GOOS.
func NormalizePlatform(platform string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(platform))
	switch p {
	case "":
		return runtime.GOOS, nil
	case "darwin", "macos", "osx":
		return "darwin", nil
	case "linux":
		return "linux", nil
	case "windows", "win":
		return "windows", nil
	default:
		return "", fmt.Errorf("unsupported platform %q (want darwin, linux, or windows)", platform)
	}
}

// Mods represents held modifier keys.
type Mods struct {
	Ctrl  bool
	Alt   bool
	Shift bool
	Meta  bool
}

// Modified reports whether any non-Shift modifier (Ctrl, Alt, or Meta) is held.
func (m Mods) Modified() bool {
	return m.Ctrl || m.Alt || m.Meta
}

// Chord is a single key press with modifiers, such as "cmd+s", "ctrl+b",
// "shift+digit5", or "h".
type Chord struct {
	Key  Key
	Mods Mods
	// Cmd represents the platform command modifier: Meta on darwin, Ctrl on
	// linux and windows.
	Cmd bool
}

// Modified reports whether c holds a modifier other than Shift.
func (c Chord) Modified() bool {
	return c.Cmd || c.Mods.Modified()
}

// Held returns the concrete physical modifiers held when pressing c on
// platform ("darwin" maps Cmd to Meta; all other platforms map Cmd to Ctrl).
func (c Chord) Held(platform string) Mods {
	m := c.Mods
	if c.Cmd {
		if isDarwinPlatform(platform) {
			m.Meta = true
		} else {
			m.Ctrl = true
		}
	}
	return m
}

// SameOn reports whether c and other correspond to the exact same physical key
// and held modifiers on platform.
func (c Chord) SameOn(other Chord, platform string) bool {
	return c.Key != KeyNone && c.Key == other.Key && c.Held(platform) == other.Held(platform)
}

// IsPlainEscape reports whether c is unmodified Escape.
func (c Chord) IsPlainEscape() bool {
	return c.Key == KeyEscape && !c.Cmd && c.Mods == (Mods{})
}

// String formats c in canonical ParseChord form ("cmd+ctrl+alt+meta+shift+key").
func (c Chord) String() string {
	if c.Key == KeyNone {
		return ""
	}
	var parts []string
	if c.Cmd {
		parts = append(parts, "cmd")
	}
	if c.Mods.Ctrl {
		parts = append(parts, "ctrl")
	}
	if c.Mods.Alt {
		parts = append(parts, "alt")
	}
	if c.Mods.Meta {
		parts = append(parts, "meta")
	}
	if c.Mods.Shift {
		parts = append(parts, "shift")
	}
	parts = append(parts, strings.ToLower(c.Key.String()))
	return strings.Join(parts, "+")
}

// Label formats c for human display on platform ("⇧⌘S" on darwin,
// "Ctrl+Shift+S" on linux/windows).
func (c Chord) Label(platform string) string {
	if c.Key == KeyNone {
		return ""
	}
	mac := isDarwinPlatform(platform)
	m := c.Held(platform)
	held := [4]bool{m.Ctrl, m.Alt, m.Shift, m.Meta}
	key := keyDisplayLabel(c.Key, mac)
	if mac {
		var b strings.Builder
		for i, sym := range [4]string{"⌃", "⌥", "⇧", "⌘"} {
			if held[i] {
				b.WriteString(sym)
			}
		}
		return b.String() + key
	}
	var parts []string
	for i, name := range [4]string{"Ctrl", "Alt", "Shift", "Win"} {
		if held[i] {
			parts = append(parts, name)
		}
	}
	return strings.Join(append(parts, key), "+")
}

func isDarwinPlatform(platform string) bool {
	if strings.TrimSpace(platform) == "" {
		return runtime.GOOS == "darwin"
	}
	return strings.EqualFold(strings.TrimSpace(platform), "darwin") ||
		strings.EqualFold(strings.TrimSpace(platform), "macos") ||
		strings.EqualFold(strings.TrimSpace(platform), "osx")
}

func keyDisplayLabel(k Key, mac bool) string {
	switch {
	case k >= KeyA && k <= KeyZ:
		return string(rune('A' + (k - KeyA)))
	case k >= KeyDigit0 && k <= KeyDigit9:
		return string(rune('0' + (k - KeyDigit0)))
	}
	if s, ok := keySymbols[k]; ok {
		if mac {
			return s[1]
		}
		return s[0]
	}
	return k.String()
}

// ParseChord parses a single key chord such as "cmd+s", "ctrl+shift+5", "%",
// "escape", or "h", normalizing whitespace and modifier order.
func ParseChord(raw string) (Chord, error) {
	var c Chord
	s := strings.TrimSpace(raw)
	if s == "" {
		return c, errors.New("empty chord")
	}
	if s == "+" {
		c.Key = KeyEqual
		return c, nil
	}
	rawParts := strings.Split(s, "+")
	// Handle trailing "++" (e.g. "ctrl++" or "ctrl + +") meaning the plus key.
	if len(rawParts) >= 3 && strings.TrimSpace(rawParts[len(rawParts)-1]) == "" && strings.TrimSpace(rawParts[len(rawParts)-2]) == "" {
		rawParts = append(rawParts[:len(rawParts)-2], "plus")
	}
	for i, rawPart := range rawParts {
		p := strings.ToLower(strings.TrimSpace(rawPart))
		if p == "" {
			return Chord{}, fmt.Errorf("empty token in chord %q", raw)
		}
		last := i == len(rawParts)-1
		if !last {
			switch p {
			case "cmd", "command", "super":
				c.Cmd = true
			case "ctrl", "control":
				c.Mods.Ctrl = true
			case "alt", "option", "opt":
				c.Mods.Alt = true
			case "shift":
				c.Mods.Shift = true
			case "meta", "win":
				c.Mods.Meta = true
			default:
				return Chord{}, fmt.Errorf("unknown modifier %q in chord %q", rawPart, raw)
			}
			continue
		}
		switch p {
		case "cmd", "command", "super", "ctrl", "control", "alt", "option", "opt", "shift", "meta", "win":
			return Chord{}, fmt.Errorf("chord %q names only modifiers", raw)
		}
		if modifierOnlyKeyNames[p] {
			return Chord{}, fmt.Errorf("chord %q uses modifier-only key %q", raw, rawPart)
		}
		if sk, ok := shiftedKeyAliases[p]; ok {
			c.Key = sk
			c.Mods.Shift = true
			return c, nil
		}
		k, ok := keyAliases[p]
		if !ok {
			k, ok = KeyFromName(p)
		}
		if !ok || k == KeyNone {
			return Chord{}, fmt.Errorf("unknown key %q in chord %q", rawPart, raw)
		}
		c.Key = k
	}
	if c.Key == KeyNone {
		return Chord{}, fmt.Errorf("chord %q names no key", raw)
	}
	return c, nil
}

// Sequence is an ordered 1-or-more step key sequence separated by '>' (for
// example "cmd+t", "ctrl+b>c", or "ctrl+b>w>h").
type Sequence struct {
	Steps []Chord
}

// ParseSequence parses a single chord or multi-step '>' key sequence,
// normalizing whitespace and modifier order across every step.
// To bind '>' (Shift+Period) inside a sequence, use "gt", "greater",
// "shift+.", "shift+period", or escape it as `\>`.
func ParseSequence(raw string) (Sequence, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Sequence{}, errors.New("empty key sequence")
	}
	rawSteps := splitSequenceSteps(raw)
	steps := make([]Chord, 0, len(rawSteps))
	for i, rs := range rawSteps {
		stepText := strings.TrimSpace(rs)
		if stepText == "" {
			return Sequence{}, fmt.Errorf("empty step %d in key sequence %q", i+1, raw)
		}
		ch, err := ParseChord(stepText)
		if err != nil {
			return Sequence{}, err
		}
		steps = append(steps, ch)
	}
	return Sequence{Steps: steps}, nil
}

// splitSequenceSteps splits raw on unescaped '>' step separators while
// preserving `\>` when used as the terminal key of a step (such as `\>` or
// `ctrl+b>\>` or `ctrl+b > \> > c`), without breaking `ctrl+\>c` where `\` is
// the Backslash key of step 1.
func splitSequenceSteps(raw string) []string {
	var steps []string
	start := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != '>' {
			continue
		}
		if i > start && raw[i-1] == '\\' {
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
				j++
			}
			if j == len(raw) || raw[j] == '>' {
				continue
			}
		}
		steps = append(steps, raw[start:i])
		start = i + 1
	}
	steps = append(steps, raw[start:])
	return steps
}

// ParseNormalSequence parses and validates a binding for normal mode:
//   - Plain "escape" is reserved for cancelling dialogs/settings/sequences.
//   - The leading chord (step 1) must carry a non-Shift modifier (Cmd, Ctrl,
//     Alt, Meta) or be a function key (F1-F24) so normal typing in terminals
//     and editors is preserved; subsequent steps in a 2+ step sequence may be
//     any valid key chord (such as "c" in "ctrl+b>c" or "shift+5" in
//     "ctrl+b>shift+5").
func ParseNormalSequence(raw string) (Sequence, error) {
	seq, err := ParseSequence(raw)
	if err != nil {
		return Sequence{}, err
	}
	first := seq.Steps[0]
	if len(seq.Steps) == 1 && first.IsPlainEscape() {
		return Sequence{}, errors.New("escape is reserved and cannot be bound in normal mode")
	}
	if !first.Modified() && !first.Key.IsFunction() {
		if len(seq.Steps) == 1 {
			return Sequence{}, fmt.Errorf("normal-mode shortcut %q must use a modifier (cmd, ctrl, alt, meta) or function key", raw)
		}
		return Sequence{}, fmt.Errorf("normal-mode sequence %q must start with a modified chord or function key", raw)
	}
	for i, st := range seq.Steps {
		if i > 0 && st.IsPlainEscape() {
			return Sequence{}, fmt.Errorf("sequence %q cannot use escape as step %d (escape cancels pending sequences)", raw, i+1)
		}
	}
	return seq, nil
}

// ParseModeSequence parses and validates a binding inside a named modal key
// mode. Modal modes permit bare keys (such as "h", "j", "k", "l") as well as
// modified chords and multi-step sequences, while reserving plain "escape" for
// exiting the modal mode cleanly.
func ParseModeSequence(raw string) (Sequence, error) {
	seq, err := ParseSequence(raw)
	if err != nil {
		return Sequence{}, err
	}
	for i, st := range seq.Steps {
		if st.IsPlainEscape() {
			if i == 0 && len(seq.Steps) == 1 {
				return Sequence{}, errors.New("escape is reserved to exit modal key modes cleanly")
			}
			return Sequence{}, fmt.Errorf("sequence %q cannot use escape as step %d (escape exits modal key modes)", raw, i+1)
		}
	}
	return seq, nil
}

// IsMultiStep reports whether s has two or more chord steps.
func (s Sequence) IsMultiStep() bool {
	return len(s.Steps) > 1
}

// String formats s in canonical '>' form (for example "ctrl+b>c").
func (s Sequence) String() string {
	if len(s.Steps) == 0 {
		return ""
	}
	if len(s.Steps) == 1 {
		return s.Steps[0].String()
	}
	parts := make([]string, len(s.Steps))
	for i, st := range s.Steps {
		parts[i] = st.String()
	}
	return strings.Join(parts, ">")
}

// Label formats s for UI/CLI display on platform (for example "⌃B › C" on
// darwin or "Ctrl+B › C" on linux/windows).
func (s Sequence) Label(platform string) string {
	if len(s.Steps) == 0 {
		return ""
	}
	if len(s.Steps) == 1 {
		return s.Steps[0].Label(platform)
	}
	parts := make([]string, len(s.Steps))
	for i, st := range s.Steps {
		parts[i] = st.Label(platform)
	}
	return strings.Join(parts, " › ")
}

// SameOn reports whether s and other match the exact same physical key sequence
// on platform.
func (s Sequence) SameOn(other Sequence, platform string) bool {
	if len(s.Steps) == 0 || len(s.Steps) != len(other.Steps) {
		return false
	}
	for i := range s.Steps {
		if !s.Steps[i].SameOn(other.Steps[i], platform) {
			return false
		}
	}
	return true
}

// HasPrefixOn reports whether prefix is a strict prefix of s on platform
// (0 < len(prefix.Steps) < len(s.Steps)).
func (s Sequence) HasPrefixOn(prefix Sequence, platform string) bool {
	if len(prefix.Steps) == 0 || len(prefix.Steps) >= len(s.Steps) {
		return false
	}
	for i := range prefix.Steps {
		if !s.Steps[i].SameOn(prefix.Steps[i], platform) {
			return false
		}
	}
	return true
}

// FormatLabel formats a raw chord or '>' sequence string for platform,
// returning raw unchanged if it cannot be parsed.
func FormatLabel(raw, platform string) string {
	seq, err := ParseSequence(raw)
	if err != nil {
		return raw
	}
	return seq.Label(platform)
}

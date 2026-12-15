package agent

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// KeyEncoder encodes a sequence of key tokens (such as []string{"Ctrl+X", "Enter"}
// or []string{"Shift+Tab"}) against a terminal's active keyboard protocol flags.
type KeyEncoder func(names []string) ([]byte, error)

// KeymapContext carries the session environment, project directory, and live
// terminal key encoder needed to resolve and encode user-configured TUI
// keybindings without reading the host user's ambient home directory.
type KeymapContext struct {
	Env     map[string]string
	Project string
	Encode  KeyEncoder
}

// EncodeKeys encodes names through km.Encode when provided, falling back to
// standard legacy xterm key encoding when km.Encode is nil.
func (km KeymapContext) EncodeKeys(names []string) ([]byte, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if km.Encode != nil {
		return km.Encode(names)
	}
	return LegacyEncodeTokens(names)
}

// EncodeChord parses chord into canonical key tokens and encodes them via km.
func (km KeymapContext) EncodeChord(chord string) ([]byte, error) {
	tokens, ok := NormalizeChordTokens(chord)
	if !ok {
		return nil, fmt.Errorf("invalid key chord %q", chord)
	}
	return km.EncodeKeys(tokens)
}

// KeymapModes is an optional extension of Modes for agents whose mode-cycling
// keybinding can be customized or unbound in user config files.
type KeymapModes interface {
	Modes
	// ModeKeyFor returns the encoded key sequence that cycles modes in km, or
	// nil when mode cycling is unbound in the user's keymap.
	ModeKeyFor(km KeymapContext) []byte
	// ModeFallbackCommand returns a slash command that enters targetMode when
	// ModeKeyFor is unbound (for example, "/plan" for "plan"), or "" if none.
	ModeFallbackCommand(targetMode string, km KeymapContext) string
}

// KeymapRecaller is an optional extension of Recaller that resolves overlay and
// subagent navigation keys against the user's keymap and terminal keyboard mode.
type KeymapRecaller interface {
	Recaller
	RecallFor(screen string, km KeymapContext) []byte
}

// KeymapInterrupter is an optional capability for drivers whose interrupt /
// cancel shortcut can be customized in user keybinding files.
type KeymapInterrupter interface {
	InterruptFor(km KeymapContext) []byte
}

// InterruptFor resolves the terminal key sequence that interrupts an active turn
// on driver d using km's environment and terminal keyboard mode.
func InterruptFor(d Driver, km KeymapContext) []byte {
	if ki, ok := d.(KeymapInterrupter); ok {
		return ki.InterruptFor(km)
	}
	if i, ok := d.(Interrupter); ok {
		return i.Interrupt()
	}
	if b, err := km.EncodeKeys([]string{"Escape"}); err == nil && len(b) > 0 {
		return b
	}
	return []byte{0x1b}
}

// KeymapSideQuestion is an optional extension of SideQuestion that resolves the
// overlay-dismiss shortcut against the user's keymap and terminal keyboard mode.
type KeymapSideQuestion interface {
	SideQuestion
	SideQuestionDismissFor(screen string, km KeymapContext) []byte
}

// SubmitMode selects how a prompt is submitted to an agent while a turn is active.
type SubmitMode uint8

const (
	// SubmitDefault submits normally (standard Enter at an idle prompt).
	SubmitDefault SubmitMode = iota
	// SubmitSteer steers or interrupts the active turn immediately.
	SubmitSteer
	// SubmitQueue queues the message as a follow-up for the next turn.
	SubmitQueue
)

// QueueSteer is implemented by PTY agents that support distinct Queue vs. Steer
// submission bindings while a turn is working.
type QueueSteer interface {
	SubmitKeys(mode SubmitMode, km KeymapContext) ([]byte, error)
}

// Canonical agent-agnostic TUI action identifiers exposed on AgentControls.TuiActions
// and triggered via Send.TuiAction.
const (
	TUIActionRewind           = "rewind"
	TUIActionToggleTranscript = "toggle_transcript"
	TUIActionBackgroundTasks  = "background_tasks"
	TUIActionArtifactReview   = "artifact_review"
)

// TUIAction describes one resolved TUI action supported by an agent session in
// its current keymap configuration.
type TUIAction struct {
	ID      string   // one of TUIAction*
	Keys    []string // resolved key tokens for Session.EncodeNamedKeys, if key-bound
	Command string   // slash command fallback (e.g. "/rewind", "/artifact")
}

// TUIActions is implemented by PTY drivers that expose high-value interactive
// terminal actions (rewind menu, transcript toggle, background tasks, artifact
// review) resolved against the user's keybindings.
type TUIActions interface {
	TUIActions(km KeymapContext) []TUIAction
}

type parsedStep struct {
	ctrl, alt, shift, super bool
	key                     string // canonical base key name (lowercase for named/ASCII letters)
}

func (p parsedStep) canonical() string {
	var parts []string
	if p.ctrl {
		parts = append(parts, "ctrl")
	}
	if p.alt {
		parts = append(parts, "alt")
	}
	if p.shift {
		parts = append(parts, "shift")
	}
	if p.super {
		parts = append(parts, "super")
	}
	parts = append(parts, p.key)
	return strings.Join(parts, "+")
}

func (p parsedStep) token() string {
	var parts []string
	if p.ctrl {
		parts = append(parts, "Ctrl")
	}
	if p.alt {
		parts = append(parts, "Alt")
	}
	if p.shift {
		parts = append(parts, "Shift")
	}
	if p.super {
		parts = append(parts, "Super")
	}
	parts = append(parts, tokenKeyName(p.key))
	return strings.Join(parts, "+")
}

func tokenKeyName(key string) string {
	switch key {
	case "enter":
		return "Enter"
	case "tab":
		return "Tab"
	case "escape":
		return "Escape"
	case "space":
		return "Space"
	case "backspace":
		return "Backspace"
	case "delete":
		return "Delete"
	case "insert":
		return "Insert"
	case "home":
		return "Home"
	case "end":
		return "End"
	case "pageup":
		return "PageUp"
	case "pagedown":
		return "PageDown"
	case "up":
		return "Up"
	case "down":
		return "Down"
	case "left":
		return "Left"
	case "right":
		return "Right"
	case "+":
		return "plus"
	case "-":
		return "minus"
	default:
		if len(key) >= 2 && key[0] == 'f' && key[1] >= '1' && key[1] <= '9' {
			return strings.ToUpper(key)
		}
		return key
	}
}

// NormalizeChordTokens parses a single or multi-step key chord string (such as
// "shift+tab", "ctrl+x enter", "esc esc", "<c-x><cr>", or "opt+arrow_left")
// into a slice of key tokens accepted by Session.EncodeNamedKeys.
func NormalizeChordTokens(chord string) ([]string, bool) {
	steps, ok := parseChordSteps(chord)
	if !ok {
		return nil, false
	}
	out := make([]string, len(steps))
	for i, st := range steps {
		out[i] = st.token()
	}
	return out, true
}

// CanonicalChord normalizes a key chord string into a stable lowercase form
// (for example, "Shift-Tab", "backtab", and "back_tab" all become "shift+tab",
// and "Esc Esc" becomes "escape escape") so user unbinds and overrides match
// defaults reliably regardless of spelling.
func CanonicalChord(chord string) string {
	steps, ok := parseChordSteps(chord)
	if !ok {
		return ""
	}
	out := make([]string, len(steps))
	for i, st := range steps {
		out[i] = st.canonical()
	}
	return strings.Join(out, " ")
}

func parseChordSteps(chord string) ([]parsedStep, bool) {
	if chord == " " {
		return []parsedStep{{key: "space"}}, true
	}
	s := strings.TrimSpace(chord)
	if s == "" {
		return nil, false
	}
	rawParts := splitRawSteps(s)
	if len(rawParts) == 0 {
		return nil, false
	}
	steps := make([]parsedStep, 0, len(rawParts))
	for _, raw := range rawParts {
		st, ok := parseSingleStep(raw)
		if !ok {
			return nil, false
		}
		steps = append(steps, st)
	}
	return steps, true
}

// splitRawSteps splits whitespace-separated chord steps as well as adjacent
// angle-bracket tokens like "<c-x><cr>".
func splitRawSteps(s string) []string {
	var out []string
	for _, field := range strings.Fields(s) {
		for len(field) > 0 {
			if field[0] == '<' {
				if end := strings.IndexByte(field, '>'); end > 1 {
					out = append(out, field[1:end])
					field = field[end+1:]
					continue
				}
			}
			out = append(out, field)
			break
		}
	}
	return out
}

var chordShiftedBase = map[byte]byte{
	'!': '1', '@': '2', '#': '3', '$': '4', '%': '5',
	'^': '6', '&': '7', '*': '8', '(': '9', ')': '0',
	'_': '-', '+': '=', '{': '[', '}': ']', '|': '\\',
	':': ';', '"': '\'', '<': ',', '>': '.', '?': '/',
	'~': '`',
}

func parseSingleStep(raw string) (parsedStep, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedStep{}, false
	}
	if len(raw) > 2 && raw[0] == '<' && raw[len(raw)-1] == '>' {
		raw = raw[1 : len(raw)-1]
	}

	// Caret notation ("^c", "^[", "^?", "^@").
	if len(raw) == 2 && raw[0] == '^' {
		ch := raw[1]
		if ch >= 'a' && ch <= 'z' {
			ch = ch - 'a' + 'A'
		}
		switch {
		case ch == '@':
			return parsedStep{ctrl: true, key: "space"}, true
		case ch == 'I':
			return parsedStep{key: "tab"}, true
		case ch == 'M':
			return parsedStep{key: "enter"}, true
		case ch == '[':
			return parsedStep{key: "escape"}, true
		case ch == '?':
			return parsedStep{key: "backspace"}, true
		case ch >= 'A' && ch <= 'Z':
			return parsedStep{ctrl: true, key: strings.ToLower(string(ch))}, true
		case ch == '\\' || ch == ']' || ch == '^' || ch == '_':
			return parsedStep{ctrl: true, key: string(ch)}, true
		}
	}

	var st parsedStep
	rest := raw
	for len(rest) > 1 {
		idx := strings.IndexAny(rest, "+-")
		if idx <= 0 {
			break
		}
		prefix, after, sep := rest[:idx], rest[idx+1:], rest[idx]
		if after == "" {
			break
		}
		if !applyStepModifier(&st, prefix, sep == '-') {
			break
		}
		rest = after
	}
	if rest == "" {
		return parsedStep{}, false
	}

	lower := strings.ToLower(rest)
	switch lower {
	case "btab", "backtab", "back_tab":
		st.shift = true
		st.key = "tab"
		return st, true
	case "enter", "return", "cr", "kpenter", "kp_enter":
		st.key = "enter"
		return st, true
	case "tab":
		st.key = "tab"
		return st, true
	case "esc", "escape":
		st.key = "escape"
		return st, true
	case "space", "spc":
		st.key = "space"
		return st, true
	case "backspace", "bs", "bspace":
		st.key = "backspace"
		return st, true
	case "delete", "del", "dc":
		st.key = "delete"
		return st, true
	case "insert", "ins", "ic":
		st.key = "insert"
		return st, true
	case "home":
		st.key = "home"
		return st, true
	case "end":
		st.key = "end"
		return st, true
	case "pageup", "page_up", "pgup", "ppage":
		st.key = "pageup"
		return st, true
	case "pagedown", "page_down", "pgdn", "pgdown", "npage":
		st.key = "pagedown"
		return st, true
	case "up", "arrowup", "arrow_up":
		st.key = "up"
		return st, true
	case "down", "arrowdown", "arrow_down":
		st.key = "down"
		return st, true
	case "left", "arrowleft", "arrow_left":
		st.key = "left"
		return st, true
	case "right", "arrowright", "arrow_right":
		st.key = "right"
		return st, true
	case "plus":
		st.key = "+"
		return st, true
	case "minus":
		st.key = "-"
		return st, true
	}

	if len(lower) >= 2 && len(lower) <= 3 && lower[0] == 'f' {
		n := 0
		valid := true
		for i := 1; i < len(lower); i++ {
			if lower[i] < '0' || lower[i] > '9' {
				valid = false
				break
			}
			n = n*10 + int(lower[i]-'0')
		}
		if valid && n >= 1 && n <= 24 {
			st.key = lower
			return st, true
		}
	}

	if len(rest) == 1 && rest[0] >= 0x21 && rest[0] <= 0x7e {
		ch := rest[0]
		if ch >= 'A' && ch <= 'Z' {
			if !st.ctrl && !st.super {
				st.shift = true
			}
			st.key = string(byte(unicode.ToLower(rune(ch))))
			return st, true
		}
		if base, shifted := chordShiftedBase[ch]; shifted && (st.ctrl || st.alt || st.super || st.shift) {
			st.shift = true
			st.key = string(base)
			return st, true
		}
		st.key = string(ch)
		return st, true
	}

	return parsedStep{}, false
}

func applyStepModifier(st *parsedStep, token string, hyphen bool) bool {
	switch strings.ToLower(token) {
	case "ctrl", "control":
		st.ctrl = true
		return true
	case "alt", "opt", "option", "meta":
		st.alt = true
		return true
	case "shift":
		st.shift = true
		return true
	case "super", "cmd", "command", "win":
		st.super = true
		return true
	case "c":
		if hyphen {
			st.ctrl = true
			return true
		}
	case "m", "a":
		if hyphen {
			st.alt = true
			return true
		}
	case "s":
		if hyphen {
			st.shift = true
			return true
		}
	}
	return false
}

// LegacyEncodeTokens encodes normalized key tokens using standard xterm legacy
// sequences when no live session terminal encoder is attached.
func LegacyEncodeTokens(names []string) ([]byte, error) {
	var buf bytes.Buffer
	for _, name := range names {
		st, ok := parseSingleStep(name)
		if !ok {
			return nil, fmt.Errorf("invalid key %q", name)
		}
		if st.super {
			return nil, fmt.Errorf("key %q has no encoding in legacy terminal mode", name)
		}
		if err := legacyEncodeStep(&buf, st, name); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func legacyEncodeStep(dst *bytes.Buffer, st parsedStep, raw string) error {
	modNum := 1
	if st.shift {
		modNum += 1
	}
	if st.alt {
		modNum += 2
	}
	if st.ctrl {
		modNum += 4
	}

	switch st.key {
	case "enter":
		if modNum == 1 {
			dst.WriteByte('\r')
			return nil
		}
		if st.alt && !st.ctrl && !st.shift {
			dst.WriteString("\x1b\r")
			return nil
		}
		return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
	case "tab":
		if modNum == 1 {
			dst.WriteByte('\t')
			return nil
		}
		if st.shift && !st.ctrl && !st.alt {
			dst.WriteString("\x1b[Z")
			return nil
		}
		if st.alt && !st.ctrl && !st.shift {
			dst.WriteString("\x1b\t")
			return nil
		}
		return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
	case "escape":
		if modNum == 1 {
			dst.WriteByte(0x1b)
			return nil
		}
		if st.alt && !st.ctrl && !st.shift {
			dst.WriteString("\x1b\x1b")
			return nil
		}
		return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
	case "backspace":
		if modNum == 1 {
			dst.WriteByte(0x7f)
			return nil
		}
		if st.alt && !st.ctrl && !st.shift {
			dst.WriteString("\x1b\x7f")
			return nil
		}
		return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
	case "space":
		if st.ctrl && !st.shift {
			if st.alt {
				dst.WriteByte(0x1b)
			}
			dst.WriteByte(0x00)
			return nil
		}
		if st.alt && !st.ctrl {
			dst.WriteString("\x1b ")
			return nil
		}
		if !st.ctrl {
			dst.WriteByte(' ')
			return nil
		}
		return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
	case "up", "down", "right", "left", "home", "end":
		letter := map[string]byte{
			"up": 'A', "down": 'B', "right": 'C', "left": 'D', "home": 'H', "end": 'F',
		}[st.key]
		if modNum > 1 {
			fmt.Fprintf(dst, "\x1b[1;%d%c", modNum, letter)
		} else {
			fmt.Fprintf(dst, "\x1b[%c", letter)
		}
		return nil
	case "insert", "delete", "pageup", "pagedown":
		code := map[string]int{
			"insert": 2, "delete": 3, "pageup": 5, "pagedown": 6,
		}[st.key]
		if modNum > 1 {
			fmt.Fprintf(dst, "\x1b[%d;%d~", code, modNum)
		} else {
			fmt.Fprintf(dst, "\x1b[%d~", code)
		}
		return nil
	}

	if len(st.key) == 1 {
		ch := st.key[0]
		if st.ctrl {
			c0, ok := legacyCtrlChar(ch, st.shift)
			if !ok {
				return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
			}
			if st.alt {
				dst.WriteByte(0x1b)
			}
			dst.WriteByte(c0)
			return nil
		}
		out := ch
		if st.shift {
			if ch >= 'a' && ch <= 'z' {
				out = ch - 'a' + 'A'
			} else {
				for shifted, base := range chordShiftedBase {
					if base == ch {
						out = shifted
						break
					}
				}
			}
		}
		if st.alt {
			dst.WriteByte(0x1b)
		}
		dst.WriteByte(out)
		return nil
	}
	return errors.New("unsupported legacy key")
}

func legacyCtrlChar(ch byte, shift bool) (byte, bool) {
	if ch >= 'a' && ch <= 'z' {
		if shift {
			return 0, false
		}
		return ch - 'a' + 1, true
	}
	switch ch {
	case '2':
		if shift {
			return 0x00, true
		}
	case '6':
		if shift {
			return 0x1e, true
		}
	case '-':
		if shift {
			return 0x1f, true
		}
	case '@':
		return 0x00, true
	case '[':
		if !shift {
			return 0x1b, true
		}
	case '\\':
		if !shift {
			return 0x1c, true
		}
	case ']':
		if !shift {
			return 0x1d, true
		}
	case '^':
		return 0x1e, true
	case '_':
		return 0x1f, true
	}
	return 0, false
}

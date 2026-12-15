package agent

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"github.com/ironpark/gostty/input"
)

// KeyEncoder encodes a sequence of key tokens (such as []string{"Ctrl+x", "Enter"}
// or []string{"Shift+Tab"}) against a terminal's active keyboard protocol flags.
type KeyEncoder func(names []string) ([]byte, error)

// KeymapContext carries the session environment, project directory, direct-SSH
// remote flag, and live terminal key encoder needed to resolve and encode
// user-configured TUI keybindings without reading the host user's ambient home
// directory. When Remote is true or Env is nil, keymap loaders immediately use
// clean built-in defaults without touching local host config files.
type KeymapContext struct {
	Env     map[string]string
	Project string
	Remote  bool
	Encode  KeyEncoder
}

// KeymapHome extracts the explicit HOME (or USERPROFILE on Windows) from a
// session's KeymapContext.Env without ever falling back to os.UserHomeDir() or
// os.Getenv(). Returns "" when env is nil or carries no home directory.
func KeymapHome(env map[string]string) string {
	if env == nil {
		return ""
	}
	if h := strings.TrimSpace(env["HOME"]); h != "" {
		return h
	}
	if runtime.GOOS == "windows" {
		if h := strings.TrimSpace(env["USERPROFILE"]); h != "" {
			return h
		}
	}
	return ""
}

// KeymapEnv looks up key strictly inside env without falling back to os.Getenv.
// Returns "" when env is nil or key is unset.
func KeymapEnv(env map[string]string, key string) string {
	if env == nil {
		return ""
	}
	return strings.TrimSpace(env[key])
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

// EncodeSteps encodes each chord step token individually so callers writing
// multi-step chords (such as "Escape Escape" or "Escape q") can insert an
// inter-step Escape gap instead of collapsing ESC + <next> into Alt+<next>.
func (km KeymapContext) EncodeSteps(tokens []string) ([][]byte, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	steps := make([][]byte, 0, len(tokens))
	for _, tok := range tokens {
		b, err := km.EncodeKeys([]string{tok})
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("key %q encoded to empty sequence", tok)
		}
		steps = append(steps, b)
	}
	return steps, nil
}

// JoinChordSteps concatenates encoded chord steps into a single flat byte slice.
func JoinChordSteps(steps [][]byte) []byte {
	if len(steps) == 0 {
		return nil
	}
	if len(steps) == 1 {
		return steps[0]
	}
	return bytes.Join(steps, nil)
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

// KeymapStepModes is an optional extension of KeymapModes that returns
// per-step encoded chord slices so multi-step Escape-prefixed bindings honor
// inter-step timing gaps.
type KeymapStepModes interface {
	KeymapModes
	ModeStepsFor(km KeymapContext) [][]byte
}

// KeymapRecaller is an optional extension of Recaller that resolves overlay and
// subagent navigation keys against the user's keymap and terminal keyboard mode.
type KeymapRecaller interface {
	Recaller
	RecallFor(screen string, km KeymapContext) []byte
}

// KeymapStepRecaller is an optional extension of KeymapRecaller that returns
// per-step encoded chord slices.
type KeymapStepRecaller interface {
	KeymapRecaller
	RecallStepsFor(screen string, km KeymapContext) [][]byte
}

// OverlayDetector is implemented by PTY drivers that can detect whether an
// overlay, modal picker, transcript viewer, or sub-agent view covers the main
// prompt, independent of user keybinding unbinds or environment files.
type OverlayDetector interface {
	HasOverlayView(screen string) bool
}

// KeymapInterrupter is an optional capability for drivers whose interrupt /
// cancel shortcut can be customized in user keybinding files.
type KeymapInterrupter interface {
	InterruptFor(km KeymapContext) []byte
}

// KeymapStepInterrupter is an optional extension of KeymapInterrupter that
// returns per-step encoded chord slices.
type KeymapStepInterrupter interface {
	KeymapInterrupter
	InterruptStepsFor(km KeymapContext) [][]byte
}

// InterruptStepsFor resolves the per-step terminal key sequence that interrupts
// an active turn on driver d using km's environment and terminal keyboard mode.
func InterruptStepsFor(d Driver, km KeymapContext) [][]byte {
	if ksi, ok := d.(KeymapStepInterrupter); ok {
		return ksi.InterruptStepsFor(km)
	}
	if ki, ok := d.(KeymapInterrupter); ok {
		if b := ki.InterruptFor(km); len(b) > 0 {
			return [][]byte{b}
		}
		return nil
	}
	if i, ok := d.(Interrupter); ok {
		if b := i.Interrupt(); len(b) > 0 {
			return [][]byte{b}
		}
		return nil
	}
	if b, err := km.EncodeKeys([]string{"Escape"}); err == nil && len(b) > 0 {
		return [][]byte{b}
	}
	return [][]byte{{0x1b}}
}

// InterruptFor resolves the terminal key sequence that interrupts an active turn
// on driver d using km's environment and terminal keyboard mode.
func InterruptFor(d Driver, km KeymapContext) []byte {
	return JoinChordSteps(InterruptStepsFor(d, km))
}

// KeymapSideQuestion is an optional extension of SideQuestion that resolves the
// overlay-dismiss shortcut against the user's keymap and terminal keyboard mode.
type KeymapSideQuestion interface {
	SideQuestion
	SideQuestionDismissFor(screen string, km KeymapContext) []byte
}

// KeymapStepSideQuestion is an optional extension of KeymapSideQuestion that
// returns per-step encoded chord slices for overlay dismissal.
type KeymapStepSideQuestion interface {
	KeymapSideQuestion
	SideQuestionDismissStepsFor(screen string, km KeymapContext) [][]byte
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

// QueueSteerSteps is an optional extension of QueueSteer that returns per-step
// encoded chord slices for multi-chord mid-turn submission bindings.
type QueueSteerSteps interface {
	QueueSteer
	SubmitSteps(mode SubmitMode, km KeymapContext) ([][]byte, error)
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

var namedKeyTable = map[string]input.Key{
	"enter":       input.KeyEnter,
	"return":      input.KeyEnter,
	"cr":          input.KeyEnter,
	"kpenter":     input.KeyNumpadEnter,
	"kp_enter":    input.KeyNumpadEnter,
	"tab":         input.KeyTab,
	"esc":         input.KeyEscape,
	"escape":      input.KeyEscape,
	"space":       input.KeySpace,
	"spc":         input.KeySpace,
	"backspace":   input.KeyBackspace,
	"bs":          input.KeyBackspace,
	"bspace":      input.KeyBackspace,
	"delete":      input.KeyDelete,
	"del":         input.KeyDelete,
	"dc":          input.KeyDelete,
	"insert":      input.KeyInsert,
	"ins":         input.KeyInsert,
	"ic":          input.KeyInsert,
	"home":        input.KeyHome,
	"end":         input.KeyEnd,
	"pageup":      input.KeyPageUp,
	"page_up":     input.KeyPageUp,
	"pgup":        input.KeyPageUp,
	"ppage":       input.KeyPageUp,
	"pagedown":    input.KeyPageDown,
	"page_down":   input.KeyPageDown,
	"pgdn":        input.KeyPageDown,
	"pgdown":      input.KeyPageDown,
	"npage":       input.KeyPageDown,
	"up":          input.KeyArrowUp,
	"arrowup":     input.KeyArrowUp,
	"arrow_up":    input.KeyArrowUp,
	"down":        input.KeyArrowDown,
	"arrowdown":   input.KeyArrowDown,
	"arrow_down":  input.KeyArrowDown,
	"left":        input.KeyArrowLeft,
	"arrowleft":   input.KeyArrowLeft,
	"arrow_left":  input.KeyArrowLeft,
	"right":       input.KeyArrowRight,
	"arrowright":  input.KeyArrowRight,
	"arrow_right": input.KeyArrowRight,
	"f1":          input.KeyF1,
	"f2":          input.KeyF2,
	"f3":          input.KeyF3,
	"f4":          input.KeyF4,
	"f5":          input.KeyF5,
	"f6":          input.KeyF6,
	"f7":          input.KeyF7,
	"f8":          input.KeyF8,
	"f9":          input.KeyF9,
	"f10":         input.KeyF10,
	"f11":         input.KeyF11,
	"f12":         input.KeyF12,
	"f13":         input.KeyF13,
	"f14":         input.KeyF14,
	"f15":         input.KeyF15,
	"f16":         input.KeyF16,
	"f17":         input.KeyF17,
	"f18":         input.KeyF18,
	"f19":         input.KeyF19,
	"f20":         input.KeyF20,
	"f21":         input.KeyF21,
	"f22":         input.KeyF22,
	"f23":         input.KeyF23,
	"f24":         input.KeyF24,
}

var chordShiftedBase = map[byte]byte{
	'!': '1', '@': '2', '#': '3', '$': '4', '%': '5',
	'^': '6', '&': '7', '*': '8', '(': '9', ')': '0',
	'_': '-', '+': '=', '{': '[', '}': ']', '|': '\\',
	':': ';', '"': '\'', '<': ',', '>': '.', '?': '/',
	'~': '`',
}

var unshiftedASCIIShifted = func() map[byte]byte {
	m := make(map[byte]byte, len(chordShiftedBase))
	for shifted, base := range chordShiftedBase {
		m[base] = shifted
	}
	return m
}()

// ShiftedASCII maps an unshifted US-ASCII punctuation/digit byte (e.g. '1', '=')
// to its shifted counterpart ('!', '+'), returning (0, false) if none exists.
func ShiftedASCII(b byte) (byte, bool) {
	sc, ok := unshiftedASCIIShifted[b]
	return sc, ok
}

type parsedStep struct {
	ctrl, alt, shift, super bool
	key                     string // canonical base key name (lowercase for named/ASCII letters)
}

func (p parsedStep) mods() input.KeyMods {
	return input.KeyMods{
		Ctrl:  p.ctrl,
		Alt:   p.alt,
		Shift: p.shift,
		Super: p.super,
	}
}

func (p parsedStep) hasAnyModifier() bool {
	return p.ctrl || p.alt || p.shift || p.super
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
		if _, ok := parseFunctionKeyNumber(key); ok {
			return strings.ToUpper(key)
		}
		return key
	}
}

// ParseKeyToken parses a single CLI key token such as "Enter", "Ctrl+C", "C-d",
// "Shift+Tab", "Alt+x", "^C", or a single ASCII character into a gostty
// input.KeyEvent and its associated UTF-8 text. Shared by session.ParseKeyToken
// and internal/agent keymap encoding so modifier, caret, and symbol parsing
// have a single source of truth.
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

	if st, ok := parseCaretStep(raw); ok {
		return stepToKeyEvent(st, raw)
	}

	st, rest, err := splitStepModifiers(raw, false)
	if err != nil {
		return input.KeyEvent{}, "", fmt.Errorf("invalid key %q: %w", tok, err)
	}

	lower := strings.ToLower(rest)
	if lower == "btab" || lower == "backtab" || lower == "back_tab" {
		st.shift = true
		return input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    input.KeyTab,
			Mods:   st.mods(),
		}, "", nil
	}
	if lower == "plus" {
		rest = "+"
	} else if lower == "minus" {
		rest = "-"
	} else if k, ok := namedKeyTable[lower]; ok {
		ev := input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    k,
			Mods:   st.mods(),
		}
		text := ""
		if k == input.KeySpace {
			ev.UnshiftedCodepoint = ' '
			if !st.super {
				text = " "
			}
		}
		return ev, text, nil
	}

	if len(rest) == 1 && rest[0] >= 0x21 && rest[0] <= 0x7e {
		st = finishASCIIStep(st, rest[0], false)
		return stepToKeyEvent(st, rest)
	}

	if k, err := input.ParseKey(lower); err == nil && k != input.KeyUnidentified {
		return input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    k,
			Mods:   st.mods(),
		}, "", nil
	}
	return input.KeyEvent{}, "", fmt.Errorf("invalid key %q: unknown key %q", tok, rest)
}

func stepToKeyEvent(st parsedStep, raw string) (input.KeyEvent, string, error) {
	if k, ok := namedKeyTable[st.key]; ok {
		ev := input.KeyEvent{
			Action: input.KeyActionPress,
			Key:    k,
			Mods:   st.mods(),
		}
		text := ""
		if k == input.KeySpace {
			ev.UnshiftedCodepoint = ' '
			if !st.super {
				text = " "
			}
		}
		return ev, text, nil
	}
	if len(st.key) == 1 {
		unshifted := st.key[0]
		k, ok := input.KeyFromASCII(unshifted)
		if !ok {
			return input.KeyEvent{}, "", fmt.Errorf("unsupported character %q", raw)
		}
		mods := st.mods()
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
				if unshifted >= 'a' && unshifted <= 'z' {
					text = string(rune(unicode.ToUpper(rune(unshifted))))
				} else if shifted, ok := unshiftedASCIIShifted[unshifted]; ok {
					text = string(shifted)
				} else {
					text = string(unshifted)
				}
			} else {
				text = string(unshifted)
			}
		}
		return ev, text, nil
	}
	return input.KeyEvent{}, "", fmt.Errorf("unknown key %q", raw)
}

// NormalizeChordTokens parses a single or multi-step key chord string (such as
// "shift+tab", "ctrl+x enter", "esc esc", "<c-x><cr>", "Alt+O", or
// "opt+arrow_left") into a slice of key tokens accepted by Session.EncodeNamedKeys.
// Letter case is treated as case-insensitive whenever any modifier (ctrl, alt,
// super, shift) is present so Title-Case config bindings like "Alt+O" or "Alt+M"
// do not silently inject Shift.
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
// "Alt+O" and "alt+o" both become "alt+o", "Ctrl++" and "Ctrl+plus" both become
// "ctrl+shift+=", and "Esc Esc" becomes "escape escape") so user unbinds and
// overrides match defaults reliably regardless of spelling.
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
		st, ok := parseSingleStep(raw, true)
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

func parseCaretStep(raw string) (parsedStep, bool) {
	if len(raw) != 2 || raw[0] != '^' {
		return parsedStep{}, false
	}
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
	case (ch >= 'A' && ch <= 'Z') || ch == '\\' || ch == ']' || ch == '^' || ch == '_':
		return finishASCIIStep(parsedStep{ctrl: true}, ch, true), true
	default:
		return parsedStep{}, false
	}
}

func splitStepModifiers(raw string, allowHyphenA bool) (parsedStep, string, error) {
	var st parsedStep
	rest := raw
	for len(rest) > 1 {
		idx := strings.IndexAny(rest, "+-")
		if idx <= 0 {
			break
		}
		prefix, after, sep := rest[:idx], rest[idx+1:], rest[idx]
		if after == "" {
			// Trailing separator means the separator itself is the key (e.g. "ctrl++" or "ctrl+-").
			break
		}
		if !applyStepModifier(&st, prefix, sep == '-', allowHyphenA) {
			break
		}
		rest = after
	}
	if rest == "" {
		return st, "", errors.New("missing key name")
	}
	return st, rest, nil
}

func applyStepModifier(st *parsedStep, token string, hyphen, allowHyphenA bool) bool {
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
	case "m":
		if hyphen {
			st.alt = true
			return true
		}
	case "a":
		if hyphen && allowHyphenA {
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

func finishASCIIStep(st parsedStep, ch byte, chordCaseInsensitive bool) parsedStep {
	if ch >= 'A' && ch <= 'Z' {
		if chordCaseInsensitive {
			if !st.hasAnyModifier() {
				st.shift = true
			}
		} else {
			if !st.ctrl && !st.super {
				st.shift = true
			}
		}
		st.key = string(byte(unicode.ToLower(rune(ch))))
		return st
	}
	if base, shifted := chordShiftedBase[ch]; shifted {
		st.shift = true
		st.key = string(base)
		return st
	}
	st.key = string(ch)
	return st
}

func parseFunctionKeyNumber(lower string) (int, bool) {
	if len(lower) < 2 || len(lower) > 3 || (lower[0] != 'f' && lower[0] != 'F') {
		return 0, false
	}
	if lower[1] < '1' || lower[1] > '9' {
		return 0, false
	}
	for i := 2; i < len(lower); i++ {
		if lower[i] < '0' || lower[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(lower[1:])
	if err != nil || n < 1 || n > 24 {
		return 0, false
	}
	return n, true
}

func canonicalNamedKey(lower string) (string, bool) {
	switch lower {
	case "enter", "return", "cr", "kpenter", "kp_enter":
		return "enter", true
	case "tab":
		return "tab", true
	case "esc", "escape":
		return "escape", true
	case "space", "spc":
		return "space", true
	case "backspace", "bs", "bspace":
		return "backspace", true
	case "delete", "del", "dc":
		return "delete", true
	case "insert", "ins", "ic":
		return "insert", true
	case "home":
		return "home", true
	case "end":
		return "end", true
	case "pageup", "page_up", "pgup", "ppage":
		return "pageup", true
	case "pagedown", "page_down", "pgdn", "pgdown", "npage":
		return "pagedown", true
	case "up", "arrowup", "arrow_up":
		return "up", true
	case "down", "arrowdown", "arrow_down":
		return "down", true
	case "left", "arrowleft", "arrow_left":
		return "left", true
	case "right", "arrowright", "arrow_right":
		return "right", true
	default:
		if _, ok := parseFunctionKeyNumber(lower); ok {
			return strings.ToLower(lower), true
		}
		return "", false
	}
}

func parseSingleStep(raw string, chordCaseInsensitive bool) (parsedStep, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedStep{}, false
	}
	if len(raw) > 2 && raw[0] == '<' && raw[len(raw)-1] == '>' {
		raw = raw[1 : len(raw)-1]
	}

	if st, ok := parseCaretStep(raw); ok {
		return st, true
	}

	st, rest, err := splitStepModifiers(raw, true)
	if err != nil {
		return parsedStep{}, false
	}

	lower := strings.ToLower(rest)
	switch lower {
	case "btab", "backtab", "back_tab":
		st.shift = true
		st.key = "tab"
		return st, true
	case "plus":
		rest = "+"
	case "minus":
		rest = "-"
	default:
		if canon, ok := canonicalNamedKey(lower); ok {
			st.key = canon
			return st, true
		}
	}

	if len(rest) == 1 && rest[0] >= 0x21 && rest[0] <= 0x7e {
		return finishASCIIStep(st, rest[0], chordCaseInsensitive), true
	}

	return parsedStep{}, false
}

// LegacyEncodeTokens encodes key tokens using standard xterm legacy sequences
// when no live session terminal encoder is attached.
func LegacyEncodeTokens(names []string) ([]byte, error) {
	var buf bytes.Buffer
	for _, name := range names {
		if name == " " {
			buf.WriteByte(' ')
			continue
		}
		st, ok := parseSingleStep(name, false)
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

// xtermFKeyTildeCode maps F5..F24 to standard xterm CSI tilde codes.
var xtermFKeyTildeCode = map[int]int{
	5:  15,
	6:  17,
	7:  18,
	8:  19,
	9:  20,
	10: 21,
	11: 23,
	12: 24,
	13: 25,
	14: 26,
	15: 28,
	16: 29,
	17: 31,
	18: 32,
	19: 33,
	20: 34,
	21: 42,
	22: 43,
	23: 44,
	24: 45,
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

	if fn, ok := parseFunctionKeyNumber(st.key); ok {
		if fn >= 1 && fn <= 4 {
			letter := byte('P' + fn - 1)
			if modNum > 1 {
				fmt.Fprintf(dst, "\x1b[1;%d%c", modNum, letter)
			} else {
				fmt.Fprintf(dst, "\x1bO%c", letter)
			}
			return nil
		}
		code := xtermFKeyTildeCode[fn]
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
			} else if shifted, ok := unshiftedASCIIShifted[ch]; ok {
				out = shifted
			}
		}
		if st.alt {
			dst.WriteByte(0x1b)
		}
		dst.WriteByte(out)
		return nil
	}
	return fmt.Errorf("key %q has no encoding in legacy terminal mode", raw)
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

package session

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var errNoKeyEncoding = errors.New("key has no encoding in the terminal's current keyboard mode")

// ParseKeyToken parses a CLI key token such as "Enter", "Ctrl+C", "C-d",
// "Shift+Tab", "Alt+x", or a single ASCII character into a KeyEvent and UTF-8 text.
func ParseKeyToken(tok string) (input.KeyEvent, string, error) {
	return agent.ParseKeyToken(tok)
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
	agent.QueueOnEnterEnv,
}

func (s *Session) keymapEnvLocked() map[string]string {
	if s.spec.Remote {
		return nil
	}
	if len(s.env) == 0 && len(s.spec.Env) == 0 {
		return nil
	}
	out := make(map[string]string, len(keymapEnvKeys))
	// Always seed explicit empty strings so unset agent home overrides never
	// fall back to the daemon host's ambient os.Getenv / os.UserHomeDir.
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
	for _, k := range keymapEnvKeys {
		if v, ok := s.spec.Env[k]; ok {
			out[k] = v
		}
	}
	return out
}

// KeymapContext builds an agent.KeymapContext for this session using its
// effective environment, project directory, and live terminal key encoder.
// For direct-SSH sessions (Spec.Remote == true), Env and Project are omitted so
// keymap resolution uses clean built-in defaults rather than reading the local
// daemon machine's config files.
func (s *Session) KeymapContext() agent.KeymapContext {
	s.mu.Lock()
	remote := s.spec.Remote
	var env map[string]string
	var project string
	if !remote {
		env = s.keymapEnvLocked()
		project = s.spec.Project
	}
	hasTerm := s.state == protocol.StateRunning && s.term != nil && !s.headless
	s.mu.Unlock()

	var enc agent.KeyEncoder
	if hasTerm {
		enc = s.EncodeNamedKeys
	}
	return agent.KeymapContext{
		Env:     env,
		Project: project,
		Remote:  remote,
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

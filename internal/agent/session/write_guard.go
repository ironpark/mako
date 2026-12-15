package session

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/kitty"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// GenFence specifies which session generation counter(s) WriteIfGen must match
// atomically under writeMu before writing to the PTY.
type GenFence struct {
	WriteGen    uint64
	UseWriteGen bool
	UserGen     uint64
	UseUserGen  bool
	// BumpUser reports whether a successful write also advances userGen in
	// addition to writeGen (which always advances on any non-reply write).
	BumpUser bool
}

// FenceWriteGen builds a fence requiring the session's writeGen to equal gen.
// Any intervening PTY write (including structured dialog answers) or Restart
// invalidates this fence, making it suitable for gating side-question Enter
// submission.
func FenceWriteGen(gen uint64) GenFence {
	return GenFence{
		WriteGen:    gen,
		UseWriteGen: true,
		BumpUser:    true,
	}
}

// FenceUserGen builds a fence requiring the session's userGen to equal gen.
// Direct user input (Write, Paste, Send, Prompt, Type) and Restart invalidate
// this fence, whereas structured dialog answers (AnswerDialog /
// TypeDialogAnswer) preserve userGen so an aborted paste can be cleaned up
// once the dialog closes.
func FenceUserGen(gen uint64) GenFence {
	return GenFence{
		UserGen:    gen,
		UseUserGen: true,
		BumpUser:   true,
	}
}

// KeyMode is a lock-free value snapshot of the terminal keyboard modes used to
// encode keystrokes outside Session.mu without touching live terminal handles.
type KeyMode struct {
	KittyFlags       kitty.KeyFlags
	ModifyOtherKeys2 bool
	CursorKeysApp    bool
}

// ViewportSnapshot is a consistent, lock-free snapshot of the session's active
// terminal viewport (screenOnly = true, never scrollback), cursor geometry,
// metadata, and keyboard encoding modes.
type ViewportSnapshot struct {
	Screen  string
	Title   string
	CursorX int // 0-based column in active viewport (equals Cols on pending wrap)
	CursorY int // 0-based row in active viewport
	Cols    int
	Rows    int
	Info    *protocol.SessionInfo
	KeyMode KeyMode
}

// EncodeEnter returns the lock-free Enter key sequence matching the snapshotted
// keyboard mode.
func (v ViewportSnapshot) EncodeEnter() []byte {
	return v.KeyMode.EncodeEnter()
}

// EncodeNamedKeys encodes CLI key names against the snapshotted keyboard mode
// without acquiring Session.mu.
func (v ViewportSnapshot) EncodeNamedKeys(names []string) ([]byte, error) {
	return v.KeyMode.EncodeNamedKeys(names)
}

// EncodeEnter returns the Enter sequence for this keyboard mode.
func (m KeyMode) EncodeEnter() []byte {
	if m.KittyFlags&kitty.AllKeysAsCodes != 0 {
		return []byte("\x1b[13u")
	}
	return []byte{'\r'}
}

// EncodeNamedKeys encodes CLI key names (as accepted by ParseKeyToken) purely
// from the copied keyboard mode flags.
func (m KeyMode) EncodeNamedKeys(names []string) ([]byte, error) {
	if len(names) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	for _, name := range names {
		ev, text, err := ParseKeyToken(name)
		if err != nil {
			return nil, err
		}
		if err := encodeKeyEventForMode(&buf, m, ev, text); err != nil {
			if errors.Is(err, errNoKeyEncoding) {
				return nil, fmt.Errorf("key %q has no encoding in the terminal's current keyboard mode", name)
			}
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func captureKeyModeLocked(term *gostty.Terminal) KeyMode {
	return KeyMode{
		KittyFlags:       kitty.Flags(term),
		ModifyOtherKeys2: modifyOtherKeys2(term),
		CursorKeysApp:    term.ModeEnabled(gostty.ModeCursorKeys),
	}
}

func encodeKeyEventForMode(dst *bytes.Buffer, m KeyMode, ev input.KeyEvent, text string) error {
	modNum := 1
	if ev.Mods.Shift {
		modNum += 1
	}
	if ev.Mods.Alt {
		modNum += 2
	}
	if ev.Mods.Ctrl {
		modNum += 4
	}
	if ev.Mods.Super {
		modNum += 8
	}
	hasMods := modNum > 1
	kittyOn := m.KittyFlags != 0

	switch ev.Key {
	case input.KeyEnter:
		return encodeSpecialCSIu(dst, m, ev, 13, '\r', modNum)
	case input.KeyTab:
		if !kittyOn && ev.Mods == (input.KeyMods{Shift: true}) {
			dst.WriteString("\x1b[Z")
			return nil
		}
		return encodeSpecialCSIu(dst, m, ev, 9, '\t', modNum)
	case input.KeyBackspace:
		if !kittyOn && !m.ModifyOtherKeys2 {
			switch ev.Mods {
			case input.KeyMods{}:
				dst.WriteByte(0x7f)
				return nil
			case input.KeyMods{Alt: true}:
				dst.WriteString("\x1b\x7f")
				return nil
			case input.KeyMods{Ctrl: true}:
				dst.WriteByte(0x08)
				return nil
			}
		}
		return encodeSpecialCSIu(dst, m, ev, 127, 0x7f, modNum)
	case input.KeyEscape:
		if kittyOn {
			if hasMods {
				fmt.Fprintf(dst, "\x1b[27;%du", modNum)
			} else {
				dst.WriteString("\x1b[27u")
			}
			return nil
		}
		if !hasMods {
			dst.WriteByte(0x1b)
			return nil
		}
		if m.ModifyOtherKeys2 && !ev.Mods.Super {
			fmt.Fprintf(dst, "\x1b[27;%d;27~", modNum)
			return nil
		}
		return errNoKeyEncoding
	case input.KeyArrowUp:
		return encodeCursorKeyForMode(dst, m, ev, 'A', modNum)
	case input.KeyArrowDown:
		return encodeCursorKeyForMode(dst, m, ev, 'B', modNum)
	case input.KeyArrowRight:
		return encodeCursorKeyForMode(dst, m, ev, 'C', modNum)
	case input.KeyArrowLeft:
		return encodeCursorKeyForMode(dst, m, ev, 'D', modNum)
	case input.KeyHome:
		return encodeCursorKeyForMode(dst, m, ev, 'H', modNum)
	case input.KeyEnd:
		return encodeCursorKeyForMode(dst, m, ev, 'F', modNum)
	case input.KeyInsert:
		return encodeTildeKeyForMode(dst, m, ev, 2, modNum)
	case input.KeyDelete:
		return encodeTildeKeyForMode(dst, m, ev, 3, modNum)
	case input.KeyPageUp:
		return encodeTildeKeyForMode(dst, m, ev, 5, modNum)
	case input.KeyPageDown:
		return encodeTildeKeyForMode(dst, m, ev, 6, modNum)
	}

	if ev.UnshiftedCodepoint == 0 && text == "" {
		return errNoKeyEncoding
	}
	if ev.Mods.Super && !kittyOn {
		return errNoKeyEncoding
	}

	cp := ev.UnshiftedCodepoint
	if kittyOn {
		needCSI := ev.Mods.Ctrl || ev.Mods.Alt || ev.Mods.Super || m.KittyFlags&kitty.AllKeysAsCodes != 0
		if needCSI && cp != 0 {
			var shiftedCP rune
			if ev.Mods.Shift && m.KittyFlags&kitty.AlternateKeys != 0 {
				shiftedCP = shiftedCodepoint(cp)
			}
			var assocCP rune
			if m.KittyFlags&kitty.AssociatedText != 0 && !ev.Mods.Ctrl && !ev.Mods.Alt && !ev.Mods.Super && text != "" {
				if r, ok := singleCodepoint(ev, text); ok {
					assocCP = r
				}
			}
			var keyPart string
			if shiftedCP != 0 && shiftedCP != cp {
				keyPart = fmt.Sprintf("%d:%d", cp, shiftedCP)
			} else {
				keyPart = fmt.Sprintf("%d", cp)
			}
			switch {
			case assocCP != 0 && hasMods:
				fmt.Fprintf(dst, "\x1b[%s;%d;%du", keyPart, modNum, assocCP)
			case assocCP != 0:
				fmt.Fprintf(dst, "\x1b[%s;;%du", keyPart, assocCP)
			case hasMods:
				fmt.Fprintf(dst, "\x1b[%s;%du", keyPart, modNum)
			default:
				fmt.Fprintf(dst, "\x1b[%su", keyPart)
			}
			return nil
		}
		if text != "" {
			dst.WriteString(text)
			return nil
		}
		dst.WriteRune(cp)
		return nil
	}

	// Legacy / modifyOtherKeys2 encoding (Kitty flags == 0).
	if m.ModifyOtherKeys2 && (ev.Mods.Ctrl || ev.Mods.Alt || ev.Mods.Shift) {
		outCP, ok := singleCodepoint(ev, text)
		if !ok {
			outCP = cp
		}
		if ev.Mods.Ctrl && cp != 0 {
			outCP = cp
			if ev.Mods.Shift {
				if sc := shiftedCodepoint(cp); sc != 0 {
					outCP = sc
				}
			}
		}
		fmt.Fprintf(dst, "\x1b[27;%d;%d~", modNum, outCP)
		return nil
	}

	if ev.Mods.Ctrl {
		c0, ok := legacyCtrlByte(cp, ev.Mods.Shift)
		if !ok {
			return errNoKeyEncoding
		}
		if ev.Mods.Alt {
			dst.WriteByte(0x1b)
		}
		dst.WriteByte(c0)
		return nil
	}

	if ev.Mods.Alt {
		dst.WriteByte(0x1b)
		if text != "" {
			dst.WriteString(text)
		} else {
			dst.WriteRune(cp)
		}
		return nil
	}

	if text != "" {
		dst.WriteString(text)
	} else {
		dst.WriteRune(cp)
	}
	return nil
}

func encodeSpecialCSIu(dst *bytes.Buffer, m KeyMode, ev input.KeyEvent, codepoint int, legacy byte, modNum int) error {
	hasMods := modNum > 1
	kittyOn := m.KittyFlags != 0
	if kittyOn {
		if hasMods {
			fmt.Fprintf(dst, "\x1b[%d;%du", codepoint, modNum)
			return nil
		}
		if m.KittyFlags&kitty.AllKeysAsCodes != 0 {
			fmt.Fprintf(dst, "\x1b[%du", codepoint)
			return nil
		}
		dst.WriteByte(legacy)
		return nil
	}
	if !hasMods {
		dst.WriteByte(legacy)
		return nil
	}
	if m.ModifyOtherKeys2 && !ev.Mods.Super {
		fmt.Fprintf(dst, "\x1b[27;%d;%d~", modNum, codepoint)
		return nil
	}
	if ev.Mods == (input.KeyMods{Alt: true}) {
		dst.WriteByte(0x1b)
		dst.WriteByte(legacy)
		return nil
	}
	return errNoKeyEncoding
}

func encodeCursorKeyForMode(dst *bytes.Buffer, m KeyMode, ev input.KeyEvent, letter byte, modNum int) error {
	hasMods := modNum > 1
	kittyOn := m.KittyFlags != 0
	if ev.Mods.Super && !kittyOn {
		return errNoKeyEncoding
	}
	if kittyOn && m.KittyFlags&kitty.EventTypes != 0 {
		fmt.Fprintf(dst, "\x1b[1;%d:1%c", modNum, letter)
		return nil
	}
	if hasMods {
		fmt.Fprintf(dst, "\x1b[1;%d%c", modNum, letter)
		return nil
	}
	if m.CursorKeysApp {
		fmt.Fprintf(dst, "\x1bO%c", letter)
		return nil
	}
	fmt.Fprintf(dst, "\x1b[%c", letter)
	return nil
}

func encodeTildeKeyForMode(dst *bytes.Buffer, m KeyMode, ev input.KeyEvent, code int, modNum int) error {
	hasMods := modNum > 1
	kittyOn := m.KittyFlags != 0
	if ev.Mods.Super && !kittyOn {
		return errNoKeyEncoding
	}
	if hasMods {
		fmt.Fprintf(dst, "\x1b[%d;%d~", code, modNum)
		return nil
	}
	fmt.Fprintf(dst, "\x1b[%d~", code)
	return nil
}

func shiftedCodepoint(cp rune) rune {
	if cp >= 'a' && cp <= 'z' {
		return unicode.ToUpper(cp)
	}
	if cp >= 0 && cp <= 0x7f {
		if sc, ok := agent.ShiftedASCII(byte(cp)); ok {
			return rune(sc)
		}
	}
	return 0
}

func legacyCtrlByte(cp rune, shift bool) (byte, bool) {
	switch {
	case cp >= 'a' && cp <= 'z':
		return byte(cp - 'a' + 1), true
	case cp >= 'A' && cp <= 'Z':
		return byte(cp - 'A' + 1), true
	case cp == ' ' || cp == '@' || (cp == '2' && shift):
		return 0x00, true
	case cp == '[':
		return 0x1b, true
	case cp == '\\':
		return 0x1c, true
	case cp == ']':
		return 0x1d, true
	case cp == '^' || (cp == '6' && shift):
		return 0x1e, true
	case cp == '_' || (cp == '-' && shift):
		return 0x1f, true
	default:
		return 0, false
	}
}

// WriteGen returns the current monotonic PTY write generation counter.
func (s *Session) WriteGen() uint64 { return s.writeGen.Load() }

// UserGen returns the current monotonic user/prompt input generation counter.
func (s *Session) UserGen() uint64 { return s.userGen.Load() }

func (s *Session) fenceMatches(fence GenFence) bool {
	if !fence.UseWriteGen && !fence.UseUserGen {
		return false
	}
	if fence.UseWriteGen && s.writeGen.Load() != fence.WriteGen {
		return false
	}
	if fence.UseUserGen && s.userGen.Load() != fence.UserGen {
		return false
	}
	return true
}

func (s *Session) viewportSnapshotLocked() (ViewportSnapshot, bool) {
	if s.state != protocol.StateRunning || s.term == nil {
		return ViewportSnapshot{}, false
	}
	screen, err := s.plainTextLocked()
	if err != nil {
		return ViewportSnapshot{}, false
	}
	t := s.term.Terminal()
	curX := int(t.CursorX())
	if t.CursorPendingWrap() {
		curX = int(t.Cols())
	}
	return ViewportSnapshot{
		Screen:  screen,
		Title:   s.title,
		CursorX: curX,
		CursorY: int(t.CursorY()),
		Cols:    int(t.Cols()),
		Rows:    int(t.Rows()),
		Info:    s.infoLocked(),
		KeyMode: captureKeyModeLocked(t),
	}, true
}

// ViewportSnapshot returns a consistent lock-free snapshot of the session's
// active viewport (never scrollback), cursor position, metadata, and keyboard
// encoding mode while the session is running.
func (s *Session) ViewportSnapshot() (ViewportSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewportSnapshotLocked()
}

// writeRawNoGen serializes raw terminal query replies under writeMu so
// multi-byte CSI sequences never interleave on the PTY fd, without advancing
// writeGen, userGen, or lastInput.
func (s *Session) writeRawNoGen(p []byte) (int, error) {
	if s.headless || len(p) == 0 {
		return 0, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	proc := s.currentProc()
	if proc == nil {
		return 0, errors.New("session: process restarting")
	}
	return proc.Write(p)
}

func (s *Session) write(p []byte, bumpUser bool) (int, error) {
	if s.headless {
		return 0, errors.New("session: headless protocol session does not accept raw terminal input")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	proc := s.currentProc()
	if proc == nil {
		return 0, errors.New("session: process restarting")
	}
	s.lastInput.Store(time.Now().UnixNano())
	s.writeGen.Add(1)
	if bumpUser {
		s.userGen.Add(1)
	}
	return proc.Write(p)
}

func (s *Session) paste(text string, bumpUser bool) (writeGen, userGen uint64, err error) {
	if strings.Contains(text, "\x1b[201~") {
		return 0, 0, errors.New("session: the text ends a paste")
	}
	if s.headless {
		return 0, 0, errors.New("session: headless protocol session does not accept raw terminal input")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var buf bytes.Buffer
	s.mu.Lock()
	if s.state == protocol.StateExited {
		s.mu.Unlock()
		return 0, 0, errors.New("session: exited")
	}
	proc := s.proc
	if proc == nil {
		s.mu.Unlock()
		return 0, 0, errors.New("session: process restarting")
	}
	err = input.EncodePaste(&buf, s.term.Terminal(), []byte(text))
	s.mu.Unlock()
	if err != nil {
		return 0, 0, err
	}
	s.lastInput.Store(time.Now().UnixNano())
	wg := s.writeGen.Add(1)
	var ug uint64
	if bumpUser {
		ug = s.userGen.Add(1)
	} else {
		ug = s.userGen.Load()
	}
	if _, err := proc.Write(buf.Bytes()); err != nil {
		return 0, 0, err
	}
	return wg, ug, nil
}

// PasteTracked pastes text into the session's PTY (bracketed when enabled) and
// returns the writeGen and userGen assigned to that paste atomically under
// writeMu.
func (s *Session) PasteTracked(text string) (writeGen, userGen uint64, err error) {
	return s.paste(text, true)
}

// WriteIfGen serializes a conditional check-then-write against every other PTY
// writer on s. Under writeMu it verifies fence, briefly locks s.mu to copy the
// active viewport (screenOnly = true) and lock-free keyboard mode, unlocks s.mu
// BEFORE invoking build(snap), and if build returns non-empty keys writes them
// to the PTY and advances writeGen (and userGen when fence.BumpUser is set).
func (s *Session) WriteIfGen(fence GenFence, build func(snap ViewportSnapshot) (keys []byte, ok bool)) (wrote bool, err error) {
	if s.headless {
		return false, errors.New("session: headless protocol session does not accept raw terminal input")
	}
	if build == nil {
		return false, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if !s.fenceMatches(fence) {
		return false, nil
	}

	s.mu.Lock()
	if s.state == protocol.StateExited || s.closing {
		s.mu.Unlock()
		return false, errors.New("session: exited")
	}
	proc := s.proc
	if proc == nil || s.restarting {
		s.mu.Unlock()
		return false, errors.New("session: process restarting")
	}
	if !s.fenceMatches(fence) {
		s.mu.Unlock()
		return false, nil
	}
	snap, ok := s.viewportSnapshotLocked()
	s.mu.Unlock()
	if !ok {
		return false, errors.New("session: exited")
	}

	keys, ok := build(snap)
	if !ok || len(keys) == 0 {
		return false, nil
	}

	// Re-verify fence after build(snap) in case Restart invalidated it.
	if !s.fenceMatches(fence) {
		return false, nil
	}

	s.lastInput.Store(time.Now().UnixNano())
	s.writeGen.Add(1)
	if fence.BumpUser {
		s.userGen.Add(1)
	}
	if _, err := proc.Write(keys); err != nil {
		return false, err
	}
	return true, nil
}

package agent

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
	"golang.org/x/text/width"
)

// SideQuestionState describes the state of a native side-question overlay
// read from an agent's terminal screen.
type SideQuestionState int

const (
	// SideQuestionNone means no side-question overlay is currently visible.
	SideQuestionNone SideQuestionState = iota
	// SideQuestionPending means the overlay is open and waiting for or
	// streaming its answer.
	SideQuestionPending
	// SideQuestionDone means the overlay shows a completed answer ready to
	// read and dismiss.
	SideQuestionDone
)

// SideQuestion is an agent that can answer a quick side question (/btw or
// /side) without interrupting an active turn or adding the exchange to its
// conversation history.
type SideQuestion interface {
	// SideQuestionCanAsk reports whether the agent's current terminal screen
	// can safely accept a side-question command right now. It returns false
	// with a human-readable reason when an approval, permission dialog,
	// question prompt, form, picker, modal overlay, compaction, or an
	// already-open side-question overlay is on screen, or when the prompt
	// box is unavailable.
	SideQuestionCanAsk(screen, title string) (ok bool, reason string)
	// SideQuestionCommand formats question as the native slash command to
	// submit at the agent's prompt (e.g. "/btw ..." or "/side ...").
	SideQuestionCommand(question string) string
	// SideQuestionParse inspects screen for the native side-question overlay,
	// returning the extracted answer text (if any) and the overlay's state.
	SideQuestionParse(screen string) (answer string, state SideQuestionState)
	// SideQuestionDismiss returns the key sequence that closes the native
	// side-question overlay when it is visible on screen, or nil when no
	// overlay is shown (so a stray Escape never interrupts an active turn).
	SideQuestionDismiss(screen string) []byte
	// SideQuestionExpand returns the keys that unfold a cut-short overlay
	// answer on screen, or nil when not applicable or unsupported.
	SideQuestionExpand(screen string) []byte
	// SideQuestionMore returns the keys that scroll/page a done overlay answer
	// on screen, or nil when the overlay shows all of it or paging is
	// unsupported.
	SideQuestionMore(screen string) []byte
	// InspectComposer inspects an active terminal viewport (never scrollback)
	// with 0-based cursor coordinates (cursorX, cursorY) and terminal
	// dimensions (cols, rows).
	InspectComposer(screen, title string, cursorX, cursorY, cols, rows int) ComposerState
	// ClearComposerKeys returns encoded key bytes to clear pastedCmd when
	// InspectComposer reports Active && CursorAtEnd && Text == pastedCmd.
	// Implementations MUST NEVER return Esc, Ctrl+C, Ctrl+E, or Ctrl+Z.
	ClearComposerKeys(pastedCmd string, encode func(names []string) []byte) []byte
}

var sideControlSeq = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[P^_][^\x1b]*\x1b\\`)

// NormalizeSideQuestion sanitizes and collapses a side question into a single
// trimmed line suitable for submitting as a slash command argument, stripping
// terminal escape sequences (CSI/OSC/DCS) and all raw control characters (such
// as Ctrl-C, EOF, or bare ESC).
func NormalizeSideQuestion(question string) string {
	clean := sideControlSeq.ReplaceAllString(question, "")
	var b strings.Builder
	b.Grow(len(clean))
	for _, r := range clean {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case unicode.IsControl(r):
			// Drop raw control characters (\x00-\x1f, \x7f, \x80-\x9f).
		default:
			b.WriteRune(r)
		}
	}
	fields := strings.Fields(b.String())
	return strings.Join(fields, " ")
}

// HasSideOverlayFrame reports whether line begins with a TUI overlay vertical
// frame/accent bar (│, ┃, or ║).
func HasSideOverlayFrame(line string) bool {
	s := strings.TrimSpace(line)
	return strings.HasPrefix(s, "│") || strings.HasPrefix(s, "┃") || strings.HasPrefix(s, "║")
}

// IsHorizontalBorder reports whether line consists solely of box-drawing
// horizontal border glyphs and spaces.
func IsHorizontalBorder(line string) bool {
	return isHorizontalBorder(strings.TrimSpace(line))
}

var (
	// sideCompactingPattern matches screen lines indicating conversation
	// compaction in progress across Claude Code, Codex, and agy.
	sideCompactingPattern = regexp.MustCompile(`(?i)\b(?:auto-)?compacting(?:\s+(?:conversation|context|history))?(?:\.\.\.|…)?\b`)
	// sideSpinnerLine matches pure spinner / status lines inside a side
	// question overlay before any answer text appears.
	sideSpinnerLine = regexp.MustCompile(`(?i)^[\s\x{2800}-\x{28FF}\x{25D0}-\x{25D3}\x{002A}\x{00B7}\x{2722}\x{2733}\x{2736}\x{273B}\x{273D}•◦]*(?:thinking|answering|loading|working|generating|pondering|reasoning|asking)(?:\.\.\.|…)?(?:\s*\([^)]*\))?\s*$`)
	// sideOnlySpinner matches a line containing only spinner glyphs and whitespace.
	sideOnlySpinner = regexp.MustCompile(`^[\s\x{2800}-\x{28FF}\x{25D0}-\x{25D3}\x{002A}\x{00B7}\x{2722}\x{2733}\x{2736}\x{273B}\x{273D}]+$`)
)

// ScreenShowsCompacting reports whether screen shows an active compaction
// indicator near the bottom where the composer/status area sits.
func ScreenShowsCompacting(screen string) bool {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	start := max(len(lines)-14, 0)
	return slices.ContainsFunc(lines[start:], sideCompactingPattern.MatchString)
}

// StripSideOverlayBorders removes common TUI box-drawing frame characters
// (vertical bars, left accent bars, top/bottom box edges) from an overlay line.
func StripSideOverlayBorders(line string) string {
	s := strings.TrimSpace(line)
	if s == "" {
		return ""
	}
	// Pure horizontal box border lines.
	if isHorizontalBorder(s) {
		return ""
	}
	// Boxed line: │ ... │
	if strings.HasPrefix(s, "│") && strings.HasSuffix(s, "│") && len(s) >= len("││") {
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "│"), "│"))
		return s
	}
	// Left-bar accent line: ┃ ... or │ ... or ⎿ ...
	for _, prefix := range []string{"┃", "│", "║"} {
		if after, ok := strings.CutPrefix(s, prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	return s
}

func isHorizontalBorder(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch r {
		case '─', '━', '═', '╭', '╮', '╰', '╯', '┌', '┐', '└', '┘', '├', '┤', '┬', '┴', '┼', ' ':
		default:
			return false
		}
	}
	return true
}

// CleanSideAnswer trims blank/border lines from extracted overlay lines and
// reports whether the body is still only showing a spinner/loading placeholder.
func CleanSideAnswer(lines []string) (answer string, loadingOnly bool) {
	var out []string
	sawLoading := false
	for _, raw := range lines {
		line := StripSideOverlayBorders(raw)
		if line == "" {
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}
		if sideSpinnerLine.MatchString(line) || sideOnlySpinner.MatchString(line) {
			sawLoading = true
			continue
		}
		out = append(out, line)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return "", sawLoading
	}
	return strings.Join(out, "\n"), false
}

// MergeSideAnswer joins next, an answer read after a key showed more of the
// overlay, to prev, the answer read so far. The lines that end prev and
// start next are the same, as a view that scrolled shows them both; the
// longest such overlap is kept once. When next lies inside prev, prev is
// already whole.
func MergeSideAnswer(prev, next string) string {
	if prev == "" {
		return next
	}
	if next == "" || strings.Contains("\n"+prev+"\n", "\n"+next+"\n") {
		return prev
	}
	a, b := strings.Split(prev, "\n"), strings.Split(next, "\n")
	for k := min(len(a), len(b)); k > 0; k-- {
		if slices.Equal(a[len(a)-k:], b[:k]) {
			return strings.Join(append(a, b[k:]...), "\n")
		}
	}
	return prev + "\n" + next
}

// ComposerState describes the active interactive prompt editor observed on a
// terminal viewport by an agent driver.
type ComposerState struct {
	// Active is true only when a single unambiguous active composer box is
	// identified with no dialog, approval, modal overlay, slash menu,
	// compaction indicator, or Vim Normal/Visual mode active.
	Active bool
	// Text is the exact logical text currently inside the active composer
	// (case preserved, NBSP prompt separator stripped, multiline preserved).
	Text string
	// CursorAtEnd is true only when the terminal cursor sits on the exact cell
	// immediately following the last character of Text (or at the input start
	// of an empty composer). Vim Normal mode places the cursor ON the last
	// character rather than after it, which reports CursorAtEnd == false.
	CursorAtEnd bool
}

// ClearSingleLineComposerKeys returns the lock-free encoded Ctrl+U sequence to
// clear a single-line pasted command when CursorAtEnd is verified. It abstains
// on empty or multiline input and never emits Esc, Ctrl+C, Ctrl+E, or Ctrl+Z.
func ClearSingleLineComposerKeys(pastedCmd string, encode func(names []string) []byte) []byte {
	if pastedCmd == "" || strings.ContainsAny(pastedCmd, "\r\n") || encode == nil {
		return nil
	}
	keys := encode([]string{"Ctrl+U"})
	if len(keys) == 0 || ContainsForbiddenClearKey(keys) {
		return nil
	}
	return keys
}

// ContainsForbiddenClearKey reports whether keys contains any forbidden clear
// keystroke (Esc, Ctrl+C, Ctrl+E, or Ctrl+Z) in legacy, Kitty CSI-u, or xterm
// modifyOtherKeys2 encoding.
func ContainsForbiddenClearKey(keys []byte) bool {
	for i := 0; i < len(keys); {
		b := keys[i]
		switch b {
		case 0x03, 0x05, 0x1a: // Ctrl+C, Ctrl+E, Ctrl+Z
			return true
		case 0x1b:
			// Bare ESC or non-CSI escape sequence is forbidden.
			if i+1 >= len(keys) || keys[i+1] != '[' {
				return true
			}
			j := i + 2
			for j < len(keys) && (keys[j] < 0x40 || keys[j] > 0x7e) {
				j++
			}
			if j >= len(keys) {
				return true
			}
			params := string(keys[i+2 : j])
			final := keys[j]
			if csiEncodesForbiddenKey(params, final) {
				return true
			}
			i = j + 1
		default:
			i++
		}
	}
	return false
}

func csiEncodesForbiddenKey(params string, final byte) bool {
	isForbiddenCP := func(cp int) bool {
		switch cp {
		case 27, 'c', 'C', 'e', 'E', 'z', 'Z':
			return true
		default:
			return false
		}
	}
	switch final {
	case 'u':
		first, _, _ := strings.Cut(params, ";")
		first, _, _ = strings.Cut(first, ":")
		cp, err := strconv.Atoi(first)
		return err != nil || isForbiddenCP(cp)
	case '~':
		parts := strings.Split(params, ";")
		if len(parts) >= 3 && parts[0] == "27" {
			cp, err := strconv.Atoi(parts[2])
			return err != nil || isForbiddenCP(cp)
		}
	}
	return false
}

var (
	vimNonInsertModeExplicit = regexp.MustCompile(`(?i)(?:--\s*(?:normal|visual(?:\s+(?:line|block))?|v-?replace|replace|command)\s*--|\[(?:normal|visual|v-line|v-block|replace)\]|\bvim\s*:\s*(?:normal|visual|replace)\b|\b(?:normal|visual)\s+mode\b)`)
	vimNonInsertModeBadge    = regexp.MustCompile(`(?:^|[\s─━═│┃·|])(?:NORMAL|VISUAL|V-LINE|V-BLOCK|REPLACE)(?:$|[\s─━═│┃·|])`)
	slashMenuItemRow         = regexp.MustCompile(`^\s*(?:[❯›>][\s\x{00a0}]+)?/[a-zA-Z][a-zA-Z0-9_-]*(?:[\s\x{00a0}]|$)`)
)

// HasVimNonInsertIndicator reports whether any line outside the editable
// composer rows displays a Vim Normal, Visual, or Replace mode indicator.
func HasVimNonInsertIndicator(lines []string) bool {
	for _, line := range lines {
		if vimNonInsertModeExplicit.MatchString(line) || vimNonInsertModeBadge.MatchString(line) {
			return true
		}
	}
	return false
}

// HasSlashMenuBelow reports whether any line below the composer looks like a
// slash-command autocomplete popup item (e.g. "> /add-dir ..." or "  /btw ...").
func HasSlashMenuBelow(lines []string) bool {
	for _, line := range lines {
		if slashMenuItemRow.MatchString(line) {
			return true
		}
	}
	return false
}

// BlankLineRange returns a copy of lines joined by "\n" with indices in
// [start, end) replaced by empty lines, so compaction or dialog checks inspect
// everything outside the composer without false-triggering on question text.
func BlankLineRange(lines []string, start, end int) string {
	out := make([]string, len(lines))
	copy(out, lines)
	for i := max(start, 0); i < min(end, len(out)); i++ {
		out[i] = ""
	}
	return strings.Join(out, "\n")
}

// TerminalDisplayWidth returns the display cell width s occupies on a terminal
// row, matching standard East Asian Wide / Fullwidth / Emoji cell widths and
// zero-width combining/ZWJ sequences.
func TerminalDisplayWidth(s string) int {
	w := 0
	inZWJ := false
	for _, r := range s {
		if r == '\u200d' {
			inZWJ = true
			continue
		}
		if r == '\ufe0e' || r == '\ufe0f' ||
			unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if inZWJ {
			inZWJ = false
			continue
		}
		w += runeDisplayWidth(r)
	}
	return w
}

func runeDisplayWidth(r rune) int {
	if unicode.IsControl(r) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	if isWideEmojiRune(r) {
		return 2
	}
	return 1
}

func isWideEmojiRune(r rune) bool {
	return (r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x1F1E6 && r <= 0x1F1FF) ||
		(r >= 0x231A && r <= 0x231B) ||
		(r >= 0x23E9 && r <= 0x23EC) ||
		(r >= 0x23F0 && r <= 0x23F3) ||
		(r >= 0x25FD && r <= 0x25FE) ||
		(r >= 0x2614 && r <= 0x2615) ||
		(r >= 0x2648 && r <= 0x2653) ||
		(r >= 0x267F && r <= 0x267F) ||
		(r >= 0x2693 && r <= 0x2693) ||
		(r >= 0x26A1 && r <= 0x26A1) ||
		(r >= 0x26AA && r <= 0x26AB) ||
		(r >= 0x26BD && r <= 0x26BE) ||
		(r >= 0x26C4 && r <= 0x26C5) ||
		(r >= 0x26CE && r <= 0x26CE) ||
		(r >= 0x26D4 && r <= 0x26D4) ||
		(r >= 0x26EA && r <= 0x26EA) ||
		(r >= 0x26F2 && r <= 0x26F3) ||
		(r >= 0x26F5 && r <= 0x26F5) ||
		(r >= 0x26FA && r <= 0x26FA) ||
		(r >= 0x26FD && r <= 0x26FD) ||
		(r >= 0x2705 && r <= 0x2705) ||
		(r >= 0x270A && r <= 0x270B) ||
		(r >= 0x2728 && r <= 0x2728) ||
		(r >= 0x274C && r <= 0x274C) ||
		(r >= 0x274E && r <= 0x274E) ||
		(r >= 0x2753 && r <= 0x2755) ||
		(r >= 0x2757 && r <= 0x2757) ||
		(r >= 0x2795 && r <= 0x2797) ||
		(r >= 0x27B0 && r <= 0x27B0) ||
		(r >= 0x27BF && r <= 0x27BF) ||
		(r >= 0x2B1B && r <= 0x2B1C) ||
		(r >= 0x2B50 && r <= 0x2B50) ||
		(r >= 0x2B55 && r <= 0x2B55)
}

type parsedComposerRow struct {
	raw          string // original viewport line
	leftCol      int    // display column where editable inner area begins
	inner        string // content inside optional │/┃ box frame, trailing ASCII spaces trimmed
	innerCols    int    // available inner column width for soft-wrap checks
	contentCol   int    // display column of first non-space content on this row (or leftCol)
	contentEnd   int    // display column right after last non-space char on this row
	trimmedRight string // inner with trailing ASCII spaces removed (keeps NBSP)
}

func parseComposerRow(raw string, cols int) parsedComposerRow {
	line := strings.TrimRight(raw, "\r")
	// Strip optional left box frame: leading spaces + (│ or ┃) + optional 1 space.
	start := 0
	for start < len(line) && line[start] == ' ' {
		start++
	}
	hasLeftBorder := false
	if strings.HasPrefix(line[start:], "│") {
		start += len("│")
		hasLeftBorder = true
	} else if strings.HasPrefix(line[start:], "┃") {
		start += len("┃")
		hasLeftBorder = true
	}
	if !hasLeftBorder {
		start = 0
	} else if start < len(line) && line[start] == ' ' {
		start++
	}
	leftCol := TerminalDisplayWidth(line[:start])

	// Strip optional right box frame.
	end := len(line)
	for end > start && line[end-1] == ' ' {
		end--
	}
	rightLimitCol := cols
	if hasLeftBorder {
		if strings.HasSuffix(line[:end], "│") {
			end -= len("│")
			rightLimitCol = TerminalDisplayWidth(line[:end])
		} else if strings.HasSuffix(line[:end], "┃") {
			end -= len("┃")
			rightLimitCol = TerminalDisplayWidth(line[:end])
		}
		for end > start && line[end-1] == ' ' {
			end--
		}
	}
	if end < start {
		end = start
	}
	inner := line[start:end]
	innerCols := max(rightLimitCol-leftCol, 1)
	contentEnd := leftCol + TerminalDisplayWidth(inner)
	return parsedComposerRow{
		raw:          line,
		leftCol:      leftCol,
		inner:        inner,
		innerCols:    innerCols,
		contentCol:   leftCol,
		contentEnd:   contentEnd,
		trimmedRight: inner,
	}
}

func matchComposerPromptPrefix(inner, glyph string) (glyphEndByte int, sepBytes int, ok bool) {
	i := 0
	for i < len(inner) && inner[i] == ' ' {
		i++
	}
	if !strings.HasPrefix(inner[i:], glyph) {
		return 0, 0, false
	}
	afterGlyph := i + len(glyph)
	rest := inner[afterGlyph:]
	switch {
	case rest == "":
		return afterGlyph, 0, true
	case rest[0] == ' ':
		return afterGlyph, 1, true
	case strings.HasPrefix(rest, "\u00a0"):
		return afterGlyph, len("\u00a0"), true
	default:
		return 0, 0, false
	}
}

// ExtractComposerBox structurally parses the editable text and cursor state
// inside a single active composer box (boxLines = viewport lines[boxStartY:boxEndY]).
//
// Invariants enforced:
//   - cursorY MUST lie inside [boxStartY, boxStartY+len(boxLines)).
//   - Exactly ONE prompt line beginning with promptGlyph must appear in boxLines,
//     with no non-empty content above it.
//   - Case is preserved verbatim; at most one space or NBSP separator after
//     promptGlyph is stripped.
//   - Blank lines and non-wrapped newlines inside the box are preserved as '\n'.
//   - CursorAtEnd is true ONLY when cursor sits on the exact cell immediately
//     following the last character of Text (rejecting Vim Normal cursor-on-last-cell
//     and trailing-space edits).
func ExtractComposerBox(boxLines []string, promptGlyph string, cursorX, cursorY, boxStartY, cols int, isPlaceholder func(string) bool) ComposerState {
	if len(boxLines) == 0 || cols <= 0 || cursorX < 0 || cursorX > cols {
		return ComposerState{}
	}
	cursorRow := cursorY - boxStartY
	if cursorRow < 0 || cursorRow >= len(boxLines) {
		return ComposerState{}
	}

	parsed := make([]parsedComposerRow, len(boxLines))
	promptIdx := -1
	var promptGlyphEndByte, promptSepBytes int
	for i, raw := range boxLines {
		parsed[i] = parseComposerRow(raw, cols)
		ge, sb, ok := matchComposerPromptPrefix(parsed[i].inner, promptGlyph)
		if ok {
			if promptIdx >= 0 {
				// More than one prompt line inside the same box is ambiguous.
				return ComposerState{}
			}
			promptIdx = i
			promptGlyphEndByte = ge
			promptSepBytes = sb
		}
	}
	if promptIdx < 0 || cursorRow < promptIdx {
		return ComposerState{}
	}
	// Reject non-empty rows above the prompt line (scrolled multiline input).
	for i := 0; i < promptIdx; i++ {
		if strings.Trim(parsed[i].inner, " \t\u00a0") != "" {
			return ComposerState{}
		}
	}

	pRow := parsed[promptIdx]
	glyphEndCol := pRow.leftCol + TerminalDisplayWidth(pRow.inner[:promptGlyphEndByte])
	inputStartCol := glyphEndCol + 1
	firstText := pRow.inner[promptGlyphEndByte+promptSepBytes:]

	// Find the last row with non-empty content inside the composer box.
	lastContentIdx := promptIdx
	for i := len(parsed) - 1; i > promptIdx; i-- {
		if strings.Trim(parsed[i].inner, " \t\u00a0") != "" {
			lastContentIdx = i
			break
		}
	}

	// Empty composer (or idle placeholder with cursor at input start).
	if lastContentIdx == promptIdx {
		cursorAtInputStart := cursorRow == promptIdx && (cursorX == glyphEndCol || cursorX == inputStartCol)
		if firstText == "" {
			return ComposerState{
				Active:      true,
				Text:        "",
				CursorAtEnd: cursorAtInputStart,
			}
		}
		if isPlaceholder != nil && isPlaceholder(strings.TrimSpace(strings.Trim(firstText, "\u00a0"))) && cursorAtInputStart {
			return ComposerState{
				Active:      true,
				Text:        "",
				CursorAtEnd: true,
			}
		}
		endCol := glyphEndCol + TerminalDisplayWidth(pRow.inner[promptGlyphEndByte:])
		if cursorRow > promptIdx {
			return ComposerState{
				Active:      true,
				Text:        firstText + strings.Repeat("\n", cursorRow-promptIdx),
				CursorAtEnd: false,
			}
		}
		return ComposerState{
			Active:      true,
			Text:        firstText,
			CursorAtEnd: cursorRow == promptIdx && cursorX == endCol,
		}
	}

	// Multi-row composer: reconstruct soft-wraps while preserving hard newlines
	// and blank lines verbatim.
	var b strings.Builder
	b.WriteString(firstText)
	prevNonEmpty := firstText != ""
	prevRelEndCol := (glyphEndCol - pRow.leftCol) + TerminalDisplayWidth(pRow.inner[promptGlyphEndByte:])
	prevAvailCols := pRow.innerCols
	contIndent := inputStartCol - pRow.leftCol

	for i := promptIdx + 1; i <= lastContentIdx; i++ {
		row := parsed[i]
		if strings.Trim(row.inner, " \t\u00a0") == "" {
			b.WriteByte('\n')
			prevNonEmpty = false
			prevRelEndCol = 0
			prevAvailCols = row.innerCols
			continue
		}

		// Determine leading indent of continuation row relative to inner left edge.
		leadSpaces := 0
		for leadSpaces < len(row.inner) && row.inner[leadSpaces] == ' ' {
			leadSpaces++
		}
		alignedCont := leadSpaces == 0 || leadSpaces == contIndent
		seg := row.inner
		if leadSpaces == contIndent {
			seg = row.inner[leadSpaces:]
		}

		if !prevNonEmpty || !alignedCont {
			b.WriteByte('\n')
			b.WriteString(row.inner)
		} else {
			firstWord, firstRuneW := leadingWordAndRuneWidth(seg)
			firstWordW := TerminalDisplayWidth(firstWord)
			switch {
			case prevRelEndCol >= prevAvailCols || (prevRelEndCol == prevAvailCols-1 && firstRuneW == 2):
				// Exact full-width row (or 1 cell left before a 2-cell wide rune):
				// mid-word soft-wrap joins directly without adding a space.
				b.WriteString(seg)
			case prevRelEndCol+1+firstWordW >= prevAvailCols:
				// Word-wrap: next word could not fit on previous row with cursor margin.
				b.WriteByte(' ')
				b.WriteString(seg)
			default:
				// Next word easily fit on previous row: genuine hard newline.
				b.WriteByte('\n')
				b.WriteString(seg)
			}
		}
		prevNonEmpty = true
		prevRelEndCol = TerminalDisplayWidth(row.inner)
		prevAvailCols = row.innerCols
	}

	if cursorRow > lastContentIdx {
		b.WriteString(strings.Repeat("\n", cursorRow-lastContentIdx))
		return ComposerState{
			Active:      true,
			Text:        b.String(),
			CursorAtEnd: false,
		}
	}
	endCol := parsed[lastContentIdx].contentEnd
	return ComposerState{
		Active:      true,
		Text:        b.String(),
		CursorAtEnd: cursorRow == lastContentIdx && cursorX == endCol,
	}
}

func leadingWordAndRuneWidth(s string) (word string, firstRuneW int) {
	if s == "" {
		return "", 0
	}
	r, _ := utf8.DecodeRuneInString(s)
	firstRuneW = runeDisplayWidth(r)
	if idx := strings.IndexFunc(s, unicode.IsSpace); idx >= 0 {
		return s[:idx], firstRuneW
	}
	return s, firstRuneW
}

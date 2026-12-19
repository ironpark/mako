package agy

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

var (
	spinnerLineRe       = regexp.MustCompile(`^\s*[\x{2801}-\x{28FF}]+(?:\s|$)`)
	promptFooterRe      = regexp.MustCompile(`^\s*\? for shortcuts\b`)
	numberedListRe      = regexp.MustCompile(`^(\d+[.)]\s+)(.*)$`)
	expandHintRe        = regexp.MustCompile(`^(?:\(ctrl\+o to (?:expand|collapse)\)|(?:…|\.\.\.)\s*(?:\+\d+\s+(?:more\s+)?lines?|\d+\s+more\s+actions?\b.*))$`)
	markdownLinkRe      = regexp.MustCompile(`!?\[([^\]]*)\]\([^)\s]+(?:\s+"[^"]*")?\)`)
	fileLinkRe          = regexp.MustCompile(`\[[^\]]*\]\(file://([^)#\s]+)(?:#[^)\s]*)?\)`)
	tableSeparatorRe    = regexp.MustCompile(`^\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?$`)
	rawHTMLTagRe        = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9_.:-]*(?:\s[^>\n]*)?/?>`)
	htmlBreakRe         = regexp.MustCompile(`(?i)<br\s*/?>`)
	dockOverflowRe      = regexp.MustCompile(`^\s*[↓↑]\s+\d+\s+more\s*$`)
	thoughtHeaderRe     = regexp.MustCompile(`^\s*(?:│\s*)?[▸▾○●]\s+Thought\s+for\b`)
	taskDockRe          = regexp.MustCompile(`^\s*(?:[●○✓✔✗✘◆]|[\x{2801}-\x{28FF}]+)\s+\[(\d{2}:\d{2}:\d{2})\]\s+(.+?)\s+(running|done|completed|failed|exited|stopped|killed)\s*$`)
	stepChecklistItemRe = regexp.MustCompile(`^\s*(?:⎿\s+)?[✓✔●○✗✘]\s+\S`)
	submitAllFooterRe   = regexp.MustCompile(`(?i)^\s*(?:.*·\s*)?enter\s+submit\s+all(?:\s*·|\s*$)`)
	pastePlaceholderRe  = regexp.MustCompile(`\[Pasted text #\d+(?: \+(\d+) lines?| (\d+) chars?)\]`)
)

// ExtractLive extracts the currently streaming assistant response text from an
// agy PTY screen snapshot while the session is actively working.
//
// It returns "" when the screen is idle, showing a dialog or slash menu, has no
// active working indicator, shows only chrome/spinners/tool output, or matches
// lastLogged (the assistant text already written to transcript_full.jsonl).
func (*Agent) ExtractLive(screen, lastLogged string) string {
	return promptView{}.ExtractLive(screen, lastLogged)
}

// ExtractBaseline extracts the last completed assistant text currently shown
// above the prompt composer (including idle screens), excluding dialogs.
// screenLivePoller snapshots this while idle so a newly submitted turn cannot
// briefly re-emit the previous turn's response before agy paints the new turn.
func (*Agent) ExtractBaseline(screen string) string {
	return promptView{}.ExtractBaseline(screen)
}

// ExtractTurn counts the rendered user prompt turns in the conversation body
// above the composer box and returns the latest user prompt text.
func (*Agent) ExtractTurn(screen string) (int, string) {
	return promptView{}.ExtractTurn(screen)
}

// ForPrompt returns agy's screen extractors for while prompt, as the
// transcript logged it, is the user's latest. A blank line in a prompt's
// echo reads, in plain text, as the blank line that ends it, so by layout
// alone the rest of the prompt would be the reply's; an echo of exactly
// prompt (including collapsed "[Pasted text #N ...]" placeholders that match
// the logged prompt's corresponding segments) is the user's, whatever lines
// it holds. Below any echo that does not match prompt, nothing is read: where
// an unlogged or partly painted echo ends cannot be told safely from plain
// text alone. And nothing at all while prompt is answered: the turn on screen
// is then a newer prompt's, not logged yet, whose echo may read as anything,
// prompt and more paragraphs too.
func (*Agent) ForPrompt(prompt string, answered bool) agent.ScreenLive {
	return promptView{anchor: promptAnchor(prompt), answered: answered}
}

// promptView extracts from agy's screen, an echo of anchor, the lines of
// the user's latest logged prompt, taken as the user's whole; nil for none
// known. answered is ForPrompt's.
type promptView struct {
	anchor   []string
	answered bool
}

var (
	_ agent.ScreenLive = (*Agent)(nil)
	_ agent.ScreenLive = promptView{}
)

func (promptView) ExtractStatus(screen string) string   { return (*Agent)(nil).ExtractStatus(screen) }
func (promptView) ExtractActivity(screen string) string { return (*Agent)(nil).ExtractActivity(screen) }
func (promptView) ForPrompt(prompt string, answered bool) agent.ScreenLive {
	return promptView{anchor: promptAnchor(prompt), answered: answered}
}

// promptAnchor is prompt's lines as agy echoes them, its edges' blank
// lines dropped, nil for no prompt.
func promptAnchor(prompt string) []string {
	prompt = strings.TrimSpace(strings.ReplaceAll(prompt, "\r\n", "\n"))
	if prompt == "" {
		return nil
	}
	return strings.Split(prompt, "\n")
}

func parseLiveScreen(screen string) ([]string, detect.Rule) {
	norm := strings.ReplaceAll(strings.ReplaceAll(screen, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	lines = lines[:trimTrailingBlanks(lines)]
	if len(lines) == 0 {
		return nil, detect.Rule{}
	}
	return lines, screenRules.Detect(detect.Input{Screen: norm})
}

func (v promptView) ExtractLive(screen, lastLogged string) string {
	lines, detected := parseLiveScreen(screen)
	if len(lines) == 0 {
		return ""
	}

	// Gate 1: Reject idle, overlay, dialog, permission, trust, and slash-menu screens.
	if detected.State == detect.Blocked || detected.State == detect.Idle || detected.Hold {
		return ""
	}
	if hasIdleOrDialogFooter(lines) {
		return ""
	}
	// Require positive working evidence near the bottom (esc to cancel footer
	// or a braille spinner) so splash screens or non-agy output never leak.
	if detected.State != detect.Working && !hasWorkingIndicator(lines) {
		return ""
	}

	cleaned := extractBodyText(lines, false, v)
	if cleaned == "" {
		return ""
	}

	// Suppress text already persisted to transcript_full.jsonl.
	if lastLogged != "" && matchesLogged(cleaned, lastLogged) {
		return ""
	}
	return cleaned
}

func (v promptView) ExtractBaseline(screen string) string {
	lines, detected := parseLiveScreen(screen)
	if len(lines) == 0 {
		return ""
	}

	if detected.State == detect.Blocked || detected.Hold || hasDialogFooter(lines) {
		return ""
	}
	return extractBodyText(lines, true, v)
}

func (v promptView) ExtractTurn(screen string) (int, string) {
	lines, detected := parseLiveScreen(screen)
	if len(lines) == 0 {
		return 0, ""
	}
	if detected.State == detect.Blocked || detected.Hold || hasDialogFooter(lines) {
		return 0, ""
	}
	bodyEnd, _ := stripBottomChrome(lines, true)
	if bodyEnd == 0 {
		return 0, ""
	}
	body := lines[:bodyEnd]

	echoes := userPromptEchoes(body, v.anchor)
	if len(echoes) == 0 {
		return 0, ""
	}
	last := echoes[len(echoes)-1]
	var parts []string
	for _, l := range body[last.start:last.end] {
		parts = append(parts, strings.Fields(strings.TrimPrefix(l, ">"))...)
	}
	return len(echoes), strings.Join(parts, " ")
}

func extractBodyText(lines []string, includeIdleFooter bool, v promptView) string {
	// Step 1: Strip bottom chrome (footer, stacked custom statusLine, prompt
	// composer box, and working spinner) and infer terminal width from the
	// prompt box rule.
	bodyEnd, cols := stripBottomChrome(lines, includeIdleFooter)
	if bodyEnd == 0 {
		return ""
	}
	body := lines[:bodyEnd]

	// Step 2: Anchor below the latest user prompt turn marker.
	turnStart, ok := findCurrentTurnStart(body, v.anchor, v.answered)
	if !ok || turnStart >= len(body) {
		return ""
	}
	turn := body[turnStart:]

	// Step 3: Skip tool call blocks, tool outputs, and boxes in the current turn
	// so only newly streamed assistant prose after the last tool step remains.
	afterTool := skipThroughLastTool(turn)
	if afterTool >= len(turn) {
		return ""
	}
	cand := trimEdgeChrome(turn[afterTool:])
	if len(cand) == 0 {
		return ""
	}

	// Step 4: Dedent common margin and rejoin software-wrapped prose lines
	// while keeping paragraphs, lists, headings, blockquotes, and code fences.
	return formatExtractedLines(cand, cols)
}

func trimTrailingBlanks(lines []string) int {
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return end
}

// hasIdleOrDialogFooter inspects the bottom 10 lines directly so a stacked
// custom statusLine below agy's default footer cannot hide an idle or dialog
// prompt from detect.Bottom(2).
func hasIdleOrDialogFooter(lines []string) bool {
	start := max(0, len(lines)-10)
	for i := start; i < len(lines); i++ {
		if promptFooterRe.MatchString(lines[i]) {
			return true
		}
	}
	return hasDialogFooter(lines)
}

func hasOverlayFooter(lines []string) bool {
	start := max(0, len(lines)-10)
	for i := start; i < len(lines); i++ {
		lower := strings.ToLower(lines[i])
		if strings.Contains(lower, "keyboard:") &&
			(strings.Contains(lower, "esc cancel") ||
				strings.Contains(lower, "esc go back") ||
				strings.Contains(lower, "esc close") ||
				strings.Contains(lower, "esc back") ||
				strings.Contains(lower, "esc exit") ||
				strings.Contains(lower, "tab switch tab")) {
			return true
		}
	}
	return false
}

func hasDialogFooter(lines []string) bool {
	if hasOverlayFooter(lines) {
		return true
	}
	start := max(0, len(lines)-10)
	for i := start; i < len(lines); i++ {
		lower := strings.ToLower(lines[i])
		if strings.Contains(lower, "navigate") &&
			(strings.Contains(lower, "tab amend") ||
				strings.Contains(lower, "esc skip") ||
				strings.Contains(lower, "enter confirm") ||
				strings.Contains(lower, "tab complete")) {
			return true
		}
		if strings.Contains(lower, "esc skip") &&
			(strings.Contains(lower, "enter select") ||
				strings.Contains(lower, "space toggle") ||
				strings.Contains(lower, "write-in")) {
			return true
		}
		if submitAllFooterRe.MatchString(lines[i]) {
			return true
		}
		if strings.Contains(lower, "requesting permission for:") ||
			strings.Contains(lower, "do you trust the contents of this project?") {
			return true
		}
	}
	return false
}

func hasWorkingIndicator(lines []string) bool {
	start := max(0, len(lines)-15)
	for i := start; i < len(lines); i++ {
		if isEscCancelLine(lines[i]) || isSpinnerLine(lines[i]) {
			return true
		}
	}
	return false
}

func isEscCancelLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	if strings.HasPrefix(lower, "esc to cancel") {
		return true
	}
	// Handle "─── esc to cancel" variant matched by esc_cancel_footer_working.
	trimmed := strings.TrimLeft(lower, "─━═ \t")
	return len(trimmed) < len(lower) && strings.HasPrefix(trimmed, "esc to cancel")
}

func isSpinnerLine(line string) bool {
	return spinnerLineRe.MatchString(line)
}

func isHorizontalRule(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	count := 0
	for _, r := range t {
		if r == '─' || r == '━' || r == '═' {
			count++
		} else {
			return false
		}
	}
	return count >= 4
}

func isTurnDivider(line string) bool {
	t := strings.TrimSpace(line)
	if !isHorizontalRule(t) {
		return false
	}
	return utf8.RuneCountInString(t) >= 10
}

// stripBottomChrome removes the footer (plus any stacked custom statusLine
// beneath it), the composer prompt box, and trailing spinners/rules.
// It returns the exclusive end index of the conversation body and the inferred
// terminal column width (0 if unknown).
func stripBottomChrome(lines []string, includeIdleFooter bool) (end int, cols int) {
	end = len(lines)

	// 1. Strip default footer and any custom statusLine below it.
	footerFloor := max(0, end-16)
	for i := end - 1; i >= footerFloor; i-- {
		if isEscCancelLine(lines[i]) || (includeIdleFooter && promptFooterRe.MatchString(lines[i])) {
			end = i
			break
		}
	}
	end = trimTrailingBlanks(lines[:end])

	// 2. Strip the bottommost prompt composer box AND any below-composer dock
	//    (background tasks, Swarm/Agent workers, overflow rows, or partial TUI
	//    redraws) in one step so below-composer chrome can never leak as prose.
	if boxTop, boxBottom := findBottomComposerBox(lines[:end]); boxTop >= 0 {
		if w := utf8.RuneCountInString(strings.TrimSpace(lines[boxTop])); w >= 20 && w > cols {
			cols = w
		}
		if w := utf8.RuneCountInString(strings.TrimSpace(lines[boxBottom])); w >= 20 && w > cols {
			cols = w
		}
		end = boxTop
	} else if end >= 2 && isComposerLine(lines[end-1]) && isHorizontalRule(lines[end-2]) {
		if w := utf8.RuneCountInString(strings.TrimSpace(lines[end-2])); w >= 20 && w > cols {
			cols = w
		}
		end -= 2
	}

	// 3. Iteratively strip stacked chrome immediately above the composer box:
	//    live step checklists, Swarm/Agent status bars, artifact Tip banners,
	//    working spinners, and separator rules.
	for end > 0 {
		prev := end
		if stripped := stripTrailingStepChecklist(lines, end); stripped < end {
			end = stripped
		}
		for end > 0 && (isBottomChromeLine(lines[end-1]) || isActivityContinuationCandidate(lines, end-1)) {
			if isHorizontalRule(lines[end-1]) {
				if w := utf8.RuneCountInString(strings.TrimSpace(lines[end-1])); w >= 20 && w > cols {
					cols = w
				}
			}
			end--
		}
		if end == prev {
			break
		}
	}
	return end, cols
}

func isTipLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	t = strings.TrimLeft(t, "└╰⎿├│┃ \t")
	return strings.HasPrefix(t, "Tip:") ||
		strings.HasPrefix(t, "To disable tips, toggle Show Tips in /settings")
}

func isTitledDivider(line string) bool {
	t := strings.TrimSpace(line)
	if utf8.RuneCountInString(t) < 10 {
		return false
	}
	left := 0
	for _, r := range t {
		if r == '─' || r == '━' || r == '═' {
			left++
		} else {
			break
		}
	}
	if left < 3 {
		return false
	}
	right := 0
	for i := len(t); i > 0; {
		r, sz := utf8.DecodeLastRuneInString(t[:i])
		if r == '─' || r == '━' || r == '═' {
			right++
			i -= sz
		} else {
			break
		}
	}
	if right < 3 {
		return false
	}
	// Require inner title text (letters/digits) and reject table grid lines ("───┼───").
	hasLabel := false
	for _, r := range t {
		switch r {
		case '┼', '╪', '╂', '┿', '┬', '┴', '│', '┃':
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasLabel = true
		}
	}
	return hasLabel
}

func isSwarmChromeLine(line string) bool {
	if isLiveActivityHeader(line) {
		return true
	}
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	rest := strings.TrimLeft(t, "─━═ \t")
	if strings.Contains(rest, "Swarm(") && (startsWithToolGlyph(rest) || isSpinnerLine(rest) || strings.HasPrefix(rest, "Swarm(")) {
		return true
	}
	lower := strings.ToLower(t)
	return strings.Contains(lower, "alt+s board") || strings.Contains(lower, "alt+x dismiss")
}

func isBottomChromeLine(line string) bool {
	return strings.TrimSpace(line) == "" ||
		isSpinnerLine(line) ||
		isHorizontalRule(line) ||
		isTitledDivider(line) ||
		isTipLine(line) ||
		isSwarmChromeLine(line) ||
		isTaskDockLine(line) ||
		isDockOverflowLine(line) ||
		isExpandHint(line)
}

// stripTrailingStepChecklist strips an agy step checklist block immediately
// beneath a working spinner (e.g. "⣟  1/3 steps · ...\n  ⎿  ✓ ...\n     ● ...\n     ○ ...").
func stripTrailingStepChecklist(lines []string, end int) int {
	j := end
	for j > 0 && strings.TrimSpace(lines[j-1]) == "" {
		j--
	}
	items := 0
	hasDetail := false
	for j > 0 && items < 16 {
		l := lines[j-1]
		if !stepChecklistItemRe.MatchString(l) || leadingSpaces(l) < 2 {
			break
		}
		if isToolDetail(l) {
			hasDetail = true
		}
		items++
		j--
	}
	if items > 0 && hasDetail && j > 0 && isSpinnerLine(lines[j-1]) {
		return j - 1
	}
	return end
}

func looksLikeComposerBody(lines []string) bool {
	if len(lines) == 0 {
		return true
	}
	if slices.ContainsFunc(lines, isComposerLine) {
		return true
	}
	// Allow blank composer box.
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			return false
		}
	}
	return true
}

func isComposerLine(line string) bool {
	t := strings.TrimSpace(line)
	return t == ">" || strings.HasPrefix(t, "> ") || t == "❯" || strings.HasPrefix(t, "❯ ")
}

// agy lays its conversation out in two columns, and the plain-text screen
// keeps only that layout to tell what is whose:
//
//   - agy's own items start at column 0: the echo of a user prompt ("> "
//     and the prompt's first line, every further line hanging-indented by
//     two columns), tool steps ("● Ran …"), thought headers and spinners.
//     Items are separated by a blank line.
//   - What the model writes is rendered by glamour inside a two-column
//     document margin: prose, "• " lists, and blockquotes, whose indent
//     token is "│ " ("  │ Note: …"). A rendered reply never puts "> " or a
//     tool glyph at column 0.

// isUserPromptLine reports whether line opens the echo of a user prompt.
func isUserPromptLine(line string) bool {
	return strings.HasPrefix(line, "> ") && strings.TrimSpace(line[2:]) != ""
}

// isArtifactTipLine reports whether line is the tip agy hangs off a tool
// step ("  └ Tip: Press ctrl+r to review pending artifacts."), the only tip
// drawn in the conversation; the others sit under the composer.
func isArtifactTipLine(line string) bool {
	t := strings.TrimSpace(line)
	for _, branch := range []string{"└", "╰", "⎿", "├"} {
		if rest, ok := strings.CutPrefix(t, branch); ok {
			return strings.HasPrefix(strings.TrimSpace(rest), "Tip:")
		}
	}
	return false
}

func isFenceLine(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")
}

func hasSplashBanner(lines []string) bool {
	for _, l := range lines {
		if strings.Contains(l, "Antigravity CLI") || strings.Contains(l, "▄▀▀") || strings.Contains(l, "▀▀▄") {
			return true
		}
	}
	return false
}

func trimEdgeChrome(lines []string) []string {
	start := 0
	for start < len(lines) {
		if isBottomChromeLine(lines[start]) {
			start++
			continue
		}
		break
	}
	end := len(lines)
	for end > start {
		if isBottomChromeLine(lines[end-1]) {
			end--
			continue
		}
		break
	}
	return lines[start:end]
}

func leadingSpaces(line string) int {
	n := 0
	for _, r := range line {
		if r == ' ' {
			n++
		} else {
			break
		}
	}
	return n
}

func matchesLogged(extracted, logged string) bool {
	na := normalizeForCompare(extracted)
	if na == "" {
		return false
	}
	match := func(candidate string) bool {
		nb := normalizeForCompare(candidate)
		if nb == "" {
			return false
		}
		if na == nb {
			return true
		}
		// If only a trailing or interior slice of an already-logged reply fits in
		// the buffer (e.g. long reply scrolled off top, or trailing rule/tip stripped),
		// suppress it as well.
		return utf8.RuneCountInString(na) >= 20 && strings.Contains(nb, na)
	}
	if match(logged) {
		return true
	}
	// agy's TUI may expand [label](file:///abs/path) to /abs/path on screen.
	if strings.Contains(logged, "](file://") {
		if match(fileLinkRe.ReplaceAllString(logged, "$1")) {
			return true
		}
	}
	return false
}

// normalizeForCompare strips markdown block/inline markers that agy renders
// differently on the PTY (links `[label](url)`, heading `#`, list `-`/`+`/`•`,
// blockquote `>`, code fences, horizontal rules, table pipes/box borders,
// backticks, bold/italic/strike `*`/`_`/`~`) and collapses whitespace so PTY
// plain text matches raw markdown stored in transcript_full.jsonl.
func normalizeForCompare(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for line := range strings.SplitSeq(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || isFenceLine(t) || isMarkdownRule(t) || isTitledDivider(t) || tableSeparatorRe.MatchString(t) {
			continue
		}
		// Replace markdown links/images with their visible label text.
		if strings.Contains(t, "](") {
			t = markdownLinkRe.ReplaceAllString(t, "$1")
		}
		// Normalize inline HTML line breaks ("<br>", "<br/>") to spaces.
		if strings.Contains(t, "<") {
			t = htmlBreakRe.ReplaceAllString(t, " ")
		}
		// Strip line-leading heading prefixes ("## Heading" -> "Heading").
		if hashes := strings.TrimLeft(t, "#"); len(hashes) < len(t) && (hashes == "" || strings.HasPrefix(hashes, " ") || strings.HasPrefix(hashes, "\t")) {
			t = strings.TrimSpace(hashes)
		}
		// Strip line-leading blockquote markers, nested ones too, spaced as
		// agy renders them or not ("> > quote", ">> quote" -> "quote").
		for strings.HasPrefix(t, ">") {
			t = strings.TrimSpace(t[1:])
		}
		// Strip line-leading bullet list markers ("- ", "+ ", "* ", "• ", "◦ ", ...).
		if _, body, _, ok := parseListItem(t); ok {
			t = strings.TrimSpace(body)
		}
		runes := []rune(t)
		for i := range runes {
			r := runes[i]
			// Unescape markdown backslash escapes (e.g. "\_" -> "_", "\<" -> "<").
			if r == '\\' && i+1 < len(runes) {
				switch runes[i+1] {
				case '*', '_', '`', '[', ']', '~', '|', '#', '>', '<':
					continue
				}
			}
			switch r {
			case '`', '*', '_', '~', '•', '◦', '▪', '▫', '‣', '∙', '▸':
				continue
			case '|', '─', '━', '═', '│', '┃', '┌', '┐', '└', '┘', '├', '┤', '┬', '┴', '┼', '╭', '╮', '╰', '╯':
				if !inSpace {
					b.WriteByte(' ')
					inSpace = true
				}
				continue
			}
			if unicode.IsSpace(r) {
				if !inSpace {
					b.WriteByte(' ')
					inSpace = true
				}
				continue
			}
			b.WriteRune(r)
			inSpace = false
		}
		if !inSpace {
			b.WriteByte(' ')
			inSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

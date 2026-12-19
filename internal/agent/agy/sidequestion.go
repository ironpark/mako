package agy

import (
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

var (
	agyBtwHeader = regexp.MustCompile(`(?i)^(?:/btw(?:\s|$)|btw\s*[:·]|side\s+question\b)`)
	// agyBtwFooterPattern is the overlay's last row once it has answered:
	// "esc to dismiss" on its own, or closing a row of key hints, as
	// "Tab to expand · Enter/Esc to dismiss" and
	// "... (truncated) — Tab to expand · ←/→ to navigate · Enter/Esc to dismiss".
	// Each hint before the close one is "<key> to <action> ·", so prose that
	// ends in "esc to dismiss" is no footer.
	agyBtwFooterPattern = `(?i)^\s*[│┃║]\s*(?:(?:\.\.\.|…)\s*\(truncated\)\s*[—–-]\s*)?(?:[^\s·│┃║]+\s+to\s+[^·│┃║]+?\s*·\s*)*(?:press\s+)?(?:enter\s*(?:/|or)\s*)?esc(?:\s*(?:/|or)\s*enter)?\s+to\s+(?:dismiss|close)(?:\s*[│┃║])?\s*$`
	// agyBtwBusyPattern is its last row while it answers:
	// "⢿  Generating... (Enter/Esc to cancel)".
	agyBtwBusyPattern = `(?i)^\s*[│┃║]\s*[\x{2801}-\x{28FF}]+\s+\S.*\((?:enter\s*/\s*)?esc\s+to\s+cancel\)\s*$`
	agyBtwFooter      = regexp.MustCompile(agyBtwFooterPattern)
	agyBtwBusy        = regexp.MustCompile(agyBtwBusyPattern)
	agyBtwTruncated   = regexp.MustCompile(`(?i)\(truncated\).*\btab\s+to\s+expand\b`)
	agyBtwToolsLine   = regexp.MustCompile(`(?i)^called\s+\d+\s+tools?\b`)
	agyPromptLine     = regexp.MustCompile(`^\s*>(?:[\s\x{00a0}]|$)`)
	agyModeHintLine   = regexp.MustCompile(`(?i)^(?:auto|plan|accept[- ]edits|manual|yolo)\s+mode:\s+.*\(shift\+tab\s+to\s+cycle\)$`)
	agyRuleLine       = regexp.MustCompile(`^\s*─{4,}\s*$`)
	agySpinnerLine    = regexp.MustCompile(`^\s*[\x{2801}-\x{28FF}]+\s+\S`)
)

// SideQuestionCanAsk reports whether agy's terminal screen can safely accept
// `/btw <question>` without answering a dialog or colliding with an overlay,
// slash menu, or compaction.
func (a *Agent) SideQuestionCanAsk(screen, title string) (bool, string) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return false, "the agent screen is not ready"
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return false, "a side question overlay is already open"
	}
	for _, in := range []detect.Input{
		{Screen: trimmed},
		{Screen: trimmed, Title: title},
	} {
		r := screenRules.Detect(in)
		if r.ID == "btw_overlay" {
			return false, "a side question overlay is already open"
		}
		if r.State == detect.Blocked {
			return false, "the agent is waiting on an approval, dialog, or form"
		}
		if r.Hold {
			return false, "a modal view is open over the prompt"
		}
		if r.ID == "slash_menu" {
			return false, "a slash command menu is open in the terminal"
		}
	}
	if a.hasOverlayView(trimmed) {
		return false, "a modal view is open over the prompt"
	}
	if agent.ScreenShowsCompacting(trimmed) {
		return false, "the agent is compacting the conversation"
	}
	ready, empty := agyPromptBoxState(trimmed)
	if !ready {
		return false, "the agent prompt is not ready"
	}
	if !empty {
		return false, "the agent prompt has unsent text"
	}
	return true, ""
}

func agyPromptBoxState(screen string) (ready, empty bool) {
	lines := strings.Split(screen, "\n")
	start := max(len(lines)-12, 0)
	bottom := strings.ToLower(strings.Join(lines[start:], "\n"))
	for _, blocked := range []string{
		"tab amend",
		"esc skip",
		"enter confirm",
		"enter select",
		"enter submit all",
		"do you trust the contents",
		"keyboard:",
	} {
		if strings.Contains(bottom, blocked) {
			return false, false
		}
	}
	// Locate the prompt box: the lowest span closed by a horizontal rule that
	// holds the prompt line. A status band agy draws under the composer (a
	// swarm's, say) ends in a rule of its own, so the last two rules need not
	// be the composer's.
	var rules []int
	for i := start; i < len(lines); i++ {
		if agyRuleLine.MatchString(lines[i]) {
			rules = append(rules, i)
		}
	}
	promptIdx, boxStart, boxEnd := -1, start, -1
	for k := len(rules) - 1; k >= 0 && promptIdx < 0; k-- {
		from := start
		if k > 0 {
			from = rules[k-1] + 1
		}
		for i := from; i < rules[k]; i++ {
			if agyPromptLine.MatchString(lines[i]) {
				promptIdx, boxStart, boxEnd = i, from, rules[k]
				break
			}
		}
	}
	if promptIdx < 0 {
		return false, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[promptIdx]), ">"))
	rest = strings.Trim(rest, "\u00a0 ")
	if rest != "" && !agyModeHintLine.MatchString(rest) {
		return true, false
	}
	for i := boxStart; i < boxEnd; i++ {
		if i == promptIdx {
			continue
		}
		if strings.TrimSpace(strings.Trim(lines[i], "\u00a0")) != "" {
			return true, false
		}
	}
	return true, true
}

// SideQuestionCommand formats question as agy's native `/btw` command.
func (*Agent) SideQuestionCommand(question string) string {
	q := agent.NormalizeSideQuestion(question)
	if q == "" {
		return ""
	}
	return "/btw " + q
}

// agyBtwOverlay finds agy's `/btw` overlay in lines: the rows of its header
// and of its last row, and whether that row says it is still answering or
// has cut a long answer short. It requires agy's vertical frame bars from
// header to last row, and that row near the bottom, so turn output or
// scrollback cannot spoof an overlay or trigger a stray Escape.
func agyBtwOverlay(lines []string) (headerIdx, footerIdx int, busy, truncated, ok bool) {
	scanStart := max(len(lines)-24, 0)
	footerIdx = -1
	for i := len(lines) - 1; i >= scanStart; i-- {
		if agyBtwBusy.MatchString(lines[i]) {
			footerIdx, busy = i, true
			break
		}
		if agyBtwFooter.MatchString(lines[i]) {
			footerIdx, truncated = i, agyBtwTruncated.MatchString(lines[i])
			break
		}
	}
	if footerIdx < 0 {
		return 0, 0, false, false, false
	}
	// Trailing lines below agy's overlay may only be closing borders, the prompt
	// box, or status footers — never subsequent assistant output. What agy
	// draws under the prompt box's closing rule is a status band, a swarm's
	// say, and is not read.
	sawPrompt := false
	for i := footerIdx + 1; i < len(lines); i++ {
		s := strings.TrimSpace(lines[i])
		if agyPromptLine.MatchString(lines[i]) {
			sawPrompt = true
			continue
		}
		if agyRuleLine.MatchString(lines[i]) {
			if sawPrompt {
				break
			}
			continue
		}
		if s == "" || agent.IsHorizontalBorder(s) {
			continue
		}
		low := strings.ToLower(s)
		if strings.HasPrefix(low, "? for shortcuts") || strings.HasPrefix(low, "esc to cancel") {
			continue
		}
		return 0, 0, false, false, false
	}

	// The header is as far up as the frame runs unbroken: an answer unfolded
	// is taller than the rows the last row is looked for in.
	for i := footerIdx - 1; i >= 0; i-- {
		if !agent.HasSideOverlayFrame(lines[i]) {
			break
		}
		if agyBtwHeader.MatchString(agent.StripSideOverlayBorders(lines[i])) {
			return i, footerIdx, busy, truncated, true
		}
	}
	return 0, 0, false, false, false
}

// SideQuestionParse reads agy's `/btw` overlay from screen. An answer agy cut
// short is pending until SideQuestionExpand's keys have unfolded it.
func (*Agent) SideQuestionParse(screen string) (string, agent.SideQuestionState) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return "", agent.SideQuestionNone
	}
	lines := strings.Split(trimmed, "\n")
	headerIdx, footerIdx, busy, truncated, ok := agyBtwOverlay(lines)
	if !ok {
		return "", agent.SideQuestionNone
	}

	var body []string
	spinning := busy
	for _, raw := range lines[headerIdx+1 : footerIdx] {
		clean := agent.StripSideOverlayBorders(raw)
		if agySpinnerLine.MatchString(clean) {
			spinning = true
			continue
		}
		// "Called 12 tools (9 read_file, 3 run_command)" heads an answer that
		// took tools, and is not of it.
		if agyBtwToolsLine.MatchString(clean) {
			continue
		}
		low := strings.ToLower(clean)
		if strings.HasPrefix(low, "? for shortcuts") || strings.HasPrefix(low, "esc to cancel") {
			continue
		}
		body = append(body, raw)
	}

	answer, loadingOnly := agent.CleanSideAnswer(body)
	if answer != "" && !loadingOnly && !spinning && !truncated {
		return answer, agent.SideQuestionDone
	}
	return answer, agent.SideQuestionPending
}

// SideQuestionExpand returns Tab while agy's `/btw` overlay shows an answer
// it cut short, which unfolds it where it is.
func (*Agent) SideQuestionExpand(screen string) []byte {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	if _, _, _, truncated, ok := agyBtwOverlay(lines); ok && truncated {
		return []byte("\t")
	}
	return nil
}

// SideQuestionDismiss returns Escape only while agy's `/btw` overlay is visible.
func (a *Agent) SideQuestionDismiss(screen string) []byte {
	return a.SideQuestionDismissFor(screen, agent.KeymapContext{})
}

// SideQuestionDismissFor resolves agy's overlay dismiss shortcut against kc's
// user keybindings and live terminal keyboard mode.
func (a *Agent) SideQuestionDismissFor(screen string, kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.SideQuestionDismissStepsFor(screen, kc))
}

// SideQuestionDismissStepsFor resolves agy's overlay dismiss shortcut as
// per-step chord slices.
func (a *Agent) SideQuestionDismissStepsFor(screen string, kc agent.KeymapContext) [][]byte {
	if _, st := a.SideQuestionParse(screen); st != agent.SideQuestionNone {
		km := loadAgyKeymap(kc)
		if steps, _, err := km.encodeActionSteps(kc, agyActCancel); err == nil {
			return steps
		}
	}
	return nil
}

var _ agent.SideQuestionComposer = (*Agent)(nil)

// InspectComposer structurally identifies agy's single active bottom composer
// box (lowest horizontal-rule-bounded box holding `>`, excluding any below-box
// swarm status band, and containing cursorY), verifies no dialog, overlay,
// slash menu, compaction, or Vim non-insert mode is active, and returns the
// exact composer text and cursor-at-end state.
func (a *Agent) InspectComposer(screen, title string, cursorX, cursorY, cols, rows int) agent.ComposerState {
	if cols <= 0 || rows <= 0 || cursorX < 0 || cursorX > cols || cursorY < 0 || cursorY >= rows {
		return agent.ComposerState{}
	}
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return agent.ComposerState{}
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return agent.ComposerState{}
	}
	for _, in := range []detect.Input{
		{Screen: trimmed},
		{Screen: trimmed, Title: title},
	} {
		r := screenRules.Detect(in)
		if r.ID == "btw_overlay" || r.ID == "slash_menu" || r.State == detect.Blocked || r.Hold {
			return agent.ComposerState{}
		}
	}
	if a.hasOverlayView(trimmed) {
		return agent.ComposerState{}
	}

	lines := strings.Split(screen, "\n")
	if cursorY >= len(lines) {
		return agent.ComposerState{}
	}

	topRule, botRule, ok := agyActiveComposerBounds(lines)
	if !ok || cursorY <= topRule || cursorY >= botRule {
		return agent.ComposerState{}
	}

	if agent.HasVimNonInsertIndicator([]string{lines[topRule], lines[botRule]}) {
		return agent.ComposerState{}
	}
	below := lines[botRule+1:]
	if agent.HasVimNonInsertIndicator(below) || agent.HasSlashMenuBelow(below) {
		return agent.ComposerState{}
	}
	for _, line := range below {
		if agyPromptLine.MatchString(line) {
			return agent.ComposerState{}
		}
		low := strings.ToLower(line)
		for _, blocked := range []string{
			"tab amend",
			"esc skip",
			"enter confirm",
			"enter select",
			"enter submit all",
			"do you trust the contents",
			"keyboard:",
			"tab complete",
			"tab to complete",
			"↑/↓ navigate",
			"esc cancel",
			"esc go back",
			"do you want to proceed?",
			"waiting for permission",
			"allow command?",
		} {
			if strings.Contains(low, blocked) {
				return agent.ComposerState{}
			}
		}
	}

	if agent.ScreenShowsCompacting(agent.BlankLineRange(lines, topRule+1, botRule)) {
		return agent.ComposerState{}
	}

	return agent.ExtractComposerBox(lines[topRule+1:botRule], ">", cursorX, cursorY, topRule+1, cols, agyModeHintLine.MatchString)
}

// ClearComposerKeys returns lock-free encoded Ctrl+U to clear a verified single
// logical line in agy's composer. Never emits Esc, Ctrl+C, Ctrl+E, or Ctrl+Z.
func (*Agent) ClearComposerKeys(pastedCmd string, encode func(names []string) []byte) []byte {
	return agent.ClearSingleLineComposerKeys(pastedCmd, encode)
}

func isAgyHorizontalRule(line string) bool {
	if agyRuleLine.MatchString(line) {
		return true
	}
	s := strings.TrimSpace(line)
	if s == "" {
		return false
	}
	if agent.IsHorizontalBorder(s) {
		n := 0
		for _, r := range s {
			if r == '─' || r == '━' || r == '═' {
				n++
			}
		}
		return n >= 4
	}
	n := 0
	for _, r := range s {
		if r == '─' || r == '━' || r == '═' {
			n++
		} else {
			break
		}
	}
	return n >= 3
}

// agyActiveComposerBounds locates the lowest horizontal-rule-bounded box
// containing an agy prompt glyph (>), skipping below-composer status bands such
// as swarm summaries. It never falls back to older boxes above the composer.
func agyActiveComposerBounds(lines []string) (topRule, botRule int, ok bool) {
	var rules []int
	for i, line := range lines {
		if isAgyHorizontalRule(line) {
			rules = append(rules, i)
		}
	}
	for k := len(rules) - 1; k >= 1; k-- {
		top, bot := rules[k-1], rules[k]
		if bot-top < 2 {
			continue
		}
		for i := top + 1; i < bot; i++ {
			if agyPromptLine.MatchString(lines[i]) {
				return top, bot, true
			}
		}
	}
	return 0, 0, false
}

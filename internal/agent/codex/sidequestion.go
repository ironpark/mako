package codex

import (
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

var (
	codexSideFramedHeader = regexp.MustCompile(`(?i)^(?:/side(?:\s|$)|/btw(?:\s|$)|side\s+conversation\b)`)
	codexSidePlainHeader  = regexp.MustCompile(`(?i)^(?:/side\s+\S|side\s+conversation\s*$)`)
	codexSideFooter       = regexp.MustCompile(`(?i)^\s*(?:[│┃║]\s*)?(?:press\s+)?esc\s+to\s+(?:close|dismiss|return)(?:\s*[│┃║])?\s*$`)
	codexSideTimer        = regexp.MustCompile(`(?i)\((?:[0-9]+[hm] )*[0-9]+s(?:\s*•\s*[^)]*to interrupt)?\)`)
)

// SideQuestionCanAsk reports whether Codex's terminal screen can safely accept
// a native `/side` command without answering a dialog or colliding with an
// overlay or compaction.
func (a *Agent) SideQuestionCanAsk(screen, title string) (bool, string) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return false, "the agent screen is not ready"
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return false, "a side conversation overlay is already open"
	}
	for _, in := range []detect.Input{
		{Screen: trimmed},
		{Screen: trimmed, Title: title},
	} {
		r := screenRules.Detect(in)
		if r.ID == "side_overlay" {
			return false, "a side conversation overlay is already open"
		}
		if r.State == detect.Blocked {
			return false, "the agent is waiting on an approval, dialog, or form"
		}
		if r.Hold {
			return false, "a modal view is open over the prompt"
		}
	}
	if agent.ScreenShowsCompacting(trimmed) {
		return false, "the agent is compacting the conversation"
	}
	lines := strings.Split(trimmed, "\n")
	promptIdx, ok := currentPrompt(lines)
	if !ok {
		return false, "the agent prompt is not ready"
	}
	if !codexPromptEmpty(lines, promptIdx) {
		return false, "the agent prompt has unsent text"
	}
	after := strings.ToLower(afterPrompt(detect.Input{Screen: trimmed}))
	for _, blocked := range []string{
		"enter to confirm",
		"esc to cancel",
		"enter to submit",
		"enter to select",
		"allow command?",
	} {
		if strings.Contains(after, blocked) {
			return false, "the agent is waiting on an approval, dialog, or form"
		}
	}
	return true, ""
}

func codexPromptEmpty(lines []string, promptIdx int) bool {
	if promptIdx < 0 || promptIdx >= len(lines) {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[promptIdx]), "›"))
	rest = strings.Trim(rest, "\u00a0 ")
	if rest != "" && !isCodexPlaceholder(rest) {
		return false
	}
	// Reject multiline unsent drafts immediately below the prompt line.
	if promptIdx+1 < len(lines) {
		s := strings.TrimSpace(lines[promptIdx+1])
		if s != "" && !agent.IsHorizontalBorder(s) {
			low := strings.ToLower(s)
			isFooter := strings.Contains(low, "% context left") ||
				strings.HasPrefix(low, "? for shortcuts") ||
				strings.Contains(low, "tab to queue") ||
				strings.Contains(low, "esc to interrupt") ||
				strings.Contains(low, "shift+tab")
			if !isFooter {
				return false
			}
		}
	}
	return true
}

func isCodexPlaceholder(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "ask codex", "ask codex to do anything":
		return true
	default:
		return false
	}
}

// SideQuestionCommand formats question as Codex's native `/side` command.
func (*Agent) SideQuestionCommand(question string) string {
	q := agent.NormalizeSideQuestion(question)
	if q == "" {
		return ""
	}
	return "/side " + q
}

// SideQuestionParse reads Codex's `/side` (or `/btw`) overlay from screen.
// It requires an anchored overlay footer near the bottom of the screen and
// structural overlay framing (or an exact `Side conversation` / `/side` header)
// so scrollback or turn output cannot spoof an overlay or trigger a stray ESC.
func (*Agent) SideQuestionParse(screen string) (string, agent.SideQuestionState) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return "", agent.SideQuestionNone
	}
	lines := strings.Split(trimmed, "\n")
	scanStart := max(len(lines)-28, 0)
	footerIdx := -1
	for i := len(lines) - 1; i >= scanStart; i-- {
		if codexSideFooter.MatchString(lines[i]) {
			footerIdx = i
			break
		}
	}
	if footerIdx < 0 {
		return "", agent.SideQuestionNone
	}
	// Trailing lines below the overlay footer may only be closing borders or
	// status lines, never a subsequent reply block or prompt line.
	for i := footerIdx + 1; i < len(lines); i++ {
		s := strings.TrimSpace(lines[i])
		if s == "" || agent.IsHorizontalBorder(s) {
			continue
		}
		if promptLine(s) || blockLine(s) {
			return "", agent.SideQuestionNone
		}
		low := strings.ToLower(s)
		if strings.Contains(low, "% context left") || strings.HasPrefix(low, "? for shortcuts") {
			continue
		}
		return "", agent.SideQuestionNone
	}

	footerFramed := agent.HasSideOverlayFrame(lines[footerIdx])
	headerIdx := -1
	for i := footerIdx - 1; i >= scanStart; i-- {
		raw := strings.TrimSpace(lines[i])
		if promptLine(raw) {
			continue
		}
		framed := agent.HasSideOverlayFrame(lines[i])
		if footerFramed && !framed {
			continue
		}
		clean := agent.StripSideOverlayBorders(lines[i])
		if framed {
			if codexSideFramedHeader.MatchString(clean) {
				headerIdx = i
				break
			}
		} else if codexSidePlainHeader.MatchString(clean) {
			headerIdx = i
			break
		}
	}
	if headerIdx < 0 {
		return "", agent.SideQuestionNone
	}
	if !footerFramed && len(lines)-1-footerIdx > 2 {
		return "", agent.SideQuestionNone
	}

	var body []string
	working := false
	for _, raw := range lines[headerIdx+1 : footerIdx] {
		clean := agent.StripSideOverlayBorders(raw)
		if clean == "" {
			body = append(body, "")
			continue
		}
		if promptLine(clean) {
			continue
		}
		if codexSideTimer.MatchString(clean) {
			working = true
			continue
		}
		if after, ok := strings.CutPrefix(clean, "• "); ok {
			clean = strings.TrimSpace(after)
		}
		body = append(body, clean)
	}

	answer, loadingOnly := agent.CleanSideAnswer(body)
	if answer != "" && !loadingOnly && !working {
		return answer, agent.SideQuestionDone
	}
	return answer, agent.SideQuestionPending
}

// SideQuestionDismiss returns Escape only while Codex's side overlay is visible.
func (a *Agent) SideQuestionDismiss(screen string) []byte {
	return a.SideQuestionDismissFor(screen, agent.KeymapContext{})
}

// SideQuestionDismissFor resolves Codex's overlay dismiss shortcut against
// kc's user/project keybindings and live terminal keyboard mode.
func (a *Agent) SideQuestionDismissFor(screen string, kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.SideQuestionDismissStepsFor(screen, kc))
}

// SideQuestionDismissStepsFor resolves Codex's overlay dismiss shortcut as
// per-step chord slices.
func (a *Agent) SideQuestionDismissStepsFor(screen string, kc agent.KeymapContext) [][]byte {
	if _, st := a.SideQuestionParse(screen); st != agent.SideQuestionNone {
		km := loadCodexKeymap(kc)
		if steps, _, err := km.encodeActionSteps(kc, codexActInterrupt, true); err == nil {
			return steps
		}
	}
	return nil
}

var _ agent.SideQuestionComposer = (*Agent)(nil)

var codexSlashPopupRow = regexp.MustCompile(`^\s*(?:›[\s\x{00a0}]+)?/[a-zA-Z][a-zA-Z0-9_-]*(?:\s{2,}\S|\s*$)`)

// InspectComposer structurally identifies Codex's single active bottom composer
// (starting at the lowest › prompt line with no subsequent reply block and
// containing cursorY), verifies no dialog, overlay, slash menu, compaction, or
// Vim non-insert mode is active, and returns the exact composer text and
// cursor-at-end state.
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
		if r.ID == "side_overlay" || r.State == detect.Blocked || r.Hold {
			return agent.ComposerState{}
		}
	}

	lines := strings.Split(screen, "\n")
	if cursorY >= len(lines) {
		return agent.ComposerState{}
	}

	promptIdx, ok := codexActivePromptRow(lines)
	if !ok {
		return agent.ComposerState{}
	}

	composerEnd := codexComposerEnd(lines, promptIdx)
	if cursorY < promptIdx || cursorY >= composerEnd {
		return agent.ComposerState{}
	}

	below := lines[composerEnd:]
	if agent.HasVimNonInsertIndicator(below) || agent.HasSlashMenuBelow(below) {
		return agent.ComposerState{}
	}
	for _, line := range below {
		if codexHasDialogCue(line) {
			return agent.ComposerState{}
		}
	}
	// Guard against borderless dialogs, Vim badges, or slash popups drawn
	// directly below › inside the trailing region.
	for i := promptIdx + 1; i < composerEnd; i++ {
		if codexHasDialogCue(lines[i]) || agent.HasVimNonInsertIndicator([]string{lines[i]}) || codexSlashPopupRow.MatchString(lines[i]) {
			return agent.ComposerState{}
		}
	}
	// Check an optional top border immediately above promptIdx for Vim mode badges.
	if promptIdx > 0 && agent.IsHorizontalBorder(lines[promptIdx-1]) && agent.HasVimNonInsertIndicator([]string{lines[promptIdx-1]}) {
		return agent.ComposerState{}
	}

	if agent.ScreenShowsCompacting(agent.BlankLineRange(lines, promptIdx, composerEnd)) {
		return agent.ComposerState{}
	}

	return agent.ExtractComposerBox(lines[promptIdx:composerEnd], "›", cursorX, cursorY, promptIdx, cols, isCodexPlaceholder)
}

// ClearComposerKeys returns lock-free encoded Ctrl+U to clear a verified single
// logical line in Codex's Ratatui composer. Never emits Esc, Ctrl+C, Ctrl+E,
// or Ctrl+Z.
func (*Agent) ClearComposerKeys(pastedCmd string, encode func(names []string) []byte) []byte {
	return agent.ClearSingleLineComposerKeys(pastedCmd, encode)
}

func codexPromptRowMatch(line string) bool {
	s := strings.TrimRight(line, "\r")
	s = strings.TrimLeft(s, " ")
	for _, prefix := range []string{"│", "┃"} {
		if after, ok := strings.CutPrefix(s, prefix); ok {
			s = strings.TrimLeft(after, " ")
			break
		}
	}
	return s == "›" || strings.HasPrefix(s, "› ") || strings.HasPrefix(s, "›\u00a0")
}

func codexActivePromptRow(lines []string) (int, bool) {
	for i := len(lines) - 1; i >= 0; i-- {
		if codexPromptRowMatch(lines[i]) {
			for j := i + 1; j < len(lines); j++ {
				if blockLine(strings.TrimSpace(lines[j])) {
					return 0, false
				}
			}
			return i, true
		}
	}
	return 0, false
}

func codexComposerEnd(lines []string, promptIdx int) int {
	// If Codex drew a horizontal border below the prompt, stop at that border.
	for i := promptIdx + 1; i < len(lines); i++ {
		if agent.IsHorizontalBorder(lines[i]) {
			return i
		}
	}
	// Otherwise walk upward from the bottom past trailing blank lines and
	// explicit Codex footer rows.
	end := len(lines)
	for end > promptIdx+1 {
		s := strings.TrimSpace(strings.Trim(lines[end-1], "\u00a0"))
		if s == "" || isCodexFooterLine(s) {
			end--
			continue
		}
		break
	}
	return end
}

func isCodexFooterLine(trimmed string) bool {
	low := strings.ToLower(trimmed)
	return strings.Contains(low, "% context left") ||
		strings.HasPrefix(low, "? for shortcuts") ||
		strings.Contains(low, "tab to queue") ||
		strings.Contains(low, "esc to interrupt") ||
		strings.Contains(low, "shift+tab")
}

func codexHasDialogCue(line string) bool {
	low := strings.ToLower(line)
	for _, blocked := range []string{
		"enter to confirm",
		"esc to cancel",
		"enter to submit",
		"enter to select",
		"allow command?",
		"tab to complete",
		"tab complete",
		"↑/↓ to navigate",
		"do you want to proceed?",
		"waiting for permission",
	} {
		if strings.Contains(low, blocked) {
			return true
		}
	}
	return false
}

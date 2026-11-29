package agy

import (
	"regexp"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/detect"
)

var (
	agyBtwHeader    = regexp.MustCompile(`(?i)^(?:/btw(?:\s|$)|btw\s*[:·]|side\s+question\b)`)
	agyBtwFooter    = regexp.MustCompile(`(?i)^\s*[│┃║]\s*(?:press\s+)?esc\s+to\s+(?:dismiss|close)(?:\s*[│┃║])?\s*$`)
	agyPromptLine   = regexp.MustCompile(`^\s*>(?:\s|$)`)
	agyModeHintLine = regexp.MustCompile(`(?i)^(?:auto|plan|accept[- ]edits|manual|yolo)\s+mode:\s+.*\(shift\+tab\s+to\s+cycle\)$`)
	agyRuleLine     = regexp.MustCompile(`^\s*─{4,}\s*$`)
	agySpinnerLine  = regexp.MustCompile(`^\s*[\x{2801}-\x{28FF}]+\s+\S`)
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
	if a.Recall(trimmed) != nil {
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
	// Locate the bottom prompt box enclosed by horizontal rule lines.
	botRule := -1
	topRule := -1
	for i := len(lines) - 1; i >= start; i-- {
		if agyRuleLine.MatchString(lines[i]) {
			if botRule < 0 {
				botRule = i
			} else {
				topRule = i
				break
			}
		}
	}
	if botRule < 0 {
		return false, false
	}
	boxStart := start
	boxEnd := botRule
	if topRule >= 0 {
		boxStart = topRule + 1
	}
	promptIdx := -1
	for i := boxStart; i < boxEnd; i++ {
		if agyPromptLine.MatchString(lines[i]) {
			promptIdx = i
			break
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

// SideQuestionParse reads agy's `/btw` overlay from screen. It requires agy's
// vertical frame bars and an anchored close footer near the bottom so turn
// output or scrollback cannot spoof an overlay or trigger a stray Escape.
func (*Agent) SideQuestionParse(screen string) (string, agent.SideQuestionState) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return "", agent.SideQuestionNone
	}
	lines := strings.Split(trimmed, "\n")
	scanStart := max(len(lines)-24, 0)
	footerIdx := -1
	for i := len(lines) - 1; i >= scanStart; i-- {
		if agyBtwFooter.MatchString(lines[i]) {
			footerIdx = i
			break
		}
	}
	if footerIdx < 0 {
		return "", agent.SideQuestionNone
	}
	// Trailing lines below agy's overlay may only be closing borders, the prompt
	// box, or status footers — never subsequent assistant output.
	for i := footerIdx + 1; i < len(lines); i++ {
		s := strings.TrimSpace(lines[i])
		if s == "" || agyRuleLine.MatchString(lines[i]) || agyPromptLine.MatchString(lines[i]) || agent.IsHorizontalBorder(s) {
			continue
		}
		low := strings.ToLower(s)
		if strings.HasPrefix(low, "? for shortcuts") || strings.HasPrefix(low, "esc to cancel") {
			continue
		}
		return "", agent.SideQuestionNone
	}

	headerIdx := -1
	for i := footerIdx - 1; i >= scanStart; i-- {
		if !agent.HasSideOverlayFrame(lines[i]) {
			// Require a contiguous framed overlay block from header to footer.
			break
		}
		clean := agent.StripSideOverlayBorders(lines[i])
		if agyBtwHeader.MatchString(clean) {
			headerIdx = i
			break
		}
	}
	if headerIdx < 0 {
		return "", agent.SideQuestionNone
	}

	var body []string
	spinning := false
	for _, raw := range lines[headerIdx+1 : footerIdx] {
		clean := agent.StripSideOverlayBorders(raw)
		if agySpinnerLine.MatchString(clean) {
			spinning = true
			continue
		}
		low := strings.ToLower(clean)
		if strings.HasPrefix(low, "? for shortcuts") || strings.HasPrefix(low, "esc to cancel") {
			continue
		}
		body = append(body, raw)
	}

	answer, loadingOnly := agent.CleanSideAnswer(body)
	if answer != "" && !loadingOnly && !spinning {
		return answer, agent.SideQuestionDone
	}
	return answer, agent.SideQuestionPending
}

// SideQuestionDismiss returns Escape only while agy's `/btw` overlay is visible.
func (a *Agent) SideQuestionDismiss(screen string) []byte {
	if _, st := a.SideQuestionParse(screen); st != agent.SideQuestionNone {
		return []byte("\x1b")
	}
	return nil
}

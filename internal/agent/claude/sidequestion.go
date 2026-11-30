package claude

import (
	"regexp"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/detect"
)

var (
	claudeBtwSlashHeader  = regexp.MustCompile(`(?i)^/btw(?:\s|$)`)
	claudeBtwFramedHeader = regexp.MustCompile(`(?i)^(?:/btw(?:\s|$)|btw\s*[:·])`)
	claudeBtwFooter       = regexp.MustCompile(`(?i)^\s*(?:[│┃║]\s*)?(?:press\s+)?(?:esc(?:\s*(?:or|/)\s*(?:enter|space))?|enter(?:\s*(?:or|/)\s*esc)?)\s+to\s+(?:close|dismiss)(?:\s*[│┃║])?\s*$`)
	// Claude Code pads an empty prompt with U+00A0, which Go's \s leaves out.
	claudePromptRow = regexp.MustCompile(`^\s*❯(?:[\s\x{00a0}]|$)`)
)

// SideQuestionCanAsk reports whether Claude Code's terminal screen can safely
// accept a `/btw <question>` command without answering a dialog or colliding
// with an overlay or compaction.
func (a *Agent) SideQuestionCanAsk(screen, title string) (bool, string) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return false, "the agent screen is not ready"
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return false, "a side question overlay is already open"
	}
	// Check screen-only rules first so a stale working title spinner never masks
	// a lower-priority permission dialog or form on screen.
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
	}
	if a.Recall(trimmed) != nil {
		return false, "another view is open over the main prompt"
	}
	if agent.ScreenShowsCompacting(trimmed) {
		return false, "the agent is compacting the conversation"
	}
	ready, empty := claudePromptBoxState(trimmed)
	if !ready {
		return false, "the agent prompt is not ready"
	}
	if !empty {
		return false, "the agent prompt has unsent text"
	}
	return true, ""
}

func claudePromptBoxState(screen string) (ready, empty bool) {
	// Reject if the prompt area contains picker/dialog navigation cues.
	pb := strings.ToLower(detect.PromptBox(detect.Input{Screen: screen}))
	for _, blocked := range []string{
		"enter to select",
		"enter to confirm",
		"esc to cancel",
		"tab/arrow keys",
		"arrow keys to navigate",
		"↑/↓ to navigate",
		"do you want to proceed?",
		"waiting for permission",
	} {
		if strings.Contains(pb, blocked) {
			return false, false
		}
	}
	lines := strings.Split(screen, "\n")
	start := max(len(lines)-12, 0)
	promptIdx := -1
	for i := len(lines) - 1; i >= start; i-- {
		if claudePromptRow.MatchString(lines[i]) {
			promptIdx = i
			break
		}
	}
	if promptIdx < 0 {
		return false, false
	}
	// Require an empty prompt line so pasting `/btw ...` never concatenates with
	// unsent user text and submits it as a regular turn.
	after := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[promptIdx]), "❯"))
	after = strings.Trim(after, "\u00a0 ")
	if after != "" {
		return true, false
	}
	// Also reject multiline unsent drafts inside the prompt box before its closing rule.
	for i := promptIdx + 1; i < len(lines); i++ {
		if agent.IsHorizontalBorder(lines[i]) {
			break
		}
		if strings.TrimSpace(strings.Trim(lines[i], "\u00a0")) != "" {
			// Stop before status footer if there was no bottom rule.
			low := strings.ToLower(strings.TrimSpace(lines[i]))
			if strings.HasPrefix(low, "? for shortcuts") || strings.Contains(low, "shift+tab") || strings.Contains(low, "esc to interrupt") {
				break
			}
			return true, false
		}
	}
	return true, true
}

// SideQuestionCommand formats question as Claude Code's native `/btw` command.
func (*Agent) SideQuestionCommand(question string) string {
	q := agent.NormalizeSideQuestion(question)
	if q == "" {
		return ""
	}
	return "/btw " + q
}

// SideQuestionParse reads Claude Code's `/btw` overlay from screen, returning
// the extracted answer and whether the overlay is absent, loading, or done.
// It requires an explicit anchored overlay footer near the bottom of the screen
// and structural overlay framing (or `/btw` command header) so scrollback or
// active turn output can never spoof an overlay or trigger a stray Escape.
func (*Agent) SideQuestionParse(screen string) (string, agent.SideQuestionState) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return "", agent.SideQuestionNone
	}
	lines := strings.Split(trimmed, "\n")
	// Scan from the bottom within a bounded window so old scrollback lines
	// mentioning "/btw" do not masquerade as an active overlay.
	scanStart := max(len(lines)-28, 0)
	footerIdx := -1
	for i := len(lines) - 1; i >= scanStart; i-- {
		if claudeBtwFooter.MatchString(lines[i]) {
			footerIdx = i
			break
		}
	}
	if footerIdx < 0 {
		return "", agent.SideQuestionNone
	}
	// Trailing lines below the overlay footer may only be closing borders or
	// status-bar chrome, never a live prompt box or subsequent turn output.
	for i := footerIdx + 1; i < len(lines); i++ {
		if claudePromptRow.MatchString(lines[i]) {
			return "", agent.SideQuestionNone
		}
		if agent.IsHorizontalBorder(lines[i]) || strings.TrimSpace(lines[i]) == "" {
			continue
		}
		low := strings.ToLower(strings.TrimSpace(lines[i]))
		if strings.HasPrefix(low, "? for shortcuts") || strings.Contains(low, "esc to interrupt") || strings.Contains(low, "shift+tab") {
			continue
		}
		return "", agent.SideQuestionNone
	}

	footerFramed := agent.HasSideOverlayFrame(lines[footerIdx])
	headerIdx := -1
	for i := footerIdx - 1; i >= scanStart; i-- {
		if claudePromptRow.MatchString(lines[i]) {
			continue
		}
		framed := agent.HasSideOverlayFrame(lines[i])
		if footerFramed && !framed {
			continue
		}
		clean := agent.StripSideOverlayBorders(lines[i])
		if framed {
			if claudeBtwFramedHeader.MatchString(clean) {
				headerIdx = i
				break
			}
		} else if claudeBtwSlashHeader.MatchString(clean) {
			headerIdx = i
			break
		}
	}
	if headerIdx < 0 {
		return "", agent.SideQuestionNone
	}
	if !footerFramed {
		// Unframed `/btw` overlays either have an adjacent horizontal rule
		// framing them or sit directly at the bottom of the screen.
		hasRule := (headerIdx > 0 && agent.IsHorizontalBorder(lines[headerIdx-1])) ||
			(footerIdx+1 < len(lines) && agent.IsHorizontalBorder(lines[footerIdx+1]))
		if !hasRule && (len(lines)-headerIdx > 12 || len(lines)-1-footerIdx > 2) {
			return "", agent.SideQuestionNone
		}
	}

	var body []string
	for _, raw := range lines[headerIdx+1 : footerIdx] {
		low := strings.ToLower(strings.TrimSpace(raw))
		if strings.HasPrefix(low, "? for shortcuts") || strings.Contains(low, "esc to interrupt") {
			continue
		}
		body = append(body, raw)
	}

	answer, loadingOnly := agent.CleanSideAnswer(body)
	if answer != "" && !loadingOnly {
		return answer, agent.SideQuestionDone
	}
	return answer, agent.SideQuestionPending
}

// SideQuestionDismiss returns Escape only while Claude Code's `/btw` overlay
// is currently visible on screen.
func (a *Agent) SideQuestionDismiss(screen string) []byte {
	if _, st := a.SideQuestionParse(screen); st != agent.SideQuestionNone {
		return []byte("\x1b")
	}
	return nil
}

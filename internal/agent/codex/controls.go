package codex

import (
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

// shiftTab cycles Codex TUI's collaboration mode (default <-> plan) at its prompt.
const shiftTab = "\x1b[Z"

var codexPlanModeRe = regexp.MustCompile(
	`(?im)(?:` +
		`(?:^|[│┃─\s\[])(?:⏸\s*)?plan\s+mode(?:\s+on)?\b` +
		`|\[plan\]` +
		`|(?:^|\s|·)mode:\s*plan\b` +
		`|^\s*(?:\?\s+for\s+shortcuts\s+)?plan\s*·` +
		`|·\s*plan(?:\s*·|\s*$)` +
		`)`,
)

// Modes lists the modes pure-TUI Codex sessions cycle through at the prompt
// when no app-server bridge overrides dynamic controls.
func (*Agent) Modes() []string { return []string{"default", "plan"} }

// ModeKey returns the default Shift+Tab sequence that cycles Codex TUI modes.
func (*Agent) ModeKey() []byte { return []byte(shiftTab) }

// ModeStepsFor resolves Codex TUI's next_permission_mode / cycle_mode shortcut
// from user and project config.toml as per-step chord slices, returning nil
// when explicitly unbound.
func (*Agent) ModeStepsFor(kc agent.KeymapContext) [][]byte {
	km := loadCodexKeymap(kc)
	steps, _, err := km.encodeActionSteps(kc, codexActCycleMode, true)
	if err != nil {
		return nil
	}
	return steps
}

// ModeKeyFor resolves Codex TUI's mode-cycling shortcut from user and project
// config.toml, returning nil when explicitly unbound.
func (a *Agent) ModeKeyFor(kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.ModeStepsFor(kc))
}

// ModeFallbackCommand falls back to Codex TUI's /plan slash command when
// Shift+Tab is unbound and the requested target mode is "plan".
func (*Agent) ModeFallbackCommand(targetMode string, _ agent.KeymapContext) string {
	if targetMode == "plan" {
		return "/plan"
	}
	return ""
}

// ScreenMode reads Codex TUI's active collaboration mode strictly from the
// status footer lines below the composer when Codex is at its main prompt,
// returning only "plan" or "default" (matching Modes() and what Shift+Tab
// cycles, regardless of sandbox badges such as [read-only] or full access),
// or "" while an overlay, sub-agent view, or blocking dialog is shown.
func (a *Agent) ScreenMode(screen string) string {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return ""
	}
	if a.HasOverlayView(trimmed) || a.Asking(trimmed) {
		return ""
	}
	if r := screenRules.Detect(detect.Input{Screen: trimmed}); r.State == detect.Blocked || r.Hold {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	promptIdx, ok := codexActivePromptRow(lines)
	if !ok {
		return ""
	}
	footer, blocked := codexFooterBelowComposer(lines, promptIdx)
	if blocked {
		return ""
	}
	if codexPlanModeRe.MatchString(footer) {
		return "plan"
	}
	return "default"
}

// codexFooterBelowComposer extracts only the status footer lines strictly below
// the composer box/draft (never scanning preceding assistant lines or single- /
// multi-line / multi-paragraph prompt draft lines).
func codexFooterBelowComposer(lines []string, promptIdx int) (footer string, blocked bool) {
	if promptIdx < 0 || promptIdx+1 >= len(lines) {
		return "", false
	}
	below := lines[promptIdx+1:]
	if agent.HasSlashMenuBelow(below) {
		return "", true
	}
	for _, line := range below {
		if codexHasDialogCue(line) {
			return "", true
		}
	}
	// If Codex drew a closing horizontal border below the composer, the footer
	// starts strictly after that border.
	for i := promptIdx + 1; i < len(lines); i++ {
		if agent.IsHorizontalBorder(lines[i]) {
			if i+1 >= len(lines) {
				return "", false
			}
			return strings.Join(lines[i+1:], "\n"), false
		}
	}
	// In borderless layouts, if a blank separator line separates the composer
	// (including multi-line or multi-paragraph drafts) from the status footer,
	// take only the trailing block after the last blank line when it carries
	// status footer chrome.
	lastBlank := -1
	for i := len(lines) - 1; i > promptIdx; i-- {
		if strings.TrimSpace(strings.Trim(lines[i], "\u00a0")) == "" {
			lastBlank = i
			break
		}
	}
	if lastBlank >= 0 {
		if lastBlank+1 >= len(lines) {
			return "", false
		}
		tail := lines[lastBlank+1:]
		for _, l := range tail {
			if isCodexStatusChromeLine(strings.TrimSpace(strings.Trim(l, "\u00a0"))) {
				return strings.Join(tail, "\n"), false
			}
		}
		return "", false
	}
	// Compact borderless layout with no blank separator: collect only trailing
	// status chrome lines from the bottom up.
	start := len(lines)
	for start > promptIdx+1 {
		s := strings.TrimSpace(strings.Trim(lines[start-1], "\u00a0"))
		if isCodexStatusChromeLine(s) {
			start--
			continue
		}
		break
	}
	if start >= len(lines) {
		return "", false
	}
	return strings.Join(lines[start:], "\n"), false
}

func isCodexStatusChromeLine(trimmed string) bool {
	if isCodexFooterLine(trimmed) {
		return true
	}
	low := strings.ToLower(trimmed)
	return strings.Contains(trimmed, "·") ||
		strings.Contains(trimmed, "⏸") ||
		strings.Contains(low, "[plan]") ||
		strings.HasPrefix(low, "mode:")
}

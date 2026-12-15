package codex

import (
	"regexp"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

// shiftTab cycles Codex TUI's collaboration mode (default <-> plan) at its prompt.
const shiftTab = "\x1b[Z"

var (
	codexPlanModeRe = regexp.MustCompile(
		`(?im)(?:` +
			`(?:^|[│┃─\s\[])(?:⏸\s*)?plan\s+mode(?:\s+on)?\b` +
			`|\[plan\]` +
			`|(?:^|\s|·)mode:\s*plan\b` +
			`|^\s*(?:\?\s+for\s+shortcuts\s+)?plan\s*·` +
			`|·\s*plan\s*·` +
			`)`,
	)
	codexBypassModeRe   = regexp.MustCompile(`(?im)(?:\bfull[\s-]+access\b|\bdanger-full-access\b|\bbypass\s+permissions\b)`)
	codexReadOnlyModeRe = regexp.MustCompile(`(?im)(?:^|\s|·|\[)read[\s-]+only(?:\s+mode)?(?:\b|\])`)
	codexAutoEditModeRe = regexp.MustCompile(`(?im)(?:^|\s|·|\[)(?:auto[\s-]+edit|accept[\s-]+edits)(?:\s+mode)?(?:\b|\])`)
)

// Modes lists the modes pure-TUI Codex sessions cycle through at the prompt
// when no app-server bridge overrides dynamic controls.
func (*Agent) Modes() []string { return []string{"default", "plan"} }

// ModeKey returns the default Shift+Tab sequence that cycles Codex TUI modes.
func (*Agent) ModeKey() []byte { return []byte(shiftTab) }

// ModeKeyFor resolves Codex TUI's cycle_mode shortcut from user and project
// config.toml, returning nil when explicitly unbound.
func (*Agent) ModeKeyFor(kc agent.KeymapContext) []byte {
	km := loadCodexKeymap(kc.Env, kc.Project)
	b, _, err := km.encodeAction(kc, codexActCycleMode)
	if err != nil {
		return nil
	}
	return b
}

// ModeFallbackCommand falls back to Codex TUI's /plan slash command when
// Shift+Tab is unbound and the requested target mode is "plan".
func (*Agent) ModeFallbackCommand(targetMode string, _ agent.KeymapContext) string {
	if targetMode == "plan" {
		return "/plan"
	}
	return ""
}

// ScreenMode reads Codex TUI's active collaboration/permission mode from the
// composer border and footer area when Codex is at its main prompt, returning
// "" while an overlay, sub-agent view, or blocking dialog is shown.
func (a *Agent) ScreenMode(screen string) string {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return ""
	}
	if a.hasOverlayOrSubagentView(trimmed) || a.Asking(trimmed) {
		return ""
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return ""
	}
	if r := screenRules.Detect(detect.Input{Screen: trimmed}); r.State == detect.Blocked || r.Hold {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	promptIdx, ok := currentPrompt(lines)
	if !ok {
		return ""
	}
	start := max(0, promptIdx-1)
	region := strings.Join(lines[start:], "\n")
	if codexHasDialogCue(region) {
		return ""
	}
	switch {
	case codexPlanModeRe.MatchString(region):
		return "plan"
	case codexBypassModeRe.MatchString(region):
		return "bypassPermissions"
	case codexReadOnlyModeRe.MatchString(region):
		return "readOnly"
	case codexAutoEditModeRe.MatchString(region):
		return "acceptEdits"
	default:
		return "default"
	}
}

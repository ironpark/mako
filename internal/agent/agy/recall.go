package agy

import (
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

// agy shows full-screen and modal picker views over its prompt (such as
// /skills, /resume Conversations, tabbed settings views, and /btw side-question
// overlays) that must be dismissed with Escape before pasting text into the
// main prompt.
var recallRules = detect.MustCompile([]detect.Rule{overlayView, btwOverlay})

// Recall returns the key sequence that steps agy back from an overlay view
// to its prompt, or nil when already at the prompt or in a dialog awaiting
// a user decision.
func (a *Agent) Recall(screen string) []byte {
	return agent.RecallFor(a, screen, agent.KeymapContext{})
}

// RecallStepsFor resolves per-step encoded chord slices that dismiss an agy
// overlay view.
func (a *Agent) RecallStepsFor(screen string, kc agent.KeymapContext) [][]byte {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return nil
	}
	if a.HasOverlayView(trimmed) {
		km := loadAgyKeymap(kc)
		if steps, _, err := km.encodeActionSteps(kc, agyActCancel); err == nil {
			return steps
		}
	}
	return nil
}

// HasOverlayView reports whether a modal overlay or /btw view covers agy's
// main prompt, independent of user keymap unbinds.
func (a *Agent) HasOverlayView(screen string) bool {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return false
	}
	if a.hasOverlayView(trimmed) {
		return true
	}
	_, st := a.SideQuestionParse(trimmed)
	return st != agent.SideQuestionNone
}

func (*Agent) hasOverlayView(trimmed string) bool {
	return trimmed != "" && recallRules.Detect(detect.Input{Screen: trimmed}).ID != ""
}

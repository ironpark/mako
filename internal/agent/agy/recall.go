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
	return a.RecallFor(screen, agent.KeymapContext{})
}

// RecallFor resolves the key sequence that dismisses an agy overlay view using
// kc's user keybindings and live terminal keyboard mode.
func (*Agent) RecallFor(screen string, kc agent.KeymapContext) []byte {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return nil
	}
	if recallRules.Detect(detect.Input{Screen: trimmed}).ID != "" {
		km := loadAgyKeymap(kc.Env)
		if b, _, err := km.encodeAction(kc, agyActCancel); err == nil {
			return b
		}
	}
	return nil
}

func (*Agent) hasOverlayView(trimmed string) bool {
	return trimmed != "" && recallRules.Detect(detect.Input{Screen: trimmed}).ID != ""
}

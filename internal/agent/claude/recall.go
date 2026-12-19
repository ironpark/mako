package claude

import (
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

// Claude Code shows, over its own prompt, views where text typed does not
// reach it: its detailed transcript (ctrl+o), which takes no text, its /btw
// overlay and /model picker (Escape), and a background agent's prompt, whose
// prompt messages that agent. Escape, which would leave the latter, stops the
// agent shown, so its list of agents under the prompt is walked instead, to
// main.

// Keys, as Claude Code reads them.
const (
	keyUp     = "\x1b[A"
	keyDown   = "\x1b[B"
	keyEnter  = "\r"
	keyEscape = "\x1b"
	ctrlO     = "\x0f"
)

// agentRow is a row of the agents' list: "⏺" at the agent shown, "◯" at
// the others, "❯" before the one picked while the list has the keys.
var agentRow = regexp.MustCompile(`^\s*(❯)?\s*([⏺◯])\s+(\S.*?)\s*$`)

// recallRules are the views over the prompt the screen rules know.
var recallRules = detect.MustCompile([]detect.Rule{transcriptViewer, btwOverlay, modelPicker})

// Recall is what takes Claude Code a step back to its own prompt from the
// screen shown: out of its transcript, /btw overlay, or model picker, or toward
// main in the agents' list, which is under the prompt box's lower rule.
func (a *Agent) Recall(screen string) []byte {
	return a.RecallFor(screen, agent.KeymapContext{})
}

// RecallFor resolves the key sequence that steps Claude Code back toward its
// main prompt using kc's user keybindings and live terminal keyboard mode.
func (a *Agent) RecallFor(screen string, kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.RecallStepsFor(screen, kc))
}

// RecallStepsFor resolves per-step encoded chord slices that step Claude Code
// back toward its main prompt.
func (a *Agent) RecallStepsFor(screen string, kc agent.KeymapContext) [][]byte {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	in := detect.Input{Screen: trimmed}
	switch recallRules.Detect(in).ID {
	case "transcript_viewer":
		km := loadClaudeKeymap(kc)
		for _, act := range []string{"app:toggleTranscript", "transcript:exit"} {
			cands := km.candidates([]string{"transcript", "global"}, act)
			if steps, _, err := encodeStepsFirstDistinct(kc, cands, true); err == nil {
				return steps
			}
		}
		return nil
	case "btw_overlay", "model_picker":
		km := loadClaudeKeymap(kc)
		cands := km.candidates(
			[]string{"confirmation", "select", "help", "chat", "global"},
			"confirm:no", "confirmation:cancel", "select:cancel", "help:dismiss", "chat:cancel",
		)
		if steps, _, err := encodeStepsFirstDistinct(kc, cands, true); err == nil {
			return steps
		}
		return nil
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		km := loadClaudeKeymap(kc)
		cands := km.candidates(
			[]string{"confirmation", "select", "help", "chat", "global"},
			"confirm:no", "confirmation:cancel", "select:cancel", "help:dismiss", "chat:cancel",
		)
		if steps, _, err := encodeStepsFirstDistinct(kc, cands, true); err == nil {
			return steps
		}
		return nil
	}
	step := recallSubagentStep(in)
	if step == "" {
		return nil
	}
	if steps, err := kc.EncodeSteps([]string{step}); err == nil {
		return steps
	}
	return nil
}

// HasOverlayView reports whether an overlay, transcript viewer, picker, or
// sub-agent view currently covers Claude Code's main prompt, independent of
// user keymap unbinds.
func (a *Agent) HasOverlayView(screen string) bool {
	return a.hasOverlayOrSubagentView(strings.TrimRight(screen, " \t\r\n"))
}

func (a *Agent) hasOverlayOrSubagentView(trimmed string) bool {
	in := detect.Input{Screen: trimmed}
	if recallRules.Detect(in).ID != "" {
		return true
	}
	if _, st := a.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return true
	}
	return recallSubagentStep(in) != ""
}

func recallSubagentStep(in detect.Input) string {
	below := detect.AfterRule(in)
	if below == in.Screen {
		return "" // no rule, no prompt box
	}
	keys, mainAt, mainShown, pickedAt := false, -1, false, -1
	for i, l := range strings.Split(below, "\n") {
		if strings.Contains(l, "to select") {
			keys = true // its footer, while the list has the keys
		}
		m := agentRow.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		if m[1] != "" {
			pickedAt = i
		}
		if m[3] == "main" {
			mainAt, mainShown = i, m[2] == "⏺"
		}
	}
	switch {
	case mainAt < 0 || mainShown:
		return "" // no agents' list, or main shown: text typed reaches it
	case !keys:
		return "Down" // from the prompt into the list
	case pickedAt == mainAt:
		return "Enter" // view main
	default:
		return "Up"
	}
}

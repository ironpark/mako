package codex

import (
	"strings"

	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Codex shows, over its own prompt, views where text typed does not reach
// it: its agents' command center (←), whose keys stop and delete tasks;
// a sub-agent's thread (⌥→), whose input is disabled; its shortcuts; and,
// in older versions, its transcript (ctrl+t). Escape, which would leave a
// sub-agent's thread, interrupts it there, so ⌥← goes back instead, as it
// does only from an empty prompt.

// Keys, as Codex reads them.
const (
	keyEscape  = "\x1b"
	keyAltLeft = "\x1b[1;3D"
	keyQuit    = "q"
)

// recallRules are the views over the prompt.
var recallRules = detect.MustCompile([]detect.Rule{
	transcriptViewer,
	{
		ID: "command_center", Priority: 900, Region: detect.Whole,
		Regex: []string{`\A\s*Agent command center\b`, `esc back[^\n]*\z`},
	},
	{
		ID: "shortcuts", Priority: 900, Region: detect.Bottom(1),
		Regex: []string{`^\s*\?\s*/\s*esc close\s*\z`},
	},
	{
		// The empty prompt of a sub-agent's thread.
		ID: "sub_agent", Priority: 900, Region: detect.Bottom(6),
		Lines: []string{`^\s*›\s*Viewing sub-agent\b.*direct input is disabled`},
	},
})

// askingRules tell request_user_input's dialog.
var askingRules = detect.MustCompile([]detect.Rule{{ID: "asking", Region: detect.Bottom(3), Any: questionDialog}})

// Recall is what takes Codex a step back to its own prompt from the
// screen shown.
func (a *Agent) Recall(screen string) []byte {
	return a.RecallFor(screen, agent.KeymapContext{})
}

// RecallFor resolves the key sequence that steps Codex back toward its main
// prompt using kc's user/project keybindings and live terminal keyboard mode.
func (a *Agent) RecallFor(screen string, kc agent.KeymapContext) []byte {
	return agent.JoinChordSteps(a.RecallStepsFor(screen, kc))
}

// RecallStepsFor resolves per-step encoded chord slices that step Codex back
// toward its main prompt.
func (a *Agent) RecallStepsFor(screen string, kc agent.KeymapContext) [][]byte {
	id := recallRules.Detect(detect.Input{Screen: screen}).ID
	if id == "" {
		if _, st := a.SideQuestionParse(screen); st != agent.SideQuestionNone {
			km := loadCodexKeymap(kc)
			if steps, _, err := km.encodeActionSteps(kc, codexActInterrupt, true); err == nil {
				return steps
			}
		}
		return nil
	}
	km := loadCodexKeymap(kc)
	switch id {
	case "transcript_viewer":
		for _, act := range []string{codexActTranscriptExit, codexActToggleTranscript} {
			if steps, _, err := km.encodeActionSteps(kc, act, true); err == nil {
				return steps
			}
		}
	case "command_center", "shortcuts":
		if steps, _, err := km.encodeActionSteps(kc, codexActInterrupt, true); err == nil {
			return steps
		}
	case "sub_agent":
		if steps, _, err := km.encodeActionSteps(kc, codexActSubagentPrev, true); err == nil {
			return steps
		}
	}
	return nil
}

// HasOverlayView reports whether an overlay, transcript pager, command center,
// shortcuts view, or sub-agent view covers Codex's main prompt, independent of
// user keymap unbinds.
func (a *Agent) HasOverlayView(screen string) bool {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return false
	}
	if a.hasOverlayOrSubagentView(trimmed) {
		return true
	}
	_, st := a.SideQuestionParse(trimmed)
	return st != agent.SideQuestionNone
}

func (*Agent) hasOverlayOrSubagentView(screen string) bool {
	return recallRules.Detect(detect.Input{Screen: screen}).ID != ""
}

// Asking reports whether the screen shows request_user_input's dialog.
func (*Agent) Asking(screen string) bool {
	return askingRules.Detect(detect.Input{Screen: screen}).ID != ""
}

// AnswerKeys answer request_user_input's dialog, a question at a time
// from its first, each with its first option marked: the option picked
// marked with ↓, Codex's own "None of the above" last of them for words
// of the user's own alone, which go in its notes (tab), and Enter, which
// goes on to the next question or, at the last, submits them all. A
// question takes one option; the first picked stands.
func (*Agent) AnswerKeys(questions []*protocol.Question, answers []*protocol.QuestionAnswer) []agent.Keystroke {
	var steps []agent.Keystroke
	for i, q := range questions {
		if i >= len(answers) {
			break
		}
		a := answers[i]
		pick := len(q.GetOptions()) // none of the above
		if p := a.GetPicked(); len(p) > 0 && int(p[0]) < len(q.GetOptions()) && p[0] >= 0 {
			pick = int(p[0])
		}
		var keys []input.Key
		for range pick {
			keys = append(keys, input.KeyArrowDown)
		}
		text := strings.TrimSpace(a.GetText())
		if text == "" {
			steps = append(steps, agent.Keystroke{Keys: append(keys, input.KeyEnter)})
			continue
		}
		steps = append(steps,
			agent.Keystroke{Keys: append(keys, input.KeyTab)},
			agent.Keystroke{Text: text, Keys: []input.Key{input.KeyEnter}},
		)
	}
	return steps
}

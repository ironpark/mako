package gui

import (
	"encoding/json"
	"slices"

	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent that keeps a list of what it means to do, as Claude's TodoWrite
// and Codex's update_plan, rewrites it as it goes, each time a tool call
// that scrolls away with the rest. The latest stays in the dock while the
// work goes on (see planPill): how far it is, the step in hand, and the
// whole list folded under them.

// planSteps are the steps of the latest list among messages, nil for none.
func planSteps(messages []*protocol.ChatMessage) []any {
	for _, msg := range slices.Backward(messages) {
		if k := msg.GetKind(); (k != protocol.ToolTodo && k != protocol.ToolPlan) || msg.GetOutput() {
			continue
		}
		var in map[string]any
		if json.Unmarshal([]byte(msg.GetText()), &in) != nil {
			return nil
		}
		return textutil.List(in, "items")
	}
	return nil
}

// planStanding is how far steps are: those done, and the step in hand, or
// the next where none is.
func planStanding(steps []any) (done int, current string) {
	next := ""
	for _, it := range steps {
		step, _ := it.(map[string]any)
		switch text := textutil.Str(step, "text"); textutil.Str(step, "status") {
		case "completed", "done", "skipped":
			done++
		case "in_progress":
			if current == "" {
				current = text
			}
		default:
			if next == "" {
				next = text
			}
		}
	}
	if current == "" {
		current = next
	}
	return done, current
}

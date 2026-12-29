package pi

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

const appendSystemPromptFlag = "--append-system-prompt"

// InstructionDelivery reports that pi, omo, and omp accept appended system
// instructions natively via --append-system-prompt.
func (*Agent) InstructionDelivery() agent.InstructionDelivery {
	return agent.DeliverySystemAppend
}

type promptSpan struct {
	start, end int
	raw        string
}

func (a *Agent) takesNextValue(name string) bool {
	return (a.PinFlag != "" && name == a.PinFlag) ||
		(a.PromptFlag != "" && name == a.PromptFlag) ||
		slices.Contains(a.Values, name) ||
		slices.Contains(a.ResumeFlags, name) ||
		slices.Contains(a.PickerValues, name) ||
		slices.Contains(a.Inputs, name)
}

// WithInstructions appends composed instructions via --append-system-prompt
// for pi, omo, and omp. If l.Command already passes --append-system-prompt
// (before "--"), the last user value is merged ahead of text and duplicate
// flags are collapsed into one. Returns false without mutating l.Command when
// text is empty or an existing --append-system-prompt flag lacks its operand.
func (a *Agent) WithInstructions(l *agent.Launch, text, _ string) bool {
	if l == nil || len(l.Command) == 0 || strings.TrimSpace(text) == "" {
		return false
	}

	args := l.Command[1:]
	var spans []promptSpan
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == appendSystemPromptFlag:
			if i+1 >= len(args) {
				return false
			}
			spans = append(spans, promptSpan{start: i, end: i + 2, raw: args[i+1]})
			i++
		case strings.HasPrefix(arg, appendSystemPromptFlag+"="):
			spans = append(spans, promptSpan{
				start: i,
				end:   i + 1,
				raw:   strings.TrimPrefix(arg, appendSystemPromptFlag+"="),
			})
		case strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") && a.takesNextValue(arg):
			if i+1 < len(args) {
				i++
			}
		}
	}

	merged := text
	if len(spans) > 0 {
		existing := spans[len(spans)-1].raw
		if strings.TrimSpace(existing) != "" {
			merged = strings.TrimRight(existing, "\r\n") + "\n\n" + text
		}
	}

	if len(spans) == 0 {
		out := make([]string, 0, len(l.Command)+2)
		out = append(out, l.Command[0], appendSystemPromptFlag, merged)
		out = append(out, args...)
		l.Command = out
		return true
	}

	out := make([]string, 0, len(l.Command)+2)
	out = append(out, l.Command[0])
	pos := 0
	for idx, sp := range spans {
		out = append(out, args[pos:sp.start]...)
		if idx == 0 {
			out = append(out, appendSystemPromptFlag, merged)
		}
		pos = sp.end
	}
	out = append(out, args[pos:]...)
	l.Command = out
	return true
}

package gui

import (
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// questionPrompt identifies the current input request. Only the final run
// of tools can still be asking: older unanswered calls may have been
// abandoned. Approvals have their own card.
func questionPrompt(s *protocol.SessionInfo, messages []*protocol.ChatMessage) string {
	if s.GetState() != protocol.StateRunning || s.GetApproval() != nil {
		return ""
	}
	if s.GetStatus() == protocol.AgentWaiting {
		return "waiting"
	}
	if s.GetStatus() == protocol.AgentDone || s.GetStatus() == protocol.AgentIdle {
		return ""
	}
	if call := pendingQuestionCall(messages); call != nil {
		return "question:" + chatMessageKey(call)
	}
	return ""
}

// pendingQuestionCall is the question call the agent waits on, the last of
// the trailing calls; nil when it asks none.
func pendingQuestionCall(messages []*protocol.ChatMessage) *protocol.ChatMessage {
	for _, msg := range slices.Backward(messages) {

		if msg.GetRole() != "tool" {
			break
		}
		if msg.GetKind() == protocol.ToolQuestion && msg.GetPending() && !msg.GetOutput() {
			return msg
		}
	}
	return nil
}

// chatInput lets the agent's own prompt receive answers inside Chat.
// Using the live terminal preserves each agent's navigation, multiple
// selection, free text and multi-question submission semantics. Docked,
// its composer is drawn for the dock it sits in.
func chatInput(m *model, id string, state *chatState, docked bool) ggui.Widget {
	prompt := ggui.Derived(func(read ggui.Read) string {
		if !slices.Contains(m.sessions.attached(), id) {
			return ""
		}
		s, _ := sessionIn(m.sessions.list(), id)
		messages := read.Get(state.result).Chat.GetMessages()
		request := questionPrompt(s, messages)
		// Questions its terminal's dialog takes typed answers to are
		// answered in a form, once the log has the call.
		if request != "" && s.GetCaps()&protocol.CapAnswerKeys != 0 {
			if call := pendingQuestionCall(messages); call != nil {
				return keyedPrefix + chatMessageKey(call)
			}
		}
		return request
	})
	return ggui.Remount(prompt, func(_ ggui.Build, request string) ggui.Widget {
		if strings.HasPrefix(request, keyedPrefix) {
			if call := pendingQuestionCall(signal.Peek(state.result).Chat.GetMessages()); call != nil {
				if qs := call.GetQuestions(); len(qs) > 0 {
					return keyedQuestions(m, id, qs)
				}
			}
			request = "waiting" // its questions do not read: the terminal answers them
		}
		// A dialog its card answers needs no terminal opened under it.
		dialog, _ := m.session(id)
		open := ggui.State(request != "" && dialog.GetDialog() == nil)
		disabled := ggui.Derived(func(read ggui.Read) bool { return !slices.Contains(m.sessions.attached(), id) })
		// The composer's bar opens the terminal; the terminal's own heading
		// goes back.
		state.inTerminal = func() { signal.Set(open, true) }
		return ggui.View(open, func(show bool) ggui.Widget {
			if !show || m.sessions.connOf(id) == nil {
				if docked {
					return ggui.View(ggui.Map(m.Prefs, func(p prefs) bool { return p.CompactChat }), func(compact bool) ggui.Widget {
						return composerBody(m, id, state, true, compact)
					})
				}
				return composer(m, id, state)
			}
			header := &lane{child: widget.Row(widget.Spacer(),
				ui.Button(T("Back to message"), func(turn ggui.UI) { turn.Set(open, false) }).Ghost().BindDisabled(disabled),
			).Gap(8)}
			return answerTerminal(m, id, surface.Widget(header))
		})
	})
}

// keyedPrefix keys chatInput's questions answered in a form.
const keyedPrefix = "form:"

// answerTerminal is session id's terminal in Chat, to answer the agent in,
// under header.
func answerTerminal(m *model, id string, header ggui.Widget) ggui.Widget {
	term := newTerminalView(m.sessions.connOf(id), m.termStyle, false).
		OnDrop(func(paths []string, typed func([]string)) { m.handOver(id, paths, typed) }).
		OnRiskyPaste(m.confirmPaste).
		OnLink(func(target, cwd string) { m.followLink(id, target, cwd) })
	// A second view of the session's terminal, smaller than its pane's:
	// gone, it lets the pane's have the size back.
	signal.OnCleanup(term.Release)
	return widget.Column(header, surface.Widget(&lane{child: widget.Box(widget.Column(
		muted(widget.Text(T("Click below to select options or type your answer.")).Size(12)),
		widget.Box(surface.Widget(term)).Height(320),
	).Gap(6).Stretch()).Border(1, skin.DotWaiting).Radius(10).Pad(8)})).Stretch()
}

// keyedQuestions are the questions session id's agent asks in its
// terminal's dialog, answered in a form whose answers are typed there; or,
// as the user would rather, the terminal itself.
func keyedQuestions(m *model, id string, questions []*protocol.Question) ggui.Widget {
	inTerminal := ggui.State(false)
	sent := ggui.State(false)
	form := questionForm(questions, func(answers []*protocol.QuestionAnswer) {
		signal.Set(sent, true)
		m.answerQuestion(id, questions, answers, func() { signal.Set(sent, false) })
	})
	return ggui.View(inTerminal, func(terminal bool) ggui.Widget {
		if terminal && m.sessions.connOf(id) != nil {
			return answerTerminal(m, id, surface.Widget(&lane{child: widget.Row(widget.Spacer(),
				ui.Button(T("Answer here"), func(turn ggui.UI) { turn.Set(inTerminal, false) }).Ghost(),
			).Gap(8)}))
		}
		body := ggui.View(sent, func(done bool) ggui.Widget {
			if done {
				return muted(widget.Text(T("Answering…")).Size(12.5))
			}
			return form
		})
		return questionCard(body, inTerminalButton(func() { signal.Set(inTerminal, true) }))
	})
}

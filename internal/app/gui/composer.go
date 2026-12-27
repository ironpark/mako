package gui

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The message composer's state: drafts, attachments, sending and recall.

// composerDraft is a session's message draft, kept with its chat state so
// closing the tab drops it.
func (m *model) composerDraft(id string) string { return signal.Peek(m.chatState(id).draft) }

func (m *model) setComposerDraft(id, text string) { signal.Set(m.chatState(id).draft, text) }

// chatTarget is the session a message would go to: the focused one while it
// shows Chat, else a pane that does.
func (m *model) chatTarget() string {
	return m.chatTargetIn(nil)
}

func (m *model) chatTargetIn(sw *spaceWindowState) string {
	if sw != nil {
		if id := m.peekSpaceWindowActiveTab(sw); m.chatOn(id) {
			return id
		}
		for _, g := range m.peekLayoutForKey(sw.peekLayoutKey()).groups() {
			if id := g.Active; m.chatOn(id) {
				return id
			}
		}
		return ""
	}
	if id := m.layout.activeTab(); m.chatOn(id) {
		return id
	}
	for _, g := range m.layout.tree().groups() {
		if id := g.Active; m.chatOn(id) {
			return id
		}
	}
	return ""
}

// attachTo adds the files at paths, on session id's node, to what its draft
// goes with, each once.
func (m *model) attachTo(id string, paths []string) {
	signal.Update(m.chatState(id).attached, func(v []string) []string { return withFiles(v, paths) })
}

// attachLocal adds the files at paths on this machine to what session id's
// draft goes with, sending them over first to a session on another node. A
// chat closed meanwhile is left closed.
func (m *model) attachLocal(id string, paths []string) {
	m.handOver(id, paths, m.attacher(id))
}

// attacher is attachTo for session id's chat as it is now, for work that
// ends later: it does nothing once that chat is closed.
func (m *model) attacher(id string) func(paths []string) {
	state := m.chatState(id)
	return func(paths []string) {
		if m.sessions.isCurrentChat(id, state) {
			m.attachTo(id, paths)
		}
	}
}

// withFiles is attached, a copy, with those of paths it lacks at its end.
func withFiles(attached, paths []string) []string {
	out := slices.Clone(attached)
	for _, p := range paths {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// attachments are the files session id's draft goes with.
func (m *model) attachments(id string, state *chatState) attachments {
	return attachments{
		paths:  state.attached,
		node:   func() string { s, _ := m.session(id); return s.GetNodeId() },
		marks:  &state.marks,
		update: func(fn func([]string) []string) { signal.Update(state.attached, fn) },
		locked: func() bool { return false }, // what is being sent is taken off it
	}
}

// sendable reports whether the composer has a message to send: text, or
// files. Reactive.
func (s *chatState) sendable() bool {
	return strings.TrimSpace(signal.Get(s.draft)) != "" || len(signal.Get(s.attached)) > 0
}

// sendablePeek is the non-subscribing counterpart of sendable.
func (s *chatState) sendablePeek() bool {
	return strings.TrimSpace(signal.Peek(s.draft)) != "" || len(signal.Peek(s.attached)) > 0
}

// composed is the message a draft and the files it goes with make: the
// text, then each file's path, from the project when it is in it, as the
// agent's own terminal types a file dropped on it.
func composed(text string, attached []string, project string) string {
	if len(attached) == 0 {
		return text
	}
	paths := make([]string, len(attached))
	for i, p := range attached {
		paths[i] = cmp.Or(subfolder(p, project), p)
	}
	text = strings.TrimRight(text, " \t")
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += " "
	}
	return text + strings.TrimSuffix(shellPaths(paths), " ")
}

// sendComposer types a session's draft into its terminal, with the files
// it goes with, followed by Enter, and clears both.
// A `/btw ...` (or Codex `/side ...`) draft is intercepted as a side question
// so it never interrupts the turn, queues a follow-up, or enters chat history.
func (m *model) sendComposer(id string) {
	m.sendComposerWithMode(id, protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED)
}

func (m *model) sendComposerWithMode(id string, mode protocol.SubmitMode) {
	state := m.chatState(id)
	draft := m.composerDraft(id)
	if m.takeOMPRPCCommand(id, state, draft) || signal.Peek(state.ompSteering) || state.sendingMarks {
		return
	}
	s, ok := m.session(id)
	if isOMPStructuredSession(s) && isModelCommand(draft) {
		if isRunningOMPStructuredSession(s) {
			state.openModelPicker()
		} else {
			state.host.setSendNote(T("No active session"))
		}
		return
	}
	if isOMPStructuredSession(s) && isSkillPickerCommand(draft) {
		if isRunningOMPStructuredSession(s) {
			state.openSkillPicker("")
		} else {
			state.host.setSendNote(T("No active session"))
		}
		return
	}
	if q, ok := parseSideQuestionCommand(draft); ok {
		if capable, reason := m.sideQuestionCapable(id); capable {
			if m.composerDraft(id) == draft {
				m.setComposerDraft(id, "")
			}
			if q == "" {
				m.openSideQuestion(id)
				return
			}
			m.askSideQuestion(id, q)
			return
		} else if isOMPStructuredSession(s) {
			state.host.setSendNote(reason)
			return
		}
	}
	if target, note, ok := parseSwitchCommand(draft); ok {
		if capable, _ := m.canSwitchAgent(id); capable {
			if m.composerDraft(id) == draft {
				m.setComposerDraft(id, "")
			}
			m.askSwitchAgentWithNote(id, target, note)
			return
		}
	}
	if action, matched := m.matchTUIActionCommand(id, state, draft); matched && len(signal.Peek(state.attached)) == 0 {
		if m.composerDraft(id) == draft {
			m.setComposerDraft(id, "")
		}
		m.runTUIAction(id, action)
		return
	}
	conn := m.sessions.connOf(id)
	if conn == nil && (!ok || !m.link.isLinked()) {
		return
	}
	// A draft that calls a template sends the prompt it makes, and stays
	// as it is while the call is wrong.
	m.expandDraft(id, state, draft, func(prompt string) {
		effectiveMode := mode
		if effectiveMode != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED {
			cur, found := m.session(id)
			trimmed := strings.TrimSpace(prompt)
			if !found || !protocol.AtWork(cur.GetStatus()) || !m.canQueueSteerPeek(id) ||
				strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "!") {
				effectiveMode = protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED
			}
		}
		m.sendPromptWithMode(id, state, draft, prompt, effectiveMode)
	})
}

func (s *chatState) openModelPicker() {
	signal.Set(s.draft, "")
	signal.Set(s.modelPicker.query, "")
	signal.Set(s.modelPicker.open, true)
}

// sendPromptWithMode sends prompt, what draft makes, to session id, with the
// files attached to the draft; and clears the composer, unless it has been
// written in since, as it may while a template's scripts run or the images
// are made ready.
func (m *model) sendPromptWithMode(id string, state *chatState, draft, prompt string, mode protocol.SubmitMode) {
	if !m.canSubmit(id) {
		return
	}
	if s, _ := m.session(id); isCloudTarget(s.GetAgent()) && len(signal.Peek(state.attached)) > 0 {
		state.host.setSendNote(T("Files can't be attached to a cloud session."))
		return
	}
	files := state.takeFiles()
	m.withMarks(id, state, files, func(out outgoing) {
		if !m.canSubmit(id) {
			state.putBack(files)
			return
		}
		s, _ := m.session(id)
		if m.ompMediaSendImages(id, state, draft, prompt, files, out, s) {
			return
		}
		msg := sentMessage{text: out.message(prompt, out.files, s.GetProject()), prompt: prompt, files: files}
		if err := m.submitWithMode(id, m.sessions.connOf(id), draft, msg, mode); err != nil {
			state.putBack(files)
			state.host.setSendNote(Tf("The message was not sent: %s", err.Error()))
			return
		}
		m.notePending(id, msg.text)
		m.finishComposerPrompt(id, state, draft, msg.text)
	})
}

// canSubmit reports whether there is a way to session id for a message.
func (m *model) canSubmit(id string) bool {
	_, ok := m.session(id)
	return m.sessions.connOf(id) != nil || ok && m.link.isLinked()
}

// finishComposerPrompt keeps text, sent from draft, to be recalled, and
// clears the draft unless it is another by now.
func (m *model) finishComposerPrompt(id string, state *chatState, draft, text string) {
	m.draftReviewSent(id, text)
	signal.Update(state.sends, func(n int) int { return n + 1 })
	if strings.TrimSpace(text) != "" && (len(state.sent) == 0 || state.sent[len(state.sent)-1] != text) {
		state.sent = append(state.sent, text)
		if len(state.sent) > composerHistory {
			state.sent = slices.Delete(state.sent, 0, len(state.sent)-composerHistory)
		}
	}
	if m.composerDraft(id) == draft {
		m.composerCleared(state)
		m.setComposerDraft(id, "")
	}
	// What the agent suggested answers the turn just sent no longer.
	signal.Set(state.suggestion, "")
	signal.Set(state.dismissedSuggestion, "")
}

// composerHistory is how many sent messages a session's composer keeps.
const composerHistory = 100

// recallComposer brings back the message sent before the one shown, or
// after it for a step of 1, and past the latest an empty box again. It
// does so only over an empty draft or one recalled and left unedited, so
// the arrows still move through text being written, and reports whether
// it did.
func (m *model) recallComposer(id string, step int) bool {
	state := m.chatState(id)
	draft := m.composerDraft(id)
	browsing := state.recall < len(state.sent) && draft == state.sent[state.recall]
	if !browsing {
		if draft != "" || step > 0 {
			return false
		}
		state.recall = len(state.sent)
	}
	next := state.recall + step
	if next < 0 || next > len(state.sent) {
		return browsing // at the oldest, the arrow stays with the history
	}
	state.recall = next
	if next == len(state.sent) {
		m.setComposerDraft(id, "")
	} else {
		m.setComposerDraft(id, state.sent[next])
	}
	return true
}

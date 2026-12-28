package sessionstore

import (
	"slices"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// PullRequest is a pull request of a session's agent. ForgeState is what its
// forge last said of it, "" before it was read, and nothing of the session's
// own state.
type PullRequest struct {
	URL        string `json:"url"`
	ForgeState string `json:"forge_state,omitempty"`
	// Earlier is set once the agent began another job, or moved to another
	// conversation, without naming it again: that it is merged says nothing
	// of what the agent did since.
	Earlier bool `json:"earlier,omitempty"`
}

// SameWork reports whether m and other tell the same of the agent's work.
func (m Meta) SameWork(other Meta) bool {
	return slices.Equal(m.PullRequests, other.PullRequests) && m.CanClose == other.CanClose && m.StepsLeft == other.StepsLeft
}

// BeginWork drops what was settled of the agent's work as it begins a turn,
// which may never tell of what it does, and reports whether that was anything.
func (m *Meta) BeginWork() bool {
	settled := func(pr PullRequest) bool { return protocol.PullRequestSettled(pr.ForgeState) }
	if !m.CanClose && !slices.ContainsFunc(m.PullRequests, settled) {
		return false
	}
	m.PullRequests, m.CanClose = slices.DeleteFunc(slices.Clone(m.PullRequests), settled), false
	return true
}

// LeaveWork is BeginWork for an agent that moves to another conversation: the
// steps left were of the one before, as are the pull requests still open.
func (m *Meta) LeaveWork() bool {
	changed := m.BeginWork() || m.StepsLeft
	m.StepsLeft = false
	if slices.ContainsFunc(m.PullRequests, func(pr PullRequest) bool { return !pr.Earlier }) {
		m.PullRequests, changed = slices.Clone(m.PullRequests), true
		for i := range m.PullRequests {
			m.PullRequests[i].Earlier = true
		}
	}
	return changed
}

// conversationMoved reports whether a session with the conversation of was
// has another in is. One known only since is the same.
func conversationMoved(was, is Conversation) bool {
	return was.ConversationID != "" && was.ConversationID != is.ConversationID
}

// leaveWork is Meta.LeaveWork for each session that tx moves to another
// conversation: its agent switched, moved or started afresh, which a running
// session does not tell of.
func (tx *Tx) leaveWork() {
	for id := range tx.touchedRecords {
		base, next := tx.baseRecords[id], tx.nextRecords[id]
		if base == nil || next == nil || tx.deletedRecords[id] || !conversationMoved(base.Conv, next.Conv) {
			continue
		}
		if next.Meta.LeaveWork() {
			next.Meta.Rev++
			tx.metaTouched[id] = true
		}
	}
}

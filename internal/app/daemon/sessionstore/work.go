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
	// Named is Meta.Told as a report last named it, so that what was read of
	// it before is not taken for what became of it since.
	Named int `json:"named,omitempty"`
	// Missing is whether GitHub knew no such number the last time, as it may
	// for a moment after the pull request was opened.
	Missing bool `json:"missing,omitempty"`
}

// SameWork reports whether m and other tell the same of the agent's work.
func (m Meta) SameWork(other Meta) bool {
	return slices.Equal(m.PullRequests, other.PullRequests) && m.CanClose == other.CanClose && m.StepsLeft == other.StepsLeft && m.InTurn == other.InTurn && m.Told == other.Told
}

// BeginWork drops what was settled of the agent's work as it begins a turn,
// which may never tell of what it does.
func (m *Meta) BeginWork() {
	m.CanClose = false
	m.PullRequests = slices.DeleteFunc(slices.Clone(m.PullRequests), func(pr PullRequest) bool {
		return protocol.PullRequestSettled(pr.ForgeState)
	})
	m.InTurn = len(m.PullRequests) > 0
}

// EndWork is the end of the turn that BeginWork began.
func (m *Meta) EndWork() { m.InTurn = false }

// LeaveWork is BeginWork for an agent that moves to another conversation: what
// is left was of the one before, as are the pull requests still open.
func (m *Meta) LeaveWork() {
	m.BeginWork()
	m.StepsLeft, m.InTurn = false, false
	for i := range m.PullRequests {
		m.PullRequests[i].Earlier = true
	}
}

// workLeft reports whether what the agent of was told is not of the one of is:
// its conversation moved, or it is another agent, whose conversation may not
// be known yet.
func workLeft(was, is *Record) bool {
	return conversationMoved(was.Conv, is.Conv) || was.Def.Agent != "" && was.Def.Agent != is.Def.Agent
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
		if base == nil || next == nil || tx.deletedRecords[id] || !workLeft(base, next) {
			continue
		}
		was := next.Meta
		if next.Meta.LeaveWork(); !next.Meta.SameWork(was) {
			next.Meta.Rev++
			markFlag(&tx.metaTouched, id)
		}
	}
}

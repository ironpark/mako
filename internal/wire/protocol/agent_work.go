package protocol

// What a forge says of a pull request, as AgentPullRequest.state has it.
const (
	PullRequestOpen   = "open"
	PullRequestMerged = "merged"
	PullRequestClosed = "closed"
)

// PullRequestSettled reports whether a pull request in state waits for
// nothing more.
func PullRequestSettled(state string) bool {
	return state == PullRequestMerged || state == PullRequestClosed
}

// WorkReason is why a session may be deleted, by what its agent told of its
// work.
type WorkReason int

const (
	WorkLeft   WorkReason = iota // it may not: something is left, or may be
	WorkDone                     // nothing is left; see WorkSettled
	WorkUntold                   // the agent never told of any
)

// WorkOf is why s may be deleted.
func WorkOf(s *SessionInfo) WorkReason {
	p := s.GetJobProgress()
	switch {
	case WorkSettled(s):
		return WorkDone
	case s.GetAgentWork() == nil && p.GetDone() >= p.GetTotal():
		return WorkUntold
	}
	return WorkLeft
}

// WorkSettled reports whether nothing is left of the work of s's agent, so
// that the session can be deleted: each of its pull requests is merged or
// closed, or, with none, the agent said so. A job it told of only in part
// still has steps left, also once the session has ended.
func WorkSettled(s *SessionInfo) bool {
	w := s.GetAgentWork()
	if p := s.GetJobProgress(); w.GetUnfinished() || p.GetDone() < p.GetTotal() {
		return false
	}
	for _, pr := range w.GetPullRequests() {
		if !PullRequestSettled(pr.GetState()) {
			return false
		}
	}
	return w.GetCanClose() || len(w.GetPullRequests()) > 0
}

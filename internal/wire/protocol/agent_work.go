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

// WorkSettled reports whether nothing is left of the work of s's agent, so
// that the session can be deleted: each of its pull requests is merged or
// closed, or, with none, the agent said so. A job it told of only in part
// still has steps left.
func WorkSettled(s *SessionInfo) bool {
	if p := s.GetJobProgress(); p.GetDone() < p.GetTotal() {
		return false
	}
	w := s.GetAgentWork()
	for _, pr := range w.GetPullRequests() {
		if !PullRequestSettled(pr.GetState()) {
			return false
		}
	}
	return w.GetCanClose() || len(w.GetPullRequests()) > 0
}

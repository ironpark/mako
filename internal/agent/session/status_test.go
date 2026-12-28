//go:build unix

package session

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// pubOf is what the session last published.
func pubOf(s *Session) published {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pub
}

// statusOf is what the session makes of its evidence now, as its timer
// or the next report would.
func statusOf(s *Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recomputeLocked(time.Now())
	status := s.pub.status
	return status
}

func TestStatusReportsAreOrderedAndRenewWork(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	s.statusAt = time.Now().Add(-2 * staleWork)
	s.ReportStatus(protocol.AgentWorking, 20)
	if statusOf(s) != protocol.AgentWorking {
		t.Fatal("a repeated report did not renew work")
	}
	s.ReportStatus(protocol.AgentDone, 30)
	completedAt := s.statusAt
	for _, seq := range []int64{10, 20, 30} {
		if s.ReportStatus(protocol.AgentWorking, seq) || statusOf(s) != protocol.AgentDone {
			t.Fatal("a late hook revived completed work")
		}
	}
	s.ReportStatus(protocol.AgentDone, 35)
	if !s.statusAt.Equal(completedAt) {
		t.Fatal("duplicate completion produced another attention timestamp")
	}
	s.state = protocol.StateExited
	if s.ReportStatus(protocol.AgentWorking, 40) || statusOf(s) != "" {
		t.Fatal("an exited session accepted a hook")
	}
}

func TestStaleWorkDoesNotReviveOnRedraw(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning, status: protocol.AgentWorking, statusAt: time.Now().Add(-2 * staleWork)}
	if statusOf(s) != protocol.AgentIdle {
		t.Fatal("stale work remained active")
	}
	s.lastOutput.Store(time.Now().UnixNano())
	if statusOf(s) != protocol.AgentIdle {
		t.Fatal("an unrelated redraw revived stale work")
	}
}

func TestProgressRemovalEndsAnInterruptedTurn(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{ID: "interrupt", Command: []string{"/bin/cat"}, Cols: 40, Rows: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := time.Now().UnixNano()
	s.ReportStatus(protocol.AgentWorking, at)
	s.feed([]byte("\x1b]9;4;3\x07"))
	s.feed([]byte("\x1b]9;4;0\x07"))
	if info := s.Info(); info.GetStatus() != protocol.AgentIdle || info.GetBusy() {
		t.Fatalf("interrupted: %+v", info)
	}
	if s.ReportStatus(protocol.AgentWorking, at+1) {
		t.Fatal("a delayed tool hook revived the cancelled turn")
	}
	// Completion may have been emitted just before the terminal removed its
	// progress; it must still be accepted as a successful turn's completion.
	if !s.ReportStatus(protocol.AgentDone, at+2) {
		t.Fatal("completion was lost to terminal ordering")
	}
	s.SetStatus(protocol.AgentWorking)
	if statusOf(s) != protocol.AgentWorking {
		t.Fatal("a fresh prompt did not start work")
	}
}

func TestCompletionWaitsForEveryChild(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning, conversationID: "c"}
	base := time.Now().UnixNano()
	child := func(conversation, id string, running bool, seq int64) {
		s.ReportSubagent(conversation, id, running, base+seq)
	}
	s.ReportStatus(protocol.AgentWorking, 10)
	child("c", "a", true, 11)
	child("c", "b", true, 12)
	s.ReportStatus(protocol.AgentDone, 20)
	if statusOf(s) != protocol.AgentWorking {
		t.Fatal("parent completed while children were running")
	}
	child("c", "a", false, 21)
	if statusOf(s) != protocol.AgentWorking {
		t.Fatal("one child completed the whole session")
	}
	child("c", "b", false, 22)
	if statusOf(s) != protocol.AgentDone {
		t.Fatal("completion was not released after the final child")
	}
	child("c", "b", true, 12)
	child("other", "x", true, 30)
	s.ReportActivity("c", transcript.ActivityState{Agents: []*protocol.SubAgent{{Id: "a", Running: true}}})
	if statusOf(s) != protocol.AgentDone {
		t.Fatal("a stale hook or log revived a stopped child")
	}
	child("c", "b", true, 31)
	s.ReportStatus(protocol.AgentWaiting, 32)
	if statusOf(s) != protocol.AgentWaiting {
		t.Fatal("children hid a request for the user")
	}
	s.ReportStatus(protocol.AgentWorking, 33)
	s.statusAt = time.Now().Add(-2 * staleWork)
	if statusOf(s) != protocol.AgentWorking {
		t.Fatal("quiet parent became idle while its child ran")
	}
	s.ReportStatus(protocol.AgentCompacting, 34)
	if statusOf(s) != protocol.AgentCompacting {
		t.Fatal("child activity hid parent compaction")
	}
	s.ReportStatus(protocol.AgentWorking, 35)
	child("c", "b", false, 34)
	if statusOf(s) != protocol.AgentWorking {
		t.Fatal("a child ending completed the parent's active turn")
	}
}

func TestAbandonedApprovalCannotOverwriteANewerTurn(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWaiting, 10)
	changed, ok := s.BeginApproval(10, &protocol.Approval{Id: "old"})
	if !ok {
		t.Fatal("approval rejected")
	}
	s.ReportToolStatus(protocol.AgentWorking, 15)
	if s.approval.GetId() != "old" || statusOf(s) != protocol.AgentWaiting {
		t.Fatal("a concurrent tool withdrew a pending approval")
	}
	s.ReportStatus(protocol.AgentWorking, 20)
	select {
	case <-changed:
	default:
		t.Fatal("new turn did not withdraw approval")
	}
	s.ReportStatus(protocol.AgentWaiting, 30)
	s.BeginApproval(30, &protocol.Approval{Id: "new"})
	s.FinishApproval(10, "old", protocol.AgentIdle)
	if s.approval.GetId() != "new" || statusOf(s) != protocol.AgentWaiting {
		t.Fatal("old cleanup replaced a newer request")
	}
	s.FinishApproval(30, "new", protocol.AgentIdle)
	if s.approval != nil || statusOf(s) != protocol.AgentIdle {
		t.Fatal("abandoned approval stayed waiting")
	}
}

func TestLogStatusCannotReplaceANewerPromptOrConversation(t *testing.T) {
	t.Parallel()
	now := time.Now()
	s := &Session{state: protocol.StateRunning, started: now, conversationID: "c"}
	s.ReportStatus(protocol.AgentWorking, now.Add(time.Second).UnixNano())
	s.ReportActivity("c", transcript.ActivityState{Status: protocol.AgentIdle, At: now})
	s.ReportActivity("old", transcript.ActivityState{Status: protocol.AgentDone, At: now.Add(2 * time.Second), Agents: []*protocol.SubAgent{{Id: "x", Running: true}}})
	if statusOf(s) != protocol.AgentWorking || s.agentsWorking {
		t.Fatal("an old scan changed the current turn")
	}
	s.ReportActivity("c", transcript.ActivityState{Status: protocol.AgentIdle, At: now.Add(3 * time.Second)})
	if statusOf(s) != protocol.AgentIdle {
		t.Fatal("log cancellation did not end work")
	}
}

// A background task the log says still runs, but which started before
// this process did, was the last process's: it is stopped. The tasks go
// with the session's end.
func TestBackgroundTasksOfAnEarlierProcessAreStopped(t *testing.T) {
	t.Parallel()
	started := time.Unix(1000, 0)
	s := &Session{state: protocol.StateRunning, conversationID: "c", started: started}
	s.ReportTasks("c", []*protocol.BackgroundTask{{Id: "old", Running: true, Started: 900}, {Id: "new", Running: true, Started: 1100}})
	s.ReportTasks("other", nil)
	tasks := s.tasksLocked()
	if len(tasks) != 2 || tasks[0].GetRunning() || tasks[0].GetStatus() != protocol.TaskStopped || !tasks[1].GetRunning() {
		t.Fatalf("tasks %v", tasks)
	}
	s.state = protocol.StateExited
	if s.tasksLocked() != nil {
		t.Fatal("an ended session kept its tasks")
	}
}

// Work gone quiet ends as time passes, announced as any change is, and
// numbered: not only once something reads the status.
func TestTimeAloneAnnouncesItsChanges(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	s.mu.Lock()
	s.statusAt = time.Now().Add(-2 * staleWork)
	seq := s.pub.seq
	status := s.pub.status
	s.mu.Unlock()
	if status != protocol.AgentWorking {
		t.Fatal("reading the status changed it")
	}
	changed := s.Changed()
	s.mu.Lock()
	s.recomputeLocked(time.Now())
	s.mu.Unlock()
	select {
	case <-changed:
	default:
		t.Fatal("work gone quiet ended unannounced")
	}
	if p := pubOf(s); p.status != protocol.AgentIdle || p.seq != seq+1 || p.turns != 1 {
		t.Fatalf("after quiet: %+v", p)
	}
}

// A turn done and a request for the user ask for attention, numbered;
// saying a status again, or work, does not. What the user saw is the
// session's, whichever front-end said it.
func TestAttentionIsNumberedAndSeen(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	attention := func() (uint64, uint64) {
		p := pubOf(s)
		return p.attention, p.seen
	}
	s.ReportStatus(protocol.AgentWorking, 10)
	if a, _ := attention(); a != 0 {
		t.Fatal("work asked for attention")
	}
	s.ReportStatus(protocol.AgentDone, 20)
	done, _ := attention()
	if done == 0 {
		t.Fatal("a turn done asked for no attention")
	}
	s.ReportStatus(protocol.AgentDone, 25)
	if a, _ := attention(); a != done {
		t.Fatal("a completion said again asked again")
	}
	if !s.See(done+100) || s.See(done) {
		t.Fatal("seeing it was not news once")
	}
	if a, seen := attention(); seen != done || a != done {
		t.Fatalf("seen %d of %d, want all of it", seen, a)
	}
	s.ReportStatus(protocol.AgentWaiting, 30)
	s.BeginApproval(30, &protocol.Approval{Id: "a"})
	asked, seen := attention()
	if asked <= done || seen != done {
		t.Fatal("a request did not ask anew")
	}
	s.HoldApproval(&protocol.Approval{Id: "b"})
	if a, _ := attention(); a <= asked {
		t.Fatal("another request did not ask anew")
	}
}

func TestHoldDetachedApprovalSurvivesTurnBoundaries(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	beforeAttn := pubOf(s).attention

	done, ok := s.HoldDetachedApproval(&protocol.Approval{Id: "mp-1", Kind: protocol.ToolMetaPrompt})
	if !ok || done == nil {
		t.Fatal("HoldDetachedApproval failed")
	}
	if statusOf(s) != protocol.AgentWorking {
		t.Fatalf("status = %s, want working (detached approval must not force AgentWaiting)", statusOf(s))
	}
	if pubOf(s).attention <= beforeAttn {
		t.Fatal("HoldDetachedApproval did not bump attentionSeq")
	}

	// Tool status updates, turn end, and idle transitions must NOT clear detached approval.
	s.ReportToolStatus(protocol.AgentCompacting, 20)
	s.ReportToolDone(30)
	s.ReportTurnEnd(40)
	s.ReportStatus(protocol.AgentIdle, 50)
	if s.Info().GetApproval().GetId() != "mp-1" {
		t.Fatalf("detached approval was cleared across turn boundaries: %v", s.Info().GetApproval())
	}
	select {
	case <-done:
		t.Fatal("done channel closed prematurely")
	default:
	}

	// Explicit ClearDetachedApproval clears only the card without overwriting AgentIdle.
	s.ClearDetachedApproval("mp-1")
	if s.Info().GetApproval() != nil {
		t.Fatalf("expected approval cleared, got %v", s.Info().GetApproval())
	}
	if statusOf(s) != protocol.AgentIdle {
		t.Fatalf("status after ClearDetachedApproval = %s, want idle", statusOf(s))
	}
	select {
	case <-done:
	default:
		t.Fatal("done channel was not closed by ClearDetachedApproval")
	}
}

// A turn ends once its subagents have: a parent done while one still
// works has not ended its turn.
func TestATurnEndsWithItsLastChild(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning, conversationID: "c"}
	base := time.Now().UnixNano()
	s.ReportStatus(protocol.AgentWorking, base)
	s.ReportSubagent("c", "a", true, base+1)
	s.ReportStatus(protocol.AgentDone, base+2)
	if s.Turns() != 0 || pubOf(s).attention != 0 {
		t.Fatal("the turn ended while a child worked")
	}
	s.ReportSubagent("c", "a", false, base+3)
	if p := pubOf(s); p.turns != 1 || p.status != protocol.AgentDone || p.attention == 0 {
		t.Fatalf("the last child's end did not end the turn: %+v", p)
	}
}

// A tool's end says work goes on, or resumes from a request answered in
// the terminal, but never revives a turn that ended: a tool an
// interruption left running ends after the turn.
func TestAToolsEndNeverRevivesAnEndedTurn(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	if !s.ReportToolDone(20) {
		t.Fatal("a tool's end did not renew work")
	}
	s.ReportStatus(protocol.AgentWaiting, 30)
	if !s.ReportToolDone(40) || statusOf(s) != protocol.AgentWorking {
		t.Fatal("a request answered in the terminal did not resume work")
	}
	s.ReportStatus(protocol.AgentIdle, 50) // interrupted
	if s.ReportToolDone(60) || statusOf(s) != protocol.AgentIdle {
		t.Fatal("a tool ending after the interruption revived the turn")
	}
	s.ReportStatus(protocol.AgentDone, 70)
	if s.ReportToolDone(80) || statusOf(s) != protocol.AgentDone {
		t.Fatal("a tool's end revived a turn done")
	}
}

func TestAuthErrorLifecycleAndOrdering(t *testing.T) {
	t.Parallel()
	started := time.Unix(1_700_000_000, 0)
	s := &Session{state: protocol.StateRunning, started: started, conversationID: "conv-1"}

	oauthErr := &protocol.AuthError{
		Kind:     protocol.AuthErrorOAuthExpired,
		Provider: "claude",
		Summary:  "Claude Code login expired on the host",
		Guidance: "Run `claude auth login` on the host machine.",
		Command:  "claude auth login",
	}
	providerErr := &protocol.AuthError{
		Kind:     protocol.AuthErrorProviderAuth,
		Provider: "claude",
		Summary:  "Claude provider authentication failed on the host",
		Guidance: "Check credentials.",
		Command:  "claude auth login",
	}

	// Historical log error from before this session process started is ignored.
	s.ReportLogAuthError("conv-1", oauthErr, started.Add(-time.Minute), time.Time{})
	if pubOf(s).authError != nil {
		t.Fatal("historical auth error before session start was accepted")
	}

	// Wrong conversation ID is ignored.
	s.ReportLogAuthError("other", oauthErr, started.Add(time.Second), time.Time{})
	if pubOf(s).authError != nil {
		t.Fatal("auth error for another conversation was accepted")
	}

	// Reporting an auth error publishes it, bumps state_seq and attention_seq, and fires Changed.
	changed := s.Changed()
	seq1 := started.Add(2 * time.Second).UnixNano()
	if !s.ReportAuthError(oauthErr, seq1) {
		t.Fatal("ReportAuthError rejected fresh error")
	}
	select {
	case <-changed:
	default:
		t.Fatal("ReportAuthError did not notify Changed")
	}
	pub := pubOf(s)
	if pub.authError.GetKind() != protocol.AuthErrorOAuthExpired || pub.attention == 0 || pub.seq == 0 {
		t.Fatalf("after ReportAuthError: %+v", pub)
	}
	firstSeq, firstAtt := pub.seq, pub.attention

	// Duplicate identical auth error at higher seq must not re-bump state_seq or attention_seq.
	seq2 := started.Add(3 * time.Second).UnixNano()
	if !s.ReportAuthError(oauthErr, seq2) {
		t.Fatal("ReportAuthError should accept higher seq")
	}
	pub = pubOf(s)
	if pub.seq != firstSeq || pub.attention != firstAtt {
		t.Fatalf("duplicate auth error bumped seqs: got (%d,%d), want (%d,%d)", pub.seq, pub.attention, firstSeq, firstAtt)
	}

	// AgentIdle (e.g. StopFailure itself) must NOT clear an active auth error.
	s.ReportStatus(protocol.AgentIdle, seq2+1)
	if pubOf(s).authError == nil {
		t.Fatal("AgentIdle cleared active auth error")
	}

	// Changing error kind bumps state_seq and attention_seq again.
	seq3 := seq2 + 10
	s.ReportAuthError(providerErr, seq3)
	pub = pubOf(s)
	if pub.authError.GetKind() != protocol.AuthErrorProviderAuth || pub.seq <= firstSeq || pub.attention <= firstAtt {
		t.Fatalf("changed auth error did not bump seqs: %+v", pub)
	}

	// AgentWorking at higher seq automatically clears AuthError.
	seq4 := seq3 + 10
	s.ReportStatus(protocol.AgentWorking, seq4)
	if pubOf(s).authError != nil {
		t.Fatal("AgentWorking did not clear AuthError")
	}

	// Stale seq cannot resurrect cleared AuthError.
	if s.ReportAuthError(oauthErr, seq3) || pubOf(s).authError != nil {
		t.Fatal("stale seq resurrected cleared AuthError")
	}

	// Log auth error at newer timestamp sets it; AgentDone clears it.
	logErrAt := started.Add(10 * time.Second)
	s.ReportLogAuthError("conv-1", oauthErr, logErrAt, time.Time{})
	if pubOf(s).authError == nil {
		t.Fatal("ReportLogAuthError did not set newer auth error")
	}
	s.ReportStatus(protocol.AgentDone, logErrAt.Add(time.Second).UnixNano())
	if pubOf(s).authError != nil {
		t.Fatal("AgentDone did not clear AuthError")
	}

	// SetConversation from "" -> id (initial binding) preserves an early auth error.
	fresh := &Session{state: protocol.StateRunning, started: started}
	fresh.ReportAuthError(oauthErr, started.Add(time.Second).UnixNano())
	fresh.SetConversation("conv-1", "/tmp/conv-1.jsonl")
	if pubOf(fresh).authError == nil {
		t.Fatal("initial SetConversation wiped early auth error")
	}

	// SetConversation to a different bound conversation clears AuthError.
	s.ReportAuthError(oauthErr, logErrAt.Add(2*time.Second).UnixNano())
	if pubOf(s).authError == nil {
		t.Fatal("expected auth error before conversation switch")
	}
	s.SetConversation("conv-2", "/tmp/conv-2.jsonl")
	if pubOf(s).authError != nil {
		t.Fatal("SetConversation did not clear AuthError")
	}

	// ClearAuthErrorNow clears active error and blocks older log re-reads.
	nowSeq := time.Now().Add(time.Second).UnixNano()
	if !s.ReportAuthError(oauthErr, nowSeq) {
		t.Fatal("ReportAuthError rejected error after conversation switch")
	}
	if !s.ClearAuthErrorNow() || pubOf(s).authError != nil {
		t.Fatal("ClearAuthErrorNow did not clear active error")
	}
	if s.ClearAuthErrorNow() {
		t.Fatal("ClearAuthErrorNow should be a no-op when no error is active")
	}
	if s.ReportAuthError(oauthErr, nowSeq+1) || pubOf(s).authError != nil {
		t.Fatal("older seq resurrected error after ClearAuthErrorNow")
	}

	// Exited session ignores ReportAuthError.
	s.state = protocol.StateExited
	if s.ReportAuthError(oauthErr, time.Now().Add(time.Hour).UnixNano()) {
		t.Fatal("exited session accepted ReportAuthError")
	}

	// Verify Info() clones AuthError cleanly on a started session.
	live, err := Start(Spec{ID: "auth-info", Command: []string{"/bin/cat"}, Cols: 40, Rows: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	live.ReportAuthError(oauthErr, time.Now().UnixNano())
	got := live.Info().GetAuthError()
	if got == nil || got.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("live Info().GetAuthError() = %+v", got)
	}
	got.Summary = "mutated"
	if live.Info().GetAuthError().GetSummary() == "mutated" {
		t.Fatal("Info() returned uncloned AuthError pointer")
	}
}

func TestMarkAttentionAdvancesSeqAndIgnoresExited(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	ch := s.Changed()
	s.MarkAttention()
	select {
	case <-ch:
	default:
		t.Fatal("MarkAttention did not notify Changed channel")
	}
	pub := pubOf(s)
	if pub.seq != 1 || pub.attention != 1 || pub.seen != 0 {
		t.Fatalf("after MarkAttention: %+v", pub)
	}
	if !s.See(1) || pubOf(s).seen != 1 {
		t.Fatal("See did not clear MarkAttention")
	}
	s.state = protocol.StateExited
	s.MarkAttention()
	if pubOf(s).attention != 1 {
		t.Fatalf("exited session advanced attention: %+v", pubOf(s))
	}
}

func TestNoticeClearsOnSeeAndNewAttentionPreservingMonotonicSeq(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}

	// Background notice on a running session sets seq 1 and clears once seen.
	s.PostNotice("mako-git", "PR #43: CI failed")
	s.MarkAttention()
	info := s.Info()
	if n := info.GetNotice(); n == nil || n.GetSeq() != 1 || n.GetBody() != "PR #43: CI failed" {
		t.Fatalf("initial notice = %+v, want seq 1", n)
	}
	// Mutating the Info() snapshot must not mutate session state.
	info.GetNotice().Body = "mutated"
	if got := s.Info().GetNotice().GetBody(); got != "PR #43: CI failed" {
		t.Fatalf("Info() returned uncloned Notice: %q", got)
	}

	if !s.See(info.GetAttentionSeq()) {
		t.Fatal("See returned false for unseen attention")
	}
	if n := s.Info().GetNotice(); n != nil {
		t.Fatalf("notice survived See(): %+v", n)
	}

	// Next PostNotice advances seq monotonically to 2 even after clearing.
	s.PostNotice("mako-git", "PR #43: new comment")
	s.MarkAttention()
	if n := s.Info().GetNotice(); n == nil || n.GetSeq() != 2 {
		t.Fatalf("second notice = %+v, want seq 2", n)
	}

	// Without calling See(), a new turn finishing supersedes the stale notice.
	s.ReportStatus(protocol.AgentWorking, 10)
	s.ReportStatus(protocol.AgentDone, 20)
	if n := s.Info().GetNotice(); n != nil {
		t.Fatalf("stale notice survived subsequent AgentDone: %+v", n)
	}

	// A notice posted AFTER AgentDone (e.g. background dispatch to an idle
	// AgentDone session) stays intact until viewed or the next turn completes.
	s.PostNotice("mako-git", "PR #43: follow-up")
	s.MarkAttention()
	if n := s.Info().GetNotice(); n == nil || n.GetSeq() != 3 || n.GetBody() != "PR #43: follow-up" {
		t.Fatalf("post-AgentDone notice = %+v, want seq 3", n)
	}
}

// A finished job's progress stays until the agent's next turn, and one that
// is not finished goes on through it.
func TestAFinishedJobsProgressEndsWithTheNextTurn(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	done := func() uint32 { return s.Info().GetJobProgress().GetDone() }
	s.ReportStatus(protocol.AgentWorking, 10)
	s.ReportJobProgress(2, 3, 0, time.Now(), nil)
	s.ReportStatus(protocol.AgentDone, 20)
	s.ReportStatus(protocol.AgentWorking, 30)
	if done() != 2 {
		t.Fatalf("an unfinished job's progress = %d, want 2", done())
	}
	s.ReportJobProgress(3, 3, 0, time.Now(), nil)
	s.ReportStatus(protocol.AgentWorking, 40)
	s.ReportStatus(protocol.AgentDone, 50)
	if done() != 3 {
		t.Fatalf("a finished job's progress = %d, want 3 until the next turn", done())
	}
	s.ReportStatus(protocol.AgentWorking, 60)
	if p := s.Info().GetJobProgress(); p != nil {
		t.Fatalf("a finished job's progress outlived its turn: %v", p)
	}
}

// A job's end is expected when its agent says, or else at its pace so far,
// counted anew for the next job, in the time the agent was at work.
func TestAJobsEndIsExpected(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning, headless: true}
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	is := func(status protocol.AgentStatus, after time.Duration) {
		s.status = status
		s.updatePublishedLocked(start.Add(after))
	}
	report := func(after time.Duration, done, total uint32, said, want time.Duration) {
		t.Helper()
		s.ReportJobProgress(done, total, said, start.Add(after), nil)
		if got := time.Duration(s.jobProgress.GetLeftMs()) * time.Millisecond; got.Round(time.Second) != want {
			t.Errorf("%d/%d after %v: %v left, want %v", done, total, after, got, want)
		}
	}
	const m = time.Minute
	is(protocol.AgentWorking, 0)
	report(0, 0, 4, 0, 0)
	report(time.Second, 0, 4, 8*m, 8*m)
	report(2*m+time.Second, 1, 4, 0, 6*m)
	report(4*m, 2, 4, m, m)
	report(5*m, 4, 4, m, 0)
	is(protocol.AgentDone, 5*m)

	// Begun, left for an hour, begun again for another request.
	is(protocol.AgentWorking, 60*m)
	report(60*m, 0, 4, 0, 0)
	is(protocol.AgentDone, 61*m)
	is(protocol.AgentWorking, 120*m)
	report(120*m, 0, 4, 0, 0)
	report(121*m, 1, 4, 0, 3*m)

	// The user takes the night to answer.
	is(protocol.AgentWaiting, 121*m)
	is(protocol.AgentWorking, 600*m)
	report(601*m, 2, 4, 0, 2*m)
	worked := func(after time.Duration) time.Duration {
		return time.Duration(s.jobProgressLocked(start.Add(after)).GetWorkedMs()) * time.Millisecond
	}
	if got := worked(602*m + 40*time.Second); got != m {
		t.Errorf("at work for 1m40s since the report: %v told, want 1m", got)
	}
	is(protocol.AgentWaiting, 603*m)
	if got := worked(700 * m); got != 2*m {
		t.Errorf("waiting since 2m after the report: %v told, want 2m", got)
	}
}

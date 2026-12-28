package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const testPR = "https://github.com/o/r/pull/1"

// workAgent is a session's agent that tells of its work.
type workAgent struct {
	t      *testing.T
	d      *Daemon
	sess   *session.Session
	client *sdk.ClientSession
}

// newWorkAgent is an agent whose conversation only the test moves: following
// the log that the agent's process has open would bind the session back to it,
// whenever the next listing is due.
func newWorkAgent(t *testing.T) workAgent {
	t.Helper()
	d := newProjectMCPDaemon(t, slog.New(slog.DiscardHandler))
	d.conversations.stopAndWait()
	sess := openProjectSession(t, d)
	id := sess.ID()
	if !d.storeSessions().HasRecord(id) {
		d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
			records[id] = &sessionstore.Record{ID: id}
			return true
		})
	}
	return workAgent{t, d, sess, projectMCPClient(t, d, sess)}
}

func (a workAgent) try(in reportProgressArgs) error {
	res, err := a.client.CallTool(a.t.Context(), &sdk.CallToolParams{Name: toolReportProgress, Arguments: in})
	if err == nil && res.IsError {
		err = errors.New("refused")
	}
	return err
}

func (a workAgent) report(in reportProgressArgs) {
	a.t.Helper()
	callProjectTool[reportProgressResult](a.t, a.client, toolReportProgress, in)
}

func (a workAgent) turn() {
	a.sess.SetStatus(protocol.AgentWorking)
	a.sess.SetStatus(protocol.AgentDone)
}

// bind moves the agent to conversation id, as its hooks or log tell.
func (a workAgent) bind(id string) {
	a.t.Helper()
	if err := a.d.bindConversation(a.sess, id, ""); err != nil {
		a.t.Fatal(err)
	}
	if got := a.info().GetConversationId(); got != id {
		a.t.Fatalf("bound to %q, want %q", got, id)
	}
}

// become has GitHub say state of each pull request.
func (a workAgent) become(state string) {
	a.t.Helper()
	if err := a.d.readPullRequests(a.t.Context(), allPullRequests, func(context.Context, string) (string, error) { return state, nil }); err != nil {
		a.t.Fatal(err)
	}
}

func (a workAgent) info() *protocol.SessionInfo {
	a.t.Helper()
	return a.infoBy(a.d)
}

// infoBy is the session as d lists it.
func (a workAgent) infoBy(d *Daemon) *protocol.SessionInfo {
	a.t.Helper()
	for _, s := range d.listSessions() {
		if s.GetId() == a.sess.ID() {
			return s
		}
	}
	a.t.Fatal("the session is not listed")
	return nil
}

// restarted is a daemon that takes over the sessions as they were saved.
func (a workAgent) restarted() *Daemon {
	a.t.Helper()
	d := New(a.d.config(), slog.New(slog.DiscardHandler))
	if err := d.loadSessions(a.d.dir); err != nil {
		a.t.Fatal(err)
	}
	return d
}

// What was settled of an agent's work says nothing of what it did since, so
// the session can be deleted only when nothing came after.
func TestSettledWorkIsOfTheLastJobOnly(t *testing.T) {
	merged := func(a workAgent) {
		a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
		a.become("merged")
	}
	for name, c := range map[string]struct {
		does func(a workAgent)
		want bool
	}{
		"merged after its turn": {func(a workAgent) {
			a.sess.SetStatus(protocol.AgentWorking)
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.sess.SetStatus(protocol.AgentDone)
			a.become("merged")
		}, true},
		"merged after a turn on its review": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.turn()
			a.become("merged")
		}, true},
		"named again for a later job": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.report(reportProgressArgs{Done: 0, Total: 1})
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("merged")
		}, true},
		"later job that can close": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.report(reportProgressArgs{Done: 0, Total: 1})
			a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
			a.become("merged")
		}, true},
		"later job, not said to close": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.report(reportProgressArgs{Done: 0, Total: 2})
			a.report(reportProgressArgs{Done: 2, Total: 2})
			a.become("merged")
		}, false},
		"more steps after the merge": {func(a workAgent) {
			merged(a)
			a.report(reportProgressArgs{Done: 1, Total: 3})
			a.report(reportProgressArgs{Done: 3, Total: 3})
		}, false},
		"steps left": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 3, PullRequests: []string{testPR}})
			a.become("merged")
		}, false},
		"a turn that told nothing after the merge": {func(a workAgent) { merged(a); a.turn() }, false},
		"a turn that told nothing after can_close": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
			a.turn()
		}, false},
		"merged during a later job, with steps left": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.sess.SetStatus(protocol.AgentWorking)
			a.report(reportProgressArgs{Done: 1, Total: 3})
			a.become("merged")
			a.sess.SetStatus(protocol.AgentDone)
		}, false},
		"the same turn, resumed after an approval": {func(a workAgent) {
			a.sess.SetStatus(protocol.AgentWorking)
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}, CanClose: true})
			a.become("merged")
			seq, _, ok := a.sess.HoldApproval(&protocol.Approval{Id: "ask", Tool: "Bash"})
			if !ok || a.info().GetStatus() != protocol.AgentWaiting {
				a.t.Fatalf("not held for approval: %v", a.info().GetStatus())
			}
			a.sess.FinishApproval(seq, "ask", protocol.AgentWorking)
			if a.info().GetStatus() != protocol.AgentWorking {
				a.t.Fatalf("not resumed: %v", a.info().GetStatus())
			}
			a.sess.SetStatus(protocol.AgentDone)
		}, true},
		"another conversation": {func(a workAgent) {
			a.sess.SetConversation("first", "")
			a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
			a.sess.SetConversation("second", "")
		}, false},
		"merged during another conversation that told nothing": {func(a workAgent) {
			a.sess.SetConversation("first", "")
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.sess.SetConversation("second", "")
			a.turn()
			a.become("merged")
		}, false},
		"merged during another conversation, as the log tells": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.bind("second")
			a.turn()
			a.become("merged")
		}, false},
		"named again in another conversation": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.bind("second")
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("merged")
		}, true},
		"a report of the conversation before, kept late": {func(a workAgent) {
			first := a.info().GetConversationId()
			a.bind("second")
			if err := a.d.noteAgentWork(a.sess.ID(), first, reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}, CanClose: true}); err != nil {
				a.t.Fatal(err)
			}
			a.become("merged")
		}, false},
		"another conversation, done with the pull request too": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.bind("second")
			a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
			a.become("merged")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			c.does(a)
			if got := protocol.WorkSettled(a.info()); got != c.want {
				t.Errorf("can be deleted: %v, want %v; %v", got, c.want, a.info().GetAgentWork())
			}
		})
	}
}

// The steps left are not of the running session only: it is not deleted for
// its merged pull request once stopped, crashed or found by another daemon.
func TestStepsLeftOutliveTheSession(t *testing.T) {
	for name, ends := range map[string]func(a workAgent){
		"stopped": func(a workAgent) {
			if _, err := a.d.sleepSession(a.sess.ID()); err != nil {
				a.t.Fatal(err)
			}
		},
		"crashed": func(a workAgent) {
			p, err := os.FindProcess(a.sess.PID())
			if err == nil {
				err = p.Kill()
			}
			if err != nil {
				a.t.Fatal(err)
			}
			<-a.sess.Done()
		},
		"left by its daemon": func(workAgent) {},
	} {
		t.Run(name, func(t *testing.T) {
			for _, merged := range []string{"before", "after"} {
				for done, want := range map[int]bool{1: false, 3: true} {
					a := newWorkAgent(t)
					a.report(reportProgressArgs{Done: done, Total: 3, PullRequests: []string{testPR}})
					if merged == "before" {
						a.become("merged")
					}
					ends(a)
					if merged == "after" {
						a.become("merged")
					}
					for who, d := range map[string]*Daemon{"the daemon": a.d, "a restarted one": a.restarted()} {
						if s := a.infoBy(d); protocol.WorkSettled(s) != want {
							t.Errorf("%d of 3 done, merged %s, by %s: can be deleted: %v, want %v; %v", done, merged, who, !want, want, s)
						}
					}
				}
			}
		})
	}
}

// What GitHub said of a pull request before a report named it again is not
// what became of it: the agent may just have opened it again.
func TestAStateReadBeforeAReportIsNotKept(t *testing.T) {
	a := newWorkAgent(t)
	report := reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}}
	a.report(report)
	if err := a.d.readPullRequests(t.Context(), allPullRequests, func(context.Context, string) (string, error) {
		a.report(report)
		return "closed", nil
	}); err != nil {
		t.Fatal(err)
	}
	if protocol.WorkSettled(a.info()) {
		t.Errorf("can be deleted: %v", a.info().GetAgentWork())
	}
	a.become("closed")
	if !protocol.WorkSettled(a.info()) {
		t.Errorf("held back once read again: %v", a.info().GetAgentWork())
	}
}

// As much holds for one taken back and named anew while it was read, also when
// that is as often as before.
func TestAStateReadBeforeItWasTakenBackIsNotKept(t *testing.T) {
	a := newWorkAgent(t)
	report := reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}}
	a.report(report)
	for _, state := range []string{"", "closed"} {
		if err := a.d.readPullRequests(t.Context(), allPullRequests, func(context.Context, string) (string, error) {
			a.report(reportProgressArgs{Done: 1, Total: 1, DropPullRequests: []string{testPR}})
			a.report(report)
			return "closed", nil
		}); err != nil {
			t.Fatal(err)
		}
		if protocol.WorkSettled(a.info()) {
			t.Errorf("once %q: can be deleted: %v", state, a.info().GetAgentWork())
		}
		a.become("closed")
	}
}

// An agent that once told of its work, and then not that all is done, may
// leave something behind with the session that started it, as one that never
// told of any is not known to.
func TestAnAgentThatToldOfWorkIsNotUntold(t *testing.T) {
	for name, c := range map[string]struct {
		does       func(a workAgent)
		want       protocol.WorkReason
		unfinished bool
	}{
		"told nothing": {func(a workAgent) { a.turn() }, protocol.WorkUntold, false},
		"steps left":   {func(a workAgent) { a.report(reportProgressArgs{Done: 1, Total: 3}) }, protocol.WorkLeft, true},
		"can close":    {func(a workAgent) { a.report(reportProgressArgs{Done: 3, Total: 3, CanClose: true}) }, protocol.WorkDone, false},
		"can close, then another turn": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 3, Total: 3, CanClose: true})
			a.turn()
		}, protocol.WorkLeft, false},
		"can close, then another conversation": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 3, Total: 3, CanClose: true})
			a.bind("second")
		}, protocol.WorkLeft, false},
		"merged, then another turn": {func(a workAgent) {
			a.report(reportProgressArgs{Done: 3, Total: 3, PullRequests: []string{testPR}})
			a.become("merged")
			a.turn()
		}, protocol.WorkLeft, false},
		"first report refused": {func(a workAgent) {
			if a.try(reportProgressArgs{Done: 3, Total: 3, PullRequests: []string{"https://gitlab.com/o/r/-/merge_requests/1"}}) == nil {
				a.t.Fatal("taken")
			}
		}, protocol.WorkLeft, true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			c.does(a)
			if got := protocol.WorkOf(a.info()); got != c.want {
				t.Errorf("running: %v, want %v; %v", got, c.want, a.info())
			}
			if w := a.info().GetAgentWork(); w.GetUnfinished() != c.unfinished {
				t.Errorf("work %v, want unfinished %v", w, c.unfinished)
			}
			if _, err := a.d.sleepSession(a.sess.ID()); err != nil {
				t.Fatal(err)
			}
			for who, d := range map[string]*Daemon{"the daemon": a.d, "a restarted one": a.restarted()} {
				if s := a.infoBy(d); protocol.WorkOf(s) != c.want {
					t.Errorf("stopped, by %s: %v, want %v; %v", who, protocol.WorkOf(s), c.want, s)
				}
			}
		})
	}
}

// A turn cut short may leave behind what no report told of, also once its
// pull request is merged. One that came to its end does not.
func TestATurnCutShortHoldsBack(t *testing.T) {
	for name, c := range map[string]struct {
		does func(a workAgent)
		want bool
	}{
		"cut short":                  {func(a workAgent) {}, false},
		"cut short, waiting":         {func(a workAgent) { a.sess.SetStatus(protocol.AgentWaiting) }, false},
		"canceled":                   {func(a workAgent) { a.sess.SetStatus(protocol.AgentIdle) }, false},
		"ended":                      {func(a workAgent) { a.sess.SetStatus(protocol.AgentDone) }, true},
		"cut short once it was done": {func(a workAgent) { a.report(reportProgressArgs{Done: 2, Total: 2}) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			a.become("open")
			a.sess.SetStatus(protocol.AgentWorking)
			c.does(a)
			p, err := os.FindProcess(a.sess.PID())
			if err == nil {
				err = p.Kill()
			}
			if err != nil {
				t.Fatal(err)
			}
			<-a.sess.Done()
			a.become("merged")
			for who, d := range map[string]*Daemon{"the daemon": a.d, "a restarted one": a.restarted()} {
				if s := a.infoBy(d); protocol.WorkSettled(s) != c.want {
					t.Errorf("by %s: can be deleted: %v, want %v; %v", who, !c.want, c.want, s.GetAgentWork())
				}
			}
		})
	}
}

// A closed pull request may be opened again.
func TestAReopenedPullRequestIsOpen(t *testing.T) {
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
	a.become("closed")
	if !protocol.WorkSettled(a.info()) {
		t.Fatal("a closed pull request is not settled")
	}
	a.become("open")
	if protocol.WorkSettled(a.info()) {
		t.Error("a pull request opened again is still told as closed")
	}
}

// One whose number does not exist is asked for once, and holds back nothing.
func TestAnUnknownPullRequestIsDropped(t *testing.T) {
	a := newWorkAgent(t)
	const typo = "https://github.com/o/r/pull/3444"
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{typo, testPR}})
	asked := map[string]int{}
	for range 3 {
		if err := a.d.readPullRequests(t.Context(), allPullRequests, func(_ context.Context, url string) (string, error) {
			asked[url]++
			if url == typo {
				return "", forge.ErrNoPullRequest
			}
			return "open", nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if asked[typo] != 2 || asked[testPR] != 3 {
		t.Errorf("asked %v", asked)
	}
	a.become("merged")
	if !protocol.WorkSettled(a.info()) {
		t.Errorf("held back: %v", a.info().GetAgentWork())
	}
}

// GitHub may not know a pull request for a moment after it was opened, which
// is no reason to take the others for all there is.
func TestAPullRequestJustOpenedIsKept(t *testing.T) {
	const opened = "https://github.com/o/r/pull/2"
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, opened}})
	read := func(round pullRequestRound, says error) (asked bool) {
		if err := a.d.readPullRequests(t.Context(), round, func(_ context.Context, url string) (string, error) {
			if url == testPR {
				return "merged", nil
			}
			asked = true
			return map[bool]string{true: "open"}[says == nil], says
		}); err != nil {
			t.Fatal(err)
		}
		if protocol.WorkSettled(a.info()) {
			t.Fatalf("can be deleted: %v", a.info().GetAgentWork())
		}
		return asked
	}
	read(toldPullRequests, forge.ErrNoPullRequest)
	if read(toldPullRequests, forge.ErrNoPullRequest) {
		t.Error("asked for again at once")
	}
	if !read(openPullRequests, nil) {
		t.Error("not asked for in the next round")
	}
	read(openPullRequests, forge.ErrNoPullRequest) // the first time in a row

	// Named once more, as it is there now, it is asked for at once, and what
	// was said of it before does not count.
	a = newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, opened}})
	read(toldPullRequests, forge.ErrNoPullRequest)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, opened}})
	if !read(toldPullRequests, forge.ErrNoPullRequest) {
		t.Error("not asked for as it is named again")
	}
}

// One the login cannot see may be open: it holds the session back, and is
// followed once the login can.
func TestAPullRequestOutOfSightHoldsBack(t *testing.T) {
	const private = "https://github.com/o/private/pull/2"
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, private}})
	if err := a.d.readPullRequests(t.Context(), allPullRequests, func(_ context.Context, url string) (string, error) {
		if url == private {
			return "", forge.ErrPullRequestUnread
		}
		return "merged", nil
	}); err != nil {
		t.Fatal(err)
	}
	if protocol.WorkSettled(a.info()) {
		t.Errorf("can be deleted: %v", a.info().GetAgentWork())
	}
	a.become("merged")
	if !protocol.WorkSettled(a.info()) {
		t.Errorf("held back once all are merged: %v", a.info().GetAgentWork())
	}
}

// A closed one that is out of sight since may be open again.
func TestAClosedPullRequestOutOfSightHoldsBack(t *testing.T) {
	for _, says := range []error{forge.ErrPullRequestUnread, forge.ErrNoPullRequest, forge.ErrTooSlow} {
		a := newWorkAgent(t)
		a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
		a.become("closed")
		err := a.d.readPullRequests(t.Context(), allPullRequests, func(context.Context, string) (string, error) { return "", says })
		slow := says == forge.ErrTooSlow // which says nothing of it
		if (err != nil) != slow || protocol.WorkSettled(a.info()) != slow {
			t.Errorf("%v: %v; can be deleted: %v", says, err, a.info().GetAgentWork())
		}
		a.become("closed")
		if !protocol.WorkSettled(a.info()) {
			t.Errorf("%v: held back once seen again: %v", says, a.info().GetAgentWork())
		}
	}
}

// What a turn changes holds at once, also when it cannot be saved, and is
// saved once it can.
func TestATurnThatIsNotSavedHoldsBack(t *testing.T) {
	saved := func(a workAgent) bool { return protocol.WorkSettled(a.infoBy(a.restarted())) }
	for name, c := range map[string]struct {
		then func(a workAgent)
		want bool
	}{
		"the next round":             {func(a workAgent) { a.become("open") }, false},
		"the next turn":              {workAgent.turn, false},
		"a report":                   {func(a workAgent) { a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true}) }, true},
		"a report without can_close": {func(a workAgent) { a.report(reportProgressArgs{Done: 1, Total: 1}) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
			a.d.storeSessions().SetWriteFunc(func(string, []byte) error { return errors.New("no space left") })
			a.turn()
			if protocol.WorkSettled(a.info()) {
				t.Fatalf("not saved: can be deleted: %v", a.info().GetAgentWork())
			}
			if a.try(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}, CanClose: true}) == nil {
				t.Fatal("the agent is not told that its report was not saved")
			}
			if protocol.WorkSettled(a.info()) {
				t.Fatalf("after a report not saved: can be deleted: %v", a.info().GetAgentWork())
			}
			a.d.storeSessions().SetWriteFunc(nil)
			c.then(a)
			if got := protocol.WorkSettled(a.info()); got != c.want || saved(a) != c.want {
				t.Errorf("can be deleted: %v, as saved %v, want %v", got, saved(a), c.want)
			}
		})
	}
}

// While what a turn changed is being saved, the session is not listed as before
// it: that would offer to delete it.
func TestATurnBeingSavedHoldsBack(t *testing.T) {
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
	a.d.storeSessions().SetWriteFunc(func(string, []byte) error { return errors.New("no space left") })
	a.turn()
	for _, late := range []error{errors.New("still none"), nil} {
		writes := 0
		a.d.storeSessions().SetWriteFunc(func(string, []byte) error {
			if writes++; protocol.WorkSettled(a.info()) {
				t.Errorf("can be deleted while its turn is saved: %v", a.info().GetAgentWork())
			}
			return late
		})
		a.d.keepWork(a.sess.ID())
		if writes == 0 || protocol.WorkSettled(a.info()) {
			t.Errorf("saved %d times, answered %v: %v", writes, late, a.info().GetAgentWork())
		}
	}
}

// A turn that begins while an earlier one is saved again is not lost with it.
func TestATurnBegunAsAnotherIsSavedHoldsBack(t *testing.T) {
	a := newWorkAgent(t)
	id := a.sess.ID()
	for range 300 {
		if err := a.d.noteAgentWork(id, "", reportProgressArgs{Done: 1, Total: 1, CanClose: true}); err != nil {
			t.Fatal(err)
		}
		a.d.unkept.add(id, session.WorkEnded)
		var both sync.WaitGroup
		both.Go(func() { a.d.keepWork(id) })
		both.Go(func() { a.d.agentWorkOn(id, session.WorkBegan) })
		both.Wait()
		if protocol.WorkSettled(a.info()) {
			t.Fatalf("can be deleted: %v", a.info().GetAgentWork())
		}
	}
}

// A report that cannot be saved leaves nothing of the one before that would
// let the session go: it may have told of what is left.
func TestAReportThatIsNotSavedHoldsBack(t *testing.T) {
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
	a.d.storeSessions().SetWriteFunc(func(string, []byte) error { return errors.New("no space left") })
	if a.try(reportProgressArgs{Done: 2, Total: 2, PullRequests: []string{testPR}}) == nil {
		t.Fatal("the agent is not told that its report was not saved")
	}
	if protocol.WorkSettled(a.info()) {
		t.Fatalf("not saved: can be deleted: %v", a.info().GetAgentWork())
	}
	a.d.storeSessions().SetWriteFunc(nil)
	a.become("merged")
	if by := a.infoBy(a.restarted()); protocol.WorkSettled(a.info()) || protocol.WorkSettled(by) {
		t.Fatalf("can be deleted: %v, as saved %v", a.info().GetAgentWork(), by.GetAgentWork())
	}
	a.report(reportProgressArgs{Done: 2, Total: 2, CanClose: true})
	if by := a.infoBy(a.restarted()); !protocol.WorkSettled(a.info()) || !protocol.WorkSettled(by) {
		t.Fatalf("held back: %v, as saved %v", a.info().GetAgentWork(), by.GetAgentWork())
	}
}

// A report that begins another job begins it also when its pull requests are
// refused: the one of the job before says nothing of it.
func TestARefusedReportBeginsAnotherJob(t *testing.T) {
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
	a.become("open")
	if a.try(reportProgressArgs{Done: 0, Total: 1, PullRequests: []string{"https://gitlab.com/o/r/-/merge_requests/1"}}) == nil {
		t.Fatal("taken")
	}
	a.report(reportProgressArgs{Done: 1, Total: 1})
	a.become("merged")
	if protocol.WorkSettled(a.info()) {
		t.Errorf("can be deleted: %v", a.info().GetAgentWork())
	}
}

// An agent takes back a pull request it named by mistake, which would hold its
// session back for as long as it is open.
func TestAnAgentTakesBackAPullRequest(t *testing.T) {
	a := newWorkAgent(t)
	many := make([]string, maxAgentPullRequest)
	for i := range many {
		many[i] = fmt.Sprintf("https://github.com/o/r/pull/%d", i+1)
	}
	a.report(reportProgressArgs{Done: 0, Total: 2, PullRequests: many})
	a.become("open")
	const more = "https://github.com/o/r/pull/99"
	if a.try(reportProgressArgs{Done: 1, Total: 2, PullRequests: []string{more}}) == nil {
		t.Fatal("one more than the most was taken")
	}
	a.report(reportProgressArgs{Done: 1, Total: 2, PullRequests: []string{more}, DropPullRequests: many[:1]})
	if prs := a.info().GetAgentWork().GetPullRequests(); len(prs) != maxAgentPullRequest || prs[0].GetUrl() != many[1] || prs[len(prs)-1].GetUrl() != more {
		t.Fatalf("one for another: %v", prs)
	}
	a.report(reportProgressArgs{Done: 2, Total: 2, DropPullRequests: append(many[1:], more+"/files"), CanClose: true})
	if !protocol.WorkSettled(a.info()) {
		t.Errorf("all taken back: %v", a.info().GetAgentWork())
	}
}

// GitHub refusing one refuses the rest, so the round ends there; one it
// merely has no answer for does not keep the others from being read.
func TestARefusedRoundEnds(t *testing.T) {
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, "https://github.com/o/r/pull/2", "https://github.com/o/r/pull/3"}})
	round := func(refusal error) (asked int, err error) {
		err = a.d.readPullRequests(t.Context(), allPullRequests, func(context.Context, string) (string, error) { asked++; return "", refusal })
		return asked, err
	}
	limit := errors.New("API rate limit exceeded")
	if asked, err := round(limit); asked != 1 || !errors.Is(err, limit) {
		t.Errorf("refused: asked %d times, %v", asked, err)
	}
	if asked, err := round(forge.ErrPullRequestUnread); asked != 3 || err != nil {
		t.Errorf("one unread: asked %d times, %v", asked, err)
	}
}

// One that takes too long each time keeps none of the others from being read,
// before or after it.
func TestASlowPullRequestHoldsUpNoOther(t *testing.T) {
	const slow, next = "https://github.com/o/r/pull/2", "https://github.com/o/r/pull/3"
	for name, late := range map[string]error{"timed out": fmt.Errorf("asking: %w", context.DeadlineExceeded), "GitHub gave up": forge.ErrTooSlow} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, slow, next}})
			round := func(answers map[string]string) error {
				return a.d.readPullRequests(t.Context(), allPullRequests, func(_ context.Context, url string) (string, error) {
					if state := answers[url]; state != "" {
						return state, nil
					}
					return "", late
				})
			}
			if err := round(map[string]string{testPR: "merged", next: "merged"}); err != nil {
				t.Errorf("one slow: %v", err)
			}
			var states []string
			for _, pr := range a.info().GetAgentWork().GetPullRequests() {
				states = append(states, pr.GetState())
			}
			if want := []string{"merged", "", "merged"}; !slices.Equal(states, want) {
				t.Errorf("read %q, want %q", states, want)
			}
			if protocol.WorkSettled(a.info()) {
				t.Error("can be deleted with one never read")
			}
			if err := round(nil); !errors.Is(err, late) {
				t.Errorf("none answered: %v, want an error, so that GitHub is asked less", err)
			}
		})
	}
}

// While GitHub refuses it is asked ever less, whatever the agents tell, and
// every minute again once it answers; a closed pull request only at times.
func TestPullRequestsAreAskedForLessWhileRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
		d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
			records["s"] = &sessionstore.Record{ID: "s", Meta: sessionstore.Meta{PullRequests: []sessionstore.PullRequest{{URL: testPR}}}}
			return true
		})
		ctx, cancel := context.WithCancel(t.Context())
		var asked atomic.Int32
		var answer atomic.Pointer[string] // nil while refused
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.watchPullRequests(ctx, func(context.Context, string) (string, error) {
				asked.Add(1)
				if state := answer.Load(); state != nil {
					return *state, nil
				}
				return "", errors.New("API rate limit exceeded")
			})
		}()
		over := func(what string, span time.Duration, want int32) {
			t.Helper()
			asked.Store(0)
			time.Sleep(span)
			synctest.Wait()
			if asked := asked.Load(); asked != want {
				t.Errorf("%s: asked %d times in %v, want %d", what, asked, span, want)
			}
		}
		d.pullRequestsTold <- struct{}{}
		time.Sleep(pullRequestsEvery / 2) // between two rounds, for exact counts
		over("refused", time.Hour, 5)     // after 2, 6, 14, 30 and 60 minutes
		over("still refused", 3*time.Hour, 6)
		answer.Store(new("open"))
		time.Sleep(pullRequestsMaxWait)
		over("open", time.Hour, 60)
		answer.Store(new("closed"))
		time.Sleep(pullRequestsEvery)
		over("closed", time.Hour, 6)
		cancel()
		<-done
	})
}

// A pull request just told of is read at once, and by itself: the others wait
// for their round, however often agents tell of new ones.
func TestOnlyWhatWasToldIsReadAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const old, closed = "https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"
		d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
		d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
			records["s"] = &sessionstore.Record{ID: "s", Meta: sessionstore.Meta{PullRequests: []sessionstore.PullRequest{{URL: old}, {URL: closed}}}}
			return true
		})
		ctx, cancel := context.WithCancel(t.Context())
		asked := make(chan string, 1000)
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.watchPullRequests(ctx, func(_ context.Context, url string) (string, error) {
				asked <- url
				if url == closed {
					return "closed", nil
				}
				return "open", nil
			})
		}()
		expect := func(when string, want ...string) {
			t.Helper()
			synctest.Wait()
			var got []string
			for len(asked) > 0 {
				got = append(got, <-asked)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: asked for %q, want %q", when, got, want)
			}
		}
		expect("at the start", old, closed)
		seen := []string{old}
		for i := range 4 { // over most of the time until the next round
			time.Sleep(pullRequestsEvery / 5)
			url := fmt.Sprintf("https://github.com/o/r/pull/%d", 10+i)
			if err := d.noteAgentWork("s", "", reportProgressArgs{Done: 0, Total: 1, PullRequests: []string{old, url}}); err != nil {
				t.Fatal(err)
			}
			seen = append(seen, url)
			expect("told of another", url)
		}
		time.Sleep(pullRequestsEvery / 5)
		expect("a round later", seen...)
		cancel()
		<-done
	})
}

// GitHub is asked at once only for what a report makes unknown, not for each
// report of a session with pull requests.
func TestOnlyANewPullRequestIsAskedForAtOnce(t *testing.T) {
	a := newWorkAgent(t)
	expect := func(what string, want bool, in reportProgressArgs) {
		t.Helper()
		a.report(in)
		select {
		case <-a.d.pullRequestsTold:
			if !want {
				t.Errorf("%s: GitHub is asked", what)
			}
		default:
			if want {
				t.Errorf("%s: GitHub is not asked", what)
			}
		}
	}
	expect("told", true, reportProgressArgs{Done: 0, Total: 2, PullRequests: []string{testPR}})
	expect("named again before it was read", false, reportProgressArgs{Done: 0, Total: 2, PullRequests: []string{testPR}, MinutesLeft: 1})
	expect("said to close, before it was read", false, reportProgressArgs{Done: 2, Total: 2, CanClose: true})
	a.become("open")
	expect("named again", false, reportProgressArgs{Done: 0, Total: 2, PullRequests: []string{testPR}})
	expect("said to close", false, reportProgressArgs{Done: 2, Total: 2, CanClose: true})
	a.become("closed")
	expect("named again once closed", true, reportProgressArgs{Done: 0, Total: 2, PullRequests: []string{testPR}})
}

// What a round read is not written over what a report changed meanwhile, as
// the round may have asked before the pull request was opened again.
func TestARoundDoesNotOverwriteALaterReport(t *testing.T) {
	const second = "https://github.com/o/r/pull/2" // read in the same round, so that the session is kept
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
	a.become("closed")
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR, second}})
	if err := a.d.readPullRequests(t.Context(), openPullRequests, func(_ context.Context, url string) (string, error) {
		return map[string]string{testPR: "closed", second: "open"}[url], nil
	}); err != nil {
		t.Fatal(err)
	}
	a.d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
		records["other"] = &sessionstore.Record{ID: "other", Meta: sessionstore.Meta{PullRequests: []sessionstore.PullRequest{{URL: testPR, ForgeState: "open"}}}}
		return true
	})
	if err := a.d.readPullRequests(t.Context(), openPullRequests, func(context.Context, string) (string, error) {
		a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
		return "closed", nil
	}); err != nil {
		t.Fatal(err)
	}
	if prs := a.info().GetAgentWork().GetPullRequests(); len(prs) != 2 || prs[0].GetState() != "" || prs[1].GetState() != "closed" {
		t.Errorf("named again while the round ran: %v, want the first unread and the second closed", prs)
	}
	if rec, _ := a.d.storeSessions().Get("other"); rec.Meta.PullRequests[0].ForgeState != "closed" {
		t.Errorf("of the other session: %v", rec.Meta.PullRequests)
	}
	a.become("open")
	if prs := a.info().GetAgentWork().GetPullRequests(); prs[0].GetState() != "open" {
		t.Errorf("read again: %v", prs)
	}
}

// What became of an agent's work is told as a change of the sessions.
func TestAgentWorkIsTheSessionsChange(t *testing.T) {
	a := newWorkAgent(t)
	for _, c := range []struct {
		what string
		does func()
	}{
		{"told", func() { a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}}) }},
		{"read", func() { a.become("merged") }},
		{"cleared", func() { a.d.agentWorkOn(a.sess.ID(), session.WorkBegan) }},
	} {
		feed, stop := a.d.changes.watch()
		c.does()
		stop()
		select {
		case ch := <-feed:
			if !ch.GetSessions() || ch.GetNodes() {
				t.Errorf("%s: %v", c.what, ch)
			}
		default:
			t.Errorf("%s: no change is told of", c.what)
		}
	}
}

// The addresses of a report of too many go no further than the limit.
func TestTooManyPullRequestsAreRefused(t *testing.T) {
	a := newWorkAgent(t)
	many := make([]string, 2000)
	for i := range many {
		many[i] = fmt.Sprintf("https://github.com/o/r/pull/%d", i+1)
	}
	if urls, err := pullRequestURLs(many); err == nil || urls != nil {
		t.Errorf("%d are taken, %v", len(urls), err)
	}
	for _, in := range []reportProgressArgs{{Done: 1, Total: 1, PullRequests: many}, {Done: 1, Total: 1, DropPullRequests: many}} {
		if a.try(in) == nil {
			t.Error("too many were taken")
		}
	}
	a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: slices.Repeat([]string{testPR}, maxAgentPullRequest+1)})
	if prs := a.info().GetAgentWork().GetPullRequests(); len(prs) != 1 {
		t.Errorf("one named many times: %v", prs)
	}
}

// What mako cannot follow does not cost the agent its progress.
func TestProgressIsKeptWithoutItsPullRequests(t *testing.T) {
	many := make([]string, maxAgentPullRequest+1)
	for i := range many {
		many[i] = fmt.Sprintf("https://github.com/o/r/pull/%d", i+1)
	}
	for name, prs := range map[string][]string{"another forge": {"https://gitlab.com/o/r/-/merge_requests/1"}, "too many": many} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			if a.try(reportProgressArgs{Done: 2, Total: 4, PullRequests: prs}) == nil {
				t.Error("the agent is not told that its pull requests are not followed")
			}
			if p := a.info().GetJobProgress(); p.GetDone() != 2 {
				t.Errorf("progress %v", p)
			}
		})
	}
}

// can_close before the job is done is not taken, but the rest of the report is.
func TestAnEarlyCanCloseCostsNoSteps(t *testing.T) {
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
	if a.try(reportProgressArgs{Done: 2, Total: 4, PullRequests: []string{testPR}, CanClose: true}) == nil {
		t.Error("the agent is not told that can_close is not taken")
	}
	s := a.info()
	if p := s.GetJobProgress(); p.GetDone() != 2 || p.GetTotal() != 4 {
		t.Errorf("progress %v", p)
	}
	if w := s.GetAgentWork(); w.GetCanClose() || !w.GetUnfinished() || len(w.GetPullRequests()) != 1 {
		t.Errorf("work %v", w)
	}
}

// A pull request that mako cannot follow may be open, so its session is not
// one that can be deleted, for the others or as said before, until the agent
// reports again.
func TestAReportThatIsRefusedHoldsBack(t *testing.T) {
	many := make([]string, maxAgentPullRequest+1)
	for i := range many {
		many[i] = fmt.Sprintf("https://github.com/o/r/pull/%d", i+2)
	}
	for name, prs := range map[string][]string{"another forge": {"https://gitlab.com/o/r/-/merge_requests/1"}, "too many": many, "too many with the one before": many[1:]} {
		t.Run(name, func(t *testing.T) {
			a := newWorkAgent(t)
			a.report(reportProgressArgs{Done: 1, Total: 1, PullRequests: []string{testPR}})
			if a.try(reportProgressArgs{Done: 2, Total: 2, PullRequests: prs}) == nil {
				t.Fatal("taken")
			}
			a.become("merged")
			if protocol.WorkSettled(a.info()) {
				t.Errorf("can be deleted: %v", a.info().GetAgentWork())
			}
			a.report(reportProgressArgs{Done: 2, Total: 2, PullRequests: []string{testPR}})
			a.become("merged")
			if !protocol.WorkSettled(a.info()) {
				t.Errorf("still held back: %v", a.info().GetAgentWork())
			}
		})
	}
	a := newWorkAgent(t)
	a.report(reportProgressArgs{Done: 2, Total: 2, CanClose: true})
	if a.try(reportProgressArgs{Done: 2, Total: 2, PullRequests: many}) == nil {
		t.Fatal("taken")
	}
	if protocol.WorkSettled(a.info()) {
		t.Errorf("as said before: can be deleted: %v", a.info().GetAgentWork())
	}
}

// The pull requests an agent tells of are followed until they are settled,
// and a new job leaves behind only those that are.
func TestAnAgentsPullRequestsAreFollowed(t *testing.T) {
	d, sess := projectMCPDaemon(t)
	client := projectMCPClient(t, d, sess)
	id := sess.ID()
	if !d.storeSessions().HasRecord(id) {
		d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
			records[id] = &sessionstore.Record{ID: id}
			return true
		})
	}
	const one, two = "https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"
	report := func(in reportProgressArgs) {
		t.Helper()
		callProjectTool[reportProgressResult](t, client, toolReportProgress, in)
	}
	work := func() (states []string, settled bool) {
		t.Helper()
		for _, info := range d.listSessions() {
			if info.GetId() == id {
				for _, pr := range info.GetAgentWork().GetPullRequests() {
					states = append(states, pr.GetUrl()+" "+pr.GetState())
				}
				return states, protocol.WorkSettled(info)
			}
		}
		t.Fatal("the session is not listed")
		return nil, false
	}
	expect := func(when string, wantSettled bool, want ...string) {
		t.Helper()
		if got, settled := work(); !slices.Equal(got, want) || settled != wantSettled {
			t.Fatalf("%s: %q, settled %v; want %q, %v", when, got, settled, want, wantSettled)
		}
	}
	says := map[string]string{one: "open", two: "open"}
	var asked []string
	read := func() {
		asked = nil
		_ = d.readPullRequests(t.Context(), openPullRequests, func(_ context.Context, url string) (string, error) {
			asked = append(asked, url)
			if says[url] == "" {
				return "", errors.New("no answer")
			}
			return says[url], nil
		})
	}

	report(reportProgressArgs{Done: 1, Total: 2, PullRequests: []string{one + "/files", two}})
	expect("told", false, one+" ", two+" ")
	says[one] = "merged"
	read()
	expect("one merged", false, one+" merged", two+" open")
	says[two] = ""
	read()
	if !slices.Equal(asked, []string{two}) {
		t.Fatalf("asked for %q, want only the one not settled", asked)
	}
	expect("no answer", false, one+" merged", two+" open")
	report(reportProgressArgs{Done: 0, Total: 2})
	expect("another job", false, two+" open")
	report(reportProgressArgs{Done: 2, Total: 2, CanClose: true})
	expect("said to close with one open", false, two+" open")
	says[two] = "closed"
	read()
	expect("closed", true, two+" closed")
	report(reportProgressArgs{Done: 0, Total: 1})
	expect("a job without one", false)
	report(reportProgressArgs{Done: 1, Total: 1, CanClose: true})
	expect("said to close", true)

	for _, bad := range []reportProgressArgs{{Done: 0, Total: 1, CanClose: true}, {Done: 1, Total: 1, PullRequests: []string{"https://example.com/o/r/pull/1"}}} {
		res, err := client.CallTool(t.Context(), &sdk.CallToolParams{Name: toolReportProgress, Arguments: bad})
		if err == nil && !res.IsError {
			t.Errorf("%+v was taken", bad)
		}
	}
	expect("after refused reports", false)
}

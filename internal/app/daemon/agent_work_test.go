package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// workAgent is a session's agent that tells of its work.
type workAgent struct {
	t      *testing.T
	d      *Daemon
	sess   *session.Session
	client *sdk.ClientSession
}

func newWorkAgent(t *testing.T) workAgent {
	t.Helper()
	d, sess := projectMCPDaemon(t)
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

func (a workAgent) info() *protocol.SessionInfo {
	a.t.Helper()
	for _, s := range a.d.listSessions() {
		if s.GetId() == a.sess.ID() {
			return s
		}
	}
	a.t.Fatal("the session is not listed")
	return nil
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
		d.readPullRequests(t.Context(), func(_ context.Context, url string) (string, error) {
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
	expect("after refused reports", true)
}

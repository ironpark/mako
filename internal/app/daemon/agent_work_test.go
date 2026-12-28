package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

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
	forge := map[string]string{one: "open", two: "open"}
	var asked []string
	read := func() {
		asked = nil
		d.readPullRequests(t.Context(), func(_ context.Context, url string) (string, error) {
			asked = append(asked, url)
			if forge[url] == "" {
				return "", errors.New("no answer")
			}
			return forge[url], nil
		})
	}

	report(reportProgressArgs{Done: 1, Total: 2, PullRequests: []string{one + "/files", two}})
	expect("told", false, one+" ", two+" ")
	forge[one] = "merged"
	read()
	expect("one merged", false, one+" merged", two+" open")
	forge[two] = ""
	read()
	if !slices.Equal(asked, []string{two}) {
		t.Fatalf("asked for %q, want only the one not settled", asked)
	}
	expect("no answer", false, one+" merged", two+" open")
	report(reportProgressArgs{Done: 0, Total: 2})
	expect("another job", false, two+" open")
	report(reportProgressArgs{Done: 2, Total: 2, CanClose: true})
	expect("said to close with one open", false, two+" open")
	forge[two] = "closed"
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

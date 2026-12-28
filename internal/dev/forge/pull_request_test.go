package forge

import (
	"errors"
	"net/http"
	"testing"

	"github.com/ironpark/mako/internal/dev/gitops"
)

// Only GitHub refusing any request, or not reached, is an error of its own:
// it tells of the pull request itself otherwise.
func TestPullRequestStateTellsWhoseFaultItIs(t *testing.T) {
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })
	saved := hostClient.Transport
	t.Cleanup(func() { hostClient.Transport = saved })
	failing := func(kind string) map[string]any {
		return map[string]any{"data": map[string]any{"repository": nil}, "errors": []any{map[string]any{"type": kind, "message": "no"}}}
	}
	for name, c := range map[string]struct {
		answer          map[string]any
		state           string
		unknown, unread bool
	}{
		"merged":     {answer: map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"state": "MERGED"}}}}, state: "merged"},
		"not found":  {answer: failing("NOT_FOUND"), unknown: true},
		"forbidden":  {answer: failing("FORBIDDEN"), unread: true},
		"rate limit": {answer: failing("RATE_LIMITED")},
	} {
		hostClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) { return jsonResponse(r, c.answer) })
		state, err := PullRequestState(t.Context(), "https://github.com/o/r/pull/1")
		if state != c.state || (err == nil) != (c.state != "") || errors.Is(err, ErrNoPullRequest) != c.unknown || errors.Is(err, ErrPullRequestUnread) != c.unread {
			t.Errorf("%s: %q, %v", name, state, err)
		}
	}
}

func TestPullRequestURL(t *testing.T) {
	const want = "https://github.com/ironpark/mako/pull/344"
	for _, address := range []string{want, want + "/", want + "/files", want + "?w=1#discussion_r1", " https://GitHub.com/ironpark/mako/pull/344 "} {
		if got, err := PullRequestURL(address); err != nil || got != want {
			t.Errorf("%q: %q, %v", address, got, err)
		}
	}
	for _, address := range []string{
		"", "344", "http://github.com/o/r/pull/1", "https://github.com.evil.dev/o/r/pull/1", "https://evil.dev/github.com/o/r/pull/1",
		"https://github.com/o/r/issues/1", "https://github.com/o/r/pull/0", "https://github.com/o/r/pull/-1", "https://github.com/o/r/pull/x", "https://github.com/o/r/pull", "https://github.com//r/pull/1",
	} {
		if got, err := PullRequestURL(address); err == nil {
			t.Errorf("%q was taken as %q", address, got)
		}
	}
}

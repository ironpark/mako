package forge

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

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
	type failure = map[string]any
	failing := func(failures ...any) map[string]any {
		return map[string]any{"data": map[string]any{"repository": nil}, "errors": failures}
	}
	noNumber := failure{"type": "NOT_FOUND", "path": []any{"repository", "pullRequest"}, "message": "Could not resolve to a PullRequest with the number of 1."}
	noRepository := failure{"type": "NOT_FOUND", "path": []any{"repository"}, "message": "Could not resolve to a Repository with the name 'o/r'."}
	for name, c := range map[string]struct {
		answer          map[string]any
		state           string
		unknown, unread bool
	}{
		"merged":                     {answer: map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"state": "MERGED"}}}}, state: "merged"},
		"no such number":             {answer: failing(noNumber), unknown: true},
		"repository not shown":       {answer: failing(noRepository), unread: true},
		"not said what is not found": {answer: failing(failure{"type": "NOT_FOUND", "message": "no"}), unread: true},
		"forbidden":                  {answer: failing(failure{"type": "FORBIDDEN", "message": "no"}), unread: true},
		"forbidden, so not found":    {answer: failing(noNumber, failure{"type": "FORBIDDEN", "message": "no"}), unread: true},
		"no answer for it":           {answer: map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": nil}}}, unread: true},
		"a state not known":          {answer: map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"state": "DRAFTED"}}}}, unread: true},
		"failed on it":               {answer: failing(failure{"type": "INTERNAL", "path": []any{"repository", "pullRequest"}, "message": "no"}), unread: true},
		"failed altogether":          {answer: failing(failure{"type": "INTERNAL", "message": "no"})},
		"rate limit":                 {answer: failing(failure{"type": "RATE_LIMITED", "message": "no"})},
		"rate limit, and not found":  {answer: failing(noNumber, failure{"type": "RATE_LIMITED", "message": "no"})},
	} {
		hostClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) { return jsonResponse(r, c.answer) })
		state, err := PullRequestState(t.Context(), "https://github.com/o/r/pull/1")
		if state != c.state || (err == nil) != (c.state != "") || errors.Is(err, ErrNoPullRequest) != c.unknown || errors.Is(err, ErrPullRequestUnread) != c.unread {
			t.Errorf("%s: %q, %v", name, state, err)
		}
	}
}

// GitHub giving up on one request is told apart from it refusing any.
func TestPullRequestStateTellsWhatWasTooSlow(t *testing.T) {
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })
	saved := hostClient.Transport
	t.Cleanup(func() { hostClient.Transport = saved })
	for status, want := range map[int]bool{http.StatusBadGateway: true, http.StatusGatewayTimeout: true, http.StatusForbidden: false, http.StatusServiceUnavailable: false} {
		hostClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			res, err := jsonResponse(r, map[string]any{"message": "no"})
			if res != nil {
				res.StatusCode, res.Status = status, http.StatusText(status)
			}
			return res, err
		})
		if _, err := PullRequestState(t.Context(), "https://github.com/o/r/pull/1"); err == nil || errors.Is(err, ErrTooSlow) != want {
			t.Errorf("%d: %v, want too slow %v", status, err, want)
		}
	}
}

func TestPullRequestURL(t *testing.T) {
	t.Parallel()
	const want = "https://github.com/ironpark/mako/pull/344"
	for _, address := range []string{want, want + "/", want + "/files", want + "?w=1#discussion_r1", " https://GitHub.com/ironpark/mako/pull/344 ", "https://github.com/IronPark/Mako/pull/344"} {
		if got, err := PullRequestURL(address); err != nil || got != want {
			t.Errorf("%q: %q, %v", address, got, err)
		}
	}
	for _, address := range []string{
		"https://github.com/some-one_corp/a.b_c-1/pull/1", "https://github.com/" + strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100) + "/pull/1",
	} {
		if got, err := PullRequestURL(address); err != nil || got != address {
			t.Errorf("%q: %q, %v", address, got, err)
		}
	}
	for _, address := range []string{
		"", "344", "http://github.com/o/r/pull/1", "https://github.com.evil.dev/o/r/pull/1", "https://evil.dev/github.com/o/r/pull/1",
		"https://github.com/o/r/issues/1", "https://github.com/o/r/pull/0", "https://github.com/o/r/pull/-1", "https://github.com/o/r/pull/x", "https://github.com/o/r/pull", "https://github.com//r/pull/1",
		"https://github.com/o/%FF/pull/1", "https://github.com/a%3Fb/r/pull/1", "https://github.com/o/a%23b/pull/1", "https://github.com/o/r%0A/pull/1", "https://github.com/저/r/pull/1",
		"https://github.com/o/../pull/1", "https://github.com/o/./pull/1", "https://github.com/o.o/r/pull/1",
		"https://github.com/o/r/pull/1/../2", "https://github.com/o/r/pull/1/..", "https://github.com/o/r/pull/1/./files", "https://github.com/o/r/pull/1/%2e%2E/2", "https://github.com/o/r/pull/1/files%2F..%2f..%2F2", "https://github.com/o/r/pull/1/%2e",
		`https://github.com/o/r/pull/1/..\2`, `https://github.com/o/r/pull/1\..\2`, "https://github.com/o/r/pull/1/..%5C2",
		"https://github.com/" + strings.Repeat("o", 40) + "/r/pull/1", "https://github.com/o/" + strings.Repeat("r", 101) + "/pull/1",
	} {
		if got, err := PullRequestURL(address); err == nil {
			t.Errorf("%q was taken as %q", address, got)
		}
	}
}

// An address that is taken is kept, sent and read again as it is: it is text,
// of a bounded length, and stands for itself.
func FuzzPullRequestURL(f *testing.F) {
	for _, address := range []string{
		"https://github.com/ironpark/mako/pull/344/files?w=1#r1", "https://github.com/o/%FF/pull/1", "https://github.com/a%3Fb/r/pull/1",
		"https://github.com/o/r%2Fpull/1", "https://github.com/o/../pull/1", "https://github.com/o/r/pull/+1", " https://GitHub.com/O/R/pull/007 ",
	} {
		f.Add(address)
	}
	f.Fuzz(func(t *testing.T, address string) {
		url, err := PullRequestURL(address)
		if err != nil {
			return
		}
		if again, err := PullRequestURL(url); err != nil || again != url {
			t.Errorf("%q was taken as %q, which is taken as %q, %v", address, url, again, err)
		}
		if !utf8.ValidString(url) || len(url) > 200 {
			t.Errorf("%q was taken as %q", address, url)
		}
	})
}

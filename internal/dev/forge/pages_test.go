package forge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// paged answers a page of n items made by item, no more than size of them
// whatever the request asks for, as a forge does, and says in headers where
// the list ends: by "link" as GitHub does, which says nothing of a list on one
// page, by "total", or not at all.
func paged(r *http.Request, n, size int, headers string, item func(int) any, wrap func([]any) any) (*http.Response, error) {
	q := r.URL.Query()
	if asked, err := strconv.Atoi(q.Get("limit") + q.Get("per_page")); err == nil {
		size = min(size, asked)
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	items := []any{}
	for i := (page - 1) * size; i < min(page*size, n); i++ {
		items = append(items, item(i))
	}
	var doc any = items
	if wrap != nil {
		doc = wrap(items)
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	resp, err := answer(http.StatusOK, string(body))
	switch {
	case headers == "total":
		resp.Header.Set("X-Total-Count", strconv.Itoa(n))
	case headers == "link" && page*size < n:
		resp.Header.Set("Link", fmt.Sprintf(`<https://forge.test/?page=%d>; rel="next"`, page+1))
	case headers == "link" && page > 1:
		resp.Header.Set("Link", `<https://forge.test/?page=1>; rel="first"`)
	}
	return resp, err
}

func giteaOn(t *testing.T, host string) *gitea {
	t.Helper()
	tokens.m[host] = kept{value: "t", until: time.Now().Add(time.Hour)}
	t.Cleanup(func() { delete(tokens.m, host) })
	return &gitea{flavor: "gitea", host: host, owner: "o", repo: "r"}
}

// A Gitea that gives fewer items a page than asked for is read to the end of
// its lists, however it says where that is.
func TestGiteaListsAreReadToTheirEnd(t *testing.T) {
	const n = 130
	for _, tc := range []struct {
		headers  string
		size     int
		requests int // of the labels, one more to find the end when it is not said
	}{{"link", 50, 3}, {"total", 50, 3}, {"", 50, 4}, {"total", 20, 7}} {
		t.Run(fmt.Sprintf("%s by %d", tc.headers, tc.size), func(t *testing.T) {
			var reqMu sync.Mutex
			requests := map[string]int{}
			swapHostClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/o/r")
				reqMu.Lock()
				requests[path]++
				reqMu.Unlock()
				switch path {
				case "/labels":
					return paged(r, n, tc.size, tc.headers, func(i int) any { return map[string]any{"id": i, "name": fmt.Sprintf("l%d", i)} }, nil)
				case "/pulls/7/files":
					return paged(r, n, tc.size, tc.headers, func(i int) any { return map[string]any{"filename": fmt.Sprintf("f%d", i)} }, nil)
				case "/pulls/7/reviews":
					return paged(r, n, tc.size, tc.headers, func(i int) any {
						return map[string]any{"id": i, "body": "ok", "state": "COMMENT", "submitted_at": "2026-12-01T00:00:00Z"}
					}, nil)
				case "/commits/abc/status":
					return paged(r, n, tc.size, tc.headers, func(i int) any {
						return map[string]any{"context": fmt.Sprintf("c%d", i), "status": map[bool]string{true: "failure", false: "success"}[i == n-1]}
					}, func(l []any) any { return map[string]any{"statuses": l} })
				case "/actions/tasks":
					return paged(r, n, tc.size, tc.headers, func(i int) any { return map[string]any{"id": i} }, func(l []any) any { return map[string]any{"workflow_runs": l} })
				case "/pulls/7":
					return answer(http.StatusOK, `{"number":7,"state":"open","head":{"ref":"b","sha":"abc"}}`)
				}
				return answer(http.StatusOK, "[]")
			}))
			g := giteaOn(t, "pages.kept.example")

			ids, err := g.resolveLabelIDs(t.Context(), []string{"l129", "L60"})
			if err != nil || len(ids) != 2 || ids[0] != 129 || ids[1] != 60 {
				t.Errorf("labels %v, %v", ids, err)
			}
			reqMu.Lock()
			got := requests["/labels"]
			reqMu.Unlock()
			if got != tc.requests {
				t.Errorf("%d requests of the labels, want %d", got, tc.requests)
			}
			d, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgePR, Number: 7})
			if err != nil {
				t.Fatal(err)
			}
			if f := d.GetFiles(); len(f) != n || f[n-1].GetPath() != "f129" {
				t.Errorf("%d files", len(f))
			}
			if len(d.GetComments()) != n {
				t.Errorf("%d reviews", len(d.GetComments()))
			}
			if len(d.GetChecks()) != n || d.GetItem().GetChecks() != "failure" {
				t.Errorf("%d checks, %s in all", len(d.GetChecks()), d.GetItem().GetChecks())
			}
			for asked, want := range map[int64]int{120: 120, 20: 20, 0: 50} {
				items, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgeRuns, Max: asked})
				if err != nil || len(items.GetItems()) != want {
					t.Errorf("%d runs of %d asked for, %v", len(items.GetItems()), asked, err)
				}
			}
		})
	}
}

// What never ends is not read for ever: a list given anew at each page only
// once, and one that always has a next page to a bound.
func TestAListWithoutAnEndIsBounded(t *testing.T) {
	requests := 0
	whole := true
	swapHostClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		page := r.URL.Query().Get("page")
		if whole {
			page = "1"
		}
		return answer(http.StatusOK, `[{"id":1,"name":"l`+page+`"}]`)
	}))
	g := giteaOn(t, "endless.kept.example")
	if l, err := giteaList[[]gLabel](t.Context(), g, "/labels", giteaMaxItems); err != nil || len(l) != 1 || requests != 2 {
		t.Errorf("a list of no pages: %d items, %v, in %d requests", len(l), err, requests)
	}
	whole, requests = false, 0
	if l, err := giteaList[[]gLabel](t.Context(), g, "/labels", giteaMaxItems); err != nil || len(l) != maxPages || requests != maxPages {
		t.Errorf("an endless list: %d items, %v, in %d requests", len(l), err, requests)
	}
}

// GitHub's lists are read on as its Link header says: a run's jobs past the
// first page, and releases past a page it left some out of.
func TestGitHubListsFollowTheLink(t *testing.T) {
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Password: "t"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })
	var branches []string
	swapHostClient(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		id := func(i int) any { return map[string]any{"id": i, "name": fmt.Sprintf("n%d", i)} }
		switch r.URL.Path {
		case "/repos/o/r/actions/runs/5/jobs":
			return paged(r, 250, 100, "link", id, func(l []any) any { return map[string]any{"jobs": l} })
		case "/repos/o/r/actions/runs":
			branches = append(branches, r.URL.Query().Get("branch"))
			return paged(r, 40, 100, "link", id, func(l []any) any { return map[string]any{"workflow_runs": l} })
		case "/repos/o/r/releases":
			return paged(r, 70, 30, "link", id, nil)
		case "/repos/o/r/actions/runs/5":
			return answer(http.StatusOK, `{"id":5}`)
		}
		return answer(http.StatusNotFound, "{}")
	}))
	g := &github{owner: "o", repo: "r"}
	if d, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgeRuns, Number: 5}); err != nil || len(d.GetChecks()) != 250 {
		t.Errorf("%d jobs, %v", len(d.GetChecks()), err)
	}
	if l, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgeRelease, Max: 60}); err != nil || len(l.GetItems()) != 60 {
		t.Errorf("%d releases, %v", len(l.GetItems()), err)
	}
	l, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgeRuns, Branch: "a&b", Max: 200})
	if err != nil || len(l.GetItems()) != 40 {
		t.Errorf("%d runs, %v", len(l.GetItems()), err)
	}
	if len(branches) != 1 || branches[0] != "a&b" {
		t.Errorf("asked for the runs of %q", branches)
	}
}

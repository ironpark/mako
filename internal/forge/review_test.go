package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/gitstat"
	"github.com/ironpark/mako/internal/protocol"
)

// fakeGraphQL answers GitHub's GraphQL API with answer, keeping each query
// and its variables.
type fakeGraphQL struct {
	mu     sync.Mutex
	asked  []string
	vars   []map[string]any
	answer func(query string) string
}

func (f *fakeGraphQL) RoundTrip(r *http.Request) (*http.Response, error) {
	var q struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&q)
	f.mu.Lock()
	f.asked = append(f.asked, q.Query)
	f.vars = append(f.vars, q.Variables)
	f.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(f.answer(q.Query))), Request: r}, nil
}

func useGitHub(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	if err := gitstat.SetHTTPSCredential("https://"+githubHost, gitstat.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitstat.ClearHTTPSCredential("https://" + githubHost) })
	saved := hostClient.Transport
	hostClient.Transport = rt
	t.Cleanup(func() { hostClient.Transport = saved })
}

// TestGitHubMarksFilesViewed marks files viewed, and not, as GitHub's box
// does, in one mutation of each path's on the pull request read first.
func TestGitHubMarksFilesViewed(t *testing.T) {
	api := &fakeGraphQL{answer: func(q string) string {
		if strings.HasPrefix(strings.TrimSpace(q), "mutation") {
			return `{"data":{"m0":{"clientMutationId":null},"m1":{"clientMutationId":null}}}`
		}
		return `{"data":{"repository":{"pullRequest":{"id":"PR_kw"}}}}`
	}}
	useGitHub(t, api)
	g := &github{owner: "o", repo: "r"}
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpViewed, Number: 7, Paths: []string{"a.go", "dir/b.go"}}); err != nil {
		t.Fatal(err)
	}
	if len(api.asked) != 2 {
		t.Fatalf("asked %d times, want the pull request's ID and then the mutation", len(api.asked))
	}
	m, vars := api.asked[1], api.vars[1]
	if strings.Count(m, "markFileAsViewed(") != 2 || strings.Contains(m, "unmark") {
		t.Fatalf("mutation %q", m)
	}
	if vars["id"] != "PR_kw" || vars["p0"] != "a.go" || vars["p1"] != "dir/b.go" {
		t.Fatalf("variables %v", vars)
	}
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpUnviewed, Number: 7, Paths: []string{"a.go"}}); err != nil {
		t.Fatal(err)
	}
	if m := api.asked[3]; strings.Count(m, "unmarkFileAsViewed(") != 1 {
		t.Fatalf("mutation %q", m)
	}
}

// TestGitHubViewSaysWhatWasViewed reads each file's viewed state with the
// pull request.
func TestGitHubViewSaysWhatWasViewed(t *testing.T) {
	api := &fakeGraphQL{answer: func(q string) string {
		if !strings.Contains(q, "repository") {
			return `{"data":{"viewer":{"login":"me"}}}`
		}
		if !strings.Contains(q, "item:") {
			return `[]`
		}
		return `{"data":{"repository":{"item":{"number":7,"title":"T","state":"OPEN","headRefName":"fix","baseRefName":"main",
			"files":{"nodes":[
				{"path":"a.go","additions":1,"deletions":0,"changeType":"MODIFIED","viewerViewedState":"VIEWED"},
				{"path":"b.go","additions":2,"deletions":1,"changeType":"MODIFIED","viewerViewedState":"DISMISSED"}
			]}}}}}`
	}}
	useGitHub(t, &restOrGraphQL{graphql: api})
	g := &github{owner: "o", repo: "r"}
	d, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgePR, Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(api.asked, func(q string) bool { return strings.Contains(q, "viewerViewedState") }) {
		t.Fatal("the files were not asked for their viewed state")
	}
	got := map[string]string{}
	for _, f := range d.GetFiles() {
		got[f.GetPath()] = f.GetViewed()
	}
	if got["a.go"] != "VIEWED" || got["b.go"] != "DISMISSED" {
		t.Fatalf("viewed %v", got)
	}
}

// restOrGraphQL answers GraphQL with graphql, and the REST API's line
// comments with none.
type restOrGraphQL struct{ graphql *fakeGraphQL }

func (f *restOrGraphQL) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/graphql" {
		return f.graphql.RoundTrip(r)
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`[]`)), Request: r}, nil
}

// fakeStack is a forge of pull requests by number, which merges and moves
// them as asked, refusing a merge refuse times first.
type fakeStack struct {
	prs    map[int64]*protocol.ForgeItem
	ran    []string
	refuse map[int64]int
}

func (f *fakeStack) name() string { return "fake" }
func (f *fakeStack) ops() []string {
	return []string{protocol.ForgeOpBase, protocol.ForgeOpMerge, protocol.ForgeOpMergeStack}
}
func (f *fakeStack) list(context.Context, *protocol.ForgeList) (*protocol.ForgeItems, error) {
	return nil, nil
}
func (f *fakeStack) openPR(context.Context, string, string, string, string, string, bool) (string, error) {
	return "", nil
}
func (f *fakeStack) diff(context.Context, string, int64) (string, error) { return "", nil }

func (f *fakeStack) view(_ context.Context, r *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	it, ok := f.prs[r.GetNumber()]
	if !ok {
		return nil, fmt.Errorf("no pull request %d", r.GetNumber())
	}
	return &protocol.ForgeDetail{Item: &protocol.ForgeItem{Number: it.GetNumber(), Base: it.GetBase(), State: it.GetState()}}, nil
}

func (f *fakeStack) run(_ context.Context, r *protocol.ForgeRun) (string, error) {
	n := r.GetNumber()
	it := f.prs[n]
	switch r.GetOp() {
	case protocol.ForgeOpBase:
		f.ran = append(f.ran, fmt.Sprintf("base #%d %s", n, r.GetBase()))
		it.Base = r.GetBase()
	case protocol.ForgeOpMerge:
		if f.refuse[n] > 0 {
			f.refuse[n]--
			f.ran = append(f.ran, fmt.Sprintf("refused #%d", n))
			return "", errors.New("not mergeable yet")
		}
		f.ran = append(f.ran, fmt.Sprintf("merge #%d %s", n, r.GetMethod()))
		it.State = "MERGED"
	}
	return "", nil
}

func TestMergeStackMovesEachOntoTheBaseFirst(t *testing.T) {
	stackSettle = time.Millisecond
	t.Cleanup(func() { stackSettle = 3 * time.Second })
	f := &fakeStack{
		prs: map[int64]*protocol.ForgeItem{
			1: {Number: 1, Base: "main", State: "OPEN"},
			2: {Number: 2, Base: "a", State: "OPEN"},
			3: {Number: 3, Base: "b", State: "OPEN"},
		},
		refuse: map[int64]int{3: 1}, // just moved: the forge sees to it first
	}
	out, err := mergeStack(t.Context(), f, &protocol.ForgeRun{Op: protocol.ForgeOpMergeStack, Numbers: []int64{1, 2, 3}, Method: "squash"})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []string{"merge #1 squash", "base #2 main", "merge #2 squash", "base #3 main", "refused #3", "merge #3 squash"}
	if !slices.Equal(f.ran, want) {
		t.Fatalf("ran %q\nwant %q", f.ran, want)
	}
	if !strings.Contains(out, "Merged #3 into main.") {
		t.Fatalf("output %q", out)
	}

	// Merged already: passed over. One the forge will not merge: stopped at.
	f = &fakeStack{
		prs: map[int64]*protocol.ForgeItem{
			1: {Number: 1, Base: "main", State: "MERGED"},
			2: {Number: 2, Base: "a", State: "OPEN"},
			3: {Number: 3, Base: "b", State: "OPEN"},
		},
		refuse: map[int64]int{2: 99},
	}
	out, err = mergeStack(t.Context(), f, &protocol.ForgeRun{Op: protocol.ForgeOpMergeStack, Numbers: []int64{1, 2, 3}, Method: "merge"})
	if err == nil || !strings.Contains(err.Error(), "#2") {
		t.Fatalf("merged past a refusal: %v", err)
	}
	if !strings.Contains(out, "#1 was merged already.") || slices.Contains(f.ran, "base #3 main") {
		t.Fatalf("output %q, ran %q", out, f.ran)
	}

	for _, r := range []*protocol.ForgeRun{
		{Numbers: []int64{1, 1}, Method: "merge"},
		{Numbers: []int64{1}, Method: "octopus"},
		{Method: "merge"},
	} {
		if _, err := mergeStack(t.Context(), f, r); err == nil {
			t.Errorf("merged %v by %q", r.GetNumbers(), r.GetMethod())
		}
	}
}

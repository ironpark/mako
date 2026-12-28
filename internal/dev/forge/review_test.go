package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })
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
// them as asked, refusing a merge refuse times first, and only queueing
// those in queue.
type fakeStack struct {
	prs    map[int64]*protocol.ForgeItem
	ran    []string
	refuse map[int64]int
	queue  map[int64]bool
	merged []string // the heads each merge was asked to be of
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
	return &protocol.ForgeDetail{Item: &protocol.ForgeItem{Number: it.GetNumber(), Head: it.GetHead(), HeadOid: it.GetHeadOid(), Base: it.GetBase(), State: it.GetState()}}, nil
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
		f.merged = append(f.merged, strings.Join(r.GetHeads(), ","))
		if f.queue[n] {
			f.ran = append(f.ran, fmt.Sprintf("queued #%d", n))
			return mergeQueued, nil
		}
		f.ran = append(f.ran, fmt.Sprintf("merge #%d %s", n, r.GetMethod()))
		it.State = "MERGED"
	}
	return "", nil
}

// stack3 is a stack of #1 on main, #2 on a and #3 on b, open.
func stack3() map[int64]*protocol.ForgeItem {
	return map[int64]*protocol.ForgeItem{
		1: {Number: 1, Head: "a", HeadOid: "aaaaaaaa11", Base: "main", State: "OPEN"},
		2: {Number: 2, Head: "b", HeadOid: "bbbbbbbb22", Base: "a", State: "OPEN"},
		3: {Number: 3, Head: "c", HeadOid: "cccccccc33", Base: "b", State: "OPEN"},
	}
}

func stackMerge(nums ...int64) *protocol.ForgeRun {
	heads := map[int64]string{1: "aaaaaaaa11", 2: "bbbbbbbb22", 3: "cccccccc33"}
	r := &protocol.ForgeRun{Op: protocol.ForgeOpMergeStack, Numbers: nums, Method: "merge", Base: "main"}
	for _, n := range nums {
		r.Heads = append(r.Heads, heads[n])
	}
	return r
}

func TestMergeStackMovesEachOntoTheBaseFirst(t *testing.T) {
	stackSettle = time.Millisecond
	t.Cleanup(func() { stackSettle = 3 * time.Second })
	f := &fakeStack{prs: stack3(), refuse: map[int64]int{3: 1}} // just moved: the forge sees to it first
	out, err := mergeStack(t.Context(), f, stackMerge(1, 2, 3))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []string{"merge #1 merge", "base #2 main", "merge #2 merge", "base #3 main", "refused #3", "merge #3 merge"}
	if !slices.Equal(f.ran, want) {
		t.Fatalf("ran %q\nwant %q", f.ran, want)
	}
	if !strings.Contains(out, "Merged #3 into main.") {
		t.Fatalf("output %q", out)
	}
	if !slices.Equal(f.merged, []string{"aaaaaaaa11", "bbbbbbbb22", "cccccccc33"}) {
		t.Fatalf("merges were not of the heads confirmed: %q", f.merged)
	}

	// Merged already: passed over. One the forge will not merge: stopped
	// at, the error saying what was done before.
	f = &fakeStack{prs: stack3(), refuse: map[int64]int{2: 99}}
	f.prs[1].State = "MERGED"
	out, err = mergeStack(t.Context(), f, stackMerge(1, 2, 3))
	if err == nil || !strings.Contains(err.Error(), "#2") {
		t.Fatalf("merged past a refusal: %v", err)
	}
	if !strings.Contains(out, "#1 was merged already.") || !strings.Contains(err.Error(), "Moved #2 onto main.") || slices.Contains(f.ran, "base #3 main") {
		t.Fatalf("output %q, error %v, ran %q", out, err, f.ran)
	}

	for _, r := range []*protocol.ForgeRun{
		{Numbers: []int64{1, 1}, Method: "merge", Base: "main", Heads: []string{"aaaaaaaa11", "aaaaaaaa11"}},
		{Numbers: []int64{1}, Method: "octopus", Base: "main", Heads: []string{"aaaaaaaa11"}},
		{Method: "merge", Base: "main"},
		{Numbers: []int64{1}, Method: "merge", Heads: []string{"aaaaaaaa11"}},
		{Numbers: []int64{1}, Method: "merge", Base: "main"},
		{Numbers: []int64{1}, Method: "merge", Base: "main", Heads: []string{"--x"}},
	} {
		if _, err := mergeStack(t.Context(), &fakeStack{prs: stack3()}, r); err == nil {
			t.Errorf("merged %v by %q", r.GetNumbers(), r.GetMethod())
		}
	}
}

// TestMergeStackMergesAsConfirmed refuses a stack of more than one by
// squash or rebase, and one changed since it was confirmed, before it
// changes anything; and stops at a merge only queued.
func TestMergeStackMergesAsConfirmed(t *testing.T) {
	stackSettle = time.Millisecond
	t.Cleanup(func() { stackSettle = 3 * time.Second })
	for _, method := range []string{"squash", "rebase"} {
		r := stackMerge(1, 2)
		r.Method = method
		f := &fakeStack{prs: stack3()}
		if _, err := mergeStack(t.Context(), f, r); err == nil || len(f.ran) > 0 {
			t.Errorf("merged a stack by %s: %v %q", method, err, f.ran)
		}
	}
	r := stackMerge(1)
	r.Method = "squash"
	if _, err := mergeStack(t.Context(), &fakeStack{prs: stack3()}, r); err != nil {
		t.Errorf("a stack of one is not squashed: %v", err)
	}

	for name, change := range map[string]func(map[int64]*protocol.ForgeItem){
		"a push to #3":             func(p map[int64]*protocol.ForgeItem) { p[3].HeadOid = "dddddddd44" },
		"#1 moved onto release":    func(p map[int64]*protocol.ForgeItem) { p[1].Base = "release" },
		"#3 moved to a stack else": func(p map[int64]*protocol.ForgeItem) { p[3].Base = "x" },
		"#2 closed":                func(p map[int64]*protocol.ForgeItem) { p[2].State = "CLOSED" },
	} {
		f := &fakeStack{prs: stack3()}
		change(f.prs)
		if _, err := mergeStack(t.Context(), f, stackMerge(1, 2, 3)); err == nil || len(f.ran) > 0 {
			t.Errorf("%s: merged %q (%v)", name, f.ran, err)
		}
	}

	f := &fakeStack{prs: stack3(), queue: map[int64]bool{1: true}}
	_, err := mergeStack(t.Context(), f, stackMerge(1, 2, 3))
	if err == nil || !strings.Contains(err.Error(), "queued") || slices.Contains(f.ran, "base #2 main") {
		t.Fatalf("went on past a merge only queued: %v %q", err, f.ran)
	}
}

// TestRemoteNameIsTheForgesRepository names the remote a fork's upstream
// pull requests are of, not origin.
func TestRemoteNameIsTheForgesRepository(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:me/app.git"},
		{"remote", "add", "upstream", "https://github.com/up/app.git"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	g := gitHubOf(root)
	if g == nil || g.full() != "up/app" {
		t.Fatalf("the repository is %+v", g)
	}
	if got := remoteName(g, root); got != "upstream" {
		t.Fatalf("remote %q, want upstream", got)
	}
	if got := remoteName(&github{owner: "else", repo: "where"}, root); got != "" {
		t.Fatalf("remote %q of a repository no remote fetches", got)
	}
}

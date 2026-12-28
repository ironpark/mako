package forge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestNormalizeLabelColor(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"D73A4A":    "d73a4a",
		"#0075ca":   "0075ca",
		"  #ABCDEF": "abcdef",
		"000000":    "000000",
		"fff":       "",
		"#12345g":   "",
		"not-hex":   "",
		"":          "",
	} {
		if got := normalizeLabelColor(in); got != want {
			t.Errorf("normalizeLabelColor(%q) = %q, want %q", in, got, want)
		}
	}
}

type opsMetaRoundTrip func(*http.Request) (*http.Response, error)

func (fn opsMetaRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func opsMetaJSONResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func TestGitHubMetadataAndNewOperations(t *testing.T) {
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })

	var (
		mu             sync.Mutex
		issuesEnabled  = true
		gqlMutations   []string
		issueCreateReq map[string]any
		prPatchReq     map[string]any
		labelPutReq    map[string]any
		labelPutCalls  int
	)

	saved := hostClient.Transport
	hostClient.Transport = opsMetaRoundTrip(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/graphql":
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case strings.Contains(req.Query, "convertPullRequestToDraft"):
				gqlMutations = append(gqlMutations, "draft:"+req.Variables["id"].(string))
				return opsMetaJSONResponse(r, http.StatusOK, `{"data":{"convertPullRequestToDraft":{"pullRequest":{"isDraft":true}}}}`), nil
			case strings.Contains(req.Query, "markPullRequestReadyForReview"):
				gqlMutations = append(gqlMutations, "ready:"+req.Variables["id"].(string))
				return opsMetaJSONResponse(r, http.StatusOK, `{"data":{"markPullRequestReadyForReview":{"pullRequest":{"isDraft":false}}}}`), nil
			case strings.Contains(req.Query, "pullRequest(number: $n) { id }"):
				return opsMetaJSONResponse(r, http.StatusOK, `{"data":{"repository":{"pullRequest":{"id":"PR_node_42"}}}}`), nil
			default:
				enabled := "true"
				if !issuesEnabled {
					enabled = "false"
				}
				return opsMetaJSONResponse(r, http.StatusOK, `{"data":{"repository":{"hasIssuesEnabled":`+enabled+`,"list":{"nodes":[{
					"number":42,"title":"Add tags","state":"OPEN","url":"https://github.com/o/r/pull/42",
					"updatedAt":"2026-12-01T10:00:00Z","author":{"login":"alice"},
					"reviewDecision":"APPROVED","isDraft":false,"headRefName":"feat","baseRefName":"main","headRefOid":"abc1234",
					"labels":{"nodes":[{"name":"bug","color":"#D73A4A"},{"name":"ux","color":"0075CA"},{"name":"bad","color":"zzz"}]},
					"assignees":{"nodes":[{"login":"bob"},{"login":"carol"}]},
					"commentCount":{"totalCount":7}
				}],"pageInfo":{"hasNextPage":false}}}}}`), nil
			}
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues":
			_ = json.NewDecoder(r.Body).Decode(&issueCreateReq)
			return opsMetaJSONResponse(r, http.StatusCreated, `{"number":99,"html_url":"https://github.com/o/r/issues/99"}`), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/o/r/pulls/42":
			_ = json.NewDecoder(r.Body).Decode(&prPatchReq)
			return opsMetaJSONResponse(r, http.StatusOK, `{"number":42}`), nil
		case r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/issues/42/labels":
			labelPutCalls++
			labelPutReq = nil
			_ = json.NewDecoder(r.Body).Decode(&labelPutReq)
			return opsMetaJSONResponse(r, http.StatusOK, `[]`), nil
		default:
			return opsMetaJSONResponse(r, http.StatusNotFound, `{"message":"not found"}`), nil
		}
	})
	t.Cleanup(func() { hostClient.Transport = saved })

	g := &github{owner: "o", repo: "r"}
	items, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgePR})
	if err != nil {
		t.Fatalf("github list: %v", err)
	}
	if len(items.GetItems()) != 1 {
		t.Fatalf("items len = %d", len(items.GetItems()))
	}
	it := items.GetItems()[0]
	if it.GetReview() != "APPROVED" || it.GetCommentsCount() != 7 {
		t.Fatalf("item metadata = review:%q comments:%d", it.GetReview(), it.GetCommentsCount())
	}
	if !slices.Equal(it.GetAssignees(), []string{"bob", "carol"}) {
		t.Fatalf("assignees = %v", it.GetAssignees())
	}
	if got := it.GetLabelColors(); len(got) != 2 || got["bug"] != "d73a4a" || got["ux"] != "0075ca" {
		t.Fatalf("label_colors = %v", got)
	}
	ops := g.ops()
	for _, wantOp := range []string{protocol.ForgeOpCreateIssue, protocol.ForgeOpPRDraft, protocol.ForgeOpPREdit} {
		if !slices.Contains(ops, wantOp) {
			t.Fatalf("github ops missing %q: %v", wantOp, ops)
		}
	}

	// When repo has hasIssuesEnabled=false, ops omits issue_create.
	mu.Lock()
	issuesEnabled = false
	mu.Unlock()
	gDisabled := &github{owner: "o", repo: "r"}
	if _, err := gDisabled.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgePR}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(gDisabled.ops(), protocol.ForgeOpCreateIssue) {
		t.Fatalf("ops advertised issue_create when hasIssuesEnabled=false: %v", gDisabled.ops())
	}

	// Issue create.
	out, err := g.run(t.Context(), &protocol.ForgeRun{
		Op:        protocol.ForgeOpCreateIssue,
		Title:     "  New Bug  ",
		Body:      "details",
		Labels:    []string{"bug", "bug", " ux "},
		Assignees: []string{"bob"},
	})
	if err != nil || out != "https://github.com/o/r/issues/99" {
		t.Fatalf("issue_create = (%q, %v)", out, err)
	}
	if issueCreateReq["title"] != "New Bug" || issueCreateReq["body"] != "details" {
		t.Fatalf("issueCreateReq = %v", issueCreateReq)
	}

	// PR Draft <-> Ready.
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPRDraft, Number: 42, Draft: true}); err != nil {
		t.Fatalf("pr_draft true: %v", err)
	}
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPRDraft, Number: 42, Draft: false}); err != nil {
		t.Fatalf("pr_draft false: %v", err)
	}
	if !slices.Equal(gqlMutations, []string{"draft:PR_node_42", "ready:PR_node_42"}) {
		t.Fatalf("gqlMutations = %v", gqlMutations)
	}

	// PR Edit: title/body only does NOT clobber labels.
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPREdit, Number: 42, Title: "Updated", Body: "New body"}); err != nil {
		t.Fatalf("pr_edit title/body: %v", err)
	}
	if prPatchReq["title"] != "Updated" || prPatchReq["body"] != "New body" || labelPutCalls != 0 {
		t.Fatalf("pr_edit title/body: patch=%v labelPutCalls=%d", prPatchReq, labelPutCalls)
	}
	// A title-only edit keeps the description; update_body clears it.
	prPatchReq = nil
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPREdit, Number: 42, Title: "Title only"}); err != nil {
		t.Fatalf("pr_edit title only: %v", err)
	}
	if _, sent := prPatchReq["body"]; sent || prPatchReq["title"] != "Title only" {
		t.Fatalf("title-only pr_edit sent %v; want the title and no body", prPatchReq)
	}
	prPatchReq = nil
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPREdit, Number: 42, UpdateBody: true}); err != nil {
		t.Fatalf("pr_edit clear body: %v", err)
	}
	if body, sent := prPatchReq["body"]; !sent || body != "" || prPatchReq["title"] != nil {
		t.Fatalf("clearing pr_edit sent %v; want body \"\" alone", prPatchReq)
	}

	// PR Edit with labels replaces labels; UpdateLabels=true with empty Labels clears them.
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPREdit, Number: 42, Labels: []string{"bug"}}); err != nil {
		t.Fatalf("pr_edit labels: %v", err)
	}
	if labelPutCalls != 1 {
		t.Fatalf("labelPutCalls = %d, want 1", labelPutCalls)
	}
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPREdit, Number: 42, UpdateLabels: true}); err != nil {
		t.Fatalf("pr_edit clear labels: %v", err)
	}
	if labelPutCalls != 2 {
		t.Fatalf("labelPutCalls = %d, want 2", labelPutCalls)
	}
	if got, ok := labelPutReq["labels"].([]any); !ok || len(got) != 0 {
		t.Fatalf("clear labels payload = %#v", labelPutReq)
	}
}

func TestGiteaMetadataAndNewOperations(t *testing.T) {
	var (
		mu             sync.Mutex
		prTitle        = "Implement feature"
		prDraft        = false
		issueCreateReq map[string]any
		prPatchReq     map[string]any
		labelPutReq    map[string]any
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/team/app/pulls":
			_, _ = w.Write([]byte(`[{
				"number":10,"title":"PR ten","state":"open","draft":false,"html_url":"https://gitea/team/app/pulls/10",
				"updated_at":"2026-12-01T10:00:00Z","user":{"login":"alice"},
				"labels":[{"name":"bug","color":"EE0701"},{"name":"docs","color":"#0052CC"}],
				"comments":4,"assignee":{"username":"dana"},"assignees":[{"login":"bob"},{"login":"dana"}],
				"head":{"ref":"feat","sha":"1111111","repo":{"full_name":"team/app"}},"base":{"ref":"main"}
			}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/team/app/labels":
			_, _ = w.Write([]byte(`[{"id":1,"name":"bug"},{"id":2,"name":"docs"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/team/app/issues":
			_ = json.NewDecoder(r.Body).Decode(&issueCreateReq)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":55,"html_url":"https://gitea/team/app/issues/55"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/team/app/pulls/10":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 10, "title": prTitle, "draft": prDraft})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/team/app/pulls/10":
			prPatchReq = nil
			_ = json.NewDecoder(r.Body).Decode(&prPatchReq)
			if next, ok := prPatchReq["title"].(string); ok {
				prTitle = next
				prDraft = strings.HasPrefix(strings.ToLower(next), "wip:")
			}
			_, _ = w.Write([]byte(`{"number":10}`))
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/repos/team/app/issues/10/labels":
			labelPutReq = nil
			_ = json.NewDecoder(r.Body).Decode(&labelPutReq)
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	origClient := hostClient
	hostClient = srv.Client()
	if err := gitops.SetHTTPSCredential(srv.URL, gitops.HTTPSCredential{Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		hostClient = origClient
		gitops.ClearHTTPSCredential(srv.URL)
	})

	g := &gitea{flavor: "gitea", host: u.Host, owner: "team", repo: "app"}
	for _, wantOp := range []string{protocol.ForgeOpCreateIssue, protocol.ForgeOpPRDraft, protocol.ForgeOpPREdit} {
		if !slices.Contains(g.ops(), wantOp) {
			t.Fatalf("gitea ops missing %q: %v", wantOp, g.ops())
		}
	}

	// List populates CommentsCount, Assignees (deduped), LabelColors.
	items, err := g.list(t.Context(), &protocol.ForgeList{Kind: protocol.ForgePR})
	if err != nil {
		t.Fatalf("gitea list: %v", err)
	}
	if len(items.GetItems()) != 1 {
		t.Fatalf("items len = %d", len(items.GetItems()))
	}
	it := items.GetItems()[0]
	if it.GetCommentsCount() != 4 {
		t.Fatalf("comments_count = %d, want 4", it.GetCommentsCount())
	}
	if !slices.Equal(it.GetAssignees(), []string{"bob", "dana"}) {
		t.Fatalf("assignees = %v, want [bob dana]", it.GetAssignees())
	}
	if got := it.GetLabelColors(); len(got) != 2 || got["bug"] != "ee0701" || got["docs"] != "0052cc" {
		t.Fatalf("label_colors = %v", got)
	}

	// Issue create maps label names to numeric IDs.
	out, err := g.run(t.Context(), &protocol.ForgeRun{
		Op:        protocol.ForgeOpCreateIssue,
		Title:     "Crash on boot",
		Body:      "stack trace",
		Labels:    []string{"bug", "DOCS"},
		Assignees: []string{"bob"},
	})
	if err != nil || out != "https://gitea/team/app/issues/55" {
		t.Fatalf("gitea issue_create = (%q, %v)", out, err)
	}
	gotIDs, _ := issueCreateReq["labels"].([]any)
	if len(gotIDs) != 2 || gotIDs[0] != float64(1) || gotIDs[1] != float64(2) {
		t.Fatalf("gitea issue_create labels = %#v, want [1 2]", issueCreateReq["labels"])
	}

	// PR Draft <-> Ready toggles "WIP: " prefix.
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPRDraft, Number: 10, Draft: true}); err != nil {
		t.Fatalf("gitea pr_draft true: %v", err)
	}
	if prTitle != "WIP: Implement feature" || !prDraft {
		t.Fatalf("after draft true: title=%q draft=%v", prTitle, prDraft)
	}
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPRDraft, Number: 10, Draft: false}); err != nil {
		t.Fatalf("gitea pr_draft false: %v", err)
	}
	if prTitle != "Implement feature" || prDraft {
		t.Fatalf("after draft false: title=%q draft=%v", prTitle, prDraft)
	}

	// Renaming a draft keeps it a draft, and leaves the body alone.
	prTitle, prDraft = "WIP: Implement feature", true
	if _, err := g.run(t.Context(), &protocol.ForgeRun{Op: protocol.ForgeOpPREdit, Number: 10, Title: "Renamed draft"}); err != nil {
		t.Fatalf("gitea pr_edit draft title: %v", err)
	}
	if _, sent := prPatchReq["body"]; sent || prTitle != "WIP: Renamed draft" {
		t.Fatalf("draft rename: patch=%v title=%q; want WIP kept and no body", prPatchReq, prTitle)
	}
	prTitle, prDraft = "Implement feature", false

	// PR Edit updates title/body and resolves label IDs; unknown label errors.
	if _, err := g.run(t.Context(), &protocol.ForgeRun{
		Op:     protocol.ForgeOpPREdit,
		Number: 10,
		Title:  "Renamed PR",
		Body:   "Updated body",
		Labels: []string{"docs"},
	}); err != nil {
		t.Fatalf("gitea pr_edit: %v", err)
	}
	if prPatchReq["title"] != "Renamed PR" || prPatchReq["body"] != "Updated body" {
		t.Fatalf("prPatchReq = %v", prPatchReq)
	}
	if ids, _ := labelPutReq["labels"].([]any); len(ids) != 1 || ids[0] != float64(2) {
		t.Fatalf("labelPutReq = %#v, want [2]", labelPutReq)
	}
	if _, err := g.run(t.Context(), &protocol.ForgeRun{
		Op:     protocol.ForgeOpPREdit,
		Number: 10,
		Labels: []string{"nonexistent"},
	}); err == nil {
		t.Fatal("gitea pr_edit accepted unknown label")
	}
}

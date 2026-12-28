package plugin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeForgeActions is a forge that lists, shows and acts, keeping what it
// was asked.
type fakeForgeActions struct {
	fakeForgeHost
	mu    sync.Mutex
	lists []*protocol.ForgeList
	runs  []*protocol.ForgeRun
	diff  string // what pr_diff answers
}

func (f *fakeForgeActions) List(_ context.Context, _ GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	f.mu.Lock()
	f.lists = append(f.lists, req)
	f.mu.Unlock()
	items := make([]*protocol.ForgeItem, 0, 120)
	for i := range 120 {
		items = append(items, &protocol.ForgeItem{Kind: req.GetKind(), Number: int64(i + 1), Title: "item"})
	}
	return &protocol.ForgeItems{Forge: "github", Ops: []string{protocol.ForgeOpComment, protocol.ForgeOpFailedLogs, "unknown"}, Items: items}, nil
}

func (f *fakeForgeActions) View(_ context.Context, _ GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	return &protocol.ForgeDetail{Forge: "github", Item: &protocol.ForgeItem{Kind: req.GetKind(), Number: 1 << 40}}, nil
}

func (f *fakeForgeActions) Run(_ context.Context, _ GitTarget, req *protocol.ForgeRun) (string, error) {
	f.mu.Lock()
	f.runs = append(f.runs, req)
	f.mu.Unlock()
	if req.GetOp() == protocol.ForgeOpDiff {
		return f.diff, nil
	}
	return "ok", nil
}

// waitRuns waits for n forge runs, and returns them.
func (f *fakeForgeActions) waitRuns(t *testing.T, n int) []*protocol.ForgeRun {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		got := slices.Clone(f.runs)
		f.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d forge runs carried out", len(got), n)
		}
	}
}

// ForgeService.List, View and Run check what they are asked, cap what they
// answer, list only the operations Run does, and act only in answer to the
// user.
func TestForgeListViewAndRun(t *testing.T) {
	t.Parallel()
	ff := &fakeForgeActions{}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "test-forge-actions")
	h := &host{p: p}
	ctx := context.Background()
	target := &hostapi.GitTarget{Path: "/repo"}

	list, err := h.ForgeList(ctx, &hostapi.ForgeServiceListRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR, Max: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetItems()) != maxForgeItems || !slices.Equal(list.Ops, []hostapi.ForgeOperation{hostapi.ForgeOperation_FORGE_OPERATION_COMMENT}) {
		t.Fatalf("%d items, ops %v; want %d, comment alone", len(list.GetItems()), list.GetOps(), maxForgeItems)
	}
	if got := ff.lists[0]; got.GetState() != "open" || got.GetRoot() != "/repo" || got.GetMax() != maxForgeItems {
		t.Fatalf("listed %+v", got)
	}
	for _, bad := range []*hostapi.ForgeServiceListRequest{
		{Target: target, Kind: 99},
		{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_ISSUE, State: new(hostapi.ForgeListState(99))},
		{Target: &hostapi.GitTarget{Path: "/elsewhere"}, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR},
	} {
		if _, err := h.ForgeList(ctx, bad); err == nil {
			t.Errorf("listed %+v", bad)
		}
	}

	view, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RUN, RunId: "1099511627776"})
	if err != nil || view.GetItem().GetRunId() != "1099511627776" {
		t.Fatalf("view %+v, %v; want run 2^40 exactly", view, err)
	}
	for _, n := range []string{"0", "-1", "1.5", "9223372036854775808"} {
		if _, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RUN, RunId: n}); err == nil {
			t.Errorf("viewed run %v", n)
		}
	}
	if _, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR}); err != nil {
		t.Errorf("the branch's pull request: %v", err)
	}
	relView, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RELEASE, ReleaseId: "1099511627776"})
	if err != nil || relView.GetItem().GetReleaseId() != "1099511627776" {
		t.Fatalf("release view %+v, %v; want release 2^40 exactly", relView, err)
	}
	for _, bad := range []*hostapi.ForgeServiceViewRequest{
		{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RELEASE, ReleaseId: "0"},
		{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RELEASE, ReleaseId: "-1"},
		{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RELEASE, RunId: "123"},
		{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RELEASE, Number: 1, ReleaseId: "123"},
		{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR, ReleaseId: "123"},
	} {
		if _, err := h.ForgeView(ctx, bad); err == nil {
			t.Errorf("viewed bad release selector %+v", bad)
		}
	}

	// Not in answer to the user, nothing runs.
	if _, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Op: &hostapi.ForgeServiceRunRequest_PrCheckout{PrCheckout: &hostapi.ForgePrCheckout{Number: 7}}}); err == nil || !strings.Contains(err.Error(), "gesture") {
		t.Fatalf("ran without a gesture: %v", err)
	}
	ctx = grantJobGesture(t, p, hostapi.PermForgeWrite)
	res, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Op: &hostapi.ForgeServiceRunRequest_Review{Review: &hostapi.ForgeReview{Number: 7, Review: hostapi.ReviewAction_REVIEW_ACTION_APPROVE, Body: "ship it"}}})
	if err != nil || res.GetJobId() == "" {
		t.Fatalf("review: %v, %v", res, err)
	}
	if _, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Op: &hostapi.ForgeServiceRunRequest_PrCreate{PrCreate: &hostapi.ForgePrCreate{Title: " Merge the panels ", Base: "main", Draft: true}}}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ff.mu.Lock()
		n := len(ff.runs)
		ff.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of 2 forge runs carried out", n)
		}
	}
	ff.mu.Lock()
	defer ff.mu.Unlock()
	byOp := map[string]*protocol.ForgeRun{}
	for _, r := range ff.runs {
		byOp[r.GetOp()] = r
	}
	if r := byOp[protocol.ForgeOpReview]; r.GetKind() != protocol.ForgePR || r.GetReview() != "approve" || r.GetBody() != "ship it" || r.GetTitle() != "" || r.GetRoot() != "/repo" {
		t.Fatalf("review ran as %+v", r)
	}
	if r := byOp[protocol.ForgeOpCreatePR]; r.GetNumber() != 0 || r.GetTitle() != "Merge the panels" || r.GetBase() != "main" || !r.GetDraft() {
		t.Fatalf("pr_create ran as %+v", r)
	}
}

// A forge host that only reads has no List, View or Run.
func TestForgeActionsUnavailable(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: &fakeForgeHost{}})
	defer m.shutdown()
	h := &host{p: newPlugin(m, "test-forge-none")}
	if _, err := h.ForgeList(context.Background(), &hostapi.ForgeServiceListRequest{Target: &hostapi.GitTarget{Path: "/repo"}, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR}); err != ErrForgeUnavailable {
		t.Fatalf("list: %v", err)
	}
}

// The review's operations: files marked viewed, a pull request moved and
// merged, a stack merged bottom first; and a pull request's change read
// whole, cut at a file's start.
func TestForgeReviewOperations(t *testing.T) {
	t.Parallel()
	ff := &fakeForgeActions{}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "test-forge-review")
	h := &host{p: p}
	target := &hostapi.GitTarget{Path: "/repo"}
	ctx := grantJobGesture(t, p, hostapi.PermForgeWrite)

	for _, ok := range []*hostapi.ForgeServiceRunRequest{
		{Target: target, Op: &hostapi.ForgeServiceRunRequest_FileViewed{FileViewed: &hostapi.ForgeFileViewed{Number: 7, Paths: []string{"a.go", "b.go"}}}},
		{Target: target, Op: &hostapi.ForgeServiceRunRequest_PrBase{PrBase: &hostapi.ForgePrBase{Number: 8, Base: "main"}}},
		{Target: target, Op: &hostapi.ForgeServiceRunRequest_StackMerge{StackMerge: &hostapi.ForgeStackMerge{Method: hostapi.MergeMethod_MERGE_METHOD_MERGE, Base: "main", Numbers: []uint32{3, 4, 12345}, Heads: []string{"aaaaaaa", "bbbbbbb", "ccccccc"}}}},
		{Target: target, Op: &hostapi.ForgeServiceRunRequest_PrMerge{PrMerge: &hostapi.ForgePrMerge{Number: 9, Method: hostapi.MergeMethod_MERGE_METHOD_SQUASH, Head: "ddddddd"}}},
	} {
		if _, err := h.ForgeRun(ctx, ok); err != nil {
			t.Fatalf("%s: %v", ok.GetOp(), err)
		}
	}
	byOp := map[string]*protocol.ForgeRun{}
	for _, r := range ff.waitRuns(t, 4) {
		byOp[r.GetOp()] = r
	}
	if r := byOp[protocol.ForgeOpViewed]; strings.Join(r.GetPaths(), ",") != "a.go,b.go" || r.GetNumber() != 7 || r.GetBase() != "" {
		t.Fatalf("file_viewed ran as %+v", r)
	}
	if r := byOp[protocol.ForgeOpBase]; r.GetBase() != "main" {
		t.Fatalf("pr_base ran as %+v", r)
	}
	if r := byOp[protocol.ForgeOpMergeStack]; r.GetNumber() != 0 || r.GetMethod() != "merge" || r.GetBase() != "main" ||
		!slices.Equal(r.GetNumbers(), []int64{3, 4, 12345}) || !slices.Equal(r.GetHeads(), []string{"aaaaaaa", "bbbbbbb", "ccccccc"}) {
		t.Fatalf("stack_merge ran as %+v", r)
	}
	if r := byOp[protocol.ForgeOpMerge]; r.GetNumber() != 9 || !slices.Equal(r.GetHeads(), []string{"ddddddd"}) {
		t.Fatalf("pr_merge ran as %+v", r)
	}

	ff.diff = "diff --git a/a b/a\n" + strings.Repeat("+a\n", 400) + "diff --git a/b b/b\n" + strings.Repeat("+b\n", 400)
	d, err := h.ForgeDiff(ctx, &hostapi.ForgeServiceDiffRequest{Target: target, Number: 7})
	if err != nil || d.GetTruncated() || d.GetDiff() != ff.diff {
		t.Fatalf("whole diff: %v truncated=%v", err, d.GetTruncated())
	}
	d, err = h.ForgeDiff(ctx, &hostapi.ForgeServiceDiffRequest{Target: target, Number: 7, Max: int32(len(ff.diff) - 10)})
	if err != nil || !d.GetTruncated() || !strings.HasSuffix(d.GetDiff(), "+a\n") || strings.Contains(d.GetDiff(), "a/b") {
		t.Fatalf("cut diff: %v truncated=%v ends %q", err, d.GetTruncated(), d.GetDiff()[max(len(d.GetDiff())-20, 0):])
	}
	if _, err := h.ForgeDiff(ctx, &hostapi.ForgeServiceDiffRequest{Target: target}); err == nil {
		t.Fatal("read the diff of no pull request")
	}
	if _, err := h.ForgeDiff(ctx, &hostapi.ForgeServiceDiffRequest{Target: target, Number: 7, Max: -1}); err == nil {
		t.Fatal("read a diff of a negative size")
	}
}

func TestForgeReadsShareConcurrencyBound(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: &fakeForgeActions{}})
	defer m.shutdown()
	h := &host{p: newPlugin(m, "forge-bounds")}
	for range cap(h.p.forgeSem) {
		h.p.forgeSem <- struct{}{}
	}
	target := &hostapi.GitTarget{Path: "/repo"}
	_, listErr := h.ForgeList(t.Context(), &hostapi.ForgeServiceListRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR})
	_, viewErr := h.ForgeView(t.Context(), &hostapi.ForgeServiceViewRequest{Target: target, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR})
	_, diffErr := h.ForgeDiff(t.Context(), &hostapi.ForgeServiceDiffRequest{Target: target, Number: 1})
	for _, err := range []error{listErr, viewErr, diffErr} {
		if err == nil || !strings.Contains(err.Error(), "in flight") {
			t.Errorf("saturated semaphore: %v", err)
		}
	}
}

func TestForgeJobGitInvalidation(t *testing.T) {
	t.Parallel()
	ff := &fakeForgeActions{}
	m := New(Config{DataDir: t.TempDir(), Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "forge-cache")
	for _, op := range []string{protocol.ForgeOpCheckout, protocol.ForgeOpFetchPR, protocol.ForgeOpCreatePR,
		protocol.ForgeOpViewed, protocol.ForgeOpUnviewed, protocol.ForgeOpComment, protocol.ForgeOpReview,
		protocol.ForgeOpRerun, protocol.ForgeOpCancel, protocol.ForgeOpFailedLogs, protocol.ForgeOpDiff} {
		before := p.gitCache.epoch
		ctx, cancel := context.WithCancel(t.Context())
		p.runForgeJob(ff, "job", GitTarget{}, &protocol.ForgeRun{Op: op}, ctx, cancel)
		want := op == protocol.ForgeOpCheckout || op == protocol.ForgeOpFetchPR || op == protocol.ForgeOpCreatePR
		if (p.gitCache.epoch != before) != want {
			t.Errorf("%s cache invalidation: want %t", op, want)
		}
	}
}

type deadlineForge struct {
	fakeForgeActions
	remaining chan time.Duration
}

func (f *deadlineForge) List(ctx context.Context, t GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	until, _ := ctx.Deadline()
	f.remaining <- time.Until(until)
	return f.fakeForgeActions.List(ctx, t, req)
}

func TestForgeUsesBoundBackgroundPolicy(t *testing.T) {
	t.Parallel()
	g := newFakeGitHost()
	g.allowed[GitTarget{Path: "/repo"}] = true
	f := &deadlineForge{remaining: make(chan time.Duration, 1)}
	p, _ := newJobTestPlugin(t, Config{Git: g, Forge: f})
	h := &host{p}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Background: true})
	req := &hostapi.ForgeServiceListRequest{Target: &hostapi.GitTarget{Path: "/repo"}, Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR}
	if _, err := h.ForgeList(ctx, req); err != nil {
		t.Fatal(err)
	}
	if timeout := <-f.remaining; timeout <= 0 || timeout > bgForgeCallTimeout {
		t.Fatalf("background deadline %v", timeout)
	}
	revoke()
	if _, err := h.ForgeList(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("revoked read returned %v", err)
	}
}

func TestForgeRunRejectsMalformedOperations(t *testing.T) {
	t.Parallel()
	for _, req := range []*hostapi.ForgeServiceRunRequest{
		{},
		{Op: &hostapi.ForgeServiceRunRequest_PrCheckout{PrCheckout: &hostapi.ForgePrCheckout{}}},
		{Op: &hostapi.ForgeServiceRunRequest_PrCreate{PrCreate: &hostapi.ForgePrCreate{Title: strings.Repeat("t", maxForgeTitle+1)}}},
		{Op: &hostapi.ForgeServiceRunRequest_Comment{Comment: &hostapi.ForgeComment{Kind: hostapi.ForgeItemKind_FORGE_ITEM_KIND_RUN, Number: 1, Body: "review"}}},
		{Op: &hostapi.ForgeServiceRunRequest_RunRerun{RunRerun: &hostapi.ForgeRunRerun{RunId: "0006"}}},
		{Op: &hostapi.ForgeServiceRunRequest_PrBase{PrBase: &hostapi.ForgePrBase{Number: 1, Base: " -invalid"}}},
		{Op: &hostapi.ForgeServiceRunRequest_FileViewed{FileViewed: &hostapi.ForgeFileViewed{Number: 1, Paths: []string{""}}}},
		{Op: &hostapi.ForgeServiceRunRequest_StackMerge{StackMerge: &hostapi.ForgeStackMerge{Numbers: []uint32{1, 2}, Heads: []string{"abc1234"}, Method: hostapi.MergeMethod_MERGE_METHOD_MERGE, Base: "main"}}},
		{Op: &hostapi.ForgeServiceRunRequest_ReleaseCreate{ReleaseCreate: &hostapi.ForgeReleaseCreate{Tag: ""}}},
		{Op: &hostapi.ForgeServiceRunRequest_ReleaseCreate{ReleaseCreate: &hostapi.ForgeReleaseCreate{Tag: "-v1.0.0"}}},
		{Op: &hostapi.ForgeServiceRunRequest_ReleaseCreate{ReleaseCreate: &hostapi.ForgeReleaseCreate{Tag: "v1.0 0"}}},
		{Op: &hostapi.ForgeServiceRunRequest_ReleaseCreate{ReleaseCreate: &hostapi.ForgeReleaseCreate{Tag: "v1.0.0", Target: "-main"}}},
		{Op: &hostapi.ForgeServiceRunRequest_ReleaseDelete{ReleaseDelete: &hostapi.ForgeReleaseDelete{ReleaseId: "0"}}},
		{Op: &hostapi.ForgeServiceRunRequest_ReleaseDelete{ReleaseDelete: &hostapi.ForgeReleaseDelete{ReleaseId: "0012"}}},
	} {
		if _, err := forgeRunRequest(req); err == nil {
			t.Errorf("accepted malformed request: %v", req)
		}
	}
	createReq, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_ReleaseCreate{ReleaseCreate: &hostapi.ForgeReleaseCreate{
			Tag: " v1.0.0 ", Target: " main ", Title: " Release 1.0 ", Body: "notes", Draft: true, Prerelease: true, GenerateNotes: true,
		}},
	})
	if err != nil || createReq.GetOp() != protocol.ForgeOpCreateRelease || createReq.GetTag() != "v1.0.0" || createReq.GetBase() != "main" || createReq.GetTitle() != "Release 1.0" || !createReq.GetDraft() || !createReq.GetPrerelease() || !createReq.GetGenerateNotes() {
		t.Fatalf("release_create = (%+v, %v)", createReq, err)
	}
	delReq, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_ReleaseDelete{ReleaseDelete: &hostapi.ForgeReleaseDelete{ReleaseId: "1099511627776"}},
	})
	if err != nil || delReq.GetOp() != protocol.ForgeOpDeleteRelease || delReq.GetNumber() != 1<<40 {
		t.Fatalf("release_delete = (%+v, %v)", delReq, err)
	}

	// New ops: issue_create, pr_draft, pr_edit validation and conversion.
	for _, bad := range []*hostapi.ForgeServiceRunRequest{
		{Op: &hostapi.ForgeServiceRunRequest_IssueCreate{IssueCreate: &hostapi.ForgeIssueCreate{Title: "   "}}},
		{Op: &hostapi.ForgeServiceRunRequest_IssueCreate{IssueCreate: &hostapi.ForgeIssueCreate{Title: "ok", Labels: []string{"bad\x00label"}}}},
		{Op: &hostapi.ForgeServiceRunRequest_PrDraft{PrDraft: &hostapi.ForgePrDraft{Number: 0, Draft: true}}},
		{Op: &hostapi.ForgeServiceRunRequest_PrEdit{PrEdit: &hostapi.ForgePrEdit{Number: 0, Title: "t"}}},
		{Op: &hostapi.ForgeServiceRunRequest_PrEdit{PrEdit: &hostapi.ForgePrEdit{Number: 5}}},
	} {
		if _, err := forgeRunRequest(bad); err == nil {
			t.Errorf("accepted malformed new forge request: %v", bad)
		}
	}

	icReq, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_IssueCreate{IssueCreate: &hostapi.ForgeIssueCreate{
			Title: " Bug title ", Body: "desc", Labels: []string{"bug"}, Assignees: []string{"alice"},
		}},
	})
	if err != nil || icReq.GetOp() != protocol.ForgeOpCreateIssue || icReq.GetTitle() != "Bug title" ||
		len(icReq.GetLabels()) != 1 || len(icReq.GetAssignees()) != 1 {
		t.Fatalf("issue_create = (%+v, %v)", icReq, err)
	}
	draftReq, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_PrDraft{PrDraft: &hostapi.ForgePrDraft{Number: 7, Draft: true}},
	})
	if err != nil || draftReq.GetOp() != protocol.ForgeOpPRDraft || draftReq.GetNumber() != 7 || !draftReq.GetDraft() {
		t.Fatalf("pr_draft = (%+v, %v)", draftReq, err)
	}
	editReq, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_PrEdit{PrEdit: &hostapi.ForgePrEdit{Number: 7, UpdateLabels: true}},
	})
	if err != nil || editReq.GetOp() != protocol.ForgeOpPREdit || editReq.GetNumber() != 7 || !editReq.GetUpdateLabels() || editReq.GetUpdateBody() {
		t.Fatalf("pr_edit = (%+v, %v)", editReq, err)
	}
	// An unset body is left alone; a set one, even "", replaces it.
	titleOnly, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_PrEdit{PrEdit: &hostapi.ForgePrEdit{Number: 7, Title: "T"}},
	})
	if err != nil || titleOnly.GetUpdateBody() || titleOnly.GetBody() != "" {
		t.Fatalf("title-only pr_edit = (%+v, %v); want the body left alone", titleOnly, err)
	}
	cleared, err := forgeRunRequest(&hostapi.ForgeServiceRunRequest{
		Op: &hostapi.ForgeServiceRunRequest_PrEdit{PrEdit: &hostapi.ForgePrEdit{Number: 7, Body: new("")}},
	})
	if err != nil || !cleared.GetUpdateBody() || cleared.GetBody() != "" {
		t.Fatalf("clearing pr_edit = (%+v, %v); want update_body", cleared, err)
	}
}

func TestToHostForgeItemMetadata(t *testing.T) {
	t.Parallel()
	entry := toHostForgeItem(&protocol.ForgeItem{
		Kind:          protocol.ForgePR,
		Number:        12,
		Title:         "With meta",
		Review:        "CHANGES_REQUESTED",
		CommentsCount: 9,
		Assignees:     []string{"alice", "bob"},
		Labels:        []string{"bug"},
		LabelColors:   map[string]string{"bug": "d73a4a"},
	})
	if entry.GetReview() != hostapi.ReviewDecision_REVIEW_DECISION_CHANGES_REQUESTED {
		t.Fatalf("Review = %v, want CHANGES_REQUESTED", entry.GetReview())
	}
	if entry.GetCommentsCount() != 9 {
		t.Fatalf("CommentsCount = %d, want 9", entry.GetCommentsCount())
	}
	if len(entry.GetAssignees()) != 2 || entry.GetAssignees()[0] != "alice" {
		t.Fatalf("Assignees = %v", entry.GetAssignees())
	}
	if entry.GetLabelColors()["bug"] != "d73a4a" {
		t.Fatalf("LabelColors = %v", entry.GetLabelColors())
	}
}

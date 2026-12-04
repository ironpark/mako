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
	ff := &fakeForgeActions{}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "test-forge-actions")
	h := &host{p: p}
	ctx := context.Background()
	target := &hostapi.GitTarget{Path: "/repo"}

	list, err := h.ForgeList(ctx, &hostapi.ForgeServiceListRequest{Target: target, Kind: protocol.ForgePR, Max: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetItems()) != maxForgeItems || strings.Join(list.GetOps(), ",") != protocol.ForgeOpComment {
		t.Fatalf("%d items, ops %v; want %d, comment alone", len(list.GetItems()), list.GetOps(), maxForgeItems)
	}
	if got := ff.lists[0]; got.GetState() != "open" || got.GetRoot() != "/repo" || got.GetMax() != maxForgeItems {
		t.Fatalf("listed %+v", got)
	}
	for _, bad := range []*hostapi.ForgeServiceListRequest{
		{Target: target, Kind: "commit"},
		{Target: target, Kind: protocol.ForgeIssue, State: "merged"},
		{Target: &hostapi.GitTarget{Path: "/elsewhere"}, Kind: protocol.ForgePR},
	} {
		if _, err := h.ForgeList(ctx, bad); err == nil {
			t.Errorf("listed %+v", bad)
		}
	}

	view, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: protocol.ForgeRuns, Number: 1 << 40})
	if err != nil || view.GetItem().GetNumber() != 1<<40 {
		t.Fatalf("view %+v, %v; want run 2^40 exactly", view, err)
	}
	for _, n := range []float64{0, -1, 1.5, 1 << 54} {
		if _, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: protocol.ForgeRuns, Number: n}); err == nil {
			t.Errorf("viewed run %v", n)
		}
	}
	if _, err := h.ForgeView(ctx, &hostapi.ForgeServiceViewRequest{Target: target, Kind: protocol.ForgePR}); err != nil {
		t.Errorf("the branch's pull request: %v", err)
	}

	// Not in answer to the user, nothing runs.
	if _, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Op: protocol.ForgeOpCheckout, Number: 7}); err == nil || !strings.Contains(err.Error(), "gesture") {
		t.Fatalf("ran without a gesture: %v", err)
	}
	ctx = grantJobGesture(t, p, hostapi.PermForgeWrite)
	for _, bad := range []*hostapi.ForgeServiceRunRequest{
		{Target: target, Op: protocol.ForgeOpFailedLogs, Number: 7},
		{Target: target, Op: "pr_merge", Number: 7},
		{Target: target, Op: protocol.ForgeOpCheckout},
		{Target: target, Op: protocol.ForgeOpComment, Number: 7, Kind: protocol.ForgeRuns, Body: "x"},
		{Target: target, Op: protocol.ForgeOpComment, Number: 7, Kind: protocol.ForgePR, Body: "  "},
		{Target: target, Op: protocol.ForgeOpReview, Number: 7, Review: "merge"},
		{Target: target, Op: protocol.ForgeOpCreatePR, Title: strings.Repeat("x", maxForgeTitle+1)},
	} {
		if _, err := h.ForgeRun(ctx, bad); err == nil {
			t.Errorf("ran %+v", bad)
		}
	}
	res, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Op: protocol.ForgeOpReview, Number: 7, Review: "approve", Body: "ship it", Title: "ignored"})
	if err != nil || res.GetJob() == "" {
		t.Fatalf("review: %v, %v", res, err)
	}
	if _, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Op: protocol.ForgeOpCreatePR, Number: 9, Title: " Merge the panels ", Base: "main", Draft: true}); err != nil {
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
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: &fakeForgeHost{}})
	defer m.shutdown()
	h := &host{p: newPlugin(m, "test-forge-none")}
	if _, err := h.ForgeList(context.Background(), &hostapi.ForgeServiceListRequest{Target: &hostapi.GitTarget{Path: "/repo"}, Kind: protocol.ForgePR}); err != ErrForgeUnavailable {
		t.Fatalf("list: %v", err)
	}
}

// The review's operations: files marked viewed, a pull request moved and
// merged, a stack merged bottom first; and a pull request's change read
// whole, cut at a file's start.
func TestForgeReviewOperations(t *testing.T) {
	ff := &fakeForgeActions{}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "test-forge-review")
	h := &host{p: p}
	ctx := context.Background()
	target := &hostapi.GitTarget{Path: "/repo"}
	ctx = grantJobGesture(t, p, hostapi.PermForgeWrite)

	for _, bad := range []*hostapi.ForgeServiceRunRequest{
		{Target: target, Op: protocol.ForgeOpViewed, Number: 7},
		{Target: target, Op: protocol.ForgeOpViewed, Number: 7, Paths: []string{""}},
		{Target: target, Op: protocol.ForgeOpViewed, Number: 7, Paths: make([]string, maxForgeFiles+1)},
		{Target: target, Op: protocol.ForgeOpBase, Number: 7, Base: "-x"},
		{Target: target, Op: protocol.ForgeOpMerge, Number: 7, Method: "octopus"},
		{Target: target, Op: protocol.ForgeOpMergeStack, Method: "merge"},
		{Target: target, Op: protocol.ForgeOpMergeStack, Method: "merge", Numbers: []float64{1, 1.5}},
		{Target: target, Op: protocol.ForgeOpMergeStack, Method: "merge", Numbers: make([]float64, maxStackBranches+1)},
		{Target: target, Op: protocol.ForgeOpMergeStack, Method: "squash", Base: "main", Numbers: []float64{3, 4}, Heads: []string{"aaaaaaa", "bbbbbbb"}},
		{Target: target, Op: protocol.ForgeOpMergeStack, Method: "merge", Numbers: []float64{3, 4}, Heads: []string{"aaaaaaa", "bbbbbbb"}},
		{Target: target, Op: protocol.ForgeOpMergeStack, Method: "merge", Base: "main", Numbers: []float64{3, 4}, Heads: []string{"aaaaaaa"}},
		{Target: target, Op: protocol.ForgeOpMerge, Number: 7, Method: "merge", Heads: []string{"not a commit"}},
		{Target: target, Op: protocol.ForgeOpMerge, Number: 7, Method: "merge", Heads: []string{"aaaaaaa", "bbbbbbb"}},
	} {
		if _, err := h.ForgeRun(ctx, bad); err == nil {
			t.Errorf("ran %+v", bad)
		}
	}
	for _, ok := range []*hostapi.ForgeServiceRunRequest{
		{Target: target, Op: protocol.ForgeOpViewed, Number: 7, Paths: []string{"a.go", "b.go"}, Base: "ignored"},
		{Target: target, Op: protocol.ForgeOpBase, Number: 8, Base: " main "},
		{Target: target, Op: protocol.ForgeOpMergeStack, Number: 3, Method: "merge", Base: "main", Numbers: []float64{3, 4, 1 << 40}, Heads: []string{"aaaaaaa", "bbbbbbb", "ccccccc"}},
		{Target: target, Op: protocol.ForgeOpMerge, Number: 9, Method: "squash", Heads: []string{"ddddddd"}},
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
		!slices.Equal(r.GetNumbers(), []int64{3, 4, 1 << 40}) || !slices.Equal(r.GetHeads(), []string{"aaaaaaa", "bbbbbbb", "ccccccc"}) {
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
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: &fakeForgeActions{}})
	defer m.shutdown()
	h := &host{p: newPlugin(m, "forge-bounds")}
	for range cap(h.p.forgeSem) {
		h.p.forgeSem <- struct{}{}
	}
	target := &hostapi.GitTarget{Path: "/repo"}
	_, listErr := h.ForgeList(t.Context(), &hostapi.ForgeServiceListRequest{Target: target, Kind: protocol.ForgePR})
	_, viewErr := h.ForgeView(t.Context(), &hostapi.ForgeServiceViewRequest{Target: target, Kind: protocol.ForgePR})
	_, diffErr := h.ForgeDiff(t.Context(), &hostapi.ForgeServiceDiffRequest{Target: target, Number: 1})
	for _, err := range []error{listErr, viewErr, diffErr} {
		if err == nil || !strings.Contains(err.Error(), "in flight") {
			t.Errorf("saturated semaphore: %v", err)
		}
	}
}

func TestForgeJobGitInvalidation(t *testing.T) {
	ff := &fakeForgeActions{}
	m := New(Config{DataDir: t.TempDir(), Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "forge-cache")
	for _, op := range []string{protocol.ForgeOpCheckout, protocol.ForgeOpFetchPR, protocol.ForgeOpCreatePR,
		protocol.ForgeOpViewed, protocol.ForgeOpUnviewed, protocol.ForgeOpComment, protocol.ForgeOpReview,
		protocol.ForgeOpRerun, protocol.ForgeOpCancel, protocol.ForgeOpFailedLogs, protocol.ForgeOpDiff} {
		before := p.gitCache.epoch
		ctx, cancel := context.WithCancel(t.Context())
		p.runForgeJob(ff, "job", "", GitTarget{}, &protocol.ForgeRun{Op: op}, 1, ctx, cancel)
		want := op == protocol.ForgeOpCheckout || op == protocol.ForgeOpFetchPR || op == protocol.ForgeOpCreatePR
		if (p.gitCache.epoch != before) != want {
			t.Errorf("%s cache invalidation: want %t", op, want)
		}
	}
}

func TestForgeDoneDrainsEffects(t *testing.T) {
	m := New(Config{DataDir: t.TempDir()})
	defer m.shutdown()
	p := newPlugin(m, "test-forge-effects")
	p.bundled = true
	p.v = &version{
		man:   &Manifest{ID: p.id, Version: "1.0.0", API: 1, Entry: "main.js", Permissions: []string{hostapi.PermForgeWrite}},
		order: []string{"main.js"},
		src: map[string]string{"main.js": `let api;
export default {
	activate(mako) { api = mako; },
	on: { forgeDone() { return api.commands.runCommand({id: "mako.toast", arg: "finished"}); } }
};`},
	}
	if err := p.ensure(); err != nil {
		t.Fatal(err)
	}
	defer p.closeRuntime()
	p.deliverForgeDone(forgeDoneEvent{Op: protocol.ForgeOpCheckout, OK: true})
	if got := p.drainEffects().GetToast(); got != "" {
		t.Fatalf("forgeDone leaked toast %q", got)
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
	g := newFakeGitHost()
	g.allowed[GitTarget{Path: "/repo"}] = true
	f := &deadlineForge{remaining: make(chan time.Duration, 1)}
	p, _ := newJobTestPlugin(t, Config{Git: g, Forge: f})
	h := &host{p}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Background: true})
	req := &hostapi.ForgeServiceListRequest{Target: &hostapi.GitTarget{Path: "/repo"}, Kind: protocol.ForgePR}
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

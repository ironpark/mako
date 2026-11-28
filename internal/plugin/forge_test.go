package plugin

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/protocol"
)

// fakeForgeActions is a forge that lists, shows and acts, keeping what it
// was asked.
type fakeForgeActions struct {
	fakeForgeHost
	mu    sync.Mutex
	lists []*protocol.ForgeList
	runs  []*protocol.ForgeRun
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
	return "ok", nil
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
	p.gesture = true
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

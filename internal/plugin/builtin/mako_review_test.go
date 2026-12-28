package builtin_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// reviewForge is a forge with a stack of three pull requests, s1 on main,
// s2 on s1 and s3 on s2, the middle one's files viewed in part.
type reviewForge struct {
	fakeForge
	head    string            // the commit pull request 52's head is at, here
	viewed  map[string]string // files' viewed state since marked
	dismiss bool              // a file marked viewed is pushed to at once
	many    int               // files more, all viewed
	fetched chan struct{}     // when set, a pr_fetch waits on it
}

func (f *reviewForge) stack() []*protocol.ForgeItem {
	return []*protocol.ForgeItem{
		{Kind: protocol.ForgePR, Number: 51, Title: "Add the data shapes", State: "OPEN", Head: "s1", Base: "main", HeadOid: "aaaa111"},
		{Kind: protocol.ForgePR, Number: 52, Title: "Use them in the panel", State: "OPEN", Head: "s2", Base: "s1", HeadOid: f.head, Checks: "success"},
		{Kind: protocol.ForgePR, Number: 53, Title: "Document it", State: "OPEN", Head: "s3", Base: "s2", HeadOid: "cccc333"},
	}
}

var reviewOps = []string{protocol.ForgeOpCheckout, protocol.ForgeOpFetchPR, protocol.ForgeOpComment, protocol.ForgeOpReview,
	protocol.ForgeOpViewed, protocol.ForgeOpUnviewed, protocol.ForgeOpBase, protocol.ForgeOpMerge, protocol.ForgeOpMergeStack, protocol.ForgeOpDiff}

func (f *reviewForge) List(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	f.mu.Lock()
	f.list = append(f.list, req.GetKind()+":"+req.GetState())
	f.mu.Unlock()
	if req.GetKind() != protocol.ForgePR {
		return &protocol.ForgeItems{Forge: "github", Ops: reviewOps}, nil
	}
	return &protocol.ForgeItems{Forge: "github", Ops: reviewOps, Items: append(f.stack(), fakePR)}, nil
}

func (f *reviewForge) View(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.views++
	files := []*protocol.GitFile{
		{Path: "shapes.go", Status: "modified", Added: 10, Removed: 2, Viewed: "VIEWED"},
		{Path: "panel.go", Status: "modified", Added: 40, Removed: 5, Viewed: "DISMISSED"},
		{Path: "panel_test.go", Status: "added", Added: 30, Viewed: "UNVIEWED"},
	}
	for i := range f.many {
		files = append(files, &protocol.GitFile{Path: fmt.Sprintf("gen/file%03d.go", i), Status: "added", Added: 1, Viewed: "VIEWED"})
	}
	for _, file := range files {
		if v, ok := f.viewed[file.Path]; ok {
			file.Viewed = v
		}
	}
	return &protocol.ForgeDetail{Forge: "github", Ops: reviewOps, Item: f.stack()[1], Body: "Wires the shapes in.", Remote: "origin", Files: files}, nil
}

func (f *reviewForge) Run(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeRun) (string, error) {
	f.mu.Lock()
	f.runs = append(f.runs, req)
	if op := req.GetOp(); op == protocol.ForgeOpViewed || op == protocol.ForgeOpUnviewed {
		if f.viewed == nil {
			f.viewed = map[string]string{}
		}
		for _, p := range req.GetPaths() {
			switch {
			case op == protocol.ForgeOpUnviewed:
				f.viewed[p] = "UNVIEWED"
			case f.dismiss:
				f.viewed[p] = "DISMISSED"
			default:
				f.viewed[p] = "VIEWED"
			}
		}
	}
	wait := f.fetched
	f.mu.Unlock()
	switch req.GetOp() {
	case protocol.ForgeOpFetchPR:
		if wait != nil {
			<-wait
		}
		return f.head, nil
	case protocol.ForgeOpDiff:
		return "diff --git a/panel.go b/panel.go\n+func Panel() {}\n", nil
	}
	return "done", nil
}

// guideAsks is the node's agents, one of them, answering with a guide.
type guideAsks struct {
	mu    sync.Mutex
	asked []plugin.AgentQuestion
	seen  []string // what each ask's folder held, as it ran
}

func (a *guideAsks) Choices() []plugin.AgentChoice {
	return []plugin.AgentChoice{{Agent: "claude", Installed: true, Askable: true}}
}

func (a *guideAsks) Prepare(_ string, q plugin.AgentQuestion) (plugin.Asker, error) {
	return func(ctx context.Context, root string) (string, error) {
		q.Root = root
		return a.ask(ctx, q)
	}, nil
}

func (a *guideAsks) ask(_ context.Context, q plugin.AgentQuestion) (string, error) {
	entries, _ := os.ReadDir(q.Root)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	a.mu.Lock()
	a.asked = append(a.asked, q)
	a.seen = append(a.seen, strings.Join(names, ","))
	a.mu.Unlock()
	return `{"summary":"Wires the shapes into the panel; the risk is in **panel.go**.",
		"sections":[
			{"title":"The panel's new state","kind":"design","explain":"Keeps the shapes per tab.","focus":["panel.go:12 — is the cache cleared?"],"files":["panel.go","nowhere.go"]},
			{"title":"Its tests","kind":"tests","explain":"Covers the tabs.","files":["panel_test.go"]}
		]}`, nil
}

func (a *guideAsks) questions() []plugin.AgentQuestion {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

func startReviewRig(t *testing.T, ff plugin.ForgeHost, asks plugin.AskHost, repo string, folders ...string) *testRig {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir:     dir,
		DataDir: filepath.Join(base, "plugin-data"),
		Poll:    50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS,
		Git:     plugin.LocalGit{},
		Forge:   ff,
		Asks:    asks,
		Projects: func() []plugin.ProjectRoots {
			return []plugin.ProjectRoots{{ID: "p1", Name: "Repo", Roots: []string{repo}}}
		},
		ResolveScope: func(string) plugin.ScopeContext {
			return plugin.ScopeContext{ProjectID: "p1", ProjectName: "Repo", Folders: folders}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		if t.Failed() {
			t.Logf("plugin manager log:\n%s", logs.String())
		}
	})
	r := &testRig{t: t, m: m, cancel: cancel, done: done, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})
	return r
}

func nodeByID(n *protocol.UiNode, suffix string) *protocol.UiNode {
	return findNode(n, func(x *protocol.UiNode) bool { return strings.HasSuffix(x.GetId(), suffix) })
}

// A pull request of a stack shows the stack, opens its others, restacks
// its branches and merges it up to here; its files viewed fold, and are
// marked on the forge; and an agent writes a guide to it in a checkout of
// its head, whose files open its diff.
func TestSourceControlReviewsAPullRequest(t *testing.T) {
	t.Parallel()
	repo, git := initTestRepo(t)
	git("stash", "-u", "-q") // a rebase needs a clean work tree
	for _, b := range []string{"s1", "s2", "s3"} {
		git("branch", b)
	}
	ff := &reviewForge{head: strings.TrimSpace(git("rev-parse", "HEAD"))}
	asks := &guideAsks{}
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	r := startReviewRig(t, ff, asks, repo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "nav") != nil
	})

	// The list says which pull requests are of a stack, and where.
	r.showView(scope, tree, "PRs")
	tree = w.until("the stack in the list", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKindAndText(n, "pill", "Stack 2/3") != nil
	})
	if findByKindAndText(tree, "pill", "Stack 1/3") == nil || findByKindAndText(tree, "pill", "Stack 3/3") == nil {
		t.Fatal("the stack's other pull requests are not marked")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "mako-git", Op: protocol.PluginRun, Command: "open", Scope: scope, Value: "pr:52"}); err != nil {
		t.Fatal(err)
	}
	tree = w.until("the pull request with its stack", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "stack-head") != nil && rowOf(n, "path", "panel_test.go") != nil
	})

	// The stack, top first, down to main; the others open by a tap.
	for _, n := range []string{"st-53", "st-52", "st-51", "st-base"} {
		if nodeByID(tree, "/"+n) == nil {
			t.Fatalf("the stack has no row %s", n)
		}
	}
	if row := nodeByID(tree, "/st-51"); !row.GetTap() {
		t.Fatal("the pull request below does not open")
	}
	if row := nodeByID(tree, "/st-52"); row.GetTap() {
		t.Fatal("the pull request shown opens itself")
	}

	// Files: those viewed folded, one a push changed since said so.
	if rowOf(tree, "path", "panel.go") == nil || findByKindAndText(tree, "pill", "Changed since viewed") == nil {
		t.Fatal("the file changed since it was viewed is not shown as not viewed")
	}
	if v := findByKeySuffix(tree, "pr-viewed"); v == nil || v.GetText() != "Viewed 1" {
		t.Fatalf("pr-viewed = %+v", v)
	}
	if findByKindAndText(tree, "text", "1/3 viewed") == nil {
		t.Fatal("the files do not say how many were viewed")
	}
	box := findByKeySuffix(rowOf(tree, "path", "panel_test.go"), "vw")
	r.sendEvent(scope, box.GetId(), protocol.UiChange, "on", nil)
	if run := waitRun(t, &ff.fakeForge, protocol.ForgeOpViewed); run.GetNumber() != 52 || strings.Join(run.GetPaths(), ",") != "panel_test.go" {
		t.Fatalf("file_viewed = %+v", run)
	}
	tree = w.until("the file folded as viewed", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		v := findByKeySuffix(n, "pr-viewed")
		return v != nil && v.GetText() == "Viewed 2"
	})
	r.sendEvent(scope, findByKeySuffix(tree, "files-all-viewed").GetId(), protocol.UiTap, "", nil)
	waitRunWhere(t, &ff.fakeForge, func(run *protocol.ForgeRun) bool {
		return run.GetOp() == protocol.ForgeOpViewed && strings.Join(run.GetPaths(), ",") == "panel.go"
	})

	// Restacking asks first, then rebases the stack's branches, bottom
	// first, onto main.
	restack := nodeByID(tree, "/stack-restack/restack-push")
	r.sendEvent(scope, restack.GetId(), protocol.UiTap, "", nil)
	tree = w.until("the restack's question", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		d := findByKeySuffix(n, "git-dialog")
		return d != nil && d.GetText() == "Restack and push 3 branches?"
	})
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-confirm").GetId(), protocol.UiTap, "", nil)
	tree = w.until("the restack done", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findNode(n, func(x *protocol.UiNode) bool { return strings.Contains(x.GetText(), "The stack is up to date.") }) != nil
	})

	// Merging up to here merges the one below and this by merge commits,
	// as confirmed: their heads, into main.
	r.sendEvent(scope, findByKeySuffix(tree, "stack-merge").GetId(), protocol.UiTap, "", nil)
	tree = w.until("the merge's question", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		d := findByKeySuffix(n, "git-dialog")
		return d != nil && d.GetText() == "Merge 2 pull requests?"
	})
	if findByKeySuffix(tree, "merge-method") != nil {
		t.Fatal("a stack's merge offers to squash or rebase")
	}
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-submit").GetId(), protocol.UiTap, "", nil)
	if run := waitRun(t, &ff.fakeForge, protocol.ForgeOpMergeStack); !slices.Equal(run.GetNumbers(), []int64{51, 52}) || run.GetMethod() != "merge" ||
		!slices.Equal(run.GetHeads(), []string{"aaaa111", ff.head}) || run.GetBase() != "main" {
		t.Fatalf("stack_merge = %+v", run)
	}

	// The review guide: the head fetched, the change read, and an agent
	// asked in a checkout of the head.
	tree = w.until("the guide's button", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "act-guide")
		return b != nil && !b.GetDisabled() && findByKeySuffix(n, "note-text").GetText() == "done"
	})
	r.sendEvent(scope, findByKeySuffix(tree, "act-guide").GetId(), protocol.UiTap, "", nil)
	if run := waitRun(t, &ff.fakeForge, protocol.ForgeOpFetchPR); run.GetNumber() != 52 {
		t.Fatalf("pr_fetch = %+v", run)
	}
	info := r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool { return p.GetAgentAsk() != nil })
	if _, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "mako-git", Op: protocol.PluginAllowAgent, Key: info.GetAgentAsk().GetId(), Value: protocol.AgentOnce}); err != nil {
		t.Fatal(err)
	}
	tree = w.until("the guide", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "guide-summary") != nil
	})
	qs := asks.questions()
	if len(qs) != 1 {
		t.Fatalf("asked %d times", len(qs))
	}
	q := qs[0]
	if q.Root == repo || !strings.Contains(asks.seen[0], "main.go") || q.Format != "json" ||
		!strings.Contains(q.Prompt, "+func Panel() {}") || !strings.Contains(q.Prompt, "- panel_test.go (added") {
		t.Fatalf("asked in %q (holding %s) as %s:\n%s", q.Root, asks.seen[0], q.Format, q.Prompt)
	}
	if _, err := os.Stat(q.Root); !os.IsNotExist(err) {
		t.Fatalf("the checkout %s is still there: %v", q.Root, err)
	}
	design := findNode(tree, func(n *protocol.UiNode) bool { return n.GetText() == "1. The panel's new state" })
	if design == nil || !design.GetChecked() {
		t.Fatalf("the design section = %+v", design)
	}
	// A file the pull request does not change is left out; one the agent
	// left out is gathered at the end.
	if findNode(tree, func(n *protocol.UiNode) bool { return n.GetText() == "nowhere.go" }) != nil {
		t.Fatal("the guide names a file the pull request does not change")
	}
	if findNode(tree, func(n *protocol.UiNode) bool { return n.GetText() == "3. Other files" }) == nil {
		t.Fatal("shapes.go, left out by the agent, is not in a section of its own")
	}
	file := findNode(tree, func(n *protocol.UiNode) bool { return strings.Contains(n.GetId(), "/gf-panel.go") && n.GetTap() })
	done := r.sendEvent(scope, file.GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "diff" || o[0].GetPath() != "panel.go" || o[0].GetNumber() != 52 {
		t.Fatalf("guide file intents = %+v", o)
	}
	ask := findNode(tree, func(n *protocol.UiNode) bool { return strings.HasSuffix(n.GetId(), "/ask") && n.GetKind() == "button" })
	done = r.sendEvent(scope, ask.GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "draft_message" || !strings.Contains(o[0].GetText(), "## The panel's new state") {
		t.Fatalf("ask intents = %+v", o)
	}
}

// A pull request's guide cancelled as its head is fetched is not asked for;
// a file pushed to as it was marked viewed shows changed since; and a pull
// request of many files viewed shows them in a tree the window takes.
func TestSourceControlReviewEdges(t *testing.T) {
	t.Parallel()
	repo, git := initTestRepo(t)
	ff := &reviewForge{head: strings.TrimSpace(git("rev-parse", "HEAD")), dismiss: true, many: 400, fetched: make(chan struct{})}
	asks := &guideAsks{}
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	r := startReviewRig(t, ff, asks, repo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	w.until("the panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return findByKeySuffix(n, "nav") != nil })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "mako-git", Op: protocol.PluginRun, Command: "open", Scope: scope, Value: "pr:52"}); err != nil {
		t.Fatal(err)
	}
	tree := w.until("the pull request", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return rowOf(n, "path", "panel_test.go") != nil
	})

	// Marked viewed, and pushed to at once: changed since, not viewed.
	r.sendEvent(scope, findByKeySuffix(rowOf(tree, "path", "panel_test.go"), "vw").GetId(), protocol.UiChange, "on", nil)
	waitRun(t, &ff.fakeForge, protocol.ForgeOpViewed)
	w.until("the file changed since it was viewed", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		row := rowOf(n, "path", "panel_test.go")
		box := findByKeySuffix(row, "vw")
		return box != nil && box.GetCheck() == "off" && findByKindAndText(row, "pill", "Changed since viewed") != nil
	})

	// The viewed files, opened, show as many as the tree has room for.
	tree = w.until("the viewed files", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return findByKeySuffix(n, "pr-viewed") != nil })
	r.sendEvent(scope, findByKeySuffix(tree, "pr-viewed").GetId(), protocol.UiChange, "true", nil)
	tree = w.until("the viewed files opened", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "pr-viewed-more") != nil
	})
	rows := 0
	findNode(tree, func(n *protocol.UiNode) bool {
		if strings.Contains(n.GetId(), "/pf-") && n.GetKind() == "row" {
			rows++
		}
		return false
	})
	if rows == 0 || rows > 200 {
		t.Fatalf("%d rows of files", rows)
	}

	// The guide cancelled as the head is fetched: no agent is asked.
	r.sendEvent(scope, findByKeySuffix(tree, "act-guide").GetId(), protocol.UiTap, "", nil)
	waitRun(t, &ff.fakeForge, protocol.ForgeOpFetchPR)
	tree = w.until("the guide being written", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "guide-busy") != nil
	})
	stop := findNode(tree, func(n *protocol.UiNode) bool { return strings.HasSuffix(n.GetId(), "/guide-busy-row/cancel") })
	r.sendEvent(scope, stop.GetId(), protocol.UiTap, "", nil)
	w.until("the guide cancelled", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "guide-busy") == nil
	})
	close(ff.fetched)
	w.until("the fetch done", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "act-guide")
		return b != nil && !b.GetDisabled()
	})
	time.Sleep(300 * time.Millisecond)
	if info := r.waitPlugin("mako-git", func(*protocol.PluginInfo) bool { return true }); info.GetAgentAsk() != nil || len(asks.questions()) > 0 {
		t.Fatalf("an agent was asked for a guide cancelled: %+v", info.GetAgentAsk())
	}
}

// The folder's menu, in a project of several folders, lists them, the one
// shown checked; one tapped asks the window to show it instead.
func TestSourceControlPicksAmongTheProjectsFolders(t *testing.T) {
	t.Parallel()
	repo, git := initTestRepo(t)
	other := filepath.Join(t.TempDir(), "docs-site")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	ff := &reviewForge{head: strings.TrimSpace(git("rev-parse", "HEAD"))}
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	r := startReviewRig(t, ff, &guideAsks{}, repo, repo, other)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the folder's menu", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "folder-menu") != nil
	})
	menu := findByKeySuffix(tree, "folder-menu")
	item := func(name string) *protocol.UiNode {
		return findNode(menu, func(n *protocol.UiNode) bool { return n.GetKind() == "menu_item" && n.GetText() == name })
	}
	here, there := item(filepath.Base(repo)), item("docs-site")
	if here == nil || there == nil || !here.GetChecked() || there.GetChecked() {
		t.Fatalf("the folder's menu: %+v", menu)
	}
	done := r.sendEvent(scope, there.GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "repo" || o[0].GetFolder() != other {
		t.Fatalf("intents %+v", o)
	}
}

type deepStackForge struct {
	fakeForge
	count  int
	checks int
	comms  int
	steps  int
}

func (f *deepStackForge) stackItems() []*protocol.ForgeItem {
	items := make([]*protocol.ForgeItem, 0, f.count)
	for i := 1; i <= f.count; i++ {
		base := "main"
		if i > 1 {
			base = fmt.Sprintf("stack-%02d", i-1)
		}
		items = append(items, &protocol.ForgeItem{
			Kind:    protocol.ForgePR,
			Number:  int64(100 + i),
			Title:   fmt.Sprintf("Stack PR %02d", i),
			State:   "OPEN",
			Head:    fmt.Sprintf("stack-%02d", i),
			Base:    base,
			HeadOid: fmt.Sprintf("%07x", 0xabc0000+i),
			Checks:  "success",
		})
	}
	return items
}

func (f *deepStackForge) List(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	if req.GetKind() != protocol.ForgePR {
		return &protocol.ForgeItems{Forge: "github", Ops: reviewOps}, nil
	}
	return &protocol.ForgeItems{Forge: "github", Ops: reviewOps, Items: f.stackItems()}, nil
}

func (f *deepStackForge) View(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	if req.GetKind() == protocol.ForgeRuns {
		checks := make([]*protocol.ForgeCheck, 0, f.checks)
		for i := range f.checks {
			steps := make([]*protocol.ForgeStep, 0, f.steps)
			for k := range f.steps {
				steps = append(steps, &protocol.ForgeStep{
					Name:       fmt.Sprintf("Step %d-%d", i, k),
					Status:     "completed",
					Conclusion: "failure",
				})
			}
			checks = append(checks, &protocol.ForgeCheck{
				Name:       fmt.Sprintf("job-%02d", i),
				Status:     "completed",
				Conclusion: "failure",
				Steps:      steps,
			})
		}
		return &protocol.ForgeDetail{
			Forge: "github",
			Ops:   []string{protocol.ForgeOpRerun, protocol.ForgeOpCancel},
			Item: &protocol.ForgeItem{
				Kind:     protocol.ForgeRuns,
				Number:   req.GetNumber(),
				Title:    "Huge CI run",
				Workflow: "CI",
				State:    "completed",
				Checks:   "failure",
				Head:     "main",
			},
			Checks: checks,
		}, nil
	}
	items := f.stackItems()
	picked := items[len(items)-1]
	for _, it := range items {
		if it.GetNumber() == req.GetNumber() {
			picked = it
			break
		}
	}
	checks := make([]*protocol.ForgeCheck, 0, f.checks)
	for i := range f.checks {
		checks = append(checks, &protocol.ForgeCheck{
			Name:       fmt.Sprintf("check-%03d", i),
			Workflow:   "CI",
			Status:     "completed",
			Conclusion: "success",
		})
	}
	comments := make([]*protocol.ForgeComment, 0, f.comms)
	for i := range f.comms {
		comments = append(comments, &protocol.ForgeComment{
			Author: "rev",
			Body:   fmt.Sprintf("Comment #%d", i),
		})
	}
	files := make([]*protocol.GitFile, 0, 200)
	for i := range 200 {
		files = append(files, &protocol.GitFile{
			Path:   fmt.Sprintf("pkg/f%03d.go", i),
			Status: "modified",
			Added:  5,
			Viewed: "UNVIEWED",
		})
	}
	return &protocol.ForgeDetail{
		Forge:    "github",
		Ops:      reviewOps,
		Item:     picked,
		Body:     "Deep stack PR",
		Remote:   "origin",
		Files:    files,
		Checks:   checks,
		Comments: comments,
	}, nil
}

// Regression test: a stack with 17 open PRs (> MAX_STACK=16) is flagged as
// truncated and blocked from stack_merge and restack instead of silently
// truncating to PRs #2..#17. Also verifies large PR and Actions run details
// stay safely within uiblock.maxNodes(2000).
func TestSourceControlBlocksTruncated17PRStackAndBoundsDetailNodes(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	ff := &deepStackForge{count: 17, checks: 80, comms: 150, steps: 25}
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	r := startReviewRig(t, ff, &guideAsks{}, repo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	w.until("panel ready", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "nav") != nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := r.m.Act(ctx, &protocol.PluginAction{
		PluginId: "mako-git",
		Op:       protocol.PluginRun,
		Command:  "open",
		Scope:    scope,
		Value:    "pr:117",
	}); err != nil {
		t.Fatal(err)
	}
	tree := w.until("PR #117 with stack loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "stack-merge") != nil && findByKeySuffix(n, "conv-more") != nil && findByKeySuffix(n, "checks-more") != nil
	})
	if count := countTreeNodes(tree); count > 2000 {
		t.Fatalf("large PR detail tree has %d nodes; want <= 2000", count)
	}

	// Expand all PR files and verify still <= 2000 nodes.
	if more := findByKeySuffix(tree, "pr-files-more"); more != nil {
		r.sendEvent(scope, more.GetId(), protocol.UiTap, "", nil)
		tree = w.until("PR files expanded within budget", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "stack-merge") != nil && countTreeNodes(n) <= 2000
		})
	}

	// Attempting stack_merge on 17-PR stack is blocked with a clear error note.
	r.sendEvent(scope, findByKeySuffix(tree, "stack-merge").GetId(), protocol.UiTap, "", nil)
	tree = w.until("17-PR stack merge blocked note", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		note := findByKeySuffix(n, "note-text")
		return note != nil && note.GetText() == "This stack has more than 16 pull requests and cannot be moved as a whole."
	})
	if findByKeySuffix(tree, "git-dialog") != nil {
		t.Fatal("merge dialog must not open for a truncated 17-PR stack")
	}
	for _, run := range ff.ran() {
		if run.GetOp() == protocol.ForgeOpMergeStack {
			t.Fatalf("stack_merge must not execute on truncated 17-PR stack: %+v", run)
		}
	}

	// Attempting restack on 17-PR stack is also blocked.
	r.sendEvent(scope, findByKeySuffix(tree, "note-dismiss").GetId(), protocol.UiTap, "", nil)
	w.until("note dismissed", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "note-text") == nil
	})
	restack := nodeByID(tree, "/stack-restack/restack")
	r.sendEvent(scope, restack.GetId(), protocol.UiTap, "", nil)
	w.until("17-PR restack blocked note", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		note := findByKeySuffix(n, "note-text")
		return note != nil && note.GetText() == "This stack has more than 16 pull requests and cannot be moved as a whole."
	})

	// Huge Actions run (80 failed jobs x 25 steps = 2000 steps) renders within maxNodes(2000).
	if _, err := r.m.Act(ctx, &protocol.PluginAction{
		PluginId: "mako-git",
		Op:       protocol.PluginRun,
		Command:  "open",
		Scope:    scope,
		Value:    "run:9901",
	}); err != nil {
		t.Fatal(err)
	}
	runTree := w.until("huge Actions run rendered within budget", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "steps-more") != nil
	})
	if count := countTreeNodes(runTree); count > 2000 {
		t.Fatalf("huge Actions run tree has %d nodes; want <= 2000", count)
	}
}

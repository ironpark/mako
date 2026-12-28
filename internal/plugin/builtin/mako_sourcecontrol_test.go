package builtin_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeForge is a repository's forge: a pull request, an issue, and two runs
// of one commit, one failed, and what was asked of it.
type fakeForge struct {
	mu    sync.Mutex
	runs  []*protocol.ForgeRun
	list  []string
	views int
}

// reads are how many lists and items the forge was asked for.
func (f *fakeForge) reads() (lists, views int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.list), f.views
}

var _ plugin.ForgeActions = (*fakeForge)(nil)

func (f *fakeForge) BranchStatus(context.Context, plugin.GitTarget, string) (*plugin.ForgeBranch, error) {
	return &plugin.ForgeBranch{Forge: "github", Runs: 2, RunsState: "failure", RunID: 9007199254740993, RunHead: "c0ffee1234", URL: "https://github.com/o/r"}, nil
}

func (f *fakeForge) PullRequestDetail(context.Context, plugin.GitTarget, int32) (*plugin.ForgePRDetail, error) {
	return &plugin.ForgePRDetail{Forge: "github"}, nil
}

func (f *fakeForge) FailedLogs(context.Context, plugin.GitTarget, int64, int32) (*plugin.ForgeFailedLogs, error) {
	return &plugin.ForgeFailedLogs{Logs: "--- FAIL: TestThing\nexpected 1, got 2", Workflow: "Android", Head: "main", URL: "https://github.com/o/r/actions/runs/9007199254740995"}, nil
}

var fakePR = &protocol.ForgeItem{Kind: protocol.ForgePR, Number: 43, Title: "run pull request Auto-fix in the daemon", Author: "DPS0340",
	State: "OPEN", Url: "https://github.com/o/r/pull/43", Head: "feat/daemon-autofix", Base: "main", HeadOid: "beef00112233", Checks: "pending"}

func (f *fakeForge) List(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	f.mu.Lock()
	f.list = append(f.list, req.GetKind()+":"+req.GetState())
	f.mu.Unlock()
	ops := []string{
		protocol.ForgeOpCreatePR, protocol.ForgeOpCheckout, protocol.ForgeOpComment, protocol.ForgeOpReview,
		protocol.ForgeOpRerun, protocol.ForgeOpCancel, protocol.ForgeOpFailedLogs,
		protocol.ForgeOpCreateRelease, protocol.ForgeOpDeleteRelease,
	}
	switch req.GetKind() {
	case protocol.ForgePR:
		return &protocol.ForgeItems{Forge: "github", Ops: ops, Items: []*protocol.ForgeItem{fakePR}}, nil
	case protocol.ForgeIssue:
		return &protocol.ForgeItems{Forge: "github", Ops: ops, Items: []*protocol.ForgeItem{{Kind: protocol.ForgeIssue, Number: 39, Title: "ask a side question", Author: "DPS0340", State: "OPEN"}}}, nil
	case protocol.ForgeRelease:
		return &protocol.ForgeItems{Forge: "github", Ops: ops, Items: []*protocol.ForgeItem{
			{Kind: protocol.ForgeRelease, Number: 9007199254740997, Tag: "v0.12.0", Title: "Mako v0.12.0", Author: "ironpark", State: "published", Latest: true, Assets: 2, Head: "main", Url: "https://github.com/o/r/releases/tag/v0.12.0"},
			{Kind: protocol.ForgeRelease, Number: 9007199254740996, Tag: "v0.12.0-rc.1", Title: "RC1", Author: "ironpark", State: "prerelease", Prerelease: true, Assets: 1, Head: "main", Url: "https://github.com/o/r/releases/tag/v0.12.0-rc.1"},
		}}, nil
	}
	return &protocol.ForgeItems{Forge: "github", Ops: ops, Items: []*protocol.ForgeItem{
		{Kind: protocol.ForgeRuns, Number: 9007199254740993, Title: "chore: move to fswatch", Workflow: "Go", State: "completed", Checks: "success", Head: "main", HeadOid: "c0ffee1234", Event: "push"},
		{Kind: protocol.ForgeRuns, Number: 9007199254740995, Title: "chore: move to fswatch", Workflow: "Android", State: "completed", Checks: "failure", Head: "main", HeadOid: "c0ffee1234", Event: "push"},
	}}, nil
}

var fakePRBody = strings.Repeat("Runs **Auto-fix** in the daemon. ", 22) + "\n\n![preview](https://github.com/user-attachments/assets/pr)"

const fakeIssueBody = `Ask without interrupting.
<img width="480" alt="screenshot" src="https://github.com/user-attachments/assets/issue" />`

func (f *fakeForge) View(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	f.mu.Lock()
	f.views++
	f.mu.Unlock()
	switch req.GetKind() {
	case protocol.ForgePR:
		return &protocol.ForgeDetail{Forge: "github", Ops: []string{protocol.ForgeOpCheckout, protocol.ForgeOpComment}, Item: fakePR, Body: fakePRBody,
			Files:    []*protocol.GitFile{{Path: "internal/daemon/plugin_agents.go", Status: "modified", Added: 108, Removed: 1}},
			Checks:   []*protocol.ForgeCheck{{Name: "check", Workflow: "Go", Status: "completed", Conclusion: "success", Url: "https://github.com/o/r/runs/1"}},
			Comments: []*protocol.ForgeComment{{Author: "rev", Body: "Split this.", Review: "CHANGES_REQUESTED"}, {Author: "rev", Body: "Off by one.", Path: "x.go", Line: 12}}}, nil
	case protocol.ForgeRuns:
		return &protocol.ForgeDetail{Forge: "github", Ops: []string{protocol.ForgeOpRerun, protocol.ForgeOpCancel},
			Item: &protocol.ForgeItem{Kind: protocol.ForgeRuns, Number: req.GetNumber(), Title: "chore: move to fswatch", Workflow: "Android", State: "completed", Checks: "failure", Head: "main",
				Started: protocol.Time(runStart), Updated: protocol.Time(runStart.Add(134 * time.Second))},
			Checks: []*protocol.ForgeCheck{{Name: "build", Status: "completed", Conclusion: "failure",
				Started: protocol.Time(runStart), Completed: protocol.Time(runStart.Add(2 * time.Minute)),
				Steps: []*protocol.ForgeStep{
					{Name: "Set up job", Status: "completed", Conclusion: "success", Started: protocol.Time(runStart), Completed: protocol.Time(runStart.Add(2 * time.Second))},
					{Name: "Run tests", Status: "completed", Conclusion: "failure", Started: protocol.Time(runStart.Add(2 * time.Second)), Completed: protocol.Time(runStart.Add(2 * time.Minute))},
				}}}}, nil
	case protocol.ForgeRelease:
		return &protocol.ForgeDetail{
			Forge: "github",
			Ops:   []string{protocol.ForgeOpCreateRelease, protocol.ForgeOpDeleteRelease},
			Item: &protocol.ForgeItem{
				Kind:   protocol.ForgeRelease,
				Number: req.GetNumber(),
				Tag:    "v0.12.0",
				Title:  "Mako v0.12.0",
				Author: "ironpark",
				State:  "published",
				Latest: true,
				Assets: 2,
				Head:   "main",
				Url:    "https://github.com/o/r/releases/tag/v0.12.0",
			},
			Body: "## Changes\n- Added Releases tab",
			Assets: []*protocol.ForgeAsset{
				{Name: "mako-darwin.zip", Size: 1572864, Downloads: 42, Url: "https://github.com/o/r/releases/download/v0.12.0/mako-darwin.zip"},
				{Name: "checksums.txt", Size: 512, Downloads: 1, Url: "https://github.com/o/r/releases/download/v0.12.0/checksums.txt"},
			},
		}, nil
	}
	return &protocol.ForgeDetail{Forge: "github", Item: &protocol.ForgeItem{Kind: protocol.ForgeIssue, Number: 39, Title: "ask a side question", State: "OPEN", Url: "https://github.com/o/r/issues/39"}, Body: fakeIssueBody}, nil
}

func (f *fakeForge) Run(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeRun) (string, error) {
	f.mu.Lock()
	f.runs = append(f.runs, req)
	f.mu.Unlock()
	if req.GetOp() == protocol.ForgeOpCreatePR {
		return "https://github.com/o/r/pull/44\n", nil
	}
	if req.GetOp() == protocol.ForgeOpCreateRelease {
		return "https://github.com/o/r/releases/tag/" + req.GetTag() + "\n", nil
	}
	return "done", nil
}

func (f *fakeForge) ran() []*protocol.ForgeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*protocol.ForgeRun(nil), f.runs...)
}

func startSourceControlRig(t *testing.T, ff *fakeForge) *testRig {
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

// runStart is when the fake forge's run started.
var runStart = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

func waitRun(t *testing.T, ff *fakeForge, op string) *protocol.ForgeRun {
	t.Helper()
	return waitRunWhere(t, ff, func(r *protocol.ForgeRun) bool { return r.GetOp() == op })
}

func waitRunWhere(t *testing.T, ff *fakeForge, match func(*protocol.ForgeRun) bool) *protocol.ForgeRun {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range ff.ran() {
			if match(r) {
				return r
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the forge was never asked that; it was asked %v", ff.ran())
	return nil
}

// The source control panel lists the forge's pull requests, shows one in
// full, and acts on it; groups runs by commit, handing a failed one's logs
// to a session; opens what the window asks; and opens a pull request.
func TestSourceControlForgeTabs(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	ff := &fakeForge{}
	r := startSourceControlRig(t, ff)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "nav") != nil && findByKeySuffix(n, "forge-runs") != nil
	})

	// The forge line, with no pull request: the forge and its failed
	// runs; on main, the branch pull requests go into, none to open.
	if name := findByKeySuffix(tree, "forge-name"); name == nil || name.GetText() != "github.com/o/r" {
		t.Fatalf("forge-name = %+v", name)
	}
	if c := findByKeySuffix(tree, "forge-create-pr"); c != nil {
		t.Fatalf("main offers to open a pull request: %+v", c)
	}
	runs := findByKeySuffix(tree, "forge-runs")
	if label := findByKeySuffix(runs, "label"); runs == nil || !runs.GetTap() || label == nil || label.GetText() != "Failed" || label.GetTone() != "danger" {
		t.Fatalf("forge-runs = %+v", runs)
	}

	// 1. Pull requests, listed, and one opened in full.
	r.showView(scope, tree, "PRs")
	tree = w.until("the pull requests", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKindAndText(n, "text", "run pull request Auto-fix in the daemon") != nil
	})
	row := findNode(tree, func(n *protocol.UiNode) bool {
		return n.GetKind() == "row" && n.GetTap() && strings.Contains(n.GetId(), "it-pr-43")
	})
	if row == nil || row.GetContextMenu() != "forge-pr" {
		t.Fatalf("pull request row = %+v", row)
	}
	r.sendEvent(scope, row.GetId(), protocol.UiTap, "", nil)
	tree = w.until("the pull request in full", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "item-title") != nil && rowOf(n, "path", "internal/daemon/plugin_agents.go") != nil
	})
	if back := findByKeySuffix(tree, "item-back"); back == nil || back.GetText() != "#43" {
		t.Fatalf("item-back = %+v", back)
	}
	if rowOf(tree, "name", "Go / check") == nil || findByKeySuffix(tree, "act-review") == nil {
		t.Fatal("the checks, or sending the review, are missing")
	}

	// Its file opens as the pull request's diff, at its head.
	file := rowOf(tree, "path", "internal/daemon/plugin_agents.go")
	done := r.sendEvent(scope, file.GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "diff" || o[0].GetNumber() != 43 || o[0].GetCommit() != "beef00112233" {
		t.Fatalf("file intents = %+v", o)
	}

	// The review goes to a session as a draft, its line comments in it.
	done = r.sendEvent(scope, findByKeySuffix(tree, "act-review").GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "draft_message" ||
		!strings.Contains(o[0].GetText(), "- x.go:12 (rev): Off by one.") || strings.Contains(o[0].GetText(), "Thanks") {
		t.Fatalf("review intents = %+v", o)
	}

	// A new session in a worktree, at the pull request's head.
	done = r.sendEvent(scope, findByKeySuffix(tree, "act-session").GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "new_session" || !o[0].GetWorktree() || o[0].GetBranch() != "pr-43" || o[0].GetNumber() != 43 {
		t.Fatalf("session intents = %+v", o)
	}

	// Checking it out, and commenting.
	r.sendEvent(scope, findByKeySuffix(tree, "act-checkout").GetId(), protocol.UiTap, "", nil)
	if run := waitRun(t, ff, protocol.ForgeOpCheckout); run.GetNumber() != 43 {
		t.Fatalf("checkout = %+v", run)
	}
	tree = w.until("the checkout done", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		c := findByKeySuffix(n, "cmp-comment")
		return c != nil && !c.GetDisabled() && findByKeySuffix(n, "note-text").GetText() == "done"
	})
	cmp := findByKeySuffix(tree, "forge-comment")
	r.sendEvent(scope, findByKeySuffix(tree, "cmp-comment").GetId(), protocol.UiTap, "", map[string]string{cmp.GetId(): "Looks good"})
	if run := waitRun(t, ff, protocol.ForgeOpComment); run.GetBody() != "Looks good" || run.GetKind() != protocol.ForgePR || run.GetNumber() != 43 {
		t.Fatalf("comment = %+v", run)
	}

	// 2. Actions: one row a commit, its workflows chips; the failed run's
	// logs go to a session.
	tree = w.until("back to the list", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "item-back")
		return b != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "item-back").GetId(), protocol.UiTap, "", nil)
	tree = w.until("the list again", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "list-new-pr") != nil
	})
	r.showView(scope, tree, "Actions")
	// A workflow is its icon and name, tapped to open it.
	runRow := func(n *protocol.UiNode, name string) *protocol.UiNode {
		return findNode(n, func(r *protocol.UiNode) bool {
			return r.GetKind() == "row" && strings.Contains(r.GetId(), "/run-") && findByKindAndText(r, "text", name) != nil
		})
	}
	tree = w.until("the runs", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return runRow(n, "Android") != nil
	})
	groups := 0
	findNode(tree, func(n *protocol.UiNode) bool {
		if n.GetKind() == "list" && strings.Contains(n.GetId(), "/grp-") && !strings.Contains(n.GetId()[strings.LastIndex(n.GetId(), "/grp-")+1:], "/") {
			groups++
		}
		return false
	})
	if groups != 1 {
		t.Fatalf("%d run groups, want the commit's one", groups)
	}
	if row := runRow(tree, "Android"); !row.GetTap() || row.GetContextMenu() != "forge-run" || findByKindAndText(row, "text", "Android").GetTone() != "danger" {
		t.Fatalf("Android run = %+v", row)
	}
	logs := findNode(tree, func(n *protocol.UiNode) bool { return strings.HasSuffix(n.GetId(), "/logs") && n.GetKind() == "button" })
	done = r.sendEvent(scope, logs.GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "draft_message" || !strings.Contains(o[0].GetText(), "expected 1, got 2") || !strings.Contains(o[0].GetText(), "Android") {
		t.Fatalf("logs intents = %+v", o)
	}

	// A run's context menu runs it again, the run its argument.
	rerun := findNode(tree, func(n *protocol.UiNode) bool { return strings.HasSuffix(n.GetId(), "/forge-run/rerun") })
	r.sendEvent(scope, rerun.GetId(), protocol.UiTap, "9007199254740993", nil)
	if run := waitRun(t, ff, protocol.ForgeOpRerun); run.GetNumber() != 9007199254740993 || run.GetFailed() {
		t.Fatalf("rerun from the menu = %+v", run)
	}

	// 3. The window asks the panel to open a run, and a new pull request.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "mako-git", Op: protocol.PluginRun, Command: "open", Scope: scope, Value: "run:9007199254740995"}); err != nil {
		t.Fatal(err)
	}
	tree = w.until("the run in full", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "item-back")
		return b != nil && b.GetText() == "Android" && findByKeySuffix(n, "act-rerun-failed") != nil
	})
	// It says how long it ran, its failed job's, and the job's steps.
	if st := findByKeySuffix(tree, "state"); st == nil || st.GetText() != "Failed · 2m 14s" {
		t.Fatalf("run state = %+v", st)
	}
	if findByKindAndText(tree, "text", "2m 0s") == nil || findByKindAndText(tree, "text", "Run tests") == nil || findByKindAndText(tree, "text", "1m 58s") == nil {
		t.Fatal("the failed job's time, or its steps, are missing")
	}
	if findByKeySuffix(tree, "act-logs") == nil {
		t.Fatal("a failed run's page does not lead with its logs")
	}
	r.sendEvent(scope, findByKeySuffix(tree, "act-rerun-failed").GetId(), protocol.UiTap, "", nil)
	if run := waitRunWhere(t, ff, func(r *protocol.ForgeRun) bool {
		return r.GetOp() == protocol.ForgeOpRerun && r.GetNumber() == 9007199254740995
	}); !run.GetFailed() {
		t.Fatalf("rerun = %+v", run)
	}
	if _, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "mako-git", Op: protocol.PluginRun, Command: "open", Scope: scope, Value: "create_pr"}); err != nil {
		t.Fatal(err)
	}
	tree = w.until("the new pull request dialog", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		d := findByKeySuffix(n, "git-dialog")
		return d != nil && d.GetText() == "New pull request"
	})
	title, base := findByKeySuffix(tree, "pr-title"), findByKeySuffix(tree, "pr-base")
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-submit").GetId(), protocol.UiTap, "", map[string]string{title.GetId(): "Merge the panels", base.GetId(): "main"})
	if run := waitRun(t, ff, protocol.ForgeOpCreatePR); run.GetTitle() != "Merge the panels" || run.GetBase() != "main" || run.GetNumber() != 0 {
		t.Fatalf("pr_create = %+v", run)
	}
	// The new pull request, as the forge answered with it, opens.
	w.until("the new pull request opened", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "item-back")
		return b != nil && b.GetText() == "#44" && findByKeySuffix(n, "git-dialog") == nil
	})

	// 4. The command is the window's alone, never in its palette.
	for _, p := range r.m.List() {
		if p.GetId() == "mako-git" && len(p.GetCommands()) != 0 {
			t.Fatalf("listed commands %v", p.GetCommands())
		}
	}
}

// A conflicted file is listed apart, to hand to an agent.
func TestSourceControlConflictsGoToAnAgent(t *testing.T) {
	t.Parallel()
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:      "/tmp/fake-repo",
			Branch:    "main",
			Files:     []*protocol.GitFile{{Path: "internal/daemon/plugin_git.go", Status: "conflicted"}},
			Operation: "merge",
		},
		history: &protocol.GitHistory{Current: "abc1234", Fingerprint: "fp", Commits: []*protocol.GitCommit{{Hash: "abc1234", Subject: "Start"}}},
	}
	base := t.TempDir()
	m := plugin.New(plugin.Config{
		Dir:     filepath.Join(base, "plugins"),
		DataDir: filepath.Join(base, "data"),
		Poll:    50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS,
		Git:     fg,
	})
	if err := os.MkdirAll(filepath.Join(base, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() { defer close(doneCh); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-doneCh })
	r := &testRig{t: t, m: m, cancel: cancel, done: doneCh, logs: &syncBuffer{}}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning
	})
	scope := protocol.FolderScope(protocol.LocalScopeNode, "/tmp/fake-repo")
	w := r.watch(scope, "en", plugin.View{})
	tree := w.until("the conflicts", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "conflicts-section") != nil
	})
	resolve := findNode(tree, func(n *protocol.UiNode) bool { return strings.HasSuffix(n.GetId(), "/resolve") })
	done := r.sendEvent(scope, resolve.GetId(), protocol.UiTap, "", nil)
	if o := done.GetOpen(); len(o) != 1 || o[0].GetKind() != "draft_message" || !strings.Contains(o[0].GetText(), "merge conflict in internal/daemon/plugin_git.go") {
		t.Fatalf("resolve intents = %+v", o)
	}
}

// Going back to a list, or opening again a pull request read a moment ago,
// shows what was read without asking the forge again: the click does not
// wait on the network.
func TestSourceControlClicksShowWhatWasRead(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	ff := &fakeForge{}
	r := startSourceControlRig(t, ff)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return findByKeySuffix(n, "nav") != nil })
	r.showView(scope, tree, "PRs")
	prRow := func(n *protocol.UiNode) *protocol.UiNode {
		return findNode(n, func(x *protocol.UiNode) bool {
			return x.GetKind() == "row" && x.GetTap() && strings.Contains(x.GetId(), "it-pr-43")
		})
	}
	tree = w.until("the pull requests", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return prRow(n) != nil })
	open := func() {
		r.sendEvent(scope, prRow(tree).GetId(), protocol.UiTap, "", nil)
		tree = w.until("the pull request", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "item-title") != nil
		})
	}
	back := func() {
		r.sendEvent(scope, findByKeySuffix(tree, "item-back").GetId(), protocol.UiTap, "", nil)
		tree = w.until("the list again", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return prRow(n) != nil })
	}
	open()
	lists, views := ff.reads()
	if views != 1 {
		t.Fatalf("the pull request was read %d times; want once", views)
	}
	back()
	open()
	back()
	if l, v := ff.reads(); l != lists || v != views {
		t.Fatalf("going back and opening again read %d lists and %d items more; want none", l-lists, v-views)
	}
}

// The Releases tab lists releases, shows release notes and downloadable assets,
// creates new releases from a dialog, and deletes a release after confirmation.
func TestSourceControlReleases(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	ff := &fakeForge{}
	r := startSourceControlRig(t, ff)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "nav") != nil && findByKeySuffix(n, "forge-runs") != nil
	})

	// 1. Switch to Releases tab and verify release rows and badges.
	r.showView(scope, tree, "Releases")
	tree = w.until("the releases list", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKindAndText(n, "text", "Mako v0.12.0") != nil
	})
	row := findNode(tree, func(n *protocol.UiNode) bool {
		return n.GetKind() == "row" && n.GetTap() && strings.Contains(n.GetId(), "it-release-9007199254740997")
	})
	if row == nil || row.GetContextMenu() != "forge-release" || row.GetContextArg() != "9007199254740997" {
		t.Fatalf("release row = %+v", row)
	}
	if findByKindAndText(row, "chip", "v0.12.0") == nil || findByKindAndText(row, "pill", "Latest") == nil {
		t.Fatalf("release row missing tag chip or Latest pill: %+v", row)
	}
	if findByKindAndText(tree, "pill", "Pre-release") == nil {
		t.Fatal("prerelease pill missing from list")
	}

	// 2. Open release in full, verify notes and assets, tap an asset to download.
	r.sendEvent(scope, row.GetId(), protocol.UiTap, "", nil)
	tree = w.until("the release detail", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "item-body") != nil && findByKindAndText(n, "text", "mako-darwin.zip") != nil
	})
	if back := findByKeySuffix(tree, "item-back"); back == nil || back.GetText() != "v0.12.0" {
		t.Fatalf("item-back = %+v", back)
	}
	if body := findByKeySuffix(tree, "item-body"); body == nil || !strings.Contains(body.GetText(), "Added Releases tab") {
		t.Fatalf("item-body = %+v", body)
	}
	if findByKindAndText(tree, "text", "1.5 MB · 42 downloads") == nil {
		t.Fatal("asset size/downloads metadata missing")
	}
	assetRow := rowOf(tree, "name", "mako-darwin.zip")
	done := r.sendEvent(scope, assetRow.GetId(), protocol.UiTap, "", nil)
	if got := done.GetOpenUrl(); got != "https://github.com/o/r/releases/download/v0.12.0/mako-darwin.zip" {
		t.Fatalf("asset tap openUrl = %q", got)
	}

	// 3. Delete release via item-more menu -> confirm dialog -> closes detail view.
	delItem := findNode(tree, func(n *protocol.UiNode) bool {
		return strings.HasSuffix(n.GetId(), "/item-more/delete")
	})
	if delItem == nil {
		t.Fatal("delete release menu item missing in detail header")
	}
	r.sendEvent(scope, delItem.GetId(), protocol.UiTap, "", nil)
	tree = w.until("delete release confirm dialog", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		d := findByKeySuffix(n, "git-dialog")
		return d != nil && d.GetText() == "Delete release v0.12.0?"
	})
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-confirm").GetId(), protocol.UiTap, "", nil)
	if run := waitRun(t, ff, protocol.ForgeOpDeleteRelease); run.GetNumber() != 9007199254740997 {
		t.Fatalf("release_delete = %+v", run)
	}
	tree = w.until("returned to releases list after delete", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "list-new-release") != nil && findByKeySuffix(n, "git-dialog") == nil
	})

	// 4. Open New Release dialog, validate empty tag, then create release.
	r.sendEvent(scope, findByKeySuffix(tree, "list-new-release").GetId(), protocol.UiTap, "", nil)
	tree = w.until("new release dialog", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		d := findByKeySuffix(n, "git-dialog")
		return d != nil && d.GetText() == "New release"
	})
	// Submitting with empty tag shows validation error.
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-submit").GetId(), protocol.UiTap, "", nil)
	tree = w.until("tag required error", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		errNode := findByKeySuffix(n, "dlg-err")
		return errNode != nil && errNode.GetText() == "Enter a tag name."
	})
	tagIn := findByKeySuffix(tree, "rel-tag")
	targetIn := findByKeySuffix(tree, "rel-target")
	titleIn := findByKeySuffix(tree, "rel-title")
	bodyIn := findByKeySuffix(tree, "rel-body")
	genBox := findByKeySuffix(tree, "rel-gen-notes")
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-submit").GetId(), protocol.UiTap, "", map[string]string{
		tagIn.GetId():    "v0.13.0",
		targetIn.GetId(): "main",
		titleIn.GetId():  "Mako v0.13.0",
		bodyIn.GetId():   "What's new",
		genBox.GetId():   "on",
	})
	if run := waitRun(t, ff, protocol.ForgeOpCreateRelease); run.GetTag() != "v0.13.0" || run.GetBase() != "main" || run.GetTitle() != "Mako v0.13.0" || run.GetBody() != "What's new" || !run.GetGenerateNotes() {
		t.Fatalf("release_create = %+v", run)
	}
	w.until("release created note", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		note := findByKeySuffix(n, "note-text")
		return note != nil && strings.Contains(note.GetText(), "https://github.com/o/r/releases/tag/v0.13.0")
	})
}

func TestSourceControlDescriptionsAlwaysVisible(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	r := startSourceControlRig(t, &fakeForge{})
	w := r.watch(scope, "en", plugin.View{})
	w.until("panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return findByKeySuffix(n, "nav") != nil })
	for _, tc := range []struct{ command, body string }{{"issue:39", fakeIssueBody}, {"pr:43", fakePRBody}} {
		if _, err := r.m.Act(context.Background(), &protocol.PluginAction{PluginId: "mako-git", Op: protocol.PluginRun, Command: "open", Scope: scope, Value: tc.command}); err != nil {
			t.Fatal(err)
		}
		tree := w.until(tc.command, func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "item-body").GetText() == tc.body
		})
		pad := findByKeySuffix(tree, "item-body-pad")
		if len(pad.GetChildren()) != 1 || pad.GetChildren()[0].GetKind() != "markdown" || pad.GetChildren()[0].GetText() != tc.body {
			t.Fatalf("%s description should render directly with its image: %v", tc.command, pad)
		}
	}
}

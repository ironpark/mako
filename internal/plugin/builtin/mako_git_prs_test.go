package builtin_test

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/qngg"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/protocol"
)

// fakeMultiPRForgeHost is a forge whose branch has several pull requests,
// each read in full by its number.
type fakeMultiPRForgeHost struct {
	mu      sync.Mutex
	branch  *plugin.ForgeBranch
	details map[int32]*plugin.ForgePRDetail
	read    []int32 // the pull requests read in full, in order
}

func (f *fakeMultiPRForgeHost) BranchStatus(_ context.Context, _ plugin.GitTarget, _ string) (*plugin.ForgeBranch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *f.branch
	cp.PRs = slices.Clone(f.branch.PRs)
	return &cp, nil
}

func (f *fakeMultiPRForgeHost) PullRequestDetail(_ context.Context, _ plugin.GitTarget, number int32) (*plugin.ForgePRDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read = append(f.read, number)
	cp := *f.details[number]
	cp.CheckItems = slices.Clone(cp.CheckItems)
	cp.Comments = slices.Clone(cp.Comments)
	return &cp, nil
}

func (f *fakeMultiPRForgeHost) FailedLogs(_ context.Context, _ plugin.GitTarget, _ int64, _ int32) (*plugin.ForgeFailedLogs, error) {
	return &plugin.ForgeFailedLogs{Logs: "--- FAIL: TestBackport", Workflow: "CI"}, nil
}

var _ plugin.ForgeActions = (*fakeMultiPRForgeHost)(nil)

func (f *fakeMultiPRForgeHost) List(_ context.Context, _ plugin.GitTarget, _ *protocol.ForgeList) (*protocol.ForgeItems, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var items []*protocol.ForgeItem
	for _, pr := range f.branch.PRs {
		items = append(items, &protocol.ForgeItem{
			Kind: protocol.ForgePR, Number: int64(pr.Number), Title: pr.Title, Author: pr.Author,
			State: pr.State, Draft: pr.Draft, Head: pr.Head, Base: pr.Base, Checks: pr.Checks,
		})
	}
	return &protocol.ForgeItems{Forge: f.branch.Forge, Items: items}, nil
}

func (f *fakeMultiPRForgeHost) View(_ context.Context, _ plugin.GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := int32(req.GetNumber())
	if d, ok := f.details[n]; ok {
		return &protocol.ForgeDetail{
			Forge: d.Forge,
			Item: &protocol.ForgeItem{
				Kind: protocol.ForgePR, Number: int64(d.Number), Title: d.Title,
				State: d.State, Head: d.Head, Base: d.Base, HeadOid: d.HeadOID, Checks: d.Checks,
			},
			Viewer: d.Viewer,
		}, nil
	}
	return &protocol.ForgeDetail{Forge: f.branch.Forge, None: true}, nil
}

func (f *fakeMultiPRForgeHost) Run(_ context.Context, _ plugin.GitTarget, _ *protocol.ForgeRun) (string, error) {
	return "done", nil
}

func (f *fakeMultiPRForgeHost) readOf(n int32) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := 0
	for _, r := range f.read {
		if r == n {
			c++
		}
	}
	return c
}

func badgeTexts(n *protocol.UiNode) []string {
	var out []string
	for _, b := range n.GetBadges() {
		out = append(out, b.GetText())
	}
	return out
}

// A branch with several pull requests lists each in the panel, the one the
// forge picked first; the panel acts on the one the user picks, and Auto-fix
// turned on for one leaves the others as they were.
func TestMakoGitShowsEveryPullRequestOfTheBranch(t *testing.T) {
	repoPath := "/tmp/multi-pr-repo"
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{Root: repoPath, Branch: "feat/multi", Branches: []string{"main", "feat/multi"}},
		history: &protocol.GitHistory{
			Current: "sha1111", Fingerprint: "fp-multi-1",
			Commits: []*protocol.GitCommit{{Hash: "sha1111", Author: "Ada", Subject: "Add feature"}},
		},
	}
	detail := func(n int32, title, base string, checks string) *plugin.ForgePRDetail {
		d := &plugin.ForgePRDetail{
			Forge: "github", Number: n, Title: title, State: "OPEN", Head: "feat/multi", Base: base,
			HeadOID: "sha1111", Checks: checks, Viewer: "ada",
		}
		if checks == "failure" {
			d.CheckItems = []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
		}
		return d
	}
	ff := &fakeMultiPRForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 42, PRTitle: "Add feature", PRState: "OPEN", PRChecks: "success",
			PRs: []plugin.ForgeBranchPR{
				{Number: 42, Title: "Add feature", State: "OPEN", Checks: "success", Base: "main", Head: "feat/multi", Author: "ada", Review: "APPROVED"},
				{Number: 45, Title: "Backport feature", State: "OPEN", Checks: "failure", Draft: true, Base: "release", Head: "feat/multi", Author: "ada", Fork: true, HeadOwner: "ada-fork"},
				{Number: 40, Title: "First try", State: "CLOSED", Base: "main", Head: "feat/multi", Author: "ada"},
			},
			Runs: 1, RunsState: "failure", RunID: 7001, RunHead: "sha1111",
		},
		details: map[int32]*plugin.ForgePRDetail{
			42: detail(42, "Add feature", "main", "success"),
			45: detail(45, "Backport feature", "release", "failure"),
		},
	}
	fa := &fakeAutoFixAgents{sessions: []*protocol.SessionInfo{
		{Id: "sess-1", Name: "claude-main", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
	}}

	base := t.TempDir()
	dir := filepath.Join(base, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir: dir, DataDir: filepath.Join(base, "plugin-data"), Poll: 50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS, Git: fg, Forge: ff, Agents: fa, Sessions: fa.listSessions,
		Asks: fakeAutoFixAsks{choices: []plugin.AgentChoice{{Agent: "claude", Installed: true, Askable: true}}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() { defer close(doneCh); m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-doneCh
		if t.Failed() || strings.Contains(logs.String(), "ran longer") {
			t.Logf("plugin manager log:\n%s", logs.String())
		}
	})
	r := &testRig{t: t, m: m, cancel: cancel, done: doneCh, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})

	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the branch's pull requests", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-pr-40") != nil && findByKeySuffix(n, "forge-autofix") != nil
	})

	// Each is listed, the one the forge picked first, with what it is.
	toggle := findByKeySuffix(tree, "forge-prs-toggle")
	if toggle == nil || toggle.GetText() != "3 pull requests" {
		t.Fatalf("toggle = %v; want 3 pull requests", toggle)
	}
	if findByKeySuffix(findByKeySuffix(tree, "forge-row"), "forge-pr") != nil {
		t.Fatal("the single pull request button shows beside the list")
	}
	list := findByKeySuffix(tree, "forge-prs")
	var order []string
	for _, row := range list.GetChildren() {
		order = append(order, row.GetChildren()[0].GetText())
	}
	if want := []string{"#42 Add feature", "#45 Backport feature", "#40 First try"}; !slices.Equal(order, want) {
		t.Fatalf("rows = %q; want %q", order, want)
	}
	if got := badgeTexts(findByKeySuffix(tree, "forge-pr-42")); !slices.Equal(got, []string{"into main", "ada", "Passed", "Approved"}) {
		t.Fatalf("#42 badges = %q", got)
	}
	if got := badgeTexts(findByKeySuffix(tree, "forge-pr-45")); !slices.Equal(got, []string{"Draft", "into release", "ada-fork", "Failed"}) {
		t.Fatalf("#45 badges = %q", got)
	}
	if got := badgeTexts(findByKeySuffix(tree, "forge-pr-40")); !slices.Equal(got, []string{"Closed", "into main", "ada"}) {
		t.Fatalf("#40 badges = %q", got)
	}
	if b := findByKeySuffix(tree, "forge-autofix"); b.GetText() != "Auto-fix #42" {
		t.Fatalf("Auto-fix button = %q; want Auto-fix #42", b.GetText())
	}

	// Opening one opens that one in the panel's PR view.
	r.sendEvent(scope, findByKeySuffix(tree, "forge-pr-open-45").GetId(), protocol.UiTap, "", nil)
	detailTree := w.until("PR #45 detail", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		back := findByKeySuffix(n, "item-back")
		title := findByKeySuffix(n, "item-title")
		return back != nil && back.GetText() == "#45" && title != nil && title.GetText() == "Backport feature"
	})
	r.showView(scope, detailTree, "Changes")
	tree = w.until("back to changes", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-pr-45") != nil
	})

	// Picked, #45 is the one Auto-fix turns on for, and the fix is for it.
	r.sendEvent(scope, findByKeySuffix(tree, "forge-pr-45").GetId(), protocol.UiTap, "", nil)
	tree = w.until("#45 picked", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "forge-autofix")
		return b != nil && b.GetText() == "Auto-fix #45"
	})
	done := r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	if !strings.Contains(done.GetToast(), "45") {
		t.Fatalf("toast = %q; want a fix sent for #45", done.GetToast())
	}
	if msg := fa.sentAt(t, 0); !strings.Contains(msg.text, "#45") || strings.Contains(msg.text, "#42") {
		t.Fatalf("the fix is not #45's:\n%s", msg.text)
	}
	if ff.readOf(42) != 0 {
		t.Fatalf("#42 was read for Auto-fix: %v", ff.read)
	}
	w.until("#45's Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-strip") != nil
	})

	// Picked back, #42 has its own record: off, its strip hidden.
	tree = w.until("rows", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-pr-42") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-pr-42").GetId(), protocol.UiTap, "", nil)
	tree = w.until("#42 picked, its Auto-fix off", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "forge-autofix")
		return b != nil && b.GetText() == "Auto-fix #42" && len(b.GetBadges()) == 0 && findByKeySuffix(n, "af-strip") == nil
	})

	// A reload while #42 shows still looks at #45, whose Auto-fix is on,
	// and never turns #42's on.
	before := ff.readOf(45)
	fa.setStatus("sess-1", "idle")
	r.sendEvent(scope, findByKeySuffix(tree, "op-refresh").GetId(), protocol.UiTap, "", nil)
	deadline := time.Now().Add(5 * time.Second)
	for ff.readOf(45) == before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ff.readOf(45) == before {
		t.Fatal("#45's Auto-fix stopped looking once #42 was picked")
	}
	if ff.readOf(42) != 0 {
		t.Fatalf("#42 was read for Auto-fix while off: %v", ff.read)
	}

	// The list folds.
	tree = w.until("toggle", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-prs-toggle") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-prs-toggle").GetId(), protocol.UiTap, "", nil)
	w.until("folded list", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-prs") == nil && findByKeySuffix(n, "forge-prs-toggle") != nil
	})

	// Korean.
	w.cancel()
	wk := r.watch(scope, "ko", plugin.View{Standalone: false})
	koTree := wk.until("Korean list", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		b := findByKeySuffix(n, "forge-prs-toggle")
		return b != nil && b.GetText() == "풀 리퀘스트 3개"
	})
	if b := findByKeySuffix(koTree, "forge-autofix"); b == nil || b.GetText() != "자동 수정 #42" {
		t.Fatalf("Korean Auto-fix button = %v", b)
	}
}

// A branch with one pull request shows it as before: no list, no count.
func TestMakoGitOnePullRequestShowsAsBefore(t *testing.T) {
	repoPath := "/tmp/one-pr-repo"
	fg := &fakeGitScenarioHost{
		status:  &protocol.GitChanges{Root: repoPath, Branch: "feat/one", Branches: []string{"main", "feat/one"}},
		history: &protocol.GitHistory{Current: "sha1", Fingerprint: "fp-one", Commits: []*protocol.GitCommit{{Hash: "sha1", Subject: "One"}}},
	}
	ff := &fakeMultiPRForgeHost{branch: &plugin.ForgeBranch{
		Forge: "github", HasPR: true, PRNumber: 9, PRTitle: "Only one", PRState: "OPEN", PRChecks: "success",
		PRs: []plugin.ForgeBranchPR{{Number: 9, Title: "Only one", State: "OPEN", Checks: "success", Base: "main", Review: "APPROVED"}},
	}}
	r := startBuiltinRigWith(t, fg, ff)
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("forge line", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		row := findByKeySuffix(n, "forge-row")
		return row != nil && findByKeySuffix(row, "forge-pr") != nil
	})
	row := findByKeySuffix(tree, "forge-row")
	if b := findByKeySuffix(row, "forge-pr"); b == nil || b.GetText() != "#9 Only one" {
		t.Fatalf("forge-pr = %+v", b)
	}
	if runs := findByKeySuffix(row, "forge-runs"); runs == nil || findByKeySuffix(runs, "label") == nil || findByKeySuffix(runs, "label").GetText() != "Passed" {
		t.Fatalf("forge-runs = %+v", runs)
	}
	if findByKeySuffix(tree, "forge-prs-toggle") != nil || findByKeySuffix(tree, "forge-prs") != nil {
		t.Fatal("a branch with one pull request shows a list")
	}
	if b := findByKeySuffix(tree, "forge-autofix"); b == nil || b.GetText() != "Auto-fix" {
		t.Fatalf("Auto-fix button = %v; want Auto-fix", b)
	}
}

func startBuiltinRigWith(t *testing.T, git plugin.GitHost, forge plugin.ForgeHost) *testRig {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir: dir, DataDir: filepath.Join(base, "plugin-data"), Poll: 50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS, Git: git, Forge: forge,
	})
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() { defer close(doneCh); m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-doneCh
		if t.Failed() {
			t.Logf("plugin manager log:\n%s", logs.String())
		}
	})
	r := &testRig{t: t, m: m, cancel: cancel, done: doneCh, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})
	return r
}

// forgePollTTL switches to the faster polling cadence when any PR on the branch
// has pending checks or Auto-fix enabled, not only the picked PR.
func TestMakoGitForgePollTTLAcrossAllBranchPRs(t *testing.T) {
	rt, err := qngg.New(qngg.Config{})
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	ctx := t.Context()
	for _, rel := range []string{"lib/i18n.js", "lib/state.js", "lib/autofix.js", "lib/review.js", "lib/forge.js", "lib/data.js"} {
		src, err := fs.ReadFile(builtin.FS, "mako-git/"+rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if err := rt.LoadModule(ctx, rel, string(src)); err != nil {
			t.Fatalf("LoadModule(%s): %v", rel, err)
		}
	}

	script := `
import { forgePollTTL } from "./lib/data.js";
import { POLL_SECONDS, enableAutoFix, loadAutoFixState } from "./lib/autofix.js";

const scopeA = { scopeKey: "folder:local:/repo-a", node: "local" };
const scopeB = { scopeKey: "folder:local:/repo-b", node: "local" };
const fakeMako = {
  storage: { getItem: async () => ({ found: false }), setItem: async () => ({}) },
  sessions: { subscribe: async () => ({}), unsubscribe: async () => ({}) },
  blocks: { state: () => null, reload: () => {} },
};

const baseState = () => ({
  forge: {
    runsState: "success",
    prChecks: "success",
    prs: [
      { number: 42, checks: "success" },
      { number: 45, checks: "failure" },
    ],
  },
  autofix: { prNumber: 42, enabled: false },
});

const idle = forgePollTTL(baseState(), scopeA);

const pendingSecondary = baseState();
pendingSecondary.forge.prs[1].checks = "pending";
const secondaryPendingTTL = forgePollTTL(pendingSecondary, scopeA);

const otherHolder = { autofix: null };
const rec45 = await loadAutoFixState(otherHolder, scopeA, fakeMako, 45);
enableAutoFix(rec45);

const secondaryAutoFixTTL = forgePollTTL(baseState(), scopeA);
const otherScopeTTL = forgePollTTL(baseState(), scopeB);

export default JSON.stringify({
  idle,
  secondaryPendingTTL,
  secondaryAutoFixTTL,
  otherScopeTTL,
  wantAutoFixTTL: (POLL_SECONDS - 5) * 1000,
});
`
	val, err := rt.Eval(ctx, "test_ttl.js", script, qngg.AsModule())
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	defer val.Free()
	if val.IsPromise() {
		done, err := val.Await(ctx)
		if err != nil {
			t.Fatalf("Await: %v", err)
		}
		defer done.Free()
		val = done
	}
	got := val.String()
	want := `{"idle":60000,"secondaryPendingTTL":10000,"secondaryAutoFixTTL":15000,"otherScopeTTL":60000,"wantAutoFixTTL":15000}`
	if got != want {
		t.Fatalf("forgePollTTL results = %s, want %s", got, want)
	}
}

// Finding 9: In the Changes tab with Auto-fix off, main.js schedules a timed
// refresh while any PR on the branch has pending checks, and clears it once
// checks complete.
func TestMakoGitRefreshScheduledForPendingBranchChecksWithoutAutoFix(t *testing.T) {
	rt, err := qngg.New(qngg.Config{})
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	ctx := t.Context()
	modules := []string{
		"lib/i18n.js",
		"lib/state.js",
		"lib/tree.js",
		"lib/autofix.js",
		"lib/review.js",
		"lib/forge.js",
		"lib/data.js",
		"lib/actions.js",
		"lib/view/parts.js",
		"lib/view/commitbox.js",
		"lib/view/changes.js",
		"lib/view/branches.js",
		"lib/view/stashes.js",
		"lib/view/history.js",
		"lib/view/lines.js",
		"lib/view/toolbar.js",
		"lib/view/dialogs.js",
		"lib/view/review.js",
		"lib/view/forge.js",
		"lib/view/layout.js",
		"main.js",
	}
	for _, rel := range modules {
		src, err := fs.ReadFile(builtin.FS, "mako-git/"+rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if err := rt.LoadModule(ctx, rel, string(src)); err != nil {
			t.Fatalf("LoadModule(%s): %v", rel, err)
		}
	}

	script := `
import plugin from "./main.js";
import { catalog } from "./lib/i18n.js";

let registered = null;
let secondaryChecks = "pending";
const fakeMako = {
  i18n: { register: () => {} },
  commands: { register: () => {} },
  storage: { getItem: async () => ({ found: false }), setItem: async () => ({}) },
  sessions: { subscribe: async () => ({}), unsubscribe: async () => ({}) },
  blocks: {
    register: (_name, def) => { registered = def; },
    state: () => null,
    reload: () => {},
  },
  git: {
    watch: async () => ({ root: "/repo" }),
    status: async () => ({ root: "/repo", node: "local", branch: "feat/multi", files: [], branches: ["main", "feat/multi"] }),
    history: async () => ({ commits: [], current: "abc1234", fingerprint: "fp1", unchanged: false }),
  },
  forge: {
    branchStatus: async () => ({
      forge: "github",
      hasPr: true,
      prNumber: 42,
      prTitle: "Primary",
      prState: "OPEN",
      prChecks: "success",
      prs: [
        { number: 42, title: "Primary", state: "OPEN", checks: "success", base: "main" },
        { number: 45, title: "Secondary", state: "OPEN", checks: secondaryChecks, base: "release" },
      ],
      runs: 0,
      runsState: "",
    }),
  },
};

plugin.activate(fakeMako);
const s = registered.state;
const scopeCtx = { scopeKey: "folder:local:/repo", node: "local", folder: "/repo" };

const beforeLoad = registered.refresh;
await registered.load(s, scopeCtx);
const whilePending = registered.refresh;

secondaryChecks = "success";
s.forgeForce = true;
await registered.load(s, scopeCtx);
const afterComplete = registered.refresh;

export default JSON.stringify({
  beforeLoad,
  whilePending,
  afterComplete,
  enMerged: catalog.en.Merged,
  koMerged: catalog.ko.Merged,
});
`
	val, err := rt.Eval(ctx, "test_refresh.js", script, qngg.AsModule())
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	defer val.Free()
	if val.IsPromise() {
		done, err := val.Await(ctx)
		if err != nil {
			t.Fatalf("Await: %v", err)
		}
		defer done.Free()
		val = done
	}
	got := val.String()
	want := `{"beforeLoad":0,"whilePending":15,"afterComplete":0,"enMerged":"Merged","koMerged":"병합됨"}`
	if got != want {
		t.Fatalf("refresh results = %s, want %s", got, want)
	}

	// Verify the Go host itself immediately schedules the 15s refresh after the
	// initial load() discovers pending branch checks with Auto-fix off and no
	// external event, and clears it back to 0 once checks finish.
	repoPath := "/tmp/pending-refresh-host-repo"
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{Root: repoPath, Branch: "feat/pending", Branches: []string{"main", "feat/pending"}},
		history: &protocol.GitHistory{
			Current: "sha2222", Fingerprint: "fp-pending-1",
			Commits: []*protocol.GitCommit{{Hash: "sha2222", Author: "Ada", Subject: "Pending check"}},
		},
	}
	ff := &fakeMultiPRForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 42, PRTitle: "Primary", PRState: "OPEN", PRChecks: "success",
			PRs: []plugin.ForgeBranchPR{
				{Number: 42, Title: "Primary", State: "OPEN", Checks: "success", Base: "main", Head: "feat/pending"},
				{Number: 45, Title: "Secondary", State: "OPEN", Checks: "pending", Base: "release", Head: "feat/pending"},
			},
		},
		details: map[int32]*plugin.ForgePRDetail{},
	}
	base := t.TempDir()
	dir := filepath.Join(base, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir: dir, DataDir: filepath.Join(base, "plugin-data"), Poll: 50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS, Git: fg, Forge: ff,
	})
	hostCtx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() { defer close(doneCh); m.Run(hostCtx) }()
	t.Cleanup(func() {
		cancel()
		<-doneCh
		if t.Failed() {
			t.Logf("plugin manager log:\n%s", logs.String())
		}
	})
	r := &testRig{t: t, m: m, cancel: cancel, done: doneCh, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})

	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("initial load with pending secondary PR", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-pr-45") != nil
	})
	if gotRefresh := m.BlockRefresh("plugin:mako-git/panel", scope); gotRefresh != 15*time.Second {
		t.Fatalf("Go host BlockRefresh after initial load = %v, want 15s", gotRefresh)
	}

	// Flip secondary PR checks to success and reload via refresh menu; host
	// refresh schedule must return to 0.
	ff.mu.Lock()
	ff.branch.PRs[1].Checks = "success"
	ff.mu.Unlock()
	refreshBtn := findByKeySuffix(tree, "op-refresh")
	if refreshBtn == nil {
		t.Fatal("missing op-refresh button")
	}
	r.sendEvent(scope, refreshBtn.GetId(), protocol.UiTap, "", nil)
	w.until("checks completed", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return m.BlockRefresh("plugin:mako-git/panel", scope) == 0
	})
}

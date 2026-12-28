package builtin_test

import (
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/ironpark/mako/internal/plugin/builtin"
)

func TestMakoGitWorktreeUXAndNodeBudget(t *testing.T) {
	t.Parallel()
	if _, err := fs.ReadFile(builtin.FS, "mako-git/lib/view/worktrees.ts"); err != nil {
		t.Fatalf("missing embedded worktrees.ts: %v", err)
	}

	const script = `
import { createActions } from "./lib/actions.js";
import { createPanelRuntime, loadPanel } from "./lib/data.js";
import { ephemeralOf, initialState } from "./lib/state.js";
import { renderLayout } from "./lib/view/layout.js";

function makeNode(kind, extra = {}) {
  const node = { kind, ...extra };
  node.contextMenu = (menuKey, arg) => { node._cm = [menuKey, arg]; return node; };
  node.badges = (b) => { node._badges = b; return node; };
  node.tone = (tn) => { node._tone = tn; return node; };
  return node;
}

const ui = {
  spacer: (o) => ({ gap: (gap) => makeNode("spacer", { o, gap }) }),
  toolbar: (c, o) => makeNode("toolbar", { c, o }),
  column: (c, o) => makeNode("column", { c, o }),
  row: (c, o) => makeNode("row", { c, o }),
  card: (c, o) => makeNode("card", { c, o }),
  wrap: (c, o) => makeNode("wrap", { c, o }),
  scroll: (c, o) => makeNode("scroll", { c, o }),
  list: (items, fn, o) => makeNode("list", { c: items.map(fn), o }),
  split: (a, b, o) => makeNode("split", { c: [a, b], o }),
  tabs: (v, opts, o) => makeNode("tabs", { v, opts, o }),
  button: (text, o) => makeNode("button", { text, o }),
  text: (text, o) => makeNode("text", { text, o }),
  icon: (name, o) => makeNode("icon", { name, o }),
  pill: (text, o) => makeNode("pill", { text, o }),
  divider: (o) => makeNode("divider", { o }),
  checkbox: (state, label, o) => makeNode("checkbox", { state, label, o }),
  input: (val, o) => makeNode("input", { val, o }),
  textarea: (val, o) => makeNode("textarea", { val, o }),
  progress: (v, o) => makeNode("progress", { v, o }),
  menu: (text, items, o) => makeNode("menu", { text, c: items, o }),
  menuItem: (text, o) => makeNode("menuItem", { text, o }),
  contextMenu: (key, items) => makeNode("contextMenu", { key, c: items }),
  dialog: (title, items, o) => makeNode("dialog", { title, c: items, o }),
  dag: (rows, detailOrOpts, maybeOpts) => {
    const hasDetail = Array.isArray(detailOrOpts);
    return makeNode("dag", { rows, c: hasDetail ? detailOrOpts : [], o: hasDetail ? maybeOpts : detailOrOpts });
  },
  collapsible: (title, items, o) => makeNode("collapsible", { title, c: items, o }),
  markdown: (text, o) => makeNode("markdown", { text, o }),
  toggle: (v, label, o) => makeNode("toggle", { v, label, o }),
  select: (v, opts, o) => makeNode("select", { v, opts, o }),
};

function countNodes(n) {
  if (!n || typeof n !== "object") return 0;
  let total = 1;
  if (Array.isArray(n.c)) {
    for (const ch of n.c) total += countNodes(ch);
  }
  return total;
}

function findNode(n, pred) {
  if (!n || typeof n !== "object") return null;
  if (pred(n)) return n;
  if (Array.isArray(n.c)) {
    for (const ch of n.c) {
      const hit = findNode(ch, pred);
      if (hit) return hit;
    }
  }
  return null;
}

const runCalls = [];
const draftMsgs = [];
const openedDiffs = [];
const shownRepos = [];
const showCommitCalls = [];
let jobSeq = 1;

const runtime = createPanelRuntime({
  i18n: { t: (k) => k },
  blocks: { reload() {} },
  jobs: { async get() { return { job: { status: "completed" } }; } },
});
const actions = createActions(runtime);

const ctx = {
  scope: "folder",
  scopeKey: "folder:local/ux",
  node: "local",
  folder: "/repo",
  locale: "en",
  view: { standalone: true },
  values: {},
  t: (k, p) => {
    let out = String(k);
    if (p) for (const [a, b] of Object.entries(p)) out = out.replace("{" + a + "}", String(b));
    return out;
  },
  reload() {},
  toast() {},
  git: {
    snapshot: async (req) => ({
      status: {
        root: "/repo",
        branch: "feat/ux",
        defaultBranch: "main",
        ahead: 2,
        behind: 1,
        operation: "rebase",
        files: [
          { path: "a/one.ts", status: "modified", added: 3, removed: 1 },
          { path: "a/two.ts", status: "added", added: 5, removed: 0 },
          { path: "b/three.ts", status: "deleted", added: 0, removed: 4 },
          { path: "c/conflict1.ts", status: "conflicted" },
          { path: "c/conflict2.ts", status: "conflicted" },
        ],
        branches: ["main", "feat/ux", ...Array.from({ length: 60 }, (_, i) => "br-" + i)],
        remoteBranches: ["origin/main", "origin/feat/ux", "origin/target-needle"],
        stashes: [
          { index: 0, message: "WIP stash 0", time: new Date().toISOString() },
          { index: 1, message: "WIP stash 1", time: new Date().toISOString() },
        ],
        worktrees: [
          { path: "/repo", branch: "feat/ux", head: "aaaa1111", main: true, dirty: true },
          { path: "/repo-wt2", branch: "feat/wt2", head: "bbbb2222", main: false, dirty: false },
        ],
      },
      history: req && req.includeHistory ? {
        commits: [
          { hash: "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", subject: "feat: head commit", author: "Alice", time: new Date().toISOString(), parents: ["bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"], refs: ["HEAD -> feat/ux"] },
          { hash: "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222", subject: "fix: older commit", author: "Bob", time: new Date().toISOString(), parents: [], refs: ["origin/main"] },
        ],
        current: "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
        more: false,
        fingerprint: "fp1",
      } : null,
    }),
    history: async () => ({
      commits: [
        { hash: "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", subject: "feat: head commit", author: "Alice", time: new Date().toISOString(), parents: ["bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"], refs: ["HEAD -> feat/ux"] },
        { hash: "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222", subject: "fix: older commit", author: "Bob", time: new Date().toISOString(), parents: [], refs: ["origin/main"] },
      ],
      current: "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
      more: false,
      fingerprint: "fp1",
    }),
    showCommit: async ({ hash }) => {
      showCommitCalls.push(hash);
      if (hash.startsWith("stash@{")) {
        return {
          commit: { hash, subject: "WIP stash", author: "Alice", time: new Date().toISOString(), parents: [], refs: [] },
          email: "",
          body: "",
          files: [{ path: "stashed.ts", status: "modified", added: 7, removed: 2 }],
        };
      }
      if (hash === "cccc3333cccc3333cccc3333cccc3333cccc3333") {
        return {
          commit: { hash, subject: "feat: fresh worktree head", author: "Alice", time: new Date().toISOString(), parents: [], refs: [] },
          email: "",
          body: "Fresh body after lazy commit",
          files: [],
        };
      }
      return {
        commit: { hash, subject: "feat: head commit", author: "Alice", time: new Date().toISOString(), parents: [], refs: [] },
        email: "",
        body: "Detailed body line",
        files: [{ path: "a/one.ts", status: "modified", added: 3, removed: 1 }],
      };
    },
    run: async (req) => {
      runCalls.push(req);
      return { jobId: "j-" + (jobSeq++) };
    },
  },
  forge: {
    branchStatus: async () => ({ forge: "" }),
    list: async () => ({ forge: "", ops: [], items: [] }),
  },
  window: {
    draftMessage: async ({ text }) => { draftMsgs.push(text); },
    openDiff: async (req) => { openedDiffs.push(req); },
    showRepository: async (req) => { shownRepos.push(req); },
    copyText: async () => {},
  },
  storage: { getItem: async () => ({ found: false }) },
};

const s = JSON.parse(JSON.stringify(initialState()));
await loadPanel(s, ctx, runtime);

// 1. Select-all tri-state, folder pick, dir collapse, stash/discard selected.
let tree = renderLayout(s, ui, ctx);
const selectAllInitial = findNode(tree, (n) => n.o?.key === "changes-select-all")?.state;
actions.on.pickDir(s, ctx, "a", false);
tree = renderLayout(s, ui, ctx);
const selectAllPartial = findNode(tree, (n) => n.o?.key === "changes-select-all")?.state;
// Only b/three.ts is picked. Its four deletions are the whole selection.
if (findNode(tree, (n) => n.o?.key === "total-add") ||
    findNode(tree, (n) => n.o?.key === "total-del")?.text !== "−4") {
  throw new Error("selection totals include files skipped by folder");
}
actions.on.pickAll(s, ctx, false);
tree = renderLayout(s, ui, ctx);
const selectAllOff = findNode(tree, (n) => n.o?.key === "changes-select-all")?.state;
actions.on.pickDir(s, ctx, "a", true); // now a/one.ts and a/two.ts selected; b/three.ts skipped
actions.on.toggleDirCollapse(s, ctx, "a");
tree = renderLayout(s, ui, ctx);
const dirACollapsedHidesFiles = !findNode(tree, (n) => n.kind === "text" && n.text === "one.ts");
actions.on.toggleDirCollapse(s, ctx, "a");

// Stash selected opens StashDialog with paths and runs op:stash with paths.
actions.on.askStashSelected(s, ctx);
const stashDlgPaths = s.dialog?.kind === "stash" ? s.dialog.paths : null;
await actions.on.submitDialog(s, ctx, "partial stash");
const stashRun = runCalls[runCalls.length - 1];
s.busy = ""; s.jobs = {};

// Discard selected opens ConfirmDialog with paths.
actions.on.askDiscardSelected(s, ctx);
const discardDlgPaths = s.dialog?.kind === "confirm" ? s.dialog.paths : null;
actions.on.closeDialog(s, ctx);

// 2. Force push: diverged button present, confirm sends force:true; default branch blocked.
const divergedForceBtn = Boolean(findNode(tree, (n) => n.o?.key === "tb-force-push"));
actions.on.askForcePush(s, ctx);
await actions.on.confirmDialog(s, ctx);
const forcePushRun = runCalls[runCalls.length - 1];
s.busy = ""; s.jobs = {};
const origBranch = s.status.branch;
s.status.branch = "main";
actions.on.askForcePush(s, ctx);
const defaultBranchBlocked = s.dialog === null;
s.status.branch = origBranch;

// Undo last commit: sends reset soft HEAD~1 and restores subject+body on completion.
await actions.on.undoLastCommit(s, ctx);
const undoRun = runCalls[runCalls.length - 1];
const undoJobId = Object.keys(s.jobs)[0];
actions.handleGitJob(s, ctx, { jobId: undoJobId, kind: "git", tag: "reset", status: "completed", result: { kind: "git", value: { output: "" } } });
const restoredMsg = s.message;

// Undo last commit when s.history is stale (lazy-loaded tab) prefers fresh status.worktrees[].head.
ephemeralOf(s).historyStale = true;
s.status.worktrees[0].head = "cccc3333cccc3333cccc3333cccc3333cccc3333";
await actions.on.undoLastCommit(s, ctx);
const staleUndoJobId = Object.keys(s.jobs)[0];
actions.handleGitJob(s, ctx, { jobId: staleUndoJobId, kind: "git", tag: "reset", status: "completed", result: { kind: "git", value: { output: "" } } });
const staleRestoredMsg = s.message;
s.status.worktrees[0].head = "aaaa1111";

// History reset mixed dialog.
actions.on.askReset(s, ctx, "mixed", "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222");
await actions.on.confirmDialog(s, ctx);
const resetMixedRun = runCalls[runCalls.length - 1];
s.busy = ""; s.jobs = {};

// 3. Conflicts: Continue disabled while conflicts > 0, Resolve all drafts prompt, Accept ours/theirs sends resolve-conflict.
const continueDisabled = Boolean(findNode(tree, (n) => n.o?.key === "op-continue")?.o?.disabled);
await actions.on.resolveAllConflicts(s, ctx);
const resolveAllPrompt = draftMsgs[draftMsgs.length - 1] || "";
await actions.on.resolveConflictSide(s, ctx, "ours", "c/conflict1.ts");
const resolveOursRun = runCalls[runCalls.length - 1];
s.busy = ""; s.jobs = {};
await actions.on.resolveConflictSide(s, ctx, "theirs", "c/conflict2.ts");
const resolveTheirsRun = runCalls[runCalls.length - 1];
s.busy = ""; s.jobs = {};

// 4. Stash preview: click stash -> lightReload -> loadPanel fetches showCommit("stash@{0}") -> openStashFile opens diff.
s.open.stashes = true;
actions.on.selectStash(s, ctx, 0);
await loadPanel(s, ctx, runtime);
tree = renderLayout(s, ui, ctx);
const stashPreviewVisible = Boolean(findNode(tree, (n) => n.o?.key === "st-0-preview"));
await actions.on.openStashFile(s, ctx, 0, "stashed.ts");
const stashDiffCommit = openedDiffs[openedDiffs.length - 1]?.commit || "";

// 5. Inline filters: Changes, Branches (bypassing 50-item pagination), History.
actions.on.setChangesFilter(s, ctx, "three");
tree = renderLayout(s, ui, ctx);
const changesFilteredCount = findNode(tree, (n) => n.o?.key === "changes-filter-count")?.text || "";
actions.on.setChangesFilter(s, ctx, "");

s.open.branches = true;
actions.on.setBranchesFilter(s, ctx, "target-needle");
tree = renderLayout(s, ui, ctx);
const branchNeedleFound = Boolean(findNode(tree, (n) => n.kind === "button" && n.text === "origin/target-needle"));
actions.on.setBranchesFilter(s, ctx, "");

actions.on.setHistoryFilter(s, ctx, "Bob");
tree = renderLayout(s, ui, ctx);
const histDagRows = findNode(tree, (n) => n.kind === "dag")?.rows?.length ?? -1;
actions.on.setHistoryFilter(s, ctx, "");

// 6. Worktrees section: renders Main/Dirty, openWorktree calls showRepository, askRemoveWorktree confirms target.path.
s.open.worktrees = true;
tree = renderLayout(s, ui, ctx);
const wtSectionPresent = Boolean(findNode(tree, (n) => n.o?.key === "worktrees-section"));
await actions.on.openWorktree(s, ctx, "/repo-wt2");
const switchedWt = shownRepos[shownRepos.length - 1]?.folder || "";
actions.on.askRemoveWorktree(s, ctx, "/repo-wt2");
await actions.on.confirmDialog(s, ctx);
const removeWtRun = runCalls[runCalls.length - 1];
s.busy = ""; s.jobs = {};

// 7. Node budget check under heavy load (60 changes, 60 branches, 50 stashes, 64 worktrees, 500 commits).
s.allChanges = true;
s.status.files = Array.from({ length: 60 }, (_, i) => ({ path: "dir" + (i % 10) + "/f" + i + ".ts", status: "modified", added: 1, removed: 1 }));
s.status.stashes = Array.from({ length: 50 }, (_, i) => ({ index: i, message: "s" + i, time: new Date().toISOString() }));
s.status.worktrees = Array.from({ length: 64 }, (_, i) => ({ path: "/wt/" + i, branch: "b" + i, head: "aaaa1111", main: i === 0, dirty: i % 2 === 0 }));
s.history.commits = Array.from({ length: 500 }, (_, i) => ({ hash: ("0000000" + i).slice(-8) + "00000000000000000000000000000000", subject: "c" + i, author: "dev", time: new Date().toISOString(), parents: [], refs: [] }));
const heavyTree = renderLayout(s, ui, ctx);
const heavyNodeCount = countNodes(heavyTree);

export default JSON.stringify({
  selectAllInitial,
  selectAllPartial,
  selectAllOff,
  dirACollapsedHidesFiles,
  stashDlgPaths,
  stashRun,
  discardDlgPaths,
  divergedForceBtn,
  forcePushRun,
  defaultBranchBlocked,
  undoRun,
  restoredMsg,
  staleRestoredMsg,
  resetMixedRun,
  continueDisabled,
  resolveAllHasBoth: resolveAllPrompt.includes("c/conflict1.ts") && resolveAllPrompt.includes("c/conflict2.ts"),
  resolveOursRun,
  resolveTheirsRun,
  stashPreviewVisible,
  stashDiffCommit,
  changesFilteredCount,
  branchNeedleFound,
  histDagRows,
  wtSectionPresent,
  switchedWt,
  removeWtRun,
  heavyNodeCount,
});
`
	got := evalMakoGit(t, "worktree_ux.js", script)
	var res struct {
		SelectAllInitial        string   `json:"selectAllInitial"`
		SelectAllPartial        string   `json:"selectAllPartial"`
		SelectAllOff            string   `json:"selectAllOff"`
		DirACollapsedHidesFiles bool     `json:"dirACollapsedHidesFiles"`
		StashDlgPaths           []string `json:"stashDlgPaths"`
		StashRun                struct {
			Op           string   `json:"op"`
			StashMessage string   `json:"stashMessage"`
			Paths        []string `json:"paths"`
		} `json:"stashRun"`
		DiscardDlgPaths  []string `json:"discardDlgPaths"`
		DivergedForceBtn bool     `json:"divergedForceBtn"`
		ForcePushRun     struct {
			Op    string `json:"op"`
			Force bool   `json:"force"`
		} `json:"forcePushRun"`
		DefaultBranchBlocked bool `json:"defaultBranchBlocked"`
		UndoRun              struct {
			Op        string `json:"op"`
			Commit    string `json:"commit"`
			ResetMode string `json:"resetMode"`
		} `json:"undoRun"`
		RestoredMsg      string `json:"restoredMsg"`
		StaleRestoredMsg string `json:"staleRestoredMsg"`
		ResetMixedRun    struct {
			Op        string `json:"op"`
			Commit    string `json:"commit"`
			ResetMode string `json:"resetMode"`
		} `json:"resetMixedRun"`
		ContinueDisabled  bool `json:"continueDisabled"`
		ResolveAllHasBoth bool `json:"resolveAllHasBoth"`
		ResolveOursRun    struct {
			Op           string   `json:"op"`
			ConflictSide string   `json:"conflictSide"`
			Paths        []string `json:"paths"`
		} `json:"resolveOursRun"`
		ResolveTheirsRun struct {
			Op           string   `json:"op"`
			ConflictSide string   `json:"conflictSide"`
			Paths        []string `json:"paths"`
		} `json:"resolveTheirsRun"`
		StashPreviewVisible  bool   `json:"stashPreviewVisible"`
		StashDiffCommit      string `json:"stashDiffCommit"`
		ChangesFilteredCount string `json:"changesFilteredCount"`
		BranchNeedleFound    bool   `json:"branchNeedleFound"`
		HistDagRows          int    `json:"histDagRows"`
		WtSectionPresent     bool   `json:"wtSectionPresent"`
		SwitchedWt           string `json:"switchedWt"`
		RemoveWtRun          struct {
			Op       string `json:"op"`
			Worktree bool   `json:"worktree"`
			Target   struct {
				Path string `json:"path"`
			} `json:"target"`
		} `json:"removeWtRun"`
		HeavyNodeCount int `json:"heavyNodeCount"`
	}
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("unmarshal %s: %v", got, err)
	}
	if res.SelectAllInitial != "on" || res.SelectAllPartial != "mixed" || res.SelectAllOff != "off" {
		t.Fatalf("select-all tri-state = %q/%q/%q", res.SelectAllInitial, res.SelectAllPartial, res.SelectAllOff)
	}
	if !res.DirACollapsedHidesFiles {
		t.Fatal("collapsing dir 'a' did not hide its file rows")
	}
	if len(res.StashDlgPaths) != 2 || res.StashRun.Op != "stash" || len(res.StashRun.Paths) != 2 || res.StashRun.StashMessage != "partial stash" {
		t.Fatalf("stash selected failed: dlg=%v run=%+v", res.StashDlgPaths, res.StashRun)
	}
	if len(res.DiscardDlgPaths) != 2 {
		t.Fatalf("discard selected paths = %v; want 2", res.DiscardDlgPaths)
	}
	if !res.DivergedForceBtn || res.ForcePushRun.Op != "push" || !res.ForcePushRun.Force || !res.DefaultBranchBlocked {
		t.Fatalf("force push checks failed: btn=%v run=%+v defaultBlocked=%v", res.DivergedForceBtn, res.ForcePushRun, res.DefaultBranchBlocked)
	}
	if res.UndoRun.Op != "reset" || res.UndoRun.Commit != "HEAD~1" || res.UndoRun.ResetMode != "soft" || res.RestoredMsg != "feat: head commit\n\nDetailed body line" {
		t.Fatalf("undo last commit failed: run=%+v msg=%q", res.UndoRun, res.RestoredMsg)
	}
	if res.StaleRestoredMsg != "feat: fresh worktree head\n\nFresh body after lazy commit" {
		t.Fatalf("undo last commit with stale history restored %q; want fresh worktree head message", res.StaleRestoredMsg)
	}
	if res.ResetMixedRun.Op != "reset" || res.ResetMixedRun.ResetMode != "mixed" || res.ResetMixedRun.Commit != "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222" {
		t.Fatalf("history reset mixed failed: %+v", res.ResetMixedRun)
	}
	if !res.ContinueDisabled || !res.ResolveAllHasBoth || res.ResolveOursRun.Op != "resolve-conflict" || res.ResolveOursRun.ConflictSide != "ours" || res.ResolveTheirsRun.ConflictSide != "theirs" {
		t.Fatalf("conflict resolution checks failed: continueDisabled=%v all=%v ours=%+v theirs=%+v", res.ContinueDisabled, res.ResolveAllHasBoth, res.ResolveOursRun, res.ResolveTheirsRun)
	}
	if !res.StashPreviewVisible || res.StashDiffCommit != "stash@{0}" {
		t.Fatalf("stash preview failed: visible=%v diffCommit=%q", res.StashPreviewVisible, res.StashDiffCommit)
	}
	if res.ChangesFilteredCount != "Showing 1 of 3" || !res.BranchNeedleFound || res.HistDagRows != 1 {
		t.Fatalf("inline filters failed: changes=%q branch=%v histRows=%d", res.ChangesFilteredCount, res.BranchNeedleFound, res.HistDagRows)
	}
	if !res.WtSectionPresent || res.SwitchedWt != "/repo-wt2" || res.RemoveWtRun.Op != "remove-worktree" || !res.RemoveWtRun.Worktree || res.RemoveWtRun.Target.Path != "/repo-wt2" {
		t.Fatalf("worktrees section failed: present=%v switched=%q removeRun=%+v", res.WtSectionPresent, res.SwitchedWt, res.RemoveWtRun)
	}
	if res.HeavyNodeCount <= 0 || res.HeavyNodeCount > 2000 {
		t.Fatalf("heavy render node count = %d; must be in (0, 2000]", res.HeavyNodeCount)
	}
}

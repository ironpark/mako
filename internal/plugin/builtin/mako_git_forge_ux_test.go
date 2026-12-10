package builtin_test

import (
	"encoding/json"
	"testing"
)

func TestMakoGitForgeLabelToneAndFilters(t *testing.T) {
	t.Parallel()

	const script = `
import {
  collectAuthors,
  collectLabelCounts,
  emptyListFilter,
  filterForgeItems,
  hasActiveListFilter,
  labelTone,
  parseCsvNames,
} from "./lib/forge_filter.js";

const tones = {
  hexRed: labelTone("custom", "d73a4a"),
  hexOrange: labelTone("custom", "#fbca04"),
  hexGreen: labelTone("custom", "0e8a16"),
  hexBlue: labelTone("custom", "1d76db"),
  hexPurple: labelTone("custom", "7057ff"),
  hexGray: labelTone("custom", "808080"),
  hexDark: labelTone("custom", "111111"),
  kwBug: labelTone("bug"),
  kwSecurity: labelTone("security", "invalid"),
  kwWip: labelTone("needs-triage"),
  kwDocs: labelTone("good first issue"),
  kwFeat: labelTone("enhancement"),
  kwOther: labelTone("misc-tag"),
};

const items = [
  {
    kind: "pr",
    number: 101,
    title: "Fix login crash",
    state: "OPEN",
    draft: false,
    author: "alice",
    head: "fix/login",
    base: "main",
    checks: "failure",
    review: "changes-requested",
    labels: ["bug", "p0", "auth"],
    labelColors: { bug: "d73a4a", p0: "b60205" },
    assignees: ["bob"],
    commentsCount: 3,
  },
  {
    kind: "pr",
    number: 102,
    title: "Add dark theme",
    state: "OPEN",
    draft: true,
    author: "bob",
    head: "feat/dark-mode",
    base: "main",
    checks: "success",
    review: "review-required",
    labels: ["enhancement", "ui"],
    labelColors: { enhancement: "1d76db" },
    assignees: ["alice"],
    commentsCount: 1,
  },
  {
    kind: "pr",
    number: 103,
    title: "Refactor parser",
    state: "OPEN",
    draft: false,
    author: "alice",
    head: "refactor/parser",
    base: "main",
    checks: "success",
    review: "approved",
    labels: ["bug", "enhancement"],
    labelColors: { bug: "d73a4a", enhancement: "1d76db" },
    assignees: [],
    commentsCount: 0,
  },
];

const labelCounts = collectLabelCounts(items);
const authors = collectAuthors(items);

const byNum = filterForgeItems(items, "pr", { ...emptyListFilter(), query: "#102" }, "alice").map((x) => x.number);
const byBranch = filterForgeItems(items, "pr", { ...emptyListFilter(), query: "refactor/parser" }, "alice").map((x) => x.number);
const byAssignee = filterForgeItems(items, "pr", { ...emptyListFilter(), query: "bob" }, "alice").map((x) => x.number);
const byLabelsAnd = filterForgeItems(items, "pr", { ...emptyListFilter(), labels: ["bug", "enhancement"] }, "alice").map((x) => x.number);
const byMine = filterForgeItems(items, "pr", { ...emptyListFilter(), author: "@me" }, "alice").map((x) => x.number);
const byDraft = filterForgeItems(items, "pr", { ...emptyListFilter(), prStatus: "draft" }, "alice").map((x) => x.number);
const byReady = filterForgeItems(items, "pr", { ...emptyListFilter(), prStatus: "ready" }, "alice").map((x) => x.number);
const byFailed = filterForgeItems(items, "pr", { ...emptyListFilter(), prStatus: "checks_failed" }, "alice").map((x) => x.number);
const byNeedsReview = filterForgeItems(items, "pr", { ...emptyListFilter(), prStatus: "needs_review" }, "alice").map((x) => x.number);
const byApproved = filterForgeItems(items, "pr", { ...emptyListFilter(), prStatus: "approved" }, "alice").map((x) => x.number);

export default JSON.stringify({
  tones,
  emptyActive: hasActiveListFilter(emptyListFilter()),
  queryActive: hasActiveListFilter({ ...emptyListFilter(), query: "x" }),
  topLabels: labelCounts.map((l) => l.name + ":" + l.count),
  authors,
  byNum,
  byBranch,
  byAssignee,
  byLabelsAnd,
  byMine,
  byDraft,
  byReady,
  byFailed,
  byNeedsReview,
  byApproved,
  csv: parseCsvNames(" bug , UI , bug,  docs , "),
});
`
	got := evalMakoGit(t, "forge_filter_test.js", script)
	var res struct {
		Tones         map[string]string `json:"tones"`
		EmptyActive   bool              `json:"emptyActive"`
		QueryActive   bool              `json:"queryActive"`
		TopLabels     []string          `json:"topLabels"`
		Authors       []string          `json:"authors"`
		ByNum         []int             `json:"byNum"`
		ByBranch      []int             `json:"byBranch"`
		ByAssignee    []int             `json:"byAssignee"`
		ByLabelsAnd   []int             `json:"byLabelsAnd"`
		ByMine        []int             `json:"byMine"`
		ByDraft       []int             `json:"byDraft"`
		ByReady       []int             `json:"byReady"`
		ByFailed      []int             `json:"byFailed"`
		ByNeedsReview []int             `json:"byNeedsReview"`
		ByApproved    []int             `json:"byApproved"`
		CSV           []string          `json:"csv"`
	}
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, got)
	}
	wantTones := map[string]string{
		"hexRed":     "danger",
		"hexOrange":  "warning",
		"hexGreen":   "success",
		"hexBlue":    "accent",
		"hexPurple":  "accent",
		"hexGray":    "muted",
		"hexDark":    "muted",
		"kwBug":      "danger",
		"kwSecurity": "danger",
		"kwWip":      "warning",
		"kwDocs":     "success",
		"kwFeat":     "accent",
		"kwOther":    "muted",
	}
	for k, want := range wantTones {
		if res.Tones[k] != want {
			t.Errorf("labelTone[%s] = %q, want %q", k, res.Tones[k], want)
		}
	}
	if res.EmptyActive || !res.QueryActive {
		t.Fatalf("hasActiveListFilter unexpected: empty=%v query=%v", res.EmptyActive, res.QueryActive)
	}
	if len(res.TopLabels) < 2 || res.TopLabels[0] != "bug:2" || res.TopLabels[1] != "enhancement:2" {
		t.Errorf("unexpected labelCounts order: %v", res.TopLabels)
	}
	if len(res.Authors) != 2 || res.Authors[0] != "alice" || res.Authors[1] != "bob" {
		t.Errorf("unexpected authors: %v", res.Authors)
	}
	assertInts := func(name string, got, want []int) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s = %v, want %v", name, got, want)
			return
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s = %v, want %v", name, got, want)
				return
			}
		}
	}
	assertInts("byNum", res.ByNum, []int{102})
	assertInts("byBranch", res.ByBranch, []int{103})
	assertInts("byAssignee", res.ByAssignee, []int{101, 102})
	assertInts("byLabelsAnd", res.ByLabelsAnd, []int{103})
	assertInts("byMine", res.ByMine, []int{101, 103})
	assertInts("byDraft", res.ByDraft, []int{102})
	assertInts("byReady", res.ByReady, []int{101, 103})
	assertInts("byFailed", res.ByFailed, []int{101})
	assertInts("byNeedsReview", res.ByNeedsReview, []int{101, 102})
	assertInts("byApproved", res.ByApproved, []int{103})
	if len(res.CSV) != 3 || res.CSV[0] != "bug" || res.CSV[1] != "UI" || res.CSV[2] != "docs" {
		t.Errorf("parseCsvNames = %v, want [bug UI docs]", res.CSV)
	}
}

func TestMakoGitForgeListRenderingAndNodeBudget(t *testing.T) {
	t.Parallel()

	const script = `
import { initialState, ephemeralOf } from "./lib/state.js";
import { renderForgeView } from "./lib/view/forge.js";

function makeNode(kind, label, children, opts) {
  const node = { kind, label: label || "", children: children || [], ...(opts || {}) };
  node.contextMenu = () => node;
  node.badges = () => node;
  return node;
}

const ui = {
  column: (kids, opts) => makeNode("column", "", kids, opts),
  list: (kids, opts) => makeNode("list", "", kids, opts),
  row: (kids, opts) => makeNode("row", "", kids, opts),
  wrap: (kids, opts) => makeNode("wrap", "", kids, opts),
  card: (kids, opts) => makeNode("card", "", kids, opts),
  scroll: (kids, opts) => makeNode("scroll", "", kids, opts),
  text: (label, opts) => makeNode("text", label, [], opts),
  icon: (label, opts) => makeNode("icon", label, [], opts),
  chip: (label, opts) => makeNode("chip", label, [], opts),
  pill: (label, opts) => makeNode("pill", label, [], opts),
  button: (label, opts) => makeNode("button", label, [], opts),
  input: (val, opts) => makeNode("input", val, [], opts),
  menu: (label, kids, opts) => makeNode("menu", label, kids, opts),
  menuItem: (label, opts) => makeNode("menuItem", label, [], opts),
  divider: (opts) => makeNode("divider", "", [], opts),
  empty: (label, opts) => makeNode("empty", label, [], opts),
  progress: (_v, opts) => makeNode("progress", "", [], opts),
};

const ctx = {
  t: (k, params) => {
    let out = String(k);
    if (params) {
      for (const [pk, pv] of Object.entries(params)) {
        out = out.replaceAll("{" + pk + "}", String(pv));
      }
    }
    return out;
  },
};

function countNodes(n) {
  if (!n) return 0;
  let total = 1;
  if (Array.isArray(n.children)) {
    for (const c of n.children) total += countNodes(c);
  }
  return total;
}

function findNodes(n, pred, out = []) {
  if (!n) return out;
  if (pred(n)) out.push(n);
  if (Array.isArray(n.children)) {
    for (const c of n.children) findNodes(c, pred, out);
  }
  return out;
}

// 1. Dense 80-PR list with 6 labels each + review + assignees + comments + fork + active filters.
const densePrs = [];
for (let i = 1; i <= 80; i++) {
  densePrs.push({
    kind: "pr",
    number: i,
    title: "PR title number " + i,
    state: "OPEN",
    draft: i % 5 === 0,
    fork: i % 3 === 0,
    author: "dev" + (i % 6),
    head: "feat/branch-" + i,
    base: "main",
    checks: i % 4 === 0 ? "failure" : "success",
    review: i % 3 === 0 ? "approved" : (i % 3 === 1 ? "changes-requested" : "review-required"),
    labels: ["bug", "enhancement", "ui", "backend", "docs", "p1"],
    labelColors: { bug: "d73a4a", enhancement: "1d76db", ui: "7057ff", backend: "0e8a16" },
    assignees: ["alice", "bob", "charlie"],
    commentsCount: 5,
    updated: new Date(Date.now() - 3600_000).toISOString(),
  });
}

const s = initialState();
s.view = "prs";
s.forgeName = "github";
s.lists.pr = { filter: "open", forge: "github", ops: ["pr-create"], items: densePrs, err: "", at: Date.now() };
ephemeralOf(s).viewer = "dev1";
ephemeralOf(s).listFilters.pr = { query: "", labels: ["bug"], author: "", prStatus: "all" };

const denseTree = renderForgeView(s, ui, ctx);
const denseNodeCount = countNodes(denseTree);
const overflowPills = findNodes(denseTree, (n) => n.kind === "pill" && n.key === "lbl-more" && n.label === "+2");
const clickableLabels = findNodes(denseTree, (n) => n.kind === "pill" && n.key === "lbl-0" && Array.isArray(n.onTap) && n.onTap[0] === "toggleListLabel");
const showingText = findNodes(denseTree, (n) => n.key === "list-filter-count").map((n) => n.label);
const reviewPills = findNodes(denseTree, (n) => n.key === "review").map((n) => n.label);

// 2. Empty-match state when query matches nothing.
ephemeralOf(s).listFilters.pr = { query: "does-not-exist-xyz", labels: [], author: "", prStatus: "all" };
const noMatchTree = renderForgeView(s, ui, ctx);
const noMatchEmpty = findNodes(noMatchTree, (n) => n.key === "list-no-match").map((n) => n.label);
const noMatchClear = findNodes(noMatchTree, (n) => n.key === "list-no-match-clear").map((n) => n.label);

// 3. Issue tab shows '+' button when ops include issue-create.
s.view = "issues";
s.lists.issue = {
  filter: "open",
  forge: "github",
  ops: ["issue-create"],
  items: [
    {
      kind: "issue",
      number: 7,
      title: "Broken button",
      state: "OPEN",
      author: "alice",
      labels: ["bug"],
      labelColors: { bug: "d73a4a" },
      assignees: ["bob"],
      commentsCount: 2,
      updated: new Date().toISOString(),
    },
  ],
  err: "",
  at: Date.now(),
};
const issueTree = renderForgeView(s, ui, ctx);
const hasNewIssueBtn = findNodes(issueTree, (n) => n.key === "list-new-issue").length === 1;
const hasStartSessionBtn = findNodes(issueTree, (n) => n.key === "start").length === 1;

export default JSON.stringify({
  denseNodeCount,
  overflowCount: overflowPills.length,
  clickableLabelCount: clickableLabels.length,
  showingText,
  hasApprovedPill: reviewPills.includes("Approved"),
  hasChangesReqPill: reviewPills.includes("Changes requested"),
  noMatchEmpty,
  noMatchClear,
  hasNewIssueBtn,
  hasStartSessionBtn,
});
`
	got := evalMakoGit(t, "forge_list_render_test.js", script)
	var res struct {
		DenseNodeCount      int      `json:"denseNodeCount"`
		OverflowCount       int      `json:"overflowCount"`
		ClickableLabelCount int      `json:"clickableLabelCount"`
		ShowingText         []string `json:"showingText"`
		HasApprovedPill     bool     `json:"hasApprovedPill"`
		HasChangesReqPill   bool     `json:"hasChangesReqPill"`
		NoMatchEmpty        []string `json:"noMatchEmpty"`
		NoMatchClear        []string `json:"noMatchClear"`
		HasNewIssueBtn      bool     `json:"hasNewIssueBtn"`
		HasStartSessionBtn  bool     `json:"hasStartSessionBtn"`
	}
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, got)
	}
	if res.DenseNodeCount > 2000 {
		t.Fatalf("dense PR list exceeded maxNodes (2000): got %d", res.DenseNodeCount)
	}
	if res.OverflowCount != 60 || res.ClickableLabelCount != 60 {
		t.Errorf("expected 60 capped PR rows with +2 overflow and clickable labels, got overflow=%d clickable=%d", res.OverflowCount, res.ClickableLabelCount)
	}
	if len(res.ShowingText) != 1 || res.ShowingText[0] != "Showing 80 of 80" {
		t.Errorf("unexpected showingText: %v", res.ShowingText)
	}
	if !res.HasApprovedPill || !res.HasChangesReqPill {
		t.Errorf("missing review pills: approved=%v changesReq=%v", res.HasApprovedPill, res.HasChangesReqPill)
	}
	if len(res.NoMatchEmpty) != 1 || res.NoMatchEmpty[0] != "No matching pull requests." {
		t.Errorf("unexpected noMatchEmpty: %v", res.NoMatchEmpty)
	}
	if len(res.NoMatchClear) != 1 || res.NoMatchClear[0] != "Clear filters" {
		t.Errorf("unexpected noMatchClear: %v", res.NoMatchClear)
	}
	if !res.HasNewIssueBtn || !res.HasStartSessionBtn {
		t.Errorf("issue tab buttons missing: newIssue=%v startSession=%v", res.HasNewIssueBtn, res.HasStartSessionBtn)
	}
}

func TestMakoGitForgeCreateEditDraftActions(t *testing.T) {
	t.Parallel()

	const script = `
import { initialState } from "./lib/state.js";
import { createForgeActions } from "./lib/actions/forge.js";
import { renderDialog } from "./lib/view/dialogs.js";
import { renderForgeView } from "./lib/view/forge.js";

const runs = [];
const runtime = {
  mako: { jobs: { cancel: async () => {} }, blocks: { reload: () => {} } },
  autoFix: {},
  jobs: {
    track(s, id, meta) { s.jobs[id] = meta; },
    finish(id) { const m = s.jobs[id]; delete s.jobs[id]; s.busy = ""; return m || {}; },
  },
  pendingOpens: new Map(),
};

const forge = createForgeActions(runtime);
const s = initialState();
s.view = "issues";
s.lists.issue = {
  filter: "open",
  forge: "github",
  ops: ["issue-create"],
  items: [{ kind: "issue", number: 1, title: "Old", labels: ["bug", "ui"] }],
  err: "",
  at: Date.now(),
};

const ctx = {
  t: (k, params) => {
    let out = String(k);
    if (params) {
      for (const [pk, pv] of Object.entries(params)) {
        out = out.replaceAll("{" + pk + "}", String(pv));
      }
    }
    return out;
  },
  values: {},
  reload() {},
  forge: {
    async run(req) {
      runs.push(req);
      return { jobId: "job-" + runs.length };
    },
  },
};

// 1. Issue create dialog -> toggle label suggestion -> submit -> handleForgeJob opens #99.
forge.on.askCreateIssue(s);
const issueDlgKind = s.dialog?.kind || "";
forge.on.toggleIssueDialogLabel(s, ctx, "bug");
ctx.values = {
  "issue-title": "New bug report",
  "issue-body": "Steps to reproduce",
  "issue-labels": "bug, p0",
  "issue-assignees": "alice, bob",
};
await forge.on.submitIssueDialog(s, ctx);
await forge.handleForgeJob(s, ctx, {
  jobId: "job-1",
  tag: "issue-create",
  status: "completed",
  result: { kind: "forge", value: { output: "https://github.com/org/repo/issues/99", number: 99 } },
});
const openedIssueNum = s.item?.kind === "issue" ? s.item.number : 0;

// 2. PR detail view renders Draft toggle + Edit button when ops advertise them.
s.busy = "";
s.view = "prs";
s.item = {
  kind: "pr",
  number: 42,
  detail: {
    forge: "github",
    ops: ["pr-draft", "pr-edit", "pr-merge"],
    body: "Original body",
    item: {
      kind: "pr",
      number: 42,
      title: "Original PR",
      state: "OPEN",
      draft: false,
      labels: ["enhancement"],
      labelColors: { enhancement: "1d76db" },
    },
  },
  err: "",
  at: Date.now(),
};

const makeNode = (kind, label, children, opts) => ({
  kind, label: label || "", children: children || [], ...(opts || {}),
  contextMenu() { return this; },
  badges() { return this; },
});
const ui = {
  column: (kids, opts) => makeNode("column", "", kids, opts),
  list: (kids, opts) => makeNode("list", "", kids, opts),
  row: (kids, opts) => makeNode("row", "", kids, opts),
  wrap: (kids, opts) => makeNode("wrap", "", kids, opts),
  card: (kids, opts) => makeNode("card", "", kids, opts),
  scroll: (kids, opts) => makeNode("scroll", "", kids, opts),
  text: (label, opts) => makeNode("text", label, [], opts),
  icon: (label, opts) => makeNode("icon", label, [], opts),
  chip: (label, opts) => makeNode("chip", label, [], opts),
  pill: (label, opts) => makeNode("pill", label, [], opts),
  button: (label, opts) => makeNode("button", label, [], opts),
  input: (val, opts) => makeNode("input", val, [], opts),
  textarea: (val, opts) => makeNode("textarea", val, [], opts),
  markdown: (val, opts) => makeNode("markdown", val, [], opts),
  collapsible: (label, kids, opts) => makeNode("collapsible", label, kids, opts),
  menu: (label, kids, opts) => makeNode("menu", label, kids, opts),
  menuItem: (label, opts) => makeNode("menuItem", label, [], opts),
  divider: (opts) => makeNode("divider", "", [], opts),
  dialog: (title, kids, opts) => makeNode("dialog", title, kids, opts),
};
function findKey(n, key) {
  if (!n) return null;
  if (n.key === key) return n;
  for (const c of n.children || []) {
    const f = findKey(c, key);
    if (f) return f;
  }
  return null;
}

const prView = renderForgeView(s, ui, ctx);
const draftBtnLabel = findKey(prView, "act-draft")?.label || "";
const editBtnLabel = findKey(prView, "act-edit")?.label || "";

// 3. Toggle draft -> pr-draft op.
await forge.on.togglePrDraft(s, ctx, 42, true);
s.busy = "";

// 4. Edit PR dialog -> pre-filled -> submit -> pr-edit op with updateLabels: true.
forge.on.askEditPr(s);
const prEditDialogTitle = renderDialog(s, ui, ctx)?.label || "";
ctx.values = {
  "pr-edit-title": "Updated PR",
  "pr-edit-body": "Updated body",
  "pr-edit-labels": "enhancement, docs",
};
await forge.on.submitPrEditDialog(s, ctx);

export default JSON.stringify({
  issueDlgKind,
  openedIssueNum,
  draftBtnLabel,
  editBtnLabel,
  prEditDialogTitle,
  runs,
});
`
	got := evalMakoGit(t, "forge_create_edit_draft_test.js", script)
	var res struct {
		IssueDlgKind      string `json:"issueDlgKind"`
		OpenedIssueNum    int    `json:"openedIssueNum"`
		DraftBtnLabel     string `json:"draftBtnLabel"`
		EditBtnLabel      string `json:"editBtnLabel"`
		PrEditDialogTitle string `json:"prEditDialogTitle"`
		Runs              []struct {
			Op struct {
				Kind  string         `json:"kind"`
				Value map[string]any `json:"value"`
			} `json:"op"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, got)
	}
	if res.IssueDlgKind != "issue-create" || res.OpenedIssueNum != 99 {
		t.Fatalf("issue create flow failed: dlg=%q opened=%d", res.IssueDlgKind, res.OpenedIssueNum)
	}
	if res.DraftBtnLabel != "Convert to draft" || res.EditBtnLabel != "Edit…" {
		t.Fatalf("PR detail buttons unexpected: draft=%q edit=%q", res.DraftBtnLabel, res.EditBtnLabel)
	}
	if res.PrEditDialogTitle != "Edit pull request #42" {
		t.Fatalf("PR edit dialog title = %q", res.PrEditDialogTitle)
	}
	if len(res.Runs) != 3 {
		t.Fatalf("expected 3 forge runs, got %d: %+v", len(res.Runs), res.Runs)
	}
	if res.Runs[0].Op.Kind != "issue-create" || res.Runs[0].Op.Value["title"] != "New bug report" {
		t.Errorf("run[0] = %+v", res.Runs[0])
	}
	if res.Runs[1].Op.Kind != "pr-draft" || res.Runs[1].Op.Value["draft"] != true {
		t.Errorf("run[1] = %+v", res.Runs[1])
	}
	if res.Runs[2].Op.Kind != "pr-edit" || res.Runs[2].Op.Value["title"] != "Updated PR" || res.Runs[2].Op.Value["updateLabels"] != true {
		t.Errorf("run[2] = %+v", res.Runs[2])
	}
}

func TestMakoGitAutoFixTimelineAndUndo(t *testing.T) {
	t.Parallel()

	const script = `
import { createAutoFix, defaultAutoFix } from "./lib/autofix.js";
import { initialState, ephemeralOf } from "./lib/state.js";
import { renderAutoFixTimeline } from "./lib/view/lines.js";
import { renderDialog } from "./lib/view/dialogs.js";

const mako = {
  storage: {
    getItem: async () => ({ value: "" }),
    setItem: async () => {},
    deleteItem: async () => {},
  },
  blocks: { reload: () => {} },
};

const afEngine = createAutoFix(mako);
const rec = defaultAutoFix(12);
rec.enabled = true;
rec.attempts = 2;
rec.autoRuns = 3;
rec.lastHandledCiKey = "ci-after";
rec.handledCommentKeys = ["c1", "c2"];
rec.lastSummary = "Lint failure";
rec.phase = "fixing";
rec.inFlight = true;
rec.undo = {
  attempts: 1,
  autoRuns: 2,
  lastHandledCiKey: "ci-before",
  handledCommentKeys: ["c1"],
  lastSummary: "Earlier fix",
  lastTrigger: "ci",
  lastDispatchAt: 1000,
};

// Build 20 events (oldest -> newest) so we can verify cap at 15 newest-first.
rec.events = [];
for (let i = 1; i <= 20; i++) {
  rec.events.push({
    at: new Date(Date.now() - (21 - i) * 60_000).toISOString(),
    kind: "ci",
    summary: "Event #" + i,
    ok: i % 2 === 0,
    sessionId: i === 20 ? "sess-latest" : "",
    sessionName: i === 20 ? "Agent 20" : "",
  });
}

const makeNode = (kind, label, children, opts) => ({
  kind, label: label || "", children: children || [], ...(opts || {}),
  contextMenu() { return this; },
  badges() { return this; },
});
const ui = {
  column: (kids, opts) => makeNode("column", "", kids, opts),
  list: (kids, opts) => makeNode("list", "", kids, opts),
  row: (kids, opts) => makeNode("row", "", kids, opts),
  text: (label, opts) => makeNode("text", label, [], opts),
  icon: (label, opts) => makeNode("icon", label, [], opts),
  button: (label, opts) => makeNode("button", label, [], opts),
  toggle: (_v, label, opts) => makeNode("toggle", label, [], opts),
  checkbox: (_v, label, opts) => makeNode("checkbox", label, [], opts),
  select: (val, _opts, opts) => makeNode("select", val, [], opts),
  textarea: (val, opts) => makeNode("textarea", val, [], opts),
  collapsible: (label, kids, opts) => makeNode("collapsible", label, kids, opts),
  divider: (opts) => makeNode("divider", "", [], opts),
  dialog: (title, kids, opts) => makeNode("dialog", title, kids, opts),
};
const ctx = {
  t: (k, params) => {
    let out = String(k);
    if (params) {
      for (const [pk, pv] of Object.entries(params)) {
        out = out.replaceAll("{" + pk + "}", String(pv));
      }
    }
    return out;
  },
};

function findNodes(n, pred, out = []) {
  if (!n) return out;
  if (pred(n)) out.push(n);
  for (const c of n.children || []) findNodes(c, pred, out);
  return out;
}

const tl = renderAutoFixTimeline(rec.events, true, ["toggleAutoFixActivity"], ui, ctx.t, "af-strip");
const tlRows = findNodes(tl, (n) => n.kind === "row");
const firstRowText = findNodes(tlRows[0], (n) => n.kind === "text")[0]?.label || "";
const lastRowText = findNodes(tlRows[tlRows.length - 1], (n) => n.kind === "text")[0]?.label || "";
const hasSessionBtn = findNodes(tlRows[0], (n) => n.kind === "button" && Array.isArray(n.onTap) && n.onTap[0] === "openAutoFixSession" && n.onTap[1] === "sess-latest").length === 1;

// Check Auto-Fix settings dialog includes collapsible Activity (20) + Undo button.
const s = initialState();
s.autofix = rec;
ephemeralOf(s).afDialogActivityOpen = true;
s.dialog = {
  kind: "autofix",
  prNumber: 12,
  enabled: true,
  defaultEnabled: false,
  fixCi: true,
  fixReviews: true,
  replyOnGitHub: true,
  anyAuthor: false,
  ownComments: false,
  allowYolo: false,
  maxAttempts: 3,
  preferredAgent: "",
  instructions: "",
  agentOptions: [{ value: "", label: "Auto" }],
};
const dlg = renderDialog(s, ui, ctx);
const dlgHasUndo = findNodes(dlg, (n) => n.key === "af-dlg-undo" && n.label === "Undo last action").length === 1;
const dlgHasTimeline = findNodes(dlg, (n) => n.key === "af-dlg-activity" && n.label === "Activity (20)").length === 1;

// Run undoAutoFix and verify snapshot restoration.
const didUndo = afEngine.undoAutoFix(rec);
const secondUndo = afEngine.undoAutoFix(rec);

export default JSON.stringify({
  tlLabel: tl?.label || "",
  tlRowCount: tlRows.length,
  firstRowText,
  lastRowText,
  hasSessionBtn,
  dlgHasUndo,
  dlgHasTimeline,
  didUndo,
  secondUndo,
  afterUndo: {
    attempts: rec.attempts,
    autoRuns: rec.autoRuns,
    lastHandledCiKey: rec.lastHandledCiKey,
    handledCommentKeys: rec.handledCommentKeys,
    phase: rec.phase,
    inFlight: rec.inFlight,
    undo: rec.undo,
    lastEventKind: rec.events[rec.events.length - 1]?.kind || "",
  },
});
`
	got := evalMakoGit(t, "autofix_timeline_undo_test.js", script)
	var res struct {
		TlLabel        string `json:"tlLabel"`
		TlRowCount     int    `json:"tlRowCount"`
		FirstRowText   string `json:"firstRowText"`
		LastRowText    string `json:"lastRowText"`
		HasSessionBtn  bool   `json:"hasSessionBtn"`
		DlgHasUndo     bool   `json:"dlgHasUndo"`
		DlgHasTimeline bool   `json:"dlgHasTimeline"`
		DidUndo        bool   `json:"didUndo"`
		SecondUndo     bool   `json:"secondUndo"`
		AfterUndo      struct {
			Attempts           int      `json:"attempts"`
			AutoRuns           int      `json:"autoRuns"`
			LastHandledCiKey   string   `json:"lastHandledCiKey"`
			HandledCommentKeys []string `json:"handledCommentKeys"`
			Phase              string   `json:"phase"`
			InFlight           bool     `json:"inFlight"`
			Undo               any      `json:"undo"`
			LastEventKind      string   `json:"lastEventKind"`
		} `json:"afterUndo"`
	}
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, got)
	}
	if res.TlLabel != "Activity (20)" || res.TlRowCount != 15 {
		t.Fatalf("timeline header/cap mismatch: label=%q rows=%d", res.TlLabel, res.TlRowCount)
	}
	if res.FirstRowText == "" || res.FirstRowText[:8] != "Event #2" {
		t.Errorf("expected newest-first Event #20, got %q", res.FirstRowText)
	}
	if res.LastRowText == "" || res.LastRowText[:7] != "Event #" {
		t.Errorf("unexpected lastRowText: %q", res.LastRowText)
	}
	if !res.HasSessionBtn || !res.DlgHasUndo || !res.DlgHasTimeline {
		t.Fatalf("missing UI elements: sessionBtn=%v dlgUndo=%v dlgTimeline=%v", res.HasSessionBtn, res.DlgHasUndo, res.DlgHasTimeline)
	}
	if !res.DidUndo || res.SecondUndo {
		t.Fatalf("undo return values unexpected: first=%v second=%v", res.DidUndo, res.SecondUndo)
	}
	if res.AfterUndo.Attempts != 1 || res.AfterUndo.AutoRuns != 2 || res.AfterUndo.LastHandledCiKey != "ci-before" || len(res.AfterUndo.HandledCommentKeys) != 1 || res.AfterUndo.Phase != "watching" || res.AfterUndo.InFlight || res.AfterUndo.Undo != nil || res.AfterUndo.LastEventKind != "undo" {
		t.Fatalf("afterUndo state mismatch: %+v", res.AfterUndo)
	}
}

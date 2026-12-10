// The forge's tabs of the source control panel: pull requests, issues and
// Actions runs listed, and one of them in full.

import type { ForgeAsset, ForgeCheck, ForgeComment, ForgeItem, ForgeItemState, ForgeKind, ForgeServiceViewResponse, ForgeStep, PanelState, PrStatusFilter, ReviewGuideState, ScopeContext, Tone, Translator, Ui, UiNode } from "../types.js";
import type { RunGroup } from "../forge.js";
import {
  FILTERS,
  prStack,
  checkLook,
  checksLook,
  clip,
  clipBody,
  clipComment,
  forgeLabel,
  isFailedRun,
  runGroups,
  stateLook,
} from "../forge.js";
import {
  collectAuthors,
  collectLabelCounts,
  emptyListFilter,
  filterForgeItems,
  hasActiveListFilter,
  labelTone,
} from "../forge_filter.js";
import { ago, formatBytes, shortHash, took } from "../i18n.js";
import { stackPlaces } from "../review.js";
import { ephemeralOf, safeKey, sanitizeText, stack } from "../state.js";
import { makeContextMenu, note, sectionTitle } from "./parts.js";
import { renderGuide, renderPrFiles, renderStack, rowBudget } from "./review.js";

const KIND_OF_VIEW = { prs: "pr", issues: "issue", actions: "run", releases: "release" } as const;

// Node-budget caps so lists, Actions runs, and PR/issue details stay safely
// below uiblock.maxNodes (2000).
const MAX_LIST_ITEMS = 60;
const MAX_ROW_LABELS = 4;
const MAX_RUN_LIST_ITEMS = 60;
const MAX_RUN_JOBS = 100;
const MAX_RUN_STEPS_TOTAL = 150;
const MAX_PR_CHECKS = 50;
const MAX_COMMENTS = 80;
const MAX_RELEASE_ASSETS = 80;

// Context menus of the lists' rows, declared once: a pull request's and a
// run's, their number the argument.
export function renderForgeContextMenus(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode[] {
  const t = ctx.t;
  const busy = Boolean(s.busy);
  const forge = forgeLabel(s.forgeName);
  return [
    makeContextMenu(ui, "forge-pr", [
      ui.menuItem(t("Check out"), { key: "checkout", disabled: busy, onTap: ["checkoutPr"] }),
      ui.menuItem(t("New session in a worktree…"), { key: "session", onTap: ["newPrSession"] }),
      ui.divider({ key: "fp-div" }),
      ui.menuItem(t("Open on {forge}", { forge }), { key: "open", onTap: ["openItemOnForge", "pr"] }),
      ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyItemLink", "pr"] }),
    ]),
    makeContextMenu(ui, "forge-run", [
      ui.menuItem(t("Run again"), { key: "rerun", disabled: busy, onTap: ["rerunFromMenu", false] }),
      ui.menuItem(t("Run failed jobs again"), { key: "rerun-failed", disabled: busy, onTap: ["rerunFromMenu", true] }),
      ui.menuItem(t("Send failed logs to session"), { key: "logs", disabled: busy, onTap: ["sendFailedLogs"] }),
      ui.divider({ key: "fr-div" }),
      ui.menuItem(t("Open on {forge}", { forge }), { key: "open", onTap: ["openItemOnForge", "run"] }),
      ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyItemLink", "run"] }),
    ]),
    makeContextMenu(ui, "forge-release", [
      ui.menuItem(t("Open on {forge}", { forge }), { key: "open", onTap: ["openItemOnForge", "release"] }),
      ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyItemLink", "release"] }),
      ui.divider({ key: "frel-div" }),
      ui.menuItem(t("Delete release…"), { key: "delete", disabled: busy, onTap: ["askDeleteRelease"] }),
    ]),
  ];
}

export function renderForgeView(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const kind = KIND_OF_VIEW[s.view as keyof typeof KIND_OF_VIEW];
  if (s.item && s.item.kind === kind) return renderItem(s, ui, ctx, s.item);
  return renderList(s, ui, ctx, kind);
}

// Lists ----------------------------------------------------------------------

function filterLabel(t: Translator, f: string) {
  return { open: t("Open"), closed: t("Closed"), all: t("All") }[f] || f;
}

function renderListHeader(s: PanelState, ui: Ui, ctx: ScopeContext, kind: ForgeKind) {
  const t = ctx.t;
  const kids = [];
  if (kind === "pr" || kind === "issue") {
    const filter = (s.filters && s.filters[kind]) || "open";
    kids.push(ui.menu(filterLabel(t, filter), FILTERS.map((f) => ui.menuItem(filterLabel(t, f), {
      key: `filter-${f}`,
      checked: f === filter,
      onTap: ["setFilter", kind, f],
    })), { key: "list-filter", variant: "ghost", placeholder: t("Which to list") }));
  }
  kids.push(ui.text("", { key: "list-spacer", grow: 1 }));
  if (kind === "pr") {
    kids.push(ui.button("", {
      key: "list-new-pr",
      icon: "plus",
      variant: "ghost",
      size: "small",
      placeholder: t("New pull request…"),
      onTap: ["askCreatePR"],
    }));
  } else if (kind === "issue") {
    const list = s.lists && s.lists.issue;
    if (!list || list.ops.length === 0 || list.ops.includes("issue-create")) {
      kids.push(ui.button("", {
        key: "list-new-issue",
        icon: "plus",
        variant: "ghost",
        size: "small",
        placeholder: t("New issue…"),
        onTap: ["askCreateIssue"],
      }));
    }
  } else if (kind === "release") {
    const list = s.lists && s.lists.release;
    if (!list || list.ops.length === 0 || list.ops.includes("release-create")) {
      kids.push(ui.button("", {
        key: "list-new-release",
        icon: "plus",
        variant: "ghost",
        size: "small",
        placeholder: t("New release…"),
        onTap: ["askCreateRelease"],
      }));
    }
  }
  kids.push(ui.button("", {
    key: "list-refresh",
    icon: "refresh-cw",
    variant: "ghost",
    size: "small",
    placeholder: t("Refresh"),
    onTap: ["refreshForge"],
  }));
  return ui.card([ui.row(kids, { key: "list-head-row", gap: 2 })], { key: "list-head", variant: "ghost", gap: 0 });
}

function prStatusLabel(t: Translator, status: PrStatusFilter): string {
  switch (status) {
    case "ready":
      return t("Ready");
    case "draft":
      return t("Draft");
    case "checks_failed":
      return t("Checks failed");
    case "needs_review":
      return t("Needs review");
    case "approved":
      return t("Approved");
    default:
      return t("Status");
  }
}

function reviewDecisionPill(ui: Ui, t: Translator, review: ForgeItem["review"]): UiNode | null {
  switch (review) {
    case "approved":
      return ui.pill(t("Approved"), { key: "review", variant: "soft", tone: "success" });
    case "changes-requested":
      return ui.pill(t("Changes requested"), { key: "review", variant: "soft", tone: "danger" });
    case "review-required":
      return ui.pill(t("Review required"), { key: "review", variant: "outline", tone: "warning" });
    default:
      return null;
  }
}

function renderListFilterBar(
  s: PanelState,
  ui: Ui,
  ctx: ScopeContext,
  kind: "pr" | "issue",
  allItems: readonly ForgeItem[],
  matchedCount: number,
): UiNode {
  const t = ctx.t;
  const ep = ephemeralOf(s);
  const flt = ep.listFilters[kind] || emptyListFilter();
  const active = hasActiveListFilter(flt);

  const labelCounts = collectLabelCounts(allItems);
  const selectedLower = new Set(flt.labels.map((l) => l.toLowerCase()));
  const labelMenuItems = labelCounts.length > 0
    ? labelCounts.slice(0, 30).map((lc) => ui.menuItem(`${clip(sanitizeText(lc.name), 32)} (${lc.count})`, {
      key: safeKey("lbl-flt", lc.name),
      checked: selectedLower.has(lc.name.toLowerCase()),
      onTap: ["toggleListLabel", kind, lc.name],
    }))
    : [ui.menuItem(t("No labels"), { key: "lbl-none", disabled: true })];

  const authors = collectAuthors(allItems);
  const viewer = String(ep.viewer || "").trim();
  const authorMenuItems: UiNode[] = [
    ui.menuItem(t("All authors"), {
      key: "auth-all",
      checked: !flt.author,
      onTap: ["setListAuthor", kind, ""],
    }),
  ];
  if (viewer) {
    authorMenuItems.push(ui.menuItem(t("Mine"), {
      key: "auth-me",
      checked: flt.author === "@me",
      onTap: ["setListAuthor", kind, "@me"],
    }));
  }
  for (const a of authors.slice(0, 25)) {
    authorMenuItems.push(ui.menuItem(clip(sanitizeText(a), 32), {
      key: safeKey("auth", a),
      checked: flt.author.toLowerCase() === a.toLowerCase(),
      onTap: ["setListAuthor", kind, a],
    }));
  }

  const authorBtnLabel = flt.author === "@me"
    ? t("Mine")
    : flt.author
      ? clip(sanitizeText(flt.author), 18)
      : t("Author");

  const labelBtnLabel = flt.labels.length > 0
    ? t("Labels ({count})", { count: flt.labels.length })
    : t("Labels");

  const controls: UiNode[] = [
    ui.input(flt.query, {
      key: `list-query-${kind}`,
      grow: 1,
      placeholder: kind === "pr" ? t("Filter pull requests…") : t("Filter issues…"),
      onChange: ["setListQuery", kind],
    }),
    ui.menu(labelBtnLabel, labelMenuItems, {
      key: "list-labels-menu",
      icon: "tag",
      variant: flt.labels.length > 0 ? "outline" : "ghost",
      size: "small",
      placeholder: t("Filter by label"),
    }),
    ui.menu(authorBtnLabel, authorMenuItems, {
      key: "list-author-menu",
      icon: "user",
      variant: flt.author ? "outline" : "ghost",
      size: "small",
      placeholder: t("Filter by author"),
    }),
  ];

  if (kind === "pr") {
    const statuses: readonly PrStatusFilter[] = ["all", "ready", "draft", "checks_failed", "needs_review", "approved"];
    controls.push(ui.menu(prStatusLabel(t, flt.prStatus), statuses.map((st) => ui.menuItem(
      st === "all" ? t("All statuses") : prStatusLabel(t, st),
      {
        key: `pr-st-${st}`,
        checked: flt.prStatus === st,
        onTap: ["setListPrStatus", st],
      },
    )), {
      key: "list-pr-status-menu",
      variant: flt.prStatus !== "all" ? "outline" : "ghost",
      size: "small",
      placeholder: t("Filter by status"),
    }));
  }

  const barRows: UiNode[] = [ui.row(controls, { key: "list-filter-controls", gap: 4 })];

  if (active) {
    const colorByLower = new Map<string, string>();
    for (const lc of labelCounts) {
      if (lc.color) colorByLower.set(lc.name.toLowerCase(), lc.color);
    }
    const summaryKids: UiNode[] = [];
    for (const lbl of flt.labels) {
      summaryKids.push(ui.pill(`${clip(sanitizeText(lbl), 24)} ×`, {
        key: safeKey("active-lbl", lbl),
        variant: "soft",
        tone: labelTone(lbl, colorByLower.get(lbl.toLowerCase())),
        onTap: ["toggleListLabel", kind, lbl],
      }));
    }
    summaryKids.push(ui.text(t("Showing {matched} of {total}", { matched: matchedCount, total: allItems.length }), {
      key: "list-filter-count",
      size: "small",
      tone: "muted",
      grow: 1,
    }));
    summaryKids.push(ui.button(t("Clear filters"), {
      key: "list-filter-clear",
      variant: "ghost",
      size: "small",
      onTap: ["clearListFilters", kind],
    }));
    barRows.push(ui.wrap(summaryKids, { key: "list-filter-active", gap: 4 }));
  }

  return ui.card(barRows, { key: "list-filter-bar", variant: "ghost", gap: 4 });
}

function itemRow(_s: PanelState, ui: Ui, ctx: ScopeContext, it: ForgeItem, place: { at: number; of: number } | undefined) {
  const t = ctx.t;
  const look = stateLook(it, t);
  const n = Number(it.number) || 0;
  const titleRow: UiNode[] = [
    ui.text(clip(sanitizeText(it.title), 200), { key: "title", weight: "semibold", grow: 1 }),
  ];
  // How its checks go, at the row's end, followed by relative updated time.
  const roll = it.kind === "pr" ? checksLook(it.checks, t) : null;
  if (roll) titleRow.push(ui.icon(roll.icon, { key: "checks", size: "small", tone: roll.tone as Tone, placeholder: roll.label }));
  const when = ago(it.updated, t);
  if (when) titleRow.push(ui.text(when, { key: "when", size: "small", tone: "faint" }));

  const meta: UiNode[] = [ui.chip(`#${n}`, { key: "num" })];
  if (it.draft && String(it.state).toUpperCase() === "OPEN") {
    meta.push(ui.pill(t("Draft"), { key: "draft", variant: "outline", tone: "muted" }));
  }
  if (it.kind === "pr") {
    const rev = reviewDecisionPill(ui, t, it.review);
    if (rev) meta.push(rev);
    if (place) meta.push(ui.pill(t("Stack {at}/{of}", place), { key: "stack", icon: "layers", variant: "outline", tone: "muted" }));
    if (it.fork) meta.push(ui.pill(t("Fork"), { key: "fork", icon: "git-fork", variant: "outline", tone: "muted" }));
  }
  const assignees = Array.isArray(it.assignees) ? it.assignees.filter(Boolean) : [];
  const assigneeText = assignees.length > 0
    ? `@${assignees.slice(0, 2).join(", @")}${assignees.length > 2 ? ` +${assignees.length - 2}` : ""}`
    : "";
  const aboutParts = it.kind === "pr"
    ? [it.author, it.head, assigneeText]
    : [it.author, assigneeText];
  const about = aboutParts.filter(Boolean).join(" · ");
  meta.push(ui.text(sanitizeText(about), { key: "about", size: "small", tone: "muted", grow: 1 }));
  const commentsCount = Number(it.commentsCount) || 0;
  if (commentsCount > 0) {
    meta.push(
      ui.icon("message-square", { key: "cm-ic", size: "small", tone: "faint" }),
      ui.text(String(commentsCount), { key: "cm-n", size: "small", tone: "faint" }),
    );
  }
  if (it.kind === "issue" && String(it.state).toUpperCase() === "OPEN") {
    meta.push(ui.button(t("Start a session on it…"), {
      key: "start",
      variant: "outline",
      size: "small",
      onTap: ["startOnIssueRow", n],
    }));
  }

  const colKids: UiNode[] = [
    ui.row(titleRow, { key: "title-row", gap: 6 }),
    ui.row(meta, { key: "meta-row", gap: 6 }),
  ];

  const labels = Array.isArray(it.labels) ? it.labels.filter(Boolean) : [];
  if (labels.length > 0 && (it.kind === "pr" || it.kind === "issue")) {
    const shownLabels = labels.slice(0, MAX_ROW_LABELS);
    const labelPills: UiNode[] = shownLabels.map((l, i) => ui.pill(clip(sanitizeText(l), 28), {
      key: `lbl-${i}`,
      variant: "soft",
      tone: labelTone(l, it.labelColors?.[l]),
      onTap: ["toggleListLabel", it.kind, l],
    }));
    if (labels.length > MAX_ROW_LABELS) {
      labelPills.push(ui.pill(`+${labels.length - MAX_ROW_LABELS}`, {
        key: "lbl-more",
        variant: "outline",
        tone: "muted",
      }));
    }
    colKids.push(ui.wrap(labelPills, { key: "labels-row", gap: 4 }));
  }

  const row = ui.row([
    ui.icon(look.icon, { key: "state", tone: look.tone as Tone, placeholder: look.label }),
    ui.column(colKids, { key: "text", grow: 1, gap: 4 }),
  ], { key: safeKey(`it-${it.kind}`, String(n)), gap: 9, onTap: ["openItem", it.kind, n] });
  if (it.kind === "pr") row.contextMenu("forge-pr", String(n));
  return row;
}

function releaseRow(_s: PanelState, ui: Ui, ctx: ScopeContext, it: ForgeItem) {
  const t = ctx.t;
  const look = stateLook(it, t);
  const id = it.releaseId || "";
  const titleRow = [
    ui.text(clip(sanitizeText(it.title || it.tag), 200), { key: "title", weight: "semibold", grow: 1 }),
  ];
  const when = ago(it.updated, t);
  if (when) titleRow.push(ui.text(when, { key: "when", size: "small", tone: "faint" }));
  const meta = [];
  if (it.tag) meta.push(ui.chip(clip(sanitizeText(it.tag), 32), { key: "tag" }));
  if (it.latest) {
    meta.push(ui.pill(t("Latest"), { key: "latest", variant: "soft", tone: "success" }));
  } else if (it.draft) {
    meta.push(ui.pill(t("Draft"), { key: "draft", variant: "outline", tone: "muted" }));
  } else if (it.prerelease) {
    meta.push(ui.pill(t("Pre-release"), { key: "pre", variant: "outline", tone: "warning" }));
  }
  const assetsCount = Number(it.assets) || 0;
  const assetsLabel = assetsCount === 1 ? t("1 asset") : assetsCount > 1 ? t("{count} assets", { count: assetsCount }) : "";
  const about = [it.author, assetsLabel].filter(Boolean).join(" · ");
  meta.push(ui.text(sanitizeText(about), { key: "about", size: "small", tone: "muted", grow: 1 }));
  const row = ui.row([
    ui.icon(look.icon, { key: "state", tone: look.tone as Tone, placeholder: look.label }),
    ui.column([
      ui.row(titleRow, { key: "title-row", gap: 6 }),
      ui.row(meta, { key: "meta-row", gap: 6 }),
    ], { key: "text", grow: 1, gap: 4 }),
  ], { key: safeKey("it-release", id || it.tag), gap: 9, onTap: ["openItem", "release", id] });
  if (id) row.contextMenu("forge-release", id);
  return row;
}

function runGroupRow(s: PanelState, ui: Ui, ctx: ScopeContext, g: RunGroup, idx: number, latestFail: boolean) {
  const t = ctx.t;
  // The commit's workflows, in a steady order, at the row's end.
  const runs = g.runs.slice().sort((a, b) => String(a.workflow || "").localeCompare(String(b.workflow || "")));
  const head = [
    ui.text(clip(sanitizeText(g.title), 200), { key: "title", weight: "semibold", grow: 1 }),
  ];
  const when = ago(g.updated, t);
  if (when) head.push(ui.text(when, { key: "when", size: "small", tone: "faint" }));
  const meta = [];
  if (g.head) meta.push(ui.chip(clip(sanitizeText(g.head), 32), { key: "branch" }));
  const about = [g.event, shortHash(g.headOid)].filter(Boolean).map((x) => sanitizeText(x)).join(" · ");
  if (about) meta.push(ui.text(about, { key: "event", size: "small", tone: "faint" }));
  meta.push(ui.text("", { key: "meta-spacer", grow: 1 }));
  // Each workflow said by its icon and name alone, in color only when it
  // failed or runs.
  const jobs = runs.map((r) => {
    const look = stateLook(r, t);
    const id = r.runId || "";
    const row = ui.row([
      ui.icon(look.icon, { key: "ic", size: "small", tone: look.tone as Tone, placeholder: look.label }),
      ui.text(clip(sanitizeText(r.workflow || r.title), 32), { key: "name", size: "small", tone: look.tone === "success" ? "muted" : look.tone as Tone }),
    ], { key: safeKey("run", id), size: "small", gap: 4, onTap: ["openItem", "run", id] });
    row.contextMenu("forge-run", String(id));
    return row;
  });
  const kids = [
    ui.row(head, { key: "head", gap: 8 }),
    ui.row(meta.concat(jobs), { key: "meta", gap: 6 }),
  ];
  // What to do about a failure is offered on the latest commit that
  // failed alone; an older one is told by its red.
  const failed = latestFail ? runs.find(isFailedRun) : null;
  if (failed) {
    const id = failed.runId || "";
    kids.push(ui.wrap([
      ui.button(t("Send failed logs to session"), {
        key: "logs",
        icon: "sparkles",
        variant: "outline",
        size: "small",
        weight: "medium",
        disabled: Boolean(s.busy),
        onTap: ["sendFailedLogs", id],
      }),
      ui.button(t("Run failed jobs again"), {
        key: "rerun",
        icon: "refresh-cw",
        variant: "outline",
        size: "small",
        weight: "medium",
        disabled: Boolean(s.busy),
        onTap: ["rerunRun", id, true],
      }),
    ], { key: "fail-actions", gap: 6 }));
  }
  return stack(ui, [
    ui.card(kids, { key: "body", variant: "section", gap: 6 }),
    ui.divider({ key: "div" }),
  ], { key: safeKey("grp", `${idx}-${g.key}`) });
}

function renderList(s: PanelState, ui: Ui, ctx: ScopeContext, kind: ForgeKind) {
  const t = ctx.t;
  const list = s.lists && s.lists[kind];
  // The runs need no heading: nothing filters them, and the panel's menu
  // reads them again.
  const head = kind === "run" ? null : renderListHeader(s, ui, ctx, kind);
  let filterBar: UiNode | null = null;
  let body;
  if (!list) {
    body = ui.card([ui.progress(0, { key: "list-loading", variant: "spinner", text: t("Loading…") })], { key: "list-loading-pad", variant: "section", gap: 0 });
  } else if (list.items.length === 0) {
    if (list.err) {
      body = note(ui, "list-err", sanitizeText(list.err), "danger");
    } else {
      const empty = { pr: t("No pull requests."), issue: t("No issues."), run: t("No runs."), release: t("No releases.") }[kind];
      const icon = { pr: "git-pull-request", issue: "circle-dot", run: "circle-check", release: "tag" }[kind];
      body = ui.empty(empty, { key: "list-empty", icon });
    }
  } else {
    const rows = [];
    if (list.err) rows.push(note(ui, "list-err", sanitizeText(list.err), "danger"));
    if (kind === "run") {
      const shownRuns = list.items.slice(0, MAX_RUN_LIST_ITEMS);
      const groups: RunGroup[] = runGroups(shownRuns);
      const latestFail = groups.findIndex((g) => g.runs.some(isFailedRun));
      groups.forEach((g, i) => rows.push(runGroupRow(s, ui, ctx, g, i, i === latestFail)));
      if (list.items.length > shownRuns.length) {
        rows.push(note(ui, "list-more", t("{count} more items", { count: list.items.length - shownRuns.length })));
      }
      body = stack(ui, rows, { key: "list-rows" });
    } else if (kind === "release") {
      const shownItems = list.items.slice(0, MAX_LIST_ITEMS);
      for (const it of shownItems) rows.push(releaseRow(s, ui, ctx, it));
      if (list.items.length > shownItems.length) {
        rows.push(note(ui, "list-more", t("{count} more items", { count: list.items.length - shownItems.length })));
      }
      body = stack(ui, rows, { key: "list-rows" });
    } else {
      const ep = ephemeralOf(s);
      const flt = ep.listFilters[kind] || emptyListFilter();
      const filtered = filterForgeItems(list.items, kind, flt, ep.viewer);
      filterBar = renderListFilterBar(s, ui, ctx, kind, list.items, filtered.length);
      if (filtered.length === 0) {
        const noMatchText = kind === "pr" ? t("No matching pull requests.") : t("No matching issues.");
        body = ui.column([
          ui.empty(noMatchText, { key: "list-no-match", icon: kind === "pr" ? "git-pull-request" : "circle-dot" }),
          ui.row([
            ui.text("", { key: "list-no-match-l", grow: 1 }),
            ui.button(t("Clear filters"), { key: "list-no-match-clear", variant: "outline", size: "small", onTap: ["clearListFilters", kind] }),
            ui.text("", { key: "list-no-match-r", grow: 1 }),
          ], { key: "list-no-match-pad", gap: 0 }),
        ], { key: "list-no-match-col", gap: 8 });
      } else {
        const shownItems = filtered.slice(0, MAX_LIST_ITEMS);
        const places = kind === "pr" ? stackPlaces(list.items) : new Map();
        for (const it of shownItems) rows.push(itemRow(s, ui, ctx, it, places.get(Number(it.number) || 0)));
        if (filtered.length > shownItems.length) {
          rows.push(note(ui, "list-more", t("{count} more items", { count: filtered.length - shownItems.length })));
        }
        body = stack(ui, rows, { key: "list-rows" });
      }
    }
  }
  const kids: UiNode[] = [ui.scroll([body], { key: "list-scroll", grow: 1, gap: 0 })];
  if (filterBar) kids.unshift(filterBar);
  if (head) kids.unshift(head);
  return ui.column(kids, { key: "forge-list", grow: 1, gap: 0 });
}

// An item in full ------------------------------------------------------------

function renderItemHeader(s: PanelState, ui: Ui, ctx: ScopeContext, it: ForgeItemState, detail: ForgeServiceViewResponse | null) {
  const t = ctx.t;
  const number = it.number || (detail && detail.item && Number(detail.item.number)) || 0;
  let label = number > 0 ? `#${number}` : t("PRs");
  if (it.kind === "run") label = clip(sanitizeText((detail && detail.item && detail.item.workflow) || t("Run")), 40);
  if (it.kind === "release") label = clip(sanitizeText((detail && detail.item && detail.item.tag) || t("Releases")), 40);
  const kids = [
    ui.button(label, {
      key: "item-back",
      icon: "arrow-left",
      variant: "ghost",
      size: "small",
      weight: "medium",
      placeholder: t("Back"),
      onTap: ["closeItem"],
    }),
    ui.text("", { key: "item-spacer", grow: 1 }),
  ];
  const item = detail && detail.item;
  // A run's one action is at hand in its header: stopping it while it
  // runs, running it again once done.
  const runAct = it.kind === "run" && item ? runHeaderAction(s, ui, t, item, detail) : null;
  if (runAct) kids.push(runAct);
  if (item && item.url) {
    kids.push(ui.button("", {
      key: "item-open",
      icon: "external-link",
      variant: "ghost",
      size: "small",
      placeholder: t("Open on {forge}", { forge: forgeLabel(detail.forge || s.forgeName) }),
      onTap: ["openUrl", item.url],
    }));
    const menu = [
      ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyLink", item.url] }),
      ui.divider({ key: "more-div" }),
      ui.menuItem(t("Refresh"), { key: "refresh", icon: "refresh-cw", onTap: ["refreshForge"] }),
    ];
    if (it.kind === "pr") {
      menu.unshift(ui.menuItem(t("New session in a worktree…"), { key: "session", onTap: ["newPrSession", Number(item.number) || 0] }));
      const ops = Array.isArray(detail.ops) ? detail.ops : [];
      if (ops.includes("pr-merge") && String(item.state).toUpperCase() === "OPEN") {
        menu.unshift(ui.menuItem(t("Merge…"), { key: "merge", disabled: Boolean(s.busy), onTap: ["askMerge", false] }));
      }
    } else if (it.kind === "release") {
      const ops = Array.isArray(detail.ops) ? detail.ops : [];
      const relId = item.releaseId || it.releaseId || "";
      if (relId && ops.includes("release-delete")) {
        menu.splice(1, 0, ui.menuItem(t("Delete release…"), { key: "delete", disabled: Boolean(s.busy), onTap: ["askDeleteRelease", relId] }));
      }
    }
    kids.push(ui.menu("", menu, { key: "item-more", icon: "ellipsis", variant: "ghost", placeholder: t("More") }));
  } else {
    kids.push(ui.button("", {
      key: "item-refresh",
      icon: "refresh-cw",
      variant: "ghost",
      size: "small",
      placeholder: t("Refresh"),
      onTap: ["refreshForge"],
    }));
  }
  return ui.card([ui.row(kids, { key: "item-head-row", gap: 2 })], { key: "item-head", variant: "ghost", gap: 0 });
}

// runHeaderAction is the action a run's header offers, or null.
function runHeaderAction(s: PanelState, ui: Ui, t: Translator, item: ForgeItem, detail: ForgeServiceViewResponse) {
  const ops = Array.isArray(detail.ops) ? detail.ops : [];
  if (!ops.includes("run-rerun")) return null;
  const n = item.runId || "";
  const busy = Boolean(s.busy);
  if (item.state !== "completed") {
    return ui.button(t("Cancel run"), { key: "act-cancel", icon: "square", variant: "outline", size: "small", weight: "medium", disabled: busy, onTap: ["cancelRun", n] });
  }
  const failed = isFailedRun(item);
  return ui.button(failed ? t("Run failed jobs again") : t("Run again"), {
    key: failed ? "act-rerun-failed" : "act-rerun",
    icon: "refresh-cw",
    variant: "outline",
    size: "small",
    weight: "medium",
    disabled: busy,
    onTap: ["rerunRun", n, failed],
  });
}

// runJobs are a run's jobs, each with how long it took or has run, and
// the steps of one not passed: where it is, or where it failed. Total
// step rows across all jobs are capped so large runs stay below maxNodes.
function runJobs(ui: Ui, t: Translator, checks: ForgeCheck[]) {
  const rows = [];
  const shownJobs = checks.slice(0, MAX_RUN_JOBS);
  let stepsLeft = MAX_RUN_STEPS_TOTAL;
  for (const [i, c] of shownJobs.entries()) {
    const look = checkLook(c, t);
    const time = took(c.started, c.status === "completed" ? c.completed : "", t);
    const passed = c.status === "completed" && look.tone !== "danger";
    rows.push(ui.row([
      ui.icon(look.icon, { key: "ic", tone: look.tone as Tone, placeholder: look.label }),
      ui.text(clip(sanitizeText(c.name), 120), { key: "name", weight: passed ? undefined : "medium", grow: 1 }),
      ui.text(time || look.label, { key: "state", size: "small", tone: look.tone === "success" ? "muted" : look.tone as Tone }),
    ], { key: safeKey("ck", `${i}-${c.name}`), size: "small", gap: 8, onTap: ["openUrl", c.url || ""] }));
    const steps = Array.isArray(c.steps) ? c.steps : [];
    if (passed || steps.length === 0) continue;
    const takeCount = Math.min(steps.length, Math.max(stepsLeft, 0));
    stepsLeft -= takeCount;
    const stepNodes = steps.slice(0, takeCount).map((st, k) => {
      const sl = stepLook(st, t);
      // A step skipped took no time to tell.
      const stTime = st.conclusion === "skipped" ? "" : took(st.started, st.status === "completed" ? st.completed : "", t);
      return ui.row([
        ui.icon(sl.icon, { key: "ic", size: "small", tone: sl.tone, placeholder: sl.label }),
        ui.text(clip(sanitizeText(st.name), 120), { key: "name", size: "small", tone: sl.tone === "faint" ? "faint" : sl.tone === "danger" ? "danger" : "", grow: 1 }),
        ui.text(stTime, { key: "time", size: "small", tone: "faint" }),
      ], { key: safeKey("st", `${k}-${st.name}`), gap: 8 });
    });
    if (steps.length > takeCount) {
      stepNodes.push(ui.text(t("{count} more steps", { count: steps.length - takeCount }), {
        key: "steps-more", size: "small", tone: "muted",
      }));
    }
    // Inset under the job, as its own.
    if (stepNodes.length > 0) {
      rows.push(ui.card(stepNodes, { key: safeKey("steps", `${i}-${c.name}`), variant: "ghost", gap: 4 }));
    }
  }
  if (checks.length > shownJobs.length) {
    rows.push(ui.text(t("{count} more jobs", { count: checks.length - shownJobs.length }), {
      key: "jobs-more", size: "small", tone: "muted",
    }));
  }
  return rows;
}

// stepLook is how a job's step is shown: done, under way, waiting, or
// failed.
function stepLook(st: ForgeStep, t: Translator): { icon: string; tone: Tone; label: string } {
  if (st.status === "in_progress") return { icon: "loader-circle", tone: "warning", label: t("Running") };
  if (st.status !== "completed") return { icon: "circle", tone: "faint", label: t("Queued") };
  switch (st.conclusion) {
    case "success":
      return { icon: "check", tone: "success", label: t("Passed") };
    case "skipped":
    case "cancelled":
      return { icon: "circle-slash", tone: "faint", label: st.conclusion === "skipped" ? t("Skipped") : t("Cancelled") };
    default:
      return { icon: "x", tone: "danger", label: t("Failed") };
  }
}

function itemActions(s: PanelState, ui: Ui, ctx: ScopeContext, it: ForgeItemState, detail: ForgeServiceViewResponse) {
  const t = ctx.t;
  const item = detail.item || { kind: it.kind };
  const busy = Boolean(s.busy);
  const ops = Array.isArray(detail.ops) ? detail.ops : [];
  const n = Number(item.number) || 0;
  const btns = [];
  if (it.kind === "pr") {
    btns.push(ui.button(t("Check out"), { key: "act-checkout", variant: "primary", tone: "success", weight: "semibold", size: "small", disabled: busy, onTap: ["checkoutPr", n] }));
    btns.push(ui.button(t("New session in a worktree…"), { key: "act-session", variant: "outline", size: "small", weight: "medium", onTap: ["newPrSession", n] }));
    const reviewed = (detail.comments || []).some((c) => c.path || c.review === "CHANGES_REQUESTED");
    if (reviewed) {
      btns.push(ui.button(t("Send review to session"), { key: "act-review", variant: "outline", size: "small", weight: "medium", onTap: ["sendReview"] }));
    }
    const rawGuide = s.ephemeral?.guide;
    const g: ReviewGuideState | null = rawGuide && rawGuide.pr === n ? rawGuide : null;
    const writing = g && (g.status === "fetching" || g.status === "asking");
    if (!g || (!g.rec && g.status !== "error")) {
      btns.push(ui.button(t("Review guide"), {
        key: "act-guide",
        icon: "sparkles",
        variant: "outline",
        size: "small",
        weight: "medium",
        disabled: busy || Boolean(writing),
        placeholder: t("An agent reads the change in a checkout of it and writes the order to review it in"),
        onTap: ["reviewGuide"],
      }));
    }
    if (ops.includes("pr-draft") && String(item.state).toUpperCase() === "OPEN") {
      btns.push(ui.button(item.draft ? t("Mark ready for review") : t("Convert to draft"), {
        key: "act-draft",
        variant: "outline",
        size: "small",
        weight: "medium",
        disabled: busy,
        onTap: ["togglePrDraft", n, !item.draft],
      }));
    }
    if (ops.includes("pr-edit")) {
      btns.push(ui.button(t("Edit…"), {
        key: "act-edit",
        icon: "pencil",
        variant: "outline",
        size: "small",
        weight: "medium",
        disabled: busy,
        onTap: ["askEditPr"],
      }));
    }
  } else if (it.kind === "issue") {
    btns.push(ui.button(t("Start a session on it…"), { key: "act-start", variant: "primary", tone: "success", weight: "semibold", size: "small", onTap: ["startOnIssue"] }));
  } else if (it.kind === "run" && ops.includes("run-rerun") && item.state === "completed" && isFailedRun(item)) {
    // Cancelling and running again are in the header; a failure's logs
    // going to a session is what its page leads with.
    btns.push(ui.button(t("Send failed logs to session"), { key: "act-logs", icon: "sparkles", variant: "primary", tone: "success", weight: "semibold", size: "small", disabled: busy, onTap: ["sendFailedLogs", item.runId] }));
  }
  return btns.length > 0 ? ui.wrap(btns, { key: "item-actions", gap: 6 }) : null;
}

function renderComment(ui: Ui, t: Translator, c: ForgeComment, i: number) {
  const head = [sanitizeText(c.author || "")];
  const review = { APPROVED: t("approved"), CHANGES_REQUESTED: t("requested changes"), COMMENTED: t("reviewed") }[c.review || ""];
  if (review) head.push(review);
  if (c.path) head.push((c.line ?? 0) > 0 ? `${sanitizeText(c.path)}:${c.line}` : sanitizeText(c.path));
  const when = ago(c.time, t);
  if (when) head.push(when);
  const tone = c.review === "APPROVED" ? "success" : c.review === "CHANGES_REQUESTED" ? "warning" : "muted";
  const kids = [ui.text(head.join(" · "), { key: "who", size: "small", tone })];
  const body = clipComment(sanitizeText(c.body, true)).trim();
  if (body) kids.push(ui.markdown(body, { key: "body" }));
  return ui.column(kids, { key: safeKey("cm", `${i}-${c.time || ""}`), gap: 4 });
}

function renderComposer(s: PanelState, ui: Ui, ctx: ScopeContext, it: ForgeItemState) {
  const t = ctx.t;
  const busy = Boolean(s.busy);
  const btns = [ui.text("", { key: "cmp-spacer", grow: 1 })];
  if (it.kind === "pr") {
    btns.push(ui.menu(t("Review"), [
      ui.menuItem(t("Approve"), { key: "approve", disabled: busy, onTap: ["review", "approve"] }),
      ui.menuItem(t("Request changes"), { key: "request", disabled: busy, onTap: ["review", "request-changes"] }),
      ui.menuItem(t("Comment as a review"), { key: "comment", disabled: busy, onTap: ["review", "comment"] }),
    ], { key: "cmp-review", variant: "ghost", placeholder: t("Review") }));
  }
  btns.push(ui.button(t("Comment"), { key: "cmp-comment", variant: "outline", weight: "medium", disabled: busy, onTap: ["comment"] }));
  return ui.column([
    ui.textarea(s.comment || "", {
      key: "forge-comment",
      size: "small",
      placeholder: t("Leave a comment"),
      disabled: busy,
      onChange: ["setComment"],
      onSubmit: ["comment"],
    }),
    ui.row(btns, { key: "cmp-actions", gap: 6 }),
  ], { key: "composer", gap: 8 });
}

function renderItem(s: PanelState, ui: Ui, ctx: ScopeContext, it: ForgeItemState) {
  const t = ctx.t;
  const detail = it.detail;
  const head = renderItemHeader(s, ui, ctx, it, detail);
  let body;
  if (!detail) {
    body = it.err
      ? note(ui, "item-err", sanitizeText(it.err), "danger")
      : ui.card([ui.progress(0, { key: "item-loading", variant: "spinner", text: t("Loading…") })], { key: "item-loading-pad", variant: "ghost", gap: 0 });
  } else if (detail.none) {
    body = ui.empty(t("This branch has no pull request."), {
      key: "item-none",
      icon: "git-pull-request",
    });
    body = ui.column([
      body,
      ui.row([
        ui.text("", { key: "item-none-l", grow: 1 }),
        ui.button(t("New pull request…"), { key: "item-none-new", icon: "git-pull-request", variant: "outline", onTap: ["askCreatePR"] }),
        ui.text("", { key: "item-none-r", grow: 1 }),
      ], { key: "item-none-pad", gap: 0 }),
    ], { key: "item-none-col", gap: 8 });
  } else {
    const item = detail.item || { kind: it.kind };
    const look = stateLook(item, t);
    // A run says how long it has run, or ran.
    const ran = it.kind === "run" ? took(item.started, item.state === "completed" ? item.updated : "", t) : "";
    const meta = [ui.pill(ran ? `${look.label} · ${ran}` : look.label, { key: "state", icon: it.kind === "run" ? look.icon : undefined, tone: look.tone as Tone, variant: "soft" })];
    if (it.kind === "pr") {
      if (item.head) meta.push(ui.chip(clip(sanitizeText(item.head), 32), { key: "head" }));
      if (item.base) {
        meta.push(ui.text("→", { key: "to", size: "small", tone: "muted" }));
        meta.push(ui.chip(clip(sanitizeText(item.base), 32), { key: "base" }));
      }
    } else if (it.kind === "run" && item.head) {
      meta.push(ui.chip(clip(sanitizeText(item.head), 32), { key: "head" }));
    } else if (it.kind === "release") {
      if (item.tag) meta.push(ui.chip(clip(sanitizeText(item.tag), 32), { key: "tag" }));
      if (item.head && item.head !== item.tag) {
        meta.push(ui.chip(clip(sanitizeText(item.head), 32), { key: "target" }));
      }
    }
    const about = it.kind === "run" ? [item.event, shortHash(item.headOid), item.author] : [item.author, ago(item.updated, t)];
    meta.push(ui.text(about.filter(Boolean).map((x) => sanitizeText(x)).join(" · "), { key: "about", size: "small", tone: "muted" }));
    const top = [
      ui.text(clip(sanitizeText(it.kind === "release" ? (item.title || item.tag) : item.title), 400), { key: "item-title", size: it.kind === "run" ? undefined : "large", weight: "semibold" }),
      ui.wrap(meta, { key: "item-meta", gap: 6 }),
    ];
    const labels = Array.isArray(item.labels) ? item.labels.slice(0, 12) : [];
    if (labels.length > 0) {
      top.push(ui.wrap(labels.map((l, i) => ui.pill(clip(sanitizeText(l), 32), {
        key: `lbl-${i}`,
        variant: "soft",
        tone: labelTone(l, item.labelColors?.[l]),
      })), { key: "item-labels", gap: 4 }));
    }
    const acts = itemActions(s, ui, ctx, it, detail);
    if (acts) top.push(acts);
    const rows = [ui.card(top, { key: "item-top", variant: "section", size: "large", gap: 10 })];

    const checks = Array.isArray(detail.checks) ? detail.checks : [];
    if (checks.length > 0) {
      rows.push(ui.divider({ key: "checks-div" }), sectionTitle(ui, "checks-head", it.kind === "run" ? t("Jobs") : t("Checks"), checks.length));
      if (it.kind === "run") {
        rows.push(ui.card(runJobs(ui, t, checks), { key: "checks", variant: "section", gap: 6 }));
      } else {
        const shownChecks = checks.slice(0, MAX_PR_CHECKS);
        const checkRows = shownChecks.map((c, i) => {
          const look = checkLook(c, t);
          const name = c.workflow && it.kind !== "run" ? `${c.workflow} / ${c.name}` : c.name;
          return ui.row([
            ui.icon(look.icon, { key: "ic", tone: look.tone as Tone }),
            ui.text(clip(sanitizeText(name), 120), { key: "name", grow: 1 }),
            ui.text(look.label, { key: "state", size: "small", tone: look.tone === "success" ? "muted" : look.tone as Tone }),
          ], { key: safeKey("ck", `${i}-${name}`), size: "small", gap: 8, onTap: ["openUrl", c.url || ""] });
        });
        if (checks.length > shownChecks.length) {
          checkRows.push(ui.row([
            ui.text(t("{count} more checks", { count: checks.length - shownChecks.length }), {
              key: "checks-more-label", size: "small", tone: "muted", grow: 1,
            }),
          ], { key: "checks-more", size: "small" }));
        }
        rows.push(stack(ui, checkRows, { key: "checks" }));
      }
      rows.push(ui.text("", { key: "checks-end", size: "small" }));
    }

    if (it.kind === "pr") {
      const budget = rowBudget();
      rows.push(...renderGuide(s, ui, ctx, detail, budget));
      const st = prStack(s);
      if (st) rows.push(...renderStack(s, ui, ctx, detail, st));
      rows.push(...renderPrFiles(s, ui, ctx, detail, budget));
    }

    // The description follows what is checked and changed, open while it
    // is short. For a release, the release notes are the primary content and
    // show open directly, followed by downloadable assets.
    const text = clipBody(sanitizeText(detail.body, true)).trim();
    if (it.kind === "release") {
      rows.push(ui.divider({ key: "body-div" }), sectionTitle(ui, "notes-head", t("Release notes"), 0));
      rows.push(ui.card([
        text
          ? ui.markdown(text, { key: "item-body" })
          : ui.text(t("No release notes."), { key: "item-body-empty", size: "small", tone: "muted" }),
      ], { key: "item-body-pad", variant: "section", gap: 0 }));

      const assets: ForgeAsset[] = Array.isArray(detail.assets) ? detail.assets : [];
      if (assets.length > 0) {
        const shownAssets = assets.slice(0, MAX_RELEASE_ASSETS);
        const assetRows = shownAssets.map((a, i) => {
          const dl = Number(a.downloads) || 0;
          const dlLabel = dl === 1 ? t("1 download") : dl > 1 ? t("{count} downloads", { count: dl }) : "";
          const info = [formatBytes(a.size), dlLabel].filter(Boolean).join(" · ");
          return ui.row([
            ui.icon("package", { key: "ic", size: "small", tone: "muted" }),
            ui.text(clip(sanitizeText(a.name), 120), { key: "name", grow: 1 }),
            info ? ui.text(info, { key: "info", size: "small", tone: "muted" }) : null,
          ].filter((node): node is UiNode => node !== null), {
            key: safeKey("as", `${i}-${a.name}`),
            size: "small",
            gap: 8,
            onTap: ["openUrl", a.url || ""],
          });
        });
        if (assets.length > shownAssets.length) {
          assetRows.push(ui.row([
            ui.text(t("{count} more assets", { count: assets.length - shownAssets.length }), {
              key: "assets-more-label", size: "small", tone: "muted", grow: 1,
            }),
          ], { key: "assets-more", size: "small" }));
        }
        rows.push(ui.divider({ key: "assets-div" }), sectionTitle(ui, "assets-head", t("Assets"), assets.length));
        rows.push(stack(ui, assetRows, { key: "assets" }));
        rows.push(ui.text("", { key: "assets-end", size: "small" }));
      }
    } else if (text) {
      rows.push(ui.divider({ key: "body-div" }), ui.card([
        ui.collapsible(t("Description"), [ui.markdown(text, { key: "item-body" })], {
          key: "item-desc",
          checked: typeof s.ephemeral?.descOpen === "boolean" ? s.ephemeral.descOpen : text.length <= 600,
          onChange: ["toggleDesc"],
        }),
      ], { key: "item-body-pad", variant: "ghost", gap: 0 }));
    }

    if (it.kind !== "run" && it.kind !== "release") {
      const comments = Array.isArray(detail.comments) ? detail.comments : [];
      const omitted = Math.max(0, comments.length - MAX_COMMENTS);
      const shownComments = omitted > 0 ? comments.slice(omitted) : comments;
      const convKids = [];
      if (omitted > 0) {
        convKids.push(ui.text(t("{count} earlier comments not shown", { count: omitted }), {
          key: "conv-more", size: "small", tone: "muted",
        }));
      }
      convKids.push(...shownComments.map((c, i) => renderComment(ui, t, c, omitted + i)));
      convKids.push(renderComposer(s, ui, ctx, it));
      rows.push(ui.divider({ key: "conv-div" }), sectionTitle(ui, "conv-head", t("Conversation"), comments.length));
      rows.push(ui.card(convKids, { key: "conv", variant: "section", gap: 10 }));
    }
    if (it.err) rows.push(note(ui, "item-err", sanitizeText(it.err), "danger"));
    body = stack(ui, rows, { key: "item-rows" });
  }
  return ui.column([
    head,
    ui.divider({ key: "item-div" }),
    ui.scroll([body], { key: "item-scroll", grow: 1, gap: 0 }),
  ], { key: "forge-item", grow: 1, gap: 0 });
}

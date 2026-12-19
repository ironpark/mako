// Changes section: the changed files gathered by folder, each with its
// commit pick, its status letter and its added and removed lines, tap to
// open its diff, and file and folder context menus.

import type { DiffScope, DirGroup, FolderSession, GitFile, PanelState, ScopeContext, Tone, Translator, Ui, UiNode } from "../types.js";
import { effectiveTurnSession } from "../data.js";
import { ago, lineCount, shortHash } from "../i18n.js";
import { pickedCount, safeKey, sanitizeText, stack } from "../state.js";
import { dirGroups } from "../tree.js";
import { countedFilter, makeContextMenu } from "./parts.js";

function isReadOnlyScope(s: PanelState | null | undefined): boolean {
  return Boolean(s && s.diffScope && s.diffScope !== "uncommitted");
}

function scopeFiles(s: PanelState): GitFile[] {
  const scope = s.diffScope || "uncommitted";
  if (scope === "latest-turn" || scope === "branch") {
    return (s.scoped && Array.isArray(s.scoped.files)) ? s.scoped.files : [];
  }
  if (scope === "commits") {
    return (s.scopeCommit && s.scopeCommit.info && Array.isArray(s.scopeCommit.info.files))
      ? s.scopeCommit.info.files
      : [];
  }
  return (s.status && s.status.files) || [];
}

interface SectionHeader {
  key: string;
  title: string;
  count: number;
  open: boolean;
  toggleSection: keyof PanelState["open"];
  action?: UiNode | null;
  t: Translator;
}

export { dirGroups };

// renderSectionHeader is a section's heading: a toggle that opens and
// closes it, its count beside its name, and an action at the row's end.
export function renderSectionHeader(ui: Ui, { key, title, count, open, toggleSection, action, t }: SectionHeader): UiNode {
  const toggleName = open
    ? t("Collapse {title}", { title })
    : t("Expand {title}", { title });
  const btn = ui.button(count > 0 ? `${title}  ${lineCount(count)}` : title, {
    key: `${key}-toggle`,
    icon: open ? "chevron-down" : "chevron-right",
    variant: "ghost",
    size: "small",
    weight: "semibold",
    tone: "muted",
    grow: 1,
    placeholder: toggleName,
    onTap: ["toggleSection", toggleSection],
  });
  const kids = [btn];
  if (action) kids.push(action);
  return ui.card([ui.row(kids, { key: `${key}-row`, gap: 2 })], { key: `${key}-head`, variant: "ghost", gap: 0 });
}

export function renderChangeContextMenus(s: PanelState, ui: Ui, t: Translator): UiNode[] {
  const readOnly = isReadOnlyScope(s);
  const busy = Boolean(s.busy);
  const nonConflicted = ((s.status && s.status.files) || []).filter((f) => f.status !== "conflicted");
  const selectedCount = readOnly ? 0 : pickedCount(nonConflicted, s.skip);
  const hasPartialSelection = selectedCount > 0 && selectedCount < nonConflicted.length;

  const fileItems = [
    ui.menuItem(t("Open diff"), { key: "open-diff", onTap: ["openFileDiff"] }),
    ui.menuItem(t("Open file"), { key: "open-file", onTap: ["openInEditor"] }),
  ];
  if (!readOnly) {
    fileItems.push(
      ui.menuItem(t("Discard changes…"), { key: "discard", tone: "danger", onTap: ["askDiscard"] }),
      ui.menuItem(t("Add to .gitignore"), { key: "ignore", onTap: ["ignorePath"] }),
    );
    if (hasPartialSelection) {
      fileItems.push(
        ui.divider({ key: "cf-sel-div" }),
        ui.menuItem(t("Stash selected…"), { key: "stash-sel", disabled: busy, onTap: ["askStashSelected"] }),
        ui.menuItem(t("Discard selected…"), { key: "discard-sel", tone: "danger", disabled: busy, onTap: ["askDiscardSelected"] }),
      );
    }
  }
  fileItems.push(
    ui.divider({ key: "cf-div" }),
    ui.menuItem(t("Copy path"), { key: "copy-path", onTap: ["copyPath"] }),
  );
  const fileMenu = makeContextMenu(ui, "change-file", fileItems);

  const dirItems = [];
  if (!readOnly) {
    dirItems.push(
      ui.menuItem(t("Discard changes…"), { key: "discard", tone: "danger", onTap: ["askDiscard"] }),
      ui.menuItem(t("Add to .gitignore"), { key: "ignore", onTap: ["ignorePath"] }),
      ui.divider({ key: "cd-div" }),
    );
  }
  dirItems.push(ui.menuItem(t("Copy path"), { key: "copy-path", onTap: ["copyPath"] }));
  const dirMenu = makeContextMenu(ui, "change-dir", dirItems);

  const conflictMenu = makeContextMenu(ui, "conflict-file", [
    ui.menuItem(t("Open diff"), { key: "open-diff", onTap: ["openFileDiff"] }),
    ui.menuItem(t("Open file"), { key: "open-file", onTap: ["openInEditor"] }),
    ui.divider({ key: "cfl-div-1" }),
    ui.menuItem(t("Accept ours"), { key: "ours", disabled: busy, onTap: ["resolveConflictSide", "ours"] }),
    ui.menuItem(t("Accept theirs"), { key: "theirs", disabled: busy, onTap: ["resolveConflictSide", "theirs"] }),
    ui.menuItem(t("Resolve with agent"), { key: "agent", onTap: ["resolveConflict"] }),
    ui.divider({ key: "cfl-div-2" }),
    ui.menuItem(t("Copy path"), { key: "copy-path", onTap: ["copyPath"] }),
  ]);

  return [fileMenu, dirMenu, conflictMenu];
}

// statusLetter is a changed file's status as one letter and its tone.
export function statusLetter(status: string | undefined): { letter: string; tone: Tone } {
  switch (status) {
    case "added":
    case "untracked":
      return { letter: "A", tone: "success" };
    case "deleted":
      return { letter: "D", tone: "danger" };
    case "renamed":
      return { letter: "R", tone: "warning" };
    case "conflicted":
      return { letter: "!", tone: "danger" };
    default:
      return { letter: "M", tone: "warning" };
  }
}

// countTexts are a file's or a folder's added and removed lines as texts,
// a count of none left out.
export function countTexts(ui: Ui, key: string, added: number | undefined, removed: number | undefined): UiNode[] {
  const out = [];
  const a = Number(added) || 0;
  const r = Number(removed) || 0;
  if (a > 0 || r === 0) out.push(ui.text(`+${lineCount(a)}`, { key: `${key}-add`, variant: "mono", size: "small", tone: "success" }));
  if (r > 0) out.push(ui.text(`−${lineCount(r)}`, { key: `${key}-del`, variant: "mono", size: "small", tone: "danger" }));
  return out;
}

// foldGroups keeps the first folders of a long list, whole, as far as
// CHANGES_SHOWN files go, and at least one: the rest are summed up.
function foldGroups(groups: DirGroup[]) {
  const out = [];
  let shown = 0;
  for (const g of groups) {
    if (out.length > 0 && shown + g.files.length > CHANGES_SHOWN) break;
    if (g.files.length > CHANGES_SHOWN) {
      out.push({ ...g, files: g.files.slice(0, CHANGES_SHOWN), cut: true });
      shown += CHANGES_SHOWN;
      break;
    }
    out.push(g);
    shown += g.files.length;
  }
  return out;
}

function renderFileRow(s: PanelState, ui: Ui, t: Translator, f: GitFile) {
  const path = String(f.path || "");
  const name = sanitizeText(path.slice(path.lastIndexOf("/") + 1));
  const allowPick = !isReadOnlyScope(s);
  const picked = !(s.skip && s.skip[path]);
  const st = statusLetter(f.status);
  // Match the folder's 24px disclosure button and 5px gap.
  const kids = [ui.spacer({ key: "indent" }).gap(22)];
  if (allowPick) {
    kids.push(ui.checkbox(picked ? "on" : "off", "", {
      key: "pick",
      tone: "success",
      size: "small",
      placeholder: t("Commit {name}", { name }),
      onChange: ["pick", path],
    }));
  }
  kids.push(
    ui.text(st.letter, { key: "st", variant: "mono", size: "small", weight: "medium", tone: st.tone }),
    ui.text(name, { key: "name", grow: 1, tooltip: sanitizeText(path), tone: allowPick && !picked ? "muted" : undefined }),
  );
  if (f.binary) {
    kids.push(ui.text(t("binary"), { key: "bin", size: "small", tone: "faint" }));
  } else {
    kids.push(...countTexts(ui, "n", f.added, f.removed));
  }
  const row = ui.row(kids, { key: safeKey("f", path), size: "small", gap: 7, onTap: ["openFile", path] });
  if (path.length <= 256) row.contextMenu("change-file", path);
  return row;
}

function matchesChangesFilter(f: GitFile, query: string): boolean {
  if (!query) return true;
  const q = query.toLowerCase();
  const path = String(f.path || "").toLowerCase();
  const status = String(f.status || "").toLowerCase();
  const letter = statusLetter(f.status).letter.toLowerCase();
  return path.includes(q) || status.includes(q) || letter === q;
}

function renderGroup(s: PanelState, ui: Ui, t: Translator, g: DirGroup) {
  const dirKey = g.dir || ".";
  const collapsed = Boolean(s.ephemeral?.collapsedDirs?.[dirKey]);
  const allowPick = !isReadOnlyScope(s);
  const rowKids: UiNode[] = [
    ui.button("", {
      key: "dir-toggle",
      icon: collapsed ? "chevron-right" : "chevron-down",
      variant: "ghost",
      size: "small",
      placeholder: collapsed ? t("Expand {title}", { title: g.dir || "./" }) : t("Collapse {title}", { title: g.dir || "./" }),
      onTap: ["toggleDirCollapse", dirKey],
    }),
  ];
  if (allowPick) {
    const dirPicked = pickedCount(g.files, s.skip);
    const dirState = dirPicked === g.files.length ? "on" : (dirPicked === 0 ? "off" : "mixed");
    rowKids.push(ui.checkbox(dirState, "", {
      key: "dir-pick",
      tone: "success",
      size: "small",
      placeholder: t("Select folder {dir}", { dir: g.dir || "./" }),
      onChange: ["pickDir", dirKey],
    }));
  }
  rowKids.push(
    ui.icon("folder", { key: "ic", size: "small", tone: "faint" }),
    ui.text(g.dir ? sanitizeText(g.dir) : "./", { key: "dir", size: "small", weight: "semibold", grow: 1, tooltip: g.dir ? sanitizeText(g.dir) : undefined }),
    ...countTexts(ui, "n", g.added, g.removed).map((n) => n.tone("muted")),
  );
  const head = ui.card([
    ui.row(rowKids, { key: "row", gap: 5 }),
  ], { key: "head", variant: "section", size: "small", gap: 0 });
  if (g.dir && g.dir.length <= 256) head.contextMenu("change-dir", g.dir);
  const kids = collapsed ? [head] : [head, ...g.files.map((f) => renderFileRow(s, ui, t, f))];
  return stack(ui, kids, { key: safeKey("g", dirKey) });
}

export function renderChangesBody(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const st = s.status;
  const scope = s.diffScope || "uncommitted";

  if (st && st.notRepo) {
    return ui.card([
      ui.text(t("Not a git repository."), { key: "changes-not-repo", size: "small", tone: "muted" }),
    ], { key: "changes-not-repo-pad", variant: "section", gap: 0 });
  }
  if (!st) {
    if (s.statusErr) {
      return ui.card([
        ui.text(sanitizeText(s.statusErr), { key: "changes-err", size: "small", tone: "danger" }),
      ], { key: "changes-err-pad", variant: "section", gap: 0 });
    }
    return ui.card([
      ui.progress(0, { key: "changes-loading", variant: "spinner", text: t("Loading…") }),
    ], { key: "changes-loading-pad", variant: "section", gap: 0 });
  }

  if (scope === "latest-turn" || scope === "branch") {
    if (s.scopedErr && (!s.scoped || !s.scoped.files || s.scoped.files.length === 0)) {
      return ui.card([
        ui.text(sanitizeText(s.scopedErr), { key: "changes-scoped-err", size: "small", tone: "danger" }),
      ], { key: "changes-scoped-err-pad", variant: "section", gap: 0 });
    }
    if (!s.scoped || s.scoped.diffScope !== scope) {
      return ui.card([
        ui.progress(0, { key: "changes-scoped-loading", variant: "spinner", text: t("Loading…") }),
      ], { key: "changes-scoped-loading-pad", variant: "section", gap: 0 });
    }
    if (s.scoped.disabledReason) {
      return ui.card([
        ui.text(sanitizeText(s.scoped.disabledReason), { key: "changes-scoped-disabled", size: "small", tone: "muted" }),
      ], { key: "changes-scoped-disabled-pad", variant: "section", gap: 0 });
    }
    if (scope === "latest-turn" && !s.scoped.hasTurnCheckpoint) {
      return ui.card([
        ui.text(t("No turn checkpoint yet."), { key: "changes-turn-none", size: "small", tone: "muted" }),
      ], { key: "changes-turn-none-pad", variant: "section", gap: 0 });
    }
  } else if (scope === "commits") {
    if (s.branchCommitsErr && (!s.branchCommits || !s.branchCommits.commits || s.branchCommits.commits.length === 0)) {
      return ui.card([
        ui.text(sanitizeText(s.branchCommitsErr), { key: "changes-commits-err", size: "small", tone: "danger" }),
      ], { key: "changes-commits-err-pad", variant: "section", gap: 0 });
    }
    if (!s.branchCommits) {
      return ui.card([
        ui.progress(0, { key: "changes-commits-loading", variant: "spinner", text: t("Loading…") }),
      ], { key: "changes-commits-loading-pad", variant: "section", gap: 0 });
    }
    if (s.branchCommits.disabledReason) {
      return ui.card([
        ui.text(sanitizeText(s.branchCommits.disabledReason), { key: "changes-commits-disabled", size: "small", tone: "muted" }),
      ], { key: "changes-commits-disabled-pad", variant: "section", gap: 0 });
    }
    const commits = s.branchCommits.commits || [];
    if (commits.length === 0) {
      return ui.card([
        ui.text(t("No commits on this branch yet."), { key: "changes-commits-empty", size: "small", tone: "muted" }),
      ], { key: "changes-commits-empty-pad", variant: "section", gap: 0 });
    }
    if (s.scopeCommit && s.scopeCommit.loading) {
      return ui.card([
        ui.progress(0, { key: "changes-commit-files-loading", variant: "spinner", text: t("Loading…") }),
      ], { key: "changes-commit-files-loading-pad", variant: "section", gap: 0 });
    }
    if (s.scopeCommit && s.scopeCommit.err) {
      return ui.card([
        ui.text(sanitizeText(s.scopeCommit.err), { key: "changes-commit-files-err", size: "small", tone: "danger" }),
      ], { key: "changes-commit-files-err-pad", variant: "section", gap: 0 });
    }
  } else if (s.statusErr && ((st.files || []).length === 0)) {
    return ui.card([
      ui.text(sanitizeText(s.statusErr), { key: "changes-err", size: "small", tone: "danger" }),
    ], { key: "changes-err-pad", variant: "section", gap: 0 });
  }

  const files = scopeFiles(s);
  // The files a conflict stopped on have their own list, above.
  const allListed = isReadOnlyScope(s) ? files : files.filter((f) => f.status !== "conflicted");
  if (allListed.length === 0) {
    if (files.length > 0) return stack(ui, [], { key: "changes-list" });
    return ui.card([
      ui.text(t("No changes."), { key: "changes-empty", size: "small", tone: "muted" }),
    ], { key: "changes-empty-pad", variant: "section", gap: 0 });
  }
  const filterQuery = (s.ephemeral?.changesFilter || "").trim();
  const listed = filterQuery ? allListed.filter((f) => matchesChangesFilter(f, filterQuery)) : allListed;
  if (listed.length === 0) {
    return ui.card([
      ui.row([
        ui.text(t("No matching changes."), { key: "changes-filter-empty", size: "small", tone: "muted", grow: 1 }),
        ui.button(t("Clear"), { key: "changes-filter-clear-empty", variant: "ghost", size: "small", onTap: ["setChangesFilter", ""] }),
      ], { key: "changes-filter-empty-row", gap: 6 }),
    ], { key: "changes-filter-empty-pad", variant: "section", gap: 0 });
  }

  // A long list shows its first folders and sums up the rest in a row that
  // expands into paginated slices bounded safely below uiblock.maxNodes.
  const groups: DirGroup[] = dirGroups(listed);
  const capped = listed.length > CHANGES_FOLD && !s.allChanges;
  if (capped) {
    const shown = foldGroups(groups);
    const rows = shown.map((g) => renderGroup(s, ui, t, g));
    const shownPaths = new Set();
    for (const g of shown) for (const f of g.files) shownPaths.add(f.path);
    let added = 0;
    let removed = 0;
    let first = "";
    let rest = 0;
    for (const g of groups) {
      for (const f of g.files) {
        if (shownPaths.has(f.path)) continue;
        rest++;
        added += Number(f.added) || 0;
        removed += Number(f.removed) || 0;
        if (!first) first = String(f.path || "").split("/")[0];
      }
    }
    if (rest > 0) {
      rows.push(ui.card([
        ui.card([
          ui.row([
            ui.text(t("{first} and {count} more files", { first: sanitizeText(first), count: rest }), {
              key: "label", size: "small", tone: "muted", grow: 1,
            }),
            ...countTexts(ui, "n", added, removed),
          ], { key: "row", gap: 8 }),
        ], { key: "changes-more", variant: "dashed", gap: 0, onTap: ["showAllChanges"] }),
      ], { key: "changes-more-pad", variant: "ghost", gap: 0 }));
    }
    return stack(ui, rows, { key: "changes-list" });
  }

  const ordered = [];
  for (const g of groups) {
    for (const f of g.files) ordered.push(f);
  }
  const totalPages = Math.max(1, Math.ceil(ordered.length / CHANGES_PAGE_SIZE));
  const page = Math.min(Math.max(0, Math.floor(Number(s.changesPage) || 0)), totalPages - 1);
  const start = page * CHANGES_PAGE_SIZE;
  const pageFiles = totalPages > 1 ? ordered.slice(start, start + CHANGES_PAGE_SIZE) : ordered;
  const shownGroups: DirGroup[] = totalPages > 1 ? dirGroups(pageFiles) : groups;
  const rows = shownGroups.map((g) => renderGroup(s, ui, t, g));
  if (totalPages > 1) {
    rows.push(ui.card([
      ui.row([
        ui.button(t("Previous"), {
          key: "changes-prev",
          variant: "ghost",
          size: "small",
          disabled: page <= 0,
          onTap: ["setChangesPage", page - 1],
        }),
        ui.text(t("{from}–{to} of {total}", {
          from: start + 1,
          to: start + pageFiles.length,
          total: ordered.length,
        }), { key: "changes-page-info", size: "small", tone: "muted", grow: 1 }),
        ui.button(t("Next"), {
          key: "changes-next",
          variant: "ghost",
          size: "small",
          disabled: page >= totalPages - 1,
          onTap: ["setChangesPage", page + 1],
        }),
      ], { key: "changes-pager-row", gap: 6 }),
    ], { key: "changes-pager", variant: "ghost", gap: 0 }));
  }
  return stack(ui, rows, { key: "changes-list" });
}

// CHANGES_FOLD is how many changed files the list shows whole,
// CHANGES_SHOWN how many of a longer list show before the rest are summed up,
// and CHANGES_PAGE_SIZE bounds each expanded page well below uiblock.maxNodes.
const CHANGES_FOLD = 12;
const CHANGES_SHOWN = 8;
const CHANGES_PAGE_SIZE = 60;
const MAX_CONFLICTS_SHOWN = 100;

function renderScopeBar(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const active: DiffScope = s.diffScope || "uncommitted";
  const scopes: { id: DiffScope; label: string; hint?: string; grow: number }[] = [
    { id: "uncommitted", label: t("Local"), hint: t("Uncommitted"), grow: 1 },
    { id: "latest-turn", label: t("Turn"), hint: t("Latest turn"), grow: 1 },
    { id: "commits", label: t("Commits"), grow: 1.4 },
    { id: "branch", label: t("Branch"), grow: 1.2 },
  ];
  const seg = ui.row(
    scopes.map((sc) => ui.button(sc.label, {
      key: `scope-${sc.id}`,
      grow: sc.grow,
      tooltip: sc.hint,
      variant: active === sc.id ? "secondary" : "ghost",
      size: "small",
      weight: active === sc.id ? "semibold" : undefined,
      tone: active === sc.id ? "accent" : "muted",
      onTap: ["setDiffScope", sc.id],
    })),
    { key: "scope-seg", variant: "segmented" },
  );
  return ui.card([seg], { key: "scope-bar", variant: "section", size: "small", gap: 0 });
}

function diffSearchButton(s: PanelState, ui: Ui, t: Translator): UiNode {
  const active = s.diffScope || "uncommitted";
  const searchDisabled = (
    (active === "commits" && !s.scopeCommitHash)
    || (active === "branch" && Boolean(s.scopedErr || (s.scoped && s.scoped.diffScope === "branch" && s.scoped.disabledReason)))
    || (active === "latest-turn" && Boolean(s.scopedErr || (s.scoped && s.scoped.diffScope === "latest-turn" && (!s.scoped.hasTurnCheckpoint || s.scoped.disabledReason))))
  );
  return ui.button("", {
    key: "changes-search",
    icon: "search",
    variant: "ghost",
    size: "small",
    disabled: searchDisabled,
    placeholder: t("Search diff"),
    onTap: ["searchDiff"],
  });
}

function renderScopeContextBar(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  const t = ctx.t;
  const scope = s.diffScope || "uncommitted";
  if (scope === "uncommitted") return null;

  const nodes: UiNode[] = [];

  if (scope === "latest-turn") {
    const sessions: readonly FolderSession[] = Array.isArray(ctx.sessions) ? ctx.sessions : [];
    const activeSid = effectiveTurnSession(s, ctx);
    const metaKids: UiNode[] = [];
    if (sessions.length > 1) {
      const picked = sessions.find((item) => item && item.id === activeSid) || sessions[0];
      const label = sanitizeText((picked && picked.name) || (picked && picked.agent) || activeSid);
      const items = sessions.map((item) => ui.menuItem(
        sanitizeText(item.name || item.agent || item.id),
        {
          key: safeKey("ts", item.id),
          checked: item.id === activeSid,
          onTap: ["selectTurnSession", item.id],
        },
      ));
      metaKids.push(ui.menu(label, items, {
        key: "turn-session-menu",
        icon: "bot",
        variant: "outline",
        size: "small",
        placeholder: t("Session"),
      }));
    }
    if (s.scoped && s.scoped.diffScope === "latest-turn" && s.scoped.checkpointTime) {
      const age = ago(s.scoped.checkpointTime, t);
      metaKids.push(ui.text(t("Turn · {age}", { age }), {
        key: "turn-age",
        size: "small",
        tone: "muted",
        grow: 1,
      }));
    }
    if (metaKids.length > 0) {
      nodes.push(ui.card([ui.row(metaKids, { key: "turn-meta-row", gap: 6 })], {
        key: "turn-meta",
        variant: "section",
        size: "small",
        gap: 0,
      }));
    }
    if (s.scoped && s.scoped.diffScope === "latest-turn" && s.scoped.scopeWarning) {
      nodes.push(ui.card([
        ui.row([
          ui.icon("alert-triangle", { key: "warn-ic", size: "small", tone: "warning" }),
          ui.text(sanitizeText(s.scoped.scopeWarning), { key: "turn-warning", size: "small", tone: "warning", grow: 1 }),
        ], { key: "turn-warn-row", gap: 6 }),
      ], { key: "turn-warn-card", variant: "section", size: "small", gap: 0 }));
    }
  } else if (scope === "commits") {
    const commits = (s.branchCommits && Array.isArray(s.branchCommits.commits)) ? s.branchCommits.commits : [];
    if (commits.length > 0) {
      const cur = commits.find((c) => c && c.hash === s.scopeCommitHash) || commits[0];
      const curLabel = `${shortHash(cur.hash)} ${sanitizeText(cur.subject || "")}`.trim();
      const items = commits.slice(0, 50).map((c) => ui.menuItem(
        `${shortHash(c.hash)}  ${sanitizeText(c.subject || "")}`.trim(),
        {
          key: safeKey("sc", c.hash || ""),
          checked: c.hash === cur.hash,
          onTap: ["selectScopeCommit", c.hash || ""],
        },
      ));
      const rowKids: UiNode[] = [
        ui.menu(curLabel, items, {
          key: "scope-commit-menu",
          icon: "git-commit-horizontal",
          variant: "outline",
          size: "small",
          grow: 1,
          placeholder: t("Commit"),
        }),
      ];
      if (s.branchCommits && s.branchCommits.resolvedBase && !s.branchCommits.onBaseBranch) {
        rowKids.push(ui.text(t("vs {base}", { base: sanitizeText(s.branchCommits.resolvedBase) }), {
          key: "scope-commits-base",
          size: "small",
          tone: "faint",
        }));
      }
      nodes.push(ui.card([ui.row(rowKids, { key: "scope-commit-row", gap: 6 })], {
        key: "scope-commit-bar",
        variant: "section",
        size: "small",
        gap: 0,
      }));
    }
  } else if (scope === "branch") {
    if (s.scoped && s.scoped.diffScope === "branch" && !s.scoped.disabledReason) {
      const baseName = sanitizeText(s.scoped.resolvedBase || s.base || "");
      const unpushed = Boolean(s.scoped.onBaseBranch && Number(s.scoped.ahead) > 0);
      const label = unpushed
        ? t("Unpushed · vs {base}", { base: sanitizeText(s.scoped.upstream || baseName) })
        : (baseName ? t("vs {base}", { base: baseName }) : "");
      if (label) {
        nodes.push(ui.card([
          ui.row([
            ui.icon("git-compare", { key: "br-cmp-ic", size: "small", tone: "muted" }),
            ui.text(label, { key: "branch-scope-label", size: "small", tone: "muted", grow: 1 }),
          ], { key: "branch-scope-row", gap: 6 }),
        ], { key: "branch-scope-bar", variant: "section", size: "small", gap: 0 }));
      }
    }
  }

  if (nodes.length === 0) return null;
  return stack(ui, nodes, { key: "scope-context" });
}

export function renderChangesSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const files = scopeFiles(s);
  const readOnly = isReadOnlyScope(s);
  const listed = readOnly ? files : files.filter((f) => f.status !== "conflicted");
  const picked = readOnly ? 0 : pickedCount(listed, s.skip);
  const head: UiNode[] = [];
  if (listed.length > 0 && !readOnly) {
    const allState = picked === listed.length ? "on" : (picked === 0 ? "off" : "mixed");
    head.push(ui.checkbox(allState, "", {
      key: "changes-select-all",
      tone: "success",
      size: "small",
      placeholder: picked === listed.length ? t("Unselect all") : t("Select all"),
      onChange: ["pickAll"],
    }));
    head.push(ui.text(t("{count} selected", { count: picked }), {
      key: "changes-picked", size: "small", weight: "medium", grow: 1,
    }));
  } else {
    head.push(ui.text(listed.length ? `${t("Changes")}  ${listed.length}` : t("Changes"), {
      key: "changes-title", size: "small", weight: "medium", grow: 1,
    }));
  }
  if (listed.length > 0) {
    let added = 0, removed = 0;
    for (const file of listed) {
      if (!readOnly && s.skip?.[file.path || ""]) continue;
      added += Number(file.added) || 0;
      removed += Number(file.removed) || 0;
    }
    if (added || removed) head.push(...countTexts(ui, "total", added, removed));
  }
  head.push(diffSearchButton(s, ui, t));
  const kids: UiNode[] = [renderScopeBar(s, ui, ctx)];
  const ctxBar = renderScopeContextBar(s, ui, ctx);
  if (ctxBar) kids.push(ctxBar);
  const filterVal = s.ephemeral?.changesFilter || "";
  if (listed.length > 0 || filterVal) {
    const trimmed = filterVal.trim();
    const matched = trimmed ? listed.filter((f) => matchesChangesFilter(f, trimmed)).length : listed.length;
    const filter = countedFilter(
      ui, t, "changes-filter", filterVal, t("Filter changes…"), ["setChangesFilter"], matched, listed.length,
    );
    kids.push(ui.card([filter], {
      key: "changes-filter-bar",
      variant: "ghost",
      size: "small",
      gap: 0,
    }));
  }
  kids.push(ui.card([ui.row(head, { key: "changes-head-row", gap: 8 })], {
    key: "changes-head", variant: "ghost", gap: 0,
  }), renderChangesBody(s, ui, ctx));
  return stack(ui, kids, { key: "changes-section" });
}

// renderConflictsSection lists the files a merge, rebase, cherry-pick, or
// revert stopped on, each to open, accept ours/theirs, or hand to an agent.
export function renderConflictsSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  const t = ctx.t;
  const files = ((s.status && s.status.files) || []).filter((f) => f.status === "conflicted");
  if (files.length === 0 || isReadOnlyScope(s)) return null;
  const busy = Boolean(s.busy);
  const shownFiles = files.slice(0, MAX_CONFLICTS_SHOWN);
  const rows = shownFiles.map((f) => {
    const path = String(f.path || "");
    const slash = path.lastIndexOf("/");
    const name = sanitizeText(slash >= 0 ? path.slice(slash + 1) : path);
    const dir = slash >= 0 ? sanitizeText(path.slice(0, slash)) : "";
    const actions = ui.wrap([
      ui.button(t("Ours"), {
        key: "ours",
        variant: "ghost",
        size: "small",
        disabled: busy,
        placeholder: t("Accept ours"),
        onTap: ["resolveConflictSide", "ours", path],
      }),
      ui.button(t("Theirs"), {
        key: "theirs",
        variant: "ghost",
        size: "small",
        disabled: busy,
        placeholder: t("Accept theirs"),
        onTap: ["resolveConflictSide", "theirs", path],
      }),
      ui.button(t("Resolve with agent"), {
        key: "resolve",
        icon: "sparkles",
        tone: "warning",
        variant: "outline",
        size: "small",
        weight: "medium",
        onTap: ["resolveConflict", path],
      }),
    ], { key: "actions", gap: 4 });
    const row = ui.row([
      ui.icon("triangle-alert", { key: "st", size: "small", tone: "danger" }),
      ui.column([
        ui.text(name, { key: "name", weight: "medium", tooltip: path }),
        ...(dir ? [ui.text(dir, { key: "dir", size: "small", tone: "muted" })] : []),
        actions,
      ], { key: "details", gap: 4, grow: 1 }),
    ], { key: safeKey("cfl", path), size: "small", gap: 6, onTap: ["openFileDiff", path] });
    if (path.length <= 256) row.contextMenu("conflict-file", path);
    return row;
  });
  if (files.length > shownFiles.length) {
    rows.push(ui.card([
      ui.text(t("{count} more files", { count: files.length - shownFiles.length }), {
        key: "conflicts-more", size: "small", tone: "muted",
      }),
    ], { key: "conflicts-more-pad", variant: "ghost", gap: 0 }));
  }
  return stack(ui, [
    ui.card([
      ui.wrap([
        ui.text(t("Conflicts"), { key: "conflicts-title", size: "small", weight: "semibold", tone: "danger" }),
        ui.text(String(files.length), { key: "conflicts-count", size: "small", tone: "muted" }),
        ui.button(t("Resolve all with agent"), {
          key: "conflicts-resolve-all",
          icon: "sparkles",
          tone: "warning",
          variant: "outline",
          size: "small",
          disabled: busy,
          onTap: ["resolveAllConflicts"],
        }),
      ], { key: "conflicts-head-row", gap: 8 }),
    ], { key: "conflicts-head", variant: "section", size: "small", gap: 0 }),
    stack(ui, rows, { key: "conflicts-list" }),
  ], { key: "conflicts-section" });
}

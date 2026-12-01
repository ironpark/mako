// Changes section: the changed files gathered by folder, each with its
// commit pick, its status letter and its added and removed lines, tap to
// open its diff, and file and folder context menus.

import type { DirGroup, GitFile, PanelState, ScopeContext, Tone, Translator, Ui, UiNode } from "../types.js";
import { lineCount } from "../i18n.js";
import { pickedCount, safeKey, sanitizeText, stack } from "../state.js";
import { dirGroups } from "../tree.js";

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

function makeContextMenu(ui: Ui, key: string, items: UiNode[]) {
  if (typeof ui.contextMenu === "function") {
    return ui.contextMenu(key, items);
  }
  return ui.menu("", items, { key, variant: "context" });
}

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
  const readOnly = Boolean(s && s.base);
  const fileItems = [
    ui.menuItem(t("Open diff"), { key: "open-diff", onTap: ["openFileDiff"] }),
    ui.menuItem(t("Open file"), { key: "open-file", onTap: ["openInEditor"] }),
  ];
  if (!readOnly) {
    fileItems.push(
      ui.menuItem(t("Discard changes…"), { key: "discard", tone: "danger", onTap: ["askDiscard"] }),
      ui.menuItem(t("Add to .gitignore"), { key: "ignore", onTap: ["ignorePath"] }),
    );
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

  return [fileMenu, dirMenu];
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
  const allowPick = !s.base;
  const picked = !(s.skip && s.skip[path]);
  const st = statusLetter(f.status);
  const kids = [];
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
    ui.text(name, { key: "name", grow: 1, tone: allowPick && !picked ? "muted" : undefined }),
  );
  if (f.binary) {
    kids.push(ui.text(t("binary"), { key: "bin", size: "small", tone: "faint" }));
  } else {
    kids.push(...countTexts(ui, "n", f.added, f.removed));
  }
  const row = ui.row(kids, { key: safeKey("f", path), size: "small", gap: 9, onTap: ["openFile", path] });
  if (path.length <= 256) row.contextMenu("change-file", path);
  return row;
}

function renderGroup(s: PanelState, ui: Ui, t: Translator, g: DirGroup) {
  const head = ui.card([
    ui.row([
      ui.icon("folder", { key: "ic", size: "small", tone: "faint" }),
      ui.text(g.dir ? sanitizeText(g.dir) : "./", { key: "dir", size: "small", tone: "muted", grow: 1 }),
      ...countTexts(ui, "n", g.added, g.removed).map((n) => n.tone("faint")),
    ], { key: "row", gap: 7 }),
  ], { key: "head", variant: "section", size: "small", gap: 0 });
  if (g.dir && g.dir.length <= 256) head.contextMenu("change-dir", g.dir);
  return stack(ui, [head, ...g.files.map((f) => renderFileRow(s, ui, t, f))], { key: safeKey("g", g.dir || ".") });
}

export function renderChangesBody(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const st = s.status;
  const files = (st && st.files) || [];

  if (st && st.notRepo) {
    return ui.card([
      ui.text(t("Not a git repository."), { key: "changes-not-repo", size: "small", tone: "muted" }),
    ], { key: "changes-not-repo-pad", variant: "section", gap: 0 });
  }
  if (s.statusErr && files.length === 0) {
    return ui.card([
      ui.text(sanitizeText(s.statusErr), { key: "changes-err", size: "small", tone: "danger" }),
    ], { key: "changes-err-pad", variant: "section", gap: 0 });
  }
  if (!st) {
    return ui.card([
      ui.progress(0, { key: "changes-loading", variant: "spinner", text: t("Loading…") }),
    ], { key: "changes-loading-pad", variant: "section", gap: 0 });
  }
  // The files a conflict stopped on have their own list, above.
  const listed = s.base ? files : files.filter((f) => f.status !== "conflicted");
  if (listed.length === 0) {
    if (files.length > 0) return stack(ui, [], { key: "changes-list" });
    return ui.card([
      ui.text(t("No changes."), { key: "changes-empty", size: "small", tone: "muted" }),
    ], { key: "changes-empty-pad", variant: "section", gap: 0 });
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

export function renderChangesSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const files = (s.status && s.status.files) || [];
  const listed = s.base ? files : files.filter((f) => f.status !== "conflicted");
  const picked = s.base ? 0 : pickedCount(listed, s.skip);
  const head = [
    ui.text(t("Changes"), { key: "changes-title", size: "small", weight: "semibold", tone: "muted" }),
  ];
  if (listed.length > 0) head.push(ui.text(String(listed.length), { key: "changes-count", size: "small", tone: "muted" }));
  head.push(ui.text("", { key: "changes-spacer", grow: 1 }));
  if (listed.length > 0 && !s.base) {
    head.push(ui.text(t("{count} selected", { count: picked }), { key: "changes-picked", size: "small", tone: "faint" }));
  }
  return stack(ui, [
    ui.card([ui.row(head, { key: "changes-head-row", gap: 8 })], { key: "changes-head", variant: "section", size: "small", gap: 0 }),
    renderChangesBody(s, ui, ctx),
  ], { key: "changes-section" });
}

// renderConflictsSection lists the files a merge, rebase, cherry-pick, or
// revert stopped on, each to open or to hand to an agent to resolve.
export function renderConflictsSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  const t = ctx.t;
  const files = ((s.status && s.status.files) || []).filter((f) => f.status === "conflicted");
  if (files.length === 0 || s.base) return null;
  const shownFiles = files.slice(0, MAX_CONFLICTS_SHOWN);
  const rows = shownFiles.map((f) => {
    const path = String(f.path || "");
    const slash = path.lastIndexOf("/");
    const name = sanitizeText(slash >= 0 ? path.slice(slash + 1) : path);
    const dir = slash >= 0 ? sanitizeText(path.slice(0, slash)) : "";
    const row = ui.row([
      ui.text("!", { key: "st", variant: "mono", size: "small", weight: "medium", tone: "danger" }),
      ui.text(name, { key: "name" }),
      ui.text(dir, { key: "dir", size: "small", tone: "faint", grow: 1 }),
      ui.button(t("Resolve with agent"), {
        key: "resolve",
        icon: "sparkles",
        tone: "warning",
        variant: "outline",
        size: "small",
        weight: "medium",
        onTap: ["resolveConflict", path],
      }),
    ], { key: safeKey("cfl", path), size: "small", gap: 9, onTap: ["openFileDiff", path] });
    if (path.length <= 256) row.contextMenu("change-file", path);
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
      ui.row([
        ui.text(t("Conflicts"), { key: "conflicts-title", size: "small", weight: "semibold", tone: "danger" }),
        ui.text(String(files.length), { key: "conflicts-count", size: "small", tone: "muted" }),
      ], { key: "conflicts-head-row", gap: 8 }),
    ], { key: "conflicts-head", variant: "section", size: "small", gap: 0 }),
    stack(ui, rows, { key: "conflicts-list" }),
  ], { key: "conflicts-section" });
}

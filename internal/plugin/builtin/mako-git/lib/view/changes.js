// Changes section: collapsible header + hierarchical file tree with collapsed
// single-child directory chains, aggregated +added/-removed badges, tri-state
// commit pick checkboxes, tap-to-open-diff, and file/dir context menus.

import { lineCount } from "../i18n.js";
import { pickedCount, safeKey, sanitizeText } from "../state.js";
import { buildGitTree, countBadges, fileBadges, pickState, statusIcon } from "../tree.js";

function makeContextMenu(ui, key, items) {
  if (typeof ui.contextMenu === "function") {
    return ui.contextMenu(key, items);
  }
  return ui.menu("", items, { key, variant: "context" });
}

export function renderSectionHeader(ui, { key, title, count, open, toggleSection, action, t }) {
  const toggleName = open
    ? t("Collapse {title}", { title })
    : t("Expand {title}", { title });
  const btn = ui.button(title, {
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
  if (count > 0) {
    btn.badges([{ text: lineCount(count), tone: "faint", variant: "soft" }]);
  }
  const kids = [btn];
  if (action) kids.push(action);
  return ui.row(kids, { key: `${key}-head`, gap: 2 });
}

export function renderChangeContextMenus(s, ui, t) {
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

function renderTreeNodes(items, s, ui, t) {
  const allowPick = !s.base;
  const closed = s.closed || {};
  const skip = s.skip || {};

  return items.map((it) => {
    const label = sanitizeText(it.name);
    if (it.dir) {
      const isClosed = Boolean(closed[it.key]);
      const children = renderTreeNodes(it.children, s, ui, t);
      const opts = {
        key: safeKey("d", it.key),
        icon: isClosed ? "folder" : "folder-open",
        checked: !isClosed,
        onChange: ["toggleDir", it.key],
      };
      if (allowPick) {
        opts.placeholder = t("Commit {name}", { name: label });
      }
      const node = ui.treeItem(label, children, opts);
      node.badges(countBadges(it.added, it.removed));
      if (allowPick) {
        node
          .check(pickState(it, skip))
          .onCheck("pick", it.key);
      }
      if (it.key.length <= 256) {
        node.contextMenu("change-dir", it.key);
      }
      return node;
    }

    const si = statusIcon(it.file && it.file.status);
    const opts = {
      key: safeKey("f", it.key),
      icon: si.icon,
      tone: si.tone,
      variant: "badge",
      onTap: ["openFile", it.key],
    };
    if (allowPick) {
      opts.placeholder = t("Commit {name}", { name: label });
    }
    const node = ui.treeItem(label, opts);
    node.badges(fileBadges(it.file, t));
    if (allowPick) {
      node
        .check(pickState(it, skip))
        .onCheck("pick", it.key);
    }
    if (it.key.length <= 256) {
      node.contextMenu("change-file", it.key);
    }
    return node;
  });
}

export function renderChangesBody(s, ui, ctx) {
  const t = ctx.t;
  const st = s.status;
  const files = (st && st.files) || [];

  if (st && st.notRepo) {
    return ui.card([
      ui.text(t("Not a git repository."), { key: "changes-not-repo", size: "small", tone: "muted" }),
    ], { key: "changes-not-repo-pad", variant: "ghost", gap: 0 });
  }
  if (s.statusErr && files.length === 0) {
    return ui.card([
      ui.text(sanitizeText(s.statusErr), { key: "changes-err", size: "small", tone: "danger" }),
    ], { key: "changes-err-pad", variant: "ghost", gap: 0 });
  }
  if (!st) {
    return ui.card([
      ui.progress(0, { key: "changes-loading", variant: "spinner", text: t("Loading…") }),
    ], { key: "changes-loading-pad", variant: "ghost", gap: 0 });
  }
  if (files.length === 0) {
    return ui.card([
      ui.text(t("No changes."), { key: "changes-empty", size: "small", tone: "muted" }),
    ], { key: "changes-empty-pad", variant: "ghost", gap: 0 });
  }

  // A long list shows its first files, sorted by path, and sums up the rest
  // in a row that shows them all: the stashes and branches stay in reach.
  const capped = files.length > CHANGES_SHOWN && !s.allChanges;
  const shown = capped
    ? files.slice().sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0)).slice(0, CHANGES_SHOWN)
    : files;
  const tree = ui.tree(renderTreeNodes(buildGitTree(shown), s, ui, t), { key: "changes-tree" });
  if (!capped) return tree;
  const shownPaths = new Set(shown.map((f) => f.path));
  let added = 0;
  let removed = 0;
  let first = "";
  for (const f of files) {
    if (shownPaths.has(f.path)) continue;
    added += Number(f.added) || 0;
    removed += Number(f.removed) || 0;
    if (!first) first = String(f.path || "").split("/")[0];
  }
  const more = ui.button(t("{first} and {count} more files", { first: sanitizeText(first), count: files.length - shown.length }), {
    key: "changes-more",
    icon: "chevron-down",
    variant: "outline",
    size: "small",
    grow: 1,
    onTap: ["showAllChanges"],
  });
  more.badges(countBadges(added, removed));
  return ui.column([tree, ui.card([more], { key: "changes-more-pad", variant: "ghost", gap: 0 })], { key: "changes-list", gap: 2 });
}

// CHANGES_SHOWN is how many changed files the list shows before summing up
// the rest.
const CHANGES_SHOWN = 30;

export function renderChangesSection(s, ui, ctx) {
  const t = ctx.t;
  const files = (s.status && s.status.files) || [];
  const open = Boolean(s.open && s.open.changes);
  const picked = s.base ? 0 : pickedCount(files, s.skip);
  const children = [
    renderSectionHeader(ui, {
      key: "sec-changes",
      title: t("Changes"),
      count: files.length,
      open,
      toggleSection: "changes",
      action: files.length > 0 && !s.base
        ? ui.text(t("{count} selected", { count: picked }), { key: "changes-picked", size: "small", tone: "faint" })
        : null,
      t,
    }),
  ];
  if (open) {
    children.push(renderChangesBody(s, ui, ctx));
  }
  return ui.column(children, { key: "changes-section", gap: 2 });
}

// renderConflictsSection lists the files a merge, rebase, cherry-pick, or
// revert stopped on, each to open or to hand to an agent to resolve.
export function renderConflictsSection(s, ui, ctx) {
  const t = ctx.t;
  const files = ((s.status && s.status.files) || []).filter((f) => f.status === "conflicted");
  if (files.length === 0 || s.base) return null;
  const rows = files.map((f) => {
    const path = String(f.path || "");
    const slash = path.lastIndexOf("/");
    const name = sanitizeText(slash >= 0 ? path.slice(slash + 1) : path);
    const dir = slash >= 0 ? sanitizeText(path.slice(0, slash)) : "";
    const kids = [
      ui.button(name, {
        key: "open",
        icon: "shield-alert",
        tone: "danger",
        variant: "ghost",
        size: "small",
        grow: 1,
        placeholder: t("Open diff"),
        onTap: ["openFileDiff", path],
      }),
    ];
    if (dir) kids.push(ui.text(dir, { key: "dir", size: "small", tone: "faint" }));
    kids.push(ui.button(t("Resolve with agent"), {
      key: "resolve",
      icon: "sparkles",
      variant: "outline",
      size: "small",
      onTap: ["resolveConflict", path],
    }));
    return ui.row(kids, { key: safeKey("cfl", path), gap: 6 });
  });
  return ui.column([
    ui.card([
      ui.row([
        ui.text(t("Conflicts"), { key: "conflicts-title", size: "small", weight: "semibold", tone: "danger" }),
        ui.text(String(files.length), { key: "conflicts-count", size: "small", tone: "faint" }),
      ], { key: "conflicts-head-row", gap: 6 }),
    ], { key: "conflicts-head", variant: "ghost", gap: 0 }),
    ui.column(rows, { key: "conflicts-list", gap: 1 }),
  ], { key: "conflicts-section", gap: 2 });
}

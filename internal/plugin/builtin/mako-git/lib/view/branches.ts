// Branches collapsible section (local + remote) with row context menus.

import type { PanelState, ScopeContext, Translator, Ui, UiNode } from "../types.js";
import { safeKey, sanitizeText } from "../state.js";
import { renderSectionHeader } from "./changes.js";
import { makeContextMenu } from "./parts.js";

export function renderBranchContextMenus(s: PanelState, ui: Ui, t: Translator): UiNode[] {
  const current = (s.status && s.status.branch) || "HEAD";
  const busy = Boolean(s.busy);

  const currentMenu = makeContextMenu(ui, "branch-current", [
    ui.menuItem(t("Copy name"), { key: "copy", onTap: ["copyBranch"] }),
  ]);

  const localMenu = makeContextMenu(ui, "branch-local", [
    ui.menuItem(t("Switch to branch"), { key: "switch", disabled: busy, onTap: ["checkout"] }),
    ui.menuItem(t("Merge into {branch}", { branch: current }), { key: "merge", disabled: busy, onTap: ["mergeBranch"] }),
    ui.menuItem(t("Rebase {branch} onto this", { branch: current }), { key: "rebase", disabled: busy, onTap: ["rebaseBranch"] }),
    ui.divider({ key: "bl-div-1" }),
    ui.menuItem(t("Delete…"), { key: "del", tone: "danger", disabled: busy, onTap: ["askDeleteBranch"] }),
    ui.menuItem(t("Force delete…"), { key: "fdel", tone: "danger", disabled: busy, onTap: ["askForceDeleteBranch"] }),
    ui.divider({ key: "bl-div-2" }),
    ui.menuItem(t("Copy name"), { key: "copy", onTap: ["copyBranch"] }),
  ]);

  const remoteMenu = makeContextMenu(ui, "branch-remote", [
    ui.menuItem(t("Check out as a local branch"), { key: "track", disabled: busy, onTap: ["trackBranch"] }),
    ui.menuItem(t("Merge into {branch}", { branch: current }), { key: "merge", disabled: busy, onTap: ["mergeBranch"] }),
    ui.menuItem(t("Rebase {branch} onto this", { branch: current }), { key: "rebase", disabled: busy, onTap: ["rebaseBranch"] }),
    ui.divider({ key: "br-div-1" }),
    ui.menuItem(t("Copy name"), { key: "copy", onTap: ["copyBranch"] }),
  ]);

  return [currentMenu, localMenu, remoteMenu];
}

const BRANCH_PAGE_SIZE = 50;

function renderBranchPager(ui: Ui, t: Translator, kind: "local" | "remote", page: number, totalPages: number, start: number, shownCount: number, total: number) {
  return ui.row([
    ui.button(t("Previous"), {
      key: `br-${kind}-prev`,
      variant: "ghost",
      size: "small",
      disabled: page <= 0,
      onTap: ["setBranchPage", kind, page - 1],
    }),
    ui.text(t("{from}–{to} of {total}", {
      from: start + 1,
      to: start + shownCount,
      total,
    }), { key: `br-${kind}-page`, size: "small", tone: "muted", grow: 1 }),
    ui.button(t("Next"), {
      key: `br-${kind}-next`,
      variant: "ghost",
      size: "small",
      disabled: page >= totalPages - 1,
      onTap: ["setBranchPage", kind, page + 1],
    }),
  ], { key: `br-${kind}-pager`, gap: 4 });
}

export function renderBranchesSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const st = s.status || {};
  const current = st.branch || "";
  const local = st.branches || [];
  const remote = st.remoteBranches || [];
  const open = Boolean(s.open && s.open.branches);
  const busy = Boolean(s.busy);

  const head = renderSectionHeader(ui, {
    key: "sec-branches",
    title: t("Branches"),
    count: local.length,
    open,
    toggleSection: "branches",
    action: ui.button("", {
      key: "branches-add",
      icon: "plus",
      variant: "ghost",
      size: "small",
      placeholder: t("New branch…"),
      disabled: busy,
      onTap: ["askBranch", ""],
    }),
    t,
  });

  if (!open) {
    return ui.column([head], { key: "branches-section", gap: 0 });
  }

  const filterVal = s.ephemeral?.branchesFilter || "";
  const query = filterVal.trim().toLowerCase();
  const filteredLocal = query ? local.filter((n) => n.toLowerCase().includes(query)) : local;
  const filteredRemote = query ? remote.filter((n) => n.toLowerCase().includes(query)) : remote;
  const totalAll = local.length + remote.length;
  const totalMatched = filteredLocal.length + filteredRemote.length;

  const rows: UiNode[] = [];
  const filterRow: UiNode[] = [
    ui.input(filterVal, {
      key: "branches-filter",
      placeholder: t("Filter branches…"),
      grow: 1,
      onChange: ["setBranchesFilter"],
    }),
  ];
  if (filterVal) {
    filterRow.push(
      ui.text(t("Showing {shown} of {total}", { shown: totalMatched, total: totalAll }), {
        key: "branches-filter-count",
        size: "small",
        tone: "faint",
      }),
      ui.button("", {
        key: "branches-filter-clear",
        icon: "x",
        variant: "ghost",
        size: "small",
        placeholder: t("Clear"),
        onTap: ["setBranchesFilter", ""],
      }),
    );
  }
  rows.push(ui.row(filterRow, { key: "branches-filter-row", gap: 4 }));

  if (query && totalMatched === 0) {
    rows.push(ui.text(t("No matching branches."), { key: "branches-filter-empty", size: "small", tone: "muted" }));
    return ui.column([
      head,
      ui.card(rows, { key: "branches-list", variant: "ghost", gap: 1 }),
    ], { key: "branches-section", gap: 0 });
  }

  const branchPage: Partial<PanelState["branchPage"]> = (s.branchPage && typeof s.branchPage === "object") ? s.branchPage : {};
  const localTotalPages = query ? 1 : Math.max(1, Math.ceil(filteredLocal.length / BRANCH_PAGE_SIZE));
  const localPage = query ? 0 : Math.min(Math.max(0, Math.floor(Number(branchPage.local) || 0)), localTotalPages - 1);
  const localStart = localPage * BRANCH_PAGE_SIZE;
  const localSlice = query
    ? filteredLocal.slice(0, BRANCH_PAGE_SIZE)
    : (localTotalPages > 1 ? filteredLocal.slice(localStart, localStart + BRANCH_PAGE_SIZE) : filteredLocal);

  for (const name of localSlice) {
    const isCur = name === current;
    const btn = ui.button(sanitizeText(name), {
      key: safeKey("bl", name),
      icon: isCur ? "check" : "git-branch",
      tone: isCur ? "accent" : "",
      weight: isCur ? "medium" : undefined,
      variant: "ghost",
      size: "small",
      disabled: busy && !isCur,
      onTap: ["checkout", name],
    });
    if (name.length <= 256) {
      btn.contextMenu(isCur ? "branch-current" : "branch-local", name);
    }
    rows.push(btn);
  }
  if (!query && localTotalPages > 1) {
    rows.push(renderBranchPager(ui, t, "local", localPage, localTotalPages, localStart, localSlice.length, filteredLocal.length));
  } else if (query && filteredLocal.length > localSlice.length) {
    rows.push(ui.text(t("{count} more branches", { count: filteredLocal.length - localSlice.length }), {
      key: "br-local-more",
      size: "small",
      tone: "muted",
    }));
  }

  if (filteredRemote.length > 0) {
    rows.push(ui.card([
      ui.text(t("Remote"), { key: "branches-remote-hdr", size: "small", tone: "faint" }),
    ], { key: "branches-remote-pad", variant: "ghost", gap: 0 }));
    const remoteTotalPages = query ? 1 : Math.max(1, Math.ceil(filteredRemote.length / BRANCH_PAGE_SIZE));
    const remotePage = query ? 0 : Math.min(Math.max(0, Math.floor(Number(branchPage.remote) || 0)), remoteTotalPages - 1);
    const remoteStart = remotePage * BRANCH_PAGE_SIZE;
    const remoteSlice = query
      ? filteredRemote.slice(0, BRANCH_PAGE_SIZE)
      : (remoteTotalPages > 1 ? filteredRemote.slice(remoteStart, remoteStart + BRANCH_PAGE_SIZE) : filteredRemote);
    for (const name of remoteSlice) {
      const btn = ui.button(sanitizeText(name), {
        key: safeKey("br", name),
        icon: "cloud-download",
        tone: "muted",
        variant: "ghost",
        size: "small",
        disabled: busy,
        onTap: ["trackBranch", name],
      });
      if (name.length <= 256) {
        btn.contextMenu("branch-remote", name);
      }
      rows.push(btn);
    }
    if (!query && remoteTotalPages > 1) {
      rows.push(renderBranchPager(ui, t, "remote", remotePage, remoteTotalPages, remoteStart, remoteSlice.length, filteredRemote.length));
    } else if (query && filteredRemote.length > remoteSlice.length) {
      rows.push(ui.text(t("{count} more branches", { count: filteredRemote.length - remoteSlice.length }), {
        key: "br-remote-more",
        size: "small",
        tone: "muted",
      }));
    }
  }

  return ui.column([
    head,
    ui.card(rows, { key: "branches-list", variant: "ghost", gap: 1 }),
  ], { key: "branches-section", gap: 0 });
}

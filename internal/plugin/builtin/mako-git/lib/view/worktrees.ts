// Worktrees collapsible section listing registered git worktrees with
// Main/Dirty/current badges, click-to-switch, and context menus.

import type { PanelState, ScopeContext, Translator, Ui, UiBadge, UiNode } from "../types.js";
import { shortHash } from "../i18n.js";
import { folderName, safeKey, sanitizeText } from "../state.js";
import { renderSectionHeader } from "./changes.js";
import { makeContextMenu } from "./parts.js";

const MAX_WORKTREES_SHOWN = 64;

function normPath(p: string | null | undefined): string {
  const s = String(p || "").replace(/\\/g, "/");
  if (s === "/") return "/";
  return s.replace(/\/+$/, "");
}

export function renderWorktreeContextMenus(s: PanelState, ui: Ui, t: Translator): UiNode[] {
  const busy = Boolean(s.busy);
  const mainMenu = makeContextMenu(ui, "worktree-main", [
    ui.menuItem(t("Open"), { key: "open", onTap: ["openWorktree"] }),
    ui.menuItem(t("Copy path"), { key: "copy", onTap: ["copyPath"] }),
  ]);
  const linkedMenu = makeContextMenu(ui, "worktree-linked", [
    ui.menuItem(t("Open"), { key: "open", onTap: ["openWorktree"] }),
    ui.menuItem(t("Copy path"), { key: "copy", onTap: ["copyPath"] }),
    ui.divider({ key: "wt-div" }),
    ui.menuItem(t("Remove worktree…"), { key: "remove", tone: "danger", disabled: busy, onTap: ["askRemoveWorktree"] }),
  ]);
  return [mainMenu, linkedMenu];
}

export function renderWorktreesSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  const worktrees = (s.status && Array.isArray(s.status.worktrees)) ? s.status.worktrees : [];
  if (worktrees.length === 0) return null;

  const t = ctx.t;
  const open = Boolean(s.open && s.open.worktrees);
  const currentRoot = normPath((s.status && s.status.root) || ctx.folder || "");

  const head = renderSectionHeader(ui, {
    key: "sec-worktrees",
    title: t("Worktrees"),
    count: worktrees.length,
    open,
    toggleSection: "worktrees",
    t,
  });

  if (!open) {
    return ui.column([head], { key: "worktrees-section", gap: 0 });
  }

  const shown = worktrees.slice(0, MAX_WORKTREES_SHOWN);
  const rows: UiNode[] = [];
  for (const wt of shown) {
    const wtPath = String(wt.path || "");
    if (!wtPath) continue;
    const isCur = normPath(wtPath) === currentRoot;
    const name = sanitizeText(folderName(wtPath) || wtPath);
    const branchLabel = wt.branch
      ? sanitizeText(wt.branch)
      : (wt.bare ? t("Bare") : (wt.head ? shortHash(wt.head) : ""));

    const btn = ui.button(name, {
      key: safeKey("wt", wtPath),
      icon: isCur ? "check" : "folder-git-2",
      tone: isCur ? "accent" : "",
      weight: isCur ? "medium" : undefined,
      variant: "ghost",
      size: "small",
      onTap: ["showRepository", wtPath],
    });
    const badges: UiBadge[] = [];
    if (branchLabel) badges.push({ text: branchLabel, tone: "muted", variant: "mono" });
    if (wt.main) badges.push({ text: t("Main"), tone: "accent", variant: "soft" });
    if (wt.dirty) badges.push({ text: t("Dirty"), tone: "warning", variant: "soft" });
    if (wt.locked) badges.push({ text: t("Locked"), tone: "muted", variant: "soft" });
    if (badges.length > 0) btn.badges(badges);
    if (wtPath.length <= 256) {
      btn.contextMenu(wt.main || isCur ? "worktree-main" : "worktree-linked", wtPath);
    }
    rows.push(btn);
  }

  return ui.column([
    head,
    ui.card(rows, { key: "worktrees-list", variant: "ghost", gap: 1 }),
  ], { key: "worktrees-section", gap: 0 });
}

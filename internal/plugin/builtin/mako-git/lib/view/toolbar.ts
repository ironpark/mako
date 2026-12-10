// Top toolbar (row with variant "toolbar"): lifted into the dock header when
// standalone and drawn cleanly under the tab strip when tabbed.

import type { PanelState, ScopeContext, Ui, UiNode } from "../types.js";
import type { RowOptions } from "@mako/plugin";
import { autoFixAvailable, isPrOpen } from "../autofix.js";
import { lineCount } from "../i18n.js";
import { folderName, isDefaultBranch, isRepo, pickedCount, safeKey, sanitizeText } from "../state.js";

function makeToolbar(ui: Ui, children: UiNode[], opts: RowOptions) {
  if (typeof ui.toolbar === "function") {
    return ui.toolbar(children, opts);
  }
  return ui.row(children, { ...(opts || {}), variant: "toolbar" });
}

const MAX_TOOLBAR_BRANCHES = 100;

function normPath(p: string) {
  const s = String(p || "").replace(/\\/g, "/");
  if (s === "/") return "/";
  return s.replace(/\/+$/, "");
}

// folderItems are the project's other folders, when it has several, for
// the panel to show instead: the one it shows checked, the project's
// folder it is in or is.
function folderItems(ui: Ui, ctx: ScopeContext) {
  const folders = Array.isArray(ctx.folders) ? ctx.folders : [];
  if (folders.length < 2) return [];
  const here = normPath(ctx.folder);
  let shown = "";
  let shownLen = -1;
  for (const f of folders) {
    const nf = normPath(f);
    if (!nf) continue;
    const prefix = nf === "/" ? "/" : nf + "/";
    if ((here === nf || here.startsWith(prefix)) && nf.length > shownLen) {
      shown = f;
      shownLen = nf.length;
    }
  }
  return [
    ...folders.map((f) => ui.menuItem(sanitizeText(folderName(f) || f), {
      key: safeKey("repo", f),
      icon: "folder",
      checked: f === shown,
      onTap: ["showRepository", f],
    })),
    ui.divider({ key: "repo-div" }),
  ];
}

export function renderToolbar(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const fallbackName = folderName(ctx.folder || (ctx.roots && ctx.roots[0]) || ctx.projectName || "") || t("Git");

  if (!isRepo(s) || !s.status) {
    const others = folderItems(ui, ctx);
    return makeToolbar(ui, [
      others.length > 0
        ? ui.menu({ text: sanitizeText(fallbackName), icon: "folder" }, others.slice(0, -1), { key: "folder-menu", variant: "outline", weight: "semibold", placeholder: t("Repository") })
        : ui.icon("git-branch", { key: "tb-icon", tone: "muted" }),
      ui.text(others.length > 0 ? "" : fallbackName, { key: "tb-title", weight: "medium", grow: 1 }),
      ui.button("", {
        key: "tb-refresh",
        icon: "refresh-cw",
        variant: "ghost",
        size: "small",
        placeholder: t("Refresh"),
        onTap: ["refresh"],
      }),
    ], { key: "toolbar", gap: 6 });
  }

  const st = s.status;
  const branch = st.branch || fallbackName;
  const branches = st.branches || [];
  const files = st.files || [];
  const wt = st.worktree || null;
  const busy = Boolean(s.busy);

  // Branch dropdown menu (bounded so large repositories never exceed uiblock.maxNodes)
  let shownBranches = branches;
  if (branches.length > MAX_TOOLBAR_BRANCHES) {
    shownBranches = branches.slice(0, MAX_TOOLBAR_BRANCHES);
    if (branches.includes(branch) && !shownBranches.includes(branch)) {
      shownBranches = [branch, ...branches.filter((b) => b !== branch).slice(0, MAX_TOOLBAR_BRANCHES - 1)];
    }
  }
  const branchItems = shownBranches.map((b) =>
    ui.menuItem(sanitizeText(b), {
      key: safeKey("br", b),
      checked: b === branch,
      disabled: busy,
      onTap: ["checkout", b],
    }),
  );
  if (branches.length > shownBranches.length) {
    branchItems.push(ui.menuItem(t("{count} more branches", { count: branches.length - shownBranches.length }), {
      key: "br-more",
      disabled: true,
    }));
  }
  if (branchItems.length > 0) {
    branchItems.push(ui.divider({ key: "br-div" }));
  }
  branchItems.push(ui.menuItem(t("New branch…"), {
    key: "br-new",
    icon: "plus",
    disabled: busy,
    onTap: ["askBranch", ""],
  }));

  // The folder and its branch, side by side, as one control.
  const folder = folderName((st && st.root) || ctx.folder || "") || fallbackName;
  const leftItems = [
    ui.row([
      ui.menu({ text: sanitizeText(folder), icon: "folder" }, [
        ...folderItems(ui, ctx),
        ui.menuItem(t("Copy path"), { key: "folder-copy", icon: "copy", onTap: ["copyPath", (st && st.root) || ctx.folder || ""] }),
      ], { key: "folder-menu", variant: "outline", weight: "semibold", placeholder: t("Repository") }),
      ui.menu(sanitizeText(branch), branchItems, {
        key: "branch-menu",
        icon: "git-branch",
        variant: "outline",
        placeholder: t("Branch"),
      }),
    ], { key: "tb-where", variant: "segmented" }),
  ];

  // Session worktree base toggle: "vs HEAD" / "since <base>"
  if (wt && wt.base) {
    const baseLabel = (s.diffScope === "branch" && s.scoped !== null) ? t("since {base}", { base: wt.base }) : t("vs HEAD");
    leftItems.push(ui.button(baseLabel, {
      key: "base-toggle",
      variant: "ghost",
      size: "small",
      placeholder: t("Compare with HEAD, or with the branch the worktree started from"),
      onTap: ["toggleBase"],
    }));
  }

  // Pull & Push sync buttons with behind/ahead count badges
  const pullLabel = st.upstream ? t("Pull from {upstream}", { upstream: st.upstream }) : t("Pull");
  const pushLabel = st.upstream ? t("Push to {upstream}", { upstream: st.upstream }) : t("Push");

  const pullBtn = ui.button("", {
    key: "tb-pull",
    icon: "arrow-down",
    variant: "ghost",
    size: "small",
    placeholder: pullLabel,
    disabled: busy,
    onTap: ["pull"],
  });
  if ((st.behind ?? 0) > 0) {
    pullBtn.badges([{ text: lineCount(st.behind), tone: "muted", variant: "soft" }]);
  }

  // With commits to push, the push stands out, saying how many.
  const ahead = Number(st.ahead) || 0;
  const behind = Number(st.behind) || 0;
  const canForcePush = !isDefaultBranch(st) && ahead > 0;
  const pushBtn = ui.button(ahead > 0 ? `${t("Push")} ${lineCount(ahead)}` : "", {
    key: "tb-push",
    icon: "arrow-up",
    variant: ahead > 0 ? "secondary" : "ghost",
    tone: ahead > 0 ? "success" : undefined,
    weight: ahead > 0 ? "semibold" : undefined,
    size: ahead > 0 ? undefined : "small",
    placeholder: pushLabel,
    disabled: busy,
    onTap: ["push"],
  });

  const nonConflicted = files.filter((f) => f.status !== "conflicted");
  const selectedCount = pickedCount(nonConflicted, s.skip);
  const hasPartialSelection = selectedCount > 0 && selectedCount < nonConflicted.length;

  // Overflow ⋯ menu
  const moreItems = [
    ui.menuItem(t("Fetch"), { key: "op-fetch", disabled: busy, onTap: ["fetch"] }),
    ui.menuItem(t("Pull"), { key: "op-pull", disabled: busy, onTap: ["pull"] }),
    ui.menuItem(t("Pull (rebase)"), { key: "op-pull-rebase", disabled: busy, onTap: ["pullRebase"] }),
    ui.menuItem(t("Push"), { key: "op-push", disabled: busy, onTap: ["push"] }),
    ui.menuItem(t("Force push (--force-with-lease)…"), {
      key: "op-force-push",
      tone: "warning",
      disabled: busy || !canForcePush,
      onTap: ["askForcePush"],
    }),
    ui.menuItem(t("Create pull request…"), { key: "op-pr", onTap: ["createPR"] }),
  ];

  if (s.forge && s.forge.hasPr && (s.forge.prNumber ?? 0) > 0 && isPrOpen(s.forge.prState) && autoFixAvailable(ctx)) {
    moreItems.push(ui.menuItem(t("Auto-fix settings"), {
      key: "op-autofix",
      icon: "sparkles",
      checked: Boolean(s.autofix && s.autofix.enabled),
      onTap: ["openAutoFixSettings"],
    }));
  }

  moreItems.push(ui.divider({ key: "more-div-1" }));
  if (hasPartialSelection) {
    moreItems.push(
      ui.menuItem(t("Stash selected…"), { key: "op-stash-selected", disabled: busy, onTap: ["askStashSelected"] }),
      ui.menuItem(t("Discard selected…"), { key: "op-discard-selected", tone: "danger", disabled: busy, onTap: ["askDiscardSelected"] }),
    );
  }
  moreItems.push(
    ui.menuItem(t("Stash changes…"), { key: "op-stash", disabled: busy, onTap: ["askStash"] }),
    ui.menuItem(t("Discard all changes…"), {
      key: "op-discard-all",
      tone: "danger",
      disabled: busy || files.length === 0,
      onTap: ["askDiscardAll"],
    }),
  );

  if (wt) {
    const mergeLabel = wt.base
      ? t("Merge into {branch}", { branch: wt.base })
      : t("Merge into the base branch");
    moreItems.push(
      ui.divider({ key: "more-div-wt" }),
      ui.menuItem(mergeLabel, { key: "wt-merge", disabled: busy, onTap: ["worktreeOp", "merge"] }),
      ui.menuItem(t("Open a pull request"), { key: "wt-pr", disabled: busy, onTap: ["worktreeOp", "pull-request"] }),
      ui.menuItem(t("Remove worktree"), { key: "wt-remove", tone: "danger", disabled: busy, onTap: ["worktreeOp", "remove-worktree"] }),
    );
  }

  moreItems.push(
    ui.divider({ key: "more-div-end" }),
    ui.menuItem(t("Refresh"), { key: "op-refresh", icon: "refresh-cw", onTap: ["refresh"] }),
  );

  const moreMenu = ui.menu("", moreItems, {
    key: "more-menu",
    icon: "ellipsis",
    variant: "ghost",
    placeholder: t("Git actions"),
  });

  const rightItems: UiNode[] = [pullBtn, pushBtn];
  if (canForcePush && behind > 0) {
    rightItems.push(ui.button(t("Force push"), {
      key: "tb-force-push",
      icon: "upload",
      variant: "outline",
      tone: "warning",
      size: "small",
      placeholder: t("Force push (--force-with-lease)…"),
      disabled: busy,
      onTap: ["askForcePush"],
    }));
  }
  rightItems.push(moreMenu);

  return makeToolbar(ui, [
    ui.row(leftItems, { key: "tb-left", gap: 4, grow: 1 }),
    ui.row(rightItems, { key: "tb-right", gap: 2 }),
  ], { key: "toolbar", gap: 4 });
}

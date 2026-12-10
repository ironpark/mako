// The source control panel's layout: the toolbar (lifted into the dock's
// header when the panel shows alone), the repository's line on its forge,
// what is under way, the panel's tabs, and the tab shown: the work tree's
// changes with the commit box pinned below them, the history, or the
// forge's pull requests, issues and Actions runs.

import type { PanelState, ScopeContext, Ui, UiNode } from "../types.js";

import { FORGE_KINDS, navOptions } from "../forge.js";
import { attachStateSerializer, isRepo, rememberLocale, stack } from "../state.js";
import { renderBranchContextMenus, renderBranchesSection } from "./branches.js";
import { renderChangeContextMenus, renderChangesBody, renderChangesSection, renderConflictsSection } from "./changes.js";
import { renderCommitBox } from "./commitbox.js";
import { renderDialog } from "./dialogs.js";
import { renderForgeContextMenus, renderForgeView } from "./forge.js";
import { renderCommitContextMenu, renderHistoryPane } from "./history.js";
import { renderForgeLine, renderOperationBanner, renderStatusLine } from "./lines.js";
import { renderStashContextMenu, renderStashesSection } from "./stashes.js";
import { renderToolbar } from "./toolbar.js";
import { renderWorktreeContextMenus, renderWorktreesSection } from "./worktrees.js";

// The host accepts adaptive direction on split nodes.
declare module "@mako/plugin" {
  interface Ui {
    split(first: UiNode, second: UiNode, opts: Omit<NodeOptions, "direction"> & { direction: "auto" }): UiNode;
  }
}

function renderNav(s: PanelState, ui: Ui, ctx: ScopeContext) {
  const opts = navOptions(s, ctx.t);
  const cur = opts.find((o) => o.view === s.view) || opts[0];
  return ui.tabs(cur.label, opts.map((o) => o.label), {
    key: "nav",
    variant: "underline",
    labels: opts.map((o) => o.count),
    onChange: ["setView"],
  });
}

function renderChangesView(s: PanelState, ui: Ui, ctx: ScopeContext, standalone: boolean) {
  const t = ctx.t;
  const kids = [];
  const opBanner = renderOperationBanner(s, ui, ctx);
  if (opBanner) kids.push(opBanner);
  const conflicts = renderConflictsSection(s, ui, ctx);
  const sections = [];
  if (conflicts) sections.push(conflicts);
  sections.push(
    renderChangesSection(s, ui, ctx),
    ui.divider({ key: "stashes-div" }),
    renderStashesSection(s, ui, ctx),
    ui.divider({ key: "branches-div" }),
    renderBranchesSection(s, ui, ctx),
  );
  const worktrees = renderWorktreesSection(s, ui, ctx);
  if (worktrees) {
    sections.push(ui.divider({ key: "worktrees-div" }), worktrees);
  }
  kids.push(ui.scroll([
    stack(ui, sections, { key: "worktree-inner" }),
  ], { key: "worktree-scroll", grow: 1, gap: 0 }));
  const commitBox = renderCommitBox(s, ui, ctx);
  if (commitBox) kids.push(commitBox);
  const worktreePane = ui.column(kids, { key: "worktree-pane", grow: 1, gap: 0 });
  if (!standalone) return worktreePane;
  // Alone and wide, the history stands beside the changes.
  return ui.split(worktreePane, renderHistoryPane(s, ui, ctx, true), {
    key: "main-split",
    direction: "auto",
    ratio: 0.45,
    text: t("History divider"),
    grow: 1,
  });
}

export function renderLayout(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  attachStateSerializer(s);
  rememberLocale(s, ctx);
  const standalone = Boolean(ctx && ctx.view && ctx.view.standalone);
  const repo = isRepo(s);

  // Child 0 is always the toolbar so the GUI lifts it into the dock header
  // when standalone and renders it cleanly under the tab strip when tabbed.
  const rootChildren = [renderToolbar(s, ui, ctx)];

  // Context menu declarations (not drawn visually; referenced by key).
  if (repo) {
    rootChildren.push(
      ...renderChangeContextMenus(s, ui, ctx.t),
      renderStashContextMenu(s, ui, ctx.t),
      ...renderBranchContextMenus(s, ui, ctx.t),
      ...renderWorktreeContextMenus(s, ui, ctx.t),
      renderCommitContextMenu(s, ui, ctx.t),
      ...renderForgeContextMenus(s, ui, ctx),
    );
  }

  const forgeLine = renderForgeLine(s, ui, ctx);
  if (forgeLine) rootChildren.push(forgeLine);

  const statusLine = renderStatusLine(s, ui, ctx);
  if (statusLine) rootChildren.push(statusLine);

  if (!repo) {
    rootChildren.push(ui.scroll([renderChangesBody(s, ui, ctx)], {
      key: "non-repo-scroll",
      grow: 1,
      gap: 0,
    }));
  } else {
    rootChildren.push(renderNav(s, ui, ctx));
    let body;
    if (s.view in FORGE_KINDS && navOptions(s, ctx.t).some((o) => o.view === s.view)) {
      body = renderForgeView(s, ui, ctx);
    } else if (s.view === "history") {
      body = renderHistoryPane(s, ui, ctx, "tab");
    } else {
      body = renderChangesView(s, ui, ctx, standalone);
    }
    rootChildren.push(body);
  }

  const dialog = renderDialog(s, ui, ctx);
  if (dialog) rootChildren.push(dialog);

  return ui.column(rootChildren, { key: "root", fill: true, gap: 0 });
}

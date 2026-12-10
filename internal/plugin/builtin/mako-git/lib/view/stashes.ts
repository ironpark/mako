// Stashes collapsible section with Pop / Apply / Drop actions and context menu.

import type { PanelState, ScopeContext, StashPreviewState, Translator, Ui, UiNode } from "../types.js";
import { ago } from "../i18n.js";
import { safeKey, sanitizeText } from "../state.js";
import { countTexts, renderSectionHeader, statusLetter } from "./changes.js";
import { makeContextMenu } from "./parts.js";

const MAX_STASH_PREVIEW_FILES = 100;

function renderStashPreview(preview: StashPreviewState, ui: Ui, t: Translator): UiNode {
  const idx = preview.index;
  if (preview.loading) {
    return ui.card([
      ui.progress(0, { key: `st-${idx}-loading`, variant: "spinner", text: t("Loading…") }),
    ], { key: `st-${idx}-preview`, variant: "section", size: "small", gap: 0 });
  }
  if (preview.err) {
    return ui.card([
      ui.text(sanitizeText(preview.err), { key: `st-${idx}-err`, size: "small", tone: "danger" }),
    ], { key: `st-${idx}-preview`, variant: "section", size: "small", gap: 0 });
  }
  const files = (preview.info && Array.isArray(preview.info.files)) ? preview.info.files : [];
  if (files.length === 0) {
    return ui.card([
      ui.text(t("No files changed."), { key: `st-${idx}-empty`, size: "small", tone: "muted" }),
    ], { key: `st-${idx}-preview`, variant: "section", size: "small", gap: 0 });
  }
  const shown = files.slice(0, MAX_STASH_PREVIEW_FILES);
  const fileRows: UiNode[] = shown.map((f) => {
    const path = String(f.path || "");
    const st = statusLetter(f.status);
    const kids: UiNode[] = [
      ui.text(st.letter, { key: "st", variant: "mono", size: "small", weight: "medium", tone: st.tone }),
      ui.text(sanitizeText(path), { key: "path", size: "small", grow: 1 }),
    ];
    if (f.binary) {
      kids.push(ui.text(t("binary"), { key: "bin", size: "small", tone: "faint" }));
    } else {
      kids.push(...countTexts(ui, "n", f.added, f.removed));
    }
    return ui.row(kids, { key: safeKey(`stf-${idx}`, path), size: "small", gap: 6, onTap: ["openStashFile", idx, path] });
  });
  if (files.length > shown.length) {
    fileRows.push(ui.text(t("{count} more files", { count: files.length - shown.length }), {
      key: `st-${idx}-more-files`,
      size: "small",
      tone: "muted",
    }));
  }
  return ui.card(fileRows, { key: `st-${idx}-preview`, variant: "section", size: "small", gap: 2 });
}

export function renderStashContextMenu(s: PanelState, ui: Ui, t: Translator): UiNode {
  const busy = Boolean(s.busy);
  return makeContextMenu(ui, "stash", [
    ui.menuItem(t("Pop"), { key: "pop", disabled: busy, onTap: ["stashPop"] }),
    ui.menuItem(t("Apply"), { key: "apply", disabled: busy, onTap: ["stashApply"] }),
    ui.divider({ key: "st-div" }),
    ui.menuItem(t("Drop…"), { key: "drop", tone: "danger", disabled: busy, onTap: ["askDropStash"] }),
  ]);
}

export function renderStashesSection(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode {
  const t = ctx.t;
  const list = (s.status && s.status.stashes) || [];
  const open = Boolean(s.open && s.open.stashes);
  const busy = Boolean(s.busy);

  const head = renderSectionHeader(ui, {
    key: "sec-stashes",
    title: t("Stashes"),
    count: list.length,
    open,
    toggleSection: "stashes",
    action: ui.button("", {
      key: "stashes-add",
      icon: "plus",
      variant: "ghost",
      size: "small",
      placeholder: t("Stash changes…"),
      disabled: busy,
      onTap: ["askStash"],
    }),
    t,
  });

  if (!open) {
    return ui.column([head], { key: "stashes-section", gap: 2 });
  }

  if (list.length === 0) {
    return ui.column([
      head,
      ui.card([
        ui.text(t("No stashes."), { key: "stashes-empty", size: "small", tone: "muted" }),
      ], { key: "stashes-empty-pad", variant: "ghost", gap: 0 }),
    ], { key: "stashes-section", gap: 2 });
  }

  const MAX_STASHES_SHOWN = 50;
  const shown = list.slice(0, MAX_STASHES_SHOWN);
  const selected = s.ephemeral?.selectedStash || null;
  const rows: UiNode[] = [];
  for (const st of shown) {
    const idx = Number(st.index) || 0;
    const isSelected = Boolean(selected && selected.index === idx);
    const msg = sanitizeText(st.message || `stash@{${idx}}`);
    const when = ago(st.time, t);
    const more = ui.menu("", [
      ui.menuItem(t("Apply"), { key: "apply", disabled: busy, onTap: ["stashApply", idx] }),
      ui.menuItem(t("Drop…"), { key: "drop", tone: "danger", disabled: busy, onTap: ["askDropStash", idx] }),
    ], {
      key: "more",
      icon: "ellipsis",
      variant: "ghost",
      placeholder: t("Stash actions"),
    });

    const rowKids = [
      ui.icon(isSelected ? "chevron-down" : "layers", { key: "ic", size: "small", tone: isSelected ? "accent" : "muted" }),
      ui.text(msg, { key: "msg", size: "small", weight: isSelected ? "medium" : undefined, grow: 1 }),
    ];
    if (when) {
      rowKids.push(ui.text(when, { key: "when", size: "small", tone: "faint" }));
    }
    rowKids.push(
      ui.button(t("Pop"), {
        key: "pop",
        variant: "ghost",
        size: "small",
        placeholder: t("Apply the stash and drop it"),
        disabled: busy,
        onTap: ["stashPop", idx],
      }),
      more,
    );

    const row = ui.row(rowKids, { key: `st-${idx}`, gap: 6, onTap: ["selectStash", idx] });
    row.contextMenu("stash", String(idx));
    rows.push(row);
    if (isSelected && selected) {
      rows.push(renderStashPreview(selected, ui, t));
    }
  }
  if (list.length > shown.length) {
    rows.push(ui.text(t("{count} more stashes", { count: list.length - shown.length }), {
      key: "stashes-more",
      size: "small",
      tone: "muted",
    }));
  }

  return ui.column([
    head,
    ui.card(rows, { key: "stashes-list", variant: "ghost", gap: 2 }),
  ], { key: "stashes-section", gap: 2 });
}

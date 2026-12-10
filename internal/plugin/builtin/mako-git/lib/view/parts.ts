// Pieces the panel's views share.

import type { Tone, Ui, UiNode } from "../types.js";

export function makeContextMenu(ui: Ui, key: string, items: UiNode[]): UiNode {
  if (typeof ui.contextMenu === "function") {
    return ui.contextMenu(key, items);
  }
  return ui.menu("", items, { key, variant: "context" });
}

export function note(ui: Ui, key: string, text: string, tone: Tone = "muted"): UiNode {
  return ui.card([ui.text(text, { key: `${key}-text`, size: "small", tone })], { key, variant: "section", gap: 0 });
}

// sectionTitle is a section's heading: its name, its count, and whatever
// stands at the row's end.
export function sectionTitle(ui: Ui, key: string, title: string, count: number, trailing?: UiNode[]): UiNode {
  const kids = [ui.text(title, { key: `${key}-title`, size: "small", weight: "semibold", tone: "muted" })];
  if (count > 0) kids.push(ui.text(String(count), { key: `${key}-count`, size: "small", tone: "muted" }));
  if (trailing && trailing.length > 0) kids.push(ui.text("", { key: `${key}-spacer`, grow: 1 }), ...trailing);
  return ui.card([ui.row(kids, { key: `${key}-row`, gap: 6 })], { key, variant: "section", size: "small", gap: 0 });
}

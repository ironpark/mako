// Pieces the panel's views share.

import type { Message } from "@mako/plugin";
import type { Tone, Translator, Ui, UiNode } from "../types.js";

export function makeContextMenu(ui: Ui, key: string, items: UiNode[]): UiNode {
  if (typeof ui.contextMenu === "function") {
    return ui.contextMenu(key, items);
  }
  return ui.menu("", items, { key, variant: "context" });
}

export function note(ui: Ui, key: string, text: string, tone: Tone = "muted"): UiNode {
  return ui.card([ui.text(text, { key: `${key}-text`, size: "small", tone })], { key, variant: "section", gap: 0 });
}

// listNote is a quiet line among a list's rows, its text under theirs: past
// a small ghost button's padding, its icon and the gap after it, 24 in all.
export function listNote(ui: Ui, key: string, text: string): UiNode {
  return ui.row([
    ui.spacer({ key: "indent" }).gap(18),
    ui.text(text, { key: `${key}-text`, size: "small", tone: "muted", grow: 1 }),
  ], { key, gap: 6 });
}

// sectionTitle is a section's heading: its name, its count, and whatever
// stands at the row's end.
export function sectionTitle(ui: Ui, key: string, title: string, count: number, trailing?: UiNode[]): UiNode {
  const kids = [ui.text(title, { key: `${key}-title`, size: "small", weight: "semibold", tone: "muted" })];
  if (count > 0) kids.push(ui.text(String(count), { key: `${key}-count`, size: "small", tone: "muted" }));
  if (trailing && trailing.length > 0) kids.push(ui.text("", { key: `${key}-spacer`, grow: 1 }), ...trailing);
  return ui.card([ui.row(kids, { key: `${key}-row`, gap: 6 })], { key, variant: "section", size: "small", gap: 0 });
}

// Enter flushes the same filter immediately. The search field cancels
// pending input on clear, even before the first change reaches the panel.
export function filterInput(ui: Ui, key: string, value: string, placeholder: string, action: Message): UiNode {
  return ui.input(value, { key, placeholder, variant: "search", debounceMs: 150, onChange: action, onSubmit: action });
}

export function countedFilter(
  ui: Ui, t: Translator, key: string, value: string, placeholder: string, action: Message, shown: number, total: number,
): UiNode {
  const kids = [filterInput(ui, key, value, placeholder, action)];
  if (value) {
    kids.push(ui.text(t("Showing {shown} of {total}", { shown, total }), {
      key: `${key}-count`, size: "small", tone: "muted",
    }));
  }
  return ui.column(kids, { key: `${key}-row`, gap: 4 });
}

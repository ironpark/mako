// In-memory forge item cache, item navigation, dialog openers, and open command application.

import type {
  ForgeItem,
  ForgeItemState,
  ForgeKind,
  ForgeServiceViewResponse,
  KeptForgeItem,
  PanelState,
} from "../types.js";
import { ephemeralOf, openDialog } from "../state.js";
import { collectLabelCounts } from "../forge_filter.js";
import { FORGE_KINDS, KIND_VIEWS, isForgeKind, isPanelView, itemNumber } from "./meta.js";

// ITEMS_KEPT is how many pull requests, issues and runs read in full a
// panel keeps, to show again at once when opened again.
const ITEMS_KEPT = 20;

// keptItems are the items a panel read in full, newest last, kept with the
// panel's ephemeral state and not saved with it.
export function keptItems(s: PanelState): KeptForgeItem[] {
  const ep = ephemeralOf(s);
  if (!Array.isArray(ep.keptItems)) ep.keptItems = [];
  return ep.keptItems;
}

export function keepItem(s: PanelState, it: ForgeItemState): void {
  if (!it.detail || it.err || (!it.runId && !it.releaseId && it.number <= 0)) return;
  const list = keptItems(s);
  const i = list.findIndex((x) => x.kind === it.kind && x.number === it.number && x.runId === it.runId && x.releaseId === it.releaseId);
  if (i >= 0) list.splice(i, 1);
  list.push({ kind: it.kind, number: it.number, runId: it.runId, releaseId: it.releaseId, detail: it.detail, at: it.at });
  if (list.length > ITEMS_KEPT) list.splice(0, list.length - ITEMS_KEPT);
}

export function openItem(s: PanelState, kind: string, number: number | string): void {
  if (!isForgeKind(kind)) return;
  const runId = kind === "run" ? String(number) : undefined;
  const releaseId = kind === "release" ? String(number) : undefined;
  const n = kind === "run" || kind === "release" ? 0 : itemNumber(number);
  if (n < 0 || (kind === "run" && !/^[1-9][0-9]*$/.test(runId || "")) || (kind === "release" && !/^[1-9][0-9]*$/.test(releaseId || ""))) return;
  s.view = KIND_VIEWS[kind];
  if (!s.item || s.item.kind !== kind || s.item.number !== n || s.item.runId !== runId || s.item.releaseId !== releaseId) {
    // One read before shows at once, read again as it goes stale.
    const kept = keptItems(s).find((x) => x.kind === kind && x.number === n && x.runId === runId && x.releaseId === releaseId);
    s.item = kept
      ? { kind, number: n, runId, releaseId, detail: kept.detail, err: "", at: kept.at }
      : { kind, number: n, runId, releaseId, detail: null, err: "", at: 0 };
    s.comment = "";
    const ep = ephemeralOf(s);
    ep.descOpen = null;
    ep.allPrFiles = false;
  }
}

export function closeItem(s: PanelState): void {
  s.item = null;
  s.comment = "";
}

export function openPrDialog(s: PanelState): void {
  openDialog(s, { kind: "pr", title: "", body: "", base: "", draft: false, err: "" });
}

export function openReleaseDialog(s: PanelState): void {
  openDialog(s, { kind: "release", tag: "", target: "", title: "", body: "", draft: false, prerelease: false, generateNotes: false, err: "" });
}

function repoLabelSuggestions(s: PanelState): string[] {
  const combined: ForgeItem[] = [
    ...(s.lists?.issue?.items || []),
    ...(s.lists?.pr?.items || []),
  ];
  return collectLabelCounts(combined).slice(0, 16).map((l) => l.name);
}

export function openIssueCreateDialog(s: PanelState): void {
  openDialog(s, {
    kind: "issue-create",
    title: "",
    body: "",
    labels: "",
    assignees: "",
    suggestions: repoLabelSuggestions(s),
    err: "",
  });
}

export function openPrEditDialog(s: PanelState, detail: ForgeServiceViewResponse & { item: ForgeItem }): void {
  const it = detail.item;
  openDialog(s, {
    kind: "pr-edit",
    number: Number(it.number) || 0,
    title: String(it.title || ""),
    body: String(detail.body || ""),
    labels: Array.isArray(it.labels) ? it.labels.join(", ") : "",
    suggestions: repoLabelSuggestions(s),
    err: "",
  });
}

// applyOpen shows what the open command's argument names.
export function applyOpen(s: PanelState, arg: string | null | undefined): void {
  const raw = String(arg || "").trim();
  const [what, rest] = raw.includes(":") ? [raw.slice(0, raw.indexOf(":")), raw.slice(raw.indexOf(":") + 1)] : [raw, ""];
  switch (what) {
    case "view":
      if (isPanelView(rest)) {
        s.view = rest;
        s.item = null;
        if (FORGE_KINDS[rest]) s.listForce = true;
      }
      return;
    case "pr":
    case "issue":
      openItem(s, what, rest || 0);
      return;
    case "run":
      if (/^[1-9][0-9]*$/.test(rest)) {
        openItem(s, "run", rest);
      } else {
        s.view = "actions";
        s.item = null;
        s.listForce = true;
      }
      return;
    case "release":
      if (/^[1-9][0-9]*$/.test(rest)) {
        openItem(s, "release", rest);
      } else {
        s.view = "releases";
        s.item = null;
        s.listForce = true;
      }
      return;
    case "commit":
      // A commit by its whole hash, opened in the history.
      if (/^[0-9a-f]{40}([0-9a-f]{24})?$/.test(rest)) {
        s.view = "history";
        s.item = null;
        if (!s.commit || s.commit.hash !== rest) {
          ephemeralOf(s).commitAllFiles = false;
          s.commit = { hash: rest, info: null, loading: true, err: "" };
        }
      }
      return;
    case "create_pr":
      s.view = "prs";
      if (!s.dialog || s.dialog.kind !== "pr") openPrDialog(s);
      return;
    case "create_release":
      s.view = "releases";
      if (!s.dialog || s.dialog.kind !== "release") openReleaseDialog(s);
  }
}

export function findListItem(s: PanelState, kind: ForgeKind, number: number | string): ForgeItem | null {
  const list = s.lists && s.lists[kind];
  return list?.items.find((it) => {
    if (kind === "run") return it.runId === String(number);
    if (kind === "release") return it.releaseId === String(number);
    return it.number === Number(number);
  }) || null;
}

export function shownItem(s: PanelState, kind: string, number: number | string): ForgeItem | null {
  if (!isForgeKind(kind)) return null;
  const item = s.item?.detail?.item;
  if (item?.kind === kind && (
    kind === "run"
      ? item.runId === String(number)
      : kind === "release"
        ? item.releaseId === String(number)
        : item.number === Number(number)
  )) return item;
  return findListItem(s, kind, number);
}

export function prDetail(s: PanelState): (ForgeServiceViewResponse & { item: ForgeItem }) | null {
  const d = s.item && s.item.kind === "pr" && s.item.detail;
  return d && d.item && Number(d.item.number) > 0 ? { ...d, item: d.item } : null;
}

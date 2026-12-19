// Forge tab data loading: lists, item details, stack metadata, and stored review guides.

import type {
  ForgeFilter,
  ForgeItemState,
  ForgeKind,
  Mako,
  PanelState,
  ScopeContext,
} from "../types.js";
import { loadGuide, settleViewed } from "../review.js";
import { attachStateSerializer, ephemeralOf, rememberLocale } from "../state.js";
import { applyOpen, keepItem } from "./cache.js";
import { FORGE_KINDS, errMsg, hasForge } from "./meta.js";
import { QUIET_TTL_MS, loadStackPrs, needsStackPrs } from "./stack.js";

// A list or an item is read again once it is this old.
const LIST_TTL_MS = 30_000;
const ITEM_TTL_MS = 30_000;
const PENDING_TTL_MS = 25_000;
// CLICK_STALE_MS is how old a list or an item a click shows as it was last
// read, the next timed load reading it again: the network is not waited on
// while the user is at the panel. Older than that, the click reads it.
const CLICK_STALE_MS = 2 * 60_000;

export interface ForgeLoaderRuntime {
  mako: Mako;
  pendingOpens: Map<string, { arg: string; at: number }>;
}

// needsForgeLoad reports whether a non-click loadForge() call currently has
// any pending open command, stale forge list/item/stack, or missing PR guide
// to process.
export function needsForgeLoad(
  s: PanelState,
  ctx: ScopeContext,
  runtime: ForgeLoaderRuntime,
): boolean {
  const key = (ctx && ctx.scopeKey) || (s && s.scopeKey) || "";
  const asked = runtime.pendingOpens.get(key);
  if (asked && Date.now() - asked.at < PENDING_TTL_MS) return true;
  if (s.revalidateForge) return true;
  if (!hasForge(s)) return false;
  if (s.view === "history") {
    const cur = s.lists && s.lists.run;
    const age = cur && cur.filter === "all" ? Date.now() - cur.at : Infinity;
    return age >= QUIET_TTL_MS;
  }
  const kind = FORGE_KINDS[s.view];
  if (!kind) return false;
  if (s.item && s.item.kind === kind) {
    const age = s.item.detail ? Date.now() - s.item.at : Infinity;
    if (age >= ITEM_TTL_MS || s.itemForce) return true;
    if (kind === "pr") {
      if (needsStackPrs(s)) return true;
      const n = s.item.number;
      const ep = ephemeralOf(s);
      if (n > 0 && !(ep.guide && ep.guide.pr === n)) return true;
    }
    return false;
  }
  if (s.item) return true;
  const filter: ForgeFilter = (kind === "run" || kind === "release") ? "all" : (s.filters && s.filters[kind]) || "open";
  const cur = s.lists && s.lists[kind];
  const age = cur && cur.filter === filter ? Date.now() - cur.at : Infinity;
  return age >= LIST_TTL_MS || Boolean(s.listForce);
}

// loadForge reads what the panel's view shows of the forge as it goes
// stale. A click's load (click) reads only what it has not read yet, or
// read long ago, and leaves the rest to the next timed load.
export async function loadForge(
  s: PanelState,
  ctx: ScopeContext,
  runtime: ForgeLoaderRuntime,
  click?: boolean,
): Promise<void> {
  const { mako, pendingOpens } = runtime;
  attachStateSerializer(s);
  rememberLocale(s, ctx);
  const key = (ctx && ctx.scopeKey) || (s && s.scopeKey) || "";
  const asked = pendingOpens.get(key);
  if (asked) {
    pendingOpens.delete(key);
    if (Date.now() - asked.at < PENDING_TTL_MS) applyOpen(s, asked.arg);
  }
  const kind = FORGE_KINDS[s.view];
  if (!click) s.revalidateForge = false;
  if (!hasForge(s)) {
    return;
  }
  if (s.view === "history") {
    // The history says how each commit's runs went: the runs, quietly.
    await loadList(s, ctx, "run", true, Boolean(click));
    return;
  }
  if (!kind) {
    return;
  }
  if (s.item && s.item.kind === kind) {
    if (kind === "pr") {
      // Load the PR detail and open PR stack list concurrently to avoid
      // stacking two sequential forge round trips against the call wall limit.
      await Promise.all([
        loadItem(s, ctx, Boolean(click)),
        loadStackPrs(s, ctx, Boolean(click)),
      ]);
      await loadPrGuide(s, ctx, mako);
    } else {
      await loadItem(s, ctx, Boolean(click));
    }
  } else {
    if (s.item) s.item = null;
    await loadList(s, ctx, kind, false, Boolean(click));
  }
}

async function loadList(
  s: PanelState,
  ctx: ScopeContext,
  kind: ForgeKind,
  quiet: boolean,
  click: boolean,
): Promise<void> {
  const filter: ForgeFilter = (kind === "run" || kind === "release") ? "all" : (s.filters && s.filters[kind]) || "open";
  if (!s.lists || typeof s.lists !== "object") s.lists = {};
  const cur = s.lists[kind];
  const age = cur && cur.filter === filter ? Date.now() - cur.at : Infinity;
  // What another view shows beside its own is read as seldom as it keeps.
  if (age < (quiet ? QUIET_TTL_MS : LIST_TTL_MS) && (quiet || !s.listForce)) return;
  if (click && age < CLICK_STALE_MS && (quiet || !s.listForce)) return;
  if (!quiet) s.listForce = false;
  const at = Date.now();
  try {
    const res = await ctx.forge.list({ kind, state: filter, max: kind === "run" ? 40 : 50 });
    s.lists[kind] = {
      filter,
      forge: (res && res.forge) || "",
      ops: (res && Array.isArray(res.ops)) ? res.ops : [],
      items: (res && Array.isArray(res.items)) ? res.items : [],
      err: "",
      at,
    };
    if (res && res.forge) s.forgeName = res.forge;
  } catch (err) {
    const keep = cur && cur.filter === filter ? cur : { filter, forge: "", ops: [], items: [] };
    s.lists[kind] = { ...keep, err: errMsg(err), at };
  }
}

// loadPrGuide reads the review guide kept of the pull request shown, once.
async function loadPrGuide(s: PanelState, ctx: ScopeContext, mako: Mako): Promise<void> {
  const n = s.item ? s.item.number : 0;
  const ep = ephemeralOf(s);
  if (!(n > 0) || (ep.guide && ep.guide.pr === n)) return;
  // One being written still, which the panel went away from and back.
  const run = ep.guideRuns[n];
  if (run) {
    ep.guide = run;
    return;
  }
  const rec = await loadGuide(ctx, mako, (ctx && ctx.scopeKey) || "", n);
  if (s.item && s.item.number === n && !(ep.guide && ep.guide.pr === n)) {
    ep.guide = { pr: n, status: rec ? "done" : "", rec, err: "" };
  }
}

async function loadItem(s: PanelState, ctx: ScopeContext, click: boolean): Promise<void> {
  const it = s.item;
  if (!it) return;
  const age = it.detail ? Date.now() - it.at : Infinity;
  if (age < ITEM_TTL_MS && !s.itemForce) return;
  if (click && age < CLICK_STALE_MS && !s.itemForce) return;
  s.itemForce = false;
  const at = Date.now();
  try {
    const res = await ctx.forge.view(it.kind === "run"
      ? { kind: "run", runId: it.runId || String(it.number) }
      : it.kind === "release"
        ? { kind: "release", releaseId: it.releaseId || String(it.number) }
        : { kind: it.kind, number: it.number });
    if (s.item !== it) return;
    if (res && res.viewer) ephemeralOf(s).viewer = String(res.viewer);
    const next: ForgeItemState = { ...it, detail: res || {}, err: "", at };
    // The branch's pull request, asked for as number 0, goes by its own.
    if (it.kind === "pr" && it.number === 0 && res && res.item && Number(res.item.number) > 0) {
      next.number = Number(res.item.number);
    }
    s.item = next;
    keepItem(s, next);
    if (next.kind === "pr") settleViewed(s, next.number, at);
  } catch (err) {
    if (s.item !== it) return;
    s.item = { ...it, err: errMsg(err), at };
  }
}

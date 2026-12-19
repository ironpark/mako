// Pull request stack discovery and open-PR cache for mako-git.

import type { ForgeItem, PanelState, ScopeContext, StackInfo, StackPrsCache } from "../types.js";
import { stackOf } from "../review.js";
import { ephemeralOf } from "../state.js";

// QUIET_TTL_MS is how long a list another view reads beside its own keeps.
export const QUIET_TTL_MS = 120_000;

// STACK_LIST_MAX is how many open pull requests a stack is told among: a
// list as long may have left out a part of one.
export const STACK_LIST_MAX = 100;

export async function readStackPrs(s: PanelState, ctx: ScopeContext): Promise<StackPrsCache> {
  const res = await ctx.forge.list({ kind: "pr", state: "open", max: STACK_LIST_MAX });
  const items = (res && Array.isArray(res.items)) ? res.items : [];
  const entry: StackPrsCache = { items, at: Date.now(), full: items.length >= STACK_LIST_MAX };
  ephemeralOf(s).stackPrs = entry;
  return entry;
}

// needsStackPrs reports whether a non-click loadStackPrs call would fetch open PRs.
export function needsStackPrs(s: PanelState): boolean {
  const shown = s.lists && s.lists.pr;
  if (shown && shown.filter === "open" && !shown.err && Date.now() - shown.at < QUIET_TTL_MS) return false;
  const cur = ephemeralOf(s).stackPrs;
  const age = cur ? Date.now() - Math.max(cur.at || 0, cur.triedAt || 0) : Infinity;
  return age >= QUIET_TTL_MS;
}

// loadStackPrs reads the open pull requests, which a pull request's stack is
// told from, as seldom as another view's list: the list shown, when it
// lists the open ones.
export async function loadStackPrs(
  s: PanelState,
  ctx: ScopeContext,
  click: boolean,
): Promise<void> {
  const shown = s.lists && s.lists.pr;
  if (shown && shown.filter === "open" && !shown.err && Date.now() - shown.at < QUIET_TTL_MS) return;
  const ep = ephemeralOf(s);
  const cur = ep.stackPrs;
  const age = cur ? Date.now() - Math.max(cur.at || 0, cur.triedAt || 0) : Infinity;
  if (age < QUIET_TTL_MS || (click && cur)) return;
  try {
    await readStackPrs(s, ctx);
  } catch {
    // Read when it was, tried again only as seldom.
    ep.stackPrs = {
      items: cur ? cur.items : [],
      at: cur ? cur.at : 0,
      full: Boolean(cur && cur.full),
      triedAt: Date.now(),
    };
  }
}

// openPrs are the open pull requests the panel read last: the list shown
// of them, or the one read beside it, whichever is newer.
export function openPrs(s: PanelState): ForgeItem[] {
  const shown = s.lists && s.lists.pr;
  const a = shown && shown.filter === "open" && !shown.err && Array.isArray(shown.items) ? shown : null;
  const b = s.ephemeral?.stackPrs && Array.isArray(s.ephemeral.stackPrs.items) ? s.ephemeral.stackPrs : null;
  if (a && (!b || (Number(a.at) || 0) >= (Number(b.at) || 0))) return a.items;
  return b ? b.items : [];
}

// prStack is the stack of the pull request shown, null for none.
export function prStack(s: PanelState): StackInfo | null {
  const d = s.item && s.item.kind === "pr" && s.item.detail;
  if (!d || !d.item) return null;
  return stackOf(openPrs(s), d.item);
}

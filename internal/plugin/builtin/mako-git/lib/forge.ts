// The forge's side of the source control panel: the repository's pull
// requests, issues and Actions runs on GitHub, Forgejo or Gitea, listed, and
// one of them shown in full, to read, comment on, review, check out, run
// again, or hand to an agent. What the window asks the panel to show comes
// through the hidden open command.

import type { PanelRuntime } from "./data.js";
import type { BlockContext, GestureContext, Job } from "@mako/plugin";
import type {
  AgentProfile,
  ForgeCheck,
  ForgeComment,
  ForgeFilter,
  ForgeItem,
  ForgeItemState,
  ForgeKind,
  ForgeServiceFailedLogsResponse,
  ForgeServiceRunRequest,
  ForgeServiceViewResponse,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  KeptForgeItem,
  Mako,
  MergeMethod,
  PanelState,
  PanelView,
  ScopeContext,
  StackInfo,
  Tone,
  Translator,
} from "./types.js";
import type {
  CoreJobMeta,
  LiveGuideState,
  StackPrsEntry,
  ViewedJobPayload,
} from "./state.js";
import { listAvailableAgents, selectFallbackAgent, tailUtf8, utf8Length } from "./autofix.js";
import { lastLines, shortHash } from "./i18n.js";
import {
  GUIDE_SCHEMA,
  GUIDE_TIMEOUT_MS,
  MAX_PROMPT_BYTES,
  MAX_STACK,
  baseRef,
  fitPrompt,
  guidePrompt,
  isViewed,
  loadGuide,
  markViewed,
  missingBranches,
  readGuide,
  saveGuide,
  sectionPrompt,
  settleViewed,
  stackOf,
  viewedDone,
  viewedPending,
} from "./review.js";
import {
  asRuntimeState,
  attachStateSerializer,
  clearNote,
  closeDialog,
  lightReload,
  openDialog,
  rememberLocale,
  setBusy,
  setNote,
  translator,
  truncateRunes,
  unsaved,
} from "./state.js";

// The panel's tabs, in order; those of the forge list a kind of item.
export const VIEWS: readonly PanelView[] = ["changes", "history", "issues", "prs", "actions", "releases"];
export const FORGE_KINDS: Partial<Record<PanelView, ForgeKind>> = { prs: "pr", issues: "issue", actions: "run", releases: "release" };
const KIND_VIEWS: Record<ForgeKind, PanelView> = { pr: "prs", issue: "issues", run: "actions", release: "releases" };
export const FILTERS: readonly ForgeFilter[] = ["open", "closed", "all"];

export interface NavOption {
  view: PanelView;
  label: string;
  count: string;
}

export interface ItemLook {
  label: string;
  tone: Tone;
  icon: string;
}



export interface RunGroup {
  key: string;
  head: string;
  headOid: string;
  title: string;
  event: string;
  updated: string;
  runs: ForgeItem[];
}

interface GuideTag {
  guide: number;
  gen: number;
  scope: string;
  head: string;
}

function isPanelView(v: string): v is PanelView {
  return (VIEWS as readonly string[]).includes(v);
}

function isForgeKind(v: string): v is ForgeKind {
  return v === "pr" || v === "issue" || v === "run" || v === "release";
}

function isForgeFilter(v: string): v is ForgeFilter {
  return (FILTERS as readonly string[]).includes(v);
}

function isViewedJobPayload(v: CoreJobMeta["viewed"]): v is ViewedJobPayload {
  return Boolean(v && typeof v === "object" && "n" in v && "seqs" in v);
}

// A list or an item is read again once it is this old, and while the panel
// shows the forge it loads at least every FORGE_POLL_SECONDS.
const LIST_TTL_MS = 30_000;
const ITEM_TTL_MS = 30_000;
// QUIET_TTL_MS is how long a list another view reads beside its own keeps.
const QUIET_TTL_MS = 120_000;
const PENDING_TTL_MS = 25_000;
export const FORGE_POLL_SECONDS = 30;
// REVALIDATE_SECONDS is how soon the timed load after a click that showed
// the forge as last read comes: the host's soonest.
export const REVALIDATE_SECONDS = 15;
// CLICK_STALE_MS is how old a list or an item a click shows as it was last
// read, the next timed load reading it again: the network is not waited on
// while the user is at the panel. Older than that, the click reads it.
const CLICK_STALE_MS = 2 * 60_000;
// ITEMS_KEPT is how many pull requests, issues and runs read in full a
// panel keeps, to show again at once when opened again.
const ITEMS_KEPT = 20;

// How much of what the forge wrote the panel shows.
const MAX_BODY_RUNES = 16_000;
const MAX_COMMENT_RUNES = 4_000;


function errMsg(err: unknown): string {
  if (err && typeof err === "object" && "message" in err && (err as { message?: unknown }).message) {
    return String((err as { message?: unknown }).message);
  }
  return String(err || "");
}

// forgeLabel names a forge as its users do.
export function forgeLabel(forge: string | null | undefined): string {
  switch (forge) {
    case "forgejo":
      return "Forgejo";
    case "gitea":
      return "Gitea";
    default:
      return "GitHub";
  }
}

// forgeIcon is a forge's icon.
export function forgeIcon(forge: string | null | undefined): string {
  return !forge || forge === "github" ? "github" : "git-merge";
}

// hasForge says the panel's repository is on a forge, or may be: its tabs
// show until the branch's status says there is none.
export function hasForge(s: Pick<PanelState, "forgeName" | "forgeChecked">): boolean {
  return Boolean(s.forgeName) || !s.forgeChecked;
}

// navOptions are the panel's tabs, each its view, its label, and the count
// beside it: the changes' is how many files changed.
export function navOptions(s: PanelState, t: Translator): NavOption[] {
  const files = (s.status && s.status.files) || [];
  const labels: Record<PanelView, string> = {
    changes: t("Changes (tab)"),
    history: t("History"),
    prs: t("PRs"),
    issues: t("Issues"),
    actions: t("Actions"),
    releases: t("Releases"),
  };
  const counts: Partial<Record<PanelView, string>> = {
    changes: files.length > 0 ? String(files.length) : "",
  };
  const forge = hasForge(s);
  return VIEWS.filter((v) => forge || !FORGE_KINDS[v]).map((v) => ({ view: v, label: labels[v], count: counts[v] || "" }));
}

// itemNumber reads a number the forge or an argument gives: a whole number
// at least 0, or -1.
function itemNumber(v: unknown): number {
  const n = Number(v);
  return Number.isFinite(n) && n >= 0 && n === Math.trunc(n) ? n : -1;
}

function itemOf(fields: ForgeItemState): ForgeItemState {
  return unsaved({ ...fields }, { kind: fields.kind, number: fields.number, runId: fields.runId, releaseId: fields.releaseId, detail: null, err: "", at: 0 });
}

// keptItems are the items a panel read in full, newest last, kept with the
// panel's state but not saved with it.
function keptItems(s: PanelState): KeptForgeItem[] {
  const rs = asRuntimeState(s);
  if (!rs.keptItems || !Array.isArray(rs.keptItems.list)) rs.keptItems = unsaved({ list: [] }, undefined);
  return rs.keptItems.list;
}

function keepItem(s: PanelState, it: ForgeItemState): void {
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
    s.item = itemOf(kept
      ? { kind, number: n, runId, releaseId, detail: kept.detail, err: "", at: kept.at }
      : { kind, number: n, runId, releaseId, detail: null, err: "", at: 0 });
    s.comment = "";
    const rs = asRuntimeState(s);
    rs.descOpen = null;
    rs.allPrFiles = false;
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
          asRuntimeState(s).commitAllFiles = false;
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

// loadForge reads what the panel's view shows of the forge as it goes
// stale. A click's load (click) reads only what it has not read yet, or
// read long ago, and leaves the rest to the next timed load.
export async function loadForge(
  s: PanelState,
  ctx: ScopeContext,
  runtime: PanelRuntime,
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
    await loadItem(s, ctx, Boolean(click));
    if (kind === "pr") {
      // The stack it is one of is told from the open pull requests.
      await loadStackPrs(s, ctx, Boolean(click));
      await loadPrGuide(s, ctx, mako);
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
    s.lists[kind] = unsaved({
      filter,
      forge: (res && res.forge) || "",
      ops: (res && Array.isArray(res.ops)) ? res.ops : [],
      items: (res && Array.isArray(res.items)) ? res.items : [],
      err: "",
      at,
    }, undefined);
    if (res && res.forge) s.forgeName = res.forge;
  } catch (err) {
    const keep = cur && cur.filter === filter ? cur : { filter, forge: "", ops: [], items: [] };
    s.lists[kind] = unsaved({ ...keep, err: errMsg(err), at }, undefined);
  }
}

// loadStackPrs reads the open pull requests, which a pull request's stack is
// told from, as seldom as another view's list: the list shown, when it
// lists the open ones.
async function loadStackPrs(
  s: PanelState,
  ctx: ScopeContext,
  click: boolean,
): Promise<void> {
  const shown = s.lists && s.lists.pr;
  if (shown && shown.filter === "open" && !shown.err && Date.now() - shown.at < QUIET_TTL_MS) return;
  const rs = asRuntimeState(s);
  const cur = rs.stackPrs;
  const age = cur ? Date.now() - Math.max(cur.at || 0, cur.triedAt || 0) : Infinity;
  if (age < QUIET_TTL_MS || (click && cur)) return;
  try {
    await readStackPrs(s, ctx);
  } catch {
    // Read when it was, tried again only as seldom.
    rs.stackPrs = unsaved({
      items: cur ? cur.items : [],
      at: cur ? cur.at : 0,
      full: Boolean(cur && cur.full),
      triedAt: Date.now(),
    }, undefined);
  }
}

// STACK_LIST_MAX is how many open pull requests a stack is told among: a
// list as long may have left out a part of one.
const STACK_LIST_MAX = 100;

async function readStackPrs(s: PanelState, ctx: ScopeContext): Promise<StackPrsEntry> {
  const res = await ctx.forge.list({ kind: "pr", state: "open", max: STACK_LIST_MAX });
  const items = (res && Array.isArray(res.items)) ? res.items : [];
  const entry: StackPrsEntry = unsaved({ items, at: Date.now(), full: items.length >= STACK_LIST_MAX }, undefined);
  asRuntimeState(s).stackPrs = entry;
  return entry;
}

// openPrs are the open pull requests the panel read last: the list shown
// of them, or the one read beside it, whichever is newer.
export function openPrs(s: PanelState): ForgeItem[] {
  const shown = s.lists && s.lists.pr;
  const a = shown && shown.filter === "open" && !shown.err && Array.isArray(shown.items) ? shown : null;
  const rs = asRuntimeState(s);
  const b = rs.stackPrs && Array.isArray(rs.stackPrs.items) ? rs.stackPrs : null;
  if (a && (!b || (Number(a.at) || 0) >= (Number(b.at) || 0))) return a.items;
  return b ? b.items : [];
}

// prStack is the stack of the pull request shown, null for none.
export function prStack(s: PanelState): StackInfo | null {
  const d = s.item && s.item.kind === "pr" && s.item.detail;
  if (!d || !d.item) return null;
  return stackOf(openPrs(s), d.item);
}

// loadPrGuide reads the review guide kept of the pull request shown, once.
async function loadPrGuide(s: PanelState, ctx: ScopeContext, mako: Mako): Promise<void> {
  const n = s.item ? s.item.number : 0;
  const rs = asRuntimeState(s);
  if (!(n > 0) || (rs.guide && rs.guide.pr === n)) return;
  // One being written still, which the panel went away from and back.
  const run = rs.guideRuns && rs.guideRuns[n];
  if (run) {
    rs.guide = run;
    return;
  }
  const rec = await loadGuide(ctx, mako, (ctx && ctx.scopeKey) || "", n);
  if (s.item && s.item.number === n && !(rs.guide && rs.guide.pr === n)) {
    rs.guide = unsaved<LiveGuideState>({ pr: n, status: rec ? "done" : "", rec, err: "" }, undefined);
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
    const next = itemOf({ ...it, detail: res || {}, err: "", at });
    // The branch's pull request, asked for as number 0, goes by its own.
    if (it.kind === "pr" && it.number === 0 && res && res.item && Number(res.item.number) > 0) {
      next.number = Number(res.item.number);
    }
    s.item = next;
    keepItem(s, next);
    if (next.kind === "pr") settleViewed(s, next.number, at);
  } catch (err) {
    if (s.item !== it) return;
    s.item = itemOf({ ...it, err: errMsg(err), at });
  }
}

// Prompts handed to agents ---------------------------------------------------

function where(c: ForgeComment): string {
  if (!c.path) return "";
  return Number(c.line) > 0 ? `${c.path}:${c.line}` : c.path;
}

// reviewPrompt asks an agent to address a pull request's review: its
// reviews' bodies and its comments on lines, the conversation left out.
export function reviewPrompt(detail: ForgeServiceViewResponse | null | undefined): string {
  const it: ForgeItem = detail?.item || { kind: "pr" };
  const lines = [`Address the review of pull request #${it.number}: ${it.title || ""}`, it.url || ""];
  for (const c of (detail && detail.comments) || []) {
    if (!c.path && !c.review) continue;
    lines.push(`- ${where(c) || c.review} (${c.author}): ${String(c.body || "").trim()}`);
  }
  return fitPrompt(lines.join("\n").trim());
}

// issuePrompt asks an agent to resolve an issue.
export function issuePrompt(detail: ForgeServiceViewResponse | null | undefined): string {
  const it: ForgeItem = detail?.item || { kind: "issue" };
  return fitPrompt(`Resolve issue #${it.number}: ${it.title || ""}\n${it.url || ""}\n\n${(detail && detail.body) || ""}`.trim());
}

// conflictPrompt asks an agent to resolve a conflicted file.
export function conflictPrompt(path: string, operation?: string): string {
  const op = operation || "merge";
  return `Resolve the ${op} conflict in ${path}: keep what both sides meant, remove the conflict markers, and run the tests. Do not continue or abort the ${op} yourself.`;
}

// logsPrompt asks an agent to fix a failed run, its failed steps' logs
// given.
export function logsPrompt(
  run: Pick<ForgeItem, "workflow" | "head" | "url">,
  logs: string,
): string {
  const head = `The ${run.workflow || "CI"} run on ${run.head || "the branch"} failed: ${run.url || ""}\nFix what failed. The failed steps' logs end:\n\`\`\`\n`;
  const tail = "\n```";
  // The logs keep their end, where the failure is.
  const room = MAX_PROMPT_BYTES - utf8Length(head) - utf8Length(tail);
  return head + tailUtf8(logs, Math.max(room, 0)) + tail;
}

// Handlers -------------------------------------------------------------------

function findListItem(s: PanelState, kind: ForgeKind, number: number | string): ForgeItem | null {
  const list = s.lists && s.lists[kind];
  return list?.items.find((it) => {
    if (kind === "run") return it.runId === String(number);
    if (kind === "release") return it.releaseId === String(number);
    return it.number === Number(number);
  }) || null;
}

function shownItem(s: PanelState, kind: string, number: number | string): ForgeItem | null {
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

export function createForgeActions(runtime: PanelRuntime) {
  const { mako } = runtime;
  async function runForge(
    s: PanelState,
    ctx: GestureContext,
    op: ForgeServiceRunRequest["op"],
    label: string,
    meta: CoreJobMeta = {},
  ): Promise<void> {
    if (s.busy) return;
    rememberLocale(s, ctx);
    setBusy(s, label);
    clearNote(s);
    try {
      const res = await ctx.forge.run({ op, tag: op.kind });
      const job = res.jobId;
      if (!job) throw new Error("Missing Forge job ID");
      runtime.jobs.track(s, job, { op: op.kind, forge: true, ...meta });
    } catch (err) {
      setBusy(s, "");
      setNote(s, errMsg(err), true);
    }
  }

  // runForgeQuiet runs what needs no spinner, as marking a file viewed: the
  // panel shows it done at once, and says so only if the forge refuses.
  async function runForgeQuiet(
    s: PanelState,
    ctx: GestureContext,
    op: ForgeServiceRunRequest["op"],
    meta: CoreJobMeta = {},
  ): Promise<boolean> {
    try {
      rememberLocale(s, ctx);
      const res = await ctx.forge.run({ op, tag: op.kind });
      const job = res.jobId;
      if (!job) throw new Error("Missing Forge job ID");
      runtime.jobs.track(s, job, { op: op.kind, forge: true, quiet: true, ...meta });
      return true;
    } catch (err) {
      setNote(s, errMsg(err), true);
      return false;
    }
  }

  function prDetail(s: PanelState): (ForgeServiceViewResponse & { item: ForgeItem }) | null {
    const d = s.item && s.item.kind === "pr" && s.item.detail;
    return d && d.item && Number(d.item.number) > 0 ? { ...d, item: d.item } : null;
  }

  // stackToMove reads the open pull requests again and is the stack of the
  // one shown among them as they are now, before what moves it; null,
  // saying why, when it cannot tell the whole stack.
  async function stackToMove(s: PanelState, ctx: GestureContext): Promise<StackInfo | null> {
    const d = prDetail(s);
    if (!d) return null;
    rememberLocale(s, ctx);
    const t = ctx.t;
    let read: StackPrsEntry;
    try {
      read = await readStackPrs(s, ctx);
    } catch (err) {
      setNote(s, errMsg(err), true);
      return null;
    }
    if (read.full) {
      setNote(s, t("There are too many open pull requests to be sure of the whole stack."), true);
      return null;
    }
    const st = stackOf(read.items, d.item);
    if (!st) {
      setNote(s, t("This pull request is no longer one of a stack."), true);
      return null;
    }
    if (st.truncated) {
      setNote(s, t("This stack has more than {max} pull requests and cannot be moved as a whole.", { max: MAX_STACK }), true);
      return null;
    }
    return st;
  }

  // endGuide ends guide run g, its status and error as said: whatever of
  // it comes back after is dropped.
  function endGuide(
    s: PanelState,
    g: LiveGuideState,
    status: LiveGuideState["status"],
    err: string,
  ): void {
    g.status = status;
    g.err = err;
    g.requestId = "";
    const rs = asRuntimeState(s);
    if (rs.guideRuns && rs.guideRuns[g.pr] === g) delete rs.guideRuns[g.pr];
  }

  // liveGuide is the guide run of pull request n that gen started, while it
  // has not ended: null for one ended, or another's.
  function liveGuide(s: PanelState | null | undefined, n: number, gen: number | undefined): LiveGuideState | null {
    const rs = s ? asRuntimeState(s) : null;
    const g = rs && rs.guideRuns && rs.guideRuns[n];
    return g && g.gen === gen ? g : null;
  }

  const on = {
    setView(s: PanelState, ctx: GestureContext, label?: string): void {
      const opt = navOptions(s, ctx.t).find((o) => o.label === String(label || ""));
      if (!opt || opt.view === s.view) return;
      s.view = opt.view;
      s.item = null;
      s.comment = "";
      // The changes are read already; another tab's list is read as it
      // goes stale, shown meanwhile as it was.
      if (opt.view !== "changes") lightReload(s, ctx);
    },

    openItem(s: PanelState, ctx: GestureContext, kind?: string, number?: number | string): void {
      openItem(s, String(kind || ""), number ?? -1);
      lightReload(s, ctx);
    },

    closeItem(s: PanelState, ctx: GestureContext): void {
      closeItem(s);
      lightReload(s, ctx);
    },

    refreshForge(s: PanelState, ctx: GestureContext): void {
      s.listForce = true;
      s.itemForce = true;
      s.forgeForce = true;
      // The branch's status is read with the work tree's: a full load.
      ctx.reload();
    },

    setFilter(s: PanelState, ctx: GestureContext, kind?: string, filter?: string): void {
      const f = String(filter || "");
      if (!isForgeFilter(f) || (kind !== "pr" && kind !== "issue")) return;
      if (!s.filters || typeof s.filters !== "object") s.filters = { pr: "open", issue: "open" };
      s.filters[kind] = f;
      s.listForce = true;
      lightReload(s, ctx);
    },

    async openUrl(_s: PanelState, ctx: GestureContext, url?: string): Promise<void> {
      const u = String(url || "");
      if (!/^https?:\/\//.test(u)) return;
      await ctx.window.openUrl({ url: u });
    },

    async copyLink(_s: PanelState, ctx: GestureContext, url?: string): Promise<void> {
      if (!url) return;
      await ctx.window.copyText({ text: String(url) });
    },

    // Opens a pull request's or run's URL, found by its number, from a row's
    // context menu.
    async openItemOnForge(s: PanelState, ctx: GestureContext, kind?: string, number?: number | string): Promise<void> {
      const it = shownItem(s, String(kind || ""), number ?? -1);
      if (it && it.url) await on.openUrl(s, ctx, it.url);
    },

    async copyItemLink(s: PanelState, ctx: GestureContext, kind?: string, number?: number | string): Promise<void> {
      const it = shownItem(s, String(kind || ""), number ?? -1);
      if (it && it.url) await on.copyLink(s, ctx, it.url);
    },

    async openPrFile(s: PanelState, ctx: GestureContext, path?: string): Promise<void> {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      const it = d && d.item;
      const f = ((d && d.files) || []).find((x) => x.path === path);
      if (!it || !f || !it.headOid) return;
      const repo = (s.status && s.status.root) || ctx.folder || "";
      await ctx.window.openDiff({
        repo,
        path: f.path || "",
        from: f.from || "",
        status: f.status,
        added: Number(f.added) || 0,
        removed: Number(f.removed) || 0,
        binary: Boolean(f.binary),
        commit: it.headOid,
        pull: Number(it.number) || 0,
        preview: true,
      });
    },

    async checkoutPr(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, ctx, { kind: "pr-checkout", value: { number: n } }, ctx.t("Checking out…"));
    },

    async newPrSession(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const it = shownItem(s, "pr", number ?? -1);
      if (!it) return;
      await ctx.window.newSession({
        worktree: true,
        branch: `pr-${it.number}`,
        base: it.base || "",
        pull: Number(it.number) || 0,
      });
    },

    async sendReview(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      if (!d || !d.item) return;
      await ctx.window.draftMessage({ text: reviewPrompt(d) });
    },

    async startOnIssue(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.item && s.item.kind === "issue" && s.item.detail;
      if (!d || !d.item) return;
      await ctx.window.newSession({ prompt: issuePrompt(d) });
    },

    async resolveConflict(s: PanelState, ctx: GestureContext, path?: string): Promise<void> {
      if (!path) return;
      const op = (s.status && s.status.operation) || "merge";
      await ctx.window.draftMessage({ text: conflictPrompt(String(path), op) });
    },

    showAllPrFiles(s: PanelState, _ctx: GestureContext): void {
      asRuntimeState(s).allPrFiles = true;
    },

    // Viewed files ------------------------------------------------------

    toggleViewedFiles(s: PanelState, _ctx: GestureContext, open?: unknown): void {
      asRuntimeState(s).viewedOpen = Boolean(open);
    },

    async toggleViewed(s: PanelState, ctx: GestureContext, path?: string, val?: unknown): Promise<void> {
      const d = prDetail(s);
      if (!d || !path) return;
      const n = Number(d.item.number);
      const f = (d.files || []).find((x) => x.path === path);
      if (!f) return;
      const viewed = val === "on" || val === true || val === "true";
      const seqs = markViewed(s, n, [path], viewed);
      const ok = await runForgeQuiet(
        s,
        ctx,
        { kind: viewed ? "file-viewed" : "file-unviewed", value: { number: n, paths: [path] } },
        { viewed: { n, seqs } },
      );
      if (!ok) viewedDone(s, n, seqs, false);
    },

    async markAllViewed(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = prDetail(s);
      if (!d) return;
      const n = Number(d.item.number);
      const paths = (d.files || [])
        .filter((f) => !isViewed(s, n, f))
        .map((f) => String(f.path || ""))
        .filter(Boolean)
        .slice(0, 300);
      if (paths.length === 0) return;
      const seqs = markViewed(s, n, paths, true);
      const ok = await runForgeQuiet(s, ctx, { kind: "file-viewed", value: { number: n, paths } }, { viewed: { n, seqs } });
      if (!ok) viewedDone(s, n, seqs, false);
    },

    // Stacks -----------------------------------------------------------

    async askRestack(s: PanelState, ctx: GestureContext, push?: unknown): Promise<void> {
      const st = await stackToMove(s, ctx);
      if (!st) return;
      const t = ctx.t;
      const missing = missingBranches(s.status, st.prs);
      if (missing.length > 0) {
        setNote(s, t("Check out {branch} here first: a restack moves the stack's branches in this work tree.", { branch: missing[0] }), true);
        return;
      }
      const d = prDetail(s);
      const base = baseRef(s.status, st.base, (d && d.remote) || "");
      openDialog(s, {
        kind: "confirm",
        op: "restack",
        branches: st.prs.map((p) => String(p.head || "")),
        branch: base,
        force: Boolean(push),
        variant: "",
        titleKey: push ? "Restack and push {count} branches?" : "Restack {count} branches?",
        titleParams: { count: st.prs.length },
        bodyKey: push
          ? "Each branch is rebased onto the one below it, the bottom onto {base}, and each is pushed to its own branch on the remote with --force-with-lease, unless the remote has commits of it not taken in here. Their commits are rewritten."
          : "Each branch is rebased onto the one below it, the bottom onto {base}. Their commits are rewritten; push them after.",
        bodyParams: { base },
        actionKey: push ? "Restack and push" : "Restack",
        busyKey: "Restacking…",
      });
    },

    // askMerge asks how to merge the pull request shown, or its stack up to
    // it, bottom first.
    async askMerge(s: PanelState, ctx: GestureContext, whole?: unknown): Promise<void> {
      const d = prDetail(s);
      if (!d) return;
      const st = whole ? await stackToMove(s, ctx) : null;
      if (whole && !st) return;
      const prs = st ? st.prs.slice(0, st.index + 1) : [d.item];
      const heads = prs.map((p) => String(p.headOid || ""));
      if (whole && heads.some((h) => !/^[0-9a-f]{7,64}$/.test(h))) {
        setNote(s, ctx.t("The forge did not say the head of each pull request of the stack."), true);
        return;
      }
      openDialog(s, {
        kind: "merge",
        numbers: prs.map((p) => Number(p.number)),
        titles: prs.map((p) => String(p.title || "")),
        heads,
        base: st ? st.base : String(d.item.base || ""),
        method: "merge",
      });
    },

    setMergeMethod(s: PanelState, ctx: GestureContext, label?: string): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "merge" || d.numbers.length > 1) return;
      const t = ctx.t;
      const methods: Record<string, MergeMethod> = {
        [t("Merge commit")]: "merge",
        [t("Squash")]: "squash",
        [t("Rebase")]: "rebase",
      };
      const m = methods[String(label || "")];
      if (m) d.method = m;
    },

    async submitMerge(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "merge") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      closeDialog(s);
      const heads = Array.isArray(d.heads) ? d.heads : [];
      if (d.numbers.length === 1) {
        const req: ForgeServiceRunRequest["op"] = {
          kind: "pr-merge",
          value: { number: d.numbers[0], method: d.method, head: heads[0] || undefined },
        };
        await runForge(s, ctx, req, t("Merging…"));
      } else {
        // A stack merges by merge commits only, as the dialog says.
        await runForge(s, ctx, { kind: "stack-merge", value: { numbers: d.numbers, heads, base: d.base, method: "merge" } }, t("Merging the stack…"));
      }
    },

    // Review guides ----------------------------------------------------

    // reviewGuide has an agent write a guide to the pull request shown, in a
    // checkout of its head, fetched first.
    async reviewGuide(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = prDetail(s);
      if (!d || s.busy) return;
      const t = ctx.t;
      const n = Number(d.item.number);
      if (!ctx.projectId) {
        setNote(s, t("Add this folder to a project to have an agent write a review guide."), true);
        return;
      }
      const rs = asRuntimeState(s);
      if (!rs.guideRuns || typeof rs.guideRuns !== "object") rs.guideRuns = unsaved({}, undefined);
      if (rs.guideRuns[n]) return; // being written already
      const prev = rs.guide && rs.guide.pr === n ? rs.guide.rec : null;
      const gen = (Number(rs.guideGen) || 0) + 1;
      rs.guideGen = gen;
      const g = unsaved<LiveGuideState>({
        pr: n, gen, status: "fetching", rec: prev, err: "", requestId: "",
        project: ctx.projectId, root: ctx.folder || "", scopeKey: ctx.scopeKey || "",
      }, undefined);
      rs.guide = g;
      rs.guideRuns[n] = g;
      rs.guideOpen = {};
      await runForge(s, ctx, { kind: "pr-fetch", value: { number: n } }, t("Fetching the pull request…"), { guide: n, gen });
      const waiting = Object.values(rs.jobs || {}).some((j) => j && j.guide === n && j.gen === gen);
      if (!waiting && g.status === "fetching") endGuide(s, g, "error", (s.note && s.note.text) || "");
    },

    // cancelGuide stops the guide being written of the pull request shown:
    // at once in the panel, whatever of it comes back after dropped.
    async cancelGuide(s: PanelState, _ctx: GestureContext): Promise<void> {
      const rs = asRuntimeState(s);
      const g = rs.guide;
      if (!g || !rs.guideRuns || rs.guideRuns[g.pr] !== g) return;
      const requestId = g.requestId;
      endGuide(s, g, g.rec ? "done" : "", "");
      if (!requestId) return;
      try {
        await mako.jobs.cancel(requestId);
      } catch {
        // Gone already.
      }
    },

    toggleGuideSection(s: PanelState, _ctx: GestureContext, i?: number | string, open?: unknown): void {
      const rs = asRuntimeState(s);
      if (!rs.guideOpen || typeof rs.guideOpen !== "object") rs.guideOpen = {};
      rs.guideOpen[String(i)] = Boolean(open);
    },

    async askAboutSection(s: PanelState, ctx: GestureContext, i?: number | string): Promise<void> {
      const d = prDetail(s);
      const rs = asRuntimeState(s);
      const g = rs.guide && rs.guide.rec && rs.guide.rec.guide;
      const sec = g && g.sections[Number(i)];
      if (!d || !sec) return;
      await ctx.window.draftMessage({ text: sectionPrompt(d, sec) });
    },

    async startOnIssueRow(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const it = shownItem(s, "issue", number ?? -1);
      if (!it) return;
      await ctx.window.newSession({ prompt: issuePrompt({ item: it, body: "" }) });
    },

    toggleDesc(s: PanelState, _ctx: GestureContext, open?: unknown): void {
      asRuntimeState(s).descOpen = Boolean(open);
    },

    setComment(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      s.comment = String(val ?? "");
    },

    async comment(s: PanelState, ctx: GestureContext, submitted?: unknown): Promise<void> {
      const it = s.item;
      if (!it || (it.kind !== "pr" && it.kind !== "issue") || !(it.number > 0)) return;
      const vals = ctx.values;
      const body = String(submitted !== undefined ? submitted : (vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (!body.trim()) {
        setNote(s, ctx.t("Write a comment first."), true);
        return;
      }
      await runForge(s, ctx, { kind: "comment", value: { kind: it.kind, number: it.number, body } }, ctx.t("Commenting…"), { clearComment: true });
    },

    async review(s: PanelState, ctx: GestureContext, verdict?: string): Promise<void> {
      const it = s.item;
      if (!it || it.kind !== "pr" || !(it.number > 0)) return;
      const v = String(verdict || "");
      if (v !== "approve" && v !== "request-changes" && v !== "comment") return;
      const vals = ctx.values;
      const body = String((vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (v !== "approve" && !body.trim()) {
        setNote(s, ctx.t("Write a comment first."), true);
        return;
      }
      await runForge(s, ctx, { kind: "review", value: { number: it.number, review: v, body } }, ctx.t("Reviewing…"), { clearComment: true });
    },

    // From a run's context menu, its ID comes last.
    async rerunFromMenu(s: PanelState, ctx: GestureContext, failed?: unknown, runId?: string): Promise<void> {
      await on.rerunRun(s, ctx, runId, failed);
    },

    async rerunRun(s: PanelState, ctx: GestureContext, runId?: string, failed?: unknown): Promise<void> {
      if (!runId) return;
      await runForge(s, ctx, { kind: "run-rerun", value: { runId, failed: Boolean(failed) } }, ctx.t("Starting the run again…"));
    },

    async cancelRun(s: PanelState, ctx: GestureContext, runId?: string): Promise<void> {
      if (!runId) return;
      await runForge(s, ctx, { kind: "run-cancel", value: { runId } }, ctx.t("Cancelling…"));
    },

    async sendFailedLogs(s: PanelState, ctx: GestureContext, runId?: string): Promise<void> {
      if (!runId || s.busy) return;
      const run: ForgeItem = shownItem(s, "run", runId) || { kind: "run", runId };
      setBusy(s, ctx.t("Reading the logs…"));
      clearNote(s);
      let res: ForgeServiceFailedLogsResponse;
      try {
        res = await ctx.forge.failedLogs({ runId });
      } catch (err) {
        setBusy(s, "");
        setNote(s, errMsg(err), true);
        return;
      }
      setBusy(s, "");
      const logs = String((res && res.logs) || "").trim();
      if (!logs) {
        setNote(s, ctx.t("The run left no logs of failed steps."), true);
        return;
      }
      await ctx.window.draftMessage({ text: logsPrompt({
        workflow: (res && res.workflow) || run.workflow,
        head: (res && res.head) || run.head,
        url: (res && res.url) || run.url,
      }, logs) });
    },

    askCreatePR(s: PanelState, _ctx: GestureContext): void {
      openPrDialog(s);
    },

    setPrDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      if (field === "draft") {
        d.draft = val === "on" || val === true || val === "true";
      } else if (field === "title" || field === "body" || field === "base") {
        d[field] = String(val ?? "");
        d.draftGen = (d.draftGen || 0) + 1;
        d.confirmReplace = false;
      }
    },

    cancelPrDraftReplace(s: PanelState, _ctx: GestureContext): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      d.confirmReplace = false;
    },

    async generatePrDraft(s: PanelState, ctx: GestureContext, mode?: unknown): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      const t = ctx.t;
      if (s.busy || d.drafting) return;

      const vals = ctx.values;
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      d.title = pick("pr-title", d.title);
      d.body = pick("pr-body", d.body);
      d.base = pick("pr-base", d.base);

      const force = mode === "force" || mode === true;
      if (!force && (d.title.trim() !== "" || d.body.trim() !== "")) {
        d.confirmReplace = true;
        return;
      }

      const gen = (d.draftGen || 0) + 1;
      d.draftGen = gen;
      const reqId = (d.draftReqId || 0) + 1;
      d.draftReqId = reqId;
      d.drafting = true;
      d.confirmReplace = false;
      d.err = "";
      const snapRoot = s.root;
      const snapScope = s.scopeKey;
      const snapTitle = d.title;
      const snapBody = d.body;
      const snapBase = d.base;
      const dialogRef = d;

      let res: GitServiceDraftTextResponse;
      try {
        const draftReq: GitServiceDraftTextRequest = { kind: "pr", base: d.base.trim() };
        res = await ctx.git.draftText(draftReq);
      } catch (err) {
        if (asRuntimeState(s).dialog === dialogRef && d.draftGen === gen && s.root === snapRoot && s.scopeKey === snapScope) {
          d.err = errMsg(err);
        }
        return;
      } finally {
        if (asRuntimeState(s).dialog === dialogRef && d.draftReqId === reqId) {
          d.drafting = false;
        }
      }

      // Drop stale response if user edited fields, changed base, closed the dialog, or switched repo.
      if (asRuntimeState(s).dialog !== dialogRef || d.draftGen !== gen || s.root !== snapRoot || s.scopeKey !== snapScope) {
        return;
      }
      const latestVals = ctx.values;
      const latestTitle = latestVals["pr-title"] !== undefined ? String(latestVals["pr-title"]) : d.title;
      const latestBody = latestVals["pr-body"] !== undefined ? String(latestVals["pr-body"]) : d.body;
      const latestBase = latestVals["pr-base"] !== undefined ? String(latestVals["pr-base"]) : d.base;
      if (latestTitle !== snapTitle || latestBody !== snapBody || latestBase !== snapBase) {
        return;
      }
      if (!res || !res.available || res.error) {
        d.err = (res && res.error) || t("Could not generate pull request description.");
        return;
      }
      const nextTitle = String(res.title || "").trim();
      const nextBody = String(res.body || "").trim();
      if (!nextTitle && !nextBody) {
        d.err = t("Model returned an empty pull request draft.");
        return;
      }
      d.title = nextTitle;
      d.body = nextBody;
      const resolvedBase = String(res.resolvedBase || "").trim();
      if (resolvedBase && d.base.trim() === "") {
        d.base = resolvedBase;
      }
      d.err = "";
    },

    async submitPrDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = ctx.values;
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      const req: ForgeServiceRunRequest["op"] = {
        kind: "pr-create",
        value: {
          title: pick("pr-title", d.title).trim(),
          body: pick("pr-body", d.body),
          base: pick("pr-base", d.base).trim(),
          draft: vals["pr-draft"] !== undefined ? vals["pr-draft"] === "on" : Boolean(d.draft),
        },
      };
      closeDialog(s);
      await runForge(s, ctx, req, t("Opening the pull request…"));
    },

    askCreateRelease(s: PanelState, _ctx: GestureContext): void {
      openReleaseDialog(s);
    },

    setReleaseDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "release") return;
      if (field === "draft" || field === "prerelease" || field === "generateNotes") {
        d[field] = val === "on" || val === true || val === "true";
      } else if (field === "tag" || field === "target" || field === "title" || field === "body") {
        d[field] = String(val ?? "");
      }
      d.err = "";
    },

    async submitReleaseDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "release") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = ctx.values;
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      const check = (key: string, fallback: boolean) => vals[key] !== undefined ? vals[key] === "on" : Boolean(fallback);
      const tag = pick("rel-tag", d.tag).trim();
      const target = pick("rel-target", d.target).trim();
      const title = pick("rel-title", d.title).trim();
      const body = pick("rel-body", d.body);
      const draft = check("rel-draft", d.draft);
      const prerelease = check("rel-prerelease", d.prerelease);
      const generateNotes = check("rel-gen-notes", d.generateNotes);
      d.tag = tag;
      d.target = target;
      d.title = title;
      d.body = body;
      d.draft = draft;
      d.prerelease = prerelease;
      d.generateNotes = generateNotes;
      if (!tag) {
        d.err = t("Enter a tag name.");
        return;
      }
      if (tag.startsWith("-") || /\s/.test(tag)) {
        d.err = t("Tag name cannot start with '-' or contain spaces.");
        return;
      }
      closeDialog(s);
      await runForge(s, ctx, {
        kind: "release-create",
        value: { tag, target, title, body, draft, prerelease, generateNotes },
      }, t("Creating release…"));
    },

    askDeleteRelease(s: PanelState, _ctx: GestureContext, releaseId?: string): void {
      const id = String(releaseId || (s.item?.kind === "release" ? s.item.releaseId : "") || "");
      if (!id) return;
      const it = shownItem(s, "release", id);
      const tag = (it && (it.tag || it.title)) || `#${id}`;
      openDialog(s, {
        kind: "confirm",
        op: "release-delete",
        forge: true,
        releaseId: id,
        variant: "danger",
        titleKey: "Delete release {tag}?",
        titleParams: { tag },
        bodyKey: "This deletes the release on the forge. The Git tag is not removed.",
        actionKey: "Delete",
        busyKey: "Deleting release…",
      });
    },

    async deleteRelease(s: PanelState, ctx: GestureContext, releaseId?: string): Promise<void> {
      const id = String(releaseId || "");
      if (!id) return;
      await runForge(s, ctx, { kind: "release-delete", value: { releaseId: id } }, ctx.t("Deleting release…"), { releaseId: id });
    },
  };

  async function handleForgeJob(s: PanelState, ctx: BlockContext, job: Job): Promise<void> {
    if (job.status !== "completed" && job.status !== "failed") return;
    const rs = asRuntimeState(s);
    const meta = runtime.jobs.finish(job.jobId || "");
    const ok = job.status === "completed";
    const result = job.result?.kind === "forge" ? job.result.value : undefined;
    const error = job.error?.message || ctx.t("The forge refused it.");
    if (meta.quiet) {
      const v = meta.viewed;
      if (isViewedJobPayload(v)) {
        viewedDone(s, v.n, v.seqs, ok);
        if (!viewedPending(s)) s.itemForce = true;
      }
      if (!ok) setNote(s, error, true);
    } else if (meta.guide) {
      const g = liveGuide(s, meta.guide, meta.gen);
      if (g && ok) {
        clearNote(s);
        await startGuide(s, ctx, g, lastLines(result?.output || "", 1).trim());
      } else if (g) {
        endGuide(s, g, "error", error);
      }
      lightReload(s, ctx);
      return;
    } else {
      if (ok) {
        setNote(s, lastLines(result?.output || "", 2));
        if (meta.clearComment) s.comment = "";
        switch (meta.op || job.tag) {
          case "pr-create": {
            const url = lastLines(result?.output || "", 1).trim();
            const number = result?.number || Number(/\/pulls?\/(\d+)\/?$/.exec(url)?.[1]);
            if (number > 0) openItem(s, "pr", number);
            s.forgeForce = true;
            break;
          }
          case "pr-checkout":
            s.fingerprint = "";
            break;
          case "pr-merge":
          case "stack-merge":
          case "pr-base":
            s.forgeForce = true;
            rs.stackPrs = null;
            break;
          case "release-delete": {
            const deletedId = meta.releaseId || "";
            if (s.item?.kind === "release" && (!deletedId || s.item.releaseId === deletedId)) {
              closeItem(s);
            }
            if (deletedId) {
              const kept = keptItems(s);
              const idx = kept.findIndex((x) => x.kind === "release" && x.releaseId === deletedId);
              if (idx >= 0) kept.splice(idx, 1);
            }
            break;
          }
        }
      } else {
        setNote(s, error, true);
      }
      s.listForce = true;
      s.itemForce = true;
    }
    ctx.reload();
  }

  function openCommand(ctx: GestureContext, arg: string): void {
    if (ctx.scope !== "folder") return;
    runtime.pendingOpens.set(ctx.scopeKey, { arg, at: Date.now() });
    mako.blocks.reload("panel", ctx.scopeKey);
  }

  // startGuide asks an agent for the guide of pull request g.pr, at commit
  // head, fetched: the pull request read again and its change read whole,
  // each of head, and the agent run in a checkout of head, in the folder
  // the head was fetched in.
  async function startGuide(
    s: PanelState,
    ctx: BlockContext,
    g: LiveGuideState,
    head: string,
  ): Promise<void> {
    const scopeKey = ctx.scopeKey;
    const t = ctx.t;
    const live = () => liveGuide(s, g.pr, g.gen) === g;
    const fail = (why: string) => {
      if (!live()) return;
      endGuide(s, g, "error", why);
      ctx.reload();
    };
    if (!/^[0-9a-f]{7,64}$/.test(head)) return fail(t("The forge did not say the pull request's head."));
    const moved = t("The pull request got new commits as its guide was starting: write it again.");
    g.status = "asking";
    g.head = head;
    let d: ForgeServiceViewResponse;
    let diff = "";
    let truncated = false;
    try {
      // The files, the diff and the checkout all of head.
      d = await ctx.forge.view({ kind: "pr", number: g.pr });
      if (!d || !d.item || d.item.headOid !== head) return fail(moved);
      const res = await ctx.forge.diff({ number: g.pr, max: 512 * 1024 });
      diff = String((res && res.diff) || "");
      truncated = Boolean(res && res.truncated);
      const after = await ctx.forge.view({ kind: "pr", number: g.pr, noFiles: true });
      if (!after || !after.item || after.item.headOid !== head) return fail(moved);
    } catch (err) {
      return fail(errMsg(err));
    }
    if (!live()) return;
    g.files = (d.files || []).map((f) => String(f.path || ""));
    const agents = (await listAvailableAgents(ctx)).filter((a: AgentProfile) => a.askable !== false);
    const chosen = selectFallbackAgent(agents, "");
    if (!chosen) return fail(t("No agent on this node may be asked for a review guide."));
    g.agent = chosen.label || chosen.agent;
    // In the folder itself, whose repository has head: never in another
    // folder of the project, which may be another repository.
    let res;
    try {
      res = await ctx.agents.ask({
        agent: chosen.agent,
        profile: chosen.profile || "",
        project: g.project,
        root: g.root,
        prompt: guidePrompt(d, diff, truncated),
        format: "json",
        jsonSchema: JSON.stringify(GUIDE_SCHEMA),
        timeoutMs: GUIDE_TIMEOUT_MS,
        title: t("Write a review guide to pull request #{number}", { number: g.pr }),
        tag: JSON.stringify({ guide: g.pr, gen: g.gen, scope: scopeKey, head }),
        checkout: head,
      });
    } catch (err) {
      return fail(t("Review guides are written in this folder, on this computer: {error}", { error: errMsg(err) }));
    }
    const requestId = res.jobId;
    if (!requestId) return fail("Missing review guide job ID");
    if (!live()) {
      // Cancelled as it was being asked.
      if (requestId) mako.jobs.cancel(requestId).catch(() => {});
      return;
    }
    g.requestId = requestId;
    g.asked = true;
    ctx.reload();
  }

  function guideTag(job: Job): GuideTag | null {
    try {
      const tag: Partial<GuideTag> | null = JSON.parse(job.tag || "");
      if (!tag || typeof tag.guide !== "number" || tag.guide <= 0 || typeof tag.gen !== "number"
          || typeof tag.scope !== "string" || typeof tag.head !== "string") return null;
      return { guide: tag.guide, gen: tag.gen, scope: tag.scope, head: tag.head };
    } catch {
      return null;
    }
  }

  async function handleGuideJob(job: Job, s?: PanelState, ctx?: BlockContext): Promise<void> {
    const tag = guideTag(job);
    if (!tag) return;
    const g = liveGuide(s, tag.guide, tag.gen);
    if (s && (!g || (g.requestId && g.requestId !== job.jobId))) return;
    if (job.status === "running") {
      if (g) g.asked = false;
    } else if (job.status === "failed") {
      if (s && g) {
        const canceled = job.error?.code === "canceled";
        endGuide(s, g, canceled ? (g.rec ? "done" : "") : "error", canceled ? "" : job.error?.message || "");
      }
    } else if (job.result?.kind === "agent-ask") {
      const guide = readGuide(job.result.value.output, g?.files || null);
      if (guide) {
        const rec = { head: tag.head, at: Date.now(), agent: g?.agent || "", guide };
        await saveGuide(null, mako, tag.scope, tag.guide, rec);
        if (s && g) {
          g.rec = rec;
          endGuide(s, g, "done", "");
        }
      } else if (s && g) {
        endGuide(s, g, "error", translator(mako, s)("The agent's answer was not a guide."));
      }
    }
    ctx?.reload();
  }

  return { on, handleForgeJob, openCommand, handleGuideJob };
}

// What lists and items show of themselves ------------------------------------

// stateLook is how an item's state is said and toned.
export function stateLook(it: ForgeItem | null | undefined, t: Translator): ItemLook {
  if (!it) return { label: "", tone: "muted", icon: "circle" };
  if (it.kind === "release") {
    if (it.draft) return { label: t("Draft"), tone: "muted", icon: "tag" };
    if (it.prerelease) return { label: t("Pre-release"), tone: "warning", icon: "tag" };
    if (it.latest) return { label: t("Latest"), tone: "success", icon: "tag" };
    return { label: t("Published"), tone: "accent", icon: "tag" };
  }
  if (it.kind === "run") {
    if (it.state !== "completed") {
      return it.state === "queued"
        ? { label: t("Queued"), tone: "warning", icon: "clock" }
        : { label: t("Running"), tone: "warning", icon: "loader-circle" };
    }
    switch (it.checks) {
      case "success":
        return { label: t("Succeeded"), tone: "success", icon: "circle-check" };
      case "cancelled":
        return { label: t("Cancelled"), tone: "muted", icon: "circle-slash" };
      case "skipped":
        return { label: t("Skipped"), tone: "muted", icon: "circle-slash" };
      default:
        return { label: t("Failed"), tone: "danger", icon: "circle-x" };
    }
  }
  const state = String(it.state || "").toUpperCase();
  if (it.kind === "issue") {
    return state === "OPEN"
      ? { label: t("Open"), tone: "success", icon: "circle-dot" }
      : { label: t("Closed"), tone: "accent", icon: "circle-check" };
  }
  if (it.draft && state === "OPEN") return { label: t("Draft"), tone: "muted", icon: "git-pull-request" };
  if (state === "OPEN") return { label: t("Open"), tone: "success", icon: "git-pull-request" };
  if (state === "MERGED") return { label: t("Merged"), tone: "accent", icon: "git-merge" };
  return { label: t("Closed"), tone: "danger", icon: "git-pull-request" };
}

// checksLook is how a pull request's rolled up checks are said, or null.
export function checksLook(checks: string | null | undefined, t: Translator): ItemLook | null {
  switch (String(checks || "").toLowerCase()) {
    case "success":
      return { label: t("Passed"), tone: "success", icon: "circle-check" };
    case "failure":
      return { label: t("Failed"), tone: "danger", icon: "circle-x" };
    case "pending":
      return { label: t("Running"), tone: "warning", icon: "clock" };
    default:
      return null;
  }
}

// checkLook is how one check or job is said.
export function checkLook(c: ForgeCheck, t: Translator): ItemLook {
  if (c.status && c.status !== "completed") {
    return { label: t("Running"), tone: "warning", icon: "clock" };
  }
  switch (c.conclusion) {
    case "success":
      return { label: t("Passed"), tone: "success", icon: "circle-check" };
    case "skipped":
    case "neutral":
      return { label: t("Skipped"), tone: "muted", icon: "circle-slash" };
    case "cancelled":
      return { label: t("Cancelled"), tone: "muted", icon: "circle-slash" };
    default:
      return { label: t("Failed"), tone: "danger", icon: "circle-x" };
  }
}

export function isFailedRun(it: ForgeItem | null | undefined): boolean {
  return Boolean(it && it.state === "completed" && !["success", "skipped", "cancelled", "neutral"].includes(it.checks || ""));
}

// commitChecks is how the runs of each commit went, by its hash: what the
// history marks its commits with. A commit with a run still under way is
// pending, one with a failed run failed, and any other passed.
export function commitChecks(s: PanelState, t: Translator): Map<string, ItemLook> {
  const out = new Map<string, ItemLook>();
  const list = s.lists && s.lists.run;
  for (const g of runGroups((list && list.items) || [])) {
    if (!g.headOid) continue;
    let roll = "success";
    if (g.runs.some((r) => r.state !== "completed")) roll = "pending";
    else if (g.runs.some(isFailedRun)) roll = "failure";
    else if (!g.runs.some((r) => r.checks === "success")) continue;
    const look = checksLook(roll, t);
    if (look) out.set(g.headOid, look);
  }
  return out;
}

// runGroups gathers runs by the commit they ran on, newest first: one row
// a commit, its workflows its chips.
export function runGroups(items: readonly ForgeItem[] | null | undefined): RunGroup[] {
  const groups: RunGroup[] = [];
  const byHead = new Map<string, RunGroup>();
  for (const it of items || []) {
    const key = it.headOid || `run-${it.runId}`;
    let g = byHead.get(key);
    if (!g) {
      g = { key, head: it.head || "", headOid: it.headOid || "", title: it.title || "", event: it.event || "", updated: it.updated || "", runs: [] };
      byHead.set(key, g);
      groups.push(g);
    }
    g.runs.push(it);
  }
  return groups;
}

export function clip(text: string | null | undefined, max: number): string {
  return truncateRunes(String(text || ""), max);
}

export function clipBody(text: string | null | undefined): string {
  return clip(text, MAX_BODY_RUNES);
}

export function clipComment(text: string | null | undefined): string {
  return clip(text, MAX_COMMENT_RUNES);
}

export { shortHash };

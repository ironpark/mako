// Record defaults, normalization, state mutations, and storage persistence for PR Auto-fix.

import type { GetItemResponse } from "@mako/plugin";
import { sanitizeText, truncateRunes } from "../state.js";
import type { AutoFixRecord, GitServiceStatusResponse, Mako } from "../types.js";
import type {
  AutoFixContext,
  AutoFixEventInput,
  AutoFixPanelState,
  AutoFixRec,
  AutoFixRuntimeEvent,
  AutoFixRuntimePhase,
  AutoFixSession,
  AutoFixUndoSnapshot,
  Ctx,
  DispatchFailReason,
  EnableAutoFixOptions,
  EvaluateResult,
  LiveBranchResult,
  UndoField,
} from "./types.js";
import {
  MAX_ATTEMPT_CHOICES,
  MAX_EVENTS,
  MAX_HANDLED_COMMENTS,
  REQUEST_PREFIX,
  UNDO_FIELDS,
} from "./types.js";
import {
  errMsg,
  expectedLocalBranch,
  forgeBackoffMs,
  isLocalScopeKey,
  normalizePath,
  storageKey,
} from "./policy.js";

export function defaultAutoFix(prNumber: number = 0): AutoFixRec {
  return {
    prNumber: Number(prNumber) || 0,
    scopeKey: "",
    node: "",
    folder: "",
    root: "",
    branch: "",
    localBranch: "",
    prHead: "",
    projectId: "",
    forge: "",
    prTitle: "",
    prAuthor: "",
    prFork: false,
    prAssociation: "",
    runId: "",
    runHead: "",
    enabled: false,
    // autoEnabled records that autofix_default turned this record on rather
    // than an explicit user toggle, so external/non-author PRs are auto-skipped.
    autoEnabled: false,
    // authorVerified says the PR's author matched a non-empty forge viewer.
    authorVerified: false,
    // configured says the pull request's enabled state has been decided (by
    // the user or by autofix_default), so the default does not re-enable one
    // the user turned off.
    configured: false,
    fixCi: true,
    fixReviews: true,
    replyOnGitHub: true,
    // anyAuthor lets comments of people outside the repository start a fix,
    // ownComments the user's own; allowYolo lets a new agent act without
    // asking.
    anyAuthor: false,
    ownComments: false,
    allowYolo: false,
    maxAttempts: 3,
    preferredAgent: "",
    instructions: "",
    phase: "off",
    pauseReason: "",
    // attempts counts automatic CI fixes in a row: a passing CI run, Reset,
    // and Fix now start it again. autoRuns counts automatic fixes of any
    // kind since Auto-fix was turned on, reset, or used with Fix now.
    attempts: 0,
    autoRuns: 0,
    lastTrigger: "",
    lastHeadOid: "",
    lastHint: "",
    lastHandledCiKey: "",
    handledCommentKeys: [],
    // baselinePending takes the comments a pull request already has, when
    // Auto-fix is turned on, for handled: only new ones start a fix.
    baselinePending: false,
    activeSessionId: "",
    activeSessionName: "",
    pendingRequestId: "",
    // asked says the pending start waits for the user to allow it.
    asked: false,
    // undo is what a pending start changed, taken back if it is refused.
    undo: null,
    // hold stops automatic fixes after a start was refused, until the user
    // turns Auto-fix on, resets it, or fixes now.
    hold: false,
    inFlight: false,
    sawBusy: false,
    lastDispatchAt: 0,
    lastCheckAt: 0,
    forgeErrors: 0,
    // dispatchErrors counts sends and starts that failed in a row, for the
    // backoff (nextCheckAt) that keeps a failing dispatch from retrying at
    // every poll.
    dispatchErrors: 0,
    // viewerMisses counts forge reads in a row that could not tell who the
    // user is; viewerRetryAt holds autofix_default off until then.
    viewerMisses: 0,
    viewerRetryAt: 0,
    viewerMissAt: 0,
    notRepoStrikes: 0,
    nextCheckAt: 0,
    // sharedAt is when the state shared with sibling records (attempts,
    // runs, handled comments, hold, backoff) last changed: the newest wins.
    sharedAt: 0,
    lastBgCheckAt: 0,
    lastBgResult: "",
    lastBgSummary: "",
    lastSummary: "",
    lastError: "",
    events: [],
  };
}

export function normalizeAutoFix(input: unknown, prNumber: number = 0): AutoFixRec {
  // input is a record as JSON gave it back: anything at all.
  const raw = input as { [K in keyof AutoFixRecord]?: unknown } | null | undefined;
  const base = defaultAutoFix(Number(prNumber || (raw && raw.prNumber) || 0));
  if (!raw || typeof raw !== "object") return base;
  const maxAttempts = Number(raw.maxAttempts);
  return {
    ...base,
    prNumber: Number(prNumber || raw.prNumber) || 0,
    scopeKey: String(raw.scopeKey || ""),
    node: String(raw.node || ""),
    folder: String(raw.folder || ""),
    root: String(raw.root || ""),
    branch: String(raw.branch || ""),
    localBranch: String(raw.localBranch || ""),
    prHead: String(raw.prHead || ""),
    projectId: String(raw.projectId || ""),
    forge: String(raw.forge || ""),
    prTitle: String(raw.prTitle || ""),
    prAuthor: String(raw.prAuthor || ""),
    prFork: Boolean(raw.prFork),
    prAssociation: String(raw.prAssociation || ""),
    runId: String(raw.runId || ""),
    waitingSessionIds: Array.isArray(raw.waitingSessionIds) ? raw.waitingSessionIds.filter((v): v is string => typeof v === "string") : [],
    runHead: String(raw.runHead || ""),
    enabled: Boolean(raw.enabled),
    autoEnabled: Boolean(raw.autoEnabled),
    authorVerified: Boolean(raw.authorVerified),
    configured: raw.configured !== undefined ? Boolean(raw.configured) : true,
    fixCi: raw.fixCi !== false,
    fixReviews: raw.fixReviews !== false,
    replyOnGitHub: raw.replyOnGitHub !== false,
    anyAuthor: Boolean(raw.anyAuthor),
    ownComments: Boolean(raw.ownComments),
    allowYolo: Boolean(raw.allowYolo),
    maxAttempts: MAX_ATTEMPT_CHOICES.includes(maxAttempts) ? maxAttempts : 3,
    preferredAgent: String(raw.preferredAgent || ""),
    instructions: String(raw.instructions || ""),
    phase: String(raw.phase || (raw.enabled ? "watching" : "off")) as AutoFixRuntimePhase,
    pauseReason: String(raw.pauseReason || ""),
    attempts: Math.max(0, Number(raw.attempts) || 0),
    autoRuns: Math.max(0, Number(raw.autoRuns) || 0),
    lastTrigger: String(raw.lastTrigger || ""),
    lastHeadOid: String(raw.lastHeadOid || ""),
    lastHint: String(raw.lastHint || ""),
    lastHandledCiKey: String(raw.lastHandledCiKey || ""),
    handledCommentKeys: Array.isArray(raw.handledCommentKeys)
      ? raw.handledCommentKeys.map(String).slice(-MAX_HANDLED_COMMENTS)
      : [],
    baselinePending: Boolean(raw.baselinePending),
    activeSessionId: String(raw.activeSessionId || ""),
    activeSessionName: String(raw.activeSessionName || ""),
    pendingRequestId: String(raw.pendingRequestId || ""),
    asked: Boolean(raw.asked),
    undo: raw.undo && typeof raw.undo === "object" ? (raw.undo as AutoFixUndoSnapshot) : null,
    hold: Boolean(raw.hold),
    inFlight: Boolean(raw.inFlight),
    sawBusy: Boolean(raw.sawBusy),
    lastDispatchAt: Number(raw.lastDispatchAt) || 0,
    lastCheckAt: Number(raw.lastCheckAt) || 0,
    forgeErrors: Math.max(0, Number(raw.forgeErrors) || 0),
    dispatchErrors: Math.max(0, Number(raw.dispatchErrors) || 0),
    viewerMisses: Math.max(0, Number(raw.viewerMisses) || 0),
    viewerRetryAt: Number(raw.viewerRetryAt) || 0,
    viewerMissAt: Number(raw.viewerMissAt) || 0,
    notRepoStrikes: Math.max(0, Number(raw.notRepoStrikes) || 0),
    nextCheckAt: Number(raw.nextCheckAt) || 0,
    sharedAt: Number(raw.sharedAt) || 0,
    lastBgCheckAt: Number(raw.lastBgCheckAt) || 0,
    lastBgResult: String(raw.lastBgResult || ""),
    lastBgSummary: String(raw.lastBgSummary || ""),
    lastSummary: String(raw.lastSummary || ""),
    lastError: String(raw.lastError || ""),
    events: Array.isArray(raw.events) ? raw.events.slice(-MAX_EVENTS) : [],
  };
}

// readAutoFixDefault reads the plugin's autofix_default setting for the
// folder's project (falling back to the global setting).
export async function readAutoFixDefault(ctx: Ctx, mako: Mako): Promise<boolean> {
  if (!mako || !mako.settings || typeof mako.settings.getSetting !== "function") return false;
  const scope = ctx && ctx.projectId ? `project:${ctx.projectId}` : "";
  try {
    const res = await mako.settings.getSetting({ key: "autofix_default", scope });
    return Boolean(res && res.setting && res.setting.flag);
  } catch {
    if (!scope) return false;
    try {
      const res = await mako.settings.getSetting({ key: "autofix_default", scope: "" });
      return Boolean(res && res.setting && res.setting.flag);
    } catch {
      return false;
    }
  }
}

type MetadataField =
  | "node"
  | "folder"
  | "root"
  | "localBranch"
  | "branch"
  | "projectId"
  | "forge"
  | "prTitle"
  | "prAuthor"
  | "prAssociation"
  | "runId"
  | "runHead";

export function updateRecordMetadata(rec: AutoFixRec | null | undefined, s: AutoFixPanelState | null | undefined, ctx: Ctx): boolean {
  if (!rec) return false;
  let changed = false;
  const set = <K extends MetadataField>(field: K, val: AutoFixRec[K] | undefined): void => {
    if (val !== undefined && val !== "" && rec[field] !== val) {
      rec[field] = val;
      changed = true;
    }
  };
  const scopeKey = (ctx && ctx.scopeKey) || rec.scopeKey || "";
  if (scopeKey && rec.scopeKey !== scopeKey) {
    rec.scopeKey = scopeKey;
    changed = true;
  }
  const rawNode = (ctx && ctx.node) || (s && s.status && s.status.node) || "";
  if (rawNode) {
    set("node", String(rawNode));
  } else if (!rec.node && isLocalScopeKey(scopeKey)) {
    set("node", "local");
  }
  const folder = normalizePath((ctx && ctx.folder) || (s && s.status && s.status.root) || "");
  const root = normalizePath((s && s.status && s.status.root) || folder);
  set("folder", folder);
  set("root", root);
  const liveBranch = (s && s.status && s.status.branch) || "";
  set("localBranch", liveBranch);
  set("branch", liveBranch);
  if (s && s.status && !s.status.notRepo && s.status.root && rec.notRepoStrikes) {
    rec.notRepoStrikes = 0;
    changed = true;
  }
  set("projectId", (ctx && ctx.projectId) || "");
  if (s && s.forge) {
    set("forge", s.forge.forge || "");
    set("prTitle", s.forge.prTitle || "");
    set("prAuthor", s.forge.prAuthor || "");
    if (s.forge.prFork && !rec.prFork) {
      rec.prFork = true;
      changed = true;
    }
    set("prAssociation", s.forge.prAssociation || "");
    set("runId", s.forge.runId);
    set("runHead", s.forge.runHead || "");
  }
  return changed;
}

export function storageGet(ctx: Ctx, mako: Mako, scopeKey: string, key: string): Promise<GetItemResponse | null> {
  if (ctx && ctx.storage && typeof ctx.storage.getItem === "function") {
    return ctx.storage.getItem(key);
  }
  if (mako && mako.storage) return mako.storage.getItem({ key, scope: scopeKey });
  return Promise.resolve(null);
}

export async function persist(rec: AutoFixRec | null | undefined, mako: Mako): Promise<void> {
  if (!rec || !rec.prNumber || !mako || !mako.storage) return;
  try {
    await mako.storage.setItem({
      scope: rec.scopeKey || "",
      key: storageKey(rec.prNumber),
      value: JSON.stringify(rec),
    });
  } catch {
    // Storage full or unavailable: the record still holds in memory.
  }
}

export async function cancelStart(mako: Mako, reqId: string): Promise<void> {
  if (!reqId) return;
  try {
    await mako.jobs.cancel(reqId);
  } catch {
    // A terminal job can no longer be canceled.
  }
}

// setPhase sets the record's phase, and forgets the last error once it is
// healthy again.
export function setPhase(rec: AutoFixRec, phase: AutoFixRuntimePhase): void {
  rec.phase = phase;
  if (phase !== "error") rec.lastError = "";
}

// clearHold starts the counts again after a user's action: turning Auto-fix
// on, Reset, or Fix now.
export function clearHold(rec: AutoFixRec): void {
  rec.hold = false;
  rec.autoRuns = 0;
  rec.pauseReason = "";
}

// enableAutoFix and disableAutoFix are the toggle. Turning it on takes the
// comments the pull request has for handled and starts the attempts again.
export function enableAutoFix(rec: AutoFixRec, opts: EnableAutoFixOptions = {}): void {
  const auto = Boolean(opts && opts.auto);
  if (!rec.enabled) {
    rec.baselinePending = true;
    rec.attempts = 0;
    rec.lastCheckAt = 0;
    rec.forgeErrors = 0;
    rec.dispatchErrors = 0;
    rec.notRepoStrikes = 0;
    rec.nextCheckAt = 0;
    clearHold(rec);
  }
  if (!auto) {
    rec.viewerMisses = 0;
    rec.viewerRetryAt = 0;
    rec.viewerMissAt = 0;
  }
  rec.enabled = true;
  rec.autoEnabled = auto;
  rec.authorVerified = !rec.autoEnabled;
  rec.configured = !rec.autoEnabled;
  if (rec.phase === "off" || rec.phase === "closed" || rec.phase === "error") setPhase(rec, "watching");
  rec.lastError = "";
}

export function appendEvent(rec: AutoFixRec, ev: AutoFixEventInput): void {
  const list: AutoFixRuntimeEvent[] = Array.isArray(rec.events) ? rec.events.slice(-(MAX_EVENTS - 1)) : [];
  list.push({
    at: new Date().toISOString(),
    kind: String(ev.kind || "info"),
    summary: truncateRunes(sanitizeText(ev.summary || ""), 160),
    sessionId: String(ev.sessionId || ""),
    sessionName: String(ev.sessionName || ""),
    ok: ev.ok !== false,
  });
  rec.events = list;
}

export async function listLocalSessions(mako: Mako): Promise<AutoFixSession[]> {
  if (!mako || !mako.sessions || typeof mako.sessions.listSessions !== "function") return [];
  try {
    const res = await mako.sessions.listSessions({});
    return res && Array.isArray(res.sessions) ? res.sessions : [];
  } catch {
    return [];
  }
}

export async function rememberStart(mako: Mako, rec: AutoFixRec): Promise<void> {
  if (!rec.pendingRequestId || !mako || !mako.storage || typeof mako.storage.setItem !== "function") return;
  try {
    await mako.storage.setItem({
      scope: "",
      key: REQUEST_PREFIX + rec.pendingRequestId,
      value: JSON.stringify({ scopeKey: rec.scopeKey || "", prNumber: rec.prNumber }),
    });
  } catch {
    // The records in memory still name it.
  }
}

export async function forgetStart(mako: Mako, reqId: string): Promise<void> {
  if (!reqId || !mako || !mako.storage || typeof mako.storage.deleteItem !== "function") return;
  try {
    await mako.storage.deleteItem({ scope: "", key: REQUEST_PREFIX + reqId });
  } catch {
    // Nothing kept, or storage unavailable.
  }
}

function snapshotField<K extends UndoField>(o: Partial<Pick<AutoFixRec, UndoField>>, rec: AutoFixRec, k: K): void {
  const v = rec[k];
  o[k] = (Array.isArray(v) ? v.slice() : v) as AutoFixRec[K];
}

export function snapshot(rec: AutoFixRec): AutoFixUndoSnapshot {
  const o: Partial<Pick<AutoFixRec, UndoField>> = {};
  for (const k of UNDO_FIELDS) snapshotField(o, rec, k);
  return o;
}

function restoreField<K extends UndoField>(rec: AutoFixRec, undo: Partial<Pick<AutoFixRec, UndoField>>, k: K): void {
  // An undo read from storage is restored as it was kept.
  rec[k] = undo[k] as AutoFixRec[K];
}

// restoreUndo puts back, from the record's undo, what a dispatch changed.
export function restoreUndo(rec: AutoFixRec): void {
  const undo = rec.undo;
  if (undo && typeof undo === "object") {
    for (const k of UNDO_FIELDS) {
      if (k in undo) restoreField(rec, undo as Partial<Pick<AutoFixRec, UndoField>>, k);
    }
  }
}

// rollback takes back what a start that did not happen marked handled, and
// holds automatic fixes until the user acts, so that a refused start is not
// asked again and again.
export function rollback(rec: AutoFixRec, why: string): void {
  restoreUndo(rec);
  rec.undo = null;
  rec.pendingRequestId = "";
  rec.asked = false;
  rec.inFlight = false;
  rec.sawBusy = false;
  rec.hold = true;
  setPhase(rec, "error");
  rec.lastError = why;
  appendEvent(rec, { kind: "error", summary: why, ok: false });
}

export function recordBackgroundOutcome(rec: AutoFixRec, at: number, result: string | null | undefined, summary?: string | null): void {
  rec.lastBgCheckAt = at;
  rec.lastBgResult = String(result || "");
  if (summary !== undefined) {
    rec.lastBgSummary = truncateRunes(sanitizeText(String(summary || "")), 160);
  }
}

// copyShared copies what sibling records of one pull request share, the
// counts that bound automatic fixes above all, so that two folders of one
// repository do not each get maxAttempts and MAX_AUTO_RUNS: exactly, so that
// a start taken back (rollback) is taken back in every sibling too.
export function copyShared(from: AutoFixRec, to: AutoFixRec): void {
  to.attempts = from.attempts;
  to.autoRuns = from.autoRuns;
  to.lastHandledCiKey = from.lastHandledCiKey;
  to.handledCommentKeys = Array.isArray(from.handledCommentKeys)
    ? from.handledCommentKeys.slice(-MAX_HANDLED_COMMENTS)
    : [];
  to.hold = from.hold;
  to.pauseReason = from.pauseReason;
  to.forgeErrors = from.forgeErrors;
  to.dispatchErrors = from.dispatchErrors;
  to.nextCheckAt = from.nextCheckAt;
  // The cooldown runs from the last dispatch of any sibling; Reset waives it.
  to.lastDispatchAt = from.lastDispatchAt;
  to.sharedAt = from.sharedAt;
}

// dispatchFailed records a send or start that failed. A permanent failure
// holds automatic fixes until the user resets, turns Auto-fix on, or fixes
// now; any other backs off exponentially (longer for a host limit), so that
// no poll retries it at once. Fix now and Reset retry at once either way.
export function dispatchFailed(rec: AutoFixRec, reason: DispatchFailReason, error: unknown, mako: Mako, backoffBaseMs: number): EvaluateResult {
  const msg = errMsg(error);
  const failure = error instanceof mako.Error ? error : undefined;
  const code = failure?.code;
  const now = Date.now();
  rec.dispatchErrors = (Number(rec.dispatchErrors) || 0) + 1;
  setPhase(rec, "error");
  rec.lastError = msg;
  const permanent = reason === "no_agent" || code === "permission-denied" || code === "invalid-argument" || code === "not-found";
  if (permanent) {
    rec.hold = true;
  } else {
    const wait = forgeBackoffMs(rec.dispatchErrors, backoffBaseMs, code === "rate-limited" || code === "quota-exceeded");
    rec.nextCheckAt = now + Math.max(wait, failure?.retryAfterMs || 0);
  }
  appendEvent(rec, { kind: "error", summary: msg, ok: false });
  return { dispatched: false, reason, error: msg, held: permanent };
}

export function buildBackgroundEvalArgs(
  rec: AutoFixRec,
  status: GitServiceStatusResponse | null | undefined,
): { bgState: AutoFixPanelState; bgCtx: AutoFixContext } {
  const node = (status && status.node) || rec.node || "local";
  const folder = rec.folder || rec.root;
  const bgState: AutoFixPanelState = {
    status: {
      root: (status && status.root) || rec.root || folder,
      node,
      branch: (status && status.branch) || "",
      notRepo: Boolean(status && status.notRepo),
      branches: status && Array.isArray(status.branches) ? status.branches : [],
    },
    forge: {
      forge: rec.forge === "github" || rec.forge === "gitea" || rec.forge === "forgejo" ? rec.forge : undefined,
      hasPr: true,
      prNumber: rec.prNumber,
      prTitle: rec.prTitle || "",
      prAuthor: rec.prAuthor || "",
      prFork: Boolean(rec.prFork),
      prAssociation: rec.prAssociation || "",
      prState: "open",
      runId: rec.runId,
      runHead: rec.runHead || "",
    },
    autofix: rec,
  };
  const bgCtx: AutoFixContext = {
    scope: "folder",
    scopeKey: rec.scopeKey,
    node,
    folder,
    projectId: rec.projectId || "",
    sessionId: "",
  };
  return { bgState, bgCtx };
}

export async function checkLiveBackgroundBranch(rec: AutoFixRec, mako: Mako, expectedBranch: string = ""): Promise<LiveBranchResult> {
  if (!mako || !mako.git || typeof mako.git.status !== "function") {
    return { ok: false, reason: "git_error", error: "git.status unavailable" };
  }
  let st: GitServiceStatusResponse | null = null;
  try {
    st = await mako.git.status({ target: { scope: rec.scopeKey }, fresh: true });
  } catch (err) {
    return { ok: false, reason: "git_error", code: err instanceof mako.Error ? err.code : undefined, error: errMsg(err) };
  }
  if (!st || st.notRepo || !st.root) {
    return { ok: false, reason: "not_repo", summary: "not a git repository" };
  }
  rec.notRepoStrikes = 0;
  const want = expectedBranch || expectedLocalBranch(rec);
  const curRoot = normalizePath(st.root);
  const recRoot = normalizePath(rec.root);
  const curBranch = String(st.branch || "");
  const branches = Array.isArray(st.branches) ? st.branches : [];
  const detached = !curBranch || curBranch === "HEAD" || (branches.length > 0 && !branches.includes(curBranch));
  if (detached || (want && curBranch !== want) || (recRoot && curRoot && curRoot !== recRoot)) {
    const why = detached
      ? "detached HEAD"
      : (want && curBranch !== want ? `checked out ${curBranch} (expected ${want})` : "repository changed");
    return { ok: false, reason: "wrong_branch", summary: why };
  }
  return { ok: true, status: st };
}

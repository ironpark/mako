// Stateful PR Auto-fix orchestrator: evaluation loop, background polling,
// sibling synchronization, and session/start-job event handling.

import type { Job, PluginEvent } from "@mako/plugin";
import { jobStatus } from "../jobs.js";
import type {
  ForgeBranchState,
  ForgeServiceFailedLogsResponse,
  ForgeServicePullRequestDetailResponse,
  Mako,
  TickEvent,
} from "../types.js";
import type {
  ActionableComment,
  AutoFixPanelState,
  AutoFixRec,
  BackgroundIndexEntry,
  Ctx,
  EvaluateOptions,
  EvaluateOtherOptions,
  EvaluateResult,
  LoadAutoFixOptions,
} from "./types.js";
import {
  ASK_TIMEOUT_MS,
  BG_CURSOR_KEY,
  DETAIL_POLL_MS,
  FORGE_BACKOFF_BASE_MS,
  INDEX_KEY,
  MAX_AUTO_RUNS,
  MAX_BACKGROUND_PRS,
  MAX_HANDLED_COMMENTS,
  MAX_PROMPT_COMMENTS,
  PICKUP_GRACE_MS,
  POLL_SECONDS,
  REQUEST_PREFIX,
  START_TIMEOUT_MS,
  VIEW_STALE_MS,
} from "./types.js";
import {
  autoFixAvailable,
  computeCiKey,
  cooldownMs,
  errMsg,
  expectedLocalBranch,
  findActionableComments,
  findFailedChecks,
  forgeBackoffMs,
  hasPendingChecks,
  idlePhase,
  isBackgroundReady,
  isExternalOrNonAuthorPr,
  isLocalScopeKey,
  isPrOpen,
  listAvailableAgents,
  mergeKeys,
  normalizePath,
  recordKey,
  repoPrKey,
  runtimeKey,
  sameCommit,
  selectFallbackAgent,
  selectTargetSession,
  sessionAlive,
  sessionBusy,
  storageKey,
} from "./policy.js";
import { buildAutoFixPrompt } from "./prompt.js";
import {
  appendEvent,
  buildBackgroundEvalArgs,
  cancelStart,
  checkLiveBackgroundBranch,
  clearHold,
  copyShared,
  dispatchFailed,
  enableAutoFix,
  forgetStart,
  listLocalSessions,
  normalizeAutoFix,
  persist,
  readAutoFixDefault,
  recordBackgroundOutcome,
  rememberStart,
  restoreUndo,
  rollback,
  setPhase,
  snapshot,
  storageGet,
  updateRecordMetadata,
} from "./store.js";

export function createAutoFix(mako: Mako) {
  // records maps recordKey(scopeKey, pr) to the record every panel instance of
  // that folder shares; views maps the same key to the runtime state keys of
  // the instances showing it, and when each last loaded, to reload them when
  // a session finishes.
  const records = new Map<string, AutoFixRec>();
  const views = new Map<string, Map<string, number>>();
  const pendingStarts = new Map<string, string>();
  const evaluating = new Set<string>();
  const backgroundIndex = new Map<string, BackgroundIndexEntry>();
  let indexLoaded = false;
  let lastPersistedIndex: string | null = null;
  let bgCursorKey = "";
  let bgCursorLoaded = false;
  // The host retains the filter across sleeps. Reconcile it on the first load.
  let subscribedSessions: string | undefined;
  // staleRequests are pending starts that Disable or Reset dropped: their
  // autofix:req:* keys are deleted, and their asks canceled when the host can,
  // at the next async step (flushStaleRequests), as the toggles stay sync.
  const staleRequests = new Set<string>();
  // A session turn end emits session.status("done") followed by
  // session.turnCompleted. Track sequence numbers so a turnCompleted paired
  // with an already-handled done status cannot cancel a fix dispatched after
  // that status transition before the new turn reports busy.
  let sessionEventSeq = 0;
  const pendingTurnCompleteSeq = new Map<string, number>();
  const dispatchSeq = new Map<string, number>();

  // hasEnabledAutoFixForPRs reports whether any pull request in prs has an
  // enabled Auto-fix record for ctx's scope.
  function hasEnabledAutoFixForPRs(ctx: Ctx, prs: readonly ({ number?: number } | null | undefined)[] | null | undefined): boolean {
    if (!Array.isArray(prs) || prs.length === 0) return false;
    const scopeKey = (ctx && ctx.scopeKey) || "";
    for (const pr of prs) {
      const num = Number(pr && pr.number) || 0;
      if (!num) continue;
      const rec = records.get(recordKey(scopeKey, num));
      if (rec && rec.enabled) return true;
    }
    return false;
  }

  function uniqueActivePrKeys(excludeTargetKey: string = ""): Set<string> {
    const seen = new Set<string>();
    for (const [key, entry] of backgroundIndex) {
      const rec = records.get(key);
      if (rec && !rec.enabled) continue;
      const tk = (rec && repoPrKey(rec.root, rec.prNumber)) || recordKey(entry.scopeKey, entry.prNumber);
      if (tk && tk !== excludeTargetKey) seen.add(tk);
    }
    for (const [key, rec] of records) {
      if (!rec || !rec.enabled) continue;
      const tk = repoPrKey(rec.root, rec.prNumber) || key;
      if (tk && tk !== excludeTargetKey) seen.add(tk);
    }
    return seen;
  }

  function canEnableAnotherPr(rec: AutoFixRec | null | undefined): boolean {
    if (!rec) return false;
    const ownKey = repoPrKey(rec.root, rec.prNumber) || recordKey(rec.scopeKey, rec.prNumber);
    return uniqueActivePrKeys(ownKey).size < MAX_BACKGROUND_PRS;
  }

  async function readIndexFromStorage(): Promise<void> {
    try {
      const res = await mako.storage.getItem({ scope: "", key: INDEX_KEY });
      indexLoaded = true;
      if (!res.found || !res.value) return;
      const list: unknown = JSON.parse(res.value);
      if (!Array.isArray(list)) return;
      for (const item of list as ({ scopeKey?: unknown; prNumber?: unknown } | null)[]) {
        const scopeKey = String((item && item.scopeKey) || "");
        const prNumber = Number(item && item.prNumber) || 0;
        if (!scopeKey || !isLocalScopeKey(scopeKey) || !(prNumber > 0)) continue;
        const key = recordKey(scopeKey, prNumber);
        if (!records.has(key) && !backgroundIndex.has(key)) {
          backgroundIndex.set(key, { scopeKey, prNumber });
        }
      }
    } catch {
      // Corrupted or unavailable index: rebuild from live records.
    }
  }

  async function hydrateBackgroundRecords(): Promise<boolean> {
    if (!indexLoaded) {
      await readIndexFromStorage();
    }
    let complete = indexLoaded;
    for (const [key, entry] of backgroundIndex) {
      let rec = records.get(key);
      if (!rec) {
        try {
          const res = await mako.storage.getItem({ scope: entry.scopeKey, key: storageKey(entry.prNumber) });
          if (res && res.found && res.value) {
            rec = records.get(key);
            if (!rec) {
              rec = normalizeAutoFix(JSON.parse(res.value), entry.prNumber);
              rec.scopeKey = entry.scopeKey;
              records.set(key, rec);
            }
          }
        } catch {
          complete = false;
          continue;
        }
      }
      if (!rec || !trackRecord(rec)) {
        backgroundIndex.delete(key);
      }
    }
    return complete;
  }

  function trackRecord(rec: AutoFixRec): boolean {
    return isBackgroundReady(rec) || (rec.inFlight && Boolean(rec.activeSessionId || rec.pendingRequestId));
  }

  async function syncTracking(): Promise<void> {
    if (!await hydrateBackgroundRecords()) return;
    for (const [key, rec] of records) {
      if (trackRecord(rec)) {
        backgroundIndex.set(key, { scopeKey: rec.scopeKey, prNumber: rec.prNumber });
      } else {
        backgroundIndex.delete(key);
      }
    }
    const sorted = [...backgroundIndex.values()]
      .filter((e) => e && e.scopeKey && isLocalScopeKey(e.scopeKey) && Number(e.prNumber) > 0)
      .sort((a, b) => a.scopeKey.localeCompare(b.scopeKey) || a.prNumber - b.prNumber);
    const scheduled = new Set<string>();
    const seenPrs = new Set<string>();
    for (const e of sorted) {
      const rec = records.get(recordKey(e.scopeKey, e.prNumber));
      if (!rec || !isBackgroundReady(rec)) continue;
      const key = repoPrKey(rec.root, rec.prNumber) || recordKey(e.scopeKey, e.prNumber);
      if (!seenPrs.has(key) && seenPrs.size >= MAX_BACKGROUND_PRS) continue;
      seenPrs.add(key);
      scheduled.add(e.scopeKey);
    }
    const serialized = JSON.stringify(sorted);
    if (serialized !== lastPersistedIndex) {
      try {
        if (sorted.length === 0) {
          await mako.storage.deleteItem({ scope: "", key: INDEX_KEY });
        } else {
          await mako.storage.setItem({ scope: "", key: INDEX_KEY, value: serialized });
        }
        lastPersistedIndex = serialized;
      } catch {
        // Storage unavailable: keep live schedule in memory.
      }
    }
    mako.background?.schedule({ interval: scheduled.size ? POLL_SECONDS : 0, scopes: [...scheduled] });
    await syncSessionSubscription();
  }

  // loadAutoFixState links s.autofix to the shared record of the panel's folder
  // and pull request, reading it from storage the first time. When applyDefault
  // is set and the pull request has not been configured yet, autofix_default
  // turns it on automatically. A record loaded or auto-enabled has the panel
  // load again, to poll: the host reads how often before each load, and read
  // none before this one.
  async function loadAutoFixState(
    s: AutoFixPanelState,
    ctx: Ctx,
    prNumber: number | null | undefined,
    opts: LoadAutoFixOptions = {},
  ): Promise<AutoFixRec | null> {
    const num = Number(prNumber) || 0;
    if (!num) {
      s.autofix = null;
      return null;
    }
    const scopeKey = (ctx && ctx.scopeKey) || "";
    const key = recordKey(scopeKey, num);
    let rec = records.get(key);
    let shouldWake = false;
    let dirty = false;
    if (!rec) {
      let raw: unknown = null;
      try {
        const res = await storageGet(ctx, mako, scopeKey, storageKey(num));
        if (res && res.found && res.value) raw = JSON.parse(res.value);
      } catch {
        // Storage unavailable or corrupted: start from the defaults.
      }
      // Another call may have read it while this one waited.
      rec = records.get(key);
      if (!rec) {
        rec = normalizeAutoFix(raw, num);
        shouldWake = rec.enabled;
      }
      rec.scopeKey = scopeKey;
      records.set(key, rec);
    }
    if (updateRecordMetadata(rec, s, ctx) && rec.enabled) {
      dirty = true;
    }
    // A forge that could not tell who the user is holds autofix_default off
    // for a while (viewerRetryAt), so that the panel's reloads do not read the
    // pull request again each time; once the panel read the branch's status
    // again since (its forge poll, or the user's Refresh), it looks now.
    const forgeReadSince = Number(s && s.forgeAt) > (Number(rec.viewerMissAt) || 0);
    const viewerWait = rec.viewerRetryAt > Date.now() && !forgeReadSince;
    if (opts.applyDefault && !rec.configured && !rec.enabled && !viewerWait) {
      if (!isExternalOrNonAuthorPr(s && s.forge, "", { requireViewer: false }) && await readAutoFixDefault(ctx, mako)) {
        await hydrateBackgroundRecords();
        if (!rec.configured && !rec.enabled && canEnableAnotherPr(rec)) {
          enableAutoFix(rec, { auto: true });
          // Defer persisting autofix_default (and arming background.json) until
          // evaluate() confirms authorship against a non-empty forge viewer.
        }
      }
    }
    if (dirty && !(rec.autoEnabled && !rec.authorVerified)) {
      await persist(rec, mako);
    }
    const vk = runtimeKey(ctx);
    if (!views.has(key)) views.set(key, new Map());
    views.get(key)!.set(vk, Date.now());
    s.autofix = rec;
    await syncTracking();
    if (shouldWake) wakeViews(rec);
    return rec;
  }

  // saveAutoFixState stores the panel's record after the user changed it
  // (turned it on or off, Reset, settings), syncs sibling records for the same
  // (repo root, PR), syncs the background poll schedule, and subscribes to
  // session events while some record needs them. Pending starts that Disable
  // or Reset dropped are cleaned up here, as those toggles are sync.
  async function saveAutoFixState(s: AutoFixPanelState | null | undefined, ctx: Ctx): Promise<void> {
    if (s && s.autofix) {
      const rec = s.autofix;
      updateRecordMetadata(rec, s, ctx);
      // What the user just did is the newest shared state of the pull request.
      rec.sharedAt = Date.now();
      await persist(rec, mako);
      await hydrateBackgroundRecords();
      const turnOff = !rec.enabled && rec.configured;
      for (const sib of siblingRecords(rec)) {
        const before = JSON.stringify(sib);
        if (turnOff && (sib.enabled || sib.inFlight || sib.pendingRequestId)) {
          disableAutoFix(sib);
        }
        copyShared(rec, sib);
        if (JSON.stringify(sib) !== before) {
          await persist(sib, mako);
          reloadViewsOf(recordKey(sib.scopeKey, sib.prNumber));
        }
      }
    }
    await flushStaleRequests();
    await syncTracking();
  }

  // dropPendingStart forgets the record's pending start, taking back what it
  // marked handled, and leaves its request to flushStaleRequests.
  function dropPendingStart(rec: AutoFixRec): void {
    const id = rec.pendingRequestId;
    if (!id) return;
    pendingStarts.delete(id);
    staleRequests.add(id);
    restoreUndo(rec);
    rec.pendingRequestId = "";
    rec.asked = false;
    rec.undo = null;
  }

  // flushStaleRequests deletes the autofix:req:* keys of dropped starts and
  // cancels their asks where the host can.
  async function flushStaleRequests(): Promise<void> {
    if (staleRequests.size === 0) return;
    const ids = [...staleRequests];
    staleRequests.clear();
    for (const id of ids) {
      await forgetStart(mako, id);
      await cancelStart(mako, id);
    }
  }

  async function syncSessionSubscription(): Promise<void> {
    const ids = new Set<string>();
    for (const rec of records.values()) {
      if (rec.inFlight && rec.activeSessionId) ids.add(rec.activeSessionId);
      if (rec.enabled && rec.phase === "waiting_session") {
        for (const id of rec.waitingSessionIds || []) ids.add(id);
      }
    }
    const sessions = [...ids].sort();
    const key = JSON.stringify(sessions);
    if (key === subscribedSessions) return;
    try {
      if (sessions.length) {
        await mako.events.enable("autofix-sessions", { filter: { sessions } });
      } else {
        await mako.events.disable("autofix-sessions");
      }
      subscribedSessions = key;
    } catch {
      // The next load retries. Polling also observes terminal sessions.
    }
  }

  // wakeViews has every panel showing the record load again, to read the
  // polling interval anew once Auto-fix is turned on.
  function wakeViews(rec: AutoFixRec | null | undefined): void {
    if (!rec || !mako || !mako.blocks) return;
    reloadViewsOf(recordKey(rec.scopeKey, rec.prNumber));
  }

  function hasActiveView(key: string): boolean {
    const shown = views.get(key);
    if (!shown || shown.size === 0) return false;
    const now = Date.now();
    for (const [vk, at] of shown) {
      if (now - at > VIEW_STALE_MS) {
        shown.delete(vk);
        continue;
      }
      return true;
    }
    return false;
  }

  function reloadViewsOf(key: string): void {
    const shown = views.get(key);
    if (!shown) return;
    const now = Date.now();
    for (const [vk, at] of shown) {
      if (now - at > VIEW_STALE_MS) {
        shown.delete(vk);
        continue;
      }
      mako.blocks.reload("panel", vk);
    }
  }

  function disableAutoFix(rec: AutoFixRec): void {
    dropPendingStart(rec);
    rec.enabled = false;
    rec.autoEnabled = false;
    rec.authorVerified = false;
    rec.configured = true;
    rec.inFlight = false;
    rec.sawBusy = false;
    rec.pendingRequestId = "";
    rec.asked = false;
    rec.undo = null;
    rec.hold = false;
    rec.forgeErrors = 0;
    rec.dispatchErrors = 0;
    rec.viewerMisses = 0;
    rec.viewerRetryAt = 0;
    rec.viewerMissAt = 0;
    rec.notRepoStrikes = 0;
    rec.nextCheckAt = 0;
    setPhase(rec, "off");
  }

  // resetAutoFix starts the attempts again, as the strip's Reset does: the
  // user asks for the next fix now, past the cooldown too. A pending start is
  // dropped (its request cleaned up by saveAutoFixState); a fix an agent
  // session still works on stays tracked, so that Reset does not send the same
  // fix to a second agent while the first one runs: evaluateAutoFix lets it go
  // once that session is idle or gone.
  function resetAutoFix(rec: AutoFixRec): void {
    dropPendingStart(rec);
    const tracking = Boolean(rec.inFlight && rec.activeSessionId);
    rec.attempts = 0;
    rec.lastHandledCiKey = "";
    rec.lastCheckAt = 0;
    rec.forgeErrors = 0;
    rec.dispatchErrors = 0;
    rec.viewerMisses = 0;
    rec.viewerRetryAt = 0;
    rec.viewerMissAt = 0;
    rec.notRepoStrikes = 0;
    rec.nextCheckAt = 0;
    if (!tracking) {
      rec.lastDispatchAt = 0;
      rec.inFlight = false;
      rec.sawBusy = false;
    }
    clearHold(rec);
    setPhase(rec, !rec.enabled ? "off" : (tracking ? "fixing" : "watching"));
  }

  function closeRecord(rec: AutoFixRec, state: string | null | undefined): void {
    disableAutoFix(rec);
    setPhase(rec, "closed");
    rec.lastSummary = String(state || "").toUpperCase() === "MERGED" ? "PR merged" : "PR closed";
    appendEvent(rec, { kind: "closed", summary: rec.lastSummary, ok: true });
  }

  // evaluateAutoFix looks at the pull request of the panel's branch (or of a
  // background-watched record) and sends a fix when a check failed or a review
  // comment came since the last one. manual (Fix now) sends what fails and every
  // open comment now, past the attempt limits, the cooldown, and a busy session;
  // fresh reads the pull request again now.
  async function evaluateAutoFix(s: AutoFixPanelState, ctx: Ctx, opts: EvaluateOptions = {}): Promise<EvaluateResult> {
    const manual = Boolean(opts.manual);
    const fresh = Boolean(opts.fresh);
    const background = Boolean(opts.background);
    const pollMs = Math.max(0, Number(opts.pollMs) || 0);
    const f = s && s.forge;
    if (!f || !f.hasPr || !f.prNumber) return { dispatched: false, reason: "no_pr" };
    if (!autoFixAvailable(ctx)) return { dispatched: false, reason: "remote" };
    // f.prNumber is set, so a record is always loaded.
    const rec = opts.record || (await loadAutoFixState(s, ctx, f.prNumber))!;
    if (!isPrOpen(f.prState)) {
      if (rec.enabled || rec.inFlight) {
        closeRecord(rec, f.prState);
        if (background) recordBackgroundOutcome(rec, Date.now(), "pr_closed", rec.lastSummary);
        await persist(rec, mako);
        await syncTracking();
      }
      return { dispatched: false, reason: "pr_closed" };
    }
    if (!manual && !rec.enabled) return { dispatched: false, reason: "disabled" };
    const key = recordKey(rec.scopeKey, rec.prNumber);
    const root: string = (s.status && s.status.root) || (ctx && ctx.folder) || rec.root || rec.folder || "";
    const rKey = repoPrKey(root, rec.prNumber);
    if (evaluating.has(key) || (rKey && evaluating.has(rKey))) return { dispatched: false, reason: "busy" };
    evaluating.add(key);
    if (rKey) evaluating.add(rKey);
    const before = JSON.stringify(rec);
    try {
      const res = await evaluate(rec, s, ctx, { manual, fresh, background, pollMs });
      if (background && res && res.reason !== "throttled" && res.reason !== "busy") {
        recordBackgroundOutcome(
          rec,
          Date.now(),
          res.dispatched ? "dispatched" : (res.reason || "checked"),
          res.summary || res.error || (res.reason === "backoff" ? rec.lastBgSummary : ""),
        );
        if (res.dispatched) {
          const msg = res.summary
            ? `PR #${rec.prNumber}: ${res.summary}`
            : `Auto-fix started for PR #${rec.prNumber}.`;
          try {
            await mako.window.toast({ message: msg });
          } catch {
            // Best-effort notice for background dispatch.
          }
        }
      }
      return res;
    } finally {
      try {
        const shouldPersist = rec.configured || rec.inFlight || (rec.enabled && !(rec.autoEnabled && !rec.authorVerified));
        if (JSON.stringify(rec) !== before && shouldPersist) {
          rec.sharedAt = Date.now();
          await persist(rec, mako);
          await propagateToSiblings(rec);
        }
        await flushStaleRequests();
        await syncTracking();
      } finally {
        evaluating.delete(key);
        if (rKey) evaluating.delete(rKey);
      }
    }
  }

  // evaluateOtherPRs looks at the branch's pull requests other than the one
  // the panel acts on, each through its own Auto-fix record, as
  // evaluateAutoFix looks at that one: those on are fixed, and closed once
  // merged or closed. The one the forge picked for the branch is turned on by
  // autofix_default as when the panel shows it. The panel's own record stays
  // the one it shows.
  async function evaluateOtherPRs(s: AutoFixPanelState, ctx: Ctx, opts: EvaluateOtherOptions = {}): Promise<void> {
    const f = s && s.forge;
    const prs = f && Array.isArray(f.prs) ? f.prs : [];
    if (!f || prs.length < 2 || !autoFixAvailable(ctx)) return;
    for (const pr of prs) {
      if (!pr || !pr.number || pr.number === f.prNumber) continue;
      const other: AutoFixPanelState = {
        status: s.status,
        forge: {
          ...f,
          hasPr: true,
          prNumber: pr.number,
          prTitle: pr.title,
          prState: pr.state,
          prChecks: pr.checks,
          prAuthor: pr.author || "",
          prFork: Boolean(pr.fork),
          prAssociation: pr.association || "",
        },
        autofix: null,
      };
      const rec = await loadAutoFixState(other, ctx, pr.number, {
        applyDefault: isPrOpen(pr.state) && pr.number === f.primaryNumber,
      });
      if (rec && (rec.enabled || rec.inFlight)) {
        await evaluateAutoFix(other, ctx, { manual: false, fresh: Boolean(opts.fresh) });
      }
    }
  }

  function siblingRecords(rec: AutoFixRec): AutoFixRec[] {
    const rk = repoPrKey(rec && rec.root, rec && rec.prNumber);
    if (!rk) return [];
    const out: AutoFixRec[] = [];
    for (const other of records.values()) {
      if (other !== rec && repoPrKey(other.root, other.prNumber) === rk) {
        out.push(other);
      }
    }
    return out;
  }

  // syncFromSiblings pulls the shared state, and in-flight state, from any
  // other loaded record targeting the same canonical repository root and PR
  // (for example, when both the repository root and a subdirectory are open):
  // the newest (sharedAt) wins. Records of older versions, with no sharedAt,
  // merge their handled keys.
  function syncFromSiblings(rec: AutoFixRec): void {
    const sibs = siblingRecords(rec);
    let newest: AutoFixRec | null = null;
    for (const sib of sibs) {
      if ((Number(sib.sharedAt) || 0) > (Number((newest || rec).sharedAt) || 0)) newest = sib;
    }
    if (newest) copyShared(newest, rec);
    for (const sib of sibs) {
      if (!newest && !sib.sharedAt && !rec.sharedAt) {
        if (sib.lastHandledCiKey && !rec.lastHandledCiKey) {
          rec.lastHandledCiKey = sib.lastHandledCiKey;
        } else if (sib.lastHandledCiKey && sib.lastDispatchAt > rec.lastDispatchAt) {
          rec.lastHandledCiKey = sib.lastHandledCiKey;
        }
        if (Array.isArray(sib.handledCommentKeys) && sib.handledCommentKeys.length > 0) {
          const merged = new Set(rec.handledCommentKeys || []);
          for (const k of sib.handledCommentKeys) merged.add(k);
          rec.handledCommentKeys = [...merged].slice(-MAX_HANDLED_COMMENTS);
        }
        rec.attempts = Math.max(rec.attempts || 0, sib.attempts || 0);
        rec.autoRuns = Math.max(rec.autoRuns || 0, sib.autoRuns || 0);
      }
      if ((sib.inFlight || sib.pendingRequestId) && !rec.inFlight && !rec.pendingRequestId) {
        rec.inFlight = sib.inFlight;
        rec.sawBusy = sib.sawBusy;
        rec.activeSessionId = sib.activeSessionId;
        rec.activeSessionName = sib.activeSessionName;
        rec.pendingRequestId = sib.pendingRequestId;
        rec.asked = sib.asked;
        if (!newest) rec.lastDispatchAt = Math.max(rec.lastDispatchAt || 0, sib.lastDispatchAt || 0);
      }
    }
  }

  // propagateToSiblings pushes what an evaluation changed to the sibling
  // records. It never turns a sibling off: Fix now on a panel where Auto-fix
  // is off must not turn off the Auto-fix another panel turned on (the user's
  // own Off goes through saveAutoFixState). A closed pull request closes all.
  async function propagateToSiblings(rec: AutoFixRec): Promise<void> {
    for (const sib of siblingRecords(rec)) {
      const before = JSON.stringify(sib);
      copyShared(rec, sib);
      sib.inFlight = rec.inFlight;
      sib.sawBusy = rec.sawBusy;
      sib.activeSessionId = rec.activeSessionId;
      sib.activeSessionName = rec.activeSessionName;
      sib.pendingRequestId = rec.pendingRequestId;
      sib.asked = rec.asked;
      sib.lastCheckAt = Math.max(sib.lastCheckAt || 0, rec.lastCheckAt || 0);
      if (rec.phase === "closed") {
        if (sib.phase !== "closed") closeRecord(sib, rec.lastSummary === "PR merged" ? "MERGED" : "CLOSED");
      } else if (sib.enabled && rec.phase !== "off") {
        sib.phase = rec.phase;
        sib.lastError = rec.lastError;
      } else if (sib.enabled) {
        setPhase(sib, sib.inFlight ? (sib.pendingRequestId ? (sib.asked ? "asking" : "starting") : "fixing") : idlePhase(sib, null));
      }
      if (JSON.stringify(sib) !== before) {
        await persist(sib, mako);
        reloadViewsOf(recordKey(sib.scopeKey, sib.prNumber));
      }
    }
  }

  async function evaluate(rec: AutoFixRec, s: AutoFixPanelState, ctx: Ctx, opts: EvaluateOptions = {}): Promise<EvaluateResult> {
    const manual = Boolean(opts.manual);
    const fresh = Boolean(opts.fresh);
    const background = Boolean(opts.background);
    const pollMs = Math.max(0, Number(opts.pollMs) || 0);
    const detailPollMs = pollMs > 0 ? Math.max(0, Math.floor(pollMs * 0.75)) : DETAIL_POLL_MS;
    const backoffBaseMs = pollMs > 0 ? Math.max(pollMs * 2, 100) : FORGE_BACKOFF_BASE_MS;
    // evaluateAutoFix calls this only for a branch with a pull request.
    const f = s.forge as ForgeBranchState;
    const now = Date.now();
    const folder: string = (ctx && ctx.folder) || (s.status && s.status.root) || rec.folder || rec.root || "";
    const root: string = (s.status && s.status.root) || rec.root || folder;
    rec.folder = normalizePath(folder);
    rec.root = normalizePath(root);
    if (!rec.node && autoFixAvailable(ctx)) rec.node = (ctx && ctx.node) || "local";
    if (!background && s.status && s.status.branch) {
      rec.localBranch = s.status.branch;
      rec.branch = s.status.branch;
    }
    if (ctx && ctx.projectId) rec.projectId = ctx.projectId;
    syncFromSiblings(rec);

    if (rec.pendingRequestId) {
      if (now - rec.lastDispatchAt < (rec.asked ? ASK_TIMEOUT_MS : START_TIMEOUT_MS)
          && await jobStatus(mako, rec.pendingRequestId) !== "not-found") {
        setPhase(rec, rec.asked ? "asking" : "starting");
        return { dispatched: false, reason: "starting" };
      }
      pendingStarts.delete(rec.pendingRequestId);
      await forgetStart(mako, rec.pendingRequestId);
      rollback(rec, "The Auto-fix agent did not start.");
    }
    if (rec.inFlight) {
      const activeSessions = await listLocalSessions(mako);
      const active = activeSessions.find((x) => x && x.id === rec.activeSessionId);
      const busy = sessionBusy(active);
      if (busy) rec.sawBusy = true;
      const unread = sessionAlive(active) && !rec.sawBusy && now - rec.lastDispatchAt < PICKUP_GRACE_MS;
      if (busy || unread) {
        setPhase(rec, "fixing");
        if (!manual) return { dispatched: false, reason: "in_flight" };
      } else {
        rec.inFlight = false;
        rec.sawBusy = false;
        rec.lastCheckAt = 0;
      }
    }
    if (rec.hold && !manual) return { dispatched: false, reason: "held" };

    if (!manual && !fresh && rec.nextCheckAt > now) {
      return { dispatched: false, reason: "backoff" };
    }

    // The pull request's checks and comments are read every detailPollMs, and
    // at once when the branch's CI status changes or the panel was refreshed.
    const hint = background
      ? rec.lastHint
      : `${f.runHead || ""}|${f.runsState || ""}|${f.prChecks || ""}`;
    const due = manual || fresh || rec.baselinePending || !rec.lastCheckAt
      || now - rec.lastCheckAt >= detailPollMs || hint !== rec.lastHint;
    if (!due) {
      if (!rec.inFlight && (rec.phase === "fixing" || rec.phase === "starting")) setPhase(rec, idlePhase(rec, null));
      return { dispatched: false, reason: "throttled" };
    }
    let detail: ForgeServicePullRequestDetailResponse | undefined;
    try {
      detail = await mako.forge.pullRequestDetail({ target: { scope: rec.scopeKey }, number: f.prNumber });
    } catch (err) {
      const msg = errMsg(err);
      rec.lastCheckAt = now;
      rec.forgeErrors = (rec.forgeErrors || 0) + 1;
      const failure = err instanceof mako.Error ? err : undefined;
      const backoff = forgeBackoffMs(rec.forgeErrors, backoffBaseMs, failure?.code === "rate-limited");
      rec.nextCheckAt = now + Math.max(backoff, failure?.retryAfterMs || 0);
      if (manual) {
        setPhase(rec, "error");
        rec.lastError = msg;
        appendEvent(rec, { kind: "error", summary: rec.lastError, ok: false });
        return { dispatched: false, reason: "detail_error", error: rec.lastError };
      }
      return { dispatched: false, reason: "detail_error", error: msg };
    }
    rec.lastCheckAt = now;
    rec.forgeErrors = 0;
    rec.nextCheckAt = 0;
    if (!background) rec.lastHint = hint;

    const detailState = String((detail && detail.state) || f.prState || "").toUpperCase();
    if (!isPrOpen(detailState)) {
      closeRecord(rec, detailState);
      return { dispatched: false, reason: "pr_closed", summary: rec.lastSummary };
    }

    const forge = String((detail && detail.forge) || f.forge || rec.forge || "").toLowerCase();
    if (forge) rec.forge = forge;
    if (detail) {
      if (detail.title) rec.prTitle = detail.title;
      if (detail.author) rec.prAuthor = String(detail.author);
      if (detail.fork) rec.prFork = true;
      if (detail.association) rec.prAssociation = String(detail.association);
    }
    if (detail && detail.head) rec.prHead = detail.head;
    const localBranch = expectedLocalBranch(rec);
    if (background && localBranch && s.status && s.status.branch && localBranch !== s.status.branch) {
      return {
        dispatched: false,
        reason: "wrong_branch",
        summary: `checked out ${s.status.branch} (expected ${localBranch})`,
      };
    }
    const prInfo = {
      author: (detail && detail.author) || f.prAuthor || rec.prAuthor || "",
      fork: Boolean((detail && detail.fork) || f.prFork || rec.prFork),
      association: (detail && detail.association) || f.prAssociation || rec.prAssociation || "",
    };
    const viewer = String((detail && detail.viewer) || "").trim();
    const confirmedExternal = isExternalOrNonAuthorPr(prInfo, viewer, { requireViewer: false });
    const externalOrNonAuthor = isExternalOrNonAuthorPr(prInfo, viewer);
    if (viewer) {
      rec.viewerMisses = 0;
      rec.viewerRetryAt = 0;
      rec.viewerMissAt = 0;
    }
    // viewerBackoff is how long to wait after a read that could not tell who
    // the user is, before reading the pull request again.
    const viewerBackoff = () => {
      rec.viewerMisses = (Number(rec.viewerMisses) || 0) + 1;
      return forgeBackoffMs(rec.viewerMisses, backoffBaseMs);
    };
    if (!manual && externalOrNonAuthor) {
      if (rec.autoEnabled) {
        if (confirmedExternal) {
          disableAutoFix(rec);
          rec.lastSummary = "Skipped external or non-author PR";
          appendEvent(rec, { kind: "skipped", summary: rec.lastSummary, ok: true });
          return { dispatched: false, reason: "external_pr", summary: rec.lastSummary };
        }
        if (rec.authorVerified) {
          // Authorship was confirmed before: an unknown viewer now is the
          // forge's hiccup, not a reason to start over. Nothing the user or
          // Auto-fix decided (on, attempts, runs, hold, handled comments) is
          // taken back; the pull request is read again after a backoff.
          rec.nextCheckAt = now + viewerBackoff();
          return { dispatched: false, reason: "viewer_unknown", summary: "forge viewer unknown" };
        }
        // Transient unknown viewer (without confirmed fork or untrusted
        // association): leave dispatch and background.json unarmed without
        // marking configured = true so autofix_default can re-arm once identity
        // recovers, after viewerRetryAt, so that reloads do not read the pull
        // request each time meanwhile.
        rec.enabled = false;
        rec.autoEnabled = false;
        rec.authorVerified = false;
        rec.configured = false;
        rec.lastCheckAt = 0;
        rec.viewerRetryAt = now + viewerBackoff();
        rec.viewerMissAt = Date.now();
        setPhase(rec, "off");
        return { dispatched: false, reason: "viewer_unknown", summary: "forge viewer unknown" };
      }
      if (background) {
        // Unattended runs need the user's own pull request: one the forge
        // could not tell about is read again after a backoff.
        if (!viewer && !confirmedExternal) rec.nextCheckAt = now + viewerBackoff();
        return { dispatched: false, reason: "external_pr", summary: "external or non-author PR" };
      }
    } else if (!externalOrNonAuthor && rec.autoEnabled && !rec.authorVerified) {
      rec.authorVerified = true;
      rec.configured = true;
      wakeViews(rec);
    }
    const headOid = (detail && detail.headOid) || f.runHead || "";
    rec.lastHeadOid = headOid;
    // Automatic fixes stop after MAX_AUTO_RUNS until the user acts.
    const runsCapped = !manual && rec.autoRuns >= MAX_AUTO_RUNS;

    // CI: only the head commit's checks count, once they all finished.
    const checks = detail && Array.isArray(detail.checkItems) ? detail.checkItems : [];
    const failedChecks = findFailedChecks(checks);
    const pendingCi = hasPendingChecks(checks);
    if (checks.length > 0 && !pendingCi && failedChecks.length === 0) {
      rec.attempts = 0;
    }
    const ciKey = failedChecks.length > 0 ? computeCiKey(headOid, failedChecks) : "";
    const capped = rec.attempts >= rec.maxAttempts;
    const wantCi = rec.fixCi && failedChecks.length > 0 && !runsCapped
      && (manual || (!pendingCi && ciKey !== rec.lastHandledCiKey && !capped));

    // Reviews: new comments of trusted authors only, unless Fix now asks for
    // every open one.
    const trust = { viewer: (detail && detail.viewer) || "", anyAuthor: rec.anyAuthor, ownComments: rec.ownComments };
    const { all, unhandled } = findActionableComments(detail && detail.comments, rec.handledCommentKeys, trust);
    if (rec.baselinePending) {
      rec.handledCommentKeys = mergeKeys(rec.handledCommentKeys, all);
      rec.baselinePending = false;
    }
    const newComments = unhandled.filter((c) => !rec.handledCommentKeys.includes(c._fp));
    let targetComments: ActionableComment[] = [];
    if (rec.fixReviews && !runsCapped) {
      targetComments = (manual ? all : newComments).slice(-MAX_PROMPT_COMMENTS);
    }
    const wantReviews = targetComments.length > 0;

    if (!wantCi && !wantReviews) {
      rec.dispatchErrors = 0;
      setPhase(rec, idlePhase(rec, { pendingCi, failed: failedChecks.length > 0 && ciKey !== rec.lastHandledCiKey }));
      return { dispatched: false, reason: pendingCi ? "ci_pending" : (runsCapped ? "paused" : "nothing_to_fix") };
    }
    if (!manual && rec.lastDispatchAt && now - rec.lastDispatchAt < cooldownMs(rec, wantCi)) {
      return { dispatched: false, reason: "cooldown" };
    }

    const sessions = await listLocalSessions(mako);
    const pick = selectTargetSession(sessions, folder, root, ctx ? ctx.sessionId : "", rec.activeSessionId, manual, {
      allowYolo: Boolean(rec.allowYolo),
      branch: (s.status && s.status.branch) || expectedLocalBranch(rec),
    });
    if (!pick.session && pick.busy) {
      rec.waitingSessionIds = pick.waitingSessionIds;
      setPhase(rec, "waiting_session");
      return { dispatched: false, reason: "session_busy" };
    }
    if (!pick.session && !pick.busy && pick.skippedYolo && background && !manual) {
      return { dispatched: false, reason: "yolo_skipped", summary: "skipped YOLO session" };
    }

    // Logs of the branch's latest run, when that run is of the head commit:
    // the panel's branch status is read again when it is of an older one.
    let failedLogs: ForgeServiceFailedLogsResponse | null = null;
    let run = { id: f.runId || rec.runId, head: f.runHead || rec.runHead || "" };
    const remoteHead = (detail && detail.head) || rec.prHead || "";
    if (wantCi && !sameCommit(run.head, headOid) && remoteHead) {
      try {
        const bs = await mako.forge.branchStatus({ target: { scope: rec.scopeKey }, branch: remoteHead });
        run = { id: bs.runId || "", head: (bs && bs.runHead) || "" };
        if (run.id) {
          rec.runId = run.id;
          rec.runHead = run.head;
        }
      } catch {
        // Keep the panel's status; the head check below still holds.
      }
    }
    const runOfHead = Boolean(run.id) && (!run.head || sameCommit(run.head, headOid));
    if (wantCi && runOfHead) {
      try {
        failedLogs = await mako.forge.failedLogs({ target: { scope: rec.scopeKey }, runId: run.id, maxLines: 200 });
      } catch {
        // The prompt tells the agent how to read them itself.
      }
    }

    const prompt = buildAutoFixPrompt({
      forge,
      prNumber: f.prNumber,
      prTitle: (detail && detail.title) || f.prTitle || "",
      prUrl: (detail && detail.url) || "",
      branch: (detail && detail.head) || (s.status && s.status.branch) || "",
      base: (detail && detail.base) || "",
      headOid,
      runId: runOfHead ? run.id : "",
      failedChecks: wantCi ? failedChecks : [],
      failedLogs: wantCi ? failedLogs : null,
      newComments: wantReviews ? targetComments : [],
      instructions: rec.instructions,
      replyOnGitHub: rec.replyOnGitHub,
      manual,
    });

    const trigger = wantCi && wantReviews ? "ci+reviews" : (wantCi ? "ci" : "reviews");
    // A check with no name leaves its summary empty, as it always did.
    const summaryParts: (string | undefined)[] = [];
    if (wantCi) {
      const first = failedChecks[0];
      const name = first.workflow ? `${first.workflow} / ${first.name}` : first.name;
      summaryParts.push(failedChecks.length > 1 ? `${name} +${failedChecks.length - 1}` : name);
    }
    if (wantReviews) {
      summaryParts.push(targetComments.length === 1 ? "1 review comment" : `${targetComments.length} review comments`);
    }
    const summary = summaryParts.join(", ");

    const undo = snapshot(rec);
    const markSent = () => {
      if (wantCi) {
        rec.lastHandledCiKey = ciKey;
        rec.attempts = manual ? 1 : rec.attempts + 1;
      }
      if (wantReviews) rec.handledCommentKeys = mergeKeys(rec.handledCommentKeys, targetComments);
      if (manual) clearHold(rec);
      else rec.autoRuns += 1;
      rec.lastTrigger = trigger;
      rec.lastDispatchAt = Date.now();
      dispatchSeq.set(recordKey(rec.scopeKey, rec.prNumber), ++sessionEventSeq);
      rec.lastSummary = summary;
      rec.lastError = "";
      rec.inFlight = true;
      rec.sawBusy = false;
      rec.dispatchErrors = 0;
      rec.nextCheckAt = 0;
    };

    const wantLocalBranch = (s.status && s.status.branch) || expectedLocalBranch(rec);
    if (background && !manual) {
      const live = await checkLiveBackgroundBranch(rec, mako, wantLocalBranch);
      if (!live.ok) {
        if (live.reason === "not_repo") {
          rec.notRepoStrikes = (Number(rec.notRepoStrikes) || 0) + 1;
          if (rec.notRepoStrikes >= 2) {
            disableAutoFix(rec);
            backgroundIndex.delete(recordKey(rec.scopeKey, rec.prNumber));
          }
          return {
            dispatched: false,
            reason: "not_repo",
            summary: live.summary,
            error: live.error,
          };
        }
        if (live.reason === "git_error" && (live.code === "not-found" || live.code === "permission-denied")) {
          disableAutoFix(rec);
          backgroundIndex.delete(recordKey(rec.scopeKey, rec.prNumber));
          return {
            dispatched: false,
            reason: "repo_unavailable",
            summary: live.summary,
            error: live.error,
          };
        }
        return { dispatched: false, reason: live.reason, summary: live.summary, error: live.error };
      }
    }

    // A session that does not say its branch is sent to only once the
    // folder's checkout is seen on the branch expected: the background checked
    // it above; a panel's load or Fix now checks it here.
    if (pick.session && wantLocalBranch && !pick.session.branch && (!background || manual)) {
      const live = await checkLiveBackgroundBranch(rec, mako, wantLocalBranch);
      if (!live.ok) {
        return { dispatched: false, reason: live.reason, summary: live.summary, error: live.error };
      }
    }

    if (pick.session) {
      try {
        await mako.messages.sendMessage({
          sessionId: pick.session.id,
          text: prompt,
          noYolo: !rec.allowYolo,
          allowYolo: Boolean(rec.allowYolo),
        });
        markSent();
        rec.pendingRequestId = "";
        rec.asked = false;
        rec.undo = undo;
        rec.activeSessionId = pick.session.id;
        rec.activeSessionName = pick.session.name || pick.session.agent || pick.session.id;
        setPhase(rec, "fixing");
        appendEvent(rec, { kind: trigger, summary, sessionId: rec.activeSessionId, sessionName: rec.activeSessionName });
        return { dispatched: true, mode: "session", sessionId: pick.session.id, summary };
      } catch (err) {
        if (!(err instanceof mako.Error && err.code === "not-found")) {
          return dispatchFailed(rec, "send_failed", err, mako, backoffBaseMs);
        }
        // That session is gone or takes no messages: start an agent instead.
      }
    }

    const chosen = selectFallbackAgent(await listAvailableAgents(mako), rec.preferredAgent);
    if (!chosen) {
      return dispatchFailed(rec, "no_agent", "No agent on this node can run Auto-fix.", mako, backoffBaseMs);
    }
    try {
      const res = await mako.messages.startAgent({
        agent: chosen.agent,
        profile: chosen.profile || "",
        project: (ctx && ctx.projectId) || "",
        root: folder || root,
        prompt,
        name: `Auto-fix PR #${f.prNumber}`,
        noYolo: !rec.allowYolo,
        expectedBranch: wantLocalBranch,
      });
      if (!res.jobId) throw new Error("Missing Auto-fix job ID");
      markSent();
      const label = chosen.label || (chosen.profile ? `${chosen.agent} ${chosen.profile}` : chosen.agent);
      rec.pendingRequestId = res.jobId;
      rec.asked = true;
      rec.undo = rec.pendingRequestId ? undo : null;
      rec.activeSessionId = "";
      rec.activeSessionName = label;
      setPhase(rec, "asking");
      pendingStarts.set(rec.pendingRequestId, recordKey(rec.scopeKey, rec.prNumber));
      await rememberStart(mako, rec);
      appendEvent(rec, { kind: trigger, summary: `${summary} (${label})`, sessionName: label });
      return { dispatched: true, mode: "start", requestId: rec.pendingRequestId, asked: rec.asked, summary };
    } catch (err) {
      rec.inFlight = false;
      rec.pendingRequestId = "";
      rec.asked = false;
      return dispatchFailed(rec, "start_failed", err, mako, backoffBaseMs);
    }
  }

  async function evaluateRecordInBackground(rec: AutoFixRec, opts: { fresh?: boolean; pollMs?: number } = {}): Promise<EvaluateResult> {
    if (!isBackgroundReady(rec)) return { dispatched: false, reason: "not_ready" };
    const now = Date.now();
    const live = await checkLiveBackgroundBranch(rec, mako, expectedLocalBranch(rec));
    if (!live.ok) {
      if (live.reason === "not_repo") {
        rec.notRepoStrikes = (Number(rec.notRepoStrikes) || 0) + 1;
        if (rec.notRepoStrikes >= 2) {
          disableAutoFix(rec);
          backgroundIndex.delete(recordKey(rec.scopeKey, rec.prNumber));
        }
        recordBackgroundOutcome(rec, now, "not_repo", live.summary || "not a git repository");
        await persist(rec, mako);
        return { dispatched: false, reason: "not_repo", summary: live.summary };
      }
      if (live.reason === "git_error" && (live.code === "not-found" || live.code === "permission-denied")) {
        disableAutoFix(rec);
        backgroundIndex.delete(recordKey(rec.scopeKey, rec.prNumber));
        recordBackgroundOutcome(rec, now, "repo_unavailable", live.error);
        await persist(rec, mako);
        return { dispatched: false, reason: "repo_unavailable", error: live.error };
      }
      recordBackgroundOutcome(rec, now, live.reason, live.summary || live.error || "");
      await persist(rec, mako);
      return { dispatched: false, reason: live.reason, summary: live.summary, error: live.error };
    }
    const { bgState, bgCtx } = buildBackgroundEvalArgs(rec, live.status);
    return evaluateAutoFix(bgState, bgCtx, {
      manual: false,
      fresh: Boolean(opts.fresh),
      background: true,
      pollMs: Number(opts.pollMs) || 0,
      record: rec,
    });
  }

  async function loadBgCursor(): Promise<void> {
    if (bgCursorLoaded) return;
    bgCursorLoaded = true;
    if (!mako || !mako.storage || typeof mako.storage.getItem !== "function") return;
    try {
      const res = await mako.storage.getItem({ scope: "", key: BG_CURSOR_KEY });
      if (res && res.found && res.value) bgCursorKey = String(res.value);
    } catch {
      // Ignore unreadable cursor.
    }
  }

  async function saveBgCursor(nextKey: string): Promise<void> {
    if (nextKey === bgCursorKey) return;
    bgCursorKey = nextKey;
    if (!mako || !mako.storage) return;
    try {
      if (!nextKey && typeof mako.storage.deleteItem === "function") {
        await mako.storage.deleteItem({ scope: "", key: BG_CURSOR_KEY });
      } else if (nextKey && typeof mako.storage.setItem === "function") {
        await mako.storage.setItem({ scope: "", key: BG_CURSOR_KEY, value: nextKey });
      }
    } catch {
      // Best-effort cursor persistence.
    }
  }

  // runBackgroundTick runs in the daemon on a schedule even with no Git panel
  // open, calling evaluateRecordInBackground across a wall-budgeted round-robin
  // slice of enabled, unwatched pull request records.
  async function runBackgroundTick(ev: Partial<TickEvent> | null = {}): Promise<void> {
    if (!mako) return;
    await hydrateBackgroundRecords();
    await loadBgCursor();
    const pollMs = Math.max(0, Number(ev && ev.intervalMs) || 0);
    const maxPerTick = Math.max(1, Number(ev && ev.maxPerTick) || 3);
    const budgetMs = Math.max(0, Number(ev && ev.budgetMs) || 12_000);
    const watchedScopes = new Set<string>(ev && Array.isArray(ev.watchedScopes) ? ev.watchedScopes.map(String) : []);
    const watchedRepoPrs = new Set<string>();
    for (const rec of records.values()) {
      if (rec && rec.scopeKey && watchedScopes.has(rec.scopeKey)) {
        const rk = repoPrKey(rec.root, rec.prNumber);
        if (rk) watchedRepoPrs.add(rk);
      }
    }
    const seenRepos = new Set<string>();
    const targets: { rec: AutoFixRec; key: string }[] = [];
    for (const rec of records.values()) {
      if (!isBackgroundReady(rec)) continue;
      const rk = repoPrKey(rec.root, rec.prNumber);
      if (watchedScopes.has(rec.scopeKey) || (rk && watchedRepoPrs.has(rk))) continue;
      if (rk) {
        if (seenRepos.has(rk)) continue;
        seenRepos.add(rk);
      }
      targets.push({ rec, key: rk || recordKey(rec.scopeKey, rec.prNumber) });
    }
    targets.sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
    if (targets.length > 0) {
      let startIdx = 0;
      if (bgCursorKey) {
        const nextIdx = targets.findIndex((t) => t.key > bgCursorKey);
        startIdx = nextIdx >= 0 ? nextIdx : 0;
      }
      const tickStart = Date.now();
      const limit = Math.min(targets.length, maxPerTick);
      let lastEvaluatedKey = bgCursorKey;
      for (let i = 0; i < limit; i++) {
        if (i > 0 && budgetMs > 0 && Date.now() - tickStart >= budgetMs) break;
        const item = targets[(startIdx + i) % targets.length];
        await evaluateRecordInBackground(item.rec, { pollMs });
        lastEvaluatedKey = item.key;
      }
      await saveBgCursor(lastEvaluatedKey);
    }
    await flushStaleRequests();
    await syncTracking();
  }

  // recordOfRequest is the record whose start reqId is: in memory, or read
  // from storage when the runtime slept since the start.
  async function recordOfRequest(reqId: string, terminal = true): Promise<{ key: string; rec: AutoFixRec } | null> {
    if (!reqId) return null;
    let key = pendingStarts.get(reqId) || "";
    if (terminal) pendingStarts.delete(reqId);
    if (!records.has(key)) {
      key = "";
      for (const [k, r] of records) {
        if (r.pendingRequestId === reqId) key = k;
      }
    }
    if (!key && mako.storage) {
      try {
        const res = await mako.storage.getItem({ scope: "", key: REQUEST_PREFIX + reqId });
        const ref: { scopeKey?: unknown; prNumber?: unknown } | null =
          res && res.found && res.value ? JSON.parse(res.value) : null;
        if (ref && Number(ref.prNumber) > 0) {
          const scopeKey = String(ref.scopeKey || "");
          const prNumber = Number(ref.prNumber);
          const rk = recordKey(scopeKey, prNumber);
          if (!records.has(rk)) {
            const got = await mako.storage.getItem({ scope: scopeKey, key: storageKey(prNumber) });
            const rec = normalizeAutoFix(got && got.found && got.value ? JSON.parse(got.value) : null, prNumber);
            rec.scopeKey = scopeKey;
            records.set(rk, rec);
          }
          if (records.get(rk)!.pendingRequestId === reqId) key = rk;
        }
      } catch {
        // No record to tell.
      }
    }
    if (terminal) await forgetStart(mako, reqId);
    const rec = key ? records.get(key) : null;
    if (!rec || rec.pendingRequestId !== reqId) return null;
    return { key, rec };
  }

  async function handleStartJob(job: Job): Promise<void> {
    if (job.status === "failed") return handleAgentRefused(job);
    const found = await recordOfRequest(job.jobId || "", job.status === "completed");
    if (!found) return;
    const { key, rec } = found;
    if (job.status === "running") {
      rec.asked = false;
      setPhase(rec, "starting");
      await persist(rec, mako);
      reloadViewsOf(key);
      return;
    }
    if (job.result?.kind !== "agent-start") return;
    const sessionId = job.result.value.sessionId || "";
    rec.pendingRequestId = "";
    rec.asked = false;
    rec.hold = false;
    rec.activeSessionId = sessionId;
    rec.inFlight = Boolean(sessionId);
    rec.sawBusy = false;
    setPhase(rec, rec.inFlight ? "fixing" : idlePhase(rec, null));
    const last = rec.events && rec.events[rec.events.length - 1];
    if (last && !last.sessionId && sessionId) {
      last.sessionId = sessionId;
      last.sessionName = rec.activeSessionName;
    }
    rec.sharedAt = Date.now();
    await persist(rec, mako);
    await hydrateBackgroundRecords();
    for (const sib of siblingRecords(rec)) {
      copyShared(rec, sib);
      sib.pendingRequestId = "";
      sib.asked = false;
      sib.undo = null;
      sib.hold = false;
      sib.activeSessionId = rec.activeSessionId;
      sib.activeSessionName = rec.activeSessionName;
      sib.inFlight = rec.inFlight;
      sib.sawBusy = false;
      if (sib.enabled) setPhase(sib, rec.inFlight ? "fixing" : idlePhase(sib, null));
      await persist(sib, mako);
      reloadViewsOf(recordKey(sib.scopeKey, sib.prNumber));
    }
    await syncTracking();
    reloadViewsOf(key);
  }

  // handleAgentRefused takes back what the start marked handled: the failure
  // and the comments it carried are still to fix once the user acts.
  async function handleAgentRefused(job: Job): Promise<void> {
    const found = await recordOfRequest(job.jobId || "");
    if (!found) return;
    const { key, rec } = found;
    const why = job.error?.message || "The Auto-fix agent did not start.";
    rollback(rec, why);
    rec.sharedAt = Date.now();
    await persist(rec, mako);
    await hydrateBackgroundRecords();
    for (const sib of siblingRecords(rec)) {
      // Exactly what the rollback restored, not a union with what the
      // refused start had marked handled.
      copyShared(rec, sib);
      sib.pendingRequestId = "";
      sib.asked = false;
      sib.undo = null;
      sib.inFlight = false;
      sib.sawBusy = false;
      sib.hold = true;
      setPhase(sib, "error");
      sib.lastError = why;
      await persist(sib, mako);
      reloadViewsOf(recordKey(sib.scopeKey, sib.prNumber));
    }
    await syncTracking();
    reloadViewsOf(key);
  }

  async function handleSessionEvent(ev: PluginEvent): Promise<void> {
    if (ev.topic !== "session.ended" && ev.topic !== "session.status" && ev.topic !== "session.turnCompleted") return;
    await hydrateBackgroundRecords();
    const sessionId = ev.session || (ev.topic === "session.ended" && ev.payload.id);
    if (!sessionId) return;
    const ended = ev.topic === "session.ended";
    const completed = ev.topic === "session.turnCompleted";
    const status = ev.topic === "session.status" ? ev.payload.status : undefined;
    const prev = ev.topic === "session.status" ? ev.payload.previousStatus : undefined;
    const wasBusy = prev === "working" || prev === "waiting";
    const idle = status === "idle" || status === "done";
    let pairedDoneSeq: number | undefined;
    if (ended || status === "working" || status === "waiting") {
      pendingTurnCompleteSeq.delete(sessionId);
    } else if (status === "done") {
      if (pendingTurnCompleteSeq.size >= 64) pendingTurnCompleteSeq.clear();
      pendingTurnCompleteSeq.set(sessionId, ++sessionEventSeq);
    } else if (completed) {
      pairedDoneSeq = pendingTurnCompleteSeq.get(sessionId);
      if (pairedDoneSeq !== undefined) pendingTurnCompleteSeq.delete(sessionId);
    }
    const bgFollowups: AutoFixRec[] = [];
    const bgFollowupKeys = new Set<string>();
    const queueBgFollowup = (r: AutoFixRec): void => {
      const fk = repoPrKey(r.root, r.prNumber) || recordKey(r.scopeKey, r.prNumber);
      if (!bgFollowupKeys.has(fk)) {
        bgFollowupKeys.add(fk);
        bgFollowups.push(r);
      }
    };
    for (const [key, rec] of records) {
      if (rec.phase === "waiting_session") {
        // A fix waits for a busy session of its folder: look again now
        // that one is free. Skip a turnCompleted paired with a done status
        // that already woke the waiter.
        if ((ended || idle || (completed && pairedDoneSeq === undefined)) && rec.waitingSessionIds?.includes(sessionId)) {
          rec.lastCheckAt = 0;
          if (hasActiveView(key)) {
            reloadViewsOf(key);
          } else if (isBackgroundReady(rec)) {
            queueBgFollowup(rec);
          }
        }
        continue;
      }
      if (!rec.inFlight || rec.activeSessionId !== sessionId) continue;
      if (!ended && (status === "working" || status === "waiting")) {
        if (!rec.sawBusy) {
          rec.sawBusy = true;
          await persist(rec, mako);
        }
        continue;
      }
      const staleCompleted = completed && !rec.sawBusy && pairedDoneSeq !== undefined && pairedDoneSeq < (dispatchSeq.get(key) ?? 0);
      if (!ended && !(completed && !staleCompleted) && !(idle && (rec.sawBusy || wasBusy || Date.now() - rec.lastDispatchAt >= PICKUP_GRACE_MS))) continue;
      rec.inFlight = false;
      rec.sawBusy = false;
      rec.lastCheckAt = 0;
      setPhase(rec, idlePhase(rec, null));
      await persist(rec, mako);
      if (hasActiveView(key)) {
        reloadViewsOf(key);
      } else if (isBackgroundReady(rec)) {
        queueBgFollowup(rec);
      }
    }
    for (const rec of bgFollowups) {
      await evaluateRecordInBackground(rec, { fresh: true });
    }
    await syncTracking();
  }

  function undoAutoFix(rec: AutoFixRec | null): boolean {
    if (!rec || !rec.undo) return false;
    const reqId = rec.pendingRequestId;
    if (reqId) pendingStarts.delete(reqId);
    restoreUndo(rec);
    rec.undo = null;
    rec.pendingRequestId = "";
    rec.asked = false;
    rec.inFlight = false;
    rec.sawBusy = false;
    rec.hold = false;
    rec.pauseReason = "";
    rec.lastError = "";
    rec.lastCheckAt = 0;
    setPhase(rec, rec.enabled ? "watching" : "off");
    appendEvent(rec, { kind: "undo", summary: "Undid last Auto-fix action" });
    return true;
  }

  return {
    canEnableAnotherPr,
    disableAutoFix,
    resetAutoFix,
    undoAutoFix,
    hydrateBackgroundRecords,
    hasEnabledAutoFixForPRs,
    loadAutoFixState,
    saveAutoFixState,
    evaluateAutoFix,
    evaluateOtherPRs,
    wakeViews,
    handleStartJob,
    handleSessionEvent,
    handleTick: runBackgroundTick,
  };
}

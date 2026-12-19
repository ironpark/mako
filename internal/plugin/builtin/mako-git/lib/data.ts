// Data loading for mako-git: loads Git state in a single bundled snapshot
// (Phase 1) so the panel renders immediately, then schedules Forge branch/tab
// status, commit/stash details, and Auto-fix evaluation in a decoupled follow-up
// pass (Phase 2) with its own wall budget.

import type {
  BlockContext,
  FolderSession,
  GitServiceHistoryResponse,
  GitServiceSnapshotRequest,
  GitServiceSnapshotResponse,
  GitServiceStatusResponse,
  Mako,
  PanelState,
  ScopeContext,
} from "./types.js";
import {
  POLL_SECONDS,
  createAutoFix,
  autoFixAvailable,
  isPrOpen,
} from "./autofix.js";
import { PanelJobs } from "./jobs.js";
import { loadForge, needsForgeLoad } from "./forge.js";
import {
  applyPRPick,
  attachStateSerializer,
  currentWorktreeHead,
  ephemeralOf,
  expireNote,
  normalizePRs,
  rememberLocale,
  resetForNewRepo,
} from "./state.js";

// Drafts and navigation requests are shared by the panels of one activation.
export function createPanelRuntime(mako: Mako) {
  return {
    mako,
    autoFix: createAutoFix(mako),
    jobs: new PanelJobs(),
    commitDrafts: new Map<string, string>(),
    pendingOpens: new Map<string, { arg: string; at: number }>(),
  };
}

export type PanelRuntime = ReturnType<typeof createPanelRuntime>;

export function setFolderCommitDraft(runtime: PanelRuntime, scopeKey: string, message: string): void {
  if (message) runtime.commitDrafts.set(scopeKey, message);
  else runtime.commitDrafts.delete(scopeKey);
}

function viewerActiveSessionHint(ctx: ScopeContext | null | undefined): string {
  const params = ctx && ctx.tab && ctx.tab.params;
  if (!params || typeof params !== "object") return "";
  const raw = (params as { activeSession?: unknown }).activeSession;
  return typeof raw === "string" ? raw : "";
}

export function effectiveTurnSession(
  s: Pick<PanelState, "turnSessionId"> | null | undefined,
  ctx: ScopeContext | null | undefined,
): string {
  const sessions: readonly FolderSession[] = (ctx && Array.isArray(ctx.sessions)) ? ctx.sessions : [];
  const valid = (id: string): boolean => Boolean(id) && (sessions.length === 0 || sessions.some((item) => item && item.id === id));
  const picked = (s && s.turnSessionId) || "";
  if (valid(picked)) return picked;
  const hint = viewerActiveSessionHint(ctx);
  if (valid(hint)) return hint;
  if (ctx && ctx.sessionId && valid(ctx.sessionId)) return ctx.sessionId;
  if (ctx && ctx.sessionId) return ctx.sessionId;
  if (sessions.length > 0 && sessions[0] && sessions[0].id) return sessions[0].id;
  return "";
}

function errMsg(err: unknown): string {
  if (err && typeof err === "object" && "message" in err && (err as { message?: unknown }).message) {
    return String((err as { message?: unknown }).message);
  }
  return String(err || "");
}

// BRANCH_PENDING_POLL_SECONDS is how often the host reloads while any check
// or run of a branch is pending (matching the host's minimum refresh cadence).
export const BRANCH_PENDING_POLL_SECONDS = 15;
export function hasPendingBranchChecks(s: Pick<PanelState, "forge"> | null | undefined): boolean {
  const f = s && s.forge;
  if (!f) return false;
  return Boolean(
    f.runsState === "running"
    || f.runsState === "pending"
    || f.prChecks === "pending"
    || (Array.isArray(f.prs) && f.prs.some((p) => p && p.checks === "pending")),
  );
}

function forgePollTTL(
  autoFix: PanelRuntime["autoFix"],
  s: Pick<PanelState, "forge" | "autofix"> | null | undefined,
  ctx: ScopeContext | null | undefined,
): number {
  const runsActive = hasPendingBranchChecks(s);
  // While Auto-fix polls, each load reads the branch again: the time is
  // a little shorter than the polling, and taken before the read.
  const autoFixActive = Boolean(
    (s && s.autofix && s.autofix.enabled)
    || (s && s.forge && autoFix.hasEnabledAutoFixForPRs(ctx, s.forge.prs)),
  );
  return runsActive ? 10_000 : (autoFixActive ? (POLL_SECONDS - 5) * 1000 : 60_000);
}

function applyHistoryValue(
  s: PanelState,
  h: GitServiceHistoryResponse | null | undefined,
): void {
  const val = h || {};
  if (!val.unchanged) {
    s.history = {
      commits: Array.isArray(val.commits) ? val.commits : [],
      current: val.current || "",
      more: Boolean(val.more),
      fingerprint: val.fingerprint || "",
    };
    s.fingerprint = val.fingerprint || "";
  }
  s.historyErr = "";
  ephemeralOf(s).historyStale = false;
}

function applyHistoryResult(
  s: PanelState,
  res: PromiseSettledResult<GitServiceHistoryResponse> | null,
): void {
  if (!res) return;
  if (res.status === "fulfilled") {
    applyHistoryValue(s, res.value);
  } else {
    s.historyErr = errMsg(res.reason);
  }
}

async function loadHistory(s: PanelState, ctx: ScopeContext): Promise<void> {
  const [res] = await Promise.allSettled([
    ctx.git.history({ max: 500, known: s.fingerprint || "" }),
  ]);
  applyHistoryResult(s, res);
}

function clearBranchForge(s: PanelState): void {
  s.forge = null;
  s.forgeErr = "";
  s.forgeKey = "";
  s.forgeBranch = "";
  s.forgeAt = 0;
  s.forgeForce = false;
  s.prPick = 0;
  s.autofix = null;
  s.otherAutoFixEnabled = false;
}

function branchStatusPlan(
  s: PanelState,
  ctx: ScopeContext,
  autoFix: PanelRuntime["autoFix"],
): { shouldFetch: boolean; branch: string; forgeKey: string } {
  if (!(s.status && !s.status.notRepo && s.status.root && s.status.branch)) {
    return { shouldFetch: false, branch: "", forgeKey: "" };
  }
  const branch = s.status.branch;
  // Prefer the current worktree's HEAD from status.worktrees when available,
  // falling back to s.history.current; handleGitJob/handleForgeJob also set
  // s.forgeForce on HEAD-moving ops when history is lazy-loaded.
  const headHash = currentWorktreeHead(s.status) || (s.history && s.history.current) || "";
  const forgeKey = `${s.status.root}\0${branch}\0${headHash}\0${s.status.ahead}\0${s.status.behind}`;
  const ttl = forgePollTTL(autoFix, s, ctx);
  const now = Date.now();
  const shouldFetch = Boolean(s.forgeForce) || forgeKey !== s.forgeKey || !s.forgeAt || (now - s.forgeAt) >= ttl;
  return { shouldFetch, branch, forgeKey };
}

function needsScopeCommitDetail(s: PanelState): boolean {
  return (s.diffScope || "uncommitted") === "commits"
    && Boolean(s.scopeCommitHash)
    && (!s.scopeCommit || s.scopeCommit.hash !== s.scopeCommitHash || (!s.scopeCommit.info && !s.scopeCommit.err));
}

function needsFollowups(s: PanelState, ctx: ScopeContext, runtime: PanelRuntime): boolean {
  if (!(s.status && !s.status.notRepo && s.status.root)) return false;
  const ep = ephemeralOf(s);
  if (branchStatusPlan(s, ctx, runtime.autoFix).shouldFetch) return true;
  if (needsForgeLoad(s, ctx, runtime)) return true;
  if (s.commit && s.commit.hash && !s.commit.info && !s.commit.err) return true;
  if (ep.selectedStash && !ep.selectedStash.info && !ep.selectedStash.err) return true;
  if (needsScopeCommitDetail(s)) return true;
  if (s.forge && s.forge.hasPr && Number(s.forge.prNumber) > 0 && autoFixAvailable(ctx)) {
    const prNumber = Number(s.forge.prNumber);
    if (
      !s.autofix
      || s.autofix.prNumber !== prNumber
      || ep.settingsChanged
      || s.autofix.enabled
      || Boolean(s.otherAutoFixEnabled)
    ) {
      return true;
    }
  }
  return false;
}

// AUTOFIX_LOAD_SOFT_BUDGET_MS defers optional Auto-fix evaluation during a
// panel load if earlier forge calls already spent most of the call's wall
// budget, keeping the panel responsive instead of stacking more forge calls.
const AUTOFIX_LOAD_SOFT_BUDGET_MS = 15_000;

async function runFollowups(
  s: PanelState,
  ctx: ScopeContext,
  runtime: PanelRuntime,
  loadStart: number,
): Promise<void> {
  const { autoFix } = runtime;
  const ep = ephemeralOf(s);
  ep.settingsChanged = false;
  const followups: Promise<void>[] = [];
  let forcedForge = false;
  let fetchedCommit = false;

  if (s.status && !s.status.notRepo && s.status.root && s.status.branch) {
    const plan = branchStatusPlan(s, ctx, autoFix);
    forcedForge = Boolean(s.forgeForce);
    if (plan.shouldFetch) {
      s.forgeForce = false;
      const askedAt = Date.now();
      const { branch, forgeKey } = plan;
      followups.push(
        ctx.forge.branchStatus({ branch })
          .then((res) => {
            if (s.forgeBranch !== branch) s.prPick = 0;
            s.forgeKey = forgeKey;
            s.forgeBranch = branch;
            s.forgeAt = askedAt;
            s.forgeErr = "";
            s.forgeName = (res && res.forge) || "";
            s.forgeChecked = true;
            const prs = res && res.forge ? normalizePRs(res) : [];
            s.forge = res && res.forge ? {
              forge: res.forge || "",
              hasPr: Boolean(res.hasPr),
              prNumber: Number(res.prNumber) || 0,
              prTitle: res.prTitle || "",
              prState: res.prState,
              prChecks: res.prChecks || "",
              // prs are every pull request of the branch, the one the forge
              // picked for it (primaryNumber) first; the pr fields above are
              // of the one the user picked of them (applyPRPick).
              prs,
              primaryNumber: prs.length > 0 ? prs[0].number : 0,
              prAuthor: res.prAuthor || "",
              prFork: Boolean(res.prFork),
              prAssociation: res.prAssociation || "",
              runs: Number(res.runs) || 0,
              runsState: res.runsState || "",
              runId: res.runId,
              runHead: res.runHead || "",
              url: res.url || "",
            } : null;
            applyPRPick(s);
          })
          .catch((err: unknown) => {
            s.forgeAt = askedAt;
            s.forgeErr = errMsg(err);
            if (s.forgeBranch !== branch) {
              s.forge = null;
              s.forgeBranch = branch;
            }
          }),
      );
    }
  } else {
    clearBranchForge(s);
  }

  if (s.status && !s.status.notRepo && s.status.root) {
    // The forge's list or item the panel shows, read as it goes stale. What
    // the open command asked for is taken up as it starts, a commit among it.
    followups.push(loadForge(s, ctx, runtime));
  }
  if (s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
    fetchedCommit = true;
    followups.push(loadCommitDetail(s, ctx, s.commit.hash));
  }
  if (ep.selectedStash && !ep.selectedStash.info && !ep.selectedStash.err) {
    followups.push(loadStashDetail(s, ctx, ep.selectedStash.index));
  }
  if (needsScopeCommitDetail(s)) {
    followups.push(loadScopeCommitDetail(s, ctx, s.scopeCommitHash));
  }

  if (followups.length > 0) {
    await Promise.all(followups);
  }

  // loadForge may apply a pending open command (e.g. open:commit:<hash> or
  // open:view:history) that switches to the history tab or selects a commit.
  const post: Promise<void>[] = [];
  if (s.view === "history" && (!s.history || ep.historyStale || !s.fingerprint)) {
    post.push(loadHistory(s, ctx));
  }
  if (!fetchedCommit && s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
    post.push(loadCommitDetail(s, ctx, s.commit.hash));
  }
  if (post.length > 0) {
    await Promise.all(post);
  }

  // Link the pull request's Auto-fix record, and send a fix when it is on and
  // a check failed or a review comment came. A forced refresh reads the pull
  // request's checks and comments again too.
  // Of the branch's other pull requests, each keeps its own Auto-fix
  // record: those on are looked at too, though the panel shows another.
  if (s.forge && s.forge.hasPr && Number(s.forge.prNumber) > 0 && autoFixAvailable(ctx)) {
    const prNumber = Number(s.forge.prNumber);
    const af = await autoFix.loadAutoFixState(s, ctx, prNumber, {
      applyDefault: isPrOpen(s.forge.prState) && prNumber === s.forge.primaryNumber,
    });
    if (Date.now() - loadStart < AUTOFIX_LOAD_SOFT_BUDGET_MS) {
      if (af && af.enabled) {
        await autoFix.evaluateAutoFix(s, ctx, { manual: false, fresh: forcedForge });
      }
      if (Date.now() - loadStart < AUTOFIX_LOAD_SOFT_BUDGET_MS) {
        await autoFix.evaluateOtherPRs(s, ctx, { fresh: forcedForge });
      }
    }
  } else {
    s.autofix = null;
  }
  s.otherAutoFixEnabled = autoFix.hasEnabledAutoFixForPRs(ctx, s.forge?.prs);
}

export async function loadPanel(s: PanelState, ctx: BlockContext, runtime: PanelRuntime): Promise<void> {
  const loadStart = Date.now();
  if (String(s.diffScope) === "latest_turn") s.diffScope = "latest-turn";
  attachStateSerializer(s);
  rememberLocale(s, ctx);
  expireNote(s);
  const sharedDraft = runtime.commitDrafts.get(ctx.scopeKey);
  if (!s.message && sharedDraft) {
    s.message = sharedDraft;
  } else if (s.message && !sharedDraft) {
    setFolderCommitDraft(runtime, ctx.scopeKey, s.message);
  }
  const ep = ephemeralOf(s);
  await runtime.jobs.reconcile(s, runtime.mako);
  const light = Boolean(ep.lightLoad) && Boolean(s.status) && !s.status?.notRepo;
  ep.lightLoad = false;
  if (light) {
    let fetchedHistory = false;
    let fetchedCommit = false;
    const asked: Promise<void>[] = [loadForge(s, ctx, runtime, true)];
    if (s.view === "history" && (!s.history || ep.historyStale || !s.fingerprint)) {
      fetchedHistory = true;
      asked.push(loadHistory(s, ctx));
    }
    if (s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
      fetchedCommit = true;
      asked.push(loadCommitDetail(s, ctx, s.commit.hash));
    }
    if (ep.selectedStash && !ep.selectedStash.info && !ep.selectedStash.err) {
      asked.push(loadStashDetail(s, ctx, ep.selectedStash.index));
    }
    if (needsScopeCommitDetail(s)) {
      asked.push(loadScopeCommitDetail(s, ctx, s.scopeCommitHash));
    }
    await Promise.all(asked);
    // loadForge may apply a pending open command (e.g. open:commit:<hash> or
    // open:view:history) that switches to the history tab or selects a commit.
    const post: Promise<void>[] = [];
    if (!fetchedHistory && s.view === "history" && (!s.history || ep.historyStale || !s.fingerprint)) {
      post.push(loadHistory(s, ctx));
    }
    if (!fetchedCommit && s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
      post.push(loadCommitDetail(s, ctx, s.commit.hash));
    }
    if (post.length > 0) await Promise.all(post);
    // If a Phase 2 follow-up was queued before this click, re-arm reload so
    // Forge branch status / details still run after the instant click render.
    if (ep.forgePhase) ctx.reload();
    return;
  }

  // Refreshed by hand, the work tree is read anew, not as last read.
  const fresh = Boolean(ep.statusFresh);
  ep.statusFresh = false;
  if (fresh) {
    ep.forgePhase = false;
  }

  // Phase 2: Forge branch/tab status, commit/stash details, and Auto-fix run
  // in their own fresh wall budget after Phase 1 already rendered Git state.
  if (ep.forgePhase && s.status && !s.status.notRepo && s.status.root) {
    ep.forgePhase = false;
    await runFollowups(s, ctx, runtime, loadStart);
    return;
  }
  ep.forgePhase = false;

  // Phase 1: Single bundled Git snapshot (status + optional history + optional
  // scoped diff or branch commits).
  const diffScope = s.diffScope || "uncommitted";
  const requestedBase = diffScope === "branch" ? (s.base || "") : "";
  const knownFingerprint = s.fingerprint || "";
  const standalone = Boolean(ctx && ctx.view && ctx.view.standalone);
  // Lazy-load 500-commit history only when the history pane is visible
  // (standalone split or history tab), no history has been loaded yet, or
  // the user explicitly requested a fresh refresh.
  const needHistory = standalone || s.view === "history" || !s.history || fresh;
  if (!needHistory) {
    ep.historyStale = true;
  }

  const snapReq: GitServiceSnapshotRequest = {
    base: "",
    fresh,
    includeHistory: needHistory,
    historyMax: 500,
    historyKnown: knownFingerprint,
  };
  if (diffScope === "latest-turn") {
    snapReq.diffScope = "latest-turn";
    snapReq.sessionId = effectiveTurnSession(s, ctx);
  } else if (diffScope === "branch") {
    snapReq.diffScope = "branch";
    snapReq.scopeBase = requestedBase || "auto";
  } else if (diffScope === "commits") {
    snapReq.includeBranchCommits = true;
    snapReq.branchCommitsMax = 100;
  }

  let snap: GitServiceSnapshotResponse | null = null;
  try {
    snap = await ctx.git.snapshot(snapReq);
  } catch (err) {
    const msg = errMsg(err);
    s.statusErr = msg;
    if (needHistory) s.historyErr = msg;
    if (diffScope === "latest-turn" || diffScope === "branch") {
      s.scoped = null;
      s.scopedErr = msg;
    } else if (diffScope === "commits") {
      s.branchCommitsErr = msg;
    }
  }

  if (snap) {
    let applySnapHistory = needHistory;
    if (snap.statusError) {
      s.statusErr = snap.statusError;
    } else if (snap.status) {
      const st: GitServiceStatusResponse = snap.status;
      const nextRoot = st.root || "";
      const repoChanged = Boolean(nextRoot && s.root && nextRoot !== s.root);
      if (repoChanged) {
        resetForNewRepo(s, nextRoot);
        applySnapHistory = false;
        // Discard history queried with the previous repo's fingerprint and
        // re-fetch cleanly for the new repository.
        await loadHistory(s, ctx);
      } else if (!nextRoot && st.notRepo && s.root) {
        resetForNewRepo(s, "");
        applySnapHistory = false;
      } else if (nextRoot && !s.root) {
        s.root = nextRoot;
      }
      const resolvedRoot = st.root || nextRoot;
      const files = Array.isArray(st.files) ? st.files : [];
      s.status = {
        root: resolvedRoot,
        node: st.node || (ctx ? ctx.node : "") || "",
        branch: st.branch || "",
        notRepo: Boolean(st.notRepo),
        files,
        upstream: st.upstream || "",
        ahead: Number(st.ahead) || 0,
        behind: Number(st.behind) || 0,
        branches: Array.isArray(st.branches) ? st.branches : [],
        remoteBranches: Array.isArray(st.remoteBranches) ? st.remoteBranches : [],
        stashes: Array.isArray(st.stashes) ? st.stashes : [],
        operation: st.operation || "",
        worktree: st.worktree || null,
        base: st.base || "",
        defaultBranch: st.defaultBranch || "",
        worktrees: Array.isArray(st.worktrees) ? st.worktrees : [],
      };
      s.statusErr = "";
      // Prune skipped paths that are no longer in the changed file list.
      if (s.skip && Object.keys(s.skip).length > 0) {
        const present = new Set(files.map((f) => f.path || ""));
        const nextSkip: Record<string, boolean> = {};
        for (const k of Object.keys(s.skip)) {
          if (s.skip[k] && present.has(k)) nextSkip[k] = true;
        }
        s.skip = nextSkip;
      }
    }

    if (applySnapHistory) {
      if (snap.historyError) {
        s.historyErr = snap.historyError;
      } else if (snap.history) {
        applyHistoryValue(s, snap.history);
      }
    }

    const activeScope = s.diffScope || "uncommitted";
    if (activeScope === "latest-turn" || activeScope === "branch") {
      if (snap.scopedError) {
        s.scoped = null;
        s.scopedErr = snap.scopedError;
      } else if (snap.scoped) {
        s.scoped = snap.scoped;
        s.scopedErr = "";
      }
    } else {
      s.scopedErr = "";
    }

    if (activeScope === "commits") {
      if (snap.branchCommitsError) {
        s.branchCommitsErr = snap.branchCommitsError;
      } else if (snap.branchCommits) {
        const bc = snap.branchCommits;
        const commits = Array.isArray(bc.commits) ? bc.commits : [];
        s.branchCommits = {
          commits,
          current: bc.current || "",
          more: Boolean(bc.more),
          fingerprint: bc.fingerprint || "",
          resolvedBase: bc.resolvedBase || "",
          onBaseBranch: Boolean(bc.onBaseBranch),
          disabledReason: bc.disabledReason || "",
        };
        s.branchCommitsErr = "";
        if (commits.length === 0) {
          s.scopeCommitHash = "";
          s.scopeCommit = { hash: "", info: null, loading: false, err: "" };
        } else if (!s.scopeCommitHash || !commits.some((c) => c && c.hash === s.scopeCommitHash)) {
          const firstHash = commits[0].hash || "";
          s.scopeCommitHash = firstHash;
          if (!s.scopeCommit || s.scopeCommit.hash !== firstHash) {
            s.scopeCommit = { hash: firstHash, info: null, loading: false, err: "" };
          }
        }
      }
    } else {
      s.branchCommitsErr = "";
    }
  }

  if (!(s.status && !s.status.notRepo && s.status.root && s.status.branch)) {
    clearBranchForge(s);
  }

  if (needsFollowups(s, ctx, runtime)) {
    ep.forgePhase = true;
    ctx.reload();
  }
}

export async function loadCommitDetail(
  s: PanelState,
  ctx: ScopeContext,
  hash: string,
): Promise<void> {
  const h = String(hash || "");
  if (!h) {
    s.commit = { hash: "", info: null, loading: false, err: "" };
    return;
  }
  s.commit = { hash: h, info: null, loading: true, err: "" };
  try {
    const info = await ctx.git.showCommit({ hash: h });
    if (s.commit.hash !== h) return;
    s.commit = {
      hash: h,
      info: {
        commit: (info && info.commit) || { hash: h, subject: "", author: "", time: "", parents: [], refs: [] },
        email: (info && info.email) || "",
        body: (info && info.body) || "",
        files: (info && Array.isArray(info.files)) ? info.files : [],
      },
      loading: false,
      err: "",
    };
  } catch (err) {
    if (s.commit.hash !== h) return;
    s.commit = { hash: h, info: null, loading: false, err: errMsg(err) };
  }
}

export async function loadScopeCommitDetail(
  s: PanelState,
  ctx: ScopeContext,
  hash: string,
): Promise<void> {
  const h = String(hash || "");
  if (!h) {
    s.scopeCommit = { hash: "", info: null, loading: false, err: "" };
    return;
  }
  s.scopeCommit = { hash: h, info: null, loading: true, err: "" };
  try {
    const info = await ctx.git.showCommit({ hash: h });
    if (s.scopeCommitHash !== h) return;
    s.scopeCommit = {
      hash: h,
      info: {
        commit: (info && info.commit) || { hash: h, subject: "", author: "", time: "", parents: [], refs: [] },
        email: (info && info.email) || "",
        body: (info && info.body) || "",
        files: (info && Array.isArray(info.files)) ? info.files : [],
      },
      loading: false,
      err: "",
    };
  } catch (err) {
    if (s.scopeCommitHash !== h) return;
    s.scopeCommit = { hash: h, info: null, loading: false, err: errMsg(err) };
  }
}

export async function loadStashDetail(
  s: PanelState,
  ctx: ScopeContext,
  index: number,
): Promise<void> {
  const idx = Math.max(0, Math.floor(Number(index) || 0));
  const ref = `stash@{${idx}}`;
  const ep = ephemeralOf(s);
  ep.selectedStash = { index: idx, info: null, loading: true, err: "" };
  try {
    const info = await ctx.git.showCommit({ hash: ref });
    if (!ep.selectedStash || ep.selectedStash.index !== idx) return;
    ep.selectedStash = {
      index: idx,
      info: {
        commit: (info && info.commit) || { hash: ref, subject: "", author: "", time: "", parents: [], refs: [] },
        email: (info && info.email) || "",
        body: (info && info.body) || "",
        files: (info && Array.isArray(info.files)) ? info.files : [],
      },
      loading: false,
      err: "",
    };
  } catch (err) {
    if (!ep.selectedStash || ep.selectedStash.index !== idx) return;
    ep.selectedStash = { index: idx, info: null, loading: false, err: errMsg(err) };
  }
}

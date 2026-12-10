// Data loading for mako-git: watches the folder's worktree, loads status,
// lazy/fingerprint-deduplicated history, forge branch status, and selected commit
// details in parallel while preserving previous view data on transient errors.

import type {
  FolderSession,
  GitServiceHistoryResponse,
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
import { loadForge } from "./forge.js";
import {
  applyPRPick,
  attachStateSerializer,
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

function applyHistoryResult(
  s: PanelState,
  res: PromiseSettledResult<GitServiceHistoryResponse> | null,
): void {
  if (!res) return;
  if (res.status === "fulfilled") {
    const h = res.value || {};
    if (!h.unchanged) {
      s.history = {
        commits: Array.isArray(h.commits) ? h.commits : [],
        current: h.current || "",
        more: Boolean(h.more),
        fingerprint: h.fingerprint || "",
      };
      s.fingerprint = h.fingerprint || "";
    }
    s.historyErr = "";
    ephemeralOf(s).historyStale = false;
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

export async function loadPanel(s: PanelState, ctx: ScopeContext, runtime: PanelRuntime): Promise<void> {
  const { autoFix } = runtime;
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
    return;
  }

  const diffScope = s.diffScope || "uncommitted";
  const requestedBase = diffScope === "branch" ? (s.base || "") : "";
  const knownFingerprint = s.fingerprint || "";
  // Refreshed by hand, the work tree is read anew, not as last read.
  const fresh = Boolean(ep.statusFresh);
  ep.statusFresh = false;
  const standalone = Boolean(ctx && ctx.view && ctx.view.standalone);
  // Lazy-load 500-commit history only when the history pane is visible
  // (standalone split or history tab), no history has been loaded yet, or
  // the user explicitly requested a fresh refresh.
  const needHistory = standalone || s.view === "history" || !s.history || fresh;
  if (!needHistory) {
    ep.historyStale = true;
  }

  // Always fetch uncommitted status for toolbar metadata and the Uncommitted
  // scope so s.diffScope remains the single source of truth.
  const statusPromise = ctx.git.status(fresh ? { base: "", fresh: true } : { base: "" });
  const historyPromise = needHistory
    ? ctx.git.history({ max: 500, known: knownFingerprint })
    : null;
  const scopedPromise = (diffScope === "latest-turn" || diffScope === "branch")
    ? ctx.git.scopedChanges(diffScope === "latest-turn"
      ? { diffScope: "latest-turn", sessionId: effectiveTurnSession(s, ctx), fresh }
      : { diffScope: "branch", base: requestedBase || "auto", fresh })
    : null;
  const branchCommitsPromise = diffScope === "commits"
    ? ctx.git.history({ max: 100, base: "auto" })
    : null;

  const [statusRes, historyRes, scopedRes, branchCommitsRes] = await Promise.allSettled([
    statusPromise,
    historyPromise ?? Promise.resolve(null),
    scopedPromise ?? Promise.resolve(null),
    branchCommitsPromise ?? Promise.resolve(null),
  ]);

  let effectiveHistoryRes: PromiseSettledResult<GitServiceHistoryResponse> | null =
    needHistory ? (historyRes as PromiseSettledResult<GitServiceHistoryResponse>) : null;
  if (statusRes.status === "fulfilled") {
    let st: GitServiceStatusResponse = statusRes.value || {};
    const nextRoot = st.root || "";
    const repoChanged = Boolean(nextRoot && s.root && nextRoot !== s.root);
    if (repoChanged) {
      resetForNewRepo(s, nextRoot);
      // Discard status/history queried with the previous repo's base/fingerprint
      // and re-fetch cleanly for the new repository.
      const [nextStatusRes, nextHistoryRes] = await Promise.allSettled([
        requestedBase ? ctx.git.status({ base: "" }) : Promise.resolve(st),
        ctx.git.history({ max: 500, known: "" }),
      ]);
      if (nextStatusRes.status === "fulfilled") {
        st = nextStatusRes.value || st;
      } else {
        s.statusErr = errMsg(nextStatusRes.reason);
      }
      effectiveHistoryRes = nextHistoryRes;
    } else if (!nextRoot && st.notRepo && s.root) {
      resetForNewRepo(s, "");
      effectiveHistoryRes = null;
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
    if (!repoChanged || !s.statusErr) s.statusErr = "";
    // Prune skipped paths that are no longer in the changed file list.
    if (s.skip && Object.keys(s.skip).length > 0) {
      const present = new Set(files.map((f) => f.path || ""));
      const nextSkip: Record<string, boolean> = {};
      for (const k of Object.keys(s.skip)) {
        if (s.skip[k] && present.has(k)) nextSkip[k] = true;
      }
      s.skip = nextSkip;
    }
  } else {
    s.statusErr = errMsg(statusRes.reason);
  }

  applyHistoryResult(s, effectiveHistoryRes);

  if (diffScope === "latest-turn" || diffScope === "branch") {
    if (scopedRes.status === "fulfilled" && scopedRes.value) {
      s.scoped = scopedRes.value;
      s.scopedErr = "";
    } else if (scopedRes.status === "rejected") {
      s.scoped = null;
      s.scopedErr = errMsg(scopedRes.reason);
    }
  } else {
    s.scopedErr = "";
  }

  if (diffScope === "commits") {
    if (branchCommitsRes.status === "fulfilled" && branchCommitsRes.value) {
      const bc = branchCommitsRes.value;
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
    } else if (branchCommitsRes.status === "rejected") {
      s.branchCommitsErr = errMsg(branchCommitsRes.reason);
    }
  } else {
    s.branchCommitsErr = "";
  }

  // Fetch forge PR/CI status (throttled) and selected commit details in parallel.
  const followups: Promise<void>[] = [];
  let forcedForge = false;
  if (s.status && !s.status.notRepo && s.status.root && s.status.branch) {
    const branch = s.status.branch;
    // Prefer the current worktree's HEAD from status.worktrees when available,
    // falling back to s.history.current; handleGitJob/handleForgeJob also set
    // s.forgeForce on HEAD-moving ops when history is lazy-loaded.
    const normRoot = String(s.status.root || "").replace(/\\/g, "/").replace(/\/+$/, "");
    const curWt = (s.status.worktrees || []).find(
      (w) => w && w.path && String(w.path).replace(/\\/g, "/").replace(/\/+$/, "") === normRoot,
    );
    const headHash = (curWt && curWt.head) || (s.history && s.history.current) || "";
    const forgeKey = `${s.status.root}\0${branch}\0${headHash}\0${s.status.ahead}\0${s.status.behind}`;
    const ttl = forgePollTTL(autoFix, s, ctx);
    const now = Date.now();
    const force = Boolean(s.forgeForce);
    forcedForge = force;
    const shouldFetch = force || forgeKey !== s.forgeKey || !s.forgeAt || (now - s.forgeAt) >= ttl;
    if (shouldFetch) {
      s.forgeForce = false;
      const askedAt = Date.now();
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
    s.forge = null;
    s.forgeErr = "";
    s.forgeKey = "";
    s.forgeBranch = "";
    s.forgeAt = 0;
    s.forgeForce = false;
    s.prPick = 0;
    s.autofix = null;
  }

  if (s.status && !s.status.notRepo && s.status.root) {
    // The forge's list or item the panel shows, read as it goes stale. What
    // the open command asked for is taken up as it starts, a commit among it.
    followups.push(loadForge(s, ctx, runtime));
  }
  if (s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
    followups.push(loadCommitDetail(s, ctx, s.commit.hash));
  }
  if (ep.selectedStash && !ep.selectedStash.info && !ep.selectedStash.err) {
    followups.push(loadStashDetail(s, ctx, ep.selectedStash.index));
  }
  if (diffScope === "commits" && s.scopeCommitHash && (!s.scopeCommit || s.scopeCommit.hash !== s.scopeCommitHash || (!s.scopeCommit.info && !s.scopeCommit.err))) {
    followups.push(loadScopeCommitDetail(s, ctx, s.scopeCommitHash));
  }

  if (followups.length > 0) {
    await Promise.all(followups);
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
    if (af && af.enabled) {
      await autoFix.evaluateAutoFix(s, ctx, { manual: false, fresh: forcedForge });
    }
    await autoFix.evaluateOtherPRs(s, ctx, { fresh: forcedForge });
  } else {
    s.autofix = null;
  }
  s.otherAutoFixEnabled = autoFix.hasEnabledAutoFixForPRs(ctx, s.forge?.prs);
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

// Data loading for mako-git: watches the folder's worktree, loads status,
// history (fingerprint-deduplicated), forge branch status, and selected commit
// details in parallel while preserving previous view data on transient errors.

import type {
  ForgeServiceBranchStatusRequest,
  GitServiceWatchRequest,
  GitServiceWatchResponse,
} from "@mako/plugin";
import type {
  FolderSession,
  ForgeServiceBranchStatusResponse,
  GitServiceHistoryRequest,
  GitServiceHistoryResponse,
  GitServiceScopedChangesRequest,
  GitServiceScopedChangesResponse,
  GitServiceShowCommitRequest,
  GitServiceShowCommitResponse,
  GitServiceStatusRequest,
  GitServiceStatusResponse,
  Mako,
  PanelState,
  ScopeContext,
} from "./types.js";
import {
  POLL_SECONDS,
  autoFixAvailable,
  evaluateAutoFix,
  evaluateOtherPRs,
  hasEnabledAutoFixForPRs,
  isPrOpen,
  loadAutoFixState,
} from "./autofix.js";
import { loadForge } from "./forge.js";
import {
  applyPRPick,
  asRuntimeState,
  attachStateSerializer,
  expireNote,
  normalizePRs,
  rememberLocale,
  resetForNewRepo,
} from "./state.js";

function callGitWatch(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceWatchRequest = {},
): Promise<GitServiceWatchResponse> {
  if (ctx && ctx.git && typeof ctx.git.watch === "function") {
    return ctx.git.watch(req);
  }
  return mako.git.watch({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callGitStatus(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceStatusRequest = {},
): Promise<GitServiceStatusResponse> {
  if (ctx && ctx.git && typeof ctx.git.status === "function") {
    return ctx.git.status(req);
  }
  return mako.git.status({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callGitScopedChanges(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceScopedChangesRequest = {},
): Promise<GitServiceScopedChangesResponse> {
  if (ctx && ctx.git && typeof ctx.git.scopedChanges === "function") {
    return ctx.git.scopedChanges(req);
  }
  return mako.git.scopedChanges({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

// Shared per-folder commit draft cache so multiple concurrent viewers on the
// same folder keep their commit draft even when using distinct viewer instances
// to follow different turn sessions.
const folderCommitDrafts = new Map<string, string>();

export function setFolderCommitDraft(scopeKey: string | null | undefined, message: string): void {
  const key = String(scopeKey || "");
  if (!key) return;
  if (message) {
    folderCommitDrafts.set(key, message);
  } else {
    folderCommitDrafts.delete(key);
  }
}

export function getFolderCommitDraft(scopeKey: string | null | undefined): string {
  const key = String(scopeKey || "");
  if (!key) return "";
  return folderCommitDrafts.get(key) || "";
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

function callGitHistory(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceHistoryRequest = {},
): Promise<GitServiceHistoryResponse> {
  if (ctx && ctx.git && typeof ctx.git.history === "function") {
    return ctx.git.history(req);
  }
  return mako.git.history({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callGitShowCommit(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceShowCommitRequest = {},
): Promise<GitServiceShowCommitResponse> {
  if (ctx && ctx.git && typeof ctx.git.showCommit === "function") {
    return ctx.git.showCommit(req);
  }
  return mako.git.showCommit({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callForge(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: ForgeServiceBranchStatusRequest = {},
): Promise<ForgeServiceBranchStatusResponse> {
  if (ctx && ctx.forge && typeof ctx.forge.branchStatus === "function") {
    return ctx.forge.branchStatus(req);
  }
  return mako.forge.branchStatus({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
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
const PENDING_BRANCH_SEEN_MS = 2 * 60_000;
const pendingBranchScopes = new Map<string, number>();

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

export function anyPendingBranchChecks(scopeKey?: string): boolean {
  const now = Date.now();
  let active = false;
  for (const [key, at] of pendingBranchScopes) {
    if (now - at < PENDING_BRANCH_SEEN_MS) {
      if (scopeKey === undefined || key === String(scopeKey)) active = true;
    } else {
      pendingBranchScopes.delete(key);
    }
  }
  return active;
}

function recordPendingBranchChecks(s: PanelState, ctx: ScopeContext | null | undefined): void {
  const key = (ctx && ctx.scopeKey) || "";
  if (!key) return;
  if (hasPendingBranchChecks(s)) {
    pendingBranchScopes.set(key, Date.now());
  } else {
    pendingBranchScopes.delete(key);
  }
}

export function forgePollTTL(
  s: Pick<PanelState, "forge" | "autofix"> | null | undefined,
  ctx: ScopeContext | null | undefined,
): number {
  const runsActive = hasPendingBranchChecks(s);
  // While Auto-fix polls, each load reads the branch again: the time is
  // a little shorter than the polling, and taken before the read.
  const autoFixActive = Boolean(
    (s && s.autofix && s.autofix.enabled)
    || (s && s.forge && hasEnabledAutoFixForPRs(ctx, s.forge.prs)),
  );
  return runsActive ? 10_000 : (autoFixActive ? (POLL_SECONDS - 5) * 1000 : 60_000);
}

export async function loadPanel(s: PanelState, ctx: ScopeContext, mako: Mako): Promise<void> {
  attachStateSerializer(s);
  rememberLocale(s, ctx);
  expireNote(s);
  const sharedDraft = getFolderCommitDraft(ctx && ctx.scopeKey);
  if (!s.message && sharedDraft) {
    s.message = sharedDraft;
  } else if (s.message && !sharedDraft) {
    setFolderCommitDraft(ctx && ctx.scopeKey, s.message);
  }
  const rs = asRuntimeState(s);
  const light = Boolean(rs.lightLoad) && Boolean(s.status) && !s.status?.notRepo;
  rs.lightLoad = false;
  if (light) {
    const asked: Promise<void>[] = [loadForge(s, ctx, mako, true)];
    if (s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
      asked.push(loadCommitDetail(s, ctx, mako, s.commit.hash));
    }
    await Promise.all(asked);
    recordPendingBranchChecks(s, ctx);
    return;
  }

  // Register an idempotent instance-bound watch so worktree/HEAD/index changes
  // automatically trigger a reload from the host.
  try {
    await callGitWatch(ctx, mako, {});
  } catch {
    // Non-repo folders or unavailable watch should still surface status cleanly.
  }

  const diffScope = s.diffScope || "uncommitted";
  const requestedBase = diffScope === "branch" ? (s.base || "") : "";
  const knownFingerprint = s.fingerprint || "";
  // Refreshed by hand, the work tree is read anew, not as last read.
  const fresh = Boolean(rs.statusFresh);
  rs.statusFresh = false;

  // Always fetch uncommitted status for toolbar metadata and the Uncommitted
  // scope so s.diffScope remains the single source of truth.
  const statusPromise = callGitStatus(ctx, mako, fresh ? { base: "", fresh: true } : { base: "" });
  const historyPromise = callGitHistory(ctx, mako, { max: 500, known: knownFingerprint });
  const scopedPromise = (diffScope === "latest_turn" || diffScope === "branch")
    ? callGitScopedChanges(ctx, mako, diffScope === "latest_turn"
      ? { diffScope: "latest_turn", sessionId: effectiveTurnSession(s, ctx), fresh }
      : { diffScope: "branch", base: requestedBase || "auto", fresh })
    : null;
  const branchCommitsPromise = diffScope === "commits"
    ? callGitHistory(ctx, mako, { max: 100, base: "auto" })
    : null;

  const [statusRes, historyRes, scopedRes, branchCommitsRes] = await Promise.allSettled([
    statusPromise,
    historyPromise,
    scopedPromise ?? Promise.resolve(null),
    branchCommitsPromise ?? Promise.resolve(null),
  ]);

  let effectiveHistoryRes: PromiseSettledResult<GitServiceHistoryResponse> | null = historyRes;
  if (statusRes.status === "fulfilled") {
    let st: GitServiceStatusResponse = statusRes.value || {};
    const nextRoot = st.root || "";
    const repoChanged = Boolean(nextRoot && s.root && nextRoot !== s.root);
    if (repoChanged) {
      resetForNewRepo(s, nextRoot);
      // Discard status/history queried with the previous repo's base/fingerprint
      // and re-fetch cleanly for the new repository.
      const [nextStatusRes, nextHistoryRes] = await Promise.allSettled([
        requestedBase ? callGitStatus(ctx, mako, { base: "" }) : Promise.resolve(st),
        callGitHistory(ctx, mako, { max: 500, known: "" }),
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

  if (effectiveHistoryRes && effectiveHistoryRes.status === "fulfilled") {
    const h = effectiveHistoryRes.value || {};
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
  } else if (effectiveHistoryRes) {
    s.historyErr = errMsg(effectiveHistoryRes.reason);
  }

  if (diffScope === "latest_turn" || diffScope === "branch") {
    if (scopedRes.status === "fulfilled" && scopedRes.value) {
      let sc = scopedRes.value;
      // Legacy hosts without GitScopedHost can still serve explicit base diffs
      // via git.status({ base }) when the worktree base toggle selected Branch.
      if (diffScope === "branch" && requestedBase && sc.disabledReason && !sc.resolvedBase) {
        try {
          const legacyBase = await callGitStatus(ctx, mako, { base: requestedBase, fresh });
          sc = {
            root: legacyBase.root || "",
            branch: legacyBase.branch || "",
            diffScope: "branch",
            resolvedBase: requestedBase,
            files: Array.isArray(legacyBase.files) ? legacyBase.files : [],
          };
        } catch {
          // Keep the original scoped response if legacy base status also fails.
        }
      }
      s.scoped = sc;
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
    const headHash = (s.history && s.history.current) || "";
    const forgeKey = `${s.status.root}\0${branch}\0${headHash}\0${s.status.ahead}\0${s.status.behind}`;
    const ttl = forgePollTTL(s, ctx);
    const now = Date.now();
    const force = Boolean(s.forgeForce);
    forcedForge = force;
    const shouldFetch = force || forgeKey !== s.forgeKey || !s.forgeAt || (now - s.forgeAt) >= ttl;
    if (shouldFetch) {
      s.forgeForce = false;
      const askedAt = Date.now();
      followups.push(
        callForge(ctx, mako, { branch })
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
              prState: res.prState || "",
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
              runNumber: Number(res.runNumber) || 0,
              // runId is exact past 32 bits, as GitHub's run IDs are.
              runId: Number(res.runId) || Number(res.runNumber) || 0,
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
    followups.push(loadForge(s, ctx, mako));
  }
  if (s.commit && s.commit.hash && !s.commit.info && !s.commit.err) {
    followups.push(loadCommitDetail(s, ctx, mako, s.commit.hash));
  }
  if (diffScope === "commits" && s.scopeCommitHash && (!s.scopeCommit || s.scopeCommit.hash !== s.scopeCommitHash || (!s.scopeCommit.info && !s.scopeCommit.err))) {
    followups.push(loadScopeCommitDetail(s, ctx, mako, s.scopeCommitHash));
  }

  if (followups.length > 0) {
    await Promise.all(followups);
  }
  recordPendingBranchChecks(s, ctx);

  // Link the pull request's Auto-fix record, and send a fix when it is on and
  // a check failed or a review comment came. A forced refresh reads the pull
  // request's checks and comments again too.
  // Of the branch's other pull requests, each keeps its own Auto-fix
  // record: those on are looked at too, though the panel shows another.
  if (s.forge && s.forge.hasPr && Number(s.forge.prNumber) > 0 && autoFixAvailable(ctx)) {
    const prNumber = Number(s.forge.prNumber);
    const af = await loadAutoFixState(s, ctx, mako, prNumber, {
      applyDefault: isPrOpen(s.forge.prState) && prNumber === s.forge.primaryNumber,
    });
    if (af && af.enabled) {
      await evaluateAutoFix(s, ctx, mako, { manual: false, fresh: forcedForge });
    }
    await evaluateOtherPRs(s, ctx, mako, { fresh: forcedForge });
  } else {
    s.autofix = null;
  }
}

export async function loadCommitDetail(
  s: PanelState,
  ctx: ScopeContext,
  mako: Mako,
  hash: string,
): Promise<void> {
  const h = String(hash || "");
  if (!h) {
    s.commit = { hash: "", info: null, loading: false, err: "" };
    return;
  }
  s.commit = { hash: h, info: null, loading: true, err: "" };
  try {
    const info = await callGitShowCommit(ctx, mako, { hash: h });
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
  mako: Mako,
  hash: string,
): Promise<void> {
  const h = String(hash || "");
  if (!h) {
    s.scopeCommit = { hash: "", info: null, loading: false, err: "" };
    return;
  }
  s.scopeCommit = { hash: h, info: null, loading: true, err: "" };
  try {
    const info = await callGitShowCommit(ctx, mako, { hash: h });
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

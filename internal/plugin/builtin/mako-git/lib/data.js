// Data loading for mako-git: watches the folder's worktree, loads status,
// history (fingerprint-deduplicated), forge branch status, and selected commit
// details in parallel while preserving previous view data on transient errors.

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
import { applyPRPick, attachStateSerializer, expireNote, normalizePRs, rememberLocale, resetForNewRepo } from "./state.js";

function callGit(ctx, mako, method, req) {
  if (ctx && ctx.git && typeof ctx.git[method] === "function") {
    return ctx.git[method](req || {});
  }
  return mako.git[method]({ target: { scope: ctx ? ctx.scopeKey : "" }, ...(req || {}) });
}

function callForge(ctx, mako, req) {
  if (ctx && ctx.forge && typeof ctx.forge.branchStatus === "function") {
    return ctx.forge.branchStatus(req || {});
  }
  return mako.forge.branchStatus({ target: { scope: ctx ? ctx.scopeKey : "" }, ...(req || {}) });
}

function errMsg(err) {
  return err && err.message ? String(err.message) : String(err || "");
}

// BRANCH_PENDING_POLL_SECONDS is how often the host reloads while any check
// or run of a branch is pending (matching the host's minimum refresh cadence).
export const BRANCH_PENDING_POLL_SECONDS = 15;
const PENDING_BRANCH_SEEN_MS = 2 * 60_000;
const pendingBranchScopes = new Map();

export function hasPendingBranchChecks(s) {
  const f = s && s.forge;
  if (!f) return false;
  return Boolean(
    f.runsState === "running"
    || f.runsState === "pending"
    || f.prChecks === "pending"
    || (Array.isArray(f.prs) && f.prs.some((p) => p && p.checks === "pending")),
  );
}

export function anyPendingBranchChecks(scopeKey) {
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

function recordPendingBranchChecks(s, ctx) {
  const key = (ctx && ctx.scopeKey) || "";
  if (!key) return;
  if (hasPendingBranchChecks(s)) {
    pendingBranchScopes.set(key, Date.now());
  } else {
    pendingBranchScopes.delete(key);
  }
}

export function forgePollTTL(s, ctx) {
  const runsActive = hasPendingBranchChecks(s);
  // While Auto-fix polls, each load reads the branch again: the time is
  // a little shorter than the polling, and taken before the read.
  const autoFixActive = Boolean(
    (s && s.autofix && s.autofix.enabled)
    || (s && s.forge && hasEnabledAutoFixForPRs(ctx, s.forge.prs)),
  );
  return runsActive ? 10_000 : (autoFixActive ? (POLL_SECONDS - 5) * 1000 : 60_000);
}

export async function loadPanel(s, ctx, mako) {
  attachStateSerializer(s);
  rememberLocale(s, ctx);
  expireNote(s);
  const light = Boolean(s.lightLoad) && Boolean(s.status) && !s.status.notRepo;
  s.lightLoad = false;
  if (light) {
    const asked = [loadForge(s, ctx, mako, true)];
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
    await callGit(ctx, mako, "watch", {});
  } catch {
    // Non-repo folders or unavailable watch should still surface status cleanly.
  }

  const requestedBase = s.base || "";
  const knownFingerprint = s.fingerprint || "";
  // Refreshed by hand, the work tree is read anew, not as last read.
  const fresh = Boolean(s.statusFresh);
  s.statusFresh = false;

  const [statusRes, historyRes] = await Promise.allSettled([
    callGit(ctx, mako, "status", fresh ? { base: requestedBase, fresh: true } : { base: requestedBase }),
    callGit(ctx, mako, "history", { max: 500, known: knownFingerprint }),
  ]);

  let effectiveHistoryRes = historyRes;
  if (statusRes.status === "fulfilled") {
    let st = statusRes.value || {};
    const nextRoot = st.root || "";
    const repoChanged = Boolean(nextRoot && s.root && nextRoot !== s.root);
    if (repoChanged) {
      resetForNewRepo(s, nextRoot);
      // Discard status/history queried with the previous repo's base/fingerprint
      // and re-fetch cleanly for the new repository.
      const [nextStatusRes, nextHistoryRes] = await Promise.allSettled([
        requestedBase ? callGit(ctx, mako, "status", { base: "" }) : Promise.resolve(st),
        callGit(ctx, mako, "history", { max: 500, known: "" }),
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
    s.status = {
      root: resolvedRoot,
      node: st.node || (ctx ? ctx.node : "") || "",
      branch: st.branch || "",
      notRepo: Boolean(st.notRepo),
      files: Array.isArray(st.files) ? st.files : [],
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
      const present = new Set(s.status.files.map((f) => f.path));
      const nextSkip = {};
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

  // Fetch forge PR/CI status (throttled) and selected commit details in parallel.
  const followups = [];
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
          .catch((err) => {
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

  if (followups.length > 0) {
    await Promise.all(followups);
  }
  recordPendingBranchChecks(s, ctx);

  // Link the pull request's Auto-fix record, and send a fix when it is on and
  // a check failed or a review comment came. A forced refresh reads the pull
  // request's checks and comments again too.
  // Of the branch's other pull requests, each keeps its own Auto-fix
  // record: those on are looked at too, though the panel shows another.
  if (s.forge && s.forge.hasPr && s.forge.prNumber > 0 && autoFixAvailable(ctx)) {
    const af = await loadAutoFixState(s, ctx, mako, s.forge.prNumber, {
      applyDefault: isPrOpen(s.forge.prState) && s.forge.prNumber === s.forge.primaryNumber,
    });
    if (af && af.enabled) {
      await evaluateAutoFix(s, ctx, mako, { manual: false, fresh: forcedForge });
    }
    await evaluateOtherPRs(s, ctx, mako, { fresh: forcedForge });
  } else {
    s.autofix = null;
  }
}

export async function loadCommitDetail(s, ctx, mako, hash) {
  const h = String(hash || "");
  if (!h) {
    s.commit = { hash: "", info: null, loading: false, err: "" };
    return;
  }
  s.commit = { hash: h, info: null, loading: true, err: "" };
  try {
    const info = await callGit(ctx, mako, "showCommit", { hash: h });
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

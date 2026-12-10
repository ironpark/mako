// Shared helpers for panel gesture actions and git job execution.

import type { DiffScope as HostDiffScope, GestureContext } from "@mako/plugin";
import type {
  GitAuthRetry,
  GitFile,
  GitServiceRunRequest,
  PanelState,
  PendingJobMeta,
  ScopeContext,
  Translator,
} from "../types.js";
import { type PanelRuntime, effectiveTurnSession } from "../data.js";
import { clearNote, isRepo, rememberLocale, setBusy, setNote } from "../state.js";

export function errMsg(err: unknown): string {
  if (err && typeof err === "object" && "message" in err && (err as { message?: unknown }).message) {
    return String((err as { message?: unknown }).message);
  }
  return String(err || "");
}

export function repoLocation(s: PanelState, ctx: ScopeContext | null | undefined): { node: string; folder: string; repo: string } {
  const node = (s.status && s.status.node) || (ctx && ctx.node) || "";
  const folder = (ctx && ctx.folder) || (s.status && s.status.root) || "";
  const repo = (s.status && s.status.root) || folder;
  return { node, folder, repo };
}

export function isTruthyCheck(val: unknown): boolean {
  return val === "on" || val === true || val === "true";
}

export function isHTTPSAuthError(msg: string | null | undefined): boolean {
  const s = String(msg || "").toLowerCase();
  if (!s) return false;
  return [
    "could not read username",
    "could not read password",
    "terminal prompts disabled",
    "authentication failed",
    "invalid username or password",
    "invalid username or token",
    "credentials rejected",
    "logon failed",
    "returned error: 401",
    "returned error: 403",
    "http 401",
    "http 403",
    "http basic: access denied",
  ].some((needle) => s.includes(needle));
}

interface RefUpdate {
  range: string;
  from: string;
  to: string;
}

// refUpdates are the refs git says a push or fetch moved, as
// "   f3164b37..94c34e3d  main -> main".
function refUpdates(output: string | null | undefined): RefUpdate[] {
  const out: RefUpdate[] = [];
  for (const line of String(output || "").split(/\r?\n/)) {
    const m = /^\s*[+*=!-]?\s*(\S+\.\.\.?\S+|\[[a-z ]+\])\s+(\S+)\s+->\s+(\S+)/.exec(line);
    if (m) out.push({ range: m[1], from: m[2], to: m[3] });
  }
  return out;
}

// shortRange is a "a..b" range with its hashes cut to seven.
function shortRange(range: string): string {
  return String(range).replace(/\b[0-9a-f]{8,40}\b/g, (h) => h.slice(0, 7));
}

// syncSummary is a push's or pull's output said in a line, or "" for
// what is said as git said it.
export function syncSummary(
  op: string,
  output: string | null | undefined,
  upstream: string | null | undefined,
  t: Translator,
): string {
  const text = String(output || "");
  if (op === "push") {
    if (/Everything up-to-date/i.test(text)) return t("Nothing to push.");
    const ups = refUpdates(text);
    if (ups.length === 0) return "";
    const u = ups[0];
    const [remote, ...rest] = String(upstream || "").split("/");
    const to = remote && rest.join("/") === u.to ? `${remote}/${u.to}` : u.to;
    const what = u.range.startsWith("[") ? t("new branch") : shortRange(u.range);
    return `${t("Pushed {from} → {to}", { from: u.from, to })} · ${what}`;
  }
  if (op === "pull") {
    if (/Already up.to.date/i.test(text)) return t("Already up to date.");
    const updating = /Updating\s+(\S+)/.exec(text);
    if (!updating) return "";
    const changed = /\d+ files? changed[^\n]*/.exec(text);
    return [t("Pulled {range}", { range: shortRange(updating[1]) }), changed ? changed[0].trim() : ""].filter(Boolean).join(" · ");
  }
  return "";
}

export function isRemoteSyncOp(op: string): op is GitAuthRetry["op"] {
  return op === "fetch" || op === "pull" || op === "push" || op === "pull-request";
}

export function busyLabelForOp(t: Translator, op: string): string {
  switch (op) {
    case "fetch":
      return t("Fetching…");
    case "pull":
      return t("Pulling…");
    case "push":
      return t("Pushing…");
    case "pull-request":
      return t("Opening a pull request…");
    default:
      return t("Loading…");
  }
}

export function activeScopeFiles(s: PanelState): GitFile[] {
  const scope = s.diffScope || "uncommitted";
  if (scope === "latest-turn" || scope === "branch") {
    return (s.scoped && Array.isArray(s.scoped.files)) ? s.scoped.files : [];
  }
  if (scope === "commits") {
    return (s.scopeCommit && s.scopeCommit.info && Array.isArray(s.scopeCommit.info.files))
      ? s.scopeCommit.info.files
      : [];
  }
  return (s.status && s.status.files) || [];
}

export function findChangedFile(s: PanelState, path: string | null | undefined): GitFile | null {
  const files = activeScopeFiles(s);
  return files.find((f) => f.path === path) || null;
}

export function findCommitFile(s: PanelState, path: string | null | undefined): GitFile | null {
  const files = (s.commit && s.commit.info && s.commit.info.files) || [];
  return files.find((f) => f.path === path) || null;
}

export function diffScopePayload(s: PanelState, ctx: ScopeContext): {
  diffScope: HostDiffScope;
  commit: string;
  base: string;
  checkpoint: string;
  sessionId: string;
} {
  const scope = s.diffScope || "uncommitted";
  if (scope === "latest-turn") {
    const sid = effectiveTurnSession(s, ctx);
    return {
      diffScope: "latest-turn",
      commit: "",
      base: "",
      // Keep symbolic session requests symbolic so a failed capture on the
      // current turn never falls back to a cached SHA from a prior turn.
      checkpoint: sid ? "" : ((s.scoped && s.scoped.checkpoint) || ""),
      sessionId: sid,
    };
  }
  if (scope === "commits") {
    return {
      diffScope: "commit",
      commit: s.scopeCommitHash || "",
      base: "",
      checkpoint: "",
      sessionId: "",
    };
  }
  if (scope === "branch") {
    return {
      diffScope: "branch",
      commit: "",
      base: (s.scoped && s.scoped.resolvedBase) || s.base || "auto",
      checkpoint: "",
      sessionId: "",
    };
  }
  return {
    diffScope: "uncommitted",
    commit: "",
    base: "",
    checkpoint: "",
    sessionId: "",
  };
}

export async function openWorkingDiff(s: PanelState, ctx: GestureContext, file: GitFile | null, preview: boolean): Promise<void> {
  if (!file) return;
  const loc = repoLocation(s, ctx);
  const sp = diffScopePayload(s, ctx);
  await ctx.window.openDiff({
    node: loc.node,
    folder: loc.folder,
    repo: loc.repo,
    path: file.path || "",
    from: file.from || "",
    status: file.status,
    added: Number(file.added) || 0,
    removed: Number(file.removed) || 0,
    binary: Boolean(file.binary),
    commit: sp.commit,
    base: sp.base,
    diffScope: sp.diffScope,
    checkpoint: sp.checkpoint,
    sessionId: sp.sessionId,
    preview: Boolean(preview),
  });
}

export type GitRunner = (
  s: PanelState,
  ctx: GestureContext,
  req: GitServiceRunRequest,
  label: string,
  meta?: PendingJobMeta,
) => Promise<void>;

export function createGitRunner(runtime: PanelRuntime): GitRunner {
  return async function runGit(
    s: PanelState,
    ctx: GestureContext,
    req: GitServiceRunRequest,
    label: string,
    meta: PendingJobMeta = {},
  ): Promise<void> {
    if (!isRepo(s) || s.busy) return;
    rememberLocale(s, ctx);
    setBusy(s, label);
    clearNote(s);
    try {
      const res = await ctx.git.run({ ...req, tag: req.op });
      const job = res.jobId;
      if (!job) throw new Error("Missing Git job ID");
      runtime.jobs.track(s, job, { op: req.op, ...meta });
    } catch (err) {
      setBusy(s, "");
      setNote(s, errMsg(err), true);
    }
  };
}

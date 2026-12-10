// Pure policy, trust, check/comment filtering, and session/agent selection for PR Auto-fix.

import type {
  AgentProfile,
  ForgeCheck,
  ForgeComment,
  ScopeContext,
} from "../types.js";
import type {
  ActionableComment,
  ActionableComments,
  AgentChoice,
  AutoFixContext,
  AutoFixRec,
  AutoFixRuntimePhase,
  AutoFixSession,
  CommentTrust,
  Ctx,
  ExternalPrOptions,
  FallbackAgent,
  IdleCi,
  PrAuthorInfo,
  SelectSessionOptions,
  SessionPick,
  TargetSession,
} from "./types.js";
import {
  AUTO_BACKOFF_MS,
  FREE_AUTO_RUNS,
  MAX_AUTO_BACKOFF_MS,
  MAX_AUTO_RUNS,
  MAX_FORGE_BACKOFF_MS,
  MAX_HANDLED_COMMENTS,
  MIN_CI_COOLDOWN_MS,
  REPLY_MARKER,
  STORAGE_PREFIX,
} from "./types.js";

const FAILED_CONCLUSIONS = new Set<string>([
  "failure",
  "timed_out",
  "startup_failure",
  "action_required",
  "error",
]);

// The authors whose comments start a fix: the repository's own people, as
// GitHub tells them. Anyone else's do only when the user opts in.
const TRUSTED_ASSOCIATIONS = new Set<string>(["OWNER", "MEMBER", "COLLABORATOR"]);

// Bots whose comments are not review feedback, for forges that do not say
// who is a bot. GitHub's GraphQL API names a bot without the "[bot]" suffix
// its REST API adds, so both forms are known. Claude's own bot is listened
// to, as Claude Code does.
const BOT_LOGINS = new Set<string>([
  "github-actions",
  "dependabot",
  "renovate",
  "codecov",
  "vercel",
  "netlify",
  "sonarcloud",
  "changeset-bot",
  "coderabbitai",
  "copilot-pull-request-reviewer",
  "gemini-code-assist",
]);
const TRUSTED_BOTS = new Set<string>(["claude"]);

export function recordKey(scopeKey: string | null | undefined, prNumber: number | null | undefined): string {
  return `${scopeKey || ""}|${Number(prNumber) || 0}`;
}

export function repoPrKey(root: string | null | undefined, prNumber: number | null | undefined): string {
  const r = normalizePath(root);
  const n = Number(prNumber) || 0;
  return r && n > 0 ? `repo:${r}|${n}` : "";
}

export function isLocalScopeKey(scopeKey: string | null | undefined): boolean {
  return String(scopeKey || "").startsWith("folder:local/");
}

export function storageKey(prNumber: number | null | undefined): string {
  return `${STORAGE_PREFIX}${Number(prNumber) || 0}`;
}

export function runtimeKey(ctx: Ctx): string {
  const scopeKey = (ctx && ctx.scopeKey) || "";
  const tab = ctx && ctx.tab && ctx.tab.key ? String(ctx.tab.key) : "";
  return tab ? `${scopeKey}#${tab}` : scopeKey;
}

// autoFixAvailable says Auto-fix can work for the panel's folder: one of
// this node's, whose sessions it lists and sends to.
export function autoFixAvailable(ctx: Pick<AutoFixContext, "node"> | null | undefined): boolean {
  const node = String((ctx && ctx.node) || "");
  return node === "" || node === "local";
}

export function expectedLocalBranch(rec: Pick<AutoFixRec, "localBranch" | "branch"> | null | undefined): string {
  return String((rec && (rec.localBranch || rec.branch)) || "");
}

// isBackgroundReady says rec carries enough folder, node, branch, and PR
// metadata for the daemon to keep watching it with no open Git panel. Records
// saved by older versions without these fields stay panel-driven until opened.
// Records turned on by autofix_default wait until authorship is confirmed
// against a non-empty forge viewer before arming background.json.
export function isBackgroundReady(rec: AutoFixRec | null | undefined): boolean {
  if (!rec || !rec.enabled) return false;
  if (rec.autoEnabled && !rec.authorVerified) return false;
  if (!(Number(rec.prNumber) > 0)) return false;
  if (!rec.scopeKey || !isLocalScopeKey(rec.scopeKey)) return false;
  if (!rec.root || !expectedLocalBranch(rec)) return false;
  return autoFixAvailable({ node: rec.node });
}

export function forgeBackoffMs(count: number, baseMs: number, limited = false): number {
  const base = limited ? baseMs * 2 : baseMs;
  return Math.min(base * 2 ** Math.max(0, count - 1), MAX_FORGE_BACKOFF_MS);
}

export function isPrOpen(state: string | null | undefined): boolean {
  const s = String(state || "").toUpperCase();
  return s === "OPEN" || s === "DRAFT" || s === "";
}

// isExternalOrNonAuthorPr reports whether prInfo describes a fork PR, an
// external contributor's PR, or a PR not confirmed to be authored by the local
// forge account. By default (requireViewer !== false), an empty viewer or
// missing author fails closed so unattended or default-enabled Auto-fix never
// runs without verified ownership.
export function isExternalOrNonAuthorPr(prInfo: PrAuthorInfo | null | undefined, viewer: string = "", opts: ExternalPrOptions = {}): boolean {
  const requireViewer = !(opts && opts.requireViewer === false);
  if (!prInfo) return requireViewer;
  if (prInfo.fork || prInfo.prFork) return true;
  const assoc = String(prInfo.association || prInfo.prAssociation || "").trim().toUpperCase();
  if (assoc && !TRUSTED_ASSOCIATIONS.has(assoc)) return true;
  const author = String(prInfo.author || prInfo.prAuthor || "").trim().toLowerCase();
  const me = String(viewer || "").trim().toLowerCase();
  if (requireViewer) {
    return !(me !== "" && author !== "" && author === me);
  }
  if (author && me && author !== me) return true;
  return false;
}

function hashStr(str: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h.toString(16);
}

export function normalizePath(p: string | null | undefined): string {
  return String(p || "").replace(/\\/g, "/").replace(/\/+$/, "");
}

export function isFailedConclusion(conclusion: string | null | undefined): boolean {
  return FAILED_CONCLUSIONS.has(String(conclusion || "").toLowerCase());
}

function checkDone(c: ForgeCheck | null | undefined): boolean {
  const status = String((c && c.status) || "").toLowerCase();
  return status === "" || status === "completed";
}

export function findFailedChecks(checkItems: readonly ForgeCheck[] | null | undefined): ForgeCheck[] {
  return (checkItems || []).filter((c) => checkDone(c) && isFailedConclusion(c.conclusion));
}

export function hasPendingChecks(checkItems: readonly ForgeCheck[] | null | undefined): boolean {
  return (checkItems || []).some((c) => !checkDone(c));
}

// computeCiKey names one failure of one commit: the same checks failing again
// on a re-run of the same commit are not fixed twice.
export function computeCiKey(headOid: string | null | undefined, failedChecks: readonly ForgeCheck[] | null | undefined): string {
  const names = (failedChecks || [])
    .map((c) => `${c.workflow || ""}/${c.name || ""}:${c.conclusion || ""}`)
    .sort();
  return `${headOid || ""}|${names.join(",")}`;
}

function botOf(login: string | null | undefined, bot: boolean | null | undefined): { name: string; known: boolean; isBot: boolean } {
  const l = String(login || "").trim().toLowerCase();
  const suffixed = l.endsWith("[bot]");
  const name = suffixed ? l.slice(0, -5) : l;
  const known = Boolean(bot) || suffixed;
  return { name, known, isBot: known || BOT_LOGINS.has(name) };
}

// isBotAuthor says the author is a bot whose comments are not review
// feedback: the forge's bot flag, the "[bot]" suffix, or a known bot's name.
// Claude's bot, when the forge says it is one, is not.
export function isBotAuthor(login: string | null | undefined, bot: boolean | null | undefined = false): boolean {
  const b = botOf(login, bot);
  if (!b.isBot) return false;
  return !(b.known && TRUSTED_BOTS.has(b.name));
}

// isTrustedAuthor says a comment's author may start a fix: an owner, member,
// or collaborator of the repository, or Claude's bot; the user's own
// comments only with ownComments, and anyone else's only with anyAuthor.
export function isTrustedAuthor(c: ForgeComment | null | undefined, trust: CommentTrust = {}): boolean {
  if (!c) return false;
  const login = String((c && c.author) || "").trim().toLowerCase();
  if (!login) return false;
  const viewer = String(trust.viewer || "").trim().toLowerCase();
  if (viewer && login === viewer) return Boolean(trust.ownComments);
  const b = botOf(c.author, c.bot);
  if (b.isBot) return b.known && TRUSTED_BOTS.has(b.name);
  if (trust.anyAuthor) return true;
  return TRUSTED_ASSOCIATIONS.has(String(c.association || "").toUpperCase());
}

// isActionableReviewComment tells review feedback from noise: line comments,
// change requests, review summaries, and conversation comments of people the
// repository trusts, but not approvals, bots, deleted accounts, or the
// agent's own replies.
export function isActionableReviewComment(c: ForgeComment | null | undefined, trust: CommentTrust = {}): boolean {
  if (!c) return false;
  const body = String(c.body || "").trim();
  if (body.endsWith(REPLY_MARKER)) return false;
  const review = String(c.review || "").toUpperCase();
  const feedback = review === "CHANGES_REQUESTED"
    || (body !== "" && (String(c.path || "").trim() !== "" || review === "COMMENTED" || review === ""));
  return feedback && isTrustedAuthor(c, trust);
}

// commentFingerprint names a comment for handledCommentKeys. Its line is
// left out: GitHub sets an outdated comment's line to 0 after a push, and
// Gitea's diff position moves with each push, so that a comment handled
// already would come back as new.
export function commentFingerprint(c: ForgeComment): string {
  const raw = [
    c.author || "",
    c.time || "",
    c.review || "",
    c.path || "",
    String(c.body || "").trim(),
  ].join("\0");
  return `c-${hashStr(raw)}`;
}

export function findActionableComments(
  comments: readonly ForgeComment[] | null | undefined,
  handledKeys: readonly string[] | null | undefined = [],
  trust: CommentTrust = {},
): ActionableComments {
  const handled = new Set<string>(Array.isArray(handledKeys) ? handledKeys : []);
  const all: ActionableComment[] = [];
  const unhandled: ActionableComment[] = [];
  for (const c of comments || []) {
    if (!isActionableReviewComment(c, trust)) continue;
    const entry: ActionableComment = { ...c, _fp: commentFingerprint(c) };
    all.push(entry);
    if (!handled.has(entry._fp)) unhandled.push(entry);
  }
  return { all, unhandled };
}

export function sessionAlive(sess: AutoFixSession | null | undefined): sess is AutoFixSession {
  const state = String((sess && sess.state) || "").toLowerCase();
  return state === "running" || state === "starting";
}

export function sessionBusy(sess: AutoFixSession | null | undefined): boolean {
  if (!sessionAlive(sess)) return false;
  const status = String(sess.status || "").toLowerCase();
  return status === "working" || status === "waiting";
}

// selectTargetSession picks the agent session in the pull request's folder to
// send a fix to: the one Auto-fix used before, then the panel's own, then the
// most recently active. A busy session is not interrupted: with no idle one,
// it answers { session: null, busy: true } and the fix waits, unless force
// (Fix now) sends it to the first anyway, for the agent to read when free.
export function selectTargetSession(
  sessions: readonly (AutoFixSession | null | undefined)[] | null | undefined,
  folder: string | null | undefined,
  root: string | null | undefined,
  ctxSessionId: string | null | undefined,
  prevSessionId: string | null | undefined,
  force: boolean = false,
  opts: SelectSessionOptions = {},
): SessionPick {
  const allowYolo = Boolean(opts && opts.allowYolo);
  const wantBranch = String((opts && opts.branch) || "");
  const targets = new Set([normalizePath(folder), normalizePath(root)].filter(Boolean));
  let skippedYolo = false;
  const candidates = (sessions || []).filter((sess): sess is TargetSession => {
    if (!sess || !sess.id || !sessionAlive(sess)) return false;
    const agent = String(sess.agent || "").toLowerCase();
    if (!agent || agent === "shell") return false;
    if (!targets.has(normalizePath(sess.project))) return false;
    if (wantBranch && sess.branch && String(sess.branch) !== wantBranch) return false;
    if (sess.yolo && !allowYolo) {
      skippedYolo = true;
      return false;
    }
    return true;
  });
  if (candidates.length === 0) return { session: null, busy: false, skippedYolo };
  const rank = (x: TargetSession): number => (prevSessionId && x.id === prevSessionId ? 2 : 0) + (ctxSessionId && x.id === ctxSessionId ? 1 : 0);
  candidates.sort((a, b) => rank(b) - rank(a) || (Number(b.lastActivityAt) || 0) - (Number(a.lastActivityAt) || 0));
  const idle = candidates.find((x) => !sessionBusy(x));
  if (idle) return { session: idle, busy: false, skippedYolo };
  if (force) return { session: candidates[0], busy: true, skippedYolo };
  return { session: null, busy: true, skippedYolo, waitingSessionIds: candidates.map((c) => c.id) };
}

export function parsePreferredAgent(pref: string | null | undefined): AgentChoice {
  const raw = String(pref || "").trim();
  if (!raw || raw === "auto") return { agent: "", profile: "" };
  const idx = raw.indexOf("|");
  if (idx < 0) return { agent: raw, profile: "" };
  return { agent: raw.slice(0, idx), profile: raw.slice(idx + 1) };
}

export function formatAgentChoice(agent: string | null | undefined, profile?: string | null): string {
  return profile ? `${agent}|${profile}` : String(agent || "");
}

export function selectFallbackAgent(
  agents: readonly (AgentProfile | null | undefined)[] | null | undefined,
  preferredAgent?: string | null,
): FallbackAgent | null {
  const list = (Array.isArray(agents) ? agents : []).filter(
    (a): a is FallbackAgent => Boolean(a && a.agent && a.agent !== "shell"),
  );
  if (list.length === 0) return null;
  const installed = list.filter((a) => a.installed !== false);
  const pool = installed.length > 0 ? installed : list;

  const pref = parsePreferredAgent(preferredAgent);
  if (pref.agent) {
    const exact = pool.find((a) => a.agent === pref.agent && String(a.profile || "") === pref.profile);
    if (exact) return exact;
    const byAgent = pool.find((a) => a.agent === pref.agent);
    if (byAgent) return byAgent;
  }
  for (const name of ["claude", "codex", "agy"]) {
    const def = pool.find((a) => a.agent === name && !a.profile) || pool.find((a) => a.agent === name);
    if (def) return def;
  }
  return pool[0];
}

export async function listAvailableAgents(mako: Pick<ScopeContext, "agents">): Promise<AgentProfile[]> {
  try {
    return await mako.agents.list();
  } catch {
    // No agents to list: no new session can start.
  }
  return [];
}

export function errMsg(err: unknown): string {
  const e = err as { message?: unknown } | null | undefined;
  return e && e.message ? String(e.message) : String(err || "");
}

export function sameCommit(a: string | null | undefined, b: string | null | undefined): boolean {
  const x = String(a || "");
  const y = String(b || "");
  return x !== "" && y !== "" && (x.startsWith(y) || y.startsWith(x));
}

// cooldownMs is how long an automatic fix waits after the last one.
export function cooldownMs(rec: AutoFixRec, wantCi: boolean): number {
  const extra = rec.autoRuns - FREE_AUTO_RUNS;
  const backoff = extra >= 0 ? Math.min(AUTO_BACKOFF_MS * 2 ** extra, MAX_AUTO_BACKOFF_MS) : 0;
  return Math.max(wantCi ? MIN_CI_COOLDOWN_MS : 0, backoff);
}

export function mergeKeys(keys: readonly string[] | null | undefined, comments: readonly (ActionableComment | null | undefined)[] | null | undefined): string[] {
  const merged = new Set<string>(keys || []);
  for (const c of comments || []) {
    if (c && c._fp) merged.add(c._fp);
  }
  return [...merged].slice(-MAX_HANDLED_COMMENTS);
}

// idlePhase is what an enabled record shows with nothing to send.
export function idlePhase(rec: AutoFixRec, ci: IdleCi | null): AutoFixRuntimePhase {
  if (!rec.enabled) return "off";
  if (rec.autoRuns >= MAX_AUTO_RUNS) {
    rec.pauseReason = "runs";
    return "paused";
  }
  if (ci && ci.pendingCi) return "waiting_ci";
  if (rec.attempts >= rec.maxAttempts && (!ci || ci.failed || rec.phase === "paused")) {
    rec.pauseReason = "ci";
    return "paused";
  }
  return "watching";
}

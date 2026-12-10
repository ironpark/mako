// Forge metadata, view labels, status/check presentation, run grouping, and agent prompts.

import type {
  ForgeCheck,
  ForgeComment,
  ForgeFilter,
  ForgeItem,
  ForgeKind,
  ForgeServiceViewResponse,
  PanelState,
  PanelView,
  Tone,
  Translator,
} from "../types.js";
import { tailUtf8, utf8Length } from "../autofix/prompt.js";
import { shortHash } from "../i18n.js";
import { MAX_PROMPT_BYTES, fitPrompt } from "../review.js";
import { truncateRunes } from "../state.js";

// The panel's tabs, in order; those of the forge list a kind of item.
export const VIEWS: readonly PanelView[] = ["changes", "history", "issues", "prs", "actions", "releases"];
export const FORGE_KINDS: Partial<Record<PanelView, ForgeKind>> = { prs: "pr", issues: "issue", actions: "run", releases: "release" };
export const KIND_VIEWS: Record<ForgeKind, PanelView> = { pr: "prs", issue: "issues", run: "actions", release: "releases" };
export const FILTERS: readonly ForgeFilter[] = ["open", "closed", "all"];

// A list or an item is read again once it is this old, and while the panel
// shows the forge it loads at least every FORGE_POLL_SECONDS.
export const FORGE_POLL_SECONDS = 30;
// REVALIDATE_SECONDS is how soon the timed load after a click that showed
// the forge as last read comes: the host's soonest.
export const REVALIDATE_SECONDS = 15;

// How much of what the forge wrote the panel shows.
const MAX_BODY_RUNES = 16_000;
const MAX_COMMENT_RUNES = 4_000;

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

export function isPanelView(v: string): v is PanelView {
  return (VIEWS as readonly string[]).includes(v);
}

export function isForgeKind(v: string): v is ForgeKind {
  return v === "pr" || v === "issue" || v === "run" || v === "release";
}

export function isForgeFilter(v: string): v is ForgeFilter {
  return (FILTERS as readonly string[]).includes(v);
}

// itemNumber reads a number the forge or an argument gives: a whole number
// at least 0, or -1.
export function itemNumber(v: unknown): number {
  const n = Number(v);
  return Number.isFinite(n) && n >= 0 && n === Math.trunc(n) ? n : -1;
}

export function errMsg(err: unknown): string {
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

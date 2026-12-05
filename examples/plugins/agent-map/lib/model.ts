// Agent Map data model: what a session is doing, how sessions group into
// machines and projects, and the status history the timeline is drawn from.
// Nothing here touches the Host API or the UI.

import type { MeshProject, Node as MeshNode, Session, Tone } from "@mako/plugin";

export type ViewMode = "map" | "board" | "timeline" | "table";
export type Facet = "active" | "attention" | "working" | "idle" | "saved" | "all";
/** What a session asks of its user right now, most urgent first. */
export type Phase = "attention" | "working" | "idle" | "saved";

export const VIEWS: readonly ViewMode[] = ["map", "board", "timeline", "table"];
export const FACETS: readonly Facet[] = ["active", "attention", "working", "idle", "saved", "all"];
export const PHASES: readonly Phase[] = ["attention", "working", "idle", "saved"];
/** Timeline windows, in hours. */
export const WINDOWS: readonly number[] = [1, 6, 24];

export interface MergedSession extends Session {
  id: string;
}

export interface NodePosition {
  x: number;
  y: number;
}

export interface RecordedMessage {
  from: string;
  to: string;
  text: string;
  at: number;
}

/** A status a session took at a time: the timeline's raw material. */
export interface Transition {
  /** Session ID. */
  s: string;
  /** Status token: a SessionStatus, "ended", or "untracked". */
  st: string;
  /** Unix milliseconds. */
  t: number;
}

export interface ProjectGroup {
  /** The raw folder path, the group's identity. */
  path: string;
  name: string;
  sessions: MergedSession[];
  running: number;
  working: number;
  attention: number;
}

export interface MachineGroup {
  id: string;
  keyId: string;
  name: string;
  os: string;
  arch: string;
  link: string;
  self: boolean;
  trusted: boolean;
  projects: MeshProject[];
  sessions: MergedSession[];
}

export interface StatusSpan {
  session: string;
  status: string;
  start: number;
  end: number;
}

// ---------------------------------------------------------------------------
// Text hygiene. Session, project and machine names come from other programs
// and other machines; every string a node carries is cleaned and cut to the
// UTF-8 byte budget the UI tree allows for it.
// ---------------------------------------------------------------------------

function utf8ByteLen(cp: number): number {
  if (cp <= 0x7f) return 1;
  if (cp <= 0x7ff) return 2;
  if (cp <= 0xffff) return 3;
  return 4;
}

const ZERO_WIDTH = /[\u200b-\u200d\ufeff]/g;
const CONTROL_KEEP_NEWLINES = /[\u0000-\u0008\u000b-\u001f\u007f-\u009f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069\u2028\u2029]/g;
const CONTROL = /[\u0000-\u001f\u007f-\u009f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069\u2028\u2029]/g;

/** Cleans typed text without collapsing the spaces a user is still typing. */
export function sanitizeInline(s: unknown): string {
  return String(s ?? "").replace(ZERO_WIDTH, "").replace(CONTROL_KEEP_NEWLINES, " ");
}

/** Cleans a display string and cuts it to maxBytes of UTF-8, ending in "…". */
export function sanitizeText(s: unknown, maxBytes?: number): string {
  const clean = String(s ?? "").replace(ZERO_WIDTH, "").replace(CONTROL, " ").replace(/\s+/g, " ").trim();
  if (!clean || maxBytes === undefined) return clean;
  if (maxBytes <= 0) return "";
  let total = 0;
  for (const ch of clean) total += utf8ByteLen(ch.codePointAt(0) ?? 0);
  if (total <= maxBytes) return clean;
  const ellipsis = maxBytes >= 3 ? "…" : "";
  const budget = maxBytes >= 3 ? maxBytes - 3 : maxBytes;
  let out = "";
  let used = 0;
  for (const ch of clean) {
    const b = utf8ByteLen(ch.codePointAt(0) ?? 0);
    if (used + b > budget) break;
    out += ch;
    used += b;
  }
  return out.trimEnd() + ellipsis;
}

/** A piece of a node key: keys may not hold "/" or "#". */
export function safeKeyPart(s: unknown, fallback: string): string {
  const clean = sanitizeText(s, 80).replace(/[/#]/g, "-");
  return clean || fallback;
}

/** A short stable name for a string of any length or alphabet (FNV-1a). */
export function stableHash(s: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return (h >>> 0).toString(36);
}

export function errorMessage(err: unknown, fallback: string): string {
  if (err instanceof Error && err.message) return err.message;
  if (err && typeof err === "object" && "message" in err) {
    const msg = (err as { message?: unknown }).message;
    if (msg) return String(msg);
  }
  return String(err || fallback);
}

export function errorCode(err: unknown): string {
  if (err && typeof err === "object" && "code" in err) return String((err as { code?: unknown }).code ?? "");
  return "";
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

/** Joins this node's sessions with the mesh's, the local copy winning. */
export function mergeSessions(localList: readonly Session[], meshList: readonly Session[]): MergedSession[] {
  const byId = new Map<string, MergedSession>();
  const ingest = (list: readonly Session[]): void => {
    for (const s of Array.isArray(list) ? list : []) {
      if (!s || !s.id) continue;
      const prev = byId.get(s.id);
      if (!prev) {
        byId.set(s.id, { ...s, id: s.id });
        continue;
      }
      byId.set(s.id, {
        ...prev,
        ...s,
        id: s.id,
        name: s.name || prev.name || "",
        agent: s.agent || prev.agent || "",
        project: s.project || prev.project || "",
        state: s.state || prev.state,
        status: s.status || prev.status,
        nodeId: s.nodeId || prev.nodeId || "",
        parentSessionId: s.parentSessionId || prev.parentSessionId || "",
        parentNodeId: s.parentNodeId || prev.parentNodeId || "",
        branch: s.branch || prev.branch || "",
        profile: s.profile || prev.profile || "",
        approvalTool: s.approvalTool || prev.approvalTool || "",
        yolo: Boolean(s.yolo || prev.yolo),
        sandbox: s.sandbox || prev.sandbox || "",
        startedAt: (Number(s.startedAt) > 0 ? Number(s.startedAt) : Number(prev.startedAt)) || 0,
        lastActivityAt: Math.max(Number(s.lastActivityAt) || 0, Number(prev.lastActivityAt) || 0),
      });
    }
  };
  ingest(meshList);
  ingest(localList);
  return [...byId.values()];
}

export function isRunning(s: Session): boolean {
  return s.state === "running" || s.state === "starting";
}

export function approvalTool(s: Session): string {
  return sanitizeText(s.approvalTool, 24);
}

/** The status a running session reports, with an approval counting as waiting. */
export function statusToken(s: Session): string {
  if (!isRunning(s)) return "ended";
  if (approvalTool(s) || s.status === "waiting") return "waiting";
  switch (s.status) {
    case "working":
    case "compacting":
    case "done":
    case "error":
      return s.status;
    default:
      return "idle";
  }
}

export function phaseOfStatus(status: string): Phase {
  switch (status) {
    case "ended":
      return "saved";
    case "waiting":
    case "error":
      return "attention";
    case "working":
    case "compacting":
      return "working";
    default:
      return "idle";
  }
}

export function phaseOf(s: Session): Phase {
  return phaseOfStatus(statusToken(s));
}

export function statusTone(status: string): Tone {
  switch (status) {
    case "waiting":
      return "warning";
    case "error":
      return "danger";
    case "working":
    case "compacting":
      return "accent";
    case "done":
      return "success";
    case "idle":
      return "muted";
    default:
      return "faint";
  }
}

export function sessionTone(s: Session): Tone {
  return statusTone(statusToken(s));
}

/** The live-status token a graph card pulses with. */
export function graphStatus(s: Session): string {
  const st = statusToken(s);
  return st === "ended" ? "stopped" : st;
}

const KNOWN_AGENT_ICONS = new Set(["agy", "claude", "codex", "omo", "omp", "opencode", "pi"]);

export function agentIcon(agent: string | undefined): string {
  const a = String(agent || "").trim().toLowerCase();
  if (KNOWN_AGENT_ICONS.has(a)) return `agent-${a}`;
  if (a === "shell" || a === "bash" || a === "zsh") return "square-terminal";
  return "bot";
}

export function osIcon(os: string | undefined): string {
  switch (String(os || "").toLowerCase()) {
    case "darwin":
      return "os-macos";
    case "linux":
      return "os-linux";
    case "windows":
      return "os-windows";
    default:
      return "server";
  }
}

export function sessionLabel(s: Session): string {
  const raw = sanitizeText(s.name, 60);
  if (raw) return raw;
  const agent = sanitizeText(s.agent || "agent", 24) || "agent";
  const tail = sanitizeText(String(s.id || "").slice(0, 6), 12);
  return sanitizeText(tail ? `${agent} · ${tail}` : agent, 60) || "agent";
}

export function agentLabel(s: Session): string {
  const agent = sanitizeText(s.agent, 24) || "agent";
  const profile = sanitizeText(s.profile, 24);
  return profile ? `${agent} · ${profile}` : agent;
}

export function matchesFacet(s: Session, facet: Facet): boolean {
  const phase = phaseOf(s);
  switch (facet) {
    case "all":
      return true;
    case "active":
      return phase !== "saved";
    default:
      return phase === facet;
  }
}

export function countFacets(sessions: readonly Session[]): Record<Facet, number> {
  const out: Record<Facet, number> = { active: 0, attention: 0, working: 0, idle: 0, saved: 0, all: sessions.length };
  for (const s of sessions) {
    const phase = phaseOf(s);
    out[phase] += 1;
    if (phase !== "saved") out.active += 1;
  }
  return out;
}

export function matchesQuery(s: Session, query: string, machineName: string): boolean {
  const q = String(query || "").trim().toLowerCase();
  if (!q) return true;
  const hay = [s.name, s.agent, s.profile, s.project, s.branch, s.id, s.approvalTool, s.nodeId, machineName, s.status, s.state]
    .map((v) => String(v || ""))
    .join(" ")
    .toLowerCase();
  return q.split(/\s+/).every((term) => hay.includes(term));
}

/** Most urgent first; within a phase, the longest in its status first. */
export function byUrgency(since: (s: MergedSession) => number): (a: MergedSession, b: MergedSession) => number {
  return (a, b) => {
    const pa = PHASES.indexOf(phaseOf(a));
    const pb = PHASES.indexOf(phaseOf(b));
    if (pa !== pb) return pa - pb;
    const sa = since(a) || Number.MAX_SAFE_INTEGER;
    const sb = since(b) || Number.MAX_SAFE_INTEGER;
    if (sa !== sb) return sa - sb;
    return sessionLabel(a).localeCompare(sessionLabel(b));
  };
}

// ---------------------------------------------------------------------------
// Projects and machines
// ---------------------------------------------------------------------------

function pathParts(folder: string): string[] {
  return String(folder || "").replace(/\\/g, "/").replace(/\/+$/, "").split("/").filter(Boolean);
}

/** Folder base names, two segments deep where two folders share a base. */
export function projectDisplayNames(folders: readonly string[]): Map<string, string> {
  const unique = [...new Set(folders)];
  const baseCount = new Map<string, number>();
  for (const f of unique) {
    const parts = pathParts(f);
    const base = parts[parts.length - 1] || "";
    baseCount.set(base, (baseCount.get(base) || 0) + 1);
  }
  const labels = new Map<string, string>();
  for (const f of unique) {
    const parts = pathParts(f);
    const base = parts[parts.length - 1] || "";
    const raw = (baseCount.get(base) || 0) > 1 ? parts.slice(-2).join("/") : base;
    labels.set(f, sanitizeText(raw, 64));
  }
  return labels;
}

export function groupByProject(sessions: readonly MergedSession[], noFolderLabel: string): ProjectGroup[] {
  const fallback = sanitizeText(noFolderLabel, 64) || "(No folder)";
  const names = projectDisplayNames(sessions.map((s) => s.project || ""));
  const map = new Map<string, ProjectGroup>();
  for (const s of sessions) {
    const path = s.project || "";
    let grp = map.get(path);
    if (!grp) {
      grp = { path, name: names.get(path) || sanitizeText(path, 64) || fallback, sessions: [], running: 0, working: 0, attention: 0 };
      map.set(path, grp);
    }
    grp.sessions.push(s);
    const phase = phaseOf(s);
    if (phase !== "saved") grp.running += 1;
    if (phase === "working") grp.working += 1;
    if (phase === "attention") grp.attention += 1;
  }
  return [...map.values()].sort(
    (a, b) => b.attention - a.attention || b.working - a.working || b.running - a.running || a.name.localeCompare(b.name),
  );
}

export function buildMachines(nodes: readonly MeshNode[], sessions: readonly MergedSession[], localLabel: string): MachineGroup[] {
  const byId = new Map<string, MachineGroup>();
  const usedKeys = new Set<string>();
  const allocKey = (raw: string): string => {
    const base = safeKeyPart(raw, "local");
    let k = base;
    for (let i = 1; usedKeys.has(k); i++) k = `${base}-${i}`;
    usedKeys.add(k);
    return k;
  };
  for (const n of Array.isArray(nodes) ? nodes : []) {
    if (!n || !n.id) continue;
    byId.set(n.id, {
      id: n.id,
      keyId: allocKey(n.id),
      name: sanitizeText(n.name, 48) || sanitizeText(n.id, 48) || "local",
      os: sanitizeText(n.os, 24),
      arch: sanitizeText(n.arch, 24),
      link: sanitizeText(n.link, 16) || (n.self ? "up" : ""),
      self: Boolean(n.self),
      trusted: Boolean(n.trusted),
      projects: Array.isArray(n.projects) ? n.projects : [],
      sessions: [],
    });
  }
  const selfNode = [...byId.values()].find((m) => m.self);
  for (const s of sessions) {
    const mid = (s.nodeId || "").trim() || selfNode?.id || "local";
    let mach = byId.get(mid);
    if (!mach) {
      mach = {
        id: mid,
        keyId: allocKey(mid),
        name: sanitizeText(mid === "local" ? localLabel : mid, 48) || "local",
        os: "",
        arch: "",
        link: "up",
        self: mid === "local",
        trusted: true,
        projects: [],
        sessions: [],
      };
      byId.set(mid, mach);
    }
    mach.sessions.push(s);
  }
  return [...byId.values()]
    .filter((m) => m.sessions.length > 0)
    .sort((a, b) => Number(b.self) - Number(a.self) || a.name.localeCompare(b.name));
}

// ---------------------------------------------------------------------------
// Status history
// ---------------------------------------------------------------------------

export const HISTORY_MAX = 800;
export const HISTORY_TTL_MS = 24 * 60 * 60 * 1000;

export function parseHistory(raw: unknown): Transition[] {
  if (!raw || typeof raw !== "string") return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    const out: Transition[] = [];
    for (const item of parsed) {
      if (!Array.isArray(item) || item.length !== 3) continue;
      const [s, st, t] = item as unknown[];
      if (typeof s !== "string" || !s || s.length > 128 || typeof st !== "string" || !st || st.length > 16) continue;
      const at = Number(t);
      if (!Number.isFinite(at) || at <= 0) continue;
      out.push({ s, st, t: at });
    }
    return out.sort((a, b) => a.t - b.t);
  } catch {
    return [];
  }
}

export function serializeHistory(history: readonly Transition[]): string {
  return JSON.stringify(history.map((tr) => [tr.s, tr.st, Math.round(tr.t)]));
}

export function lastTransition(history: readonly Transition[], sessionId: string): Transition | undefined {
  for (let i = history.length - 1; i >= 0; i--) {
    if (history[i].s === sessionId) return history[i];
  }
  return undefined;
}

/**
 * Appends a transition unless the session is already in that status, and
 * drops what is too old or too much. Reports whether history changed.
 */
export function appendTransition(history: Transition[], tr: Transition): boolean {
  if (!tr.s || !tr.st || !Number.isFinite(tr.t) || tr.t <= 0) return false;
  const last = lastTransition(history, tr.s);
  if (last && last.st === tr.st) return false;
  // A status can only begin after the one before it.
  const at = last ? Math.max(tr.t, last.t + 1) : tr.t;
  history.push({ s: tr.s, st: tr.st, t: at });
  history.sort((a, b) => a.t - b.t);
  pruneHistory(history, at);
  return true;
}

export function pruneHistory(history: Transition[], now: number): void {
  const cutoff = now - HISTORY_TTL_MS;
  // Keep each session's latest transition even when old: it is its current status.
  const latest = new Map<string, Transition>();
  for (const tr of history) latest.set(tr.s, tr);
  let kept = history.filter((tr) => tr.t >= cutoff || latest.get(tr.s) === tr);
  if (kept.length > HISTORY_MAX) kept = kept.slice(kept.length - HISTORY_MAX);
  history.length = 0;
  history.push(...kept);
}

/**
 * Brings history in line with a snapshot of the sessions: statuses that
 * changed while no event was heard, and sessions first seen now. A session
 * first seen gets an "untracked" stretch back to when it started.
 */
export function reconcileHistory(history: Transition[], sessions: readonly MergedSession[], now: number): boolean {
  let changed = false;
  const live = new Set<string>();
  for (const s of sessions) {
    live.add(s.id);
    const cur = statusToken(s);
    const last = lastTransition(history, s.id);
    if (!last) {
      if (cur === "ended") continue;
      const started = Number(s.startedAt) || 0;
      const active = Number(s.lastActivityAt) || 0;
      // A quiet session went quiet when it last did something; a busy one is first seen now.
      const since = cur === "working" || cur === "compacting" ? now : Math.min(now, active || started || now);
      if (started > 0 && started < since - 1000) {
        changed = appendTransition(history, { s: s.id, st: "untracked", t: started }) || changed;
      }
      changed = appendTransition(history, { s: s.id, st: cur, t: since }) || changed;
    } else if (last.st !== cur) {
      changed = appendTransition(history, { s: s.id, st: cur, t: now }) || changed;
    }
  }
  // A session that vanished without an event has ended.
  const open = new Map<string, Transition>();
  for (const tr of history) open.set(tr.s, tr);
  for (const [id, tr] of open) {
    if (!live.has(id) && tr.st !== "ended") {
      changed = appendTransition(history, { s: id, st: "ended", t: now }) || changed;
    }
  }
  return changed;
}

/** When the session took the status it has now, 0 if unknown. */
export function statusSince(history: readonly Transition[], s: MergedSession): number {
  const last = lastTransition(history, s.id);
  if (last && last.st === statusToken(s)) return last.t;
  return Number(s.lastActivityAt) || Number(s.startedAt) || 0;
}

/** History as spans within [from, to], each session's in order. */
export function spansInWindow(history: readonly Transition[], from: number, to: number): StatusSpan[] {
  const bySession = new Map<string, Transition[]>();
  for (const tr of history) {
    let list = bySession.get(tr.s);
    if (!list) {
      list = [];
      bySession.set(tr.s, list);
    }
    list.push(tr);
  }
  const out: StatusSpan[] = [];
  for (const [session, list] of bySession) {
    for (let i = 0; i < list.length; i++) {
      const tr = list[i];
      if (tr.st === "ended") continue;
      const start = Math.max(tr.t, from);
      const end = Math.min(i + 1 < list.length ? list[i + 1].t : to, to);
      if (end - start < 1) continue;
      out.push({ session, status: tr.st, start, end });
    }
  }
  return out;
}

export interface WindowTotals {
  working: number;
  waiting: number;
}

export function totalsOf(spans: readonly StatusSpan[]): WindowTotals {
  const out: WindowTotals = { working: 0, waiting: 0 };
  for (const sp of spans) {
    const phase = phaseOfStatus(sp.status);
    if (phase === "working") out.working += sp.end - sp.start;
    else if (phase === "attention") out.waiting += sp.end - sp.start;
  }
  return out;
}

/** Agents busy and agents blocked, averaged over each of n slices of the window. */
export function utilization(spans: readonly StatusSpan[], from: number, to: number, n: number): { working: number[]; waiting: number[] } {
  const working = new Array<number>(n).fill(0);
  const waiting = new Array<number>(n).fill(0);
  const width = (to - from) / n;
  if (!(width > 0)) return { working, waiting };
  for (const sp of spans) {
    const phase = phaseOfStatus(sp.status);
    if (phase !== "working" && phase !== "attention") continue;
    const target = phase === "working" ? working : waiting;
    const first = Math.max(0, Math.floor((sp.start - from) / width));
    const last = Math.min(n - 1, Math.floor((sp.end - 1 - from) / width));
    for (let i = first; i <= last; i++) {
      const lo = from + i * width;
      const overlap = Math.min(sp.end, lo + width) - Math.max(sp.start, lo);
      if (overlap > 0) target[i] += overlap / width;
    }
  }
  const round = (v: number): number => Math.round(v * 100) / 100;
  return { working: working.map(round), waiting: waiting.map(round) };
}

// ---------------------------------------------------------------------------
// Saved coordinates and preferences
// ---------------------------------------------------------------------------

export function parsePositions(raw: unknown): Record<string, NodePosition> {
  if (!raw || typeof raw !== "string") return {};
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const out: Record<string, NodePosition> = {};
    for (const [id, pt] of Object.entries(parsed as Record<string, unknown>)) {
      if (!id || id.length > 128 || !pt || typeof pt !== "object") continue;
      const rec = pt as Record<string, unknown>;
      const x = Number(rec.x);
      const y = Number(rec.y);
      if (Number.isFinite(x) && Number.isFinite(y) && Math.abs(x) <= 1e6 && Math.abs(y) <= 1e6) out[id] = { x, y };
    }
    return out;
  } catch {
    return {};
  }
}

export interface Prefs {
  view: ViewMode;
  facet: Facet;
  windowHours: number;
}

export const DEFAULT_PREFS: Prefs = { view: "map", facet: "active", windowHours: 6 };

function oneOf<T extends string | number>(value: unknown, allowed: readonly T[], fallback: T): T {
  return allowed.includes(value as T) ? (value as T) : fallback;
}

export function parsePrefs(raw: unknown): Prefs {
  if (!raw || typeof raw !== "string") return { ...DEFAULT_PREFS };
  try {
    const p = JSON.parse(raw) as Record<string, unknown> | null;
    if (!p || typeof p !== "object") return { ...DEFAULT_PREFS };
    return {
      view: oneOf(p.view, VIEWS, DEFAULT_PREFS.view),
      facet: oneOf(p.facet, FACETS, DEFAULT_PREFS.facet),
      windowHours: oneOf(p.windowHours, WINDOWS, DEFAULT_PREFS.windowHours),
    };
  } catch {
    return { ...DEFAULT_PREFS };
  }
}

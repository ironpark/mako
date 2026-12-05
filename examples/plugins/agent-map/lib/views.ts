// Agent Map views: one render pass builds a Scene from the block's state,
// then the toolbar, the facet strip, the chosen view (map, board, timeline
// or table) and the inspector beside it are drawn from that Scene.

import type {
  BlockContext,
  GraphEdge,
  GraphNode,
  KVItem,
  Node as MeshNode,
  TableDataRow,
  TimelineLane,
  Tone,
  Ui,
  UiBadge,
  UiNode,
} from "@mako/plugin";

import {
  FACETS,
  PHASES,
  VIEWS,
  WINDOWS,
  agentIcon,
  agentLabel,
  approvalTool,
  buildMachines,
  byUrgency,
  countFacets,
  graphStatus,
  groupByProject,
  matchesFacet,
  matchesQuery,
  osIcon,
  phaseOf,
  projectDisplayNames,
  safeKeyPart,
  sanitizeInline,
  sanitizeText,
  sessionLabel,
  sessionTone,
  spansInWindow,
  stableHash,
  statusSince,
  statusToken,
  statusTone,
  totalsOf,
  utilization,
} from "./model";
import type {
  Facet,
  MachineGroup,
  MergedSession,
  NodePosition,
  Phase,
  ProjectGroup,
  RecordedMessage,
  Transition,
  ViewMode,
} from "./model";

export type Modal =
  | { kind: "message"; sessionId: string }
  | { kind: "subagent"; parentSessionId: string; agent: string; root: string }
  | { kind: "stop"; sessionId: string };

/** One line of a session's conversation, as the inspector shows it. */
export interface PeekItem {
  role: "user" | "assistant" | "tool";
  text: string;
  tool: string;
  pending: boolean;
  error: boolean;
}

export interface Peek {
  sessionId: string;
  at: number;
  supported: boolean;
  items: PeekItem[];
}

export interface MapState {
  sessions: MergedSession[];
  nodes: MeshNode[];
  messages: RecordedMessage[];
  history: Transition[];
  /** Sessions this plugin started, the only ones it may stop. */
  owned: string[];
  now: number;
  view: ViewMode;
  facet: Facet;
  windowHours: number;
  query: string;
  /** A graph node ID: "sess:<id>", "proj:<hash>" or "mach:<key>". */
  selected: string;
  /** Table order: "<column>:asc" or "<column>:desc", "" for most urgent first. */
  sort: string;
  positions: Record<string, NodePosition>;
  hydrated: boolean;
  /** The inspector block, beside the map: what is selected, and the queue when nothing is. */
  aside: boolean;
  modal: Modal | null;
  modalText: string;
  /** Bumped when the inspector's composer has sent, to empty its field. */
  composeSeq: number;
  peek: Peek | null;
}

export const SESSION_MENU = "session-menu";
export const MAP_SESSION_MENU = "map-session-menu";
export const PROJECT_MENU = "project-menu";

const MAX_GRAPH_NODES = 120;
/** Sessions the map takes, the rest of the graph's cards left to their projects and machines. */
const MAX_MAP_SESSIONS = 80;
const MAX_GRAPH_EDGES = 400;
const MAX_LIST_ROWS = 8;
/** Rows a section of the queue lists: it is all the inspector shows until something is selected. */
const MAX_QUEUE_ROWS = 40;
const MAX_BOARD_CARDS = 24;
const MAX_TIMELINE_LANES = 40;
const MAX_TIMELINE_SPANS = 480;
const UTILIZATION_SLICES = 24;
const TABLE_COLUMNS = ["session", "agent", "project", "branch", "status", "active", "machine"] as const;
type TableColumn = (typeof TABLE_COLUMNS)[number];

interface Scene {
  state: MapState;
  ui: Ui;
  ctx: BlockContext;
  now: number;
  all: MergedSession[];
  /** What the facet and the search leave, most urgent first. */
  visible: MergedSession[];
  byId: Map<string, MergedSession>;
  children: Map<string, MergedSession[]>;
  machines: MachineGroup[];
  machineOf: Map<string, MachineGroup>;
  projectNames: Map<string, string>;
  owned: Set<string>;
  since: (s: MergedSession) => number;
}

export function sessionNodeId(sessionId: string): string {
  return `sess:${sessionId}`;
}

export function sessionIdOfNode(arg: unknown): string {
  const raw = String(arg ?? "").trim();
  return raw.startsWith("sess:") ? raw.slice(5) : "";
}

function key(prefix: string, id: string): string {
  return `${prefix}-${safeKeyPart(id, "x")}`;
}

function buildScene(state: MapState, ui: Ui, ctx: BlockContext): Scene {
  const all = Array.isArray(state.sessions) ? state.sessions : [];
  const history = Array.isArray(state.history) ? state.history : [];
  const now = Number(state.now) || 0;
  const since = (s: MergedSession): number => statusSince(history, s);
  const machines = buildMachines(Array.isArray(state.nodes) ? state.nodes : [], all, ctx.t("machine.local"));
  const machineOf = new Map<string, MachineGroup>();
  for (const m of machines) for (const s of m.sessions) machineOf.set(s.id, m);
  const byId = new Map<string, MergedSession>(all.map((s) => [s.id, s]));
  const children = new Map<string, MergedSession[]>();
  for (const s of all) {
    const parent = s.parentSessionId || "";
    if (!parent || parent === s.id || !byId.has(parent)) continue;
    const list = children.get(parent);
    if (list) list.push(s);
    else children.set(parent, [s]);
  }
  const visible = all
    .filter((s) => matchesFacet(s, state.facet) && matchesQuery(s, state.query, machineOf.get(s.id)?.name || ""))
    .sort(byUrgency(since));
  return {
    state,
    ui,
    ctx,
    now,
    all,
    visible,
    byId,
    children,
    machines,
    machineOf,
    projectNames: projectDisplayNames(all.map((s) => s.project || "")),
    owned: new Set(Array.isArray(state.owned) ? state.owned : []),
    since,
  };
}

// ---------------------------------------------------------------------------
// Words
// ---------------------------------------------------------------------------

function duration(sc: Scene, ms: number): string {
  const t = (k: string, params?: Record<string, string | number>): string => sc.ctx.t(k, params);
  const sec = Math.max(0, Math.floor(ms / 1000));
  if (sec < 60) return t("dur.s", { n: sec });
  const min = Math.floor(sec / 60);
  if (min < 60) return t("dur.m", { n: min });
  const hr = Math.floor(min / 60);
  if (hr < 24) return min % 60 ? t("dur.hm", { h: hr, m: min % 60 }) : t("dur.h", { h: hr });
  return hr % 24 ? t("dur.dh", { d: Math.floor(hr / 24), h: hr % 24 }) : t("dur.d", { d: Math.floor(hr / 24) });
}

/** How long ago at was, as a bare duration: "7m". */
function elapsed(sc: Scene, at: number): string {
  if (!(at > 0) || !(sc.now > 0)) return "";
  return sc.now - at < 5000 ? sc.ctx.t("dur.now") : duration(sc, sc.now - at);
}

function ago(sc: Scene, at: number): string {
  if (!(at > 0) || !(sc.now > 0)) return "";
  return sc.now - at < 5000 ? sc.ctx.t("dur.now") : sc.ctx.t("dur.ago", { d: duration(sc, sc.now - at) });
}

function statusWord(sc: Scene, status: string): string {
  return sanitizeText(sc.ctx.t(`status.${status}`), 32) || status;
}

/** "waiting · 7m": the status and how long the session has been in it. */
function statusLine(sc: Scene, s: MergedSession): string {
  const status = statusToken(s);
  const word = statusWord(sc, status);
  if (status === "ended") return word;
  const held = elapsed(sc, sc.since(s));
  return held ? `${word} · ${held}` : word;
}

function projectName(sc: Scene, s: MergedSession): string {
  return sc.projectNames.get(s.project || "") || sanitizeText(s.project, 64) || sanitizeText(sc.ctx.t("noFolder"), 64) || "(No folder)";
}

/** What an agent waits for, in a few words. */
function attentionReason(sc: Scene, s: MergedSession): string {
  const tool = approvalTool(s);
  if (tool) return sc.ctx.t("attention.approval", { tool });
  return statusToken(s) === "error" ? sc.ctx.t("attention.error") : sc.ctx.t("attention.input");
}

function sessionBadges(sc: Scene, s: MergedSession): UiBadge[] {
  const badges: UiBadge[] = [];
  const tool = approvalTool(s);
  if (tool) badges.push({ text: tool, icon: "shield-alert", tone: "warning", variant: "soft" });
  const branch = sanitizeText(s.branch, 26);
  if (branch) badges.push({ text: branch, icon: "git-branch", tone: "muted", variant: "soft" });
  const profile = sanitizeText(s.profile, 24);
  if (profile) badges.push({ text: profile, tone: "accent", variant: "soft" });
  if (s.yolo) badges.push({ text: sc.ctx.t("badge.yolo"), icon: "zap", tone: "danger", variant: "outline" });
  return badges;
}

// ---------------------------------------------------------------------------
// Chrome: toolbar and facets
// ---------------------------------------------------------------------------

function searchInput(sc: Scene): UiNode {
  return sc.ui.input(sanitizeInline(sc.state.query), {
    key: "search-input",
    variant: "search",
    placeholder: sc.ctx.t("search.placeholder"),
    grow: 1,
    debounceMs: 180,
    onChange: ["setQuery"],
  });
}

function renderToolbar(sc: Scene): UiNode {
  const { state, ui, ctx } = sc;
  const viewLabels = VIEWS.map((v) => ctx.t(`view.${v}`));
  const tools: UiNode[] = [
    ui.tabs(viewLabels[Math.max(0, VIEWS.indexOf(state.view))], viewLabels, {
      key: "view-tabs",
      variant: "pills",
      onChange: ["setView"],
    }),
    searchInput(sc),
  ];
  // The map has its own controls for layout and zoom. What it cannot undo is
  // where cards were dragged to, which this plugin keeps.
  if (state.view === "map" && Object.keys(state.positions || {}).length > 0) {
    tools.push(ui.button("", { key: "btn-reset-positions", icon: "undo-2", variant: "ghost", size: "small", tooltip: ctx.t("layout.reset"), onTap: ["resetPositions"] }));
  }
  tools.push(
    ui.button("", {
      key: "btn-refresh",
      icon: "refresh-cw",
      variant: "ghost",
      size: "small",
      tooltip: ctx.t("toolbar.refresh"),
      onTap: ["refresh"],
    }),
  );
  return ui.toolbar(tools, { key: "tb" });
}

function renderFacets(sc: Scene): UiNode {
  const { state, ui, ctx } = sc;
  const counts = countFacets(sc.all);
  const labels = FACETS.map((f) => ctx.t(`facet.${f}`));
  return ui.tabs(labels[Math.max(0, FACETS.indexOf(state.facet))], labels, {
    key: "facet-tabs",
    variant: "underline",
    labels: FACETS.map((f) => counts[f]),
    onChange: ["setFacet"],
  });
}

function renderEmpty(sc: Scene): UiNode {
  const { state, ui, ctx } = sc;
  const filtered = sc.all.length > 0;
  return ui.empty(
    ctx.t(filtered ? "empty.filteredTitle" : "empty.noneTitle"),
    filtered ? [ui.button(ctx.t("empty.clear"), { key: "btn-clear-filter", variant: "outline", size: "small", onTap: ["clearFilters"] })] : [],
    {
      key: "empty-main",
      icon: state.facet === "attention" && !state.query ? "circle-check" : "network",
      tone: "muted",
      description: ctx.t(
        !filtered ? "empty.noneDesc" : state.facet === "attention" && !state.query ? "empty.attentionDesc" : "empty.filteredDesc",
      ),
    },
  );
}

// ---------------------------------------------------------------------------
// Map
// ---------------------------------------------------------------------------

function withSavedPosition(gn: GraphNode, positions: Readonly<Record<string, NodePosition>>): GraphNode {
  const p = positions && positions[gn.id];
  return p && Number.isFinite(p.x) && Number.isFinite(p.y) ? { ...gn, x: p.x, y: p.y, hasPos: true, pinned: true } : gn;
}

export function projectNodeId(machine: MachineGroup, project: ProjectGroup): string {
  return `proj:${stableHash(`${machine.id}\n${project.path}`)}`;
}

interface MapModel {
  nodes: GraphNode[];
  edges: GraphEdge[];
  machines: Map<string, MachineGroup>;
  projects: Map<string, { project: ProjectGroup; machine: MachineGroup }>;
  sessions: Set<string>;
}

function buildMapModel(sc: Scene): MapModel {
  const { state, ctx } = sc;
  const model: MapModel = { nodes: [], edges: [], machines: new Map(), projects: new Map(), sessions: new Set() };
  // The graph takes a bounded number of cards: past it the most urgent
  // sessions are the ones mapped (sc.visible is in that order).
  const mapped = sc.visible.slice(0, MAX_MAP_SESSIONS);
  const machines = buildMachines(Array.isArray(state.nodes) ? state.nodes : [], mapped, ctx.t("machine.local"));
  // One machine needs no card to say so: its projects are the top of the map.
  const showMachines = machines.length > 1;
  const pending: { session: MergedSession; projectId: string }[] = [];
  const push = (gn: GraphNode): boolean => {
    if (model.nodes.length >= MAX_GRAPH_NODES) return false;
    model.nodes.push(withSavedPosition(gn, state.positions));
    return true;
  };
  const link = (edge: GraphEdge): void => {
    if (model.edges.length < MAX_GRAPH_EDGES) model.edges.push(edge);
  };

  for (const m of machines) {
    const machineId = `mach:${m.keyId}`;
    const down = m.link === "down";
    const platform = m.os ? (m.arch ? `${m.os}/${m.arch}` : m.os) : "";
    const badges: UiBadge[] = [];
    if (m.link && m.link !== "up") badges.push({ text: sanitizeText(m.link, 16), tone: down ? "danger" : "warning", variant: "soft" });
    if (
      showMachines &&
      !push({
        id: machineId,
        label: m.name,
        shape: "card",
        icon: osIcon(m.os),
        status: down ? "error" : "idle",
        tone: down ? "danger" : m.self ? "accent" : "muted",
        subtitle: sanitizeText([platform, ctx.t(m.self ? "machine.self" : "machine.peer")].filter(Boolean).join(" · "), 120),
        badges,
        weight: 2.6,
      })
    ) {
      break;
    }
    if (showMachines) model.machines.set(machineId, m);

    // Cards keep their order as agents change status, so the layout holds
    // still: projects by name, a project's sessions oldest first.
    const projects = groupByProject(m.sessions, ctx.t("noFolder")).sort((a, b) => a.name.localeCompare(b.name) || a.path.localeCompare(b.path));
    for (const grp of projects) {
      const projectId = projectNodeId(m, grp);
      const hull = sanitizeText(machines.length > 1 ? `${m.name} · ${grp.name}` : grp.name, 64);
      const summary = [
        ctx.t("project.agents", { n: grp.sessions.length }),
        ...(grp.working > 0 ? [ctx.t("project.working", { n: grp.working })] : []),
        ...(grp.attention > 0 ? [ctx.t("project.attention", { n: grp.attention })] : []),
      ].join(" · ");
      if (
        !push({
          id: projectId,
          label: grp.name,
          group: hull,
          shape: "card",
          icon: "folder",
          status: grp.attention > 0 ? "waiting" : grp.working > 0 ? "working" : grp.running > 0 ? "idle" : "stopped",
          tone: grp.attention > 0 ? "warning" : grp.working > 0 ? "accent" : "muted",
          subtitle: sanitizeText(summary, 120),
          weight: 2.0,
          contextMenu: PROJECT_MENU,
          contextArg: projectId,
        })
      ) {
        break;
      }
      model.projects.set(projectId, { project: grp, machine: m });
      if (showMachines) link({ from: machineId, to: projectId, kind: "machine", tone: down ? "danger" : "muted" });

      const sessions = [...grp.sessions].sort((a, b) => (Number(a.startedAt) || 0) - (Number(b.startedAt) || 0) || a.id.localeCompare(b.id));
      for (const s of sessions) {
        if (
          !push({
            id: sessionNodeId(s.id),
            label: sessionLabel(s),
            group: hull,
            shape: "card",
            icon: agentIcon(s.agent),
            status: graphStatus(s),
            tone: sessionTone(s),
            subtitle: sanitizeText(`${sanitizeText(s.agent, 24) || "agent"} · ${statusLine(sc, s)}`, 120),
            badges: sessionBadges(sc, s).slice(0, 4),
            weight: 1.2,
            contextMenu: MAP_SESSION_MENU,
            contextArg: sessionNodeId(s.id),
          })
        ) {
          break;
        }
        model.sessions.add(s.id);
        pending.push({ session: s, projectId });
      }
    }
  }

  // A subagent hangs from its parent, and from its project too when the
  // parent is elsewhere: off the map, or in another project, where its own
  // project's card would otherwise lead to nothing.
  const projectOf = new Map(pending.map((p) => [p.session.id, p.projectId]));
  for (const { session: s, projectId } of pending) {
    const parent = s.parentSessionId && s.parentSessionId !== s.id && model.sessions.has(s.parentSessionId) ? s.parentSessionId : "";
    const live = phaseOf(s) !== "saved";
    if (parent) {
      link({ from: sessionNodeId(parent), to: sessionNodeId(s.id), kind: "parent", tone: live ? "accent" : "muted", active: phaseOf(s) === "working", dashed: !live });
    }
    if (projectOf.get(parent) !== projectId) {
      link({ from: projectId, to: sessionNodeId(s.id), kind: "project", tone: live ? sessionTone(s) : "faint", dashed: !live });
    }
  }

  // Messages agents sent each other while the map was open, one edge a pair.
  const traffic = new Map<string, { from: string; to: string; count: number }>();
  for (const msg of state.messages || []) {
    if (!msg.from || !msg.to || msg.from === msg.to || !model.sessions.has(msg.from) || !model.sessions.has(msg.to)) continue;
    const id = `${msg.from}\n${msg.to}`;
    const prev = traffic.get(id);
    if (prev) prev.count += 1;
    else traffic.set(id, { from: msg.from, to: msg.to, count: 1 });
  }
  for (const t of traffic.values()) {
    link({
      from: sessionNodeId(t.from),
      to: sessionNodeId(t.to),
      label: t.count > 1 ? ctx.t("map.messages", { n: t.count }) : ctx.t("map.message"),
      kind: "agentMessage",
      active: true,
      tone: "accent",
      dashed: true,
    });
  }
  return model;
}

function renderMap(sc: Scene, model: MapModel): UiNode {
  const { state, ui, ctx } = sc;
  const selected = model.nodes.some((n) => n.id === state.selected) ? state.selected : "";
  return ui.graph(model.nodes, model.edges, {
    key: "agent-topology",
    variant: "cards",
    layout: "hierarchy",
    minimap: true,
    fill: true,
    grow: 1,
    value: selected,
    caption:
      model.sessions.size < sc.visible.length
        ? `${ctx.t("map.caption")} · ${ctx.t("map.truncated", { n: model.sessions.size, total: sc.visible.length })}`
        : ctx.t("map.caption"),
    onChange: ["select"],
    onDoubleTap: ["openNode"],
    onDrop: ["saveNodePosition"],
  });
}

// ---------------------------------------------------------------------------
// Board
// ---------------------------------------------------------------------------

const PHASE_ICON: Record<Phase, string> = { attention: "shield-alert", working: "loader-circle", idle: "circle-check", saved: "history" };
const PHASE_TONE: Record<Phase, Tone> = { attention: "warning", working: "accent", idle: "success", saved: "muted" };

function phasesOfFacet(facet: Facet): Phase[] {
  if (facet === "all") return [...PHASES];
  if (facet === "active") return ["attention", "working", "idle"];
  return [facet];
}

function boardCard(sc: Scene, s: MergedSession): UiNode {
  const { ui, ctx, state } = sc;
  const nodeId = sessionNodeId(s.id);
  const phase = phaseOf(s);
  const where = [projectName(sc, s), sanitizeText(s.branch, 32)].filter(Boolean).join(" · ");
  const pills: UiNode[] = [ui.pill(statusLine(sc, s), { tone: sessionTone(s), variant: "soft" })];
  if (phase === "attention") pills.push(ui.pill(attentionReason(sc, s), { tone: "warning", variant: "outline", icon: "shield-alert" }));
  if (s.yolo) pills.push(ui.pill(ctx.t("badge.yolo"), { tone: "danger", variant: "outline", icon: "zap" }));
  const kids = sc.children.get(s.id)?.length || 0;
  if (kids > 0) pills.push(ui.pill(ctx.t("badge.subagents", { n: kids }), { tone: "muted", variant: "outline", icon: "git-fork" }));
  return ui.card(
    [
      ui.row(
        [
          ui.icon(agentIcon(s.agent), { size: "small", tone: sessionTone(s) }),
          ui.column(
            [
              ui.text(sessionLabel(s), { weight: "medium" }),
              ui.text(sanitizeText(`${agentLabel(s)} · ${where}`, 160), { size: "small", tone: "muted" }),
            ],
            { grow: 1, gap: 1 },
          ),
          ui.button("", {
            key: key("board-open", s.id),
            icon: "arrow-right",
            variant: "ghost",
            size: "small",
            tooltip: ctx.t("action.open"),
            onTap: ["openSession", s.id],
          }),
        ],
        { gap: 8 },
      ),
      ui.wrap(pills, { gap: 4 }),
    ],
    {
      key: key("board", s.id),
      gap: 8,
      variant: state.selected === nodeId ? "soft" : "outline",
      tone: state.selected === nodeId ? "accent" : "",
      onTap: ["select", nodeId],
      contextMenu: SESSION_MENU,
      contextArg: nodeId,
    },
  );
}

function renderBoard(sc: Scene): UiNode {
  const { state, ui, ctx } = sc;
  const phases = phasesOfFacet(state.facet);
  const columns = phases.map((phase) => {
    const list = sc.visible.filter((s) => phaseOf(s) === phase);
    const cards = list.slice(0, MAX_BOARD_CARDS).map((s) => boardCard(sc, s));
    if (list.length > cards.length) {
      cards.push(ui.text(ctx.t("list.more", { n: list.length - cards.length }), { size: "small", tone: "muted" }));
    }
    if (cards.length === 0) {
      cards.push(ui.card([ui.text(ctx.t(`board.empty.${phase}`), { size: "small", tone: "muted" })], { variant: "dashed" }));
    }
    return ui.column(
      [
        ui.row(
          [
            ui.icon(PHASE_ICON[phase], { size: "small", tone: PHASE_TONE[phase] }),
            ui.text(ctx.t(`facet.${phase}`), { weight: "semibold", grow: 1 }),
            ui.pill(String(list.length), { tone: list.length > 0 ? PHASE_TONE[phase] : "muted", variant: "soft" }),
          ],
          { gap: 6 },
        ),
        // A lone column has the pane's width to itself: lay its cards three across.
        phases.length === 1 ? ui.grid(3, cards, { gap: 10 }) : ui.column(cards, { gap: 8 }),
      ],
      { key: `board-col-${phase}`, gap: 10 },
    );
  });
  return ui.scroll([phases.length === 1 ? columns[0] : ui.grid(phases.length, columns, { key: "board-grid", gap: 14 })], {
    key: "board-scroll",
    grow: 1,
  });
}

// ---------------------------------------------------------------------------
// Timeline
// ---------------------------------------------------------------------------

function renderTimeline(sc: Scene): UiNode {
  const { state, ui, ctx } = sc;
  const to = sc.now;
  const from = to - state.windowHours * 60 * 60 * 1000;
  const shown = new Set(sc.visible.map((s) => s.id));
  const spans = spansInWindow(state.history || [], from, to).filter((sp) => shown.has(sp.session));
  const totals = totalsOf(spans);
  const usage = utilization(spans, from, to, UTILIZATION_SLICES);
  const windowLabels = WINDOWS.map((h) => ctx.t("timeline.window", { h }));

  const waiting = sc.visible.filter((s) => phaseOf(s) === "attention");
  const longest = waiting.reduce((best, s) => Math.max(best, sc.since(s) > 0 ? to - sc.since(s) : 0), 0);

  const bySession = new Map<string, typeof spans>();
  for (const sp of spans) {
    const list = bySession.get(sp.session);
    if (list) list.push(sp);
    else bySession.set(sp.session, [sp]);
  }
  const lanes: TimelineLane[] = [];
  let budget = MAX_TIMELINE_SPANS;
  for (const s of sc.visible) {
    const list = bySession.get(s.id);
    if (!list || lanes.length >= MAX_TIMELINE_LANES || budget <= 0) continue;
    // The latest spans are the ones worth keeping when there are too many.
    const kept = list.slice(-Math.min(list.length, budget));
    budget -= kept.length;
    lanes.push({
      id: sessionNodeId(s.id),
      label: sessionLabel(s),
      spans: kept.map((sp, i) => ({
        id: `${sessionNodeId(s.id)}|${i}`,
        startMs: sp.start,
        endMs: sp.end,
        label: statusWord(sc, sp.status),
        subtitle: duration(sc, sp.end - sp.start),
        tone: statusTone(sp.status),
        kind: sp.status,
      })),
    });
  }

  const header = ui.row(
    [
      ui.tabs(windowLabels[Math.max(0, WINDOWS.indexOf(state.windowHours))], windowLabels, { key: "window-tabs", onChange: ["setWindow"] }),
      ui.spacer(),
      ui.text(ctx.t("timeline.hint"), { size: "small", tone: "muted" }),
    ],
    { key: "timeline-head", gap: 8 },
  );
  const stats = ui.grid(
    4,
    [
      ui.stat(ctx.t("timeline.workTime"), duration(sc, totals.working), {
        key: "stat-work",
        icon: "zap",
        tone: "accent",
        size: "small",
        description: ctx.t("timeline.workTimeDesc"),
      }),
      ui.stat(ctx.t("timeline.blockedTime"), duration(sc, totals.waiting), {
        key: "stat-blocked",
        icon: "clock",
        tone: totals.waiting > 0 ? "warning" : "muted",
        size: "small",
        description: ctx.t("timeline.blockedTimeDesc"),
      }),
      ui.stat(ctx.t("timeline.longestWait"), waiting.length > 0 ? duration(sc, longest) : "—", {
        key: "stat-longest",
        icon: "shield-alert",
        tone: waiting.length > 0 ? "warning" : "muted",
        size: "small",
        description: ctx.t("timeline.longestWaitDesc", { n: waiting.length }),
        onTap: ["setFacetKey", "attention"],
      }),
      ui.stat(ctx.t("timeline.tracked"), String(lanes.length), {
        key: "stat-tracked",
        icon: "users",
        tone: "muted",
        size: "small",
        description: ctx.t("timeline.trackedDesc"),
      }),
    ],
    { key: "timeline-stats", gap: 10 },
  );
  if (lanes.length === 0) {
    return ui.column(
      [header, stats, ui.empty(ctx.t("timeline.emptyTitle"), { key: "timeline-empty", icon: "history", tone: "muted", description: ctx.t("timeline.emptyDesc") })],
      { key: "timeline-view", grow: 1, gap: 10 },
    );
  }
  return ui.column(
    [
      header,
      stats,
      ui.chart(
        "stacked-bar",
        [
          { name: ctx.t("facet.working"), tone: "accent", values: usage.working },
          { name: ctx.t("facet.attention"), tone: "warning", values: usage.waiting },
        ],
        {
          key: "utilization",
          caption: ctx.t("timeline.utilization"),
          maxHeight: 132,
          // A tick each quarter of the window: how far back that slice began.
          labels: usage.working.map((_, i) =>
            i % (UTILIZATION_SLICES / 4) === 0 ? ctx.t("timeline.back", { d: duration(sc, ((UTILIZATION_SLICES - i) / UTILIZATION_SLICES) * (to - from)) }) : "",
          ),
        },
      ),
      ui.timeline(lanes, { key: "activity-timeline", grow: 1, fill: true, onChange: ["selectSpan"] }),
    ],
    { key: "timeline-view", grow: 1, gap: 10 },
  );
}

// ---------------------------------------------------------------------------
// Table
// ---------------------------------------------------------------------------

function tableCells(sc: Scene, s: MergedSession): Record<TableColumn, string> {
  return {
    session: sessionLabel(s),
    agent: agentLabel(s),
    project: projectName(sc, s),
    branch: sanitizeText(s.branch, 48) || "—",
    status: statusLine(sc, s),
    active: ago(sc, Number(s.lastActivityAt) || 0) || "—",
    machine: sc.machineOf.get(s.id)?.name || "—",
  };
}

/** The table's columns: the machine only where there is more than one. */
function tableColumns(sc: Scene): TableColumn[] {
  return TABLE_COLUMNS.filter((c) => c !== "machine" || sc.machines.length > 1);
}

function compareBy(sc: Scene, column: TableColumn): (a: MergedSession, b: MergedSession) => number {
  switch (column) {
    case "status":
      // By what it asks of the user, then by how long it has been asking.
      return byUrgency(sc.since);
    case "active":
      return (a, b) => (Number(b.lastActivityAt) || 0) - (Number(a.lastActivityAt) || 0);
    default:
      return (a, b) => tableCells(sc, a)[column].localeCompare(tableCells(sc, b)[column]);
  }
}

export function parseSort(sort: string): { column: TableColumn; desc: boolean } | null {
  const [column, dir] = String(sort || "").split(":");
  return (TABLE_COLUMNS as readonly string[]).includes(column) ? { column: column as TableColumn, desc: dir === "desc" } : null;
}

/** The next order when a header is clicked: ascending, descending, then most urgent first. */
export function nextSort(sort: string, header: string, ctx: BlockContext): string {
  const column = TABLE_COLUMNS.find((c) => ctx.t(`table.${c}`) === header);
  if (!column) return sort;
  const cur = parseSort(sort);
  if (!cur || cur.column !== column) return `${column}:asc`;
  return cur.desc ? "" : `${column}:desc`;
}

function renderTable(sc: Scene): UiNode {
  const { state, ui, ctx } = sc;
  const columns = tableColumns(sc);
  const sort = parseSort(state.sort);
  const ordered = [...sc.visible];
  if (sort) {
    const cmp = compareBy(sc, sort.column);
    ordered.sort((a, b) => (sort.desc ? -cmp(a, b) : cmp(a, b)));
  }
  const rows: TableDataRow[] = ordered.map((s) => {
    const cells = tableCells(sc, s);
    const phase = phaseOf(s);
    const badges: UiBadge[] = [];
    const tool = approvalTool(s);
    if (tool) badges.push({ text: tool, icon: "shield-alert", tone: "warning", variant: "soft" });
    if (s.yolo) badges.push({ text: ctx.t("badge.yolo"), tone: "danger", variant: "outline" });
    return {
      id: sessionNodeId(s.id),
      cells: columns.map((c) => sanitizeText(cells[c], 200) || "—"),
      // Only what needs the user stands out; the rest reads as plain rows.
      tone: phase === "attention" ? sessionTone(s) : phase === "saved" ? "muted" : "",
      badges,
    };
  });
  return ui.table(
    columns.map((c) => ctx.t(`table.${c}`)),
    rows,
    {
      key: "sessions-table",
      variant: "striped",
      grow: 1,
      value: sort && columns.includes(sort.column) ? `${ctx.t(`table.${sort.column}`)}:${sort.desc ? "desc" : "asc"}` : "",
      description: ctx.t("table.hint"),
      contextMenu: SESSION_MENU,
      onChange: ["sortBy"],
      onTap: ["select"],
    },
  );
}

// ---------------------------------------------------------------------------
// Inspector
// ---------------------------------------------------------------------------

function sessionRow(sc: Scene, s: MergedSession, prefix: string, detail: string): UiNode {
  const { ui, ctx } = sc;
  const nodeId = sessionNodeId(s.id);
  const phase = phaseOf(s);
  const held = phase === "saved" ? "" : elapsed(sc, sc.since(s));
  return ui.row(
    [
      ui.icon(agentIcon(s.agent), { size: "small", tone: sessionTone(s) }),
      ui.column(
        [ui.text(sessionLabel(s), { weight: "medium" }), ui.text(sanitizeText(detail, 160) || agentLabel(s), { size: "small", tone: "muted" })],
        { grow: 1, gap: 1 },
      ),
      ...(held ? [ui.text(held, { size: "small", variant: "mono", tone: phase === "attention" ? "warning" : "muted", tooltip: statusLine(sc, s) })] : []),
      ui.button("", {
        key: key(`${prefix}-open`, s.id),
        icon: "arrow-right",
        variant: "ghost",
        size: "small",
        tooltip: ctx.t("action.open"),
        onTap: ["openSession", s.id],
      }),
    ],
    { key: key(prefix, s.id), gap: 8, size: "small", onTap: ["select", nodeId], contextMenu: SESSION_MENU, contextArg: nodeId },
  );
}

function sessionList(
  sc: Scene,
  list: readonly MergedSession[],
  prefix: string,
  detail: (s: MergedSession) => string,
  limit: number = MAX_LIST_ROWS,
): UiNode[] {
  const rows = list.slice(0, limit).map((s) => sessionRow(sc, s, prefix, detail(s)));
  if (list.length > rows.length) rows.push(sc.ui.text(sc.ctx.t("list.more", { n: list.length - rows.length }), { size: "small", tone: "muted" }));
  return rows;
}

function messageRows(sc: Scene, messages: readonly RecordedMessage[], prefix: string): UiNode[] {
  const { ui } = sc;
  const name = (id: string): string => {
    const s = sc.byId.get(id);
    return s ? sessionLabel(s) : sanitizeText(id.slice(0, 8), 16) || "?";
  };
  return messages.map((msg, i) =>
    ui.column(
      [
        ui.row(
          [
            ui.text(sanitizeText(`${name(msg.from)} → ${name(msg.to)}`, 120), { size: "small", weight: "medium", grow: 1 }),
            ui.text(ago(sc, msg.at), { size: "small", tone: "muted" }),
          ],
          { gap: 6 },
        ),
        ui.text(sanitizeText(msg.text, 240) || "…", { size: "small", tone: "muted" }),
      ],
      { key: `${prefix}-${i}`, gap: 2 },
    ),
  );
}

/** The queue: who needs the user, longest wait first, then who is working and who is idle. */
function queueCards(sc: Scene): UiNode[] {
  const { state, ui, ctx } = sc;
  const live = sc.all.filter((s) => matchesQuery(s, state.query, sc.machineOf.get(s.id)?.name || "")).sort(byUrgency(sc.since));
  const needsYou = live.filter((s) => phaseOf(s) === "attention");
  const working = live.filter((s) => phaseOf(s) === "working");
  const idle = live.filter((s) => phaseOf(s) === "idle");

  const out: UiNode[] = [];
  if (needsYou.length > 0) {
    out.push(
      ui.card(sessionList(sc, needsYou, "ov-need", (s) => `${attentionReason(sc, s)} · ${projectName(sc, s)}`, MAX_QUEUE_ROWS), {
        key: "ov-attention",
        text: ctx.t("overview.attention"),
        icon: "shield-alert",
        tone: "warning",
        variant: "soft",
        gap: 6,
        badges: [{ text: String(needsYou.length), tone: "warning", variant: "solid" }],
      }),
    );
  } else {
    out.push(
      ui.alert(ctx.t("overview.clearTitle"), {
        key: "ov-clear",
        icon: "circle-check",
        tone: "success",
        variant: "soft",
        description: ctx.t(sc.all.some((s) => phaseOf(s) !== "saved") ? "overview.clearDesc" : "overview.noneDesc"),
      }),
    );
  }
  if (working.length > 0) {
    out.push(
      ui.card(sessionList(sc, working, "ov-work", (s) => `${agentLabel(s)} · ${projectName(sc, s)}`, MAX_QUEUE_ROWS), {
        key: "ov-working",
        text: ctx.t("overview.working"),
        icon: "loader-circle",
        gap: 6,
        badges: [{ text: String(working.length), tone: "accent", variant: "soft" }],
      }),
    );
  }
  if (idle.length > 0) {
    out.push(
      ui.card(
        sessionList(sc, idle, "ov-idle", (s) => `${statusWord(sc, statusToken(s))} · ${agentLabel(s)} · ${projectName(sc, s)}`, MAX_QUEUE_ROWS),
        {
          key: "ov-idle",
          text: ctx.t("overview.idle"),
          icon: "circle-check",
          gap: 6,
          badges: [{ text: String(idle.length), tone: "muted", variant: "soft" }],
        },
      ),
    );
  }
  return out;
}

function overviewInspector(sc: Scene): UiNode[] {
  const { state, ui, ctx } = sc;
  const recent = (state.messages || []).slice(-5).reverse();
  const out = queueCards(sc);
  out.push(
    ui.card(recent.length > 0 ? messageRows(sc, recent, "ov-msg") : [ui.text(ctx.t("overview.noMessages"), { size: "small", tone: "muted" })], {
      key: "ov-messages",
      text: ctx.t("overview.messages"),
      icon: "messages-square",
      gap: 8,
    }),
  );
  return out;
}

function peekCard(sc: Scene, s: MergedSession): UiNode {
  const { state, ui, ctx } = sc;
  const peek = state.peek && state.peek.sessionId === s.id ? state.peek : null;
  let body: UiNode[];
  if (!peek) {
    body = [ui.skeleton({ variant: "text" }), ui.skeleton({ variant: "text", size: "small" })];
  } else if (!peek.supported) {
    body = [ui.text(ctx.t("peek.unsupported"), { size: "small", tone: "muted" })];
  } else if (peek.items.length === 0) {
    body = [ui.text(ctx.t("peek.empty"), { size: "small", tone: "muted" })];
  } else {
    body = peek.items.map((item, i) => {
      const isTool = item.role === "tool";
      const who = isTool ? item.tool || ctx.t("peek.tool") : ctx.t(item.role === "user" ? "peek.user" : "peek.agent");
      const tone: Tone = item.error ? "danger" : item.pending ? "warning" : isTool ? "muted" : item.role === "user" ? "accent" : "";
      return ui.row(
        [
          ui.icon(isTool ? (item.pending ? "loader-circle" : "square-terminal") : item.role === "user" ? "user" : agentIcon(s.agent), {
            size: "small",
            tone,
          }),
          ui.column(
            [
              ui.text(sanitizeText(who, 48), { size: "small", weight: "medium", tone }),
              ui.text(item.text || "…", { size: "small", variant: isTool ? "mono" : "", tone: isTool ? "muted" : "" }),
            ],
            { grow: 1, gap: 1 },
          ),
        ],
        { key: `peek-${i}`, gap: 8 },
      );
    });
  }
  return ui.card(body, {
    key: "insp-peek",
    text: ctx.t("peek.title"),
    icon: "history",
    gap: 8,
    badges: peek && peek.supported && peek.at > 0 ? [{ text: ago(sc, peek.at), tone: "muted", variant: "mono" }] : [],
  });
}

function sessionInspector(sc: Scene, s: MergedSession): UiNode[] {
  const { ui, ctx } = sc;
  const phase = phaseOf(s);
  const machine = sc.machineOf.get(s.id);
  const parent = s.parentSessionId ? sc.byId.get(s.parentSessionId) : undefined;
  const kids = sc.children.get(s.id) || [];
  const related = (sc.state.messages || []).filter((m) => m.from === s.id || m.to === s.id).slice(-4).reverse();
  const live = phase !== "saved";

  const chips: UiNode[] = [
    ui.pill(statusLine(sc, s), { tone: sessionTone(s), variant: phase === "attention" ? "solid" : "soft" }),
    ui.chip(agentLabel(s), { icon: agentIcon(s.agent), variant: "soft" }),
  ];
  if (s.yolo) chips.push(ui.pill(ctx.t("badge.yolo"), { tone: "danger", variant: "outline", icon: "zap", tooltip: ctx.t("badge.yoloTip") }));
  const sandbox = sanitizeText(s.sandbox, 24);
  if (sandbox) chips.push(ui.pill(sandbox, { tone: "muted", variant: "outline", icon: "shield", tooltip: ctx.t("badge.sandboxTip") }));

  const actions: UiNode[] = [
    ui.button(ctx.t("action.open"), {
      key: "btn-jump-session",
      icon: "external-link",
      variant: "primary",
      tone: phase === "attention" ? "warning" : "",
      grow: 1,
      onTap: ["openSession", s.id],
    }),
  ];
  if (live) {
    actions.push(
      ui.button("", {
        key: "btn-subagent",
        icon: "git-fork",
        variant: "outline",
        tooltip: ctx.t("action.subagent"),
        onTap: ["askSubagent", s.id],
      }),
    );
  }
  actions.push(ui.button("", { key: "btn-copy-sid", icon: "copy", variant: "outline", tooltip: ctx.t("action.copyId"), onTap: ["copySessionId", s.id] }));
  if (live && sc.owned.has(s.id)) {
    actions.push(ui.button("", { key: "btn-stop", icon: "trash-2", variant: "outline", tone: "danger", tooltip: ctx.t("action.stop"), onTap: ["askStop", s.id] }));
  }

  const head: UiNode[] = [ui.wrap(chips, { gap: 6 })];
  if (phase === "attention") {
    head.push(
      ui.alert(attentionReason(sc, s), {
        key: "insp-attention",
        icon: "shield-alert",
        tone: statusToken(s) === "error" ? "danger" : "warning",
        variant: "soft",
        description: ctx.t("attention.since", { d: elapsed(sc, sc.since(s)) || ctx.t("dur.now") }),
      }),
    );
  }
  head.push(ui.row(actions, { gap: 6 }));
  if (live) {
    head.push(
      ui.row(
        [
          ui.input("", {
            key: "quick-msg",
            placeholder: ctx.t("quick.placeholder"),
            icon: "message-square",
            grow: 1,
            onSubmit: ["quickSend", s.id],
          }),
          ui.button("", { key: "btn-quick-send", icon: "send-horizontal", variant: "ghost", tooltip: ctx.t("quick.send"), onTap: ["quickSend", s.id] }),
        ],
        { key: `compose-${sc.state.composeSeq || 0}`, gap: 6 },
      ),
    );
  }

  const details: KVItem[] = [
    { key: ctx.t("detail.project"), value: projectName(sc, s), icon: "folder" },
    ...(s.project ? [{ key: ctx.t("detail.path"), value: sanitizeText(s.project, 512), mono: true, copyable: true }] : []),
    ...(s.branch ? [{ key: ctx.t("detail.branch"), value: sanitizeText(s.branch, 128), icon: "git-branch", mono: true, copyable: true }] : []),
    ...(machine ? [{ key: ctx.t("detail.machine"), value: machine.name, icon: osIcon(machine.os) }] : []),
    ...(Number(s.startedAt) > 0 ? [{ key: ctx.t("detail.started"), value: ago(sc, Number(s.startedAt)) }] : []),
    ...(Number(s.lastActivityAt) > 0 ? [{ key: ctx.t("detail.active"), value: ago(sc, Number(s.lastActivityAt)) }] : []),
    { key: ctx.t("detail.sessionId"), value: sanitizeText(s.id, 128) || "session", mono: true, copyable: true },
  ];

  const out: UiNode[] = [
    ui.card(head, { key: "insp-sess-card", text: sessionLabel(s), icon: agentIcon(s.agent), gap: 10 }),
    ...(live ? [peekCard(sc, s)] : []),
    ui.kv(details, { key: "insp-details", text: ctx.t("detail.title"), variant: "compact" }),
  ];
  if (parent || kids.length > 0) {
    const rows: UiNode[] = [];
    if (parent) rows.push(sessionRow(sc, parent, "lin-parent", `${ctx.t("lineage.parent")} · ${statusWord(sc, statusToken(parent))}`));
    rows.push(...sessionList(sc, [...kids].sort(byUrgency(sc.since)), "lin-child", (c) => `${ctx.t("lineage.child")} · ${statusWord(sc, statusToken(c))}`));
    out.push(
      ui.card(rows, {
        key: "insp-lineage",
        text: ctx.t("lineage.title"),
        icon: "git-fork",
        gap: 6,
        badges: kids.length > 0 ? [{ text: String(kids.length), tone: "muted", variant: "soft" }] : [],
      }),
    );
  }
  if (related.length > 0) {
    out.push(ui.card(messageRows(sc, related, "insp-msg"), { key: "insp-sess-msgs", text: ctx.t("overview.messages"), icon: "messages-square", gap: 8 }));
  }
  return out;
}

function projectInspector(sc: Scene, project: ProjectGroup, machine: MachineGroup): UiNode[] {
  const { ui, ctx } = sc;
  const details: KVItem[] = [
    ...(project.path ? [{ key: ctx.t("detail.path"), value: sanitizeText(project.path, 512), mono: true, copyable: true }] : []),
    { key: ctx.t("detail.machine"), value: machine.name, icon: osIcon(machine.os) },
    { key: ctx.t("detail.agents"), value: ctx.t("project.summary", { running: project.running, working: project.working, attention: project.attention }) },
  ];
  return [
    ui.card(
      [
        ui.kv(details, { key: "insp-proj-kv", variant: "compact" }),
        ui.button(ctx.t("action.filterProject"), {
          key: "btn-filter-project",
          icon: "search",
          variant: "outline",
          size: "small",
          disabled: !project.name,
          onTap: ["setQuery", project.name],
        }),
      ],
      { key: "insp-proj-card", text: project.name, icon: "folder", gap: 10, badges: [{ text: String(project.sessions.length), tone: "accent", variant: "soft" }] },
    ),
    ui.card(sessionList(sc, [...project.sessions].sort(byUrgency(sc.since)), "insp-proj", (s) => `${agentLabel(s)} · ${statusWord(sc, statusToken(s))}`), {
      key: "insp-proj-sessions",
      text: ctx.t("detail.agents"),
      icon: "users",
      gap: 6,
    }),
  ];
}

function machineInspector(sc: Scene, m: MachineGroup): UiNode[] {
  const { ui, ctx } = sc;
  const link = sanitizeText(m.link, 16) || "up";
  const details: KVItem[] = [
    { key: ctx.t("detail.platform"), value: sanitizeText([m.os || "—", m.arch].filter(Boolean).join(" / "), 64) || "—", mono: true },
    { key: ctx.t("detail.link"), value: link, tone: m.link === "down" ? "danger" : m.link === "up" || !m.link ? "success" : "warning" },
    { key: ctx.t("detail.role"), value: ctx.t(m.self ? "machine.self" : "machine.peer") },
    { key: ctx.t("detail.projects"), value: String(groupByProject(m.sessions, ctx.t("noFolder")).length) },
  ];
  return [
    ui.card([ui.kv(details, { key: "insp-mach-kv", variant: "compact" })], { key: "insp-mach-card", text: m.name, icon: osIcon(m.os), gap: 10 }),
    ui.card(sessionList(sc, [...m.sessions].sort(byUrgency(sc.since)), "insp-mach", (s) => `${projectName(sc, s)} · ${statusWord(sc, statusToken(s))}`), {
      key: "insp-mach-sessions",
      text: ctx.t("detail.agents"),
      icon: "users",
      gap: 6,
      badges: [{ text: String(m.sessions.length), tone: "muted", variant: "soft" }],
    }),
  ];
}

function renderInspector(sc: Scene, model: MapModel | null): UiNode {
  const { state, ui, ctx } = sc;
  const sessionId = sessionIdOfNode(state.selected);
  const session = sessionId ? sc.byId.get(sessionId) : undefined;
  const project = model?.projects.get(state.selected);
  const machine = model?.machines.get(state.selected);
  let body: UiNode[];
  let kind = "overview";
  if (session) {
    body = sessionInspector(sc, session);
    kind = "session";
  } else if (project) {
    body = projectInspector(sc, project.project, project.machine);
    kind = "project";
  } else if (machine) {
    body = machineInspector(sc, machine);
    kind = "machine";
  } else {
    body = overviewInspector(sc);
  }
  const selected = kind !== "overview";
  return ui.scroll(
    [
      ui.column(
        [
          ...(selected
            ? [
                ui.button(ctx.t("inspector.back"), {
                  key: "btn-insp-back",
                  icon: "arrow-left",
                  variant: "ghost",
                  size: "small",
                  onTap: ["select", ""],
                }),
              ]
            : []),
          ...body,
        ],
        { key: `insp-${kind}`, gap: 10 },
      ),
    ],
    { key: "inspector-scroll", grow: 1 },
  );
}

// ---------------------------------------------------------------------------
// Menus and dialogs
// ---------------------------------------------------------------------------

function renderMenus(sc: Scene, model: MapModel | null): UiNode[] {
  const { ui, ctx } = sc;
  const menus: UiNode[] = [
    ui.contextMenu(SESSION_MENU, [
      ui.menuItem(ctx.t("action.open"), { key: "ctx-open", icon: "external-link", onTap: ["ctxOpenSession"] }),
      ui.menuItem(ctx.t("action.message"), { key: "ctx-send", icon: "message-square", onTap: ["ctxMessage"] }),
      ui.menuItem(ctx.t("action.subagent"), { key: "ctx-subagent", icon: "git-fork", onTap: ["ctxSubagent"] }),
      ui.divider(),
      ui.menuItem(ctx.t("action.copyId"), { key: "ctx-copy", icon: "copy", onTap: ["ctxCopyId"] }),
    ]),
  ];
  if (model && model.sessions.size > 0) {
    // On the map the window adds its own Open, Send, Subagent and Kill to a
    // session's menu; these are the plugin's own, which it lacks.
    menus.push(
      ui.contextMenu(MAP_SESSION_MENU, [
        ui.menuItem(ctx.t("action.quickMessage"), { key: "map-ctx-send", icon: "message-square", onTap: ["ctxMessage"] }),
        ui.menuItem(ctx.t("action.copyId"), { key: "map-ctx-copy", icon: "copy", onTap: ["ctxCopyId"] }),
      ]),
    );
  }
  if (model && model.projects.size > 0) {
    menus.push(
      ui.contextMenu(PROJECT_MENU, [
        ui.menuItem(ctx.t("action.filterProject"), { key: "proj-ctx-filter", icon: "search", onTap: ["ctxFilterProject"] }),
        ui.menuItem(ctx.t("action.copyPath"), { key: "proj-ctx-copy", icon: "copy", onTap: ["ctxCopyProjectPath"] }),
      ]),
    );
  }
  return menus;
}

function renderDialog(sc: Scene): UiNode | null {
  const { state, ui, ctx } = sc;
  const modal = state.modal;
  if (!modal) return null;
  const cancel = ui.button(ctx.t("dialog.cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeModal"] });
  if (modal.kind === "stop") {
    const s = sc.byId.get(modal.sessionId);
    return ui.dialog(
      ctx.t("dialog.stopTitle"),
      [
        ui.text(ctx.t("dialog.stopBody", { name: s ? sessionLabel(s) : sanitizeText(modal.sessionId, 32) })),
        ui.row([ui.spacer(), cancel, ui.button(ctx.t("action.stop"), { key: "dlg-submit", variant: "danger", icon: "trash-2", onTap: ["submitModal"] })], {
          gap: 8,
        }),
      ],
      { key: "action-dialog", variant: "danger", onChange: ["closeModal"] },
    );
  }
  const target = sc.byId.get(modal.kind === "message" ? modal.sessionId : modal.parentSessionId);
  const name = target ? sessionLabel(target) : "";
  const isMessage = modal.kind === "message";
  return ui.dialog(
    ctx.t(isMessage ? "dialog.messageTitle" : "dialog.subagentTitle"),
    [
      ui.textarea(sanitizeInline(state.modalText), {
        key: "dlg-input",
        placeholder: ctx.t(isMessage ? "dialog.messagePlaceholder" : "dialog.subagentPlaceholder"),
        autoFocus: true,
        onChange: ["setModalText"],
        onSubmit: ["submitModal"],
      }),
      ui.row(
        [
          ui.spacer(),
          cancel,
          ui.button(ctx.t(isMessage ? "dialog.send" : "dialog.start"), {
            key: "dlg-submit",
            variant: "primary",
            icon: isMessage ? "send-horizontal" : "git-fork",
            onTap: ["submitModal"],
          }),
        ],
        { gap: 8 },
      ),
    ],
    {
      key: "action-dialog",
      description: isMessage
        ? ctx.t("dialog.messageDesc", { name })
        : ctx.t("dialog.subagentDesc", { name, agent: sanitizeText(modal.kind === "subagent" ? modal.agent : "", 24) }),
      onChange: ["closeModal"],
    },
  );
}

// ---------------------------------------------------------------------------
// Root
// ---------------------------------------------------------------------------

export function render(state: MapState, ui: Ui, ctx: BlockContext): UiNode {
  const sc = buildScene(state, ui, ctx);
  const model = state.view === "map" ? buildMapModel(sc) : null;

  let main: UiNode;
  if (sc.visible.length === 0) main = renderEmpty(sc);
  else if (model) main = renderMap(sc, model);
  else if (state.view === "board") main = renderBoard(sc);
  else if (state.view === "timeline") main = renderTimeline(sc);
  else main = renderTable(sc);

  const root: UiNode[] = [renderToolbar(sc), renderFacets(sc), main, ...renderMenus(sc, model)];
  const dialog = renderDialog(sc);
  if (dialog) root.push(dialog);
  return ui.column(root, { fill: true, gap: 8 });
}

/**
 * The inspector block, the map's aside: the queue of who needs the user
 * until something is selected, then that session, project or machine. The
 * selection and the filter are the plugin's (see main.ts), so it follows
 * the map wherever the window puts the two.
 */
export function renderAside(state: MapState, ui: Ui, ctx: BlockContext): UiNode {
  const sc = buildScene(state, ui, ctx);
  // A project's or a machine's card is looked up on the map it is a card of.
  const model = sessionIdOfNode(state.selected) || !state.selected ? null : buildMapModel(sc);
  const root: UiNode[] = [renderInspector(sc, model), ...renderMenus(sc, null)];
  const dialog = renderDialog(sc);
  if (dialog) root.push(dialog);
  return ui.column(root, { fill: true, gap: 8 });
}

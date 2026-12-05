// Kanban board plugin for mako (v0.4.0, project-scoped + SQLite P2P CRDT sync):
// - Project-scoped: each project has its own isolated SQLite database synced
//   across paired Mako nodes via CRDT-replicated rows (`db` + `db:sync`).
// - Drag cards onto any column to move them, or onto another card to reorder.
// - Explicit ui.card, per-column ui.scroll, inline ui.textarea note editing,
//   ui.tabs compact switcher, dragGroup/dropAccept filtering, and live form
//   value reading via ctx.values.
// - Exposes project-scoped MCP tools (plugin_kanban_list_cards, add_card,
//   move_card) so running agents read and update only their own project's board.

import type {
  BlockContext,
  Mako,
  Plugin,
  ScopeContext,
  Tone,
  Ui,
  UiNode,
} from "@mako/plugin";

const STORAGE_KEY = "board:v1";
const CARDS_TABLE = "cards";

type ColumnId = "todo" | "doing" | "review" | "done";
type Priority = "low" | "medium" | "high";
type ViewMode = "board" | "compact";

interface ColumnDef {
  readonly id: ColumnId;
  readonly title: string;
  readonly tone: Tone;
  readonly icon: string;
}

interface Card {
  id: string;
  pos: number;
  col: ColumnId;
  title: string;
  priority: Priority;
  tag: string;
  note: string;
  sessionId: string;
}

interface BoardSession {
  id: string;
  name: string;
  agent: string;
  status: string;
}

interface BoardSnapshot {
  viewMode: ViewMode;
  cards: Card[];
}

interface BoardState extends BoardSnapshot {
  draft: string;
  draftPriority: Priority;
  selectedId: string;
  activeCol: ColumnId;
  sessions: BoardSession[];
  notice: string;
}

interface LegacyBoard {
  viewMode?: unknown;
  seeded?: unknown;
  cards?: unknown;
}

const COLUMNS: readonly ColumnDef[] = [
  { id: "todo", title: "Todo", tone: "muted", icon: "circle" },
  { id: "doing", title: "In Progress", tone: "accent", icon: "play" },
  { id: "review", title: "Review", tone: "warning", icon: "eye" },
  { id: "done", title: "Done", tone: "success", icon: "circle-check" },
];

const PRIORITIES: readonly Priority[] = ["low", "medium", "high"];
const PRIORITY_TONES: Record<Priority, Tone> = { low: "faint", medium: "accent", high: "danger" };
const STATUS_TONES: Record<string, Tone> = { working: "accent", waiting: "warning", idle: "muted", done: "success" };

function isColumnId(v: unknown): v is ColumnId {
  return COLUMNS.some((c) => c.id === v);
}

function isPriority(v: unknown): v is Priority {
  return PRIORITIES.includes(v as Priority);
}

function defaultCards(): Card[] {
  return [
    { id: "c1", pos: 1, col: "todo", title: "Draft API spec", priority: "high", tag: "design", note: "Outline request/response fields before coding.", sessionId: "" },
    { id: "c2", pos: 2, col: "todo", title: "Add integration tests", priority: "medium", tag: "qa", note: "Cover drag-and-drop and persistence flows.", sessionId: "" },
    { id: "c3", pos: 3, col: "doing", title: "Build Kanban prototype", priority: "high", tag: "plugin", note: "Drag cards between columns or onto another card to reorder.", sessionId: "" },
    { id: "c4", pos: 4, col: "review", title: "Polish mobile transitions", priority: "medium", tag: "android", note: "Verify back navigation animation feels crisp.", sessionId: "" },
    { id: "c5", pos: 5, col: "done", title: "Enable plugin drag & drop", priority: "low", tag: "core", note: "Added drag and onDrop to the UI block vocabulary.", sessionId: "" },
  ];
}

function nextCardId(cards: readonly Card[]): string {
  let max = 0;
  for (const c of cards) {
    const m = /^c(\d+)$/.exec(c.id);
    if (m) max = Math.max(max, Number(m[1]));
  }
  return `c${max + 1}`;
}

async function ensureSchema(ctx: ScopeContext): Promise<void> {
  await ctx.db.syncEnable(CARDS_TABLE);
  await ctx.db.exec(`CREATE INDEX IF NOT EXISTS idx_cards_col ON ${CARDS_TABLE}(json_extract(doc, '$.col'))`);
}

function normalizePositions(cards: Card[]): void {
  for (let i = 0; i < cards.length; i++) {
    cards[i].pos = i + 1;
  }
}

async function saveCard(card: Card, ctx: ScopeContext): Promise<void> {
  await ensureSchema(ctx);
  await ctx.db.syncPut(CARDS_TABLE, card.id, card);
}

async function saveBoard(s: BoardSnapshot, ctx: ScopeContext): Promise<void> {
  await ensureSchema(ctx);
  normalizePositions(s.cards);
  for (const card of s.cards) {
    await ctx.db.syncPut(CARDS_TABLE, card.id, card);
  }
  await ctx.storage.setItem(STORAGE_KEY, JSON.stringify({ viewMode: s.viewMode, seeded: true }));
}

async function readCardsFromDB(ctx: ScopeContext): Promise<Card[]> {
  await ensureSchema(ctx);
  const res = await ctx.db.query(
    `SELECT id, doc FROM ${CARDS_TABLE} WHERE deleted = 0 ORDER BY CAST(COALESCE(json_extract(doc, '$.pos'), 0) AS REAL), id`,
  );
  const cards: Card[] = [];
  for (const row of res.rows ?? []) {
    try {
      const parsed = JSON.parse(String(row.doc ?? "{}")) as Record<string, unknown>;
      cards.push({
        id: String(row.id ?? ""),
        pos: Number(parsed.pos) || 0,
        col: isColumnId(parsed.col) ? parsed.col : "todo",
        title: String(parsed.title ?? ""),
        priority: isPriority(parsed.priority) ? parsed.priority : "medium",
        tag: String(parsed.tag ?? ""),
        note: String(parsed.note ?? ""),
        sessionId: String(parsed.sessionId ?? ""),
      });
    } catch {
      // Ignore malformed row JSON.
    }
  }
  return cards;
}

async function refreshSessions(mako: Mako, s: BoardState): Promise<void> {
  try {
    const res = await mako.sessions.listSessions();
    s.sessions = (res.sessions ?? [])
      .filter((x) => x.state === "running" && Boolean(x.id))
      .map((x) => {
        const id = x.id ?? "";
        return {
          id,
          name: x.name || id.slice(0, 8),
          agent: x.agent ?? "",
          status: x.status ?? "",
        };
      });
  } catch {
    s.sessions = [];
  }
}

async function readBoard(ctx: ScopeContext): Promise<BoardSnapshot> {
  const modeSetting = await ctx.settings.getSetting("view_mode");
  const fallbackMode: ViewMode = modeSetting.setting?.text === "compact" ? "compact" : "board";
  const stored = await ctx.storage.getItem(STORAGE_KEY);
  let legacy: LegacyBoard | null = null;
  if (stored.found && stored.value) {
    try {
      legacy = JSON.parse(stored.value) as LegacyBoard;
    } catch {
      legacy = null;
    }
  }
  const viewMode: ViewMode = legacy?.viewMode === "compact"
    ? "compact"
    : (legacy?.viewMode === "board" ? "board" : fallbackMode);
  const s: BoardSnapshot = { viewMode, cards: [] };
  const dbCards = await readCardsFromDB(ctx);
  if (dbCards.length > 0) {
    s.cards = dbCards;
  } else if (legacy && Array.isArray(legacy.cards) && legacy.cards.length > 0) {
    // One-time migration from v0.3.0 KV storage into synced SQLite table.
    s.cards = (legacy.cards as Record<string, unknown>[]).map((c, idx) => ({
      id: String(c.id ?? `c${idx + 1}`),
      pos: Number(c.pos) || idx + 1,
      col: isColumnId(c.col) ? c.col : "todo",
      title: String(c.title ?? ""),
      priority: isPriority(c.priority) ? c.priority : "medium",
      tag: String(c.tag ?? ""),
      note: String(c.note ?? ""),
      sessionId: String(c.sessionId ?? ""),
    }));
    await saveBoard(s, ctx);
  } else if (!legacy || !legacy.seeded) {
    const anyRow = await ctx.db.query(`SELECT COUNT(*) AS n FROM ${CARDS_TABLE}`);
    const totalRows = anyRow.rows?.[0] ? Number(anyRow.rows[0].n) : 0;
    if (totalRows === 0) {
      s.cards = defaultCards();
      await saveBoard(s, ctx);
    } else {
      s.cards = [];
    }
  } else {
    s.cards = [];
  }
  return s;
}

async function load(mako: Mako, s: BoardState, ctx: BlockContext): Promise<void> {
  Object.assign(s, await readBoard(ctx));
  await refreshSessions(mako, s);
}

function moveCard(s: BoardSnapshot, cardId: string, targetCol: ColumnId, beforeCardId: string): boolean {
  const idx = s.cards.findIndex((c) => c.id === cardId);
  if (idx < 0) return false;
  if (beforeCardId && beforeCardId === cardId) return false;
  const [card] = s.cards.splice(idx, 1);
  card.col = targetCol;
  if (beforeCardId) {
    const targetIdx = s.cards.findIndex((c) => c.id === beforeCardId);
    if (targetIdx >= 0) {
      s.cards.splice(targetIdx, 0, card);
      return true;
    }
  }
  s.cards.push(card);
  return true;
}

function sessionFor(s: BoardState, sessionId: string): BoardSession | null {
  if (!sessionId) return null;
  return s.sessions.find((x) => x.id === sessionId) ?? null;
}

function renderCard(s: BoardState, ui: Ui, card: Card): UiNode {
  const colIdx = COLUMNS.findIndex((c) => c.id === card.col);
  const selected = s.selectedId === card.id;
  const sess = sessionFor(s, card.sessionId);

  const meta: UiNode[] = [
    ui.pill(card.priority, { tone: PRIORITY_TONES[card.priority] || "muted" }),
  ];
  if (card.tag) meta.push(ui.chip(card.tag));
  if (sess) {
    meta.push(ui.pill(`${sess.name} · ${sess.status}`, { tone: STATUS_TONES[sess.status] || "muted" }));
  }

  const body: UiNode[] = [
    ui.row([
      ui.text(card.title, { weight: selected ? "semibold" : "medium" }).grow(),
      ui.icon("grip-vertical", { size: "small", tone: "faint" }),
    ], { gap: 6 }),
    ui.row(meta, { gap: 6 }),
  ];

  if (selected) {
    body.push(ui.textarea(card.note || "", {
      key: `note-${card.id}`,
      placeholder: "Add notes or acceptance criteria…",
      onChange: ["saveNote", card.id],
    }));
    const actions: UiNode[] = [];
    if (colIdx > 0) {
      actions.push(ui.button("←", { key: "prev", onTap: ["step", card.id, -1] }));
    }
    if (colIdx >= 0 && colIdx < COLUMNS.length - 1) {
      actions.push(ui.button("→", { key: "next", onTap: ["step", card.id, 1] }));
    }
    actions.push(ui.button("Priority", { key: "prio", onTap: ["cyclePriority", card.id] }));
    if (s.sessions.length > 0) {
      actions.push(ui.button("Send to agent", { key: "send", icon: "send", tone: "accent", onTap: ["dispatch", card.id] }));
    }
    actions.push(ui.button("Delete", { key: "del", icon: "trash-2", tone: "danger", onTap: ["remove", card.id] }));
    body.push(ui.divider());
    body.push(ui.row(actions, { gap: 6 }));
  }

  return ui.card(body, {
    key: card.id,
    gap: 6,
    drag: card.id,
    dragGroup: "card",
    dropAccept: ["card"],
    onTap: ["select", card.id],
    onDrop: ["moveBefore", card.col, card.id],
  });
}

function renderColumn(s: BoardState, ui: Ui, col: ColumnDef): UiNode {
  const cards = s.cards.filter((c) => c.col === col.id);
  const listItems: UiNode[] = cards.length === 0
    ? [ui.text("Drop a card here", { key: "empty", size: "small", tone: "faint" })]
    : cards.map((card) => renderCard(s, ui, card));

  return ui.column([
    ui.row([
      ui.icon(col.icon, { size: "small", tone: col.tone }),
      ui.text(col.title, { weight: "semibold" }).grow(),
      ui.pill(String(cards.length), { tone: col.tone }),
    ], { key: "head", gap: 6 }),
    ui.divider({ key: "div" }),
    ui.scroll(listItems, { key: "cards", gap: 8, maxHeight: 420 }),
  ], {
    key: `col-${col.id}`,
    gap: 8,
    grow: 1,
    dropAccept: ["card"],
    onDrop: ["moveToColumn", col.id],
  });
}

function render(s: BoardState, ui: Ui, ctx: BlockContext): UiNode {
  const total = s.cards.length;
  const doneCount = s.cards.filter((c) => c.col === "done").length;
  const progress = total > 0 ? doneCount / total : 0;
  const heading = ctx.projectName
    ? `Kanban · ${ctx.projectName} · ${doneCount}/${total} done`
    : `Kanban · ${doneCount}/${total} done`;

  const header = ui.row([
    ui.icon("columns-3", { tone: "accent" }),
    ui.text(heading, { weight: "semibold" }).grow(),
    ui.button(s.viewMode === "compact" ? "Board" : "Compact", {
      key: "mode",
      onTap: ["toggleView"],
    }),
  ], { key: "header", gap: 8 });

  const addBar = ui.row([
    ui.input(s.draft, {
      key: "draft",
      placeholder: "Add a card to Todo…",
      grow: 1,
      onChange: ["setDraft"],
      onSubmit: ["addCard"],
    }),
    ui.select(s.draftPriority, [...PRIORITIES], {
      key: "draft-priority",
      onChange: ["setDraftPriority"],
    }),
    ui.button("Add", {
      key: "add-btn",
      icon: "plus",
      tone: "accent",
      onTap: ["addFromButton"],
    }),
  ], { key: "addbar", gap: 8 });

  const rows: UiNode[] = [header, ui.progress(progress, { key: "progress" }), addBar];
  if (s.notice) {
    rows.push(ui.text(s.notice, { key: "notice", size: "small", tone: "accent" }));
  }

  if (s.viewMode === "compact") {
    const activeCol = COLUMNS.find((c) => c.id === s.activeCol) ?? COLUMNS[0];
    const tabLabels = COLUMNS.map((c) => {
      const count = s.cards.filter((x) => x.col === c.id).length;
      return `${c.title} (${count})`;
    });
    const activeLabel = tabLabels[COLUMNS.indexOf(activeCol)] ?? tabLabels[0];
    rows.push(ui.tabs(activeLabel, tabLabels, { key: "col-tabs", onChange: ["pickColLabel"] }));
    rows.push(renderColumn(s, ui, activeCol));
  } else {
    rows.push(ui.row(COLUMNS.map((c) => renderColumn(s, ui, c)), { key: "columns", gap: 10 }));
  }

  return ui.column(rows, { gap: 10 });
}

const plugin: Plugin = {
  activate(mako) {
    mako.blocks.register<BoardState>("board", {
      state: {
        cards: [],
        draft: "",
        draftPriority: "medium",
        selectedId: "",
        activeCol: "todo",
        viewMode: "board",
        sessions: [],
        notice: "",
      },
      refresh: 30,
      subscribes: (_s, ctx) => [
        { topic: "session.status", reload: true },
        { topic: "session.started", reload: true },
        { topic: "session.ended", reload: true },
        { topic: "db.synced", filter: { scopes: [ctx.scopeKey] }, reload: true },
      ],
      async onEvent(s, ctx, ev) {
        if (ev.topic === "db.synced") {
          const rows = ev.payload.rows ?? 0;
          s.notice = `Synced ${rows} change${rows === 1 ? "" : "s"} from peer.`;
        } else if (ev.topic === "session.status" && ev.payload.status === "done") {
          for (const card of s.cards) {
            if (card.sessionId === ev.session && card.col === "doing") {
              card.col = "review";
              await saveCard(card, ctx);
            }
          }
        }
      },
      load: (s, ctx) => load(mako, s, ctx),
      render,
      on: {
        setDraft(s, _ctx, value: string) {
          s.draft = value;
        },
        setDraftPriority(s, _ctx, value: string) {
          if (isPriority(value)) s.draftPriority = value;
        },
        async addCard(s, ctx, text?: string) {
          const title = String(text ?? s.draft).trim();
          if (!title) return;
          const card: Card = {
            id: nextCardId(s.cards),
            pos: 0,
            col: s.viewMode === "compact" ? s.activeCol : "todo",
            title,
            priority: s.draftPriority || "medium",
            tag: "",
            note: "",
            sessionId: "",
          };
          s.cards.unshift(card);
          s.draft = "";
          s.notice = `Added "${title}".`;
          await saveBoard(s, ctx);
          await mako.log.write({ level: "info", message: `added card ${card.id}: ${title}` });
        },
        async addFromButton(s, ctx) {
          const vals = ctx.values;
          const title = String(vals.draft ?? s.draft ?? "").trim();
          if (!title) return;
          const rawPriority = vals["draft-priority"];
          const card: Card = {
            id: nextCardId(s.cards),
            pos: 0,
            col: s.viewMode === "compact" ? s.activeCol : "todo",
            title,
            priority: isPriority(rawPriority) ? rawPriority : (s.draftPriority || "medium"),
            tag: "",
            note: "",
            sessionId: "",
          };
          s.cards.unshift(card);
          s.draft = "";
          s.notice = `Added "${title}".`;
          await saveBoard(s, ctx);
          await mako.log.write({ level: "info", message: `added card ${card.id}: ${title}` });
        },
        select(s, _ctx, cardId: string) {
          s.selectedId = s.selectedId === cardId ? "" : cardId;
          s.notice = "";
        },
        async saveNote(s, ctx, cardId: string, note?: string) {
          const card = s.cards.find((c) => c.id === cardId);
          if (!card) return;
          card.note = String(note ?? "");
          await saveBoard(s, ctx);
        },
        pickColLabel(s, _ctx, label: string) {
          const col = COLUMNS.find((c) => String(label).startsWith(c.title));
          if (col) s.activeCol = col.id;
        },
        async toggleView(s, ctx) {
          s.viewMode = s.viewMode === "compact" ? "board" : "compact";
          await saveBoard(s, ctx);
        },
        async moveToColumn(s, ctx, colId: string, draggedId: string) {
          if (!isColumnId(colId)) return;
          if (moveCard(s, draggedId, colId, "")) {
            const col = COLUMNS.find((c) => c.id === colId);
            s.notice = `Moved card to ${col ? col.title : colId}.`;
            await saveBoard(s, ctx);
            await mako.log.write({ level: "info", message: `moved ${draggedId} -> ${colId}` });
          }
        },
        async moveBefore(s, ctx, colId: string, beforeCardId: string, draggedId: string) {
          if (!isColumnId(colId)) return;
          if (moveCard(s, draggedId, colId, beforeCardId)) {
            s.notice = "";
            await saveBoard(s, ctx);
          }
        },
        async step(s, ctx, cardId: string, delta: number) {
          const card = s.cards.find((c) => c.id === cardId);
          if (!card) return;
          const idx = COLUMNS.findIndex((c) => c.id === card.col);
          const next = COLUMNS[idx + delta];
          if (!next) return;
          card.col = next.id;
          s.notice = `Moved "${card.title}" to ${next.title}.`;
          await saveBoard(s, ctx);
        },
        async cyclePriority(s, ctx, cardId: string) {
          const card = s.cards.find((c) => c.id === cardId);
          if (!card) return;
          const idx = PRIORITIES.indexOf(card.priority);
          card.priority = PRIORITIES[(idx + 1) % PRIORITIES.length];
          await saveBoard(s, ctx);
        },
        async remove(s, ctx, cardId: string) {
          const idx = s.cards.findIndex((c) => c.id === cardId);
          if (idx < 0) return;
          const [removed] = s.cards.splice(idx, 1);
          if (s.selectedId === cardId) s.selectedId = "";
          s.notice = `Removed "${removed.title}".`;
          await ensureSchema(ctx);
          await ctx.db.syncDelete(CARDS_TABLE, cardId);
          await saveBoard(s, ctx);
        },
        async dispatch(s, ctx, cardId: string) {
          const card = s.cards.find((c) => c.id === cardId);
          if (!card) return;
          await refreshSessions(mako, s);
          const target = s.sessions.find((x) => x.status === "idle") ?? s.sessions[0];
          if (!target) {
            s.notice = "No running agent session available on this node.";
            return;
          }
          const prompt = card.note ? `Kanban task: ${card.title}\n\n${card.note}` : `Kanban task: ${card.title}`;
          await mako.messages.sendMessage({ sessionId: target.id, text: prompt });
          card.sessionId = target.id;
          if (card.col === "todo") card.col = "doing";
          s.notice = `Sent "${card.title}" to ${target.name}.`;
          ctx.toast(s.notice);
          await saveBoard(s, ctx);
        },
      },
    });

    mako.commands.register("reset", async (ctx) => {
      const s = await readBoard(ctx);
      const prevIds = s.cards.map((c) => c.id);
      const fresh = defaultCards();
      const freshIds = new Set(fresh.map((c) => c.id));
      await ensureSchema(ctx);
      for (const oldId of prevIds) {
        if (!freshIds.has(oldId)) await ctx.db.syncDelete(CARDS_TABLE, oldId);
      }
      s.cards = fresh;
      await saveBoard(s, ctx);
      mako.blocks.reload("board", ctx.scopeKey);
      ctx.toast("Kanban reset to demo cards");
    });

    mako.commands.register("toggle-view", async (ctx) => {
      const s = await readBoard(ctx);
      s.viewMode = s.viewMode === "compact" ? "board" : "compact";
      await saveBoard(s, ctx);
      mako.blocks.reload("board", ctx.scopeKey);
    });

    // Project-scoped MCP tools exposed to running agents on this node.
    mako.tools.register("list_cards", async (args, ctx) => {
      const s = await readBoard(ctx);
      const col = args?.column ? String(args.column) : "";
      const cards = col ? s.cards.filter((c) => c.col === col) : s.cards;
      return { project: ctx.projectName || ctx.projectId, columns: COLUMNS.map((c) => c.id), cards };
    });

    mako.tools.register("add_card", async (args, ctx) => {
      const s = await readBoard(ctx);
      const title = String(args?.title ?? "").trim();
      if (!title) throw new Error("title is required");
      const col: ColumnId = isColumnId(args?.column) ? args.column : "todo";
      const priority: Priority = isPriority(args?.priority) ? args.priority : "medium";
      const card: Card = {
        id: nextCardId(s.cards),
        pos: 0,
        col,
        title,
        priority,
        tag: String(args?.tag ?? ""),
        note: String(args?.note ?? ""),
        sessionId: "",
      };
      s.cards.unshift(card);
      await saveBoard(s, ctx);
      mako.blocks.reload("board", ctx.scopeKey);
      await mako.log.write({ level: "info", message: `agent added card ${card.id}: ${title}` });
      return card;
    });

    mako.tools.register("move_card", async (args, ctx) => {
      const s = await readBoard(ctx);
      const id = String(args?.id ?? "");
      const col = String(args?.column ?? "");
      if (!isColumnId(col)) {
        throw new Error(`unknown column ${col}`);
      }
      if (!moveCard(s, id, col, "")) {
        throw new Error(`card ${id} not found`);
      }
      await saveBoard(s, ctx);
      mako.blocks.reload("board", ctx.scopeKey);
      await mako.log.write({ level: "info", message: `agent moved card ${id} -> ${col}` });
      return { moved: true, id, column: col };
    });
  },
};

export default plugin;

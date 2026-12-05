// Agent Map — who is working, who is waiting on you, and how your agents
// relate, across every machine and project Mako knows.
//
// A sidebar view (`slots = ["sidebar"]`) with four ways to look at the same
// sessions: a topology map (`ui.graph` cards), a status board, an activity
// timeline (`ui.timeline` + `ui.chart`) and a sortable table (`ui.table` data
// rows), each beside an inspector that reads the selected agent's latest
// conversation (`sessions.readTranscript`) and messages it in place.
//
// Status changes are recorded plugin-wide (`[[contributes.events]]`,
// `mako.events.on`) so the timeline has history from before the view opened.

import type { BlockContext, GestureContext, Mako, Node as MeshNode, Plugin, PluginEvent, Project, Session, TranscriptMessage } from "@mako/plugin";

import { I18N } from "./lib/i18n";
import {
  DEFAULT_PREFS,
  FACETS,
  VIEWS,
  WINDOWS,
  appendTransition,
  buildMachines,
  byUrgency,
  errorCode,
  errorMessage,
  groupByProject,
  isRunning,
  mergeSessions,
  parseHistory,
  parsePositions,
  parsePrefs,
  phaseOf,
  reconcileHistory,
  sanitizeInline,
  sanitizeText,
  serializeHistory,
  statusSince,
  statusToken,
} from "./lib/model";
import type { Facet, MergedSession, Prefs, ProjectGroup, RecordedMessage, Transition } from "./lib/model";
import { nextSort, projectNodeId, render, renderAside, sessionIdOfNode } from "./lib/views";
import type { MapState, PeekItem } from "./lib/views";

// v3: a project card's ID is a hash of its machine and folder. v2 numbered
// projects in display order, so a saved position followed whichever project
// happened to sort into that slot.
const POSITIONS_KEY = "node-positions-v3";
const PREFS_KEY = "prefs-v1";
const HISTORY_KEY = "status-history-v1";
const OWNED_KEY = "spawned-sessions-v1";
const MAX_MESSAGES = 24;
const MAX_OWNED = 64;
const PEEK_LIMIT = 12;
const PEEK_ITEMS = 5;
const PEEK_FRESH_MS = 4_000;
const PEEK_RETRY_MS = 60_000;

interface Snapshot {
  sessions: MergedSession[];
  nodes: MeshNode[];
}

async function fetchSnapshot(mako: Mako): Promise<Snapshot> {
  const local = await mako.sessions.listSessions();
  let nodes: MeshNode[] = [];
  let meshSessions: Session[] = [];
  // The mesh is a bonus: a node that cannot reach it still maps its own sessions.
  try {
    nodes = (await mako.mesh.listNodes())?.nodes ?? [];
  } catch {
    nodes = [];
  }
  try {
    meshSessions = (await mako.mesh.listSessions())?.sessions ?? [];
  } catch {
    meshSessions = [];
  }
  return { sessions: mergeSessions(local?.sessions ?? [], meshSessions), nodes };
}

/** Plugin-wide JSON kept in storage, read once per runtime. */
function stored<T>(mako: Mako, key: string, parse: (raw: unknown) => T, serialize: (value: T) => string) {
  let cache: T | null = null;
  return {
    async get(): Promise<T> {
      if (cache === null) {
        try {
          const item = await mako.storage.getItem({ key });
          cache = parse(item?.found ? item.value : "");
        } catch {
          cache = parse("");
        }
      }
      return cache;
    },
    async save(): Promise<void> {
      if (cache === null) return;
      try {
        await mako.storage.setItem({ key, value: serialize(cache) });
      } catch {
        // Storage is full or gone: what is in memory still serves this runtime.
      }
    },
  };
}

function parseOwned(raw: unknown): string[] {
  if (!raw || typeof raw !== "string") return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.filter((v): v is string => typeof v === "string" && v.length > 0 && v.length <= 128).slice(-MAX_OWNED) : [];
  } catch {
    return [];
  }
}

function toPeekItems(messages: readonly TranscriptMessage[]): PeekItem[] {
  const items: PeekItem[] = [];
  for (const m of messages) {
    if (m.role === "tool") {
      const text = sanitizeText(m.error ? m.result || m.detail : m.detail || m.result, 240);
      const tool = sanitizeText(m.tool || m.kind, 40);
      if (!text && !tool) continue;
      items.push({ role: "tool", text, tool, pending: Boolean(m.pending), error: Boolean(m.error) });
    } else {
      const text = sanitizeText(m.text, 420);
      if (text) items.push({ role: m.role === "user" ? "user" : "assistant", text, tool: "", pending: false, error: false });
    }
  }
  return items.slice(-PEEK_ITEMS);
}

/** The project and folder an agent started beside a session should run in. */
function resolveProjectRoot(projects: readonly Project[], target: string): { project: string; root: string } {
  const norm = (v: string): string => String(v || "").replace(/\\/g, "/").replace(/\/+$/, "");
  const want = norm(target);
  let best: { project: string; root: string; len: number } | null = null;
  let first: { project: string; root: string } | null = null;
  for (const p of projects) {
    for (const r of Array.isArray(p?.roots) ? p.roots : []) {
      const root = norm(r);
      if (!root) continue;
      first ??= { project: p.id || "", root: r };
      // The session's folder itself, or the deepest project folder holding it.
      const holds = want === root || (want !== "" && want.startsWith(root === "/" ? "/" : `${root}/`));
      if (holds && (!best || root.length > best.len)) best = { project: p.id || "", root: r, len: root.length };
    }
  }
  return best ?? first ?? { project: "", root: target };
}

const plugin: Plugin = {
  activate(mako: Mako) {
    mako.i18n.register(I18N);

    const history = stored<Transition[]>(mako, HISTORY_KEY, parseHistory, serializeHistory);
    const owned = stored<string[]>(mako, OWNED_KEY, parseOwned, (list) => JSON.stringify(list));

    const recordStatus = async (sessionId: string, status: string, at: number): Promise<void> => {
      if (appendTransition(await history.get(), { s: sessionId, st: status, t: at })) await history.save();
    };
    const rememberOwned = async (sessionId: string): Promise<string[]> => {
      const list = await owned.get();
      if (sessionId && !list.includes(sessionId)) {
        list.push(sessionId);
        if (list.length > MAX_OWNED) list.splice(0, list.length - MAX_OWNED);
        await owned.save();
      }
      return list;
    };
    const ownedFromJob = (ev: PluginEvent): string => {
      if (ev.topic !== "job.completed") return "";
      const result = ev.payload?.result;
      return result?.kind === "agent-start" ? result.value?.sessionId || "" : "";
    };

    // The "activity" route in plugin.toml wakes the plugin for these, so the
    // timeline keeps its record while the view is closed.
    mako.events.on("session.status", async (ev) => {
      if (ev.topic === "session.status" && ev.session && ev.payload?.status) {
        await recordStatus(ev.session, ev.payload.status, Date.now());
      }
    });
    mako.events.on("session.started", async (ev) => {
      if (ev.topic === "session.started" && ev.payload?.id) {
        await recordStatus(ev.payload.id, statusToken(ev.payload), Date.now());
      }
    });
    for (const topic of ["session.ended", "session.slept"] as const) {
      mako.events.on(topic, async (ev) => {
        const id = ev.topic === topic ? ev.payload?.id || ev.session : "";
        if (id) await recordStatus(id, "ended", Date.now());
      });
    }
    mako.events.on("job.completed", async (ev) => {
      const sessionId = ownedFromJob(ev);
      if (sessionId) await rememberOwned(sessionId);
    });

    const applyPrefs = (state: MapState, prefs: Prefs): void => {
      state.view = prefs.view;
      state.facet = prefs.facet;
      state.windowHours = prefs.windowHours;
    };
    const savePrefs = async (state: MapState): Promise<void> => {
      // The inspector has one look: the choices kept are the map's.
      if (state.aside) return;
      const prefs: Prefs = { view: state.view, facet: state.facet, windowHours: state.windowHours };
      try {
        await mako.storage.setItem({ key: PREFS_KEY, value: JSON.stringify(prefs) });
      } catch {
        // The choice still holds for this session of the view.
      }
    };

    const findSession = (state: MapState, sessionId: string): MergedSession | undefined =>
      (state.sessions || []).find((s) => s.id === sessionId);

    /** Reads the selected session's latest conversation, sparingly: 30 pages a minute is the host's limit. */
    const refreshPeek = async (state: MapState): Promise<void> => {
      // The map shows no conversation: it is the inspector that reads one.
      const sessionId = state.aside ? sessionIdOfNode(state.selected) : "";
      const session = sessionId ? findSession(state, sessionId) : undefined;
      if (!session || !isRunning(session)) {
        state.peek = null;
        return;
      }
      const prev = state.peek && state.peek.sessionId === sessionId ? state.peek : null;
      if (prev && state.now - prev.at < (prev.supported ? PEEK_FRESH_MS : PEEK_RETRY_MS)) return;
      try {
        const res = await mako.sessions.readTranscript({ sessionId, limit: PEEK_LIMIT });
        state.peek = { sessionId, at: state.now, supported: Boolean(res?.supported), items: toPeekItems(res?.messages ?? []) };
      } catch {
        // A conversation that was read before is only out of pages for this
        // minute: keep it. One never read is another machine's, or its agent
        // keeps no transcript.
        state.peek = prev?.supported ? prev : { sessionId, at: state.now, supported: false, items: [] };
      }
    };

    const openSession = async (state: MapState, ctx: GestureContext, sessionId: string): Promise<void> => {
      if (!sessionId) return;
      await ctx.window.openSession({ sessionId, node: findSession(state, sessionId)?.nodeId || "" });
    };

    /** Sends text to a session; reports whether it is on its way. */
    const deliver = async (state: MapState, ctx: GestureContext, sessionId: string, text: string): Promise<boolean> => {
      try {
        await mako.messages.sendMessage({ sessionId, text });
        ctx.toast(ctx.t("toast.sent"));
        return true;
      } catch (err) {
        if (errorCode(err) !== "permission-denied") {
          ctx.toast(errorMessage(err, "send failed"));
          return false;
        }
        // A session running without permission prompts takes a plugin's
        // message only if the user allowed that. Hand the text to the user
        // instead: in that session's composer, theirs to send.
        try {
          await openSession(state, ctx, sessionId);
          await ctx.window.draftMessage({ text });
          ctx.toast(ctx.t("toast.sentDraft"));
          return true;
        } catch {
          ctx.toast(errorMessage(err, "send failed"));
          return false;
        }
      }
    };

    const findProject = (state: MapState, ctx: BlockContext, nodeId: unknown): ProjectGroup | undefined => {
      for (const m of buildMachines(state.nodes || [], state.sessions || [], ctx.t("machine.local"))) {
        for (const grp of groupByProject(m.sessions, ctx.t("noFolder"))) {
          if (projectNodeId(m, grp) === nodeId) return grp;
        }
      }
      return undefined;
    };

    const select = (state: MapState, ctx: GestureContext, nodeId: string): void => {
      state.selected = nodeId;
      // The transcript is read in load: ask for one now rather than at the next refresh.
      if (state.aside && sessionIdOfNode(nodeId)) ctx.reload();
    };

    const askMessage = (state: MapState, ctx: GestureContext, sessionId: string): void => {
      if (!sessionId || !findSession(state, sessionId)) {
        ctx.toast(ctx.t("toast.needSession"));
        return;
      }
      state.modal = { kind: "message", sessionId };
      state.modalText = "";
    };

    const askSubagent = (state: MapState, ctx: GestureContext, sessionId: string): void => {
      const parent = sessionId ? findSession(state, sessionId) : undefined;
      if (!parent) {
        ctx.toast(ctx.t("toast.needSession"));
        return;
      }
      state.modal = {
        kind: "subagent",
        parentSessionId: sessionId,
        // A shell cannot take a task: its subagent defaults to Claude.
        agent: parent.agent && parent.agent !== "shell" ? parent.agent : "claude",
        root: parent.project || "",
      };
      state.modalText = "";
    };

    // What the map and its inspector show together is the plugin's, not a
    // block's: what is selected, the filter, and the messages seen while
    // either block was open. A block takes them when it loads, and a gesture
    // that changes selection or filter in one has the other load. The map's
    // own, kept from its last session, are the first there are.
    const shared = {
      selected: "",
      query: "",
      facet: DEFAULT_PREFS.facet,
      seeded: false,
      messages: [] as RecordedMessage[],
      seenMessageIds: new Set<string>(),
    };
    const recordMessage = (ev: PluginEvent, at: number): void => {
      if (ev.topic !== "session.message") return;
      const msg = ev.payload;
      if (!msg?.fromSessionId || !msg.toSessionId || msg.note) return;
      const dedupKey = ev.id ? `e:${ev.id}` : msg.id ? `m:${msg.id}` : "";
      if (dedupKey) {
        if (shared.seenMessageIds.has(dedupKey)) return;
        shared.seenMessageIds.add(dedupKey);
        if (shared.seenMessageIds.size > MAX_MESSAGES * 4) {
          const oldest = shared.seenMessageIds.values().next().value;
          if (oldest !== undefined) shared.seenMessageIds.delete(oldest);
        }
      }
      shared.messages = [
        ...shared.messages.slice(-(MAX_MESSAGES - 1)),
        { from: msg.fromSessionId, to: msg.toSessionId, text: sanitizeText(msg.text, 480), at },
      ];
    };
    const adopt = (state: MapState): void => {
      state.selected = shared.selected;
      state.query = shared.query;
      state.facet = shared.facet;
      state.messages = [...shared.messages];
    };
    const publish = (state: MapState): void => {
      if (state.selected === shared.selected && state.query === shared.query && state.facet === shared.facet) return;
      shared.selected = state.selected;
      shared.query = state.query;
      shared.facet = state.facet;
      mako.blocks.reload(state.aside ? "map" : "inspector");
    };
    // The host's own type of a handler.
    type Handler = (state: MapState, ctx: GestureContext, ...args: any[]) => void | Promise<void>;
    const publishing = (handlers: Record<string, Handler>): Record<string, Handler> =>
      Object.fromEntries(
        Object.entries(handlers).map(([name, handler]) => [
          name,
          async (state: MapState, ctx: GestureContext, ...args: unknown[]): Promise<void> => {
            await handler(state, ctx, ...args);
            publish(state);
          },
        ]),
      );

    const initialState = (aside: boolean): MapState => ({
      sessions: [],
      nodes: [],
      messages: [],
      history: [],
      owned: [],
      now: 0,
      ...DEFAULT_PREFS,
      query: "",
      selected: "",
      sort: "",
      positions: {},
      // The inspector draws no map and keeps no choice of view.
      hydrated: aside,
      aside,
      modal: null,
      modalText: "",
      composeSeq: 0,
      peek: null,
    });

    // One block twice: the map with its views, for the middle of the
    // window, and its aside, the inspector, which the window shows beside
    // it. They share the sessions, the events and every action.
    const block = (aside: boolean) => ({
      state: initialState(aside),
      refresh: 15,
      subscribes: [
        { topic: "session.started", reload: true },
        { topic: "session.ended", reload: true },
        { topic: "session.slept", reload: true },
        { topic: "session.status", reload: true },
        { topic: "session.approvalRequested", reload: true },
        { topic: "session.message" },
      ],

      async onEvent(state: MapState, _ctx: BlockContext, ev: PluginEvent) {
        state.now = Date.now();
        if (ev.topic === "session.message") {
          recordMessage(ev, state.now);
          state.messages = [...shared.messages];
          return;
        }
        const sessionId = ownedFromJob(ev);
        if (sessionId) state.owned = [...(await rememberOwned(sessionId))];
      },

      async load(state: MapState) {
        if (!state.hydrated) {
          try {
            const [positions, prefs] = await Promise.all([mako.storage.getItem({ key: POSITIONS_KEY }), mako.storage.getItem({ key: PREFS_KEY })]);
            state.positions = parsePositions(positions?.found ? positions.value : "");
            applyPrefs(state, parsePrefs(prefs?.found ? prefs.value : ""));
          } catch {
            state.positions = {};
          }
          state.hydrated = true;
        }
        if (!aside && !shared.seeded) {
          shared.seeded = true;
          publish(state);
          state.messages = [...shared.messages];
        } else {
          adopt(state);
        }
        const snap = await fetchSnapshot(mako);
        state.sessions = snap.sessions;
        state.nodes = snap.nodes;
        state.now = Date.now();
        const past = await history.get();
        if (reconcileHistory(past, state.sessions, state.now)) await history.save();
        state.history = [...past];
        state.owned = [...(await owned.get())];
        await refreshPeek(state);
      },

      render: aside ? renderAside : render,

      on: publishing({
        async setView(state: MapState, ctx: GestureContext, label: unknown) {
          const view = VIEWS[VIEWS.map((v) => ctx.t(`view.${v}`)).indexOf(String(label))];
          if (!view) return;
          state.view = view;
          await savePrefs(state);
        },
        async setFacet(state: MapState, ctx: GestureContext, label: unknown) {
          const facet = FACETS[FACETS.map((f) => ctx.t(`facet.${f}`)).indexOf(String(label))];
          if (!facet) return;
          state.facet = facet;
          await savePrefs(state);
        },
        async setFacetKey(state: MapState, _ctx: GestureContext, facet: unknown) {
          if (!FACETS.includes(facet as Facet)) return;
          state.facet = facet as Facet;
          await savePrefs(state);
        },
        async setWindow(state: MapState, ctx: GestureContext, label: unknown) {
          const hours = WINDOWS[WINDOWS.map((h) => ctx.t("timeline.window", { h })).indexOf(String(label))];
          if (!hours) return;
          state.windowHours = hours;
          await savePrefs(state);
        },
        setQuery(state: MapState, _ctx: GestureContext, value: unknown) {
          state.query = sanitizeInline(value);
        },
        async clearFilters(state: MapState) {
          state.facet = "all";
          state.query = "";
          await savePrefs(state);
        },
        sortBy(state: MapState, ctx: GestureContext, header: unknown) {
          state.sort = nextSort(state.sort, String(header ?? ""), ctx);
        },

        /** A map card, a board card, a table row or an inspector row was picked. */
        select(state: MapState, ctx: GestureContext, nodeId: unknown) {
          select(state, ctx, String(nodeId ?? ""));
        },
        selectSpan(state: MapState, ctx: GestureContext, spanId: unknown) {
          const raw = String(spanId ?? "");
          const cut = raw.lastIndexOf("|");
          select(state, ctx, cut > 0 ? raw.slice(0, cut) : raw);
        },
        async openNode(state: MapState, ctx: GestureContext, nodeId: unknown) {
          const sessionId = sessionIdOfNode(nodeId);
          if (sessionId) await openSession(state, ctx, sessionId);
          else select(state, ctx, String(nodeId ?? ""));
        },
        async openSession(state: MapState, ctx: GestureContext, sessionId: unknown) {
          await openSession(state, ctx, typeof sessionId === "string" ? sessionId : "");
        },

        async saveNodePosition(state: MapState, _ctx: GestureContext, pos: unknown) {
          if (!pos || typeof pos !== "object") return;
          const p = pos as Record<string, unknown>;
          const x = Number(p.x);
          const y = Number(p.y);
          if (typeof p.id !== "string" || !p.id || !Number.isFinite(x) || !Number.isFinite(y) || Math.abs(x) > 1e6 || Math.abs(y) > 1e6) return;
          state.positions = { ...(state.positions || {}), [p.id]: { x, y } };
          try {
            await mako.storage.setItem({ key: POSITIONS_KEY, value: JSON.stringify(state.positions) });
          } catch {
            // The card stays where it was dropped for as long as the view lives.
          }
        },
        async resetPositions(state: MapState, ctx: GestureContext) {
          state.positions = {};
          try {
            await mako.storage.deleteItem({ key: POSITIONS_KEY });
          } catch {
            // Nothing was saved, or storage is gone: the layout is automatic either way.
          }
          ctx.toast(ctx.t("toast.positionsReset"));
        },

        async ctxOpenSession(state: MapState, ctx: GestureContext, arg: unknown) {
          const sessionId = sessionIdOfNode(arg);
          if (sessionId) await openSession(state, ctx, sessionId);
          else ctx.toast(ctx.t("toast.needSession"));
        },
        ctxMessage(state: MapState, ctx: GestureContext, arg: unknown) {
          askMessage(state, ctx, sessionIdOfNode(arg));
        },
        ctxSubagent(state: MapState, ctx: GestureContext, arg: unknown) {
          askSubagent(state, ctx, sessionIdOfNode(arg));
        },
        async ctxCopyId(_state: MapState, ctx: GestureContext, arg: unknown) {
          const sessionId = sessionIdOfNode(arg);
          if (!sessionId) return;
          await ctx.window.copyText({ text: sessionId });
          ctx.toast(ctx.t("toast.copied"));
        },
        ctxFilterProject(state: MapState, ctx: GestureContext, arg: unknown) {
          const project = findProject(state, ctx, arg);
          if (project) state.query = project.name;
        },
        async ctxCopyProjectPath(state: MapState, ctx: GestureContext, arg: unknown) {
          const project = findProject(state, ctx, arg);
          if (!project?.path) return;
          await ctx.window.copyText({ text: project.path });
          ctx.toast(ctx.t("toast.copied"));
        },

        askSubagent(state: MapState, ctx: GestureContext, sessionId: unknown) {
          askSubagent(state, ctx, typeof sessionId === "string" ? sessionId : "");
        },
        askStop(state: MapState, _ctx: GestureContext, sessionId: unknown) {
          if (typeof sessionId === "string" && sessionId) state.modal = { kind: "stop", sessionId };
        },
        async copySessionId(_state: MapState, ctx: GestureContext, sessionId: unknown) {
          if (typeof sessionId !== "string" || !sessionId) return;
          await ctx.window.copyText({ text: sessionId });
          ctx.toast(ctx.t("toast.copied"));
        },
        /** The inspector's one-line composer. */
        async quickSend(state: MapState, ctx: GestureContext, sessionId: unknown) {
          const text = sanitizeInline(ctx.values["quick-msg"] ?? "").trim();
          if (typeof sessionId !== "string" || !sessionId || !text) return;
          if (!(await deliver(state, ctx, sessionId, text))) return;
          // A new key gives the composer a fresh, empty field.
          state.composeSeq = (state.composeSeq || 0) + 1;
          ctx.reload();
        },

        setModalText(state: MapState, _ctx: GestureContext, value: unknown) {
          state.modalText = sanitizeInline(value);
        },
        closeModal(state: MapState) {
          state.modal = null;
          state.modalText = "";
        },
        async submitModal(state: MapState, ctx: GestureContext) {
          const modal = state.modal;
          if (!modal) return;
          const close = (): void => {
            state.modal = null;
            state.modalText = "";
          };
          if (modal.kind === "stop") {
            try {
              await mako.messages.stopAgent({ sessionId: modal.sessionId });
              ctx.toast(ctx.t("toast.stopped"));
              ctx.reload();
            } catch (err) {
              ctx.toast(errorMessage(err, "stop failed"));
            }
            close();
            return;
          }
          const text = sanitizeInline(ctx.values["dlg-input"] ?? state.modalText).trim();
          if (!text) return;
          if (modal.kind === "message") {
            if (await deliver(state, ctx, modal.sessionId, text)) close();
            return;
          }
          try {
            const listed = await mako.files.listProjects();
            const { project, root } = resolveProjectRoot(listed?.projects ?? [], modal.root);
            await mako.messages.startAgent({ agent: modal.agent, project, root, prompt: text, parentSessionId: modal.parentSessionId, tag: "agent-map" });
            close();
            ctx.toast(ctx.t("toast.subagentAsked"));
          } catch (err) {
            ctx.toast(errorMessage(err, "start failed"));
          }
        },

        refresh(state: MapState, ctx: GestureContext) {
          ctx.reload();
          ctx.toast(ctx.t("toast.refreshed", { count: (state.sessions || []).length }));
        },
      }),
    });

    mako.blocks.register<MapState>("map", block(false));
    mako.blocks.register<MapState>("inspector", block(true));

    mako.commands.register("refresh-map", async (ctx: GestureContext) => {
      const snap = await fetchSnapshot(mako);
      mako.blocks.reload("map");
      mako.blocks.reload("inspector");
      ctx.toast(ctx.t("toast.refreshed", { count: snap.sessions.length }));
    });

    // Jumps to whoever has been blocked the longest, from anywhere in the window.
    mako.commands.register("next-waiting", async (ctx: GestureContext) => {
      const snap = await fetchSnapshot(mako);
      const past = await history.get();
      const waiting = snap.sessions.filter((s) => phaseOf(s) === "attention").sort(byUrgency((s) => statusSince(past, s)));
      if (waiting.length === 0) {
        ctx.toast(ctx.t("toast.noWaiting"));
        return;
      }
      await ctx.window.openSession({ sessionId: waiting[0].id, node: waiting[0].nodeId || "" });
    });
  },
};

export default plugin;

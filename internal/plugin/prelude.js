// The prelude of a plugin's runtime: it builds the mako object a plugin's
// activate is given, from the Host API's generated bindings, keeps the
// blocks and commands the plugin registers with their state, and is what
// the daemon calls into. Nothing here is a boundary: the plugin runs in
// the same realm and may change any of it, so the daemon checks every
// call of the Host API and every tree a render returns.
import { hostApi, decodePluginEvent } from "@mako/host.js";

const bridge = globalThis.__makoCall;
const declared = JSON.parse(globalThis.__makoDeclared);
// What the plugin is not to lean on: the bridge, which the bindings hold,
// and timers, which would outlive the call that set them.
for (const name of ["__makoCall", "__makoDeclared", "setTimeout", "setInterval", "clearTimeout", "clearInterval", "std", "os"]) {
  try {
    delete globalThis[name];
  } catch {}
}

const call = async (method, req, token) => JSON.parse(await bridge(method, JSON.stringify(req), token));
const host = hostApi(call, "");
const handlers = new Map();
let tickHandler;
let active = null;

function log(level, args) {
  if (active && active.logs.length < 100) {
    active.logs.push({level, message: args.map(String).join(" ").slice(0, 4096)});
  }
}
globalThis.console = Object.freeze(Object.fromEntries(
  ["debug", "log", "info", "warn", "error"].map(level =>
    [level, (...args) => log(level === "log" ? "info" : level, args)])));

const blocks = new Map();
// states maps blockId -> Map<scopeKey, stateObj>
const states = new Map();
const commands = new Map();
const tools = new Map();
let bgSchedule = null;
let bgDirty = false;
// i18nCatalogs maps normalized BCP-47 locale tag (e.g. "ko-kr", "ko", "en") -> Map<string, string>
const i18nCatalogs = new Map();
let plugin = null;


function normalizeLocaleTag(raw) {
  if (typeof raw !== "string") return "";
  return raw.trim().replace(/_/g, "-").toLowerCase();
}

function flattenCatalogEntries(entries, prefix, out) {
  if (!entries || typeof entries !== "object" || Array.isArray(entries)) return;
  for (const [k, v] of Object.entries(entries)) {
    const full = prefix ? `${prefix}.${k}` : k;
    if (v !== null && typeof v === "object" && !Array.isArray(v)) {
      flattenCatalogEntries(v, full, out);
    } else if (v !== undefined && v !== null) {
      out.set(full, String(v));
    }
  }
}

function registerI18nCatalog(catalog) {
  if (!catalog || typeof catalog !== "object" || Array.isArray(catalog)) {
    throw new TypeError("i18n catalog must be an object keyed by locale");
  }
  for (const [loc, entries] of Object.entries(catalog)) {
    const norm = normalizeLocaleTag(loc);
    if (!norm) continue;
    let map = i18nCatalogs.get(norm);
    if (!map) {
      map = new Map();
      i18nCatalogs.set(norm, map);
    }
    flattenCatalogEntries(entries, "", map);
  }
}

function translate(key, params, locale) {
  const k = String(key ?? "");
  const effective = (locale !== undefined && locale !== null && String(locale).trim() !== "")
    ? String(locale)
    : active?.ctx?.locale || "en";
  const norm = normalizeLocaleTag(effective) || "en";
  const chain = [norm];
  const dash = norm.indexOf("-");
  if (dash > 0) {
    const primary = norm.slice(0, dash);
    if (primary && !chain.includes(primary)) chain.push(primary);
  }
  if (!chain.includes("en")) chain.push("en");
  let template = k;
  for (const tag of chain) {
    const cat = i18nCatalogs.get(tag);
    if (cat && cat.has(k)) {
      template = cat.get(k);
      break;
    }
  }
  if (!params || typeof params !== "object") return template;
  return template.replace(/\{([A-Za-z0-9_.-]+)\}/g, (match, name) => (
    Object.prototype.hasOwnProperty.call(params, name) && params[name] !== undefined && params[name] !== null
      ? String(params[name])
      : match
  ));
}

const clone = (v) => JSON.parse(JSON.stringify(v === undefined ? {} : v));

function need(id) {
  const b = blocks.get(id);
  if (!b) throw new Error(`the plugin registered no block ${id}`);
  return b;
}

function getState(id, scopeKey) {
  const b = need(id);
  const sk = scopeKey || "";
  let byScope = states.get(id);
  if (!byScope) {
    byScope = new Map();
    states.set(id, byScope);
  }
  if (!byScope.has(sk)) {
    byScope.set(sk, clone(b.state));
  }
  return byScope.get(sk);
}

const decisionPayload = (req) => (typeof req === "string" ? req : JSON.stringify(req === undefined ? {} : req));

async function decisionEvaluate(req, opts) {
  const res = await host.decision.evaluate({
    requestJson: decisionPayload(req),
    timeoutMs: Number(opts?.timeoutMs || 0),
  });
  const parsed = res.responseJson ? JSON.parse(res.responseJson) : {};
  if (res.provider && !parsed.provider) parsed.provider = res.provider;
  if (res.model && !parsed.model) parsed.model = res.model;
  parsed.elapsedMs = Number(res.elapsedMs || 0);
  return parsed;
}

const decisionApi = Object.freeze({
  status: () => host.decision.status({}),
  evaluate: decisionEvaluate,
  async tryEvaluate(req, opts) {
    try {
      const result = await decisionEvaluate(req, opts);
      return { ok: true, result };
    } catch (err) {
      const msg = err && err.message ? String(err.message) : String(err);
      return { ok: false, unavailable: /decision unavailable/i.test(msg), error: msg };
    }
  },
  submit: (req, opts) => host.decision.submit({
    requestJson: decisionPayload(req),
    timeoutMs: Number(opts?.timeoutMs || 0),
    tag: opts?.tag !== undefined ? String(opts.tag) : "",
  }),
  score: (state, instructions, levels, opts) => decisionEvaluate({ state, type: "score", instructions, levels }, opts),
  choice: (state, instructions, options, opts) => decisionEvaluate({ state, type: "choice", instructions, options }, opts),
  async yes(state, instructions, opts) {
    const res = await decisionEvaluate({ state, type: "noul", instructions }, opts);
    if (typeof res.yes === "boolean") return res.yes;
    return Number(res.probability || 0) >= 0.5;
  },
});

const agentsFor = (host) => Object.freeze({
  ...host.agents,
  async list() {
    const res = await host.agents.listAgents({});
    return Array.isArray(res.agents) ? res.agents : [];
  },
  ask(req) {
    const r = req || {};
    return host.agents.askAgent({
      agent: String(r.agent || ""),
      profile: String(r.profile || ""),
      project: String(r.project || ""),
      root: String(r.root || ""),
      prompt: String(r.prompt || ""),
      format: r.format || undefined,
      jsonSchema: typeof r.jsonSchema === "string"
        ? r.jsonSchema
        : (r.jsonSchema ? JSON.stringify(r.jsonSchema) : ""),
      timeoutMs: Number(r.timeoutMs || 0),
      title: String(r.title || ""),
      tag: String(r.tag || ""),
      checkout: String(r.checkout || ""),
    });
  },

});

function makeContext(ctxJson, token, effects, id, stateKey, values, gesture) {
  const host = hostApi(call, token);
  const agentsApi = agentsFor(host);
  const raw = ctxJson ? JSON.parse(ctxJson) : {};
  const scopeKey = raw.scopeKey || "";
  const scope = raw.scope || (scopeKey ? scopeKey.split(":")[0] : "global");
  const locale = (typeof raw.locale === "string" && raw.locale.trim()) ? raw.locale.trim() : "en";
  const t = (key, params) => translate(key, params, locale);
  const scopedStorage = Object.freeze({
    getItem: (k) => host.storage.getItem(typeof k === "string" ? { key: k, scope: scopeKey } : { ...(k || {}), scope: scopeKey }),
    setItem: (k, v) => host.storage.setItem(typeof k === "string" ? { key: k, value: String(v ?? ""), scope: scopeKey } : { ...(k || {}), scope: scopeKey }),
    deleteItem: (k) => host.storage.deleteItem(typeof k === "string" ? { key: k, scope: scopeKey } : { ...(k || {}), scope: scopeKey }),
    listKeys: (p) => host.storage.listKeys(p === undefined || typeof p === "string" ? { prefix: p || "", scope: scopeKey } : { ...(p || {}), scope: scopeKey }),
  });
  const scopedSettings = Object.freeze({
    getSetting: (k) => host.settings.getSetting(typeof k === "string" ? { key: k, scope: scopeKey } : { ...(k || {}), scope: scopeKey }),
    listSettings: (req) => host.settings.listSettings({ ...(req || {}), scope: scopeKey }),
  });
  const encodeParams = (params) => Array.isArray(params) ? params.map((v) => JSON.stringify(v === undefined ? null : v)) : [];
  const scopedDb = Object.freeze({
    async query(sql, params) {
      const res = await host.db.query({ sql: String(sql || ""), paramsJson: encodeParams(params), scope: scopeKey });
      const cols = res.columns || [];
      const rows = (res.rowsJson || []).map((raw) => {
        const arr = JSON.parse(raw);
        const obj = {};
        for (let i = 0; i < cols.length; i++) obj[cols[i]] = arr[i];
        return obj;
      });
      return { columns: cols, rows, truncated: Boolean(res.truncated) };
    },
    exec: (sql, params) => host.db.exec({ sql: String(sql || ""), paramsJson: encodeParams(params), scope: scopeKey }),
    batch: (stmts) => host.db.batch({
      statements: (stmts || []).map((st) => ({ sql: String(st.sql || ""), paramsJson: encodeParams(st.params) })),
      scope: scopeKey,
    }),
    stats: () => host.db.stats({ scope: scopeKey }),
    syncEnable: (table) => host.db.syncEnable({ table: String(table || ""), scope: scopeKey }),
    syncPut: (table, id, doc) => host.db.syncPut({
      table: String(table || ""),
      id: String(id || ""),
      docJson: typeof doc === "string" ? doc : JSON.stringify(doc === undefined ? {} : doc),
      scope: scopeKey,
    }),
    syncDelete: (table, id) => host.db.syncDelete({ table: String(table || ""), id: String(id || ""), scope: scopeKey }),
  });
  const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  const bytesToBase64 = (bytes) => {
    let out = "";
    for (let i = 0; i < bytes.length; i += 3) {
      const b0 = bytes[i];
      const hasB1 = i + 1 < bytes.length;
      const hasB2 = i + 2 < bytes.length;
      const b1 = hasB1 ? bytes[i + 1] : 0;
      const b2 = hasB2 ? bytes[i + 2] : 0;
      const n = (b0 << 16) | (b1 << 8) | b2;
      out += base64Alphabet[(n >>> 18) & 63];
      out += base64Alphabet[(n >>> 12) & 63];
      out += hasB1 ? base64Alphabet[(n >>> 6) & 63] : "=";
      out += hasB2 ? base64Alphabet[n & 63] : "=";
    }
    return out;
  };
  const encodeDataBase64 = (value) => {
    if (typeof value === "string") return value;
    if (value instanceof ArrayBuffer) return bytesToBase64(new Uint8Array(value));
    if (ArrayBuffer.isView(value)) return bytesToBase64(new Uint8Array(value.buffer, value.byteOffset, value.byteLength));
    throw new TypeError("datafs.write data must be a base64 string, ArrayBuffer, or TypedArray");
  };
  const scopedDatafs = Object.freeze({
    read: (p, opts) => host.datafs.readData({
      path: String(p || ""),
      offset: opts?.offset || 0,
      length: opts?.length || 0,
      scope: scopeKey,
    }),
    async write(p, content, opts) {
      if (content instanceof ArrayBuffer || ArrayBuffer.isView(content)) {
        return host.datafs.writeData({
          path: String(p || ""),
          data: encodeDataBase64(content),
          makeDirs: opts?.makeDirs !== false,
          scope: scopeKey,
        });
      }
      if (content !== null && typeof content === "object") {
        return host.datafs.writeData({
          path: String(p || ""),
          text: content.text !== undefined ? String(content.text) : "",
          data: content.data !== undefined ? encodeDataBase64(content.data) : undefined,
          makeDirs: content.makeDirs !== undefined ? Boolean(content.makeDirs) : (opts?.makeDirs !== false),
          scope: scopeKey,
        });
      }
      return host.datafs.writeData({
        path: String(p || ""),
        text: String(content ?? ""),
        makeDirs: opts?.makeDirs !== false,
        scope: scopeKey,
      });
    },
    list: (p, opts) => host.datafs.listData({
      path: p === undefined ? "" : String(p || ""),
      recursive: Boolean(opts?.recursive),
      scope: scopeKey,
    }),
    stat: (p) => host.datafs.statData({ path: String(p || ""), scope: scopeKey }),
    mkdir: (p) => host.datafs.mkdirData({ path: String(p || ""), scope: scopeKey }),
    delete: (p, opts) => host.datafs.deleteData({
      path: String(p || ""),
      recursive: Boolean(opts?.recursive),
      scope: scopeKey,
    }),
    move: (fromPath, toPath, opts) => host.datafs.moveData({
      fromPath: String(fromPath || ""),
      toPath: String(toPath || ""),
      makeDirs: opts?.makeDirs !== false,
      scope: scopeKey,
    }),
    stats: () => host.datafs.dataStats({ scope: scopeKey }),
  });
  const scopedAgents = Object.freeze({
    list: () => agentsApi.list(),
    ask: (req) => {
      const r = req || {};
      return agentsApi.ask({
        ...r,
        project: r.project !== undefined && r.project !== "" ? r.project : (raw.projectId || ""),
        root: r.root !== undefined && r.root !== "" ? r.root : ((Array.isArray(raw.roots) && raw.roots[0]) || ""),
      });
    },
  });
  const node = raw.node || "";
  const folder = raw.folder || "";
  const view = Object.freeze({ standalone: Boolean(raw.view && raw.view.standalone) });
  const tab = raw.tab && typeof raw.tab === "object"
    ? Object.freeze({
        key: String(raw.tab.key || ""),
        params: (raw.tab.params && typeof raw.tab.params === "object") ? Object.freeze({ ...raw.tab.params }) : Object.freeze({}),
      })
    : null;
  const defaultTarget = () => (scopeKey
    ? { scope: scopeKey }
    : (node || folder ? { node, path: folder } : {}));
  const withTarget = (req) => {
    const r = req || {};
    return { ...r, target: r.target || defaultTarget() };
  };
  const scopedGit = Object.freeze({
    status: (req) => host.git.status(withTarget(req)),
    snapshot: (req) => host.git.snapshot(withTarget(req)),
    scopedChanges: (req) => host.git.scopedChanges(withTarget(req)),
    history: (req) => host.git.history(withTarget(req)),
    showCommit: (req) => host.git.showCommit(
      typeof req === "string" ? { target: defaultTarget(), hash: req } : withTarget(req),
    ),
    authenticate: (req) => host.git.authenticate(withTarget(req)),
    run: (req) => host.git.run(withTarget(req)),
    draftText: (req) => host.git.draftText(withTarget(req)),
  });
  const scopedForge = Object.freeze({
    branchStatus: (req) => host.forge.branchStatus(
      typeof req === "string" ? { target: defaultTarget(), branch: req } : withTarget(req),
    ),
    pullRequestDetail: (req) => host.forge.pullRequestDetail(
      typeof req === "number" ? { target: defaultTarget(), number: req } : withTarget(req),
    ),
    failedLogs: (req) => host.forge.failedLogs(
      typeof req === "string" ? { target: defaultTarget(), runId: req } : withTarget(req),
    ),
    list: (req) => host.forge.list(
      typeof req === "string" ? { target: defaultTarget(), kind: req } : withTarget(req),
    ),
    view: (req) => host.forge.view(withTarget(req)),
    run: (req) => host.forge.run(withTarget(req)),
    diff: (req) => host.forge.diff(
      typeof req === "number" ? { target: defaultTarget(), number: req } : withTarget(req),
    ),
  });
  return Object.freeze({
    scope,
    scopeKey,
    spaceId: raw.spaceId || "",
    spaceName: raw.spaceName || "",
    projectId: raw.projectId || "",
    projectName: raw.projectName || "",
    sessionId: raw.sessionId || "",
    sessions: Object.freeze(Array.isArray(raw.sessions) ? raw.sessions.map((s) => Object.freeze({ ...(s || {}) })) : []),
    node,
    folder,
    view,
    tab,
    embedded: Boolean(raw.embedded),
    roots: Object.freeze(Array.isArray(raw.roots) ? [...raw.roots] : []),
    folders: Object.freeze(Array.isArray(raw.folders) ? [...raw.folders] : []),
    locale,
    t,
    storage: scopedStorage,
    settings: scopedSettings,
    db: scopedDb,
    datafs: scopedDatafs,
    agents: scopedAgents,
    git: scopedGit,
    forge: scopedForge,
    ...(id || gesture ? {
      values: Object.freeze(values || {}),
      reload: () => { if (id) effects.reloads.push({blockId: id, scope: stateKey}); },
      toast: message => { effects.pending.push(host.window.toast({message: String(message)})); },
    } : {}),
    ...(gesture ? {window: host.window} : {}),
  });
}



const mako = Object.freeze({
  ...host,
  decision: decisionApi,
  agents: agentsFor(host),
  events: Object.freeze({
    on(topic, fn) {
      if (typeof fn !== "function") throw new TypeError("expected an event handler");
      if (!handlers.has(topic)) handlers.set(topic, new Set());
      const set = handlers.get(topic);
      set.add(fn);
      return () => { set.delete(fn); };
    },
    enable: (id, opts) => host.events.enableSubscription({id, filter: opts?.filter}),
    disable: id => host.events.disableSubscription({id}),
    list: () => host.events.listSubscriptions(),
  }),
  jobs: Object.freeze({
    list: req => host.jobs.listJobs(req),
    get: req => host.jobs.getJob(typeof req === "string" ? {jobId: req} : req),
    cancel: req => host.jobs.cancelJob(typeof req === "string" ? {jobId: req} : req),
  }),
  blocks: Object.freeze({
    register(id, def) {
      if (!declared.blocks.includes(id)) throw new Error(`block ${id} is not declared in plugin.toml`);
      if (blocks.has(id)) throw new Error(`block ${id} is registered already`);
      if (!def || typeof def.render !== "function") throw new Error(`block ${id} has no render`);
      blocks.set(id, def);
      const byScope = new Map();
      byScope.set("", clone(def.state));
      states.set(id, byScope);
    },
    reload(id, scopeKey) {
      need(id);
      if (active) active.reloads.push({blockId: id, scope: scopeKey ?? active.stateKey});
    },
  }),
  commands: Object.freeze({
    register(id, run) {
      if (!declared.commands.includes(id)) throw new Error(`command ${id} is not declared in plugin.toml`);
      if (typeof run !== "function") throw new Error(`command ${id} runs no function`);
      commands.set(id, run);
    },
  }),
  tools: Object.freeze({
    register(id, run) {
      if (!(declared.tools || []).includes(id)) throw new Error(`tool ${id} is not declared in plugin.toml`);
      if (typeof run !== "function") throw new Error(`tool ${id} runs no function`);
      tools.set(id, run);
    },
  }),
  i18n: Object.freeze({
    register: (catalog) => registerI18nCatalog(catalog),
    t: (key, params, locale) => translate(key, params, locale),
  }),
  ...(declared.bundled ? {
    background: Object.freeze({
      schedule(spec) {
        const interval = Math.max(0, Math.floor(Number(spec?.interval) || 0));
        const scopes = Array.isArray(spec?.scopes) ? spec.scopes.map(String).filter(Boolean) : [];
        bgSchedule = { interval, scopes };
        bgDirty = true;
      },
      onTick(handler) { tickHandler = handler; },
    }),
  } : {}),
});

function normalizeCheck(v) {
  if (v === true) return "on";
  if (v === false) return "off";
  if (v === null || v === undefined) return "";
  return String(v);
}

function normalizeBadge(b) {
  if (typeof b === "string") return { text: b };
  const out = { text: String(b?.text ?? "") };
  if (b?.tone !== undefined && b.tone !== "") out.tone = String(b.tone);
  if (b?.variant !== undefined && b.variant !== "") out.variant = String(b.variant);
  if (b?.icon !== undefined && b.icon !== "") out.icon = String(b.icon);
  return out;
}

function normalizeBadges(list) {
  return children(list).map(normalizeBadge);
}

function normalizeRow(r) {
  const out = {
    id: String(r?.id ?? ""),
    parents: Array.isArray(r?.parents) ? r.parents.map(String) : [],
    text: String(r?.text ?? ""),
  };
  if (r?.detail !== undefined && r.detail !== "") out.detail = String(r.detail);
  if (r?.meta !== undefined && r.meta !== "") out.meta = String(r.meta);
  if (Array.isArray(r?.badges) && r.badges.length > 0) out.badges = normalizeBadges(r.badges);
  if (r?.tone !== undefined && r.tone !== "") out.tone = String(r.tone);
  if (r?.strong) out.strong = true;
  if (r?.icon !== undefined && r.icon !== "") out.icon = String(r.icon);
  if (Array.isArray(r?.metaBadges) && r.metaBadges.length > 0) out.metaBadges = normalizeBadges(r.metaBadges);
  return out;
}

function normalizeRows(list) {
  return children(list).map(normalizeRow);
}

function normalizeDiffLine(l) {
  return {
    op: String(l?.op ?? " "),
    text: String(l?.text ?? ""),
    oldLine: Number(l?.oldLine ?? l?.old ?? 0) | 0,
    newLine: Number(l?.newLine ?? l?.new ?? 0) | 0,
  };
}

function normalizeDiffLines(list) {
  return children(list).map(normalizeDiffLine);
}

function normalizeCanvasCommand(cmd) {
  const c = cmd || {};
  const out = { op: String(c.op ?? "") };
  for (const k of ["x", "y", "w", "h", "r", "x1", "y1", "x2", "y2", "cx1", "cy1", "cx2", "cy2", "strokeWidth"]) {
    if (c[k] !== undefined) out[k] = Number(c[k]);
  }
  if (c.alpha !== undefined) out.alpha = Number(c.alpha);
  if (c.text !== undefined) out.text = String(c.text ?? "");
  if (c.icon !== undefined && c.icon !== "") out.icon = String(c.icon);
  if (c.size !== undefined) {
    out.size = typeof c.size === "string" ? c.size : Number(c.size);
  }
  if (c.tone !== undefined) out.tone = String(c.tone ?? "");
  if (c.fillTone !== undefined) out.fillTone = String(c.fillTone ?? "");
  if (c.strokeTone !== undefined) out.strokeTone = String(c.strokeTone ?? "");
  if (c.hitId !== undefined && c.hitId !== "") out.hitId = String(c.hitId);
  return out;
}

function normalizeTimelineSpan(sp) {
  const s = sp || {};
  const out = {
    id: String(s.id ?? ""),
    startMs: Number(s.startMs),
    endMs: Number(s.endMs),
    label: String(s.label ?? ""),
  };
  if (s.subtitle !== undefined && s.subtitle !== "") out.subtitle = String(s.subtitle);
  if (s.tone !== undefined && s.tone !== "") out.tone = String(s.tone);
  if (s.kind !== undefined && s.kind !== "") out.kind = String(s.kind);
  return out;
}

function normalizeTimelineLanes(list) {
  const items = children(list);
  if (items.length === 0) return [];
  if (items.some((it) => it && Array.isArray(it.spans))) {
    return items.map((lane) => ({
      id: String(lane?.id ?? ""),
      label: String(lane?.label ?? ""),
      spans: children(lane?.spans ?? []).map(normalizeTimelineSpan),
    }));
  }
  const byLane = new Map();
  for (const sp of items) {
    const laneLabel = String(sp?.lane ?? "default");
    const laneId = laneLabel || "default";
    let lane = byLane.get(laneId);
    if (!lane) {
      lane = { id: laneId, label: laneLabel || laneId, spans: [] };
      byLane.set(laneId, lane);
    }
    lane.spans.push(normalizeTimelineSpan(sp));
  }
  return [...byLane.values()];
}

function normalizeLogLine(line) {
  if (typeof line === "string") return { text: line };
  const l = line || {};
  const out = { text: String(l.text ?? "") };
  if (l.id !== undefined && l.id !== "") out.id = String(l.id);
  if (l.tone !== undefined && l.tone !== "") out.tone = String(l.tone);
  if (l.prefix !== undefined && l.prefix !== "") out.prefix = String(l.prefix);
  if (l.ts !== undefined && l.ts !== "") out.ts = String(l.ts);
  return out;
}

function normalizeKVItem(item) {
  const it = item || {};
  const out = { key: String(it.key ?? ""), value: String(it.value ?? "") };
  if (it.tone !== undefined && it.tone !== "") out.tone = String(it.tone);
  if (it.icon !== undefined && it.icon !== "") out.icon = String(it.icon);
  if (it.mono) out.mono = true;
  if (it.copyable) out.copyable = true;
  return out;
}

function normalizeTableRow(row) {
  const r = row || {};
  const out = {
    id: String(r.id ?? ""),
    cells: children(r.cells ?? []).map((c) => String(c ?? "")),
  };
  if (r.tone !== undefined && r.tone !== "") out.tone = String(r.tone);
  if (Array.isArray(r.badges) && r.badges.length > 0) out.badges = normalizeBadges(r.badges);
  return out;
}

// The UI vocabulary. A node is a plain description; its methods set what
// the options do, and JSON.stringify writes it as the daemon reads it.
class UiNode {
  constructor(kind, fields) {
    this.n = { kind, ...fields };
  }
  toJSON() {
    return this.n;
  }
  key(k) {
    this.n.key = String(k);
    return this;
  }
  tone(t) {
    this.n.tone = t;
    return this;
  }
  variant(v) {
    this.n.variant = String(v ?? "");
    return this;
  }
  weight(w) {
    this.n.weight = w;
    return this;
  }
  size(s) {
    this.n.size = s;
    return this;
  }
  grow(g = 1) {
    this.n.grow = g;
    return this;
  }
  gap(px) {
    this.n.gap = px;
    return this;
  }
  columns(n) {
    this.n.columns = Number(n);
    return this;
  }
  ratio(r) {
    this.n.ratio = Number(r);
    return this;
  }
  fill(on = true) {
    this.n.fill = !!on;
    return this;
  }
  icon(name) {
    this.n.icon = name;
    return this;
  }
  checked(on = true) {
    this.n.checked = !!on;
    return this;
  }
  value(v) {
    this.n.value = String(v ?? "");
    return this;
  }
  disabled(on = true) {
    this.n.disabled = !!on;
    return this;
  }
  badges(list) {
    this.n.badges = normalizeBadges(list);
    return this;
  }
  check(state) {
    this.n.check = normalizeCheck(state);
    return this;
  }
  onCheck(name, ...args) {
    this.n.onCheck = [name, ...args];
    return this;
  }
  contextMenu(key, arg) {
    this.n.contextMenu = String(key ?? "");
    if (arg !== undefined) this.n.contextArg = String(arg ?? "");
    return this;
  }
  contextArg(arg) {
    this.n.contextArg = String(arg ?? "");
    return this;
  }
  onTap(name, ...args) {
    this.n.onTap = [name, ...args];
    return this;
  }
  onDoubleTap(name, ...args) {
    this.n.onDoubleTap = [name, ...args];
    return this;
  }
  onChange(name, ...args) {
    this.n.onChange = [name, ...args];
    return this;
  }
  layout(mode) {
    this.n.layout = String(mode ?? "");
    return this;
  }
  minimap(on = true) {
    this.n.minimap = !!on;
    return this;
  }
  onSubmit(name, ...args) {
    this.n.onSubmit = [name, ...args];
    return this;
  }
  onLink(name, ...args) {
    this.n.onLink = [name, ...args];
    return this;
  }
  drag(payload, group) {
    this.n.drag = String(payload ?? "");
    if (group !== undefined) this.n.dragGroup = String(group);
    return this;
  }
  onDrop(name, ...args) {
    this.n.onDrop = [name, ...args];
    return this;
  }
  dropAccept(...groups) {
    this.n.dropAccept = groups.map(String);
    return this;
  }
  placeholder(p) {
    this.n.placeholder = String(p ?? "");
    return this;
  }
  language(lang) {
    this.n.language = String(lang ?? "");
    return this;
  }
  min(v) {
    this.n.min = Number(v);
    return this;
  }
  max(v) {
    this.n.max = Number(v);
    return this;
  }
  step(v) {
    this.n.step = Number(v);
    return this;
  }
  diffFrom(s) {
    this.n.diffFrom = String(s ?? "");
    return this;
  }
  diffTo(s) {
    this.n.diffTo = String(s ?? "");
    return this;
  }
  width(w) {
    this.n.width = Number(w);
    return this;
  }
  height(h) {
    this.n.height = Number(h);
    return this;
  }
  pan(on = true) {
    this.n.pan = !!on;
    return this;
  }
  zoom(on = true) {
    this.n.zoom = !!on;
    return this;
  }
  tooltip(t) {
    this.n.tooltip = String(t ?? "");
    return this;
  }
  description(d) {
    this.n.description = String(d ?? "");
    return this;
  }
  autoFocus(on = true) {
    this.n.autoFocus = !!on;
    return this;
  }
  shortcut(keys) {
    this.n.shortcut = String(keys ?? "");
    return this;
  }
  debounceMs(ms) {
    this.n.debounceMs = Number(ms);
    return this;
  }
  dragFile(path) {
    this.n.dragFile = String(path ?? "");
    return this;
  }
}

const options = [
  "key", "text", "tone", "variant", "weight", "size", "grow", "gap", "columns", "ratio", "fill",
  "icon", "checked", "value", "disabled", "onTap", "onDoubleTap", "onChange", "onSubmit", "onLink",
  "drag", "dragGroup", "onDrop", "dropAccept", "direction", "maxHeight", "layout", "minimap", "placeholder", "labels",
  "badges", "check", "onCheck", "contextMenu", "contextArg", "rows",
  "min", "max", "step", "diffLines", "diffFrom", "diffTo", "language",
  "width", "height", "pan", "zoom",
  "tooltip", "description", "autoFocus", "shortcut", "debounceMs", "dragFile",
  "logLines", "kvItems", "tableRows",
];

function node(kind, fields, opts) {
  const n = new UiNode(kind, fields);
  for (const [k, v] of Object.entries(opts || {})) {
    if (!options.includes(k)) throw new Error(`${k} is not an option of a node`);
    if (v === undefined) continue;
    if (k === "key" || k === "text" || k === "drag" || k === "dragGroup" || k === "direction" || k === "variant" || k === "value" || k === "layout" || k === "contextMenu" || k === "contextArg" || k === "placeholder" || k === "diffFrom" || k === "diffTo" || k === "language" || k === "tooltip" || k === "description" || k === "shortcut" || k === "dragFile") {
      n.n[k] = String(v ?? "");
    } else if (k === "check") {
      n.n.check = normalizeCheck(v);
    } else if (k === "badges") {
      n.n.badges = normalizeBadges(v);
    } else if (k === "rows") {
      n.n.rows = normalizeRows(v);
    } else if (k === "diffLines") {
      n.n.diffLines = normalizeDiffLines(v);
    } else if (k === "logLines") {
      n.n.logLines = children(v).map(normalizeLogLine);
    } else if (k === "kvItems") {
      n.n.kvItems = children(v).map(normalizeKVItem);
    } else if (k === "tableRows") {
      n.n.tableRows = children(v).map(normalizeTableRow);
    } else if (k === "labels" || k === "dropAccept") {
      n.n[k] = children(v).map(String);
    } else if (k === "maxHeight" || k === "columns" || k === "ratio" || k === "min" || k === "max" || k === "step" || k === "width" || k === "height" || k === "debounceMs") {
      n.n[k] = Number(v);
    } else if (k === "fill" || k === "checked" || k === "disabled" || k === "minimap" || k === "pan" || k === "zoom" || k === "autoFocus") {
      n.n[k] = Boolean(v);
    } else {
      n.n[k] = v;
    }
  }
  return n;
}

function children(c) {
  if (!Array.isArray(c)) throw new TypeError("a node's children are an array");
  return c;
}

const ui = Object.freeze({
  column: (c, o) => node("column", { children: children(c) }, o),
  row: (c, o) => node("row", { children: children(c) }, o),
  toolbar: (c, o) => node("row", { variant: "toolbar", children: children(c) }, o),
  stack: (c, o) => node("stack", { children: children(c) }, o),
  card: (c, o) => node("card", { children: children(c) }, o),
  scroll: (c, o) => node("scroll", { children: children(c) }, o),
  wrap: (c, o) => node("wrap", { children: children(c) }, o),
  grid: (a, b, c) => (Array.isArray(a)
    ? node("grid", { children: children(a) }, b)
    : node("grid", { columns: Number(a), children: children(b) }, c)),
  split: (a, b, c) => (Array.isArray(a)
    ? node("split", { children: children(a) }, b)
    : node("split", { children: [a, b] }, c)),
  collapsible: (title, c, o) => node("collapsible", { text: String(title ?? ""), children: children(c) }, o),
  breadcrumb: (segments, o) => node("breadcrumb", { options: children(segments).map(String) }, o),
  tree: (items, o) => node("tree", { children: children(items) }, o),
  treeItem: (label, childrenOrOpts, o) => (Array.isArray(childrenOrOpts)
    ? node("tree_item", { text: String(label ?? ""), children: childrenOrOpts }, o)
    : node("tree_item", { text: String(label ?? "") }, childrenOrOpts)),
  menu: (face, items, o) => {
    const base = (face !== null && typeof face === "object")
      ? {
          ...(face.text !== undefined ? { text: String(face.text) } : {}),
          ...(face.icon !== undefined ? { icon: String(face.icon) } : {}),
          children: children(items),
        }
      : { text: String(face ?? ""), children: children(items) };
    return node("menu", base, o);
  },
  contextMenu: (key, items, o) => node("menu", { key: String(key ?? ""), variant: "context", children: children(items) }, o),
  menuItem: (text, o) => node("menu_item", { text: String(text ?? "") }, o),
  checkbox: (state, label, o) => {
    const c = state === undefined || state === null || state === "" ? "off" : normalizeCheck(state);
    return node("checkbox", { check: c, text: String(label ?? "") }, o);
  },
  dialog: (title, items, o) => node("dialog", { text: String(title ?? ""), children: children(items) }, o),
  // A dag's detail is its selected row's, shown beneath it: ui.dag(rows, detail, opts).
  dag: (rows, detailOrOpts, o) => (Array.isArray(detailOrOpts)
    ? node("dag", { rows: normalizeRows(rows), children: detailOrOpts }, o)
    : node("dag", { rows: normalizeRows(rows) }, detailOrOpts)),
  diff: (lines, o) => node("diff", { diffLines: normalizeDiffLines(lines) }, o),
  alert: (title, childrenOrOpts, o) => (Array.isArray(childrenOrOpts)
    ? node("alert", { text: String(title ?? ""), children: childrenOrOpts }, o)
    : node("alert", { text: String(title ?? "") }, childrenOrOpts)),
  empty: (title, childrenOrOpts, o) => (Array.isArray(childrenOrOpts)
    ? node("empty", { text: String(title ?? ""), children: childrenOrOpts }, o)
    : node("empty", { text: String(title ?? "") }, childrenOrOpts)),
  stat: (label, value, o) => node("stat", { text: String(label ?? ""), value: String(value ?? "") }, o),
  radio: (v, opts, o) => node("radio", { value: String(v ?? ""), options: children(opts).map(String) }, o),
  slider: (v, o) => node("slider", { value: v === undefined || v === null ? "" : String(v) }, o),
  kbd: (keys, o) => (Array.isArray(keys)
    ? node("kbd", { options: keys.map(String) }, o)
    : node("kbd", { text: String(keys ?? "") }, o)),
  skeleton: (o) => node("skeleton", {}, o),
  spacer: (o) => node("spacer", {}, o),
  text: (t, o) => node("text", { text: String(t) }, o),
  icon: (name, o) => node("icon", { icon: String(name) }, o),
  pill: (t, o) => node("pill", { text: String(t) }, o),
  chip: (t, o) => node("chip", { text: String(t) }, o),
  button: (t, o) => node("button", { text: String(t ?? "") }, o),
  list: (items, row, o) => node("list", { children: children(items).map((it, i) => row(it, i)) }, o),
  input: (v, o) => node("input", { value: String(v ?? "") }, o),
  textarea: (v, o) => node("textarea", { value: String(v ?? "") }, o),
  toggle: (c, label, o) => node("toggle", { checked: !!c, text: String(label ?? "") }, o),
  select: (v, opts, o) => node("select", { value: String(v ?? ""), options: children(opts).map(String) }, o),
  combobox: (v, opts, o) => node("combobox", { value: String(v ?? ""), options: children(opts).map(String) }, o),
  tabs: (v, opts, o) => node("tabs", { value: String(v ?? ""), options: children(opts).map(String) }, o),
  table: (headers, rows, o) => {
    const list = children(rows);
    const isDataRows = list.length > 0 && list.every((r) => !(r instanceof UiNode) && r !== null && typeof r === "object" && Array.isArray(r.cells));
    if (isDataRows) {
      return node("table", { labels: children(headers).map(String), tableRows: list.map(normalizeTableRow) }, o);
    }
    return node("table", { labels: children(headers).map(String), children: list }, o);
  },
  log: (lines, o) => {
    const { caption, ...rest } = o || {};
    return node("log", {
      ...(caption !== undefined ? { text: String(caption ?? "") } : {}),
      logLines: children(lines).map(normalizeLogLine),
    }, rest);
  },
  kv: (items, o) => node("kv", { kvItems: children(items).map(normalizeKVItem) }, o),
  markdown: (t, o) => node("markdown", { text: String(t) }, o),
  code: (t, language, o) => node("code", { text: String(t), language: language ?? "" }, o),
  progress: (v, o) => (v !== null && typeof v === "object"
    ? node("progress", { progress: 0 }, v)
    : node("progress", { progress: v === undefined ? 0 : Number(v) }, o)),
  divider: (o) => node("divider", {}, o),
  // A chart: "line", "bar", "sparkline", "donut", "pie", "area", "stacked-bar",
  // or "heatmap", of series [{ name, values, tone }], its points/slices named
  // by opts.labels and itself by opts.caption, which is the node's text.
  chart: (type, series, o) => {
    const { caption, ...rest } = o || {};
    return node("chart", {
      chart: String(type),
      text: String(caption ?? ""),
      series: children(series).map((s) => ({ name: String(s.name ?? ""), tone: s.tone ?? "", values: children(s.values ?? []).map(Number) })),
    }, rest);
  },
  // A sandboxed 2D vector canvas of drawing commands
  // [{ op, x, y, w, h, r, x1, y1, x2, y2, cx1, cy1, cx2, cy2, strokeWidth,
  //    alpha, text, icon, size, tone, fillTone, strokeTone, hitId }].
  canvas: (commands, o) => {
    const { caption, ...rest } = o || {};
    return node("canvas", {
      text: String(caption ?? ""),
      canvasCommands: children(commands).map(normalizeCanvasCommand),
    }, rest);
  },
  // A time-axis timeline of lanes [{ id, label, spans }] or flat spans
  // [{ id, lane, kind, label, subtitle, tone, startMs, endMs }].
  timeline: (items, o) => {
    const { caption, ...rest } = o || {};
    return node("timeline", {
      text: String(caption ?? ""),
      timelineLanes: normalizeTimelineLanes(items),
    }, rest);
  },
  // A declarative interactive graph canvas of nodes [{ id, label, group, tone,
  // subtitle, weight, shape, icon, status, badges, x, y, hasPos, pinned,
  // contextMenu, contextArg }] and edges [{ from, to, label, tone, dashed,
  // active, kind }].
  graph: (nodes, edges, o) => {
    const { caption, ...rest } = o || {};
    return node("graph", {
      text: String(caption ?? ""),
      graphNodes: children(nodes).map((gn) => {
        const out = {
          id: String(gn.id ?? ""),
          label: String(gn.label ?? ""),
          group: String(gn.group ?? ""),
          tone: gn.tone ?? "",
          subtitle: String(gn.subtitle ?? ""),
        };
        if (gn.weight !== undefined) out.weight = Number(gn.weight);
        if (gn.shape !== undefined && gn.shape !== "") out.shape = String(gn.shape);
        if (gn.icon !== undefined && gn.icon !== "") out.icon = String(gn.icon);
        if (gn.status !== undefined && gn.status !== "") out.status = String(gn.status);
        if (Array.isArray(gn.badges) && gn.badges.length > 0) out.badges = normalizeBadges(gn.badges);
        if (gn.x !== undefined) out.x = Number(gn.x);
        if (gn.y !== undefined) out.y = Number(gn.y);
        if (gn.hasPos !== undefined) out.hasPos = Boolean(gn.hasPos);
        if (gn.pinned !== undefined) out.pinned = Boolean(gn.pinned);
        if (gn.contextMenu !== undefined && gn.contextMenu !== "") out.contextMenu = String(gn.contextMenu);
        if (gn.contextArg !== undefined && gn.contextArg !== "") out.contextArg = String(gn.contextArg);
        return out;
      }),
      graphEdges: children(edges).map((ge) => {
        const out = {
          from: String(ge.from ?? ""),
          to: String(ge.to ?? ""),
          label: String(ge.label ?? ""),
          tone: ge.tone ?? "",
          dashed: Boolean(ge.dashed),
        };
        if (ge.active !== undefined || ge.animated !== undefined) {
          out.active = Boolean(ge.active ?? ge.animated);
        }
        if (ge.kind !== undefined && ge.kind !== "") out.kind = String(ge.kind);
        return out;
      }),
    }, rest);
  },
});

// What the daemon calls.
// A callback and its declarative effects share a single guest crossing.
async function invoke(token, options, callback) {
  const {id, stateKey = "", ctxJson, values, gesture} = options;
  const frame = {stateKey, reloads: [], logs: [], pending: []};
  const ctx = makeContext(ctxJson, token, frame, id, stateKey, values, gesture);
  frame.ctx = ctx;
  frame.stateKey = options.stateKey ?? ctx.scopeKey;
  active = frame;
  try {
    const block = id && need(id);
    const state = id && getState(id, stateKey);
    const output = await callback(ctx, block, state);
    await Promise.all(frame.pending);
    const effects = {output, reloads: frame.reloads, logs: frame.logs};
    if (block) {
      effects.refresh = Number(typeof block.refresh === "function" ? block.refresh(state, ctx) : block.refresh) || 0;
      effects.subscribes = (typeof block.subscribes === "function" ? block.subscribes(state, ctx) : block.subscribes) ?? [];
    }
    return JSON.stringify(effects);
  } finally {
    active = null;
  }
}

const R = {
  boot(p) { plugin = p; return R; },
  activate(token) {
    if (typeof plugin?.activate !== "function") throw new Error("the entry module's default export has no activate");
    return invoke(token, {}, async () => {
      await plugin.activate(mako);
      return [...blocks].filter(([, block]) => typeof block.onEvent === "function").map(([id]) => id);
    });
  },
  load(token, id, stateKey, ctxJson) {
    return invoke(token, {id, stateKey, ctxJson}, (ctx, block, state) => block.load?.(state, ctx));
  },
  render(token, id, stateKey, ctxJson) {
    return invoke(token, {id, stateKey, ctxJson}, (ctx, block, state) => block.render(state, ui, ctx));
  },
  event(token, id, stateKey, ctxJson, name, args, valsJson) {
    return invoke(token, {id, stateKey, ctxJson, values: JSON.parse(valsJson || "{}"), gesture: true}, (ctx, block, state) => {
      const on = block.on ?? {};
      if (!Object.hasOwn(on, name)) throw new Error(`block ${id} takes no message ${name}`);
      return on[name](state, ctx, ...JSON.parse(args));
    });
  },
  blockEvent(token, id, stateKey, ctxJson, json) {
    return invoke(token, {id, stateKey, ctxJson}, (ctx, block, state) => block.onEvent?.(state, ctx, decodePluginEvent(JSON.parse(json))));
  },
  command(token, id, ctxJson, arg) {
    return invoke(token, {ctxJson, gesture: true}, ctx => commands.get(id)(ctx, arg));
  },
  callTool(token, id, argsJson, ctxJson) {
    return invoke(token, {ctxJson}, async ctx => (await tools.get(id)(JSON.parse(argsJson || "{}"), ctx)) ?? null);
  },
  pluginEvents(token, ctxJson, json) {
    return invoke(token, {ctxJson}, async ctx => {
      for (const wire of JSON.parse(json)) {
        const ev = decodePluginEvent(wire);
        for (const [topic, listeners] of handlers) {
          if (topic === ev.topic || (topic.endsWith(".*") && ev.topic.startsWith(topic.slice(0, -1)))) {
            for (const fn of [...listeners]) await fn(ev, ctx);
          }
        }
      }
    });
  },
  tick(token, json) {
    return invoke(token, {}, () => tickHandler?.(JSON.parse(json)));
  },
  takeBackground() {
    if (!bgDirty) return "";
    bgDirty = false;
    return JSON.stringify(bgSchedule || { interval: 0, scopes: [] });
  },
  save(id, scopeKey) {
    const sk = scopeKey || "";
    const byScope = states.get(id);
    return JSON.stringify(byScope && byScope.has(sk) ? byScope.get(sk) : null);
  },
  restore(id, scopeKey, json) {
    const sk = scopeKey || "";
    const v = JSON.parse(json);
    if (blocks.has(id) && v !== null) {
      let byScope = states.get(id);
      if (!byScope) {
        byScope = new Map();
        states.set(id, byScope);
      }
      byScope.set(sk, v);
    }
  },
  evict(id, scopeKey) {
    const sk = scopeKey || "";
    const byScope = states.get(id);
    if (byScope) byScope.delete(sk);
  },
};

export default R;

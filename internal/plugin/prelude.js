// The prelude of a plugin's runtime: it builds the mako object a plugin's
// activate is given, from the Host API's generated bindings, keeps the
// blocks and commands the plugin registers with their state, and is what
// the daemon calls into. Nothing here is a boundary: the plugin runs in
// the same realm and may change any of it, so the daemon checks every
// call of the Host API and every tree a render returns.
import { hostApi } from "@mako/host.js";

const bridge = globalThis.__makoCall;
const declared = JSON.parse(globalThis.__makoDeclared);
// What the plugin is not to lean on: the bridge, which the bindings hold,
// and timers, which would outlive the call that set them.
for (const name of ["__makoCall", "__makoDeclared", "setTimeout", "setInterval", "clearTimeout", "clearInterval", "std", "os"]) {
  try {
    delete globalThis[name];
  } catch {}
}

const host = hostApi(async (method, req) =>
  JSON.parse(await bridge(method, JSON.stringify(req === undefined ? {} : req))));

const blocks = new Map();
// states maps blockId -> Map<scopeKey, stateObj>
const states = new Map();
// formValues maps blockId -> Map<scopeKey, valuesObj>
const formValues = new Map();
const blockContexts = new Map();
const commands = new Map();
const tools = new Map();
// reloads maps `${id}\0${scopeKey}` -> { id, scope }
const reloads = new Map();
let bgSchedule = null;
let bgDirty = false;
// i18nCatalogs maps normalized BCP-47 locale tag (e.g. "ko-kr", "ko", "en") -> Map<string, string>
const i18nCatalogs = new Map();
let plugin = null;
let activeScope = "";
let activeStateKey = "";
let activeCtx = null;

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
    : (activeCtx && activeCtx.locale) || "en";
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

function resolveScopeArg(scopeKey) {
  return scopeKey === undefined ? activeStateKey : String(scopeKey || "");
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

const agentsApi = Object.freeze({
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
      format: String(r.format || ""),
      jsonSchema: typeof r.jsonSchema === "string"
        ? r.jsonSchema
        : (r.jsonSchema ? JSON.stringify(r.jsonSchema) : ""),
      timeoutMs: Number(r.timeoutMs || 0),
      title: String(r.title || ""),
      tag: String(r.tag || ""),
      checkout: String(r.checkout || ""),
    });
  },
  cancel(requestId) {
    return host.agents.cancelAsk(
      typeof requestId === "string" ? { requestId } : (requestId || {}),
    );
  },
});

function makeContext(ctxJson) {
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
    cancel: (requestId) => agentsApi.cancel(requestId),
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
    scopedChanges: (req) => host.git.scopedChanges(withTarget(req)),
    history: (req) => host.git.history(withTarget(req)),
    showCommit: (req) => host.git.showCommit(
      typeof req === "string" ? { target: defaultTarget(), hash: req } : withTarget(req),
    ),
    watch: (req) => host.git.watch(withTarget(req)),
    unwatch: (req) => host.git.unwatch(withTarget(req)),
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
      typeof req === "number" ? { target: defaultTarget(), runId: req } : withTarget(req),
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
  const withFolder = (o) => {
    const r = { ...(o || {}) };
    if (r.node === undefined || r.node === "") r.node = node;
    if (r.folder === undefined || r.folder === "") r.folder = folder;
    return r;
  };
  const scopedUi = Object.freeze({
    openDiff: (o) => host.commands.runCommand({ id: "mako.openDiff", arg: JSON.stringify(withFolder(o)) }),
    searchDiff: (o) => host.commands.runCommand({ id: "mako.searchDiff", arg: JSON.stringify(withFolder(o)) }),
    openFile: (o) => {
      const r = typeof o === "string" ? { path: o } : { ...(o || {}) };
      if (r.node === undefined || r.node === "") r.node = node;
      return host.commands.runCommand({ id: "mako.openFile", arg: JSON.stringify(r) });
    },
    openTab: (o) => {
      const r = typeof o === "string" ? { block: o } : { ...(o || {}) };
      if (r.scope === undefined) r.scope = scopeKey;
      return host.commands.runCommand({ id: "mako.openTab", arg: JSON.stringify(r) });
    },
    closeTab: (o) => {
      const r = typeof o === "string" ? { block: o } : { ...(o || {}) };
      if (r.key === undefined && tab) r.key = tab.key;
      return host.commands.runCommand({ id: "mako.closeTab", arg: JSON.stringify(r) });
    },
    openSession: (o) => {
      const r = typeof o === "string" ? { sessionId: o } : { ...(o || {}) };
      return host.commands.runCommand({ id: "mako.openSession", arg: JSON.stringify(r) });
    },
    copy: (text) => host.commands.runCommand({ id: "mako.copyText", arg: String(text ?? "") }),
    openForge: (o) => host.commands.runCommand({ id: "mako.openForge", arg: JSON.stringify(withFolder(o)) }),
    showRepository: (o) => {
      const r = typeof o === "string" ? { folder: o } : { ...(o || {}) };
      if (r.node === undefined || r.node === "") r.node = node;
      return host.commands.runCommand({ id: "mako.showRepository", arg: JSON.stringify(r) });
    },
    createPullRequest: (o) => host.commands.runCommand({ id: "mako.createPullRequest", arg: JSON.stringify(withFolder(o)) }),
    newSession: (o) => host.commands.runCommand({ id: "mako.newSession", arg: JSON.stringify(withFolder(o)) }),
    draftMessage: (text) => host.commands.runCommand({ id: "mako.draftMessage", arg: String(text ?? "") }),
    toast: (msg) => host.commands.runCommand({ id: "mako.toast", arg: String(msg ?? "") }),
    openUrl: (url) => host.commands.runCommand({ id: "mako.openUrl", arg: String(url ?? "") }),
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
    ui: scopedUi,
  });
}

const defaultGlobalCtx = makeContext("");

const mako = Object.freeze({
  ...host,
  decision: decisionApi,
  agents: agentsApi,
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
    state(id, scopeKey) {
      return getState(id, resolveScopeArg(scopeKey));
    },
    values(id, scopeKey) {
      need(id);
      const sk = resolveScopeArg(scopeKey);
      const byScope = formValues.get(id);
      return Object.freeze({ ...((byScope && byScope.get(sk)) || {}) });
    },
    reload(id, scopeKey) {
      need(id);
      const sk = resolveScopeArg(scopeKey);
      reloads.set(`${id}\0${sk}`, { id, scope: sk });
    },
    context(id) {
      need(id);
      return blockContexts.get(id) || activeCtx || defaultGlobalCtx;
    },
  }),
  commands: Object.freeze({
    ...host.commands,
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
      set(spec) {
        const interval = Math.max(0, Math.floor(Number(spec?.interval) || 0));
        const scopes = Array.isArray(spec?.scopes) ? spec.scopes.map(String).filter(Boolean) : [];
        bgSchedule = { interval, scopes };
        bgDirty = true;
      },
      clear() {
        bgSchedule = { interval: 0, scopes: [] };
        bgDirty = true;
      },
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
}

const options = [
  "key", "text", "tone", "variant", "weight", "size", "grow", "gap", "columns", "ratio", "fill",
  "icon", "checked", "value", "disabled", "onTap", "onDoubleTap", "onChange", "onSubmit", "onLink",
  "drag", "dragGroup", "onDrop", "dropAccept", "direction", "maxHeight", "layout", "minimap", "placeholder", "labels",
  "badges", "check", "onCheck", "contextMenu", "contextArg", "rows",
  "min", "max", "step", "diffLines", "diffFrom", "diffTo", "language",
  "width", "height", "pan", "zoom",
];

function node(kind, fields, opts) {
  const n = new UiNode(kind, fields);
  for (const [k, v] of Object.entries(opts || {})) {
    if (!options.includes(k)) throw new Error(`${k} is not an option of a node`);
    if (v === undefined) continue;
    if (k === "key" || k === "text" || k === "drag" || k === "dragGroup" || k === "direction" || k === "variant" || k === "value" || k === "layout" || k === "contextMenu" || k === "contextArg" || k === "placeholder" || k === "diffFrom" || k === "diffTo" || k === "language") {
      n.n[k] = String(v ?? "");
    } else if (k === "check") {
      n.n.check = normalizeCheck(v);
    } else if (k === "badges") {
      n.n.badges = normalizeBadges(v);
    } else if (k === "rows") {
      n.n.rows = normalizeRows(v);
    } else if (k === "diffLines") {
      n.n.diffLines = normalizeDiffLines(v);
    } else if (k === "labels" || k === "dropAccept") {
      n.n[k] = children(v).map(String);
    } else if (k === "maxHeight" || k === "columns" || k === "ratio" || k === "min" || k === "max" || k === "step" || k === "width" || k === "height") {
      n.n[k] = Number(v);
    } else if (k === "fill" || k === "checked" || k === "disabled" || k === "minimap" || k === "pan" || k === "zoom") {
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
  tabs: (v, opts, o) => node("tabs", { value: String(v ?? ""), options: children(opts).map(String) }, o),
  table: (headers, rows, o) => node("table", { labels: children(headers).map(String), children: children(rows) }, o),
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
const R = {
  boot(p) {
    plugin = p;
    return R;
  },
  async activate() {
    if (!plugin || typeof plugin.activate !== "function") {
      throw new Error("the entry module's default export has no activate");
    }
    await plugin.activate(mako);
  },
  blocks: () => JSON.stringify([...blocks.keys()]),
  async load(id, scopeKey, ctxJson) {
    const b = need(id);
    const sk = scopeKey || "";
    const ctx = makeContext(ctxJson);
    const prevScope = activeScope;
    const prevStateKey = activeStateKey;
    const prevCtx = activeCtx;
    const prevBlockCtx = blockContexts.get(id);
    activeScope = ctx.scopeKey;
    activeStateKey = sk;
    activeCtx = ctx;
    blockContexts.set(id, ctx);
    try {
      if (typeof b.load === "function") await b.load(getState(id, sk), ctx);
    } finally {
      activeScope = prevScope;
      activeStateKey = prevStateKey;
      activeCtx = prevCtx;
      if (prevBlockCtx === undefined) blockContexts.delete(id);
      else blockContexts.set(id, prevBlockCtx);
    }
  },
  render(id, scopeKey, ctxJson) {
    const sk = scopeKey || "";
    const ctx = makeContext(ctxJson);
    const prevScope = activeScope;
    const prevStateKey = activeStateKey;
    const prevCtx = activeCtx;
    const prevBlockCtx = blockContexts.get(id);
    activeScope = ctx.scopeKey;
    activeStateKey = sk;
    activeCtx = ctx;
    blockContexts.set(id, ctx);
    try {
      return JSON.stringify(need(id).render(getState(id, sk), ui, ctx));
    } finally {
      activeScope = prevScope;
      activeStateKey = prevStateKey;
      activeCtx = prevCtx;
      if (prevBlockCtx === undefined) blockContexts.delete(id);
      else blockContexts.set(id, prevBlockCtx);
    }
  },
  async event(id, scopeKey, ctxJson, name, args, valsJson) {
    const b = need(id);
    const sk = scopeKey || "";
    const ctx = makeContext(ctxJson);
    const on = b.on || {};
    const h = Object.prototype.hasOwnProperty.call(on, name) ? on[name] : undefined;
    if (typeof h !== "function") throw new Error(`block ${id} takes no message ${name}`);
    const parsedVals = valsJson ? JSON.parse(valsJson) : {};
    let byScope = formValues.get(id);
    if (!byScope) {
      byScope = new Map();
      formValues.set(id, byScope);
    }
    byScope.set(sk, parsedVals);
    const prevScope = activeScope;
    const prevStateKey = activeStateKey;
    const prevCtx = activeCtx;
    const prevBlockCtx = blockContexts.get(id);
    activeScope = ctx.scopeKey;
    activeStateKey = sk;
    activeCtx = ctx;
    blockContexts.set(id, ctx);
    try {
      await h(getState(id, sk), ...JSON.parse(args));
    } finally {
      byScope.delete(sk);
      activeScope = prevScope;
      activeStateKey = prevStateKey;
      activeCtx = prevCtx;
      if (prevBlockCtx === undefined) blockContexts.delete(id);
      else blockContexts.set(id, prevBlockCtx);
    }
  },
  async command(id, ctxJson, arg) {
    const run = commands.get(id);
    if (!run) throw new Error(`the plugin registered nothing for command ${id}`);
    const ctx = makeContext(ctxJson);
    const prevScope = activeScope;
    const prevStateKey = activeStateKey;
    const prevCtx = activeCtx;
    activeScope = ctx.scopeKey;
    activeStateKey = ctx.scopeKey;
    activeCtx = ctx;
    try {
      await run(ctx, typeof arg === "string" ? arg : "");
    } finally {
      activeScope = prevScope;
      activeStateKey = prevStateKey;
      activeCtx = prevCtx;
    }
  },
  async callTool(id, argsJson, ctxJson) {
    const run = tools.get(id);
    if (!run) throw new Error(`the plugin registered nothing for tool ${id}`);
    const ctx = makeContext(ctxJson);
    const prevScope = activeScope;
    const prevStateKey = activeStateKey;
    const prevCtx = activeCtx;
    activeScope = ctx.scopeKey;
    activeStateKey = ctx.scopeKey;
    activeCtx = ctx;
    try {
      const res = await run(argsJson ? JSON.parse(argsJson) : {}, ctx);
      return JSON.stringify(res === undefined ? null : res);
    } finally {
      activeScope = prevScope;
      activeStateKey = prevStateKey;
      activeCtx = prevCtx;
    }
  },
  // An event a plugin subscribed to: the handler of its kind in the
  // default export's on, if it has one.
  async sessionEvent(json) {
    const ev = JSON.parse(json);
    const on = (plugin && plugin.on) || {};
    const h = Object.prototype.hasOwnProperty.call(on, ev.kind) ? on[ev.kind] : undefined;
    if (typeof h === "function") await h.call(plugin, ev);
  },
  async dbSyncEvent(json) {
    const ev = JSON.parse(json);
    const on = (plugin && plugin.on) || {};
    const h = Object.prototype.hasOwnProperty.call(on, "dbSync") ? on.dbSync : undefined;
    if (typeof h === "function") await h.call(plugin, ev);
  },
  async gitDone(json) {
    const ev = JSON.parse(json);
    const on = (plugin && plugin.on) || {};
    const h = Object.prototype.hasOwnProperty.call(on, "gitDone") ? on.gitDone : undefined;
    if (typeof h !== "function") return;
    const prevScope = activeScope;
    activeScope = (ev && typeof ev.scopeKey === "string") ? ev.scopeKey : "";
    try {
      await h.call(plugin, ev);
    } finally {
      activeScope = prevScope;
    }
  },
  async forgeDone(json) {
    const ev = JSON.parse(json);
    const on = (plugin && plugin.on) || {};
    const h = Object.prototype.hasOwnProperty.call(on, "forgeDone") ? on.forgeDone : undefined;
    if (typeof h !== "function") return;
    const prevScope = activeScope;
    activeScope = (ev && typeof ev.scopeKey === "string") ? ev.scopeKey : "";
    try {
      await h.call(plugin, ev);
    } finally {
      activeScope = prevScope;
    }
  },
  async tick(json) {
    const ev = json ? JSON.parse(json) : {};
    const on = (plugin && plugin.on) || {};
    const h = Object.prototype.hasOwnProperty.call(on, "tick") ? on.tick : undefined;
    if (typeof h === "function") await h.call(plugin, ev);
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
    const vals = formValues.get(id);
    if (vals) vals.delete(sk);
  },
  refresh: (id) => String(Number(need(id).refresh) || 0),
  takeReloads() {
    const out = [...reloads.values()];
    reloads.clear();
    return JSON.stringify(out);
  },
};

export default R;

// Prelude loaded into each custom-actions QuickJS runtime before actions.js.
const __makoActionsPrelude = (() => {
  const __validateAction = globalThis.__makoValidateAction;
  delete globalThis.__makoValidateAction;
  const __validateEvent = globalThis.__makoValidateEvent;
  delete globalThis.__makoValidateEvent;
  const __parseInterval = globalThis.__makoParseInterval;
  delete globalThis.__makoParseInterval;
  const __startHostOp = globalThis.__makoStartHostOp;
  delete globalThis.__makoStartHostOp;
  const __settleRun = globalThis.__makoSettleRun;
  delete globalThis.__makoSettleRun;
  const __recordLog = globalThis.__makoRecordLog;
  delete globalThis.__makoRecordLog;
  const __scheduleTimer = globalThis.__makoScheduleTimer;
  delete globalThis.__makoScheduleTimer;
  const __cancelTimer = globalThis.__makoCancelTimer;
  delete globalThis.__makoCancelTimer;

  const __rawSetTimeout = globalThis.setTimeout;
  for (const name of ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "std", "os"]) {
    try {
      delete globalThis[name];
    } catch (_) {}
  }

  const __actions = new Map();
  const __actionList = [];
  const __events = new Map();
  const __timers = [];
  const __pending = new Map();
  const __userTimers = new Map();

  let __registrationClosed = false;
  let __registrationError = "";
  let __nextReqId = 1;
  let __nextTimerId = 1;
  let __currentRunId = "";

  function __drain() {
    return new Promise((resolve) => {
      __rawSetTimeout(() => {
        __currentRunId = "";
        resolve(true);
      }, 0);
    });
  }

  function __withRun(runId, fn) {
    return function (...args) {
      const prev = __currentRunId;
      if (runId) {
        __currentRunId = runId;
      }
      try {
        return fn.apply(this, args);
      } finally {
        if (prev) {
          __currentRunId = prev;
        }
      }
    };
  }

  // Propagate lexical run context across explicit Promise .then/.catch/.finally chains.
  const __origPromiseThen = Promise.prototype.then;
  Promise.prototype.then = function (onFulfilled, onRejected) {
    const captured = __currentRunId;
    const wf = typeof onFulfilled === "function" && captured
      ? __withRun(captured, onFulfilled)
      : onFulfilled;
    const wr = typeof onRejected === "function" && captured
      ? __withRun(captured, onRejected)
      : onRejected;
    return __origPromiseThen.call(this, wf, wr);
  };

  function __requireRuntimeContext(apiName) {
    if (!__registrationClosed) {
      const msg = `${apiName} cannot be called at top level while loading actions.js`;
      if (!__registrationError) {
        __registrationError = msg;
      }
      throw new Error(msg);
    }
    if (!__currentRunId) {
      throw new Error(`${apiName} must be called inside a mako.action, mako.on, or mako.every handler`);
    }
    return __currentRunId;
  }

  function __cleanupRunTimers(runId) {
    if (!runId) return;
    for (const [id, entry] of __userTimers.entries()) {
      if (entry.runId === runId) {
        __userTimers.delete(id);
        try {
          __cancelTimer(id);
        } catch (_) {}
      }
    }
  }

  function __installUserTimer(repeat, cb, delay, args) {
    const apiName = repeat ? "setInterval()" : "setTimeout()";
    const runId = __requireRuntimeContext(apiName);
    if (typeof cb !== "function") {
      throw new TypeError(`${apiName} callback must be a function`);
    }
    const n = Number(delay);
    const ms = Number.isFinite(n) && n > 0 ? Math.floor(n) : 0;
    const id = __nextTimerId++;
    __userTimers.set(id, {
      runId,
      repeat,
      ms,
      fn: () => cb(...args),
    });
    __scheduleTimer(runId, id, ms);
    return id;
  }

  function __clearUserTimer(id) {
    const n = Number(id);
    if (Number.isFinite(n) && __userTimers.delete(n)) {
      try {
        __cancelTimer(n);
      } catch (_) {}
    }
  }

  globalThis.setTimeout = function (cb, delay, ...args) {
    return __installUserTimer(false, cb, delay, args);
  };
  globalThis.setInterval = function (cb, delay, ...args) {
    return __installUserTimer(true, cb, delay, args);
  };
  globalThis.clearTimeout = __clearUserTimer;
  globalThis.clearInterval = __clearUserTimer;

  function __formatArg(v) {
    if (typeof v === "string") return v;
    if (v === undefined) return "undefined";
    if (v === null) return "null";
    if (v instanceof Error) return v.message || String(v);
    if (typeof v === "object") {
      try {
        return JSON.stringify(v);
      } catch (_) {
        return String(v);
      }
    }
    return String(v);
  }

  function __log(level, ...args) {
    const text = args.map(__formatArg).join(" ");
    __recordLog(__currentRunId || "", level, text);
  }

  function __hostCall(apiName, op, payloadObj) {
    const runId = __requireRuntimeContext(apiName);
    const reqId = String(__nextReqId++);
    const payload = JSON.stringify(payloadObj === undefined ? {} : payloadObj);
    return new Promise((resolve, reject) => {
      __pending.set(reqId, {
        runId,
        resolve: __withRun(runId, resolve),
        reject: __withRun(runId, reject),
      });
      try {
        __startHostOp(runId, reqId, op, payload);
      } catch (err) {
        __pending.delete(reqId);
        reject(err);
      }
    });
  }

  function action(id, arg1, arg2) {
    if (__registrationClosed) {
      throw new Error("mako.action() must be called at top level while loading actions.js");
    }
    if (typeof id !== "string") {
      throw new TypeError("mako.action id must be a string");
    }
    if (__actions.has(id)) {
      throw new Error(`duplicate mako.action id "${id}"`);
    }
    let meta = {};
    let fn = null;
    if (typeof arg1 === "function" && arg2 === undefined) {
      fn = arg1;
    } else if (arg1 && typeof arg1 === "object" && !Array.isArray(arg1)) {
      meta = arg1;
      if (typeof arg2 === "function") {
        fn = arg2;
      } else if (arg2 === undefined && typeof meta.run === "function") {
        fn = meta.run;
      } else if (arg2 === undefined && typeof meta.handler === "function") {
        fn = meta.handler;
      } else {
        throw new TypeError("mako.action handler must be a function");
      }
    } else {
      throw new TypeError("mako.action expects (id, fn) or (id, meta, fn)");
    }

    const title = typeof meta.title === "string" && meta.title.trim() !== "" ? meta.title.trim() : id;
    const description = typeof meta.description === "string" ? meta.description.trim() : "";
    const rawShortcut = meta.shortcut === undefined || meta.shortcut === null ? "" : meta.shortcut;
    if (typeof rawShortcut !== "string") {
      throw new TypeError("mako.action shortcut must be a string");
    }
    const canonShortcut = __validateAction(id, rawShortcut);

    const entry = {
      id,
      title,
      description,
      shortcut: canonShortcut,
      fn,
    };
    __actions.set(id, entry);
    __actionList.push({
      id: entry.id,
      title: entry.title,
      description: entry.description,
      shortcut: entry.shortcut,
    });
  }

  function on(eventName, fn) {
    if (__registrationClosed) {
      throw new Error("mako.on() must be called at top level while loading actions.js");
    }
    if (typeof eventName !== "string") {
      throw new TypeError("mako.on event must be a string");
    }
    if (typeof fn !== "function") {
      throw new TypeError("mako.on handler must be a function");
    }
    __validateEvent(eventName);
    let list = __events.get(eventName);
    if (!list) {
      list = [];
      __events.set(eventName, list);
    }
    list.push(fn);
  }

  function every(interval, fn) {
    if (__registrationClosed) {
      throw new Error("mako.every() must be called at top level while loading actions.js");
    }
    if (typeof interval !== "string" && typeof interval !== "number") {
      throw new TypeError("mako.every interval must be a duration string or positive millisecond number");
    }
    if (typeof fn !== "function") {
      throw new TypeError("mako.every handler must be a function");
    }
    const ms = __parseInterval(typeof interval === "number" ? String(interval) : interval, typeof interval === "number");
    __timers.push({ intervalMs: ms, fn });
  }

  function input(promptOrOpts, maybeOpts) {
    __requireRuntimeContext("mako.input()");
    let opts = {};
    if (typeof promptOrOpts === "string") {
      opts = Object.assign({}, maybeOpts && typeof maybeOpts === "object" ? maybeOpts : {}, {
        prompt: promptOrOpts,
      });
    } else if (promptOrOpts && typeof promptOrOpts === "object") {
      opts = Object.assign({}, promptOrOpts);
    } else if (promptOrOpts !== undefined) {
      throw new TypeError("mako.input expects a prompt string or options object");
    }
    const defaultValue = opts.defaultValue !== undefined
      ? String(opts.defaultValue)
      : (opts.default !== undefined ? String(opts.default) : "");
    return __hostCall("mako.input()", "prompt.input", {
      title: typeof opts.title === "string" ? opts.title : "",
      prompt: typeof opts.prompt === "string" ? opts.prompt : "",
      placeholder: typeof opts.placeholder === "string" ? opts.placeholder : "",
      defaultValue,
    }).then((res) => {
      if (res && res.cancelled) {
        if (opts.throwOnCancel) {
          throw new Error("input prompt cancelled");
        }
        return null;
      }
      return res ? res.value : null;
    });
  }

  function __normalizePickItems(rawItems) {
    if (!Array.isArray(rawItems)) {
      throw new TypeError("mako.pick items must be an array");
    }
    const items = [];
    for (let i = 0; i < rawItems.length; i++) {
      const item = rawItems[i];
      if (typeof item === "string" || typeof item === "number") {
        const s = String(item);
        items.push({ id: s, label: s, description: "", raw: item });
      } else if (item && typeof item === "object") {
        const labelRaw = item.label ?? item.title ?? item.id ?? item.value;
        const idRaw = item.id ?? item.value ?? labelRaw;
        if (idRaw === undefined || idRaw === null || String(idRaw) === "") {
          throw new TypeError(`mako.pick item at index ${i} must have an id or label`);
        }
        const id = String(idRaw);
        const label = labelRaw !== undefined && labelRaw !== null && String(labelRaw) !== "" ? String(labelRaw) : id;
        const description = typeof (item.description ?? item.detail) === "string" ? (item.description ?? item.detail) : "";
        items.push({ id, label, description, raw: item });
      } else {
        throw new TypeError(`mako.pick item at index ${i} must be a string or object`);
      }
    }
    return items;
  }

  function pick(arg0, arg1, arg2) {
    __requireRuntimeContext("mako.pick()");
    let opts = {};
    let rawItems;
    if (Array.isArray(arg0)) {
      rawItems = arg0;
      if (arg1 && typeof arg1 === "object") {
        opts = Object.assign({}, arg1);
      }
    } else if (typeof arg0 === "string") {
      if (!Array.isArray(arg1)) {
        throw new TypeError("mako.pick(prompt, items, opts?) requires an items array");
      }
      rawItems = arg1;
      opts = Object.assign({}, arg2 && typeof arg2 === "object" ? arg2 : {}, {
        prompt: arg0,
      });
    } else if (arg0 && typeof arg0 === "object") {
      opts = Object.assign({}, arg0);
      rawItems = opts.items;
    } else {
      throw new TypeError("mako.pick expects (items, opts?), (prompt, items, opts?), or ({ items, ... })");
    }

    const norm = __normalizePickItems(rawItems);
    if (norm.length === 0) {
      return Promise.resolve(null);
    }
    const wireItems = norm.map(({ id, label, description }) => ({ id, label, description }));
    return __hostCall("mako.pick()", "prompt.pick", {
      title: typeof opts.title === "string" ? opts.title : "",
      prompt: typeof opts.prompt === "string" ? opts.prompt : "",
      placeholder: typeof opts.placeholder === "string" ? opts.placeholder : "",
      items: wireItems,
    }).then((res) => {
      if (res && res.cancelled) {
        if (opts.throwOnCancel) {
          throw new Error("pick prompt cancelled");
        }
        return null;
      }
      const chosenId = res ? res.value : "";
      if (opts.returnItem) {
        const hit = norm.find((it) => it.id === chosenId);
        return hit ? hit.raw : null;
      }
      return chosenId;
    });
  }

  const sessions = Object.freeze({
    list(filter) {
      __requireRuntimeContext("mako.sessions.list()");
      return __hostCall("mako.sessions.list()", "sessions.list", {}).then((list) => {
        if (!filter || typeof filter !== "object") {
          return list;
        }
        return list.filter((s) => {
          if (filter.project && s.project !== filter.project) return false;
          if (filter.agent && s.agent !== filter.agent) return false;
          if (filter.state && s.state !== filter.state) return false;
          if (filter.status && s.status !== filter.status) return false;
          return true;
        });
      });
    },

    open(arg0, arg1) {
      __requireRuntimeContext("mako.sessions.open()");
      let opts;
      if (typeof arg0 === "string") {
        opts = Object.assign({}, arg1 && typeof arg1 === "object" ? arg1 : {}, { agent: arg0 });
      } else if (arg0 && typeof arg0 === "object") {
        opts = Object.assign({}, arg0);
      } else {
        throw new TypeError("mako.sessions.open expects an agent string or options object");
      }
      return __hostCall("mako.sessions.open()", "sessions.open", {
        agent: typeof opts.agent === "string" ? opts.agent : (typeof opts.target === "string" ? opts.target : ""),
        profile: typeof opts.profile === "string" ? opts.profile : "",
        project: typeof opts.project === "string" ? opts.project : "",
        prompt: typeof opts.prompt === "string" ? opts.prompt : "",
        name: typeof opts.name === "string" ? opts.name : "",
        args: Array.isArray(opts.args) ? opts.args.map(String) : [],
        worktree: Boolean(opts.worktree),
        branch: typeof opts.branch === "string" ? opts.branch : "",
      });
    },

    send(arg0, arg1, arg2) {
      __requireRuntimeContext("mako.sessions.send()");
      let req;
      if (typeof arg0 === "string") {
        const extra = arg2 && typeof arg2 === "object" ? arg2 : {};
        req = {
          sessionId: arg0,
          text: arg1 === undefined || arg1 === null ? "" : String(arg1),
          enter: extra.enter !== undefined ? Boolean(extra.enter) : !extra.raw,
          raw: Boolean(extra.raw),
        };
      } else if (arg0 && typeof arg0 === "object") {
        req = {
          sessionId: String(arg0.sessionId ?? arg0.id ?? ""),
          text: arg0.text === undefined || arg0.text === null ? "" : String(arg0.text),
          enter: arg0.enter !== undefined ? Boolean(arg0.enter) : !arg0.raw,
          raw: Boolean(arg0.raw),
        };
      } else {
        throw new TypeError("mako.sessions.send expects (sessionId, text, opts?) or ({ sessionId, text, ... })");
      }
      return __hostCall("mako.sessions.send()", "sessions.send", req);
    },

    rename(arg0, arg1) {
      __requireRuntimeContext("mako.sessions.rename()");
      let sessionId = "";
      let name = "";
      if (typeof arg0 === "string") {
        sessionId = arg0;
        name = arg1 === undefined || arg1 === null ? "" : String(arg1);
      } else if (arg0 && typeof arg0 === "object") {
        sessionId = String(arg0.sessionId ?? arg0.id ?? "");
        name = arg0.name === undefined || arg0.name === null ? "" : String(arg0.name);
      } else {
        throw new TypeError("mako.sessions.rename expects (sessionId, name) or ({ sessionId, name })");
      }
      return __hostCall("mako.sessions.rename()", "sessions.rename", { sessionId, name });
    },
  });

  globalThis.console = Object.freeze({
    log: (...args) => __log("info", ...args),
    info: (...args) => __log("info", ...args),
    warn: (...args) => __log("warn", ...args),
    error: (...args) => __log("error", ...args),
    debug: (...args) => __log("debug", ...args),
  });

  globalThis.mako = Object.freeze({
    action,
    on,
    every,
    input,
    pick,
    sessions,
    log: (...args) => __log("info", ...args),
  });

  function __serializeOutcome(val) {
    if (val === undefined) return "";
    try {
      const s = JSON.stringify(val);
      return s === undefined ? "" : s;
    } catch (_) {
      return JSON.stringify(String(val));
    }
  }

  function __errString(err) {
    if (err instanceof Error) {
      return err.name && err.name !== "Error" ? `${err.name}: ${err.message}` : err.message;
    }
    return String(err);
  }

  function __runAsync(runId, starter) {
    __currentRunId = runId;
    __origPromiseThen.call(
      __origPromiseThen.call(Promise.resolve(), __withRun(runId, starter)),
      (val) => {
        __cleanupRunTimers(runId);
        __settleRun(runId, true, __serializeOutcome(val), "");
      },
      (err) => {
        __cleanupRunTimers(runId);
        __settleRun(runId, false, "", __errString(err));
      }
    );
    return __drain();
  }

  return Object.freeze({
    sealAndSummarize() {
      if (__registrationError) {
        throw new Error(__registrationError);
      }
      __registrationClosed = true;
      return JSON.stringify({
        actions: __actionList,
        events: Array.from(__events.keys()),
        timersMs: __timers.map((t) => t.intervalMs),
      });
    },

    startAction(runId, actionId, ctxJson) {
      const entry = __actions.get(actionId);
      if (!entry) {
        __settleRun(runId, false, "", `unknown custom action "${actionId}"`);
        return __drain();
      }
      const ctx = JSON.parse(ctxJson);
      return __runAsync(runId, () => entry.fn(ctx));
    },

    startEvent(runId, eventName, payloadJson) {
      const list = __events.get(eventName);
      if (!list || list.length === 0) {
        __settleRun(runId, true, "", "");
        return __drain();
      }
      const ev = JSON.parse(payloadJson);
      return __runAsync(runId, async () => {
        for (const fn of list) {
          await fn(ev);
        }
      });
    },

    startTimer(runId, index, payloadJson) {
      const entry = __timers[index];
      if (!entry) {
        __settleRun(runId, true, "", "");
        return __drain();
      }
      const ev = JSON.parse(payloadJson);
      return __runAsync(runId, () => entry.fn(ev));
    },

    fireUserTimer(runId, timerId) {
      const entry = __userTimers.get(timerId);
      if (!entry || entry.runId !== runId) {
        return __drain();
      }
      if (!entry.repeat) {
        __userTimers.delete(timerId);
      }
      __currentRunId = runId;
      try {
        __withRun(runId, entry.fn)();
      } catch (err) {
        __log("error", "timer callback failed:", __errString(err));
      }
      if (entry.repeat && __userTimers.has(timerId)) {
        try {
          __scheduleTimer(runId, timerId, entry.ms);
        } catch (_) {
          __userTimers.delete(timerId);
        }
      }
      return __drain();
    },

    resolveHostOp(runId, reqId, ok, valJson, errMsg) {
      const pending = __pending.get(reqId);
      if (!pending) {
        return __drain();
      }
      __pending.delete(reqId);
      __currentRunId = runId || pending.runId || "";
      if (ok) {
        let parsed = null;
        if (valJson !== "") {
          parsed = JSON.parse(valJson);
        }
        pending.resolve(parsed);
      } else {
        pending.reject(new Error(errMsg || "host operation failed"));
      }
      return __drain();
    },

    cancelRun(runId, errMsg) {
      __cleanupRunTimers(runId);
      for (const [reqId, pending] of __pending.entries()) {
        if (pending.runId === runId) {
          __pending.delete(reqId);
          pending.reject(new Error(errMsg || "action cancelled"));
        }
      }
      return __drain();
    },
  });
})();
globalThis.__makoActionsCtrl = __makoActionsPrelude;

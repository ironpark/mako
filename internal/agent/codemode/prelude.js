const { finish: __makoFinish, stringify: __makoStringify } = (() => {
  const __call = globalThis.__makoCall;
  delete globalThis.__makoCall;
  const __sleepRaw = globalThis.__makoSleep;
  delete globalThis.__makoSleep;
  const __logRaw = globalThis.__makoLog;
  delete globalThis.__makoLog;
  const __attachImageRaw = globalThis.__makoAttachImage;
  delete globalThis.__makoAttachImage;
  const __rawActive = globalThis.__makoActive;
  delete globalThis.__makoActive;
  const __idle = globalThis.__makoIdle;
  delete globalThis.__makoIdle;
  const __ping = globalThis.__makoPing;
  delete globalThis.__makoPing;
  const __idleEpoch = globalThis.__makoIdleEpoch;
  delete globalThis.__makoIdleEpoch;
  const __finishRaw = globalThis.__makoFinish;
  delete globalThis.__makoFinish;
  const __configJSON = globalThis.__makoConfig;
  delete globalThis.__makoConfig;

  // Capture raw timers privately for CPU-idle watchdog accounting, then strip
  // timers and host OS/std globals so user scripts have zero side-channels.
  const __rawSetTimeout = globalThis.setTimeout;
  const __rawClearTimeout = globalThis.clearTimeout;
  delete globalThis.setTimeout;
  delete globalThis.clearTimeout;
  delete globalThis.setInterval;
  delete globalThis.clearInterval;
  delete globalThis.os;
  delete globalThis.std;

  let __finished = false;
  let __idleTimer = 0;
  let __pingTimer = 0;

  function __clearIdleTimer() {
    if (__idleTimer && typeof __rawClearTimeout === "function") {
      __rawClearTimeout(__idleTimer);
      __idleTimer = 0;
    }
    if (__pingTimer && typeof __rawClearTimeout === "function") {
      __rawClearTimeout(__pingTimer);
      __pingTimer = 0;
    }
  }

  function __active() {
    __clearIdleTimer();
    __rawActive();
  }

  function __schedulePing(ep, pingMs) {
    if (__pingTimer && typeof __rawClearTimeout === "function") {
      __rawClearTimeout(__pingTimer);
      __pingTimer = 0;
    }
    if (typeof __rawSetTimeout !== "function") {
      return;
    }
    __pingTimer = __rawSetTimeout(() => {
      __pingTimer = 0;
      if (__ping(ep)) {
        __schedulePing(ep, pingMs);
      } else {
        __scheduleIdle();
      }
    }, pingMs);
  }

  function __scheduleIdle() {
    __clearIdleTimer();
    if (__finished || typeof __rawSetTimeout !== "function") {
      return;
    }
    const ep = __idleEpoch();
    if (ep > 0) {
      __idleTimer = __rawSetTimeout(() => {
        __idleTimer = 0;
        const pingMs = __idle(ep);
        if (pingMs > 0) {
          __schedulePing(ep, pingMs);
        }
      }, 0);
    }
  }

  function __finish() {
    __finished = true;
    __clearIdleTimer();
    __finishRaw();
  }

  function __formatArg(v) {
    if (typeof v === "string") return v;
    if (v === undefined) return "undefined";
    if (v === null) return "null";
    if (v instanceof Error) return v.stack || (v.name + ": " + v.message);
    try {
      return JSON.stringify(v);
    } catch {
      return String(v);
    }
  }

  function __emitLog(level, args) {
    const parts = new Array(args.length);
    for (let i = 0; i < args.length; i++) {
      parts[i] = __formatArg(args[i]);
    }
    __logRaw(level, parts.join(" "));
  }

  globalThis.console = Object.freeze({
    log(...args) { __emitLog("log", args); },
    info(...args) { __emitLog("info", args); },
    warn(...args) { __emitLog("warn", args); },
    error(...args) { __emitLog("error", args); },
    debug(...args) { __emitLog("debug", args); },
  });

  async function __callHost(op, args) {
    let payload = "{}";
    if (args !== undefined && args !== null) {
      if (typeof args !== "object" || Array.isArray(args)) {
        throw new TypeError("mako." + op + " expects an arguments object");
      }
      payload = JSON.stringify(args);
    }
    const p = __call(op, payload);
    __scheduleIdle();
    const raw = await p;
    __active();
    if (typeof raw === "string" && raw.length > 0 && raw[0] === "1") {
      throw new Error(raw.slice(1));
    }
    const body = (typeof raw === "string" && raw.length > 0 && raw[0] === "0") ? raw.slice(1) : "";
    if (!body) {
      return undefined;
    }
    return JSON.parse(body);
  }

  const cfg = JSON.parse(__configJSON || "{}");
  const ops = Array.isArray(cfg.ops) ? cfg.ops : [];
  const nsMap = Object.create(null);

  for (const op of ops) {
    if (typeof op !== "string") continue;
    const dot = op.indexOf(".");
    if (dot <= 0 || dot === op.length - 1) continue;
    const ns = op.slice(0, dot);
    const method = op.slice(dot + 1);
    if (!nsMap[ns]) {
      nsMap[ns] = Object.create(null);
    }
    nsMap[ns][method] = async function(args) {
      return __callHost(op, args);
    };
  }

  function __deepFreeze(obj) {
    if (obj && typeof obj === "object") {
      Object.freeze(obj);
      for (const k of Object.keys(obj)) {
        __deepFreeze(obj[k]);
      }
    }
    return obj;
  }

  async function __sleep(ms) {
    const n = Number(ms);
    if (!Number.isFinite(n) || n < 0) {
      throw new RangeError("mako.sleep expects a non-negative finite duration in milliseconds");
    }
    const clamped = Math.min(Math.trunc(n), 30000);
    const p = __sleepRaw(clamped);
    __scheduleIdle();
    const raw = await p;
    __active();
    if (typeof raw === "string" && raw.length > 0 && raw[0] === "1") {
      throw new Error(raw.slice(1));
    }
  }

  async function __waitFor(fn, opts) {
    if (typeof fn !== "function") {
      throw new TypeError("mako.waitFor expects a predicate function");
    }
    const o = (opts && typeof opts === "object") ? opts : {};
    let timeoutMs = o.timeoutMs === undefined ? 10000 : Number(o.timeoutMs);
    let intervalMs = o.intervalMs === undefined ? 250 : Number(o.intervalMs);
    if (!Number.isFinite(timeoutMs) || timeoutMs < 0) {
      throw new RangeError("mako.waitFor timeoutMs must be a non-negative finite number");
    }
    if (!Number.isFinite(intervalMs) || intervalMs <= 0) {
      throw new RangeError("mako.waitFor intervalMs must be a positive finite number");
    }
    timeoutMs = Math.min(Math.max(Math.trunc(timeoutMs), 50), 60000);
    intervalMs = Math.min(Math.max(Math.trunc(intervalMs), 50), 5000);
    const deadline = Date.now() + timeoutMs;
    while (true) {
      const value = await fn();
      if (value) {
        return value;
      }
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new Error("mako.waitFor timed out after " + timeoutMs + "ms");
      }
      await __sleep(Math.min(intervalMs, remaining));
    }
  }

  async function __retry(fn, opts) {
    if (typeof fn !== "function") {
      throw new TypeError("mako.retry expects an async function");
    }
    const o = (opts && typeof opts === "object") ? opts : {};
    let attempts = o.attempts === undefined ? 3 : Number(o.attempts);
    let delayMs = o.delayMs === undefined ? 250 : Number(o.delayMs);
    let backoff = o.backoff === undefined ? 2 : Number(o.backoff);
    if (!Number.isFinite(attempts) || attempts < 1) {
      throw new RangeError("mako.retry attempts must be >= 1");
    }
    if (!Number.isFinite(delayMs) || delayMs < 0) {
      throw new RangeError("mako.retry delayMs must be >= 0");
    }
    if (!Number.isFinite(backoff) || backoff < 1) {
      throw new RangeError("mako.retry backoff must be >= 1");
    }
    attempts = Math.min(Math.trunc(attempts), 10);
    delayMs = Math.min(Math.trunc(delayMs), 10000);
    backoff = Math.min(backoff, 4);
    let lastErr;
    for (let attempt = 1; attempt <= attempts; attempt++) {
      try {
        return await fn(attempt);
      } catch (err) {
        lastErr = err;
        if (attempt >= attempts) {
          throw err;
        }
        const wait = Math.min(Math.round(delayMs * Math.pow(backoff, attempt - 1)), 15000);
        if (wait > 0) {
          await __sleep(wait);
        }
      }
    }
    throw lastErr;
  }

  async function __map(items, fn, opts) {
    if (!Array.isArray(items)) {
      throw new TypeError("mako.map expects an array as its first argument");
    }
    if (typeof fn !== "function") {
      throw new TypeError("mako.map expects a mapper function");
    }
    if (items.length === 0) {
      return [];
    }
    const o = (opts && typeof opts === "object") ? opts : {};
    let concurrency = o.concurrency === undefined ? 4 : Number(o.concurrency);
    if (!Number.isFinite(concurrency) || concurrency < 1) {
      throw new RangeError("mako.map concurrency must be >= 1");
    }
    concurrency = Math.min(Math.trunc(concurrency), 16, items.length);
    const results = new Array(items.length);
    let nextIndex = 0;
    async function worker() {
      while (true) {
        const idx = nextIndex++;
        if (idx >= items.length) {
          return;
        }
        results[idx] = await fn(items[idx], idx);
      }
    }
    const workers = new Array(concurrency);
    for (let i = 0; i < concurrency; i++) {
      workers[i] = worker();
    }
    await Promise.all(workers);
    return results;
  }

  function __safeNormalize(value, stack) {
    if (typeof value === "bigint") return value.toString();
    if (value === null || typeof value !== "object") return value;
    if (value instanceof Date) return value.toISOString();
    if (value instanceof RegExp) return value.toString();
    if (value instanceof Error) return { name: value.name, message: value.message };
    if (stack.has(value)) return "[Circular]";
    stack.add(value);
    try {
      if (value instanceof Set) {
        const arr = [];
        for (const item of value) {
          arr.push(__safeNormalize(item, stack));
        }
        return arr;
      }
      if (value instanceof Map) {
        const obj = Object.create(null);
        for (const [k, v] of value.entries()) {
          obj[String(k)] = __safeNormalize(v, stack);
        }
        return obj;
      }
      if (Array.isArray(value)) {
        return value.map((item) => __safeNormalize(item, stack));
      }
      if (typeof value.toJSON === "function") {
        return __safeNormalize(value.toJSON(), stack);
      }
      const out = Object.create(null);
      for (const k of Object.keys(value)) {
        const v = value[k];
        if (v !== undefined && typeof v !== "function" && typeof v !== "symbol") {
          out[k] = __safeNormalize(v, stack);
        }
      }
      return out;
    } finally {
      stack.delete(value);
    }
  }

  function __stringify(value) {
    if (value === undefined) return "";
    const json = JSON.stringify(__safeNormalize(value, new WeakSet()));
    return json === undefined ? "null" : json;
  }

  const makoObj = {
    self: __deepFreeze(cfg.self || {}),
    args: __deepFreeze(cfg.args || {}),
    log(...args) {
      __emitLog("log", args);
    },
    sleep(ms) {
      return __sleep(ms);
    },
    waitFor(fn, opts) {
      return __waitFor(fn, opts);
    },
    retry(fn, opts) {
      return __retry(fn, opts);
    },
    map(items, fn, opts) {
      return __map(items, fn, opts);
    },
    attachImage(handle) {
      let id = "";
      if (typeof handle === "string") {
        id = handle;
      } else if (handle && typeof handle === "object" && typeof handle.__mako_image_id === "string") {
        id = handle.__mako_image_id;
      } else {
        throw new TypeError("mako.attachImage expects an image handle returned by a screenshot tool");
      }
      const errMsg = __attachImageRaw(id);
      if (errMsg) {
        throw new Error(errMsg);
      }
    },
  };

  for (const ns of Object.keys(nsMap)) {
    makoObj[ns] = Object.freeze(nsMap[ns]);
  }
  Object.freeze(makoObj);

  Object.defineProperty(globalThis, "mako", {
    value: makoObj,
    writable: false,
    enumerable: true,
    configurable: false,
  });

  return { finish: __finish, stringify: __stringify };
})();

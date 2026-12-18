const __makoFinish = (() => {
  const __call = globalThis.__makoCall;
  delete globalThis.__makoCall;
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

  const makoObj = {
    self: __deepFreeze(cfg.self || {}),
    log(...args) {
      __emitLog("log", args);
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

  return __finish;
})();

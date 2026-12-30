/*
 * Core: the small runtime every screen stands on.
 *
 *   M.on / M.emit      events between the data and the screens
 *   M.nav              root tabs, a stack of pushed pages, the back gesture
 *   M.sheet            bottom sheets, dragged down to close
 *   M.toast / headsup  what the app says without being asked
 *   M.act              named actions, bound with data-act="name"
 *
 * Each piece names the native part it stands for, so a port replaces
 * the runtime and keeps the screens' structure.
 */
(function () {
  const M = (window.M = {});
  const I = window.Icons;

  // ── small things ────────────────────────────────────────────────
  M.$ = (sel, root = document) => root.querySelector(sel);
  M.$$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));
  M.esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  M.el = (html) => {
    const t = document.createElement("template");
    t.innerHTML = html.trim();
    return t.content.firstElementChild;
  };
  M.clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
  M.reduced = () => matchMedia("(prefers-reduced-motion: reduce)").matches;

  /** Haptics: the port maps these names to HapticFeedbackConstants. */
  const HAPTIC = { tick: 8, select: 12, confirm: [14, 40, 22], reject: [30, 30, 30], warn: [10, 60, 10, 60, 10] };
  M.haptic = (name = "tick") => {
    try { navigator.vibrate && navigator.vibrate(HAPTIC[name] || 8); } catch (_) { /* not there */ }
  };

  // ── events ──────────────────────────────────────────────────────
  const listeners = {};
  M.on = (evt, fn) => {
    (listeners[evt] = listeners[evt] || new Set()).add(fn);
    return () => listeners[evt].delete(fn);
  };
  M.emit = (evt, data) => (listeners[evt] || []).forEach((fn) => fn(data));

  // ── motion ──────────────────────────────────────────────────────
  const cssVar = (name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  M.ease = (name) => cssVar(name) || "ease";
  /** element.animate that survives an easing the browser does not know. */
  M.animate = (el, frames, opts) => {
    if (M.reduced()) opts = { ...opts, duration: 1 };
    try {
      return el.animate(frames, opts);
    } catch (_) {
      return el.animate(frames, { ...opts, easing: "cubic-bezier(0.2,0,0,1)" });
    }
  };
  const SPRING = () => ({ sheet: M.ease("--spring-sheet"), snappy: M.ease("--spring-snappy"), gentle: M.ease("--spring-gentle"), bouncy: M.ease("--spring-bouncy"), std: M.ease("--e-standard"), acc: M.ease("--e-in") });

  // ── the data, as screens ask for it ─────────────────────────────
  const DB = window.DB;
  M.STATUS = {
    approval: { cat: "needs", tone: "needs", label: "승인 대기", icon: "shield" },
    question: { cat: "needs", tone: "needs", label: "질문", icon: "question" },
    plan: { cat: "needs", tone: "needs", label: "계획 검토", icon: "plan" },
    error: { cat: "needs", tone: "error", label: "오류", icon: "warn" },
    working: { cat: "working", tone: "working", label: "작업 중", icon: "bolt" },
    compacting: { cat: "working", tone: "compact", label: "압축 중", icon: "layers" },
    unread: { cat: "unread", tone: "unread", label: "완료", icon: "check" },
    merged: { cat: "unread", tone: "unread", label: "병합됨", icon: "merge" },
    idle: { cat: "rest", tone: "idle", label: "대기", icon: "clock" },
    asleep: { cat: "rest", tone: "idle", label: "잠듦", icon: "sleep" },
    ended: { cat: "rest", tone: "idle", label: "종료됨", icon: "x" },
  };
  M.state = { space: "personal", theme: "dark", offline: false, toolDetail: "balanced" };
  M.session = (id) => DB.sessions.find((s) => s.id === id);
  M.project = (id) => DB.projects.find((p) => p.id === id);
  M.node = (id) => DB.nodes.find((n) => n.id === id);
  /** What a session is to you now; "lost" when its computer is out of reach, whatever it was last seen doing. */
  M.cat = (s) => (M.lost(s) ? "lost" : M.STATUS[s.status].cat);
  M.inSpace = (s) => M.projectOf(s).space === M.state.space;
  M.sessionsOf = (cat) => DB.sessions.filter((s) => M.cat(s) === cat && (cat === "needs" || M.inSpace(s)));
  M.needsCount = () => M.sessionsOf("needs").length;

  // ── shared pieces of markup ─────────────────────────────────────
  M.icon = (name) => I[name] || "";
  /** The agent's glyph; while it works, a ring round it that fills with its progress. */
  M.pct = (s) => (s.progress ? Math.round((s.progress.done / s.progress.total) * 100) : 0);
  M.avatar = (s, size = "") => {
    const g = window.AgentGlyphs[s.agent] || window.AgentGlyphs.shell;
    const cat = M.cat(s), tone = cat === "lost" ? "idle" : M.STATUS[s.status].tone;
    const ring = cat === "working" ? `<svg class="avatar-ring${s.progress ? "" : " free"}" viewBox="0 0 44 44" aria-hidden="true"><circle cx="22" cy="22" r="20.5"/><circle class="val" cx="22" cy="22" r="20.5" pathLength="100"/></svg>` : "";
    return `<span class="avatar ${size}" style="--agent:${g.color};--v:${s.progress ? Math.max(4, M.pct(s)) : 28}" data-tone="${tone}" data-cat="${cat}" title="${M.esc(g.name)}">${ring}${g.svg}<i class="avatar-dot"></i></span>`;
  };
  M.statusChip = (s) => {
    const st = M.lost(s) ? { tone: "idle", label: "끊김" } : M.STATUS[s.status];
    return `<span class="status-chip" data-tone="${st.tone}">${st.label}</span>`;
  };

  // ── theme and frame ─────────────────────────────────────────────
  M.setTheme = (t) => {
    M.state.theme = t;
    document.documentElement.dataset.theme = t;
    const meta = M.$('meta[name="theme-color"]');
    if (meta) meta.content = t === "dark" ? "#0b0b0c" : "#ffffff";
    try { localStorage.setItem("mako-v2-theme", t); } catch (_) { /* private mode */ }
    M.emit("theme", t);
  };
  M.scale = 1;
  M.fitDevice = () => {
    const dev = M.$("#device");
    if (matchMedia("(max-width: 520px)").matches) { M.scale = 1; dev.style.setProperty("--fit", 1); return; }
    const s = Math.min(1, (innerHeight - 40) / 892);
    M.scale = s;
    dev.style.setProperty("--fit", s.toFixed(4));
  };

  // ── navigation ──────────────────────────────────────────────────
  // Native: a NavHost of four root destinations and a back stack. Pushed
  // pages slide over the root; the edge zone stands for predictive back.
  M.screens = {};
  M.tabs = {};
  const nav = (M.nav = {
    tab: "now",
    stack: [],
    root: null,
    init() {
      this.root = M.$("#tabsLayer");
      this.renderBar();
      for (const name of Object.keys(M.tabs)) {
        const page = M.el(`<section class="tabpage" data-tab="${name}" ${name === this.tab ? "" : "hidden"}></section>`);
        this.root.append(page);
        M.tabs[name].mount(page);
      }
    },
    renderBar() {
      const items = [["now", "지금", "now"], ["projects", "프로젝트", "projects"], ["fleet", "컴퓨터", "fleet"], ["settings", "설정", "settings"]];
      M.$("#navbar").innerHTML = `<div class="nav-pill"><i class="nav-ind"></i>${items.map(([id, label, icon]) => `<button class="nav-item" data-act="tab" data-tab="${id}"><span class="nav-ic">${I[icon]}</span>${label}${id === "now" ? '<em class="nav-badge" id="navBadge"></em>' : ""}</button>`).join("")}</div>
        <button class="nav-fab" data-act="newSession" aria-label="새 세션">${I.plus}</button>`;
      this.syncBar();
      this.syncBadge();
    },
    // Every place keeps its size and position; only the marker behind it moves.
    syncBar() {
      M.$$(".nav-item").forEach((b, i) => {
        const on = b.dataset.tab === this.tab;
        b.classList.toggle("on", on);
        on ? b.setAttribute("aria-current", "page") : b.removeAttribute("aria-current");
        if (on) M.$(".nav-ind").style.setProperty("--at", i);
      });
    },
    syncBadge() {
      const b = M.$("#navBadge");
      if (!b) return;
      const n = M.needsCount();
      if (String(n) !== b.textContent && n > 0) M.animate(b, [{ transform: "scale(1.5)" }, { transform: "scale(1)" }], { duration: 420, easing: SPRING().bouncy });
      b.textContent = n || "";
      b.hidden = !n;
    },
    switchTab(name) {
      if (this.stack.length) this.popAll();
      const cur = M.$(`.tabpage[data-tab="${this.tab}"]`), next = M.$(`.tabpage[data-tab="${name}"]`);
      if (name === this.tab) { next.querySelector(".scroll")?.scrollTo({ top: 0, behavior: "smooth" }); return; }
      const order = ["now", "projects", "fleet", "settings"];
      const dir = order.indexOf(name) > order.indexOf(this.tab) ? 1 : -1;
      this.tab = name;
      cur.hidden = true;
      next.hidden = false;
      M.animate(next, [{ opacity: 0, transform: `translateX(${dir * 18}px)` }, { opacity: 1, transform: "none" }], { duration: 300, easing: SPRING().std });
      this.syncBar();
      M.haptic("select");
      M.tabs[name].shown?.(next);
    },
    top() { return this.stack[this.stack.length - 1]; },
    under() { return this.stack.length > 1 ? this.stack[this.stack.length - 2].el : this.root; },
    /** `from` is what was pressed: the page grows out of it. */
    push(name, params = {}, from = null) {
      const screen = M.screens[name];
      const page = M.el(`<section class="page" data-screen="${name}"></section>`);
      page.innerHTML = screen.render(params) + '<div class="edge-zone" aria-hidden="true"></div>';
      const under = this.stack.length ? this.top().el : this.root;
      const box = originBox(from?.closest(ORIGIN) || null, under);
      M.$("#stackLayer").append(page);
      const entry = { name, params, el: page, cleanup: null };
      this.stack.push(entry);
      entry.cleanup = screen.mount?.(page, params) || null;
      bindEdge(page);
      M.$("#app").classList.add("in-stack");
      M.syncBack();
      const E = SPRING();
      const a = box ? grow(page, box) : M.animate(page, [{ opacity: 0, transform: "translateX(48px)" }, { opacity: 1, transform: "none" }], { duration: 420, easing: E.sheet });
      M.animate(under, [{ transform: "none", opacity: 1 }, UNDER], { duration: 420, easing: E.sheet });
      a.finished.then(() => { if (this.top() === entry) under.classList.add("covered"); }).catch(() => {});
      return entry;
    },
    /** `at` is where a back gesture left the page. */
    pop(at = { transform: "none", borderRadius: "0px" }) {
      const entry = this.stack.pop();
      if (!entry) return;
      const page = entry.el, under = this.stack.length ? this.top().el : this.root;
      under.classList.remove("covered");
      if (!this.stack.length) M.$("#app").classList.remove("in-stack");
      M.syncBack();
      const E = SPRING();
      const now = under.style.transform ? { transform: under.style.transform, opacity: under.style.opacity } : UNDER;
      settle(page, under);
      page.style.pointerEvents = "none";
      entry.cleanup?.(); // the list below is drawn as it now is before the page folds into it
      M.animate(under, [now, { transform: "none", opacity: 1 }], { duration: 340, easing: E.std });
      const row = M.$(`:is(.srow, .attn, .prow, .pcard)[data-id="${entry.params.id}"]`, under.querySelector(".tabpage:not([hidden])") || under);
      const box = entry.params.id && originBox(row, under);
      if (box) [...page.children].forEach((el) => M.animate(el, [{ opacity: 1 }, { opacity: 0 }], { duration: 110, fill: "forwards" })); // what it says goes first, then its shape
      const a = box
        ? M.animate(page, [{ transform: at.transform, clipPath: `inset(0px round ${at.borderRadius})`, opacity: 1 }, { opacity: 1, offset: 0.5 }, { transform: "none", clipPath: clipTo(box), opacity: 0 }], { duration: 340, easing: E.std, fill: "forwards" })
        : M.animate(page, [{ ...at, opacity: 1 }, { transform: "translateX(48px) scale(0.9)", borderRadius: "32px", opacity: 0 }], { duration: 260, easing: E.std, fill: "forwards" });
      const done = () => page.remove();
      a.finished.then(done, done);
      M.emit("nav:pop", entry);
    },
    popAll() {
      while (this.stack.length > 1) { const e = this.stack.splice(this.stack.length - 2, 1)[0]; e.cleanup?.(); e.el.remove(); }
      this.pop();
    },
  });

  // ── a row becomes its page, and a page its row ──────────────────
  // Native: sharedBounds() on the container, sharedElement() on the avatar
  // and the name, inside a SharedTransitionLayout around the NavHost.
  const ORIGIN = ".srow, .attn, .prow, .pcard, .headsup, .tab-card";
  /** Drop what a back gesture set by hand. */
  const settle = (page, under) => {
    page.style.transform = page.style.borderRadius = under.style.transform = under.style.opacity = "";
    page.style.removeProperty("--c-bg");
  };
  const UNDER = { transform: "scale(0.96)", opacity: 0.4 };
  const rel = (el) => { const a = M.$("#app").getBoundingClientRect(), r = el.getBoundingClientRect(); return { x: (r.left - a.left) / M.scale, y: (r.top - a.top) / M.scale, w: r.width / M.scale, h: r.height / M.scale }; };
  /** Where a row lies on the screen; nothing if it is scrolled out of sight. */
  function originBox(el, under) {
    if (!el) return null;
    const moved = under.style.transform;
    under.style.transform = "none";
    const b = rel(el), H = M.$("#app").offsetHeight;
    under.style.transform = moved;
    if (!b.h || b.y + b.h < 60 || b.y > H - 80) return null;
    return { ...b, el, H, W: M.$("#app").offsetWidth };
  }
  const clipTo = (b) => `inset(${Math.max(0, b.y)}px ${Math.max(0, b.W - b.x - b.w)}px ${Math.max(0, b.H - b.y - b.h)}px ${Math.max(0, b.x)}px round 24px)`;
  function grow(page, box) {
    const E = SPRING(), head = page.querySelector(".topbar");
    const NAME = ".attn-title b, .srow-title b, .prow-main b, .pcard-name, .headsup-text b, .tab-card-head b";
    [[".avatar, .ptile", ".avatar, .ptile"], [NAME, "b"]].forEach(([from, to]) => { // who it is flies from the row to the top
      const a = box.el.querySelector(from), b = head?.querySelector(to);
      if (!a || !b) return;
      const p = rel(a), q = rel(b), k = to === "b" ? 1 : p.w / q.w;
      M.animate(b, [{ transformOrigin: "0 0", transform: `translate(${p.x - q.x}px, ${p.y - q.y}px) scale(${k})` }, { transformOrigin: "0 0", transform: "none" }], { duration: 440, easing: E.std }); // as the clip does, so it stays inside
    });
    [...page.children, ...(head?.querySelectorAll(":scope > .icon-btn, small") || [])].forEach((el) => { if (el !== head) M.animate(el, [{ opacity: 0 }, { opacity: 0, offset: 0.4 }, { opacity: 1 }], { duration: 440 }); });
    return M.animate(page, [{ clipPath: clipTo(box), backgroundColor: "var(--c-surface-2)" }, { clipPath: "inset(0px round 0px)", backgroundColor: "var(--c-bg)" }], { duration: 440, easing: E.std });
  }

  // The back gesture previews where it leads (Android's predictive back):
  // the page shrinks to nine tenths under the finger, 8dp from the edge,
  // and the list shows behind it before anything is decided.
  function bindEdge(page) {
    const zone = page.querySelector(".edge-zone");
    let x0 = 0, y0 = 0, dx = 0, dragging = false, moved = false, lastX = 0, lastT = 0, vx = 0, under = null, at = null, ground = "";
    zone.addEventListener("pointerdown", (e) => {
      if (nav.top()?.el !== page) return;
      x0 = lastX = e.clientX; y0 = e.clientY; dx = 0; moved = false; dragging = true; lastT = e.timeStamp; vx = 0;
      zone.setPointerCapture(e.pointerId);
      under = nav.under();
      ground = cssVar("--c-bg");
    });
    zone.addEventListener("pointermove", (e) => {
      if (!dragging) return;
      dx = Math.max(0, (e.clientX - x0) / M.scale);
      if (!moved && (dx > 6 || Math.abs(e.clientY - y0) > 6)) { moved = true; under.classList.remove("covered"); page.classList.add("dragging"); }
      if (!moved) return;
      const dt = e.timeStamp - lastT;
      if (dt > 0) vx = (e.clientX - lastX) / dt;
      lastX = e.clientX; lastT = e.timeStamp;
      const w = page.offsetWidth, h = page.offsetHeight;
      const q = 1 - (1 - M.clamp(dx / w, 0, 1)) ** 3; // decelerates, as the platform's does
      const dy = M.clamp((e.clientY - y0) / M.scale / h, -1, 1) * (h / 20 - 8);
      at = { transform: `translate(${q * (w / 20 - 8)}px, ${q * dy}px) scale(${1 - 0.1 * q})`, borderRadius: `${32 * q}px` };
      Object.assign(page.style, at);
      page.style.setProperty("--c-bg", `color-mix(in srgb, ${ground}, var(--c-surface-2) ${q * 100}%)`); // it lifts off: a step up in tone
      under.style.transform = `scale(${0.96 + 0.02 * q})`;
      under.style.opacity = 0.4 + 0.35 * q;
    });
    const end = (e) => {
      if (!dragging) return;
      dragging = false;
      page.classList.remove("dragging");
      if (!moved) { // a tap: hand it to what lies under the zone
        zone.style.pointerEvents = "none";
        const t = document.elementFromPoint(e.clientX, e.clientY);
        zone.style.pointerEvents = "";
        if (t && e.type === "pointerup") t.click();
        return;
      }
      if (e.timeStamp - lastT > 90) vx = 0; // rested before lifting: no fling
      if (e.type === "pointerup" && (dx / page.offsetWidth > 0.34 || vx > 0.5)) { M.haptic("tick"); nav.pop(at); return; }
      const E = SPRING(), low = { transform: under.style.transform, opacity: under.style.opacity };
      settle(page, under);
      if (at) M.animate(page, [at, { transform: "none", borderRadius: "0px" }], { duration: 320, easing: E.snappy });
      M.animate(under, [low, UNDER], { duration: 320, easing: E.snappy }).finished.then(() => { if (nav.top()?.el === page) under.classList.add("covered"); }, () => {});
    };
    zone.addEventListener("pointerup", end);
    zone.addEventListener("pointercancel", end);
  }

  // ── sheets ──────────────────────────────────────────────────────
  // Native: ModalBottomSheet. One container for every secondary task, so
  // menus, pickers and forms all open and close the same way.
  const sheets = [];
  M.sheet = {
    open({ title = "", sub = "", html = "", full = false, cls = "", onMount, onClose } = {}) {
      const wrap = M.el(`<div class="sheet-wrap ${cls}">
        <div class="scrim" data-act="sheetClose"></div>
        <div class="sheet${full ? " full" : ""}" role="dialog" aria-modal="true" aria-label="${M.esc(title)}">
          <div class="sheet-grab"><i></i></div>
          ${title ? `<header class="sheet-head"><div><h2>${M.esc(title)}</h2>${sub ? `<p>${M.esc(sub)}</p>` : ""}</div><button class="icon-btn tonal" data-act="sheetClose" aria-label="닫기">${I.close}</button></header>` : ""}
          <div class="sheet-body scroll">${html}</div>
        </div></div>`);
      M.$("#sheetLayer").append(wrap);
      const sheet = wrap.querySelector(".sheet");
      const entry = { wrap, sheet, onClose, cleanup: null };
      sheets.push(entry);
      M.$("#app").classList.add("sheet-open");
      M.syncBack();
      const E = SPRING();
      M.animate(wrap.querySelector(".scrim"), [{ opacity: 0 }, { opacity: 1 }], { duration: 260, easing: "ease-out" });
      M.animate(sheet, [{ transform: "translateY(100%)" }, { transform: "none" }], { duration: 500, easing: E.sheet });
      bindSheetDrag(entry);
      entry.cleanup = onMount?.(sheet, entry) || null;
      return entry;
    },
    close(entry = sheets[sheets.length - 1], fromY = 0) {
      if (!entry || entry.closing) return;
      entry.closing = true;
      sheets.splice(sheets.indexOf(entry), 1);
      if (!sheets.length) M.$("#app").classList.remove("sheet-open");
      M.syncBack();
      const E = SPRING();
      M.animate(entry.wrap.querySelector(".scrim"), [{ opacity: 1 }, { opacity: 0 }], { duration: 220, easing: "ease-in", fill: "forwards" });
      const a = M.animate(entry.sheet, [{ transform: `translateY(${fromY}px)` }, { transform: "translateY(105%)" }], { duration: 260, easing: E.acc, fill: "forwards" });
      const done = () => { entry.cleanup?.(); entry.onClose?.(); entry.wrap.remove(); };
      a.finished.then(done, done);
    },
    closeAll() { [...sheets].forEach((s) => this.close(s)); },
    get depth() { return sheets.length; },
  };
  function bindSheetDrag(entry) {
    const { sheet } = entry;
    const body = sheet.querySelector(".sheet-body");
    let y0 = 0, dy = 0, on = false, moved = false, lastY = 0, lastT = 0, vy = 0;
    sheet.addEventListener("pointerdown", (e) => {
      const onHandle = e.target.closest(".sheet-grab, .sheet-head");
      // the body starts a drag only from its top, so its own scrolling stays its own
      if (!onHandle && (body.scrollTop > 0 || e.target.closest("input, textarea, [data-noswipe]"))) return;
      if (e.target.closest("button, a") && !onHandle) return;
      on = true; moved = false; y0 = lastY = e.clientY; dy = 0; lastT = e.timeStamp; vy = 0;
    });
    sheet.addEventListener("pointermove", (e) => {
      if (!on) return;
      dy = (e.clientY - y0) / M.scale;
      if (!moved && dy > 8) { moved = true; sheet.setPointerCapture(e.pointerId); sheet.classList.add("dragging"); }
      if (!moved) { if (dy < -8) on = false; return; }
      const dt = e.timeStamp - lastT;
      if (dt > 0) vy = (e.clientY - lastY) / dt;
      lastY = e.clientY; lastT = e.timeStamp;
      sheet.style.transform = `translateY(${Math.max(0, dy)}px)`;
    });
    const end = (e) => {
      if (!on) return;
      on = false;
      if (!moved) return;
      sheet.classList.remove("dragging");
      if (e.timeStamp - lastT > 90) vy = 0;
      const d = Math.max(0, dy);
      sheet.style.transform = "";
      if (d > sheet.offsetHeight * 0.3 || vy > 0.6) M.sheet.close(entry, d);
      else M.animate(sheet, [{ transform: `translateY(${d}px)` }, { transform: "none" }], { duration: 360, easing: SPRING().snappy });
    };
    sheet.addEventListener("pointerup", end);
    sheet.addEventListener("pointercancel", end);
  }

  // ── what the app says unasked ───────────────────────────────────
  let toastEl = null, toastTimer = 0;
  M.toast = (text, { action, onAction, tone = "", ms = 3200, icon = "" } = {}) => {
    toastEl?.remove();
    clearTimeout(toastTimer);
    const t = (toastEl = M.el(`<div class="toast" data-tone="${tone}" role="status">${icon ? I[icon] : ""}<span>${M.esc(text)}</span>${action ? `<button><i class="toast-timer"></i>${M.esc(action)}</button>` : ""}</div>`));
    M.$("#overlayLayer").append(t);
    if (action) {
      t.querySelector("button").addEventListener("click", () => { hide(); onAction?.(); }, { once: true }); // it is still there while it fades
      t.querySelector(".toast-timer").style.animationDuration = ms + "ms";
    }
    M.animate(t, [{ opacity: 0, transform: "translateY(16px) scale(.96)" }, { opacity: 1, transform: "none" }], { duration: 380, easing: SPRING().snappy });
    function hide() {
      if (toastEl !== t) return;
      toastEl = null;
      M.animate(t, [{ opacity: 1 }, { opacity: 0, transform: "translateY(8px)" }], { duration: 180, easing: "ease-in", fill: "forwards" }).finished.then(() => t.remove(), () => t.remove());
    }
    toastTimer = setTimeout(hide, ms);
    return hide;
  };

  /** A heads-up: the in-app twin of a notification, with its answer on it. */
  let headsEl = null;
  M.headsup = (s) => {
    headsEl?.remove();
    const p = s.pending || {};
    const proj = M.projectOf(s);
    const canAnswer = p.kind === "approval", heavy = M.approval.heavy(p); // a heavy one is read before it is allowed
    const h = (headsEl = M.el(`<div class="headsup" data-act="openSession" data-id="${s.id}">
      <div class="headsup-row">${M.avatar(s)}
        <div class="headsup-text"><b>${M.esc(s.name)}</b><span>${M.esc(p.title || s.last)}</span></div>
        <span class="headsup-proj">${M.esc(proj.name)}</span></div>
      ${heavy ? `<p class="headsup-warn">${I.warn}${M.esc(p.facts[1].text)}</p>` : ""}${p.kind === "approval" ? `<pre class="headsup-code">${M.esc(p.detail)}</pre>` : ""}
      ${canAnswer ? `<div class="headsup-actions"><button class="btn tonal sm" data-act="headsDeny" data-id="${s.id}">거부</button><button class="btn tonal sm" data-act="openSession" data-id="${s.id}">자세히</button>${heavy ? "" : `<button class="btn primary sm" data-act="headsAllow" data-id="${s.id}">허용</button>`}</div>` : ""}
    </div>`));
    M.$("#overlayLayer").append(h);
    M.haptic("warn");
    M.animate(h, [{ transform: "translateY(-130%)", opacity: 0.4 }, { transform: "none", opacity: 1 }], { duration: 560, easing: SPRING().bouncy });
    const hide = () => {
      if (headsEl !== h) return;
      headsEl = null;
      M.animate(h, [{ transform: "none", opacity: 1 }, { transform: "translateY(-130%)", opacity: 0 }], { duration: 240, easing: SPRING().acc, fill: "forwards" }).finished.then(() => h.remove(), () => h.remove());
    };
    h.hide = hide;
    setTimeout(hide, 9000);
    return hide;
  };
  M.hideHeadsup = () => headsEl?.hide?.();

  // ── answering what waits ────────────────────────────────────────
  // An answer is held for a few seconds under an Undo before it is sent:
  // the guard against a blind tap that a confirm dialog would make slow.
  M.answer = (id, verdict, { label, silent } = {}) => {
    const s = M.session(id);
    if (!s || !s.pending) return;
    if (M.lost(s)) return M.toast(`${M.node(s.node).name}에 다시 닿으면 답할 수 있어요`, { icon: "wifi" });
    const before = { status: s.status, pending: s.pending, last: s.last, activity: s.activity, progress: s.progress };
    const kind = s.pending.kind, asked = s.pending;
    const entry = { text: kind === "approval" ? asked.detail.split("\n")[0].replace(/ \\$/, "") : asked.title, session: s.name, by: "이 휴대폰", verdict: verdict === "deny" || verdict === "revise" ? "deny" : "allow", time: "방금" };
    DB.answers.unshift(entry);
    M.approval.offerFor(s, asked, verdict);
    const said = label || { allow: "허용함", deny: "거부함", accept: "계획 수락함", revise: "계획 다시 요청" }[verdict] || verdict;
    (DB.chats[id] = DB.chats[id] || [...DB.chats.generic]).push({ t: "resolved", verdict, text: said, detail: kind === "approval" ? s.pending.detail.split("\n")[0] : s.pending.title, _undo: true });
    s.pending = null;
    if (verdict === "deny" || verdict === "revise") { s.status = "working"; s.activity = { tool: "생각", arg: "다른 방법을 찾는 중" }; s.last = "알겠어요. 다른 방법을 찾아볼게요."; }
    else { s.status = "working"; s.activity = kind === "approval" ? { tool: before.pending.tool, arg: before.pending.detail.split("\n")[0].slice(0, 34) } : { tool: "생각", arg: "답변 반영 중" }; s.last = "이어서 진행할게요."; }
    s.progress = s.progress || { done: 1, total: 3, mins: 8 };
    s.time = "방금";
    M.haptic(verdict === "deny" ? "reject" : "confirm");
    M.emit("sessions", { id, reason: "answer" });
    if (silent) return;
    M.toast(`${s.name} · ${said}`, {
      icon: verdict === "deny" ? "x" : "check", tone: verdict === "deny" ? "error" : "working", action: "실행 취소", ms: 4200,
      onAction: () => {
        Object.assign(s, before);
        const log = DB.chats[id];
        const i = log.findIndex((m) => m._undo);
        if (i >= 0) log.splice(i, 1);
        DB.answers.splice(DB.answers.indexOf(entry), 1);
        M.haptic("tick");
        M.emit("sessions", { id, reason: "undo" });
      },
    });
    setTimeout(() => { (DB.chats[id] || []).forEach((m) => delete m._undo); }, 4300);
  };

  // ── swipe to answer ─────────────────────────────────────────────
  // A card slides right to allow, left to deny. The colour under it and a
  // tick at the threshold say what letting go will do.
  M.bindSwipe = (card, { onRight, onLeft, threshold = 92 }) => {
    const face = card.querySelector(".swipe-face") || card;
    let x0 = 0, y0 = 0, dx = 0, on = false, axis = null, armed = 0;
    card.addEventListener("pointerdown", (e) => {
      if (e.target.closest("button, a, input, textarea, [data-noswipe]")) return;
      on = true; axis = null; x0 = e.clientX; y0 = e.clientY; dx = 0; armed = 0;
    });
    card.addEventListener("pointermove", (e) => {
      if (!on) return;
      const mx = (e.clientX - x0) / M.scale, my = (e.clientY - y0) / M.scale;
      if (!axis) {
        if (Math.abs(mx) < 8 && Math.abs(my) < 8) return;
        axis = Math.abs(mx) > Math.abs(my) * 1.2 ? "x" : "y";
        if (axis === "x") { card.setPointerCapture(e.pointerId); card.classList.add("swiping"); }
      }
      if (axis !== "x") return;
      dx = mx;
      const side = dx > threshold ? 1 : dx < -threshold ? -1 : 0;
      if (side !== armed) { armed = side; M.haptic(side ? "select" : "tick"); }
      card.dataset.swipe = dx > 0 ? "right" : "left";
      card.classList.toggle("armed", !!side);
      card.style.setProperty("--swipe-p", M.clamp(Math.abs(dx) / threshold, 0, 1).toFixed(3));
      face.style.transform = `translateX(${dx}px)`;
    });
    const end = () => {
      if (!on) return;
      on = false;
      if (axis !== "x") return;
      card.classList.remove("swiping");
      if (armed) {
        const dir = armed;
        M.animate(face, [{ transform: face.style.transform }, { transform: `translateX(${dir * 130}%)`, opacity: 0 }], { duration: 240, easing: SPRING().acc, fill: "forwards" })
          .finished.then(() => (dir > 0 ? onRight : onLeft)?.(), () => {});
      } else {
        M.animate(face, [{ transform: face.style.transform }, { transform: "none" }], { duration: 420, easing: SPRING().bouncy });
        face.style.transform = "";
        card.classList.remove("armed");
        delete card.dataset.swipe;
      }
    };
    card.addEventListener("pointerup", end);
    card.addEventListener("pointercancel", end);
  };

  /** Fold an element away (height and fade), then run `then`. */
  M.collapse = (el, then) => {
    const h = el.offsetHeight;
    const cs = getComputedStyle(el);
    const a = M.animate(el, [
      { height: h + "px", opacity: 1, marginTop: cs.marginTop, marginBottom: cs.marginBottom },
      { height: "0px", opacity: 0, marginTop: "0px", marginBottom: "0px" },
    ], { duration: 300, easing: SPRING().std, fill: "forwards" });
    el.style.overflow = "hidden";
    a.finished.then(then, then);
  };

  /**
   * Redraw, then let what moved glide from where it was. Items are matched by
   * data-key. Native: Modifier.animateItem() in a LazyColumn.
   */
  M.reflow = (root, draw) => {
    const at = new Map(M.$$("[data-key]", root).map((el) => [el.dataset.key, [el.offsetLeft, el.offsetTop]]));
    draw();
    M.$$("[data-key]", root).forEach((el) => {
      const was = at.get(el.dataset.key), x = was ? was[0] - el.offsetLeft : 0, y = was ? was[1] - el.offsetTop : 0;
      if (Math.abs(x) > 1 || Math.abs(y) > 1) M.animate(el, [{ translate: `${x}px ${y}px` }, { translate: "none" }], { duration: 430, easing: SPRING().gentle });
    });
  };

  // ── actions ─────────────────────────────────────────────────────
  M.act = {
    tab: (t) => nav.switchTab(t.dataset.tab),
    back: () => nav.pop(),
    sheetClose: () => M.sheet.close(),
    openSession: (t) => {
      M.hideHeadsup();
      M.sheet.closeAll();
      const top = nav.top();
      if (top?.name === "session" && top.params.id === t.dataset.id) return;
      nav.push("session", { id: t.dataset.id, view: t.dataset.view || "chat" }, t);
    },
    openProject: (t) => nav.push("project", { id: t.dataset.id }, t),
    headsAllow: (t, e) => { e.stopPropagation(); M.hideHeadsup(); M.answer(t.dataset.id, "allow"); },
    headsDeny: (t, e) => { e.stopPropagation(); M.hideHeadsup(); M.answer(t.dataset.id, "deny"); },
    soon: (t) => M.toast(t.dataset.msg || "프로토타입에서는 여기까지예요", { icon: "info" }),
    copy: (t) => {
      try { navigator.clipboard?.writeText(t.dataset.text || ""); } catch (_) { /* frame may refuse */ }
      M.haptic("tick");
      M.toast("복사했어요", { icon: "copy", ms: 1600 });
    },
  };
  document.addEventListener("click", (e) => {
    const t = e.target.closest("[data-act]");
    if (!t || t.disabled) return;
    const fn = M.act[t.dataset.act];
    if (fn) fn(t, e);
  });
  // A light tick on every press that lands on a control.
  document.addEventListener("pointerdown", (e) => { if (e.target.closest("button, [data-act]")) M.haptic("tick"); }, { passive: true });
  document.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") return;
    goBack();
  });

  // ── the phone's own Back ────────────────────────────────────────
  // One history entry stands in while anything is open over the root, so the
  // system gesture closes it as the app's own back would. Native: BackHandler.
  const goBack = () => (M.$(".lock") ? M.act.lockClose() : M.sheet.depth ? M.sheet.close() : nav.pop());
  const back = { held: false, ignore: false, timer: 0 };
  const isOpen = () => !!(M.sheet.depth || nav.stack.length || M.$(".lock"));
  M.syncBack = () => {
    clearTimeout(back.timer);
    back.timer = setTimeout(() => {
      if (isOpen() === back.held) return;
      if (back.held) { back.ignore = true; history.back(); }
      else { back.held = true; history.pushState({ mako: 1 }, ""); }
    }, 60);
  };
  addEventListener("popstate", () => {
    back.held = false;
    if (back.ignore) back.ignore = false;
    else if (isOpen()) goBack();
    M.syncBack();
  });
})();

/*
 * Root tabs "컴퓨터" (the fleet) and "설정" (usage, approvals, routines, the app), the
 * lock screen that shows what the phone says while the app is away, and the
 * guide beside the phone on a desk.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc, DB = window.DB;

  // ── the fleet ───────────────────────────────────────────────────
  // The mesh as requests travel it: from this phone rightward, a column for
  // each computer on the way. A line in the style of its link leads to one
  // that lets the phone in; from there a wider band leads through it to those
  // behind. A dot runs home along the whole way for agents that work there.
  const ROW = 36, COLS = [0, 84, 214, 312], WIDE = 380;
  /** The computers as a tree: each with those reached through it. */
  const branches = (over = null) => DB.nodes.filter((n) => M.relayOf(n) === over).map((n) => ({ n, kids: branches(n) }));
  function meshMap() {
    const W = Math.min(412, M.$("#app").clientWidth) - 32, col = (h) => COLS[Math.min(h, 3)] * (W / WIDE);
    const spots = [];
    let rows = 0;
    const place = (b, parent) => {
      const me = { n: b.n, parent, hops: (M.route(b.n) || b.n.routes[0]).hops };
      me.x = col(me.hops);
      spots.push(me);
      const ys = b.kids.map((k) => place(k, me).y);
      me.y = ys.length ? (ys[0] + ys[ys.length - 1]) / 2 : ROW * (rows++ + 0.5);
      return me;
    };
    const tree = branches();
    tree.forEach((b) => place(b, null));
    const H = rows * ROW, phone = { x: 20, y: H / 2 };
    // the stops of a way, phone first; one the phone cannot name is a bare point
    const stops = (s) => [phone, ...(s.parent ? [s.parent] : []), ...(s.hops > 2 ? [{ x: col(2), y: s.y, more: s.hops - 2 }] : []), s];
    const bend = (a, b) => { const m = b.x - Math.min(30, (b.x - a.x) / 2); return [m, a.y, m, b.y]; };
    const curve = (a, b) => { const c = bend(a, b); return `M${a.x} ${a.y}C${c[0]} ${c[1]} ${c[2]} ${c[3]} ${b.x} ${b.y}`; };
    const home = (way) => way.slice(1).reverse().reduce((d, b, i) => { const a = way[way.length - 2 - i], c = bend(a, b); return `${d}C${c[2]} ${c[3]} ${c[0]} ${c[1]} ${a.x} ${a.y}`; }, `M${way[way.length - 1].x} ${way[way.length - 1].y}`);
    const off = (n) => M.state.offline || !M.route(n);
    const busy = (n) => DB.sessions.some((s) => s.node === n.id && M.cat(s) === "working");
    return `<div class="mesh" style="height:${H}px" role="group" aria-label="연결 지도">
      <svg width="${W}" height="${H}" aria-hidden="true">
        ${spots.map((s) => { const way = stops(s), from = s.parent ? 1 : 0; return way.slice(from + 1).map((b, i) => `<path class="mesh-link${off(s.n) ? " off" : ""}" data-route="${s.parent ? "relay" : s.n.routes[0].link}" d="${curve(way[from + i], b)}"/>`).join(""); }).join("")}
        ${M.reduced() ? "" : spots.map((s, i) => (off(s.n) || !busy(s.n) ? "" : `<circle r="2.8" class="mesh-pkt"><animateMotion dur="${1.3 + s.hops * 0.7 + i * 0.2}s" repeatCount="indefinite" path="${home(stops(s))}"/></circle>`)).join("")}
      </svg>
      <span class="mesh-me" style="top:${phone.y}px">${I.mako}</span>
      ${spots.map((s) => `${s.hops > 2 ? `<span class="mesh-more${off(s.n) ? " off" : ""}" data-key="m+${s.n.id}" style="left:${col(2)}px;top:${s.y - 11}px" title="이름을 모르는 컴퓨터 ${s.hops - 2}대">+${s.hops - 2}</span>` : ""}<button class="mesh-node${off(s.n) ? " off" : ""}" data-act="nodeSheet" data-node="${s.n.id}" data-key="m-${s.n.id}" style="left:${s.x}px;top:${s.y - ROW / 2}px;height:${ROW}px;max-width:${s.hops > 2 ? W - s.x : col(s.hops + 1) - s.x - 8}px" aria-label="${esc(s.n.name)}, ${esc(M.routeText(s.n))}"><span>${esc(s.n.name)}</span></button>`).join("")}
    </div>`;
  }
  const LEGEND = [["direct", "직접"], ["overlay", "IVNP 오버레이"], ["i2p", "I2P 폴백"]];
  const legend = () => { const used = new Set(DB.nodes.filter((n) => !M.relayOf(n)).map((n) => n.routes[0].link)), via = DB.nodes.some(M.relayOf); return `<div class="mesh-legend">${LEGEND.filter(([k]) => used.has(k)).map(([k, t]) => `<span data-route="${k}"><i></i>${t}</span>`).join("")}${via ? '<span data-route="relay"><i></i>경유</span>' : ""}</div>`; };
  const bar = (label, v) => `<span class="meter"><small>${label}</small><span><i style="width:${v}%" ${v > 70 ? 'data-hot="1"' : ""}></i></span><em>${v}%</em></span>`;
  function nodeCard({ n, kids }, depth = 0) {
    const ss = DB.sessions.filter((s) => s.node === n.id), needs = ss.filter((s) => M.cat(s) === "needs").length, working = ss.filter((s) => M.cat(s) === "working").length;
    const off = M.state.offline || !M.route(n), text = M.routeText(n);
    return `<button class="ncard${off ? " off" : ""}${depth ? " via" : ""}" data-act="nodeSheet" data-node="${n.id}" data-key="n-${n.id}">
        <span class="ncard-top"><span class="node-ic">${M.nodeIcon(n)}</span><span class="ncard-name"><b>${esc(n.name)}</b><small>${[`세션 ${ss.length}`, needs ? `확인 필요 ${needs}` : "", working ? `작업 중 ${working}` : ""].filter(Boolean).join(" · ")}</small></span>
          <span class="route">${off ? "끊김" : esc(text)}</span></span>
        ${off ? `<span class="ncard-off">${M.relayOf(n) && !M.route(M.relayOf(n)) ? esc(text) : `마지막 연결 ${esc(n.lastSeen || "방금 전")} · 세션은 그 컴퓨터에서 계속 돌아가요`}</span>`
          : `<span class="ncard-meters">${bar("CPU", n.cpu)}${bar("메모리", n.mem)}</span>`}
      </button>${kids.map((k) => nodeCard(k, depth + 1)).join("")}`;
  }
  function fleetMarkup() {
    const online = DB.nodes.filter(M.route).length, via = DB.nodes.filter((n) => M.route(n)?.via).length;
    return `<header class="lhead"><div class="hero-top"><span class="grow"></span><button class="icon-btn" data-act="pairSheet" aria-label="컴퓨터 연결">${I.plus}</button></div><h1>컴퓨터</h1>
        <p class="hero-sub">${M.state.offline ? "메시에 연결하지 못했어요" : `${DB.nodes.length}대 중 ${online}대가 연결돼 있어요${via ? `. ${via}대는 다른 컴퓨터를 거쳐요` : ""}`}</p></header>
      <div class="mesh-card">${meshMap()}${legend()}</div>
      <section class="sec"><div class="sec-head"><h2>내 컴퓨터</h2></div><div class="card-list">${branches().map((b) => nodeCard(b)).join("")}</div></section>
      <section class="sec"><div class="sec-head"><h2>이 휴대폰</h2></div>
        <div class="card-list"><div class="ncard self"><span class="ncard-top"><span class="node-ic">${I.phone}</span><span class="ncard-name"><b>Pixel 10 Pro</b><small>나가는 연결만 · 아무도 들이지 않아요</small></span><button class="chip sm" data-act="copy" data-text="mk7q…x2a.b32.i2p">키 복사</button></span></div></div>
        <p class="hint">휴대폰은 메시에서 듣는 소켓이 없는 클라이언트예요. 컴퓨터가 휴대폰을 들이는 것이지, 그 반대는 없습니다.</p></section>
      <div class="tail-space"></div>`;
  }
  M.tabs.fleet = {
    mount(page) {
      page.innerHTML = `<div class="scroll first"></div>`;
      const sc = page.firstElementChild;
      const draw = () => { const top = sc.scrollTop; sc.innerHTML = fleetMarkup(); sc.scrollTop = top; };
      draw();
      M.on("sessions", () => M.reflow(sc, draw)); // a computer that takes another way moves to it
      addEventListener("resize", draw); // the map is measured in pixels
      this.shown = () => { sc.classList.add("first"); setTimeout(() => sc.classList.remove("first"), 1000); };
    },
  };
  Object.assign(M.act, {
    nodeSheet: (t) => {
      const n = M.node(t.dataset.node), ss = DB.sessions.filter((s) => s.node === n.id), r = M.route(n), via = M.relayOf(n), behind = M.relayedBy(n.id);
      const working = ss.filter((s) => M.cat(s) === "working").length;
      const item = (icon, title, sub, act, extra = "") => `<button class="menu-item" data-act="${act}" data-node="${n.id}" ${extra}><span class="menu-ic">${I[icon]}</span><span><b>${title}</b>${sub ? `<small>${sub}</small>` : ""}</span>${I.chevron}</button>`;
      M.sheet.open({
        title: n.name, sub: `${n.os} · ${M.routeText(n)}`,
        html: `${M.trail(n)}
          ${via ? `<p class="hint">이 휴대폰을 직접 들인 적이 없어 ${esc(via.name)} 경유로 이어져요. ${esc(via.name)} 연결이 끊기면 다른 길을 찾고, 없으면 함께 끊겨요.</p>` : ""}
          ${r ? `<div class="stat-grid"><div class="stat"><small>지연</small><b>${r.ping}ms</b><span>${via ? `컴퓨터 ${r.hops - 1}대를 거쳐서` : esc(r.label)}</span></div><div class="stat"><small>세션</small><b>${ss.length}</b><span>${working ? `${working}개 작업 중` : "쉬는 중"}</span></div></div>` : ""}
          ${behind.length ? `<p class="label">이 컴퓨터를 거쳐 닿는 곳</p><div class="menu">${behind.map((x) => `<button class="menu-item" data-act="nodeSheet" data-node="${x.id}"><span class="menu-ic">${M.nodeIcon(x)}</span><span><b>${esc(x.name)}</b><small>세션 ${DB.sessions.filter((s) => s.node === x.id).length} · ${esc(M.routeText(x))}</small></span>${I.chevron}</button>`).join("")}</div>` : ""}
          ${ss.length ? `<p class="label">이 컴퓨터의 세션</p><div class="card-list flat">${ss.slice(0, 4).map((s) => M.rows.sessionRow(s)).join("")}</div>` : ""}
          <p class="label">연결</p><div class="menu">${r ? item("plus", "여기서 새 세션", "", "newSession") : item("refresh", "다시 연결", via ? `${esc(via.name)}부터 다시 시도해요` : "", "relink")}
          ${via ? item("link", "직접 연결 요청", `${esc(n.name)}에 이 휴대폰을 들여 달라고 물어봐요`, "soon", `data-msg="요청을 보냈어요. ${esc(n.name)}에서 허용하면 바로 이어져요"`) : ""}
          ${item("usage", "계정 사용량", "이 컴퓨터에 로그인된 에이전트 계정", "soon")}</div>`,
      });
    },
    relink: (t) => {
      const n = M.node(t.dataset.node);
      M.sheet.closeAll();
      M.toast("다시 연결하는 중…", { icon: "refresh", ms: 1100 });
      setTimeout(() => M.sim.setOnline(M.relayOf(n) || n, true), 1100);
    },
    pairSheet: () => M.sheet.open({
      title: "컴퓨터 연결", sub: "컴퓨터의 설정 ▸ 내 기기 ▸ 휴대폰에 있는 QR 코드를 비추세요",
      html: `<div class="scanner"><div class="scan-frame"><i></i><i></i><i></i><i></i><span class="scan-line"></span>${I.qr}</div></div>
        <div class="menu"><button class="menu-item" data-act="soon" data-msg="같은 Wi-Fi의 컴퓨터를 찾는 중"><span class="menu-ic">${I.wifi}</span><span><b>같은 Wi-Fi에서 찾기</b><small>찾은 컴퓨터에 "들여 달라고 요청"을 보냅니다</small></span>${I.chevron}</button>
        <button class="menu-item" data-act="soon"><span class="menu-ic">${I.link}</span><span><b>주소로 추가</b><small>host:port, Tailscale 이름, .b32.i2p</small></span>${I.chevron}</button></div>`,
    }),
  });

  // ── settings ──────────────────────────────────────────────────────
  const gauge = (l) => `<div class="gauge${l.warn ? " warn" : ""}"><span>${esc(l.label)}</span><i style="--v:${l.pct}"></i><b>${l.pct}%</b><em>${esc(l.reset)}</em></div>`;
  function settingsMarkup() {
    const row = (ic, title, sub, right = I.chevron, act = "soon") => `<button class="menu-item" data-act="${act}"><span class="menu-ic">${I[ic]}</span><span><b>${title}</b>${sub ? `<small>${sub}</small>` : ""}</span>${right}</button>`;
    const sw = (on) => `<span class="switch${on ? " on" : ""}" data-act="toggle" role="switch" aria-checked="${on}"><i></i></span>`;
    return `<header class="lhead"><h1>설정</h1></header>
      <section class="sec"><div class="sec-head"><h2>사용량</h2><span class="sec-note">초기화까지</span></div>
        <div class="usage-list">${DB.usage.map((u) => { const g = window.AgentGlyphs[u.agent]; return `<div class="usage-card"><header><span class="avatar sm" style="--agent:${g.color}" data-cat="rest">${g.svg}</span><b>${esc(g.name)}</b><span class="tag">${esc(u.plan)}</span><em>${esc(u.node)}</em></header><div class="gauges">${u.limits.map(gauge).join("")}</div>${u.limits.some((l) => l.warn) ? `<p class="usage-warn">한도에 가까워요. 새 작업은 Claude로 돌리는 걸 권해요.</p>` : ""}</div>`; }).join("")}</div></section>
      <section class="sec"><div class="sec-head"><h2>승인</h2></div>
        <div class="menu">${row("shieldCheck", "묻지 않는 규칙", `${DB.rules.length}개`, I.chevron, "rules")}${row("clock", "승인 기록", "어느 기기에서 무엇을 답했는지", I.chevron, "approvalLog")}</div></section>
      <section class="sec"><div class="sec-head"><h2>루틴</h2><button class="link-btn" data-act="soon">추가</button></div>
        <div class="menu">${DB.routines.map((r) => `<div class="menu-item"><span class="menu-ic">${I.routine}</span><span><b>${esc(r.name)}</b><small>${esc(r.trigger)} · ${esc(M.node(r.node).name)} · ${esc(r.last)}</small></span>${sw(r.on)}</div>`).join("")}</div></section>
      <section class="sec"><div class="sec-head"><h2>알림</h2></div>
        <div class="menu"><div class="menu-item"><span class="menu-ic">${I.shield}</span><span><b>승인 요청</b><small>알림에서 바로 허용·거부</small></span>${sw(true)}</div>
        <div class="menu-item"><span class="menu-ic">${I.question}</span><span><b>질문과 계획</b><small>알림에서 바로 답장</small></span>${sw(true)}</div>
        <div class="menu-item"><span class="menu-ic">${I.check}</span><span><b>턴 완료</b></span>${sw(true)}</div>
        <div class="menu-item"><span class="menu-ic">${I.bolt}</span><span><b>진행 상황 라이브 업데이트</b><small>잠금 화면과 상태 표시줄에 남은 시간</small></span>${sw(true)}</div>
        <div class="menu-item"><span class="menu-ic">${I.laptop}</span><span><b>컴퓨터 앞에 있으면 끄기</b><small>데스크톱 창을 쓰는 동안은 조용히</small></span>${sw(true)}</div></div></section>
      <section class="sec"><div class="sec-head"><h2>화면</h2></div>
        <div class="menu"><div class="menu-item static"><span class="menu-ic">${I.moon}</span><span><b>테마</b></span><div class="seg" id="themeSeg"><button data-v="dark" class="${M.state.theme === "dark" ? "on" : ""}">다크</button><button data-v="light" class="${M.state.theme === "light" ? "on" : ""}">라이트</button></div></div>
        ${row("layers", "도구 호출 표시", "균형 · 3개 이상이면 한 줄로 접기")}${row("terminal", "터미널 글꼴과 키 줄", "D2Coding 13 · 키 줄 편집")}</div></section>
      <section class="sec"><div class="sec-head"><h2>프로토타입</h2></div>
        <div class="menu">${row("lock", "잠금 화면 보기", "알림과 라이브 업데이트가 어떻게 보이는지", I.chevron, "lockscreen")}${row("bell", "승인 요청 받아 보기", "작업 중인 에이전트가 권한을 묻습니다", I.chevron, "demoApproval")}${row("via", "경유 컴퓨터 끊어 보기", "forge를 거치던 컴퓨터들이 어떻게 되는지", I.chevron, "demoRelay")}${row("refresh", "처음 상태로", "", "", "demoReset")}</div>
        <p class="hint">Mako 모바일 v2 프로토타입 · 데이터는 모두 가짜이고 기기 안에서만 움직여요.</p></section>
      <div class="tail-space"></div>`;
  }
  M.tabs.settings = {
    mount(page) {
      page.innerHTML = `<div class="scroll first"></div>`;
      const sc = page.firstElementChild;
      const draw = () => { const top = sc.scrollTop; sc.innerHTML = settingsMarkup(); sc.scrollTop = top; };
      draw();
      sc.addEventListener("click", (e) => { const b = e.target.closest("#themeSeg button"); if (b) { M.setTheme(b.dataset.v); draw(); } });
      M.on("theme", draw);
      M.on("sessions", (why) => why?.reason === "offer" && draw());
      this.shown = () => { sc.classList.add("first"); setTimeout(() => sc.classList.remove("first"), 1000); };
    },
  };

  // ── the lock screen ─────────────────────────────────────────────
  // What the app says while it is away: one live summary of every agent,
  // and a notification that can be answered where it lies.
  M.act.lockscreen = () => {
    M.sheet.closeAll();
    const working = M.sessionsOf("working"), needs = M.sessionsOf("needs");
    const ask = needs.find((s) => s.pending?.kind === "approval"), q = needs.find((s) => s.pending?.kind === "question");
    const now = new Date();
    const el = M.el(`<div class="lock">
      <div class="lock-wall">${I.mako}</div>
      <div class="lock-clock"><span>${now.toLocaleDateString("ko-KR", { month: "long", day: "numeric", weekday: "short" })}</span><b>${now.getHours()}:${String(now.getMinutes()).padStart(2, "0")}</b></div>
      <div class="lock-stack">
        <div class="live-update"><header>${I.mako}<b>mako</b><span>${working.length}개 작업 중${needs.length ? ` · <em data-tone="needs">${needs.length}건 확인 필요</em>` : ""}</span></header>
          ${working.slice(0, 3).map((s) => { const st = M.STATUS[s.status]; return `<div class="lu-row"><b>${esc(s.name)}</b><small>${M.nodeName(M.node(s.node))}</small><em data-tone="${st.tone}">${s.progress && M.cat(s) === "working" ? `${s.progress.mins}분 남음` : st.label}</em></div>`; }).join("")}
          ${working[0]?.progress ? `<div class="lu-bar">${Array.from({ length: working[0].progress.total }, (_, k) => `<i class="${k < working[0].progress.done ? "on" : k === working[0].progress.done ? "cur" : ""}"></i>`).join("")}</div>` : ""}
        </div>
        ${ask ? `<div class="notif" data-id="${ask.id}"><header>${M.avatar(ask, "sm")}<b>${esc(ask.name)}</b><span>지금</span></header><p>${esc(ask.pending.title)}</p><pre>${esc(ask.pending.detail)}</pre><div class="notif-actions"><button data-act="lockAnswer" data-id="${ask.id}" data-v="deny">거부</button><button data-act="lockOpen" data-id="${ask.id}">열기</button>${M.approval.heavy(ask.pending) ? "" : `<button class="go" data-act="lockAnswer" data-id="${ask.id}" data-v="allow">허용</button>`}</div></div>` : ""}
        ${q ? `<div class="notif" data-id="${q.id}"><header>${M.avatar(q, "sm")}<b>${esc(q.name)}</b><span>6분 전</span></header><p>${esc(q.pending.title)}</p><div class="notif-actions">${q.pending.options.slice(0, 2).map((o) => `<button data-act="lockAnswer" data-id="${q.id}" data-v="allow" data-label="“${esc(o.label)}” 선택">${esc(o.label)}</button>`).join("")}<button data-act="lockOpen" data-id="${q.id}">답장…</button></div></div>` : ""}
      </div>
      <button class="lock-close" data-act="lockClose">${I.up}<span>위로 밀거나 눌러서 열기</span></button></div>`);
    M.$("#overlayLayer").append(el);
    M.syncBack();
    M.animate(el, [{ opacity: 0 }, { opacity: 1 }], { duration: 260, easing: "ease-out" });
    M.$$(".live-update, .notif", el).forEach((c, i) => M.animate(c, [{ opacity: 0, transform: "translateY(28px) scale(.96)" }, { opacity: 1, transform: "none" }], { duration: 560, delay: 120 + i * 90, easing: M.ease("--spring-bouncy"), fill: "backwards" }));
  };
  const closeLock = (then) => { const el = M.$(".lock"); if (!el) return then?.(); M.animate(el, [{ opacity: 1, transform: "none" }, { opacity: 0, transform: "translateY(-6%)" }], { duration: 260, easing: M.ease("--e-in"), fill: "forwards" }).finished.then(() => { el.remove(); M.syncBack(); then?.(); }, () => el.remove()); };
  Object.assign(M.act, {
    lockClose: () => closeLock(),
    lockOpen: (t) => closeLock(() => M.nav.push("session", { id: t.dataset.id })),
    lockAnswer: (t) => {
      const card = t.closest(".notif");
      M.answer(t.dataset.id, t.dataset.v, { label: t.dataset.label, silent: true });
      card.innerHTML = `<div class="notif-done">${I.check}${t.dataset.v === "deny" ? "거부했어요" : "보냈어요"}</div>`;
      setTimeout(() => M.collapse(card, () => card.remove()), 900);
    },
    demoApproval: () => M.sim.raiseApproval(),
    demoReset: () => location.reload(),
  });

  // ── the guide, beside the phone ─────────────────────────────────
  M.renderGuide = () => {
    const g = M.$("#guide");
    if (!g) return;
    const b = (act, icon, label, extra = "") => `<button class="g-btn" data-act="${act}" ${extra}>${I[icon]}${label}</button>`;
    g.innerHTML = `<div class="g-brand">${I.mako}<b>Mako Mobile v2</b></div>
      <p class="g-lead">에이전트가 나를 기다릴 때 가장 빨리 답할 수 있게 다시 짠 휴대폰 앱입니다. 데이터는 가짜지만 스스로 움직입니다.</p>
      <h3>상황 만들기</h3>
      <div class="g-grid">${b("demoApproval", "shield", "승인 요청")}${b("demoFinish", "check", "작업 끝내기")}${b("lockscreen", "lock", "잠금 화면")}${b("demoRelay", "via", "경유지 끊기")}${b("demoOffline", "wifi", "오프라인")}${b("demoTheme", "sun", "테마 전환")}${b("demoReset", "refresh", "처음으로")}</div>
      <h3>해 볼 것</h3>
      <ul class="g-list">
        <li><b>승인 카드를 옆으로 밀기</b>오른쪽은 허용, 왼쪽은 거부. 4초간 되돌릴 수 있어요.</li>
        <li><b>승인 요청 만들기</b>되돌릴 수 없는 명령은 길게 눌러야 허용돼요.</li>
        <li><b>하나씩 따라잡기</b>끝난 일을 결과와 근거로 훑어봐요.</li>
        <li><b>새 세션의 문장 누르기</b>밑줄 친 말을 눌러 바꿔요.</li>
        <li><b>프로젝트 제목 누르기</b>묶인 폴더와 위치를 보고, 합치거나 떼어 내요.</li>
        <li><b>세션에서 옆으로 밀기</b>채팅, 터미널, 변경을 오갑니다.</li>
        <li><b>변경에서 줄 누르기</b>코멘트를 모아 리뷰로 보냅니다.</li>
        <li><b>왼쪽 끝에서 끌기</b>돌아갈 화면이 미리 보여요. Esc도 뒤로 갑니다.</li>
      </ul>
      <p class="g-foot">휴대폰에서 열면 전체 화면으로 보여요.</p>`;
  };
  Object.assign(M.act, {
    demoTheme: () => M.setTheme(M.state.theme === "dark" ? "light" : "dark"),
    demoOffline: () => { M.state.offline = !M.state.offline; M.$("#app").classList.toggle("offline", M.state.offline); M.emit("sessions", { reason: "offline" }); M.toast(M.state.offline ? "메시 연결이 끊겼어요. 다시 연결하는 중…" : "다시 연결됐어요", { icon: "wifi", tone: M.state.offline ? "error" : "working" }); },
    demoRelay: () => { M.sheet.closeAll(); const n = M.node("forge"); M.sim.setOnline(n, !n.online); },
    demoFinish: () => M.sim.finishOne(),
  });
})();

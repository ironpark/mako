/*
 * Root tabs "지금" (Now) and "프로젝트" (Projects), and a project's page.
 *
 * Now is an inbox, not a list of projects: what waits for you comes first
 * and is answered where it lies, with enough of the request on the card to
 * answer it knowingly. What works shows how far it is. The rest folds away.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc, DB = window.DB;

  // ── cards for what waits ────────────────────────────────────────
  function attnBody(s) {
    const p = s.pending;
    if (p.kind === "approval") {
      return `<p class="attn-q">${esc(p.why)}</p>
        ${M.approval.body(p)}${M.approval.actions(s, { allow: "attnAllow", deny: "attnDeny" })}`;
    }
    if (p.kind === "question") {
      return `<p class="attn-q">${esc(p.title)}</p><p class="attn-why">${esc(p.detail)}</p>
        <div class="choices">${p.options.map((o) => `<button class="choice" data-act="attnChoose" data-id="${s.id}" data-label="${esc(o.label)}"><b>${esc(o.label)}</b><span>${esc(o.hint)}</span></button>`).join("")}</div>
        <div class="attn-actions"><button class="btn tonal grow" data-act="openSession" data-id="${s.id}">직접 답하기</button></div>`;
    }
    if (p.kind === "plan") {
      return `<ol class="plan-steps">${p.steps.slice(0, 3).map((t) => `<li>${code(t)}</li>`).join("")}</ol>
        <p class="attn-why">${p.steps.length > 3 ? `외 ${p.steps.length - 3}단계 · ` : ""}${esc(p.detail)}</p>
        <div class="attn-actions">
          <button class="btn tonal" data-act="attnRevise" data-id="${s.id}">수정</button>
          <button class="btn tonal" data-act="planSheet" data-id="${s.id}">전체</button>
          <button class="btn primary grow" data-act="attnAccept" data-id="${s.id}">수락</button>
        </div>`;
    }
    return `<p class="attn-q">${esc(p.title)}</p><p class="attn-why">${esc(p.detail)}</p>
      <div class="cmd slim"><pre>${esc(p.command)}</pre><button class="mini-btn" data-act="copy" data-text="${esc(p.command)}" aria-label="명령 복사">${I.copy}</button></div>
      <div class="attn-actions"><button class="btn primary grow" data-act="openSession" data-id="${s.id}" data-view="terminal">터미널에서 로그인</button></div>`;
  }
  const code = (t) => `<span>${esc(t).replace(/`([^`]+)`/g, "<code>$1</code>")}</span>`;

  // One card is open to be answered; the others wait as a line each, so the
  // screen shows everything that waits and never asks two things at once.
  let focusId = null;
  function attnCard(s, i) {
    const st = M.STATUS[s.status], plan = s.pending.kind === "plan";
    const swipe = plan || (s.pending.kind === "approval" && !M.approval.heavy(s.pending));
    return `<article class="attn${swipe ? " swipe" : ""}" data-id="${s.id}" data-key="a-${s.id}" data-kind="${s.pending.kind}" data-tone="${st.tone}" style="--i:${i}">
      ${swipe ? `<div class="swipe-under"><span class="su-allow">${I.check}<b>${plan ? "수락" : "허용"}</b></span><span class="su-deny"><b>${plan ? "수정 요청" : "거부"}</b>${I.x}</span></div>` : ""}
      <div class="swipe-face">
        <header class="attn-head" data-act="openSession" data-id="${s.id}">
          ${M.avatar(s)}
          <div class="attn-title"><b>${esc(s.name)}</b>${M.metaLine(s)}</div>
          <span class="attn-kind">${st.label}<time>${esc(s.time)}</time></span>
        </header>
        ${attnBody(s)}
      </div></article>`;
  }
  function attnRow(s, i) {
    const st = M.STATUS[s.status];
    return `<button class="srow needs" data-act="focusAttn" data-id="${s.id}" data-key="a-${s.id}" data-tone="${st.tone}" style="--i:${i}" aria-expanded="false">${M.avatar(s)}
      <span class="srow-main"><span class="srow-title"><b>${esc(s.name)}</b><span class="status-chip">${st.label}</span></span>
      <span class="srow-sub"><span class="srow-last">${esc(s.pending.title)}</span>${M.metaLine(s)}</span></span></button>`;
  }

  // ── rows ────────────────────────────────────────────────────────
  const eta = (s) => (s.progress ? `${s.progress.done}/${s.progress.total} · ${s.progress.mins < 1 ? "1분 미만" : `${s.progress.mins}분 남음`}` : "");
  function workingRow(s, i = 0, show = "project") {
    const a = s.activity || { tool: "생각", arg: "…" };
    return `<button class="srow working" data-act="openSession" data-id="${s.id}" data-live="${s.id}" data-key="w-${s.id}" data-tone="${M.STATUS[s.status].tone}" style="--i:${i}">
      ${M.avatar(s)}
      <span class="srow-main">
        <span class="srow-title"><b>${esc(s.name)}</b><time data-eta>${eta(s)}</time></span>
        <span class="srow-sub"><span class="ticker" data-ticker><span><b>${esc(a.tool)}</b>${esc(a.arg)}</span></span>${M.metaLine(s, show)}</span>
      </span></button>`;
  }
  function sessionRow(s, i = 0, show = "project") {
    const lost = M.lost(s), st = lost ? { cat: "lost", tone: "idle", label: "끊김" } : M.STATUS[s.status];
    const merged = !lost && s.status === "merged";
    const state = merged ? "병합됨" : lost ? st.label : st.cat === "rest" && s.status !== "idle" ? st.label : "";
    const failed = st.cat === "unread" && s.outcome?.evidence.find((e) => e.e === "fail"); // bad news is not left for the page to tell
    return `<div class="srow ${st.cat}" data-act="openSession" data-id="${s.id}" data-key="r-${s.id}" data-tone="${st.tone}" style="--i:${i}" role="button" tabindex="0">
      ${M.avatar(s)}
      <span class="srow-main">
        <span class="srow-title"><b>${esc(s.name)}</b>${failed ? `<span class="srow-fail">실패 ${esc(failed.meta)}</span>` : ""}<time>${state ? `${state} · ` : ""}${esc(s.time)}</time></span>
        <span class="srow-sub"><span class="srow-last">${esc(s.last)}</span>${M.metaLine(s, show)}</span>
      </span>
      ${merged ? `<button class="btn tonal sm" data-act="tidy" data-id="${s.id}">정리</button>` : ""}
    </div>`;
  }
  /** A computer out of reach, in one row: what it held is not listed as if it could be acted on. */
  function lostRow(n, i) {
    const ss = DB.sessions.filter((s) => s.node === n.id), waiting = ss.filter((s) => s.pending).length;
    return `<button class="srow lost" data-act="nodeSheet" data-node="${n.id}" data-key="l-${n.id}" style="--i:${i}"><span class="node-ic">${M.nodeIcon(n)}</span>
      <span class="srow-main"><span class="srow-title"><b>${esc(n.name)}</b><time>끊김</time></span>
      <span class="srow-sub"><span class="srow-last">세션 ${ss.length}${waiting ? ` · 답을 기다리던 것 ${waiting}` : ""}</span>${M.relayOf(n) ? `<span class="meta-line">${M.nodeName(M.relayOf(n))} 경유</span>` : ""}</span></span></button>`;
  }
  M.rows = { sessionRow, workingRow, attnCard };

  // ── Now ─────────────────────────────────────────────────────────
  function nowMarkup() {
    const needs = M.sessionsOf("needs"), working = M.sessionsOf("working"), unread = M.sessionsOf("unread"), rest = M.sessionsOf("rest");
    const space = DB.spaces.find((s) => s.id === M.state.space);
    const online = DB.nodes.filter(M.route).length;
    const lost = DB.nodes.filter((n) => !M.route(n) && DB.sessions.some((s) => s.node === n.id));
    const title = M.state.offline ? "연결이 끊겼어요" : needs.length ? `<span class="count" data-count>${needs.length}</span>건이 기다려요` : working.length ? "모두 순조로워요" : "지금은 조용해요";
    const sub = [working.length ? `에이전트 ${working.length}개가 일하는 중` : "", unread.length ? `새로 끝난 일 ${unread.length}건` : ""].filter(Boolean).join(", ") || "기다리는 에이전트가 없어요";
    const light = lightApprovals().length;
    // the open card stays the one under the thumb while others come and go
    if (!needs.some((s) => s.id === focusId)) focusId = needs[0]?.id || null;
    const sec = (cat, name, side, body) => `<section class="sec" data-sec="${cat}" data-key="sec-${cat}"><div class="sec-head"><h2>${name}</h2>${side}</div>${body}</section>`;
    return `
      <div class="hero-top bar">
        <button class="space-switch" data-act="spaceMenu">${I.mako}<b>${esc(space.name)}</b>${I.down}</button>
        <span class="grow"></span>
        <span class="bar-swap"><button class="mesh-pill${M.state.offline ? " off" : ""}" data-act="tab" data-tab="fleet"><i></i>${M.state.offline ? "오프라인" : `${online}대 연결`}</button><button class="bar-title" data-act="tab" data-tab="now" tabindex="-1">${M.state.offline ? "오프라인" : needs.length ? `${needs.length}건 대기` : "지금"}</button></span>
        <button class="icon-btn" data-act="search" aria-label="검색">${I.search}</button>
      </div>
      <header class="hero">
        <h1 class="hero-title">${title}</h1>
        <p class="hero-sub">${M.state.offline ? "마지막으로 본 상태예요. 다시 연결하는 중…" : sub}</p>
      </header>
      ${needs.length ? sec("needs", "확인 필요", light > 1 ? `<button class="link-btn" data-act="allowAll">가벼운 승인 ${light}건 허용</button>` : "", `<div class="attn-list">${needs.map((s, i) => (s.id === focusId ? attnCard : attnRow)(s, i)).join("")}</div>`) : ""}
      ${M.approval.offerCard()}
      ${working.length ? sec("working", "작업 중", "", `<div class="card-list">${working.map((s, i) => workingRow(s, i)).join("")}</div>`) : ""}
      ${unread.length ? sec("unread", "새로 끝난 일", `<button class="link-btn" data-act="catchup">하나씩 따라잡기${I.chevron}</button>`, `<div class="card-list">${unread.map((s, i) => sessionRow(s, i)).join("")}</div>`) : ""}
      ${rest.length ? sec("rest", "쉬는 중", "", `<div class="card-list">${rest.map((s, i) => sessionRow(s, i)).join("")}</div>`) : ""}
      ${lost.length ? sec("lost", "닿지 않는 컴퓨터", "", `<div class="card-list">${lost.map(lostRow).join("")}</div>`) : ""}
      <div class="tail-space"></div>`;
  }
  /** The ones that may be answered together: what they do can be taken back. */
  const lightApprovals = () => M.sessionsOf("needs").filter((s) => s.pending?.kind === "approval" && !M.approval.heavy(s.pending));
  function emptyState(icon, title, text) {
    return `<div class="empty"><span class="empty-ic">${I[icon]}</span><b>${title}</b><p>${text}</p></div>`;
  }
  M.emptyState = emptyState;

  function bindAttn(root) {
    M.$$(".attn.swipe", root).forEach((card) => {
      const id = card.dataset.id, plan = card.dataset.kind === "plan";
      M.bindSwipe(card, {
        onRight: () => M.collapse(card, () => M.answer(id, plan ? "accept" : "allow")),
        onLeft: () => M.collapse(card, () => M.answer(id, plan ? "revise" : "deny")),
      });
    });
  }
  /** Take a card away with its answer shown, then say it. */
  function resolveCard(id, verdict, label) {
    const card = M.$(`.tabpage:not([hidden]) .attn[data-id="${id}"]`);
    if (!card) return M.answer(id, verdict, { label });
    card.classList.add("resolving");
    card.dataset.verdict = verdict;
    setTimeout(() => M.collapse(card, () => M.answer(id, verdict, { label })), 140);
  }
  Object.assign(M.act, {
    attnAllow: (t) => resolveCard(t.dataset.id, "allow"),
    attnDeny: (t) => resolveCard(t.dataset.id, "deny"),
    attnAccept: (t) => resolveCard(t.dataset.id, "accept"),
    attnRevise: (t) => resolveCard(t.dataset.id, "revise"),
    attnChoose: (t) => { t.classList.add("picked"); resolveCard(t.dataset.id, "allow", `“${t.dataset.label}” 선택`); },
    attnAlways: (t) => {
      const s = M.session(t.dataset.id);
      M.sheet.open({
        title: "항상 허용", sub: "선택한 범위에서는 다시 묻지 않아요",
        html: `<div class="menu">${s.pending.always.map((a) => `<button class="menu-item" data-act="alwaysPick" data-id="${s.id}" data-label="${esc(a)}"><span class="menu-ic">${I.shieldCheck}</span><span><b>${esc(a)}</b></span>${I.chevron}</button>`).join("")}
          <button class="menu-item" data-act="openSession" data-id="${s.id}" data-view="terminal"><span class="menu-ic">${I.terminal}</span><span><b>터미널에서 직접 답하기</b><small>에이전트의 원래 입력 화면을 엽니다</small></span>${I.chevron}</button></div>`,
      });
    },
    alwaysPick: (t) => { M.sheet.close(); resolveCard(t.dataset.id, "allow", t.dataset.label); },
    allowAll: () => {
      const list = lightApprovals();
      list.forEach((s, i) => setTimeout(() => { const c = M.$(`.attn[data-id="${s.id}"]`); c ? (c.classList.add("resolving"), (c.dataset.verdict = "allow"), M.collapse(c, () => M.answer(s.id, "allow", { silent: true }))) : M.answer(s.id, "allow", { silent: true }); }, i * 120));
      setTimeout(() => M.toast(`승인 ${list.length}건을 허용했어요`, { icon: "checks", tone: "working" }), list.length * 120 + 320);
    },
    planSheet: (t) => {
      const s = M.session(t.dataset.id), p = s.pending;
      M.sheet.open({
        title: "계획 검토", sub: `${s.name} · ${p.detail}`,
        html: `<ol class="plan-steps big">${p.steps.map((x) => `<li>${code(x)}</li>`).join("")}</ol>
          <div class="plan-modes"><p class="label">수락한 뒤 권한</p>
            <div class="seg wide" data-seg><button class="on">편집 수락</button><button>편집 전 묻기</button><button>자동</button></div></div>
          <div class="sheet-actions"><button class="btn tonal" data-act="planAnswer" data-id="${s.id}" data-v="revise">계속 계획하기</button><button class="btn primary grow" data-act="planAnswer" data-id="${s.id}" data-v="accept">수락하고 시작</button></div>`,
      });
    },
    planAnswer: (t) => { M.sheet.close(); resolveCard(t.dataset.id, t.dataset.v); },
    tidy: (t, e) => {
      e.stopPropagation();
      const s = M.session(t.dataset.id), row = t.closest(".srow"), at = DB.sessions.indexOf(s);
      M.collapse(row, () => {
        DB.sessions.splice(at, 1);
        M.emit("sessions", { reason: "tidy" });
        M.toast(`${s.name} 세션을 정리했어요`, { icon: "trash", action: "실행 취소", onAction: () => { DB.sessions.splice(at, 0, s); M.emit("sessions", {}); } });
      });
    },
    focusAttn: (t) => { focusId = t.dataset.id; M.haptic("select"); M.emit("sessions", { reason: "focus", id: focusId }); },
    spaceMenu: () => {
      M.sheet.open({
        title: "스페이스", sub: "데스크톱의 워크스페이스와 같아요",
        html: `<div class="menu">${DB.spaces.map((sp) => {
          const n = DB.sessions.filter((s) => M.projectOf(s).space === sp.id);
          const needs = n.filter((s) => M.cat(s) === "needs").length;
          return `<button class="menu-item${sp.id === M.state.space ? " on" : ""}" data-act="spacePick" data-id="${sp.id}"><span class="menu-ic">${I.layers}</span><span><b>${esc(sp.name)}</b><small>프로젝트 ${DB.projects.filter((p) => p.space === sp.id).length}개 · 세션 ${n.length}개${needs ? ` · ${needs}건 확인 필요` : ""}</small></span>${sp.id === M.state.space ? I.check : ""}</button>`;
        }).join("")}</div><p class="hint">확인 필요는 모든 스페이스의 것을 함께 보여 줘요.</p>`,
      });
    },
    spacePick: (t) => { M.state.space = t.dataset.id; M.sheet.close(); M.emit("sessions", { reason: "space" }); },
    sessionMenu: (t) => M.openSessionMenu(t.dataset.id),
    search: () => openSearch(),
  });

  // A long press on a row opens its menu (Android sends contextmenu for it).
  document.addEventListener("contextmenu", (e) => {
    const row = e.target.closest(".srow[data-id]");
    if (!row) return;
    e.preventDefault();
    M.haptic("select");
    M.openSessionMenu(row.dataset.id, true);
  });

  // A swipe has no handle to show for it, so the first card shows itself:
  // it leans aside once and the word under it reads. The buttons do the same.
  function hintSwipe(root) {
    let seen = 0;
    try { seen = +localStorage.getItem("mako-v2-swipe-hint") || 0; localStorage.setItem("mako-v2-swipe-hint", seen + 1); } catch (_) { /* private mode */ }
    if (seen >= 3 || M.reduced()) return;
    setTimeout(() => {
      const card = M.$(".attn.swipe", root), face = card?.querySelector(".swipe-face");
      if (!card || card.dataset.swipe || M.nav.stack.length || M.sheet.depth) return;
      card.dataset.swipe = "right";
      card.style.setProperty("--swipe-p", 0.75);
      M.animate(face, [{ transform: "none" }, { transform: "translateX(104px)", offset: 0.35 }, { transform: "translateX(104px)", offset: 0.62 }, { transform: "none" }], { duration: 1500, easing: "cubic-bezier(0.3, 0, 0.2, 1)" })
        .finished.then(() => { if (!card.classList.contains("swiping")) { delete card.dataset.swipe; card.style.removeProperty("--swipe-p"); } }, () => {});
    }, 1700);
  }

  M.tabs.now = {
    mount(page) {
      page.innerHTML = `<div class="scroll first" id="nowScroll"></div>`;
      const sc = page.firstElementChild;
      let shown = null; // the count last drawn: a new one rolls in
      sc.addEventListener("scroll", () => sc.classList.toggle("scrolled", sc.scrollTop > 40), { passive: true });
      const draw = (why) => {
        const top = sc.scrollTop;
        sc.innerHTML = nowMarkup();
        sc.scrollTop = top;
        bindAttn(sc);
        const n = M.needsCount(), num = M.$("[data-count]", sc);
        if (num && shown !== null && n !== shown) M.animate(num, [{ opacity: 0, transform: `translateY(${n > shown ? 60 : -60}%)` }, { opacity: 1, transform: "none" }], { duration: 480, easing: M.ease("--spring-bouncy") });
        shown = n;
        const el = why?.reason === "new" && M.$(`[data-key="a-${why.id}"]`, sc);
        if (el) M.animate(el, [{ opacity: 0, transform: "translateY(-14px)" }, { opacity: 1, transform: "none" }], { duration: 560, easing: M.ease("--spring-bouncy") });
        if (why?.reason === "focus") M.$$(".attn .swipe-face > :not(.attn-head)", sc).forEach((x, i) => M.animate(x, [{ opacity: 0, transform: "translateY(10px)" }, { opacity: 1, transform: "none" }], { duration: 360, delay: 40 + i * 35, easing: M.ease("--spring-gentle"), fill: "backwards" }));
      };
      draw();
      setTimeout(() => sc.classList.remove("first"), 1100);
      hintSwipe(sc);
      M.on("sessions", (why) => {
        if (why?.reason === "undo") focusId = why.id; // what was taken back is open again
        M.reflow(sc, () => draw(why));
        M.nav.syncBadge();
      });
      M.on("tick", (s) => M.$$(`[data-live="${s.id}"]`).forEach((row) => { // wherever the row is shown
        row.querySelector(".avatar").style.setProperty("--v", Math.max(4, M.pct(s)));
        row.querySelector("[data-eta]").textContent = eta(s);
        const tk = row.querySelector("[data-ticker]"), old = tk.lastElementChild;
        const next = `<b>${esc(s.activity.tool)}</b>${esc(s.activity.arg)}`;
        if (old.innerHTML === next) return;
        const span = document.createElement("span"); // roll the new line up into place
        span.innerHTML = next;
        tk.append(span);
        M.animate(old, [{ transform: "none", opacity: 1 }, { transform: "translateY(-100%)", opacity: 0 }], { duration: 320, easing: M.ease("--e-standard") }).finished.then(() => old.remove(), () => old.remove());
        M.animate(span, [{ transform: "translateY(100%)", opacity: 0 }, { transform: "none", opacity: 1 }], { duration: 320, easing: M.ease("--e-standard") });
      }));
    },
  };

  // ── search ──────────────────────────────────────────────────────
  function openSearch() {
    const results = (q) => {
      q = q.trim().toLowerCase();
      const ss = DB.sessions.filter((s) => !q || (s.name + s.last + M.projectOf(s).name + M.root(s.root).label).toLowerCase().includes(q)).slice(0, q ? 8 : 4);
      const ps = DB.projects.filter((p) => !q || [p.name, ...p.roots.map((r) => r.label)].some((x) => x.toLowerCase().includes(q))).slice(0, q ? 6 : 3);
      const rs = DB.routines.filter((r) => q && r.name.toLowerCase().includes(q));
      if (!ss.length && !ps.length && !rs.length) return M.emptyState("search", "찾지 못했어요", "세션 이름, 마지막 메시지, 프로젝트 이름으로 찾을 수 있어요.");
      return `${ss.length ? `<p class="label">${q ? "세션" : "최근 세션"}</p><div class="card-list flat">${ss.map((s) => sessionRow(s)).join("")}</div>` : ""}
        ${ps.length ? `<p class="label">프로젝트</p><div class="menu">${ps.map((p) => `<button class="menu-item" data-act="searchProject" data-id="${p.id}">${M.projectTile(p, "sm")}<span><b>${esc(p.name)}</b><small>${M.merged(p) ? `${folderNames(p)} · ` : ""}세션 ${M.projectSessions(p.id).length}</small></span>${I.chevron}</button>`).join("")}</div>` : ""}
        ${rs.length ? `<p class="label">루틴</p><div class="menu">${rs.map((r) => `<button class="menu-item" data-act="soon"><span class="menu-ic">${I.routine}</span><span><b>${esc(r.name)}</b><small>${esc(r.trigger)}</small></span></button>`).join("")}</div>` : ""}`;
    };
    M.sheet.open({
      full: true, cls: "search-sheet",
      html: `<div class="searchbar">${I.search}<input id="searchInput" type="search" placeholder="세션, 프로젝트, 루틴 검색" autocomplete="off" enterkeyhint="search"><button class="link-btn" data-act="sheetClose">취소</button></div><div id="searchResults">${results("")}</div>`,
      onMount: (sheet) => {
        const input = sheet.querySelector("#searchInput");
        input.addEventListener("input", () => (sheet.querySelector("#searchResults").innerHTML = results(input.value)));
        setTimeout(() => input.focus({ preventScroll: true }), 380);
      },
    });
  }
  M.act.searchProject = (t) => { M.sheet.closeAll(); M.nav.push("project", { id: t.dataset.id }); };

  // ── Projects ────────────────────────────────────────────────────
  function projectSummary(p) {
    const ss = M.projectSessions(p.id);
    const n = (c) => ss.filter((s) => M.cat(s) === c).length;
    return { ss, needs: n("needs"), working: n("working"), unread: n("unread"), lost: n("lost") };
  }
  const summaryChips = (m) => [m.needs ? `<span class="mini" data-tone="needs">확인 필요 ${m.needs}</span>` : "", m.working ? `<span class="mini" data-tone="working">작업 중 ${m.working}</span>` : "", m.unread ? `<span class="mini" data-tone="unread">완료 ${m.unread}</span>` : "", m.lost ? `<span class="mini" data-tone="idle">끊김 ${m.lost}</span>` : ""].join("") || `<span class="mini" data-tone="idle">쉬는 중</span>`;
  const fileCount = (roots) => M.changesIn(roots).reduce((n, g) => n + g.list.length, 0);
  const folderNames = (p) => p.roots.map((r) => esc(r.label)).join(" + ");
  const projectFacts = (p) => [`세션 ${M.projectSessions(p.id).length}`, fileCount(p.roots) ? `변경 ${fileCount(p.roots)}` : ""].filter(Boolean).join(" · ");
  /** The session a project would send you to first. */
  const leadOf = (p) => { const ss = M.projectSessions(p.id); return ["needs", "working", "unread", "rest", "lost"].reduce((hit, c) => hit || ss.find((s) => M.cat(s) === c), null); };
  const lead = (p) => { const s = leadOf(p); return s ? `<span class="plead">${esc(s.name)}</span>` : ""; };
  function projectsMarkup() {
    const list = DB.projects.filter((p) => p.space === M.state.space);
    const pinned = list.filter((p) => p.pinned), others = list.filter((p) => !p.pinned);
    const space = DB.spaces.find((s) => s.id === M.state.space);
    const big = (p, i) => `<button class="pcard" data-act="openProject" data-id="${p.id}" style="--i:${i}"><span class="pcard-top">${M.projectTile(p)}<span><b class="pcard-name">${esc(p.name)}</b><span class="pcard-sub">${M.merged(p) ? folderNames(p) : projectFacts(p)}</span></span></span><span class="pcard-chips">${summaryChips(projectSummary(p))}</span>${lead(p)}</button>`;
    const row = (p, i) => `<button class="prow" data-act="openProject" data-id="${p.id}" style="--i:${i}">${M.projectTile(p)}<span class="prow-main"><b>${esc(p.name)}</b><span class="srow-sub"><span class="pcard-chips">${summaryChips(projectSummary(p))}</span>${lead(p)}</span></span><em>${projectFacts(p)}</em></button>`;
    return `<header class="lhead"><div class="hero-top"><button class="space-switch" data-act="spaceMenu">${I.mako}<b>${esc(space.name)}</b>${I.down}</button><span class="grow"></span><button class="icon-btn" data-act="search" aria-label="검색">${I.search}</button></div><h1>프로젝트</h1></header>
      ${pinned.length ? `<section class="sec"><div class="sec-head"><h2>고정됨</h2></div><div class="pgrid">${pinned.map(big).join("")}</div></section>` : ""}
      ${others.length ? `<section class="sec"><div class="sec-head"><h2>모든 프로젝트</h2></div><div class="card-list">${others.map(row).join("")}</div></section>` : ""}
      <section class="sec"><div class="sec-head"><h2>패널</h2><span class="sec-note">Ultra의 워크스페이스</span></div>
        <div class="panel-strip hscroll">${DB.panels.map((p) => `<button class="panel-card" data-act="panel" data-id="${p.id}"><span class="menu-ic">${I[p.icon]}</span><b>${esc(p.name)}</b><small>${esc(p.summary)}</small></button>`).join("")}</div></section>
      <div class="tail-space"></div>`;
  }
  M.tabs.projects = {
    mount(page) {
      page.innerHTML = `<div class="scroll first"></div>`;
      const sc = page.firstElementChild;
      const draw = () => { const top = sc.scrollTop; sc.innerHTML = projectsMarkup(); sc.scrollTop = top; };
      draw();
      M.on("sessions", draw);
      this.shown = () => { sc.classList.add("first"); setTimeout(() => sc.classList.remove("first"), 1000); };
    },
  };

  // ── a project ───────────────────────────────────────────────────
  // One of several folders shows them all at once, told apart in the rows,
  // and narrows to one by the chips under its views. Changes stay apart by
  // folder: each is its own repository, with its own branch and commit.
  const projectHead = (p, root) => {
    const roots = root ? [M.root(root)] : p.roots, nodes = M.nodesOf(roots).map((n) => esc(n.name)).join(", ");
    return `${M.projectTile(p, "sm")}<div><b>${esc(p.name)}</b><small>${roots.length > 1 ? `폴더 ${roots.length}` : esc(roots[0].branch)} · ${nodes}</small></div>${I.down}`;
  };
  const scopeChips = (p, root) => (M.merged(p) ? [null, ...p.roots].map((r) => {
    const ss = M.projectSessions(p.id, r?.id), needs = r && ss.some((s) => M.cat(s) === "needs");
    return `<button class="chip sm${(r?.id || null) === root ? " on" : ""}" data-scope="${r?.id || ""}" aria-pressed="${(r?.id || null) === root}">${needs ? '<i class="dot" aria-label="확인 필요"></i>' : ""}${r ? esc(r.label) : "모두"}<em>${ss.length}</em></button>`;
  }).join("") : "");
  M.screens.project = {
    render({ id }) {
      const p = M.project(id), n = fileCount(p.roots);
      return `<header class="topbar">
          <button class="icon-btn" data-act="back" aria-label="뒤로">${I.back}</button>
          <button class="topbar-title as-btn" id="projHead" data-act="folders" data-id="${id}">${projectHead(p, null)}</button>
          <button class="icon-btn" data-act="projectMenu" data-id="${id}" aria-label="프로젝트 동작">${I.more}</button>
        </header>
        <div class="segbar"><div class="seg wide" data-seg id="projSeg">
          <button class="on" data-v="sessions">세션</button><button data-v="changes">변경<em>${n || ""}</em></button><button data-v="files">파일</button><button data-v="panels">패널</button>
          <i class="seg-thumb"></i></div></div>
        <div class="scopes hscroll" id="projScopes" role="group" aria-label="폴더"></div>
        <div class="scroll" id="projBody"></div>
        <button class="fab-ext" id="projNew" data-act="newSession" data-project="${id}">${I.plus}새 세션</button>`;
    },
    mount(page, { id }) {
      const $ = (sel) => page.querySelector(sel), body = $("#projBody");
      let view = "sessions", root = null;
      const card = (s, show) => (M.cat(s) === "working" ? M.rows.workingRow(s, 0, show) : M.cat(s) === "needs" ? needsRow(s, show) : M.rows.sessionRow(s, 0, show));
      const needsRow = (s, show) => `<div class="srow needs" data-act="openSession" data-id="${s.id}" data-tone="${M.STATUS[s.status].tone}" role="button" tabindex="0">${M.avatar(s)}<span class="srow-main"><span class="srow-title"><b>${esc(s.name)}</b>${M.statusChip(s)}</span><span class="srow-sub"><span class="srow-last">${esc(s.pending?.title || s.last)}</span>${M.metaLine(s, show)}</span></span></div>`;
      const sessions = (p) => {
        const ss = M.projectSessions(id, root), show = root ? "node" : "folder", of = (...cats) => ss.filter((s) => cats.includes(M.cat(s)));
        const cold = of("rest").filter((s) => s.status !== "idle"), recent = [...of("unread"), ...of("rest").filter((s) => s.status === "idle")];
        const list = (name, xs) => (xs.length ? `<section class="sec"><div class="sec-head"><h2>${name}</h2></div><div class="card-list">${xs.map((s) => card(s, show)).join("")}</div></section>` : "");
        return `${list("지금", of("needs", "working"))}${list("최근", recent)}${list("닿지 않음", of("lost"))}
          ${cold.length ? `<section class="sec"><details class="folded-sec"><summary>${I.chevron}잠들었거나 종료된 세션 ${cold.length}개</summary><div class="card-list">${cold.map((s) => card(s, show)).join("")}</div></details></section>` : ""}
          ${!ss.length ? M.emptyState("chat", "아직 세션이 없어요", `아래 버튼으로 ${root ? "이 폴더" : "이 프로젝트"}에서 첫 세션을 시작하세요.`) : ""}`;
      };
      const panels = () => `<section class="sec"><div class="card-list">${DB.panels.map((x) => `<button class="prow" data-act="panel" data-id="${x.id}"><span class="menu-ic">${I[x.icon]}</span><span class="prow-main"><b>${esc(x.name)}</b><small>${esc(x.summary)}</small></span></button>`).join("")}</div></section>`;
      const draw = (animate) => {
        const p = M.project(id);
        if (!p) return; // merged into another: the page is on its way out
        if (root && !p.roots.some((r) => r.id === root)) root = null; // its folder was taken out
        const roots = root ? [M.root(root)] : p.roots;
        $("#projHead").innerHTML = projectHead(p, root);
        $("#projScopes").innerHTML = view === "panels" ? "" : scopeChips(p, root);
        $('[data-v="changes"] em').textContent = fileCount(roots) || "";
        $("#projNew").dataset.root = root || "";
        body.innerHTML = (view === "sessions" ? sessions(p) : view === "changes" ? M.views.changes(M.changesIn(roots)) : view === "files" ? M.views.files(roots) : panels()) + '<div class="tail-space"></div>';
        if (animate) M.animate(body, [{ opacity: 0, transform: "translateY(8px)" }, { opacity: 1, transform: "none" }], { duration: 260, easing: M.ease("--e-standard") });
      };
      draw();
      M.bindSeg($("#projSeg"), (v) => { view = v; draw(true); body.scrollTop = 0; });
      page.addEventListener("click", (e) => {
        const b = e.target.closest("[data-scope]");
        if (!b || (b.dataset.scope || null) === root) return;
        root = b.dataset.scope || null;
        M.haptic("select");
        draw(true);
        body.scrollTop = 0;
      });
      return M.on("sessions", () => draw());
    },
  };
  M.act.projectMenu = (t) => {
    const p = M.project(t.dataset.id);
    M.sheet.open({
      title: p.name, sub: `${M.merged(p) ? folderNames(p) : esc(p.roots[0].branch)} · 세션 ${M.projectSessions(p.id).length}`,
      html: `<div class="menu">
        <button class="menu-item" data-act="pinProject" data-id="${p.id}"><span class="menu-ic">${I.pin}</span><span><b>${p.pinned ? "고정 해제" : "맨 위에 고정"}</b></span></button>
        <button class="menu-item" data-act="folders" data-id="${p.id}"><span class="menu-ic">${I.folder}</span><span><b>폴더</b><small>${M.merged(p) ? `${p.roots.length}개를 묶었어요` : "위치 보기, 다른 프로젝트와 합치기"}</small></span>${I.chevron}</button>
        <button class="menu-item" data-act="soon"><span class="menu-ic">${I.agents}</span><span><b>프로젝트 에이전트</b><small>에이전트끼리 주고받은 메시지와 팀 구성</small></span>${I.chevron}</button>
        <button class="menu-item" data-act="soon"><span class="menu-ic">${I.worktree}</span><span><b>워크트리</b><small>2개 · mobile-v2, tsnet-fallback</small></span>${I.chevron}</button>
        <button class="menu-item" data-act="soon"><span class="menu-ic">${I.merge}</span><span><b>풀 리퀘스트와 이슈</b><small>열린 PR 2 · 이슈 14</small></span>${I.chevron}</button></div>`,
    });
  };
  M.act.pinProject = (t) => { const p = M.project(t.dataset.id); p.pinned = !p.pinned; M.sheet.close(); M.emit("sessions", {}); M.toast(p.pinned ? "고정했어요" : "고정을 풀었어요", { icon: "pin" }); };
  M.act.panel = (t) => {
    const x = DB.panels.find((q) => q.id === t.dataset.id);
    const cols = [["할 일", ["i2p 주소 파서 퍼즈", "루틴 편집 화면"]], ["진행", ["모바일 v2 프로토타입", "tsnet 폴백 리팩터"]], ["검토", ["릴리스 노트 v0.38"]]];
    M.sheet.open({
      title: x.name, sub: x.origin, full: x.id === "kanban",
      html: x.id === "kanban"
        ? `<div class="kanban hscroll" data-noswipe>${cols.map(([name, cards]) => `<div class="kcol"><p class="label">${name}<b>${cards.length}</b></p>${cards.map((c) => `<div class="kcard">${esc(c)}</div>`).join("")}</div>`).join("")}</div><p class="hint">패널은 컴퓨터의 플러그인이 그리는 블록이에요. 휴대폰은 레이아웃의 compact 변형을 한 페이지씩 보여 줍니다.</p>`
        : `<div class="stat-grid"><div class="stat"><small>main</small><b class="ok">통과</b><span>4분 전 · 6m 12s</span></div><div class="stat"><small>mobile-v2</small><b class="run">실행 중</b><span>테스트 214 / 380</span></div></div><div class="spark"><svg viewBox="0 0 300 70" preserveAspectRatio="none"><path d="M0 50 L30 44 L60 48 L90 30 L120 36 L150 22 L180 28 L210 14 L240 20 L270 8 L300 12" fill="none" stroke="var(--st-working)" stroke-width="2.5" stroke-linecap="round"/><path d="M0 50 L30 44 L60 48 L90 30 L120 36 L150 22 L180 28 L210 14 L240 20 L270 8 L300 12 V70 H0Z" fill="var(--st-working)" fill-opacity="0.14"/></svg></div><p class="hint">${esc(x.summary)}</p>`,
    });
  };

  /** A segmented control: slides its thumb, calls back with the value. */
  M.bindSeg = (seg, onChange) => {
    const thumb = seg.querySelector(".seg-thumb");
    const sync = (animate = true) => {
      const on = seg.querySelector("button.on");
      if (!thumb || !on) return;
      thumb.style.transition = animate ? "" : "none";
      thumb.style.width = on.offsetWidth + "px";
      thumb.style.transform = `translateX(${on.offsetLeft}px)`;
    };
    seg.addEventListener("click", (e) => {
      const b = e.target.closest("button");
      if (!b || b.classList.contains("on")) return;
      seg.querySelectorAll("button").forEach((x) => x.classList.toggle("on", x === b));
      sync();
      M.haptic("select");
      onChange?.(b.dataset.v, b);
    });
    requestAnimationFrame(() => sync(false));
    return { sync, set(v) { seg.querySelectorAll("button").forEach((x) => x.classList.toggle("on", x.dataset.v === v)); sync(); } };
  };
  // Segments without a thumb (inside sheets) only toggle.
  document.addEventListener("click", (e) => {
    const b = e.target.closest("[data-seg] > button");
    if (!b || b.parentElement.querySelector(".seg-thumb")) return;
    b.parentElement.querySelectorAll("button").forEach((x) => x.classList.toggle("on", x === b));
    M.haptic("select");
  });
})();

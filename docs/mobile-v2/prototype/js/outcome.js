/*
 * Outcomes: finished work, shown as what came of it.
 *
 * A transcript says what an agent did; the person back at the phone wants to
 * know whether it worked. An outcome is a sentence, the evidence for it, and
 * what nobody checked. It closes a conversation, and "catch up" deals the
 * unseen ones out one at a time.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc, DB = window.DB;
  const EVIDENCE = { ok: "check", fail: "x", open: "info" };

  const evidence = (o) => `<ul class="evidence">${o.evidence.map((e) => `<li data-e="${e.e}">${I[EVIDENCE[e.e]]}<span>${esc(e.text)}</span>${e.meta ? `<em>${esc(e.meta)}</em>` : ""}</li>`).join("")}</ul>`;
  const next = (s, o) => o.next.map((n, i) => `<button class="btn ${i ? "tonal" : "primary grow"}" data-act="outcomeNext" data-id="${s.id}" data-do="${n.do}" data-label="${esc(n.label)}">${esc(n.label)}</button>`).reverse().join("");
  /** The card that closes a conversation. */
  const card = (s) => (s?.outcome ? `<section class="outcome"><h3>${esc(s.outcome.title)}</h3>${evidence(s.outcome)}<div class="attn-actions">${next(s, s.outcome)}</div></section>` : "");

  // ── catch up ────────────────────────────────────────────────────
  // Native: a HorizontalPager. A card is seen once it has been the one shown.
  M.screens.catchup = {
    render() {
      const list = M.sessionsOf("unread");
      this.ids = list.map((s) => s.id);
      return `<header class="topbar"><button class="icon-btn" data-act="back" aria-label="닫기">${I.close}</button>
          <div class="cu-steps" role="progressbar" aria-label="따라잡기">${[...list, 0].map(() => "<i></i>").join("")}</div><span class="icon-btn" aria-hidden="true"></span></header>
        <div class="pager cu-pager">${list.map((s) => `<section class="pane cu" data-id="${s.id}"><div class="scroll">
            <button class="cu-who" data-act="openSession" data-id="${s.id}">${M.avatar(s)}<span class="attn-title"><b>${esc(s.name)}</b>${M.metaLine(s)}</span><time>${esc(s.time)}</time></button>
            <h2>${esc(s.outcome.title)}</h2><p class="cu-text">${esc(s.outcome.text)}</p>${evidence(s.outcome)}</div>
            <div class="cu-foot"><div class="attn-actions">${next(s, s.outcome)}</div><button class="btn plain" data-act="cuNext">다음</button></div></section>`).join("")}
          <section class="pane cu cu-end"><div class="scroll"><span class="cu-mark">${I.checks}</span><h2>다 따라잡았어요</h2><p class="cu-text" id="cuLeft"></p></div><div class="cu-foot"><button class="btn primary big" data-act="back">지금으로</button></div></section></div>`;
    },
    mount(page) {
      const pager = page.querySelector(".pager"), steps = [...page.querySelectorAll(".cu-steps i")], panes = [...page.querySelectorAll(".cu")], ids = this.ids;
      const see = (i) => { const s = M.session(ids[i]); if (s?.status === "unread") s.status = "idle"; };
      const sync = () => {
        const f = pager.scrollLeft / (pager.clientWidth || 1);
        steps.forEach((el, i) => el.style.setProperty("--p", M.clamp(f - i + 1, 0, 1)));
        panes.forEach((el, i) => el.style.setProperty("--d", M.clamp(Math.abs(f - i), 0, 1)));
        see(Math.round(f));
      };
      pager.addEventListener("scroll", sync, { passive: true });
      sync();
      const n = M.needsCount(), w = M.sessionsOf("working").length;
      page.querySelector("#cuLeft").textContent = [n ? `답을 기다리는 일이 ${n}건 있어요.` : "답을 기다리는 일은 없어요.", w ? `에이전트 ${w}개가 일하고 있어요.` : ""].join(" ").trim();
      page._next = () => pager.scrollBy({ left: pager.clientWidth, behavior: M.reduced() ? "auto" : "smooth" });
      return () => M.emit("sessions", { reason: "seen" });
    },
  };

  const DO = {
    review: (s) => M.nav.push("session", { id: s.id, view: "changes" }),
    chat: (s) => M.nav.push("session", { id: s.id }),
    pr: (s) => { s.outcome.next.shift(); M.toast("PR #419를 열었어요", { icon: "merge" }); },
    fix: (s) => { (DB.chats[s.id] = DB.chats[s.id] || [...DB.chats.generic]).push({ t: "user", text: "실패한 테스트도 고쳐줘.", time: "방금" }); M.nav.push("session", { id: s.id }); M.sim.reply(s.id, "실패한 테스트"); },
    tidy: (s) => { DB.sessions.splice(DB.sessions.indexOf(s), 1); M.toast(`${s.name} 세션을 정리했어요`, { icon: "trash", action: "실행 취소", onAction: () => { DB.sessions.push(s); M.emit("sessions", {}); } }); },
  };
  Object.assign(M.act, {
    catchup: () => M.nav.push("catchup"),
    cuNext: () => M.nav.top()?.el._next?.(),
    outcomeNext: (t) => {
      const s = M.session(t.dataset.id), top = M.nav.top(), act = t.dataset.do;
      if (!s) return;
      M.haptic("confirm");
      if (top?.name === "session" && act === "review") return top.el._go("changes");
      if (top?.name === "session" && act === "tidy") M.nav.pop();
      DO[act](s);
      if (act === "pr" || act === "tidy") { t.disabled = true; t.textContent = act === "pr" ? "PR 열림" : "정리함"; top?.el._next?.(); if (top?.name !== "catchup") M.emit("sessions", { id: s.id }); }
    },
  });
  M.outcome = { card };
})();

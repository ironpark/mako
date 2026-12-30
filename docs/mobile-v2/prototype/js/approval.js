/*
 * Approvals: one description of a request, and answers that weigh what it does.
 *
 * People allow nearly every request they are shown, and read each a little
 * less. So the two levels do not look or feel alike:
 *   light  it can be taken back. A tap or a swipe answers; several at once may.
 *   heavy  it cannot, or it leaves this computer. What it does is spelled out,
 *          it is never answered in bulk, by a swipe or from a notification,
 *          and Allow is held down, not tapped.
 * Every place that shows a request (a card, the dock, a heads-up, the lock
 * screen) asks this file which it is.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc, DB = window.DB;
  const heavy = (p) => p?.kind === "approval" && p.level === "heavy";

  /** What the request touches, then the command itself. */
  function body(p, capped) {
    return `<ul class="facts${heavy(p) ? " heavy" : ""}">${p.facts.map((f) => `<li data-ok="${!f.warn}">${I[f.warn ? "warn" : "check"]}<span>${esc(f.text)}</span></li>`).join("")}</ul>
      <div class="cmd"><header><span class="risk">${esc(p.riskLabel)}</span><span class="cwd">${esc(p.cwd)}</span></header><pre class="hscroll${capped ? " capped" : ""}" data-noswipe>${esc(p.detail)}</pre></div>`;
  }
  /** The answers. `act` names the actions that carry them out. */
  function actions(s, act) {
    const deny = `<button class="btn tonal" data-act="${act.deny}" data-id="${s.id}" data-v="deny">거부</button>`;
    return heavy(s.pending)
      ? `<div class="attn-actions">${deny}<button class="btn primary grow hold" data-hold="${act.allow}" data-id="${s.id}" data-v="allow"><i></i><span>길게 눌러 허용</span></button></div>`
      : `<div class="attn-actions">${deny}<button class="btn tonal" data-act="attnAlways" data-id="${s.id}">항상 허용</button><button class="btn primary grow" data-act="${act.allow}" data-id="${s.id}" data-v="allow">허용</button></div>`;
  }

  // ── hold to allow ───────────────────────────────────────────────
  // Native: a pointerInput that fills over HOLD ms. A keyboard or a screen
  // reader sends a click with no pointer behind it, and that answers at once.
  const HOLD = 700;
  let held = null;
  const say = (b, text) => (b.querySelector("span").textContent = text);
  function release() {
    if (!held) return;
    const { b, fill, timer } = held;
    held = null;
    clearTimeout(timer);
    fill.playbackRate = -2.5; // drains back to where it began
    fill.play();
    b.classList.remove("holding");
    say(b, "조금 더 길게 눌러 주세요");
    setTimeout(() => b.isConnected && !b.classList.contains("holding") && say(b, "길게 눌러 허용"), 1400);
  }
  document.addEventListener("pointerdown", (e) => {
    const b = e.target.closest("[data-hold]");
    if (!b || held) return;
    b.classList.add("holding");
    say(b, "계속 누르세요");
    M.haptic("select");
    const fill = b.querySelector("i").animate([{ transform: "scaleX(0)" }, { transform: "scaleX(1)" }], { duration: HOLD, easing: "linear", fill: "both" });
    const timer = setTimeout(() => { held = null; b.classList.remove("holding"); say(b, "허용함"); M.act[b.dataset.hold](b, e); }, HOLD);
    held = { b, fill, timer };
  });
  ["pointerup", "pointercancel"].forEach((n) => document.addEventListener(n, release));
  document.addEventListener("click", (e) => { const b = e.target.closest("[data-hold]"); if (b && e.detail === 0) M.act[b.dataset.hold](b, e); });
  document.addEventListener("contextmenu", (e) => { if (e.target.closest("[data-hold]")) e.preventDefault(); });

  // ── rules: the way to be asked less ─────────────────────────────
  // A light request allowed many times over is offered as a rule, once it
  // has just been allowed again. The offer is a card in Now, never a dialog.
  M.state.offer = null;
  M.on("sessions", (why) => { if (why?.reason === "undo") M.state.offer = null; });
  const offerFor = (s, p, verdict) => { if (verdict === "allow" && p.kind === "approval" && !heavy(p) && p.streak >= 5 && !DB.rules.some((r) => r.text === p.rule)) M.state.offer = { rule: p.rule, streak: p.streak + 1, project: M.projectOf(s).id }; };
  const offerCard = () => {
    const o = M.state.offer;
    return o ? `<aside class="offer" data-key="offer"><p><b>${esc(o.rule)}</b> ${o.streak}번 연속 허용했어요. ${esc(M.project(o.project).name)}에서는 묻지 않을까요?</p>
      <div class="attn-actions"><button class="btn tonal sm" data-act="offerNo">계속 묻기</button><button class="btn primary sm" data-act="offerYes">묻지 않기</button></div></aside>` : "";
  };
  const redraw = () => M.emit("sessions", { reason: "offer" });

  function rulesSheet() {
    M.sheet.open({
      title: "묻지 않는 규칙", sub: "여기 있는 일은 에이전트가 바로 진행해요",
      html: DB.rules.length ? `<div class="menu">${DB.rules.map((r) => `<div class="menu-item"><span class="menu-ic">${I.shieldCheck}</span><span><b>${esc(r.text)}</b><small>${esc(r.scope)} · 이번 주 ${r.used}번</small></span><button class="link-btn" data-act="ruleDrop" data-id="${r.id}">다시 묻기</button></div>`).join("")}</div><p class="hint">되돌릴 수 없거나 컴퓨터 밖으로 나가는 일은 규칙으로 만들 수 없어요.</p>` : M.emptyState("shield", "규칙이 없어요", "모든 요청을 물어봅니다."),
    });
  }
  Object.assign(M.act, {
    offerNo: () => { M.state.offer = null; redraw(); },
    offerYes: () => {
      const o = M.state.offer, rule = { id: "r" + Date.now(), text: o.rule, scope: M.project(o.project).name, used: 0 };
      M.state.offer = null;
      DB.rules.unshift(rule);
      M.haptic("confirm");
      redraw();
      M.toast(`${o.rule} · 이제 묻지 않아요`, { icon: "shieldCheck", action: "실행 취소", onAction: () => { DB.rules.splice(DB.rules.indexOf(rule), 1); redraw(); } });
    },
    rules: rulesSheet,
    ruleDrop: (t) => { DB.rules = DB.rules.filter((r) => r.id !== t.dataset.id); M.collapse(t.closest(".menu-item"), () => { M.sheet.close(); redraw(); M.toast("다시 물어볼게요", { icon: "shield" }); }); },
    approvalLog: () => M.sheet.open({
      title: "승인 기록", sub: "무엇을, 어디서 답했는지", full: true,
      html: `<div class="menu">${DB.answers.map((a) => `<div class="menu-item log" data-v="${a.verdict}"><span class="menu-ic">${I[a.verdict === "deny" ? "x" : "check"]}</span><span><b>${esc(a.text)}</b><small>${esc(a.session)} · ${esc(a.by)}</small></span><time>${esc(a.time)}</time></div>`).join("")}</div>`,
    }),
  });

  M.approval = { heavy, body, actions, offerFor, offerCard };
})();

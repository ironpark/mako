/*
 * A session: Chat, Terminal and Changes side by side under one switch.
 *
 * What v1 put at the top of the screen (the approval, eight status strips)
 * is at the bottom here, in a dock over the composer where the thumb is.
 * Reviewing what the agent changed is one swipe away, not three menus deep.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc, DB = window.DB;
  M.views = {};

  // ── the dock: what the agent waits for, over the composer ───────
  function dockCard(s) {
    const p = s.pending;
    if (M.lost(s)) return `<article class="dock-card dock-lost">${I.wifi}<p><b>${esc(M.node(s.node).name)}에 닿지 않아요</b>마지막으로 본 내용이에요. 작업은 그 컴퓨터에서 계속되고, 다시 닿으면 이어서 보여요.</p><button class="btn tonal sm" data-act="nodeSheet" data-node="${s.node}">연결 보기</button></article>`;
    if (!p) return "";
    const st = M.STATUS[s.status];
    const head = `<header class="dock-head"><span class="attn-kind" data-tone="${st.tone}">${st.label}<time>${esc(s.waitingSince || "")}</time></span><b class="dock-title">${esc(p.title)}</b></header>`;
    if (p.kind === "approval") {
      if (M.approval.heavy(p)) return `<article class="dock-card" data-id="${s.id}" data-tone="needs">${head}${M.approval.body(p, true)}${M.approval.actions(s, { allow: "dockAnswer", deny: "dockAnswer" })}</article>`;
      return `<article class="dock-card swipe" data-id="${s.id}" data-kind="approval" data-tone="needs">
        <div class="swipe-under"><span class="su-allow">${I.check}<b>허용</b></span><span class="su-deny"><b>거부</b>${I.x}</span></div>
        <div class="swipe-face">${head}${M.approval.body(p, true)}${M.approval.actions(s, { allow: "dockAnswer", deny: "dockAnswer" })}</div></article>`;
    }
    if (p.kind === "question") {
      return `<article class="dock-card" data-id="${s.id}" data-tone="needs">${head}
        <div class="choices">${p.options.map((o) => `<button class="choice" data-act="dockAnswer" data-v="allow" data-label="“${esc(o.label)}” 선택"><b>${esc(o.label)}</b><span>${esc(o.hint)}</span></button>`).join("")}</div>
        <p class="dock-note">아래에 직접 입력해서 답해도 돼요.</p></article>`;
    }
    if (p.kind === "plan") {
      return `<article class="dock-card" data-id="${s.id}" data-tone="needs">${head}
        <ol class="plan-steps">${p.steps.slice(0, 2).map((t) => `<li>${esc(t)}</li>`).join("")}</ol>
        <div class="attn-actions"><button class="btn tonal" data-act="dockAnswer" data-v="revise">수정</button><button class="btn tonal" data-act="planSheet" data-id="${s.id}">전체</button><button class="btn primary grow" data-act="dockAnswer" data-v="accept">수락</button></div></article>`;
    }
    return `<article class="dock-card" data-id="${s.id}" data-tone="error">${head}<p class="attn-why">${esc(p.detail)}</p>
      <div class="cmd slim"><pre>${esc(p.command)}</pre><button class="mini-btn" data-act="copy" data-text="${esc(p.command)}" aria-label="복사">${I.copy}</button></div>
      <div class="attn-actions"><button class="btn primary grow" data-act="sessionView" data-view="terminal">터미널에서 로그인</button></div></article>`;
  }

  // ── what the next message runs with: it sits in the composer ────
  function ctxBar(s) {
    return `${s.mode ? `<button data-act="modeSheet" data-id="${s.id}">${esc(s.mode)}</button>` : ""}
      <button data-act="modelSheet" data-id="${s.id}">${esc(s.model)}${s.effort ? ` ${esc(s.effort)}` : ""}</button>
      ${s.ctx ? `<button class="ctx-ring${s.ctx > 85 ? " warn" : ""}" data-act="soon" data-msg="컨텍스트 ${s.ctx}% 사용 · ${esc(s.cost || "$0.42")}" aria-label="컨텍스트 ${s.ctx}%"><svg class="ring" viewBox="0 0 20 20" style="--v:${s.ctx}"><circle cx="10" cy="10" r="8"/><circle class="val" cx="10" cy="10" r="8" pathLength="100"/></svg></button>` : ""}`;
  }
  const subtitle = (s) => { const st = M.lost(s) ? { tone: "idle", label: "끊김" } : M.STATUS[s.status]; return `<span data-tone="${st.tone}">${st.label}</span> · ${esc(M.folderIn(M.projectOf(s), M.root(s.root)))} · ${M.nodeName(M.node(s.node))}`; };

  // ── terminal ────────────────────────────────────────────────────
  function termMarkup() {
    const keys1 = [["esc", "esc"], ["tab", "⇥"], ["ctrl", "ctrl", "mod"], ["alt", "alt", "mod"], ["shift", "⇧", "mod"]];
    const sym = ["~", "/", "-", "|", "$", "^C", "^D", "^R", "*", "&", ";", ":", "_"];
    return `<div class="term-wrap">
        <div class="term-info"><span>120×36, 데스크톱 크기</span><button class="chip sm" data-act="termFit">화면에 맞추기</button></div>
        <div class="term scroll" id="termScreen" data-noswipe><pre id="termPre">${DB.terminal.map(([c, t]) => `<span class="${c}">${esc(t)}</span>`).join("\n")}\n<span id="termInput">❯ </span><i class="term-cursor"></i></pre></div>
      </div>
      <div class="keybar">
        <div class="keyrow">
          ${keys1.map(([k, l, m]) => `<button class="key${m ? " mod" : ""}" data-act="termKey" data-k="${k}">${l}</button>`).join("")}
          <span class="keysep"></span>
          <button class="key fixed" data-act="soon" data-msg="클립보드를 붙여 넣어요" aria-label="붙여넣기">${I.paste}</button>
          <button class="key fixed" data-act="termKey" data-k="↑" aria-label="위">↑</button>
          <button class="key fixed accent" data-act="termKey" data-k="⏎" aria-label="엔터">⏎</button>
        </div>
        <div class="keyrow">
          <div class="keyscroll hscroll" data-noswipe>${sym.map((k) => `<button class="key" data-act="termKey" data-k="${esc(k)}">${esc(k)}</button>`).join("")}</div>
          <span class="keysep"></span>
          <button class="key fixed" data-act="termKey" data-k="←" aria-label="왼쪽">←</button>
          <button class="key fixed" data-act="termKey" data-k="↓" aria-label="아래">↓</button>
          <button class="key fixed" data-act="termKey" data-k="→" aria-label="오른쪽">→</button>
        </div>
      </div>`;
  }
  M.act.termKey = (t) => {
    const k = t.dataset.k, input = M.$("#termInput"), bar = t.closest(".keybar");
    M.haptic("tick");
    if (t.classList.contains("mod")) { t.classList.toggle("on"); return; }
    if (!input) return;
    const mods = M.$$(".key.mod.on", bar).map((b) => b.dataset.k);
    M.$$(".key.mod.on", bar).forEach((b) => b.classList.remove("on")); // one-shot, like a held key let go
    if (k === "⏎") { input.textContent = "❯ "; return; }
    if (k === "esc") { input.textContent = "❯ "; M.toast("esc를 보냈어요", { ms: 1200 }); return; }
    input.textContent += mods.length ? `^${k.toUpperCase()} ` : k.startsWith("^") ? k + " " : k === "tab" ? "  " : k;
    M.$("#termScreen").scrollTop = 1e6;
  };
  M.act.termFit = (t) => {
    const wrap = t.closest(".term-wrap");
    wrap.classList.toggle("fit");
    const fit = wrap.classList.contains("fit");
    wrap.querySelector(".term-info span").textContent = fit ? "46×32, 이 화면에 맞춤" : "120×36, 데스크톱 크기";
    t.textContent = fit ? "원래 크기로" : "화면에 맞추기";
    M.haptic("select");
  };

  // ── changes and files ───────────────────────────────────────────
  const GENERIC_DIFF = [
    { k: "ctx", n: 12, s: "internal object MakoMotion {" },
    { k: "del", n: 13, s: "    const val StandardMs = 240" },
    { k: "add", n: 13, s: "    const val StandardMs = 240   // tween" },
    { k: "add", n: 14, s: "    val Answer = spring<Float>(0.8f, 400f)" },
    { k: "ctx", n: 15, s: "    const val EmphasizedMs = 300" },
  ];
  /** `groups` are what M.changesIn gives: a folder, the branch its changes are on, and the files. */
  M.views.changes = (groups) => {
    if (!groups.length) return M.emptyState("check", "바뀐 파일이 없어요", "커밋하지 않은 변경이 생기면 여기에 보여요.");
    const edits = (DB.chats.s1 || []).filter((m) => m.t === "edit");
    const sum = (list) => `<span class="diff-stat"><b class="add">+${list.reduce((a, c) => a + c.add, 0)}</b><b class="del">−${list.reduce((a, c) => a + c.del, 0)}</b></span>`;
    const lines = (g, i) => (g.root.id === "mako" && edits[i] ? edits[i].diff : GENERIC_DIFF);
    const files = (g, first) => `<div class="chg-list">${g.list.map((c, i) => {
      const name = c.file.split("/").pop(), dir = c.file.slice(0, -name.length);
      return `<details class="chg"${first && i === 0 ? " open" : ""}><summary><i class="chg-st" data-s="${c.status}">${c.status}</i><span class="chg-name"><b>${esc(name)}</b><small>${esc(dir)}</small></span>${sum([c])}${I.chevron}</summary>
        <div class="diff hscroll commentable" data-noswipe>${lines(g, i).map((l) => `<div class="dl ${l.k}" data-act="lineComment"><i>${l.n}</i><u>${l.k === "add" ? "+" : l.k === "del" ? "−" : " "}</u><code>${M.chat.highlight(l.s)}</code></div>`).join("")}</div></details>`;
    }).join("")}</div>`;
    const all = groups.flatMap((g) => g.list), many = groups.length > 1;
    return `<div class="chg-sum"><div><b>파일 ${all.length}개</b>${sum(all)}</div><span class="chg-branch">${many ? `폴더 ${groups.length}` : `${esc(groups[0].branch)} → main`}</span></div>
      ${groups.map((g, i) => (many ? `<section class="chg-root"><header>${I.folder}<b>${esc(g.root.label)}</b><span class="chg-branch">${esc(g.branch)} → main</span>${sum(g.list)}</header>${files(g, i === 0)}</section>` : files(g, true))).join("")}
      <p class="hint pad">줄을 누르면 코멘트를 달 수 있어요. ${many ? "커밋은 폴더마다 따로 해요." : "모아서 에이전트에게 리뷰로 보냅니다."}</p>`;
  };
  const sessionChanges = (s) => (s.changes ? [{ root: M.root(s.root), branch: s.branch, list: (DB.changes[s.root] || []).slice(0, s.changes) }].filter((g) => g.list.length) : []);
  let draftComments = 0;
  M.act.lineComment = (t) => {
    if (t.nextElementSibling?.classList.contains("dl-comment")) return;
    M.haptic("select");
    const box = M.el(`<div class="dl-comment"><textarea rows="1" placeholder="이 줄에 대한 코멘트"></textarea><button class="btn primary sm" data-act="commentSave">추가</button></div>`);
    t.after(box);
    M.animate(box, [{ opacity: 0, transform: "translateY(-6px)" }, { opacity: 1, transform: "none" }], { duration: 240, easing: M.ease("--e-standard") });
    box.querySelector("textarea").focus({ preventScroll: true });
  };
  M.act.commentSave = (t) => {
    const box = t.closest(".dl-comment"), text = box.querySelector("textarea").value.trim();
    if (!text) { box.remove(); return; }
    box.outerHTML = `<div class="dl-comment saved">${I.comment}<span>${esc(text)}</span></div>`;
    draftComments++;
    M.emit("review", draftComments);
  };
  /** One folder's files; of several, the folders themselves first, each narrowing to its own. */
  M.views.files = (roots) => (roots.length > 1
    ? `<div class="file-list">${roots.map((r) => `<button class="frow root" data-scope="${r.id}"><span class="menu-ic">${I.folder}</span><span><b>${esc(r.label)}</b><small>${M.nodesOf([r]).map(M.nodeName).join(", ")}</small></span>${I.chevron}</button>`).join("")}</div>`
    : `<div class="file-list">${(DB.files[roots[0].id] || DB.files.other).map((f) => `<button class="frow" data-act="soon" data-msg="${f.dir ? "폴더를 엽니다" : "파일 미리보기를 엽니다"}"><span class="menu-ic">${I[f.dir ? "folder" : "file"]}</span><b>${esc(f.name)}</b><em>${f.dir ? `${f.children}개` : esc(f.size)}</em>${f.dir ? I.chevron : ""}</button>`).join("")}</div>`);

  // ── the page ────────────────────────────────────────────────────
  const VIEWS = ["chat", "terminal", "changes"];
  M.screens.session = {
    render({ id }) {
      const s = M.session(id);
      return `<header class="topbar">
          <button class="icon-btn" data-act="back" aria-label="뒤로">${I.back}</button>
          <button class="topbar-title as-btn" data-act="tabSwitcher" data-id="${id}">${M.avatar(s, "sm")}<div><b>${esc(s.name)}</b><small id="sessSub">${subtitle(s)}</small></div>${I.down}</button>
          <button class="icon-btn" data-act="sessionMenu" data-id="${id}" aria-label="세션 동작">${I.more}</button>
        </header>
        <div class="segbar"><div class="seg wide" data-seg id="sessSeg">
          <button class="on" data-v="chat">채팅</button><button data-v="terminal">터미널</button><button data-v="changes">변경${s.changes ? `<em>${s.changes}</em>` : ""}</button>
          <i class="seg-thumb"></i></div></div>
        <div class="pager" id="pager">
          <section class="pane pane-chat">
            <div class="scroll chat-scroll" id="chatScroll"><div class="chat-log" id="chatLog">${M.chat.conversation(id)}</div></div>
            <div class="dock" id="dock">
              <button class="jump" id="jumpBtn" data-act="chatBottom" hidden>${I.down}최신으로</button>
              <div id="dockSlot">${dockCard(s)}</div>
              <div class="slash-pop" id="slashPop" hidden></div>
              <div class="queue-bar" id="queueBar" hidden><div class="seg" data-seg id="steerSeg"><button class="on" data-v="queue">다음에 보내기</button><button data-v="steer">지금 끼어들기</button></div></div>
              <div class="composer">
                <textarea id="composerInput" rows="1" placeholder="메시지, / 명령, @ 파일" enterkeyhint="send"></textarea>
                <div class="composer-row"><button class="icon-btn" data-act="composerPlus" aria-label="첨부와 명령">${I.plus}</button>
                <div class="composer-opts" id="ctxBar">${ctxBar(s)}</div>
                <button class="send" id="sendBtn" data-act="send" data-state="mic" aria-label="보내기"><span class="s-mic">${I.mic}</span><span class="s-send">${I.send}</span><span class="s-stop">${I.stop}</span></button></div>
              </div>
            </div>
          </section>
          <section class="pane pane-term">${termMarkup()}</section>
          <section class="pane pane-changes"><div class="scroll" id="chgScroll">${M.views.changes(sessionChanges(s))}<div class="tail-space sm"></div></div>
            <div class="review-bar"><button class="btn tonal" data-act="commitSheet">커밋</button><button class="btn primary grow" data-act="sendReview" id="reviewBtn" disabled>리뷰 보내기</button></div></section>
        </div>`;
    },
    mount(page, { id, view }) {
      const s = M.session(id);
      const pager = page.querySelector("#pager"), segEl = page.querySelector("#sessSeg"), thumb = segEl.querySelector(".seg-thumb");
      const scroll = page.querySelector("#chatScroll"), log = page.querySelector("#chatLog"), input = page.querySelector("#composerInput");
      const sendBtn = page.querySelector("#sendBtn"), jump = page.querySelector("#jumpBtn"), queueBar = page.querySelector("#queueBar"), slashPop = page.querySelector("#slashPop");
      const offs = [];

      // seen: opening a finished session clears its mark
      if (s.status === "unread") { s.status = "idle"; setTimeout(() => M.emit("sessions", { id, reason: "seen" }), 500); }

      // pager ↔ switch
      const seg = M.bindSeg(segEl, (v) => pager.scrollTo({ left: VIEWS.indexOf(v) * pager.clientWidth, behavior: M.reduced() ? "auto" : "smooth" }));
      const btns = [...segEl.querySelectorAll("button")];
      pager.addEventListener("scroll", () => {
        const f = pager.scrollLeft / pager.clientWidth;
        const i = M.clamp(Math.round(f), 0, VIEWS.length - 1);
        thumb.style.transition = "none";
        thumb.style.transform = `translateX(${btns[0].offsetLeft + f * btns[0].offsetWidth}px)`;
        btns.forEach((b, k) => b.classList.toggle("on", k === i));
      }, { passive: true });
      const go = (v, smooth = true) => pager.scrollTo({ left: VIEWS.indexOf(v) * pager.clientWidth, behavior: smooth && !M.reduced() ? "smooth" : "auto" });
      page._go = go;
      if (view && view !== "chat") requestAnimationFrame(() => { go(view, false); seg.set(view); });

      // chat: stay at the foot unless the reader has scrolled up
      const atFoot = () => scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 80;
      const toFoot = (smooth) => scroll.scrollTo({ top: scroll.scrollHeight, behavior: smooth && !M.reduced() ? "smooth" : "auto" });
      page._toFoot = toFoot;
      requestAnimationFrame(() => toFoot(false));
      scroll.addEventListener("scroll", () => { jump.hidden = atFoot(); }, { passive: true });

      const syncSend = () => {
        const has = input.value.trim().length > 0, busy = M.cat(s) === "working";
        sendBtn.dataset.state = has ? "send" : busy ? "stop" : "mic";
        sendBtn.setAttribute("aria-label", has ? "보내기" : busy ? "중단" : "음성 입력");
        queueBar.hidden = !(has && busy);
      };
      const syncSlash = () => {
        const m = input.value.match(/^(\/{1,2}\w*)$/);
        if (!m) { slashPop.hidden = true; return; }
        const list = DB.slashCommands.filter((c) => c.cmd.startsWith(m[1]));
        slashPop.hidden = !list.length;
        slashPop.innerHTML = list.map((c) => `<button data-act="slashPick" data-cmd="${c.cmd}"><b>${c.cmd}</b><span>${esc(c.desc)}</span></button>`).join("");
      };
      input.addEventListener("input", () => { input.style.height = "auto"; input.style.height = Math.min(input.scrollHeight, 132) + "px"; syncSend(); syncSlash(); });
      input.addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); sendBtn.click(); } });
      page._sync = () => { syncSend(); syncSlash(); };
      syncSend();

      const bindDock = () => {
        const card = page.querySelector(".dock-card.swipe");
        if (card) M.bindSwipe(card, { onRight: () => M.answer(id, "allow"), onLeft: () => M.answer(id, "deny") });
      };
      bindDock();

      offs.push(M.on("sessions", (why) => {
        if (why?.id && why.id !== id) return;
        const slot = page.querySelector("#dockSlot");
        const had = !!slot.firstElementChild;
        slot.innerHTML = dockCard(s);
        if (slot.firstElementChild && !had) M.animate(slot.firstElementChild, [{ opacity: 0, transform: "translateY(24px) scale(.97)" }, { opacity: 1, transform: "none" }], { duration: 520, easing: M.ease("--spring-bouncy") });
        bindDock();
        page.querySelector("#ctxBar").innerHTML = ctxBar(s);
        page.querySelector("#sessSub").innerHTML = subtitle(s);
        const stick = atFoot();
        log.innerHTML = M.chat.conversation(id);
        if (stick) toFoot(false);
        syncSend();
        const av = page.querySelector(".topbar .avatar");
        if (av) av.outerHTML = M.avatar(s, "sm");
      }));
      // a block arrives, or the last one grows
      offs.push(M.on("chat", (ev) => {
        if (ev.id !== id) return;
        const stick = atFoot();
        if (ev.kind === "append") {
          const el = M.el(M.chat.block(ev.msg, id, true));
          if (!el) return;
          log.append(el);
          M.animate(el, [{ opacity: 0, transform: "translateY(10px)" }, { opacity: 1, transform: "none" }], { duration: 280, easing: M.ease("--e-out") });
        } else if (ev.kind === "replaceLast") {
          const el = M.el(M.chat.block(ev.msg, id, true));
          if (el && log.lastElementChild) log.lastElementChild.replaceWith(el);
        }
        if (stick) toFoot(false); else jump.hidden = false;
      }));
      offs.push(M.on("review", (n) => { const b = page.querySelector("#reviewBtn"); b.disabled = !n; b.textContent = n ? `코멘트 ${n}개 보내기` : "리뷰 보내기"; }));
      return () => offs.forEach((f) => f());
    },
  };

  const topSession = () => { const t = M.nav.top(); return t?.name === "session" ? t : null; };
  Object.assign(M.act, {
    sessionView: (t) => topSession()?.el._go(t.dataset.view),
    chatBottom: () => topSession()?.el._toFoot(true),
    dockAnswer: (t) => {
      const top = topSession(); if (!top) return;
      const card = t.closest(".dock-card");
      M.animate(card, [{ opacity: 1, transform: "none" }, { opacity: 0, transform: "translateY(16px) scale(.97)" }], { duration: 200, easing: M.ease("--e-in"), fill: "forwards" })
        .finished.then(() => M.answer(top.params.id, t.dataset.v, { label: t.dataset.label }), () => {});
    },
    slashPick: (t) => {
      const top = topSession(); if (!top) return;
      const input = top.el.querySelector("#composerInput");
      input.value = t.dataset.cmd + " ";
      input.focus({ preventScroll: true });
      top.el._sync();
    },
    send: (t) => {
      const top = topSession(); if (!top) return;
      const id = top.params.id, s = M.session(id), input = top.el.querySelector("#composerInput");
      const text = input.value.trim(), state = t.dataset.state;
      if (state === "stop") { M.sim.interrupt(id); M.haptic("reject"); return; }
      if (state === "mic") return listen(top.el, input);
      if (M.lost(s)) return M.toast(`${M.node(s.node).name}에 다시 닿으면 보낼 수 있어요. 쓴 글은 그대로 둘게요`, { icon: "wifi" });
      const steer = top.el.querySelector("#steerSeg .on")?.dataset.v === "steer";
      const busy = M.cat(s) === "working";
      input.value = ""; input.style.height = "auto";
      const log = (DB.chats[id] = DB.chats[id] || [...DB.chats.generic]);
      const msg = { t: "user", text, time: busy && !steer ? "대기 중 · 다음 턴에 전송" : "방금" };
      log.push(msg);
      M.emit("chat", { id, kind: "append", msg });
      M.haptic("confirm");
      top.el._toFoot(true);
      top.el._sync();
      if (s.pending) M.answer(id, "allow", { label: "직접 답함", silent: true });
      if (!busy || steer) M.sim.reply(id, text);
    },
    composerPlus: () => {
      const item = (ic, title, sub, act = "soon") => `<button class="grid-item" data-act="${act}"><span class="menu-ic">${I[ic]}</span><b>${title}</b><small>${sub}</small></button>`;
      M.sheet.open({
        title: "추가", html: `<div class="grid-menu">${item("image", "사진", "갤러리·카메라")}${item("file", "파일", "이 휴대폰에서")}${item("at", "@ 파일", "프로젝트에서 참조", "insertAt")}${item("slash", "/ 명령", "슬래시 명령", "insertSlash")}${item("sparkle", "// 메타", "저장한 프롬프트", "insertMeta")}${item("side", "곁질문", "기록에 남기지 않기")}</div>`,
      });
    },
    insertSlash: () => insert("/"), insertMeta: () => insert("//"), insertAt: () => insert("@ui/"),
    tabSwitcher: (t) => openTabs(t.dataset.id),
    switchTo: (t) => { M.sheet.close(); setTimeout(() => replaceSession(t.dataset.id), 120); },
    commitSheet: () => M.sheet.open({
      title: "커밋", sub: (() => { const s = M.session(topSession().params.id); return `${M.folderIn(M.projectOf(s), M.root(s.root))} · ${s.branch} · 파일 ${s.changes}개`; })(),
      html: `<div class="field"><label>메시지</label><textarea rows="3">feat(android): dock approvals over the composer</textarea></div>
        <div class="toggle-row"><span><b>커밋 후 푸시</b><small>origin/mobile-v2</small></span><button class="switch on" data-act="toggle" role="switch" aria-checked="true"><i></i></button></div>
        <div class="sheet-actions"><button class="btn tonal" data-act="soon" data-msg="에이전트가 메시지를 다시 씁니다">메시지 제안</button><button class="btn primary grow" data-act="commitDo">커밋</button></div>`,
    }),
    commitDo: () => { M.sheet.close(); M.toast("커밋하고 푸시했어요 · 3f9a2c1", { icon: "check", tone: "working" }); },
    sendReview: () => { draftComments = 0; M.emit("review", 0); M.$$(".dl-comment.saved").forEach((c) => c.classList.add("sent")); M.toast("리뷰를 에이전트에게 보냈어요", { icon: "send", tone: "working" }); topSession()?.el._go("chat"); },
    toggle: (t) => { const on = t.classList.toggle("on"); t.setAttribute("aria-checked", on); M.haptic("select"); },
  });
  function insert(text) {
    M.sheet.close();
    const top = topSession(); if (!top) return;
    const input = top.el.querySelector("#composerInput");
    input.value = text;
    setTimeout(() => { input.focus({ preventScroll: true }); top.el._sync(); }, 300);
  }

  /** Voice: hold the phone, say it. Stands for the system recogniser. */
  function listen(page, input) {
    const composer = page.querySelector(".composer");
    if (composer.classList.contains("listening")) return;
    composer.classList.add("listening");
    const wave = M.el(`<div class="wave">${Array.from({ length: 22 }, (_, i) => `<i style="--i:${i}"></i>`).join("")}<span>듣는 중…</span></div>`);
    composer.append(wave);
    M.haptic("select");
    const said = "테스트도 같이 돌려서 결과 알려줘";
    setTimeout(() => {
      composer.classList.remove("listening");
      wave.remove();
      let i = 0;
      const type = () => { input.value = said.slice(0, ++i); if (i < said.length) setTimeout(type, 22); else page._sync(); };
      type();
    }, 1700);
  }

  // ── the session's other tabs ────────────────────────────────────
  function openTabs(id) {
    const cur = M.session(id), p = M.projectOf(cur), many = M.merged(p);
    const list = M.projectSessions(p.id).sort((a, b) => (b.root === cur.root) - (a.root === cur.root)); // its own folder first
    M.sheet.open({
      title: `${p.name}의 탭`, sub: `세션 ${list.length}개${many ? ` · 폴더 ${p.roots.length}개` : ""}`, cls: "tabs-sheet",
      html: `<div class="tab-cards hscroll" data-noswipe>${list.map((s) => {
        const st = M.STATUS[s.status];
        return `<button class="tab-card${s.id === id ? " cur" : ""}" data-act="switchTo" data-id="${s.id}" data-tone="${st.tone}">
          <span class="tab-card-head">${M.avatar(s, "sm")}<b>${esc(s.name)}</b></span>
          <span class="tab-card-body">${esc(s.pending?.title || s.last)}</span>
          <span class="tab-card-foot">${M.statusChip(s)}<em>${many ? `${esc(M.root(s.root).label)} · ` : ""}${M.nodeName(M.node(s.node))}</em></span></button>`;
      }).join("")}<button class="tab-card new" data-act="newSession" data-root="${cur.root}" data-node="${cur.node}">${I.plus}<b>새 세션</b></button></div>`,
      // centre the current tab by scrolling its own row only (scrollIntoView would move every ancestor)
      onMount: (sheet) => { const c = sheet.querySelector(".tab-card.cur"), row = c?.parentElement; if (c) requestAnimationFrame(() => (row.scrollLeft = c.offsetLeft - (row.clientWidth - c.offsetWidth) / 2)); },
    });
  }
  function replaceSession(id) {
    const top = topSession();
    if (!top || top.params.id === id) return;
    top.cleanup?.();
    top.params = { id };
    const edge = '<div class="edge-zone" aria-hidden="true"></div>';
    M.animate(top.el, [{ opacity: 1 }, { opacity: 0 }], { duration: 120, fill: "forwards" }).finished.then(() => {
      // keep the page element (and its back gesture); swap what it holds
      const zone = top.el.querySelector(".edge-zone");
      top.el.innerHTML = M.screens.session.render({ id });
      top.el.append(zone || M.el(edge));
      top.cleanup = M.screens.session.mount(top.el, { id });
      M.animate(top.el, [{ opacity: 0, transform: "scale(.985)" }, { opacity: 1, transform: "none" }], { duration: 260, easing: M.ease("--e-out"), fill: "forwards" });
    }, () => {});
  }

  // ── the session menu: 17 items in v1's dropdown, grouped here ───
  M.openSessionMenu = (id, fromList) => {
    const s = M.session(id), st = M.STATUS[s.status];
    const q = (ic, label, act, danger) => `<button class="quick${danger ? " danger" : ""}" data-act="${act}" data-id="${id}"><span>${I[ic]}</span>${label}</button>`;
    const it = (ic, title, sub, act = "soon") => `<button class="menu-item" data-act="${act}" data-id="${id}"><span class="menu-ic">${I[ic]}</span><span><b>${title}</b>${sub ? `<small>${sub}</small>` : ""}</span>${I.chevron}</button>`;
    M.sheet.open({
      cls: "session-menu",
      html: `<div class="menu-id">${M.avatar(s)}<div><b>${esc(s.name)}</b>${M.metaLine(s)}</div>${M.statusChip(s)}</div>
        <div class="quick-row">${q("pin", s.pinned ? "고정 해제" : "고정", "smPin")}${q("edit", "이름 변경", "smRename")}${s.status === "asleep" ? q("play", "깨우기", "smWake") : q("sleep", "잠재우기", "smSleep")}${q("stop", "중지", "smStop", true)}</div>
        ${fromList ? `<div class="menu">${it("chat", "세션 열기", "", "openSession")}</div>` : ""}
        <p class="label">대화</p><div class="menu">${it("side", "곁질문", "기록에 남기지 않고 묻기 · /btw")}${it("swap", "에이전트 전환", "맥락을 넘겨 다른 에이전트로")}${it("fork", "대화 포크", "여기서 갈라 새 세션으로")}${it("rewind", "되감기", "대화·코드를 이전 턴으로")}${it("target", "목표", s.goal ? esc(s.goal) : "아직 없음", "goalSheet")}</div>
        <p class="label">프로젝트</p><div class="menu">${it("folder", "프로젝트 파일", "", "smFiles")}${it("agents", "프로젝트 에이전트", "팀과 주고받은 메시지")}${it("cpu", "프로세스", "3개 실행 중 · CPU 41%")}${it("port", "열린 포트", ":4300, :5173")}</div>
        <p class="label">세션</p><div class="menu"><button class="menu-item" data-act="nodeSheet" data-node="${s.node}"><span class="menu-ic">${I.via}</span><span><b>연결 경로</b><small>${esc(M.node(s.node).name)} · ${esc(M.routeText(M.node(s.node)))}</small></span>${I.chevron}</button>${it("worktree", "워크트리로 이동", s.worktree ? "이미 워크트리에 있어요" : "변경을 격리된 작업 공간으로")}${it("expand", "터미널을 이 화면에 맞추기", "", "smFit")}</div>`,
    });
  };
  const sm = (fn) => (t) => { M.sheet.close(); fn(M.session(t.dataset.id)); };
  Object.assign(M.act, {
    smPin: sm((s) => { s.pinned = !s.pinned; M.toast(s.pinned ? "고정했어요" : "고정을 풀었어요", { icon: "pin" }); }),
    smRename: sm((s) => M.sheet.open({ title: "이름 변경", html: `<div class="field"><input id="renameInput" value="${esc(s.name)}"></div><div class="sheet-actions"><button class="btn primary grow" data-act="renameDo" data-id="${s.id}">저장</button></div>`, onMount: (el) => setTimeout(() => { const i = el.querySelector("input"); i.focus({ preventScroll: true }); i.setSelectionRange(0, i.value.length); }, 380) })),
    renameDo: (t) => { const s = M.session(t.dataset.id), v = M.$("#renameInput").value.trim(); if (v) s.name = v; M.sheet.close(); M.emit("sessions", { id: s.id }); const top = topSession(); if (top?.params.id === s.id) top.el.querySelector(".topbar-title b").textContent = s.name; },
    smSleep: sm((s) => { s.status = "asleep"; s.pending = null; M.emit("sessions", { id: s.id }); M.toast("잠재웠어요. 열면 다시 깨어납니다", { icon: "sleep" }); }),
    smWake: sm((s) => { s.status = "idle"; M.emit("sessions", { id: s.id }); M.toast("깨웠어요", { icon: "play" }); }),
    smStop: sm((s) => M.sheet.open({
      title: "세션을 중지할까요?", sub: `${M.node(s.node).name}에서 에이전트를 끝냅니다`,
      html: `<p class="sheet-text">대화 기록은 남고, 나중에 다시 이어서 시작할 수 있어요. ${s.changes ? `커밋하지 않은 변경 ${s.changes}개는 그대로 둡니다.` : ""}</p><div class="sheet-actions"><button class="btn tonal grow" data-act="sheetClose">취소</button><button class="btn danger grow" data-act="stopDo" data-id="${s.id}">중지</button></div>`,
    })),
    stopDo: (t) => { const s = M.session(t.dataset.id); s.status = "ended"; s.pending = null; s.last = "중지됨"; M.sheet.close(); M.emit("sessions", { id: s.id }); M.toast("세션을 중지했어요", { icon: "stop", tone: "error" }); },
    smFiles: sm((s) => M.sheet.open({ title: "프로젝트 파일", sub: M.folderIn(M.projectOf(s), M.root(s.root)), full: true, html: M.views.files([M.root(s.root)]) })),
    smFit: sm(() => { const top = topSession(); if (top) { top.el._go("terminal"); setTimeout(() => top.el.querySelector('[data-act="termFit"]')?.click(), 420); } }),
    goalSheet: (t) => {
      const s = M.session(t.dataset.id);
      M.sheet.closeAll();
      M.sheet.open({ title: "목표", sub: "에이전트가 끝낼 때까지 이 목표를 붙들어요", html: `<div class="field"><textarea rows="3">${esc(s.goal || "")}</textarea></div><div class="sheet-actions"><button class="btn tonal" data-act="sheetClose">일시정지</button><button class="btn tonal" data-act="sheetClose">지우기</button><button class="btn primary grow" data-act="sheetClose">저장</button></div>` });
    },
    modeSheet: (t) => pickSheet(t.dataset.id, "권한 모드", "mode", [["묻고 실행", "편집과 명령마다 물어봐요"], ["편집 수락", "파일 편집은 묻지 않아요"], ["계획", "먼저 계획을 세우고 검토받아요"], ["자동", "안전하다고 판단하면 스스로 진행해요"]]),
    modelSheet: (t) => pickSheet(t.dataset.id, "모델", "model", [["Opus", "가장 깊게 생각해요"], ["Sonnet", "빠르고 균형 잡힌"], ["Haiku", "가장 빠른"]]),
    pick: (t) => { const s = M.session(t.dataset.id); s[t.dataset.field] = t.dataset.value; M.sheet.close(); M.emit("sessions", { id: s.id }); },
  });
  function pickSheet(id, title, field, options) {
    const s = M.session(id);
    M.sheet.open({ title, html: `<div class="menu">${options.map(([v, d]) => `<button class="menu-item${s[field] === v ? " on" : ""}" data-act="pick" data-id="${id}" data-field="${field}" data-value="${v}"><span><b>${v}</b><small>${d}</small></span>${s[field] === v ? I.check : ""}</button>`).join("")}</div>` });
  }

  // ── new session ─────────────────────────────────────────────────
  // What to do comes first. Where, who and how are already decided, said in
  // one sentence; any word of it can be pressed to decide otherwise.
  const MODES = { ask: ["묻고 실행", "편집과 명령은 물어보고"], edit: ["편집 수락", "편집은 묻지 않고"], plan: ["계획", "먼저 계획을 세우고"], auto: ["자동", "알아서 판단하며"] };
  const MODELS = { claude: ["Opus", "Sonnet", "Haiku"], codex: ["gpt-5.2-codex"], agy: ["Gemini 3"], opencode: ["Qwen3-Coder"] };
  M.act.newSession = (t) => {
    M.sheet.closeAll();
    const on = (r, node) => !!(r.at[node] && M.route(M.node(node))); // the folder is there, and it can be reached
    const home = (r) => DB.nodes.find((n) => on(r, n.id))?.id;
    const pick = { node: t.dataset.node || "ultra", agent: "claude", model: "Opus", mode: "edit", tree: "new" };
    const asked = t.dataset.root ? [M.root(t.dataset.root)] : t.dataset.project ? M.project(t.dataset.project).roots : null;
    const from = asked || DB.projects.filter((p) => p.space === M.state.space).flatMap((p) => p.roots);
    pick.root = (from.find((r) => on(r, pick.node)) || from.find(home) || from[0]).id;
    pick.node = on(M.root(pick.root), pick.node) ? pick.node : home(M.root(pick.root)) || pick.node;
    let open = null;
    const opt = (k, v, title, sub, icon, off) => `<button class="menu-item${pick[k] === v ? " on" : ""}" data-k="${k}" data-v="${v}" ${off ? "disabled" : ""}>${icon}<span><b>${esc(title)}</b>${sub ? `<small>${esc(sub)}</small>` : ""}</span>${pick[k] === v ? I.check : ""}</button>`;
    const ic = (name) => `<span class="menu-ic">${I[name]}</span>`;
    const OPTIONS = {
      node: () => DB.nodes.map((n) => opt("node", n.id, n.name, M.routeText(n), `<span class="menu-ic">${M.nodeIcon(n)}</span>`, !M.route(n))).join(""),
      // a project of several folders is opened out: the agent starts in one of them
      root: () => DB.projects.flatMap((p) => p.roots.map((r) => {
        const here = on(r, pick.node), to = home(r);
        return opt("root", r.id, M.folderIn(p, r), here ? r.at[pick.node] : to ? `${M.node(pick.node).name}에는 없어요 · ${M.node(to).name}에서 시작` : "닿는 컴퓨터에 없어요", M.projectTile(M.merged(p) ? { ...p, color: r.color, glyph: r.label[0].toUpperCase(), roots: [r] } : p, "sm"), !to);
      })).join("") + `<button class="menu-item" data-act="soon" data-msg="컴퓨터의 폴더를 고릅니다">${ic("folder")}<span><b>다른 폴더…</b></span></button>`,
      agent: () => Object.keys(MODELS).map((k) => { const g = window.AgentGlyphs[k]; return opt("agent", k, g.name, MODELS[k].join(", "), `<span class="avatar sm" data-cat="rest" style="--agent:${g.color}">${g.svg}</span>`); }).join(""),
      model: () => MODELS[pick.agent].map((m) => opt("model", m, m, "", "")).join(""),
      mode: () => Object.entries(MODES).map(([k, [name, say]]) => opt("mode", k, name, `${say} 진행해요`, "")).join(""),
      tree: () => opt("tree", "new", "새 워크트리", "가지를 쳐서 변경을 격리해요", ic("worktree")) + opt("tree", "here", "지금 브랜치", `${M.root(pick.root).branch}에서 바로`, ic("branch")),
    };
    // a word keeps the particle that follows it on its own line
    const word = (k, text, tail = "") => `<span class="nb"><button class="word${open === k ? " on" : ""}" data-word="${k}" aria-expanded="${open === k}">${esc(text)}</button>${tail}</span>`;
    const pickProject = () => DB.projects.find((p) => p.roots.some((r) => r.id === pick.root));
    /** What the agent is given besides the folder it starts in. */
    const also = () => { const p = pickProject(), rest = p.giveDirs ? p.roots.filter((r) => r.id !== pick.root && r.at[pick.node]) : []; return rest.length ? `${rest.map((r) => r.label).join(", ")} 폴더도 함께 열어 줘요.` : ""; };
    const sentence = () => `${word("node", M.node(pick.node).name, "의")} ${word("root", M.folderIn(pickProject(), M.root(pick.root)), "에서")} ${word("agent", window.AgentGlyphs[pick.agent].name)} ${word("model", pick.model, "에게,")} ${word("mode", MODES[pick.mode][1])} ${word("tree", pick.tree === "new" ? "새 워크트리" : "지금 브랜치", "에서")} 맡겨요.`;
    M.sheet.open({
      title: "새 세션", cls: "new-sheet",
      html: `<div class="field prompt"><textarea id="newPrompt" rows="3" placeholder="무엇을 할까요?" aria-label="할 일"></textarea>
          <div class="prompt-tools"><button class="icon-btn" data-act="soon" aria-label="첨부">${I.attach}</button><button class="icon-btn" data-act="soon" aria-label="파일 참조">${I.at}</button><span class="grow"></span><button class="icon-btn tonal" data-act="soon" data-msg="음성으로 입력합니다" aria-label="음성 입력">${I.mic}</button></div></div>
        <div class="fold-box open" id="nsIdeas"><div class="ideas">${DB.ideas.map((x) => `<button data-idea="${esc(x.text)}">${I[x.icon]}<span>${esc(x.text)}</span></button>`).join("")}</div></div>
        <p class="sentence" id="nsSentence">${sentence()}</p><p class="hint also" id="nsAlso">${esc(also())}</p>
        <div class="fold-box" id="nsFold"><div id="nsOptions"></div></div>
        <div class="sheet-cta"><button class="btn primary big grow" id="nsStart">빈 세션으로 시작</button></div>`,
      onMount: (sheet) => {
        const $ = (s) => sheet.querySelector(s), text = $("#newPrompt"), box = $("#nsFold");
        const draw = () => { $("#nsSentence").innerHTML = sentence(); $("#nsAlso").textContent = also(); box.classList.toggle("open", !!open); if (open) $("#nsOptions").innerHTML = `<div class="menu">${OPTIONS[open]()}</div>`; };
        const typed = () => { const has = !!text.value.trim(); $("#nsIdeas").classList.toggle("open", !has); $("#nsStart").textContent = has ? "시작" : "빈 세션으로 시작"; };
        text.addEventListener("input", typed);
        sheet.addEventListener("click", (e) => {
          const w = e.target.closest("[data-word]"), o = e.target.closest("[data-k]"), idea = e.target.closest("[data-idea]");
          if (idea) { text.value = idea.dataset.idea; typed(); M.haptic("select"); return; }
          if (w) { open = open === w.dataset.word ? null : w.dataset.word; M.haptic("select"); draw(); if (open) $(".sheet-body").scrollTo({ top: $("#nsSentence").offsetTop - 4, behavior: M.reduced() ? "auto" : "smooth" }); return; }
          if (!o || o.disabled) return;
          pick[o.dataset.k] = o.dataset.v;
          // keep what was just chosen, and move the other to fit it: the same project's folder first
          if (o.dataset.k === "root" && !on(M.root(pick.root), pick.node)) pick.node = home(M.root(pick.root));
          if (o.dataset.k === "node" && !on(M.root(pick.root), pick.node)) pick.root = [...pickProject().roots, ...DB.projects.flatMap((p) => p.roots)].find((r) => on(r, pick.node)).id;
          if (o.dataset.k === "agent") pick.model = MODELS[pick.agent][0];
          open = null;
          M.haptic("select");
          draw();
          const b = $(`[data-word="${o.dataset.k}"]`);
          M.animate(b, [{ transform: "scale(1.08)" }, { transform: "none" }], { duration: 420, easing: M.ease("--spring-bouncy") });
        });
        $("#nsStart").onclick = () => {
          const said = text.value.trim(), id = "n" + Date.now(), tree = pick.tree === "new", branch = tree ? "wt/" + id.slice(-4) : M.root(pick.root).branch;
          DB.sessions.unshift({ id, root: pick.root, node: pick.node, agent: pick.agent, model: pick.model, effort: "medium", mode: MODES[pick.mode][0], name: said ? said.slice(0, 22) : "새 세션", status: said ? "working" : "idle", branch, worktree: tree, activity: { tool: "시작", arg: "준비 중" }, progress: said ? { done: 0, total: 3, mins: 6 } : null, last: said || "무엇이든 물어보세요.", time: "방금", ctx: 1, changes: 0 });
          DB.chats[id] = said ? [{ t: "user", text: said, time: "방금" }] : [{ t: "note", text: `새 세션이 시작됐어요 · ${branch}` }];
          M.sheet.close();
          M.haptic("confirm");
          M.emit("sessions", { id, reason: "created" });
          setTimeout(() => { M.nav.push("session", { id }); if (said) M.sim.reply(id, said); }, 200);
        };
      },
    });
  };
})();

/*
 * The simulation: what makes the prototype's world move.
 *
 * Working sessions change what they do and how far they are; one of them
 * asks for an approval after a while; a reply streams in when a message is
 * sent. A port deletes this file and feeds the same events from the mesh.
 *
 *   "tick"      a working session's activity or progress changed
 *   "sessions"  a session changed status (lists redraw)
 *   "chat"      a block was added to, or grew in, a conversation
 */
(function () {
  const M = window.M, DB = window.DB;
  const ACTIVITY = {
    s1: [["Edit", "ui/SwipeToAnswer.kt"], ["Bash", "./gradlew :app:testDebugUnitTest"], ["Read", "ui/Motion.kt"], ["Edit", "ui/ApprovalDock.kt"], ["Grep", "HapticFeedback"]],
    s6: [["Bash", "pnpm test --filter webhook"], ["Read", "webhook/dispatcher.test.ts"], ["Edit", "webhook/retry.ts"], ["Bash", "git bisect good"]],
    s11: [["압축", "컨텍스트 정리 중"], ["Read", "migrations/0042_split_orders.sql"], ["Bash", "atlas schema diff --env staging"]],
  };
  const GENERIC = [["Read", "README.md"], ["Grep", "TODO"], ["Bash", "git status --short"], ["Edit", "src/index.ts"]];
  const step = {};
  const chats = (id) => (DB.chats[id] = DB.chats[id] || [...DB.chats.generic.map((m) => ({ ...m }))]);
  const timers = {};
  const later = (id, fn, ms) => { (timers[id] = timers[id] || []).push(setTimeout(fn, ms)); };
  const clear = (id) => { (timers[id] || []).forEach(clearTimeout); timers[id] = []; };

  function tick() {
    if (M.state.offline) return;
    DB.sessions.forEach((s) => {
      if (M.cat(s) !== "working") return;
      const list = ACTIVITY[s.id] || GENERIC;
      const i = (step[s.id] = (step[s.id] || 0) + 1);
      if (Math.random() < 0.7) { const [tool, arg] = list[i % list.length]; s.activity = { tool, arg }; }
      if (s.status === "compacting" && i > 2) s.status = "working";
      if (s.progress) {
        if (i % 6 === 0 && s.progress.mins > 1) s.progress.mins -= 1;
        if (i % 14 === 0 && s.progress.done < s.progress.total - 1) s.progress.done += 1;
      }
      M.emit("tick", s);
    });
  }

  /** Grow an assistant message a few characters at a time. */
  function stream(id, md, done) {
    const msg = { t: "ai", md: "", streaming: true };
    chats(id).push(msg);
    M.emit("chat", { id, kind: "append", msg });
    const parts = md.match(/\s*\S+/g) || [];
    let i = 0;
    const next = () => {
      msg.md += parts[i++];
      if (i >= parts.length) msg.streaming = false;
      M.emit("chat", { id, kind: "replaceLast", msg });
      if (msg.streaming) later(id, next, 28 + Math.random() * 60);
      else done?.();
    };
    later(id, next, 240);
  }

  /** A run of tool calls that appear one by one, each spinning until done. */
  function tools(id, items, done) {
    const msg = { t: "tools", items: [] };
    chats(id).push(msg);
    let i = 0;
    const add = () => {
      if (i > 0) delete msg.items[i - 1].live;
      if (i >= items.length) { M.emit("chat", { id, kind: "replaceLast", msg }); return done?.(); }
      msg.items.push({ ...items[i], live: true });
      M.emit("chat", { id, kind: i === 0 ? "append" : "replaceLast", msg });
      const s = M.session(id);
      if (s) { s.activity = { tool: items[i].tool, arg: items[i].arg }; M.emit("tick", s); }
      i++;
      later(id, add, 700 + Math.random() * 700);
    };
    add();
  }

  const outcomeOf = (s, title) => ({
    title, text: s.last, evidence: [{ e: "ok", text: "테스트 통과", meta: "214개" }, { e: "ok", text: `파일 ${s.changes || 1}개 변경`, meta: s.branch }, { e: "open", text: "실제 기기에서는 확인하지 않았어요" }],
    next: [{ do: "pr", label: "PR 열기" }, { do: "review", label: "변경 보기" }],
  });
  const settle = (id, last) => {
    const s = M.session(id);
    if (!s || s.pending) return;
    const open = M.nav.top()?.name === "session" && M.nav.top().params.id === id;
    s.status = open ? "idle" : "unread";
    s.last = last;
    s.time = "방금";
    s.progress = null;
    s.outcome = outcomeOf(s, `${s.name}, 끝났어요`);
    M.emit("sessions", { id, reason: "done" });
  };

  const sim = (M.sim = {
    start() {
      setInterval(tick, 2600);
      setTimeout(() => { if (!this._raised) this.raiseApproval(); }, 26000);
    },
    /** The turn already running when a working session is opened. */
    ambient(id) {
      if (this._ambient?.[id]) return;
      (this._ambient = this._ambient || {})[id] = true;
      later(id, () => tools(id, [{ tool: "Bash", arg: "./gradlew :app:testDebugUnitTest", meta: "41s" }, { tool: "Read", arg: "ui/Motion.kt", meta: "328줄" }], () =>
        stream(id, "테스트 3개가 모두 통과했어요. 스와이프가 임계값을 넘는 순간 **짧은 햅틱**을 주고, 놓으면 카드가 그 방향으로 날아가도록 했습니다.\n\n- 임계값 `96dp`, 속도 `0.5px/ms` 이상이면 확정\n- 답은 4초 동안 **실행 취소** 가능\n\n다음은 긴 명령에서 버튼이 밀려나지 않도록 상세 영역 높이를 제한할게요.")), 1400);
    },
    reply(id, text) {
      const s = M.session(id);
      clear(id);
      s.status = "working";
      s.outcome = null;
      s.progress = s.progress || { done: 0, total: 3, mins: 4 };
      s.activity = { tool: "생각", arg: "요청을 읽는 중" };
      M.emit("sessions", { id, reason: "reply" });
      const wantsTest = /테스트|test/i.test(text);
      later(id, () => tools(id, wantsTest
        ? [{ tool: "Bash", arg: "./gradlew :app:testDebugUnitTest", meta: "38s" }, { tool: "Read", arg: "build/reports/tests/index.html", meta: "214개" }]
        : [{ tool: "Grep", arg: text.split(/\s+/)[0].slice(0, 18), meta: "5곳" }, { tool: "Read", arg: "ui/SessionScreen.kt", meta: "1,578줄" }, { tool: "Edit", arg: "ui/SessionScreen.kt", meta: "+14 −6" }],
        () => stream(id, wantsTest
          ? "테스트를 돌렸어요. **214개 모두 통과**했습니다.\n\n- `ApprovalDockTest` 3개 신규\n- 전체 38초\n\n변경은 **변경** 탭에서 확인할 수 있어요."
          : "요청하신 대로 반영했어요. 관련된 곳 5군데를 찾아 `SessionScreen.kt`를 고쳤습니다.\n\n바뀐 부분은 **변경** 탭에서 줄 단위로 볼 수 있고, 줄을 눌러 코멘트를 남기면 이어서 고칠게요.",
          () => settle(id, wantsTest ? "테스트 214개 모두 통과했어요." : "요청하신 대로 반영했어요."))), 700);
    },
    interrupt(id) {
      clear(id);
      const s = M.session(id), log = chats(id);
      const last = log[log.length - 1];
      if (last?.streaming) last.streaming = false;
      if (last?.t === "tools") last.items.forEach((t) => delete t.live);
      log.push({ t: "note", text: "중단했어요. 이어서 지시해 주세요." });
      s.status = "idle"; s.progress = null; s.last = "중단됨";
      M.emit("sessions", { id, reason: "interrupt" });
    },
    raiseApproval() {
      this._raised = true;
      const s = DB.sessions.find((x) => x.id === "s6" && !x.pending && M.cat(x) === "working") || DB.sessions.find((x) => M.cat(x) === "working" && !x.pending && x.agent !== "shell");
      if (!s) return M.toast("지금은 작업 중인 에이전트가 없어요", { icon: "info" });
      clear(s.id);
      s.status = "approval";
      s.waitingSince = "방금";
      const at = `${M.root(s.root).at[s.node]} (${s.branch})`;
      s.pending = s.id === "s6"
        ? {
          kind: "approval", tool: "Bash", level: "heavy", riskLabel: "원격 저장소 변경", title: "원격 브랜치를 덮어써도 될까요?",
          facts: [{ text: "fix/ci-flaky에 있는 다른 사람의 커밋 2개가 사라져요", warn: true }, { text: "컴퓨터 밖으로 나가고, 되돌릴 수 없어요", warn: true }],
          detail: "git push --force origin fix/ci-flaky", why: "격리한 테스트를 올리려는데 원격 브랜치와 갈라졌어요.", cwd: at,
        }
        : {
          kind: "approval", tool: "Bash", level: "light", riskLabel: "명령 실행", title: "명령을 실행해도 될까요?",
          facts: [{ text: "빌드 결과만 새로 써요" }, { text: "네트워크를 쓰지 않아요" }], rule: "./gradlew lint", streak: 3,
          detail: "./gradlew :app:lintDebug", why: "올리기 전에 정적 검사를 돌려 봅니다.", cwd: at,
          always: ["이 세션에서 gradlew lint 항상 허용", "이 프로젝트에서 gradlew lint 항상 허용"],
        };
      s.last = "권한을 기다리는 중";
      M.emit("sessions", { id: s.id, reason: "new" });
      const top = M.nav.top();
      if (!(top?.name === "session" && top.params.id === s.id)) M.headsup(s);
      else M.haptic("warn");
    },
    /** A computer drops out, or comes back: those behind it take another way, or go with it. */
    setOnline(n, online) {
      const via = (x) => M.route(x)?.via, before = new Map(DB.nodes.map((x) => [x, via(x)]));
      n.online = online;
      if (!online) n.lastSeen = "방금 전";
      M.emit("sessions", { reason: "route" });
      M.haptic(online ? "confirm" : "warn");
      const top = M.nav.top();
      if (top?.name === "session" && M.lost(M.session(top.params.id))) return; // its page says so itself
      const moved = DB.nodes.find((x) => M.route(x) && before.get(x) && before.get(x) !== via(x));
      M.toast(online ? `${n.name}, 다시 연결됐어요` : `${n.name} 연결이 끊겼어요${moved ? `. ${moved.name} 연결은 ${M.relayOf(moved).name} 경유로 바꿨어요` : ""}`, {
        icon: "wifi", tone: online ? "working" : "error", ms: 4600,
        ...(M.nav.tab === "fleet" && !M.nav.stack.length ? {} : { action: "보기", onAction: () => { M.nav.popAll(); M.nav.tab === "fleet" || M.nav.switchTab("fleet"); } }),
      });
    },
    finishOne() {
      const s = DB.sessions.find((x) => M.cat(x) === "working" && !x.pending);
      if (!s) return M.toast("작업 중인 에이전트가 없어요", { icon: "info" });
      clear(s.id);
      chats(s.id).push({ t: "ai", md: "작업을 마쳤어요. 변경 사항을 확인해 주세요." });
      settle(s.id, "작업을 마쳤어요. 변경 사항을 확인해 주세요.");
      M.haptic("confirm");
      if (s.status === "unread") M.toast(`${s.name} · 완료`, { icon: "check", tone: "unread", action: "열기", onAction: () => M.nav.push("session", { id: s.id }), ms: 4500 });
    },
  });
})();

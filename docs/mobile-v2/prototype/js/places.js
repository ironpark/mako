/*
 * Places: how this phone reaches a computer, and which folder of which
 * project a session works in.
 *
 * A computer that has not let the phone in is reached through one that has:
 * a route has `hops` and, past the first, `via`, as protocol.Node does. The
 * phone knows the first computer on the way and how many follow, not their
 * names, so what lies between is drawn as a number.
 *
 * A project is one folder or several the user put together (`roots`, as
 * ProjectEntry). A session belongs to a folder; the project follows from it.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc, DB = window.DB;

  // ── routes ──────────────────────────────────────────────────────
  /** The way to a computer that stands now; null when there is none. */
  M.route = (n) => (n.online && n.routes.find((r) => !r.via || M.route(M.node(r.via)))) || null;
  /** The computer a request to n goes to first, or last went to. */
  M.relayOf = (n) => { const id = (M.route(n) || n.routes[0]).via; return id ? M.node(id) : null; };
  M.relayedBy = (id) => DB.nodes.filter((n) => M.relayOf(n)?.id === id);
  /** Out of reach while the phone itself is on the mesh. */
  M.lost = (s) => !M.state.offline && !M.route(M.node(s.node));
  M.nodeIcon = (n) => I[{ laptop: "laptop", server: "server" }[n.kind] || "fleet"];
  M.routeText = (n) => {
    const r = M.route(n), via = M.relayOf(n);
    if (!r) return via && !M.route(via) ? `${via.name} 연결이 끊겨 닿지 않아요` : `끊김 · ${n.lastSeen || "방금 전"}`;
    return via ? `${via.name} 경유 · ${r.ping}ms` : `${r.label} · ${r.ping}ms`;
  };

  const LINK = { direct: "직접", overlay: "IVNP", i2p: "I2P" };
  /** The way there, stop by stop. */
  M.trail = (n) => {
    const via = M.relayOf(n), first = via || n, r = M.route(n), hops = (r || n.routes[0]).hops;
    const stop = (icon, name, cls = "") => `<span class="stop ${cls}"><i>${icon}</i><b>${esc(name)}</b></span>`;
    const leg = (kind, text, off) => `<span class="leg${off ? " off" : ""}" data-route="${kind}"><small>${text}</small><i></i></span>`;
    const link = first.routes[0].link, cut = !M.route(first);
    return `<div class="trail" role="img" aria-label="연결 경로: 이 휴대폰, ${via ? `${esc(via.name)}, ` : ""}${hops > 2 ? `컴퓨터 ${hops - 2}대, ` : ""}${esc(n.name)}">
      ${stop(I.phone, "이 휴대폰")}${leg(link, cut ? "끊김" : LINK[link], cut)}
      ${via ? `${stop(M.nodeIcon(via), via.name, cut ? "off" : "")}${leg("relay", "경유", !r)}` : ""}
      ${hops > 2 ? `${stop(`+${hops - 2}`, "중간", `more${r ? "" : " off"}`)}${leg("relay", "", !r)}` : ""}
      ${stop(M.nodeIcon(n), n.name, r ? "to" : "off")}</div>`;
  };

  // ── folders ─────────────────────────────────────────────────────
  M.root = (id) => DB.projects.flatMap((p) => p.roots).find((r) => r.id === id);
  M.projectOf = (s) => DB.projects.find((p) => p.roots.some((r) => r.id === s.root));
  M.merged = (p) => p.roots.length > 1;
  M.projectSessions = (id, root) => { const p = M.project(id); return DB.sessions.filter((s) => (root ? s.root === root : p.roots.some((r) => r.id === s.root))); };
  M.nodesOf = (roots) => DB.nodes.filter((n) => roots.some((r) => r.at[n.id]));
  M.changesIn = (roots) => roots.map((root) => ({ root, branch: root.work || root.branch, list: DB.changes[root.id] || [] })).filter((g) => g.list.length);
  /** A folder's name out of its project: the project says it already when they are called the same. */
  M.folderIn = (p, r) => (M.merged(p) && r.label !== p.name ? `${p.name}/${r.label}` : p.name);

  /** Where a session is. `show` leaves out what the screen around it says: "project", "folder" or "node". */
  M.metaLine = (s, show = "project") => {
    const p = M.projectOf(s), r = M.root(s.root), n = M.node(s.node);
    const at = show === "project" ? M.folderIn(p, r) : show === "folder" && M.merged(p) ? r.label : "";
    return `<span class="meta-line">${at ? `${esc(at)} · ` : ""}${M.nodeName(n)}</span>`;
  };
  /** A computer's name, marked when another one passes the requests on. */
  M.nodeName = (n) => { const via = M.relayOf(n); return `${via ? `<i class="via" role="img" aria-label="${esc(via.name)} 경유">${I.via}</i>` : ""}${esc(n.name)}`; };

  /** One tile a project; a second edge behind it, in the next folder's colour, when it holds several. */
  M.projectTile = (p, size = "") => `<span class="ptile ${size}${M.merged(p) ? " stack" : ""}" style="--p:${p.color}${M.merged(p) ? `;--p2:${(p.roots.find((r) => r.color !== p.color) || p.roots[1]).color}` : ""}">${esc(p.glyph)}</span>`;

  // ── the folders of a project, and putting them together ─────────
  function foldersMarkup(p) {
    const many = M.merged(p);
    return `<div class="folders">${p.roots.map((r) => `<section class="folder"><header>${I.folder}<span><b>${esc(r.label)}</b><small>${esc(r.remote || "저장소가 아닌 폴더")}</small></span>
          ${many ? `<button class="link-btn" data-act="splitFolder" data-id="${p.id}" data-root="${r.id}">떼어 내기</button>` : ""}</header>
        ${M.nodesOf([r]).map((n) => `<div class="spot${M.route(n) ? "" : " off"}"><b>${M.nodeName(n)}</b><code>${esc(r.at[n.id])}</code></div>`).join("")}</section>`).join("")}</div>
      ${many ? `<div class="toggle-row"><span><b>에이전트에게 폴더를 모두 열어 주기</b><small>한 폴더에서 시작해도 같은 컴퓨터의 나머지 폴더를 함께 다뤄요</small></span><button class="switch${p.giveDirs ? " on" : ""}" data-act="giveDirs" data-id="${p.id}" role="switch" aria-checked="${p.giveDirs}" aria-label="에이전트에게 폴더를 모두 열어 주기"><i></i></button></div>` : ""}
      <div class="menu"><button class="menu-item" data-act="joinPick" data-id="${p.id}"><span class="menu-ic">${I.plus}</span><span><b>다른 프로젝트 합치기</b><small>${many ? "폴더를 더 묶어요" : "여러 폴더를 한 프로젝트로 묶어요"}. 파일은 옮기지 않아요</small></span>${I.chevron}</button></div>`;
  }
  /** Change which project holds which folder, with a way back. */
  function regroup(text, change) {
    const before = DB.projects.map((p) => ({ ...p, roots: [...p.roots] }));
    change();
    M.sheet.closeAll();
    M.haptic("confirm");
    M.emit("sessions", { reason: "folders" });
    M.toast(text, { icon: "folder", action: "실행 취소", ms: 4200, onAction: () => { DB.projects.splice(0, DB.projects.length, ...before); M.emit("sessions", { reason: "folders" }); } });
  }
  Object.assign(M.act, {
    folders: (t) => {
      const p = M.project(t.dataset.id);
      M.sheet.open({ title: M.merged(p) ? `${p.name}의 폴더` : "폴더", sub: M.merged(p) ? `폴더 ${p.roots.length}개를 한 프로젝트로 묶었어요` : p.name, html: foldersMarkup(p) });
    },
    giveDirs: (t) => { const p = M.project(t.dataset.id); p.giveDirs = !p.giveDirs; M.act.toggle(t); },
    joinPick: (t) => {
      const p = M.project(t.dataset.id);
      M.sheet.open({
        title: "합칠 프로젝트", sub: `${p.name} 안으로 들어와요`,
        html: `<div class="menu">${DB.projects.filter((x) => x !== p && x.space === p.space).map((x) => `<button class="menu-item" data-act="join" data-id="${p.id}" data-from="${x.id}">${M.projectTile(x, "sm")}<span><b>${esc(x.name)}</b><small>세션 ${M.projectSessions(x.id).length} · ${M.nodesOf(x.roots).map((n) => esc(n.name)).join(", ")}</small></span>${I.chevron}</button>`).join("")}</div>`,
      });
    },
    join: (t) => {
      const from = M.project(t.dataset.from), p = M.project(t.dataset.id);
      regroup(`${from.name}, ${p.name} 프로젝트에 합쳤어요`, () => { p.roots.push(...from.roots); DB.projects.splice(DB.projects.indexOf(from), 1); });
    },
    splitFolder: (t) => {
      const p = M.project(t.dataset.id), r = M.root(t.dataset.root);
      regroup(`${r.label} 폴더를 떼어 냈어요`, () => {
        p.roots.splice(p.roots.indexOf(r), 1);
        DB.projects.splice(DB.projects.indexOf(p) + 1, 0, { id: "p" + Date.now(), space: p.space, name: r.label, glyph: r.label[0].toUpperCase(), color: r.color, pinned: false, giveDirs: false, roots: [r] });
      });
    },
  });
})();

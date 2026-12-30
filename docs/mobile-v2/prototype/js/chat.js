/*
 * Chat: how a conversation's blocks are drawn.
 *
 * A turn on a phone is mostly tool calls, so the rules are the desktop's,
 * tightened: a run of calls is one aside, three or more fold to a line that
 * counts them, and only the last run starts open. Edits show as diffs.
 */
(function () {
  const M = window.M, I = window.Icons, esc = M.esc;

  const TOOL_ICON = { Read: "file", Grep: "search", Glob: "search", Edit: "edit", Write: "edit", Bash: "terminal", Task: "agents", WebFetch: "globe" };

  // ── a little Markdown ───────────────────────────────────────────
  const KEYWORDS = /\b(val|var|fun|return|if|else|when|for|while|import|package|class|object|private|public|internal|const|let|function|async|await|func|type|struct|remember|true|false|null|nil)\b/g;
  function highlight(code) {
    // strings and comments first, held in slots so later passes leave them be
    const slots = [];
    const hold = (cls) => (m) => String.fromCharCode(0xe000 + slots.push(`<span class="${cls}">${m}</span>`) - 1);
    let s = esc(code)
      .replace(/(\/\/[^\n]*)/g, hold("syn-com"))
      .replace(/(&quot;[^&\n]*?&quot;|&#39;[^&\n]*?&#39;)/g, hold("syn-str"));
    s = s.replace(KEYWORDS, '<span class="syn-key">$1</span>')
      .replace(/\b(\d+(?:\.\d+)?f?)\b/g, '<span class="syn-num">$1</span>')
      .replace(/\b([A-Za-z_]\w*)(?=\()/g, '<span class="syn-fn">$1</span>');
    return s.replace(/[\ue000-\uf8ff]/g, (c) => slots[c.charCodeAt(0) - 0xe000]);
  }
  const inline = (s) => esc(s).replace(/`([^`]+)`/g, "<code>$1</code>").replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");

  function markdown(md) {
    const out = [];
    const lines = md.split("\n");
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      if (line.startsWith("```")) {
        const lang = line.slice(3).trim();
        const body = [];
        while (++i < lines.length && !lines[i].startsWith("```")) body.push(lines[i]);
        out.push(`<div class="codeblock"><header><span>${esc(lang || "text")}</span><button class="mini-btn" data-act="copy" data-text="${esc(body.join("\n"))}" aria-label="코드 복사">${I.copy}</button></header><pre class="hscroll" data-noswipe><code>${highlight(body.join("\n"))}</code></pre></div>`);
      } else if (line.startsWith("|") && lines[i + 1]?.startsWith("|---")) {
        const row = (l) => l.replace(/^\||\|$/g, "").split("|").map((c) => c.trim());
        const head = row(line);
        const rows = [];
        i++;
        while (lines[i + 1]?.startsWith("|")) rows.push(row(lines[++i]));
        out.push(`<div class="table-wrap hscroll" data-noswipe><table><thead><tr>${head.map((c) => `<th>${inline(c)}</th>`).join("")}</tr></thead><tbody>${rows.map((r) => `<tr>${r.map((c) => `<td>${inline(c)}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`);
      } else if (/^- /.test(line)) {
        const items = [line.slice(2)];
        while (/^- /.test(lines[i + 1] || "")) items.push(lines[++i].slice(2));
        out.push(`<ul>${items.map((t) => `<li>${inline(t)}</li>`).join("")}</ul>`);
      } else if (line.trim()) {
        out.push(`<p>${inline(line)}</p>`);
      }
    }
    return out.join("");
  }

  // ── blocks ──────────────────────────────────────────────────────
  function toolRow(t, live) {
    return `<li class="tool-row${live ? " live" : ""}"><span class="tool-ic">${I[TOOL_ICON[t.tool] || "bolt"]}</span><b>${esc(t.tool)}</b><code>${esc(t.arg)}</code><em>${live ? '<i class="spinner"></i>' : esc(t.meta || "")}</em></li>`;
  }
  function toolGroup(m, open) {
    const names = [...new Set(m.items.map((t) => t.tool))];
    const fold = m.items.length >= 3;
    return `<div class="tool-group${fold ? " foldable" : ""}${fold && !open ? " folded" : ""}">
      ${fold ? `<button class="tool-head" data-act="toggleFold"><b>도구 ${m.items.length}개</b><span class="tool-names">${names.join(", ")}</span>${I.down}</button>` : ""}
      <div class="fold"><ul class="tool-list">${m.items.map((t) => toolRow(t, t.live)).join("")}</ul></div></div>`;
  }
  function diffCard(m) {
    const name = m.file.split("/").pop();
    return `<div class="diff-card">
      <header><span class="diff-file"><b>${esc(name)}</b>${m.isNew ? '<em class="tag">새 파일</em>' : ""}</span><span class="diff-stat"><b class="add">+${m.add}</b><b class="del">−${m.del}</b></span></header>
      <div class="diff hscroll" data-noswipe>${m.diff.map((l) => `<div class="dl ${l.k}"><i>${l.n}</i><u>${l.k === "add" ? "+" : l.k === "del" ? "−" : " "}</u><code>${highlight(l.s)}</code></div>`).join("")}</div>
      <button class="diff-more" data-act="sessionView" data-view="changes">변경 탭에서 전체 보기${I.chevron}</button></div>`;
  }
  function subagents(sid) {
    const list = M.session(sid)?.subagents || [];
    const active = list.filter((a) => a.status === "working").length;
    return `<div class="tool-group foldable folded subagents">
      <button class="tool-head" data-act="toggleFold"><b>서브에이전트 ${list.length}개</b><span class="tool-names">${active ? `${active}개 작업 중` : "모두 완료"}</span>${I.down}</button>
      <div class="fold"><ul class="tool-list">${list.map((a) => `<li class="tool-row sub"><span class="tool-ic" data-s="${a.status}">${I.agents}</span><b>${esc(a.name)}</b><code>${esc(a.activity)}</code><em>${a.status === "working" ? '<i class="spinner"></i>' : I.check}</em></li>`).join("")}</ul></div></div>`;
  }
  function block(m, sid, isLastTools) {
    switch (m.t) {
      case "user": return `<div class="msg user"><div class="bubble">${esc(m.text)}</div>${m.time ? `<time>${esc(m.time)}</time>` : ""}</div>`;
      case "ai": return `<div class="msg ai${m.streaming ? " streaming" : ""}"><div class="prose">${markdown(m.md)}${m.streaming ? '<span class="caret"></span>' : ""}</div></div>`;
      case "tools": return toolGroup(m, isLastTools);
      case "edit": return diffCard(m);
      case "subagents": return subagents(sid);
      case "resolved": return `<div class="resolved" data-v="${m.verdict}">${I[m.verdict === "deny" || m.verdict === "revise" ? "x" : "check"]}<b>${esc(m.text)}</b><span>${esc(m.detail || "")}</span></div>`;
      case "note": return `<div class="chat-note">${esc(m.text)}</div>`;
      default: return "";
    }
  }
  function conversation(sid) {
    const log = window.DB.chats[sid] || window.DB.chats.generic;
    const lastTools = log.map((m) => m.t).lastIndexOf("tools");
    return log.map((m, i) => block(m, sid, i === lastTools)).join("") + M.outcome.card(M.session(sid));
  }

  M.act.toggleFold = (t) => {
    t.closest(".tool-group").classList.toggle("folded");
    M.haptic("tick");
  };

  M.chat = { markdown, block, conversation, toolRow, highlight };
})();

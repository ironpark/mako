// Reviewing a pull request: its files marked viewed on the forge, the
// stack of pull requests it is one of, and a review guide an agent writes
// of it in a checkout of its head.

import { headUtf8, utf8Length, wellFormed } from "./autofix.js";
import { sanitizeText } from "./state.js";

// Stacks ---------------------------------------------------------------------

// MAX_STACK bounds a stack's pull requests, as restack and stack_merge do.
export const MAX_STACK = 16;

function num(it) {
  return Number(it && it.number) || 0;
}

function isOpen(it) {
  return String((it && it.state) || "").toUpperCase() === "OPEN";
}

// stackOf is the stack pull request pr is one of among items, the open
// pull requests listed: each based on the branch of the one below it, the
// bottom on a branch no open pull request is of. It runs down from pr
// while the base is another's branch, and up while exactly one is based on
// the branch below: { prs, base, index }, prs bottom first, index pr's; null
// for a pull request of no stack. A fork's branches are not stacked.
export function stackOf(items, pr) {
  if (!pr || !pr.head || pr.fork) return null;
  const open = (Array.isArray(items) ? items : []).filter((it) => it && it.head && !it.fork && isOpen(it));
  const byHead = new Map();
  for (const it of open) if (!byHead.has(it.head)) byHead.set(it.head, it);
  const listed = byHead.get(pr.head);
  const me = listed && num(listed) === num(pr) ? listed : pr;
  const chain = [me];
  const seen = new Set([num(me)]);
  for (let cur = me; chain.length < MAX_STACK;) {
    const below = byHead.get(cur.base);
    if (!below || seen.has(num(below))) break;
    chain.unshift(below);
    seen.add(num(below));
    cur = below;
  }
  for (let cur = me; chain.length < MAX_STACK;) {
    const above = open.filter((it) => it.base === cur.head && !seen.has(num(it)));
    if (above.length !== 1) break;
    chain.push(above[0]);
    seen.add(num(above[0]));
    cur = above[0];
  }
  if (chain.length < 2) return null;
  return { prs: chain, base: chain[0].base || "", index: chain.indexOf(me) };
}

// stackPlaces maps each listed pull request of a stack to its place in it,
// { at, of }, at counted from the bottom, 1 first.
export function stackPlaces(items) {
  const out = new Map();
  for (const it of Array.isArray(items) ? items : []) {
    if (out.has(num(it))) continue;
    const st = stackOf(items, it);
    if (!st) continue;
    st.prs.forEach((p, i) => out.set(num(p), { at: i + 1, of: st.prs.length }));
  }
  return out;
}

// baseRef is what a restack moves a stack's bottom onto: the remote's
// branch of base, origin's before another's, which the restack fetches;
// else base itself.
export function baseRef(status, base) {
  const remote = (status && Array.isArray(status.remoteBranches)) ? status.remoteBranches : [];
  const mine = remote.filter((r) => r.endsWith("/" + base));
  return mine.find((r) => r === "origin/" + base) || mine[0] || base;
}

// missingBranches are the stack's branches this work tree has not, which
// a restack cannot move.
export function missingBranches(status, prs) {
  const local = new Set((status && Array.isArray(status.branches)) ? status.branches : []);
  return prs.map((p) => p.head).filter((b) => !local.has(b));
}

// Viewed files ---------------------------------------------------------------

// viewedLocal is what the panel marked of pull request n's files and the
// forge has not said back yet: path to true or false.
export function viewedLocal(s, n) {
  if (!s.viewed || typeof s.viewed !== "object" || s.viewed.pr !== n) s.viewed = { pr: n, marks: {} };
  return s.viewed.marks;
}

// isViewed says whether the reader has file f of pull request n viewed: as
// the panel marked it last, else as the forge says. One viewed and then
// changed by a push (DISMISSED) is not.
export function isViewed(s, n, f) {
  const marks = s.viewed && s.viewed.pr === n ? s.viewed.marks : null;
  if (marks && Object.prototype.hasOwnProperty.call(marks, f.path)) return Boolean(marks[f.path]);
  return f.viewed === "VIEWED";
}

// settleViewed drops the marks the forge now says back, once it is read
// again.
export function settleViewed(s, n, files) {
  if (!s.viewed || s.viewed.pr !== n) return;
  const marks = s.viewed.marks;
  for (const f of Array.isArray(files) ? files : []) {
    if (Object.prototype.hasOwnProperty.call(marks, f.path) && (f.viewed === "VIEWED") === Boolean(marks[f.path])) {
      delete marks[f.path];
    }
  }
}

// Review guides --------------------------------------------------------------

export const GUIDE_KINDS = ["core", "design", "mechanical", "tests", "docs", "config"];

// The guide's answer is held to this.
export const GUIDE_SCHEMA = {
  type: "object",
  required: ["summary", "sections"],
  properties: {
    summary: { type: "string" },
    sections: {
      type: "array",
      items: {
        type: "object",
        required: ["title", "kind", "explain", "files"],
        properties: {
          title: { type: "string" },
          kind: { type: "string", enum: GUIDE_KINDS },
          explain: { type: "string" },
          focus: { type: "array", items: { type: "string" } },
          files: { type: "array", items: { type: "string" } },
        },
      },
    },
  },
};

// The prompt is at most the host's 96 KiB; the diff, what is left of it.
const MAX_GUIDE_PROMPT = 90 * 1024;
const MAX_GUIDE_SECTIONS = 24;
const MAX_GUIDE_TEXT = 4000;
// GUIDE_TIMEOUT_MS is how long the agent is given: the host's most.
export const GUIDE_TIMEOUT_MS = 300_000;
// GUIDES_KEPT bounds the guides kept in storage, per folder.
const GUIDES_KEPT = 20;

export function guideKey(n) {
  return `guide:${n}`;
}

// guidePrompt asks for a guide of the pull request detail shows, its change
// diff, cut at truncated; the agent runs in a checkout of its head.
export function guidePrompt(detail, diff, truncated) {
  const it = detail.item || {};
  const files = Array.isArray(detail.files) ? detail.files : [];
  const lines = [
    `You are helping a person review pull request #${it.number} before they read its diff. The current directory is a checkout of the pull request's head (${it.headOid || "its last commit"}), and ${it.base || "its base"} is the branch it merges into: read the code around the change wherever that helps you judge it. Do not change any file.`,
    "",
    "Write a review guide: the order in which to read the change, as sections, each a group of files and hunks that belong together.",
    "- Put first what the rest depends on: new types, interfaces and data shapes, then the core logic, then its callers, then tests, then docs and config.",
    "- Gather mechanical changes (renames, moved code, formatting, generated files, plumbing a new argument through) into sections of kind \"mechanical\", so the reader can skim them.",
    "- Mark sections with design decisions worth a close look as kind \"design\": a new abstraction, a changed contract, concurrency, error handling, security, performance, compatibility. Say in explain what was decided and what the alternatives were, and list in focus the specific questions to check (file:line where you can).",
    "- Name each file of the pull request in exactly one section, by its path as listed below.",
    "- Keep explain to a few sentences of plain language; Markdown is fine.",
    "- summary says in two or three sentences what the pull request does and where the risk is.",
    "",
    `Title: ${sanitizeText(it.title || "")}`,
  ];
  const body = sanitizeText(detail.body || "", true).trim();
  if (body) lines.push("", "Description:", headUtf8(body, 6000));
  lines.push("", `Files (${files.length}):`);
  for (const f of files.slice(0, 300)) {
    lines.push(`- ${f.path} (${f.status || "modified"}, +${Number(f.added) || 0} −${Number(f.removed) || 0})`);
  }
  const head = wellFormed(lines.join("\n"));
  const room = MAX_GUIDE_PROMPT - utf8Length(head) - 200;
  let change = wellFormed(String(diff || ""));
  let cut = Boolean(truncated);
  if (utf8Length(change) > room) {
    change = headUtf8(change, Math.max(room, 0));
    const i = change.lastIndexOf("\ndiff --git ");
    if (i > change.length / 2) change = change.slice(0, i + 1);
    cut = true;
  }
  const tail = cut
    ? "\nThe diff is cut short here: read the rest of the files from the checkout."
    : "";
  return `${head}\n\nThe change, as a unified diff:\n\n\`\`\`diff\n${change}\n\`\`\`${tail}`;
}

function clipText(v, max) {
  const s = sanitizeText(String(v ?? ""), true).trim();
  return s.length > max ? s.slice(0, max) + "…" : s;
}

// readGuide reads the agent's answer into a guide, keeping only what it
// should say: its files those of the pull request, paths, each once, and a
// file the agent left out in a section of its own. Without paths, as when
// the panel slept meanwhile, the files are taken as the agent named them.
export function readGuide(output, paths) {
  let raw;
  try {
    raw = JSON.parse(String(output || "").trim().replace(/^```(?:json)?\s*|\s*```$/g, ""));
  } catch {
    return null;
  }
  if (!raw || typeof raw !== "object" || !Array.isArray(raw.sections)) return null;
  const known = Array.isArray(paths) ? new Set(paths) : null;
  const placed = new Set();
  const sections = [];
  for (const sec of raw.sections.slice(0, MAX_GUIDE_SECTIONS)) {
    if (!sec || typeof sec !== "object") continue;
    const own = [];
    for (const p of Array.isArray(sec.files) ? sec.files : []) {
      const path = String(p || "").trim();
      if (path && path.length <= 1024 && (known ? known.has(path) : own.length < 100) && !placed.has(path)) {
        own.push(path);
        placed.add(path);
      }
    }
    const title = clipText(sec.title, 200);
    if (!title) continue;
    sections.push({
      title,
      kind: GUIDE_KINDS.includes(sec.kind) ? sec.kind : "core",
      explain: clipText(sec.explain, MAX_GUIDE_TEXT),
      focus: (Array.isArray(sec.focus) ? sec.focus : []).slice(0, 12).map((x) => clipText(x, 400)).filter(Boolean),
      files: own,
    });
  }
  const rest = known ? [...known].filter((p) => !placed.has(p)) : [];
  if (rest.length > 0) sections.push({ title: "Other files", kind: "mechanical", explain: "", focus: [], files: rest, other: true });
  if (sections.length === 0) return null;
  return { summary: clipText(raw.summary, MAX_GUIDE_TEXT), sections };
}

// sectionPrompt is a message for an agent session about one section of a
// guide, for the user to finish with their question.
export function sectionPrompt(detail, sec) {
  const it = detail.item || {};
  const lines = [
    `About pull request #${it.number}, "${sanitizeText(it.title || "")}" (${it.head || ""} into ${it.base || ""}${it.url ? `, ${it.url}` : ""}), this part of it:`,
    "",
    `## ${sec.title}`,
  ];
  if (sec.explain) lines.push("", sec.explain);
  if (sec.focus && sec.focus.length > 0) lines.push("", "To check:", ...sec.focus.map((f) => `- ${f}`));
  if (sec.files.length > 0) lines.push("", "Files:", ...sec.files.map((f) => `- ${f}`));
  lines.push("", "My question: ");
  return lines.join("\n");
}

// Guides are kept in the folder's storage by pull request, with the head
// they were written at, the latest GUIDES_KEPT.
async function storageOf(ctx, mako, scopeKey) {
  if (ctx && ctx.storage && typeof ctx.storage.getItem === "function") return ctx.storage;
  if (!mako || !mako.storage) return null;
  return {
    getItem: (key) => mako.storage.getItem({ key, scope: scopeKey }),
    setItem: (key, value) => mako.storage.setItem({ key, value, scope: scopeKey }),
    deleteItem: (key) => mako.storage.deleteItem({ key, scope: scopeKey }),
  };
}

function storedValue(res) {
  if (res && typeof res === "object" && "value" in res) return res.value;
  return res;
}

export async function loadGuide(ctx, mako, scopeKey, n) {
  const st = await storageOf(ctx, mako, scopeKey);
  if (!st) return null;
  try {
    const v = storedValue(await st.getItem(guideKey(n)));
    const g = v ? JSON.parse(v) : null;
    return g && typeof g === "object" && g.guide ? g : null;
  } catch {
    return null;
  }
}

export async function saveGuide(ctx, mako, scopeKey, n, rec) {
  const st = await storageOf(ctx, mako, scopeKey);
  if (!st) return;
  try {
    await st.setItem(guideKey(n), JSON.stringify(rec));
    const index = JSON.parse(storedValue(await st.getItem("guides")) || "[]").filter((x) => x !== n);
    index.push(n);
    for (const old of index.splice(0, Math.max(index.length - GUIDES_KEPT, 0))) {
      await st.deleteItem(guideKey(old));
    }
    await st.setItem("guides", JSON.stringify(index));
  } catch {
    // Storage full or unavailable: the guide still shows until the panel sleeps.
  }
}

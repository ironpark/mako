// Pure client-side filtering and label tone mapping for Forge PR/Issue lists.

import type { ForgeItem, ForgeListFilterState, PrStatusFilter, Tone } from "./types.js";

const HEX6_RE = /^#?([0-9a-fA-F]{6})$/;

// labelTone maps a label's 6-hex RGB color (from the forge) to a Mako UI
// semantic Tone using HSV hue/saturation, with a keyword-based fallback when
// no valid hex color is available.
export function labelTone(name: string, hexColor?: string | null): Tone {
  const m = HEX6_RE.exec(String(hexColor || "").trim());
  if (m) {
    const hex = m[1];
    const r = parseInt(hex.slice(0, 2), 16) / 255;
    const g = parseInt(hex.slice(2, 4), 16) / 255;
    const b = parseInt(hex.slice(4, 6), 16) / 255;
    const max = Math.max(r, g, b);
    const min = Math.min(r, g, b);
    const delta = max - min;
    const sat = max === 0 ? 0 : delta / max;
    // Achromatic / very desaturated / near-black colors stay muted.
    if (sat < 0.22 || max < 0.18) return "muted";
    let hue = 0;
    if (delta > 0) {
      if (max === r) hue = ((g - b) / delta) % 6;
      else if (max === g) hue = (b - r) / delta + 2;
      else hue = (r - g) / delta + 4;
      hue *= 60;
      if (hue < 0) hue += 360;
    }
    // Red / pink -> danger; orange / yellow / amber -> warning;
    // green / teal -> success; blue / indigo / purple -> accent.
    if (hue < 20 || hue >= 330) return "danger";
    if (hue < 75) return "warning";
    if (hue < 185) return "success";
    return "accent";
  }

  const lower = String(name || "").trim().toLowerCase();
  if (!lower) return "muted";
  if (/(^|\b)(bug|defect|crash|security|vuln|critical|urgent|blocker|p0|p1|regression|breaking)(\b|$)/.test(lower)) {
    return "danger";
  }
  if (/(^|\b)(wip|blocked|question|triage|investigate|hold|stale|deprecated)(\b|$)/.test(lower) || lower.startsWith("needs-") || lower.startsWith("needs ")) {
    return "warning";
  }
  if (/(^|\b)(good first issue|help wanted|ready|docs|documentation|approved|lgtm|tests?)(\b|$)/.test(lower)) {
    return "success";
  }
  if (/(^|\b)(feat|feature|enhancement|perf|performance|refactor|ui|ux|api|ci|chore|deps|dependencies)(\b|$)/.test(lower)) {
    return "accent";
  }
  return "muted";
}

export function emptyListFilter(): ForgeListFilterState {
  return { query: "", labels: [], author: "", prStatus: "all" };
}

export function hasActiveListFilter(f: ForgeListFilterState | null | undefined): boolean {
  if (!f) return false;
  return Boolean(
    String(f.query || "").trim()
    || (Array.isArray(f.labels) && f.labels.length > 0)
    || String(f.author || "").trim()
    || (f.prStatus && f.prStatus !== "all"),
  );
}

export interface LabelCount {
  name: string;
  count: number;
  color: string;
}

// collectLabelCounts returns every label present in items, sorted by frequency
// descending and then alphabetically, alongside the first seen hex color.
export function collectLabelCounts(items: readonly ForgeItem[]): LabelCount[] {
  const counts = new Map<string, LabelCount>();
  for (const it of items) {
    const labels = Array.isArray(it.labels) ? it.labels : [];
    const colors = it.labelColors || {};
    for (const raw of labels) {
      const name = String(raw || "").trim();
      if (!name) continue;
      const cur = counts.get(name);
      if (cur) {
        cur.count += 1;
        if (!cur.color && colors[name]) cur.color = colors[name];
      } else {
        counts.set(name, { name, count: 1, color: colors[name] || "" });
      }
    }
  }
  return Array.from(counts.values()).sort((a, b) => (b.count - a.count) || a.name.localeCompare(b.name));
}

// collectAuthors returns distinct non-empty authors in items, sorted
// alphabetically.
export function collectAuthors(items: readonly ForgeItem[]): string[] {
  const set = new Set<string>();
  for (const it of items) {
    const a = String(it.author || "").trim();
    if (a) set.add(a);
  }
  return Array.from(set).sort((a, b) => a.localeCompare(b));
}

function matchesQuery(it: ForgeItem, q: string): boolean {
  const numStr = it.number ? `#${it.number}` : "";
  if (numStr && (numStr.includes(q) || String(it.number) === q.replace(/^#/, ""))) return true;
  if (String(it.title || "").toLowerCase().includes(q)) return true;
  if (String(it.author || "").toLowerCase().includes(q)) return true;
  if (String(it.head || "").toLowerCase().includes(q)) return true;
  if (String(it.base || "").toLowerCase().includes(q)) return true;
  if (Array.isArray(it.labels) && it.labels.some((l) => String(l || "").toLowerCase().includes(q))) return true;
  if (Array.isArray(it.assignees) && it.assignees.some((a) => String(a || "").toLowerCase().includes(q))) return true;
  return false;
}

function matchesPrStatus(it: ForgeItem, status: PrStatusFilter): boolean {
  switch (status) {
    case "ready":
      return !it.draft && String(it.state || "").toUpperCase() !== "DRAFT";
    case "draft":
      return Boolean(it.draft) || String(it.state || "").toUpperCase() === "DRAFT";
    case "checks_failed":
      return String(it.checks || "").toLowerCase() === "failure";
    case "needs_review":
      return it.review === "review-required" || it.review === "changes-requested";
    case "approved":
      return it.review === "approved";
    default:
      return true;
  }
}

export function filterForgeItems(
  items: readonly ForgeItem[],
  kind: "pr" | "issue",
  filter: ForgeListFilterState | null | undefined,
  viewer?: string,
): ForgeItem[] {
  if (!filter || !hasActiveListFilter(filter)) return items.slice();
  const q = String(filter.query || "").trim().toLowerCase();
  const wantedLabels = Array.isArray(filter.labels)
    ? filter.labels.map((l) => String(l || "").trim().toLowerCase()).filter(Boolean)
    : [];
  const rawAuthor = String(filter.author || "").trim();
  const wantedAuthor = rawAuthor === "@me" ? String(viewer || "").trim().toLowerCase() : rawAuthor.toLowerCase();
  const prStatus: PrStatusFilter = kind === "pr" ? (filter.prStatus || "all") : "all";

  return items.filter((it) => {
    if (q && !matchesQuery(it, q)) return false;
    if (wantedLabels.length > 0) {
      const itemLabels = new Set((Array.isArray(it.labels) ? it.labels : []).map((l) => String(l || "").trim().toLowerCase()));
      for (const wl of wantedLabels) {
        if (!itemLabels.has(wl)) return false;
      }
    }
    if (wantedAuthor && String(it.author || "").trim().toLowerCase() !== wantedAuthor) {
      return false;
    }
    if (prStatus !== "all" && !matchesPrStatus(it, prStatus)) {
      return false;
    }
    return true;
  });
}

// parseCsvNames splits comma-separated label or assignee names, trimming
// whitespace and deduplicating case-insensitively while preserving order.
export function parseCsvNames(raw: string | null | undefined): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const part of String(raw || "").split(",")) {
    const name = part.trim();
    if (!name) continue;
    const key = name.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(name);
  }
  return out;
}

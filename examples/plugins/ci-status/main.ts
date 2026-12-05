// CI status: the latest GitHub Actions runs of the repository the
// settings name, kept in the plugin's store for when GitHub cannot be
// reached, and a command that runs the latest failed one again.

import type {
  BlockContext,
  HttpMethod,
  Mako,
  Plugin,
  ScopeContext,
  Tone,
  Ui,
  UiNode,
} from "@mako/plugin";

const API = "https://api.github.com";

// Tones of a run's conclusion or status.
const tones: Record<string, Tone> = {
  success: "success",
  failure: "danger",
  cancelled: "faint",
  in_progress: "accent",
  queued: "muted",
};

interface WorkflowRun {
  id: number;
  name: string;
  branch: string;
  number: number;
  status: string;
  url: string;
}

interface GitHubWorkflowRun {
  id: number;
  name: string;
  head_branch: string;
  run_number: number;
  conclusion?: string | null;
  status: string;
  html_url: string;
}

interface GitHubRunsResponse {
  workflow_runs?: GitHubWorkflowRun[];
}

interface CIState {
  repo: string;
  runs: WorkflowRun[];
  error: string;
  note: string;
  working: number;
}

async function setting(key: string, ctx: ScopeContext): Promise<string> {
  const { setting: s } = await ctx.settings.getSetting(key);
  return s?.text ?? "";
}

async function github(mako: Mako, ctx: ScopeContext, path: string, method: HttpMethod = "get"): Promise<GitHubRunsResponse> {
  const headers: Record<string, string> = { Accept: "application/vnd.github+json" };
  const token = await setting("token", ctx);
  if (token) headers.Authorization = `Bearer ${token}`;
  const res = await mako.http.fetch({ url: API + path, method, headers });
  const status = res.status ?? 0;
  if (status >= 300) throw new Error(`GitHub answered ${status}`);
  return res.body ? (JSON.parse(res.body) as GitHubRunsResponse) : {};
}

async function loadRuns(mako: Mako, s: Pick<CIState, "repo" | "runs" | "error">, ctx: ScopeContext): Promise<void> {
  s.repo = await setting("repo", ctx);
  if (!s.repo) {
    s.runs = [];
    s.error = "Set the repository in Settings ▸ Plugins.";
    return;
  }
  try {
    const data = await github(mako, ctx, `/repos/${s.repo}/actions/runs?per_page=8`);
    s.runs = (data.workflow_runs ?? []).map((r) => ({
      id: r.id,
      name: r.name,
      branch: r.head_branch,
      number: r.run_number,
      status: r.conclusion || r.status,
      url: r.html_url,
    }));
    s.error = "";
    await ctx.storage.setItem(`runs:${s.repo}`, JSON.stringify(s.runs));
  } catch (e) {
    const kept = await ctx.storage.getItem(`runs:${s.repo}`);
    s.runs = kept.found && kept.value ? (JSON.parse(kept.value) as WorkflowRun[]) : [];
    const msg = e instanceof Error ? e.message : String(e);
    s.error = `${msg}${kept.found ? " (showing the runs last read)" : ""}`;
  }
}

async function load(mako: Mako, s: CIState, ctx: BlockContext): Promise<void> {
  await loadRuns(mako, s, ctx);
  const { value } = await ctx.storage.getItem(`note:${s.repo}`);
  s.note = value || "";
  const { sessions } = await mako.sessions.listSessions();
  s.working = (sessions ?? []).filter((x) => x.status === "working").length;
}

function render(s: CIState, ui: Ui): UiNode {
  const rows: UiNode[] = [
    ui.row([
      ui.icon("github", { tone: "muted" }),
      ui.text(s.repo || "No repository").weight("medium").grow(),
      ui.button("Refresh", { icon: "refresh-cw", onTap: ["refresh"] }),
    ], { gap: 8 }),
  ];
  if (s.error) rows.push(ui.text(s.error, { tone: "danger", size: "small" }));
  rows.push(ui.list(s.runs, (r) =>
    ui.row([
      ui.pill(r.status, { tone: tones[r.status] || "muted" }),
      ui.text(r.name).grow(),
      ui.chip(r.branch),
      ui.text(`#${r.number}`, { tone: "faint", size: "small" }),
    ], { key: r.id, gap: 8, onTap: ["open", r.id] })));
  if (s.note) rows.push(ui.text(s.note, { tone: "accent", size: "small" }));
  rows.push(ui.text(`${s.working} agent${s.working === 1 ? "" : "s"} at work on this node`, { tone: "faint", size: "small" }));
  return ui.column(rows, { gap: 8 });
}

const plugin: Plugin = {
  activate(mako) {
    mako.blocks.register<CIState>("ci", {
      state: { repo: "", runs: [], error: "", note: "", working: 0 },
      refresh: 60,
      subscribes: [{ topic: "settings.changed", reload: true }],
      load: (s, ctx) => load(mako, s, ctx),
      render,
      on: {
        refresh: (_s, ctx) => ctx.reload(),
        open: async (s, ctx, id: number) => {
          const run = s.runs.find((r) => r.id === id);
          if (run) await ctx.window.openUrl({ url: run.url });
        },
      },
    });
    mako.commands.register("rerun", async (ctx) => {
      const s: Pick<CIState, "repo" | "runs" | "error" | "note"> = { repo: "", runs: [], error: "", note: "" };
      await loadRuns(mako, s, ctx);
      const failed = s.runs.find((r) => r.status === "failure");
      if (!failed) {
        s.note = "No failed run to run again.";
      } else {
        await github(mako, ctx, `/repos/${s.repo}/actions/runs/${failed.id}/rerun`, "post");
        s.note = `Run #${failed.number} was started again.`;
      }
      await ctx.storage.setItem(`note:${s.repo}`, s.note);
      mako.blocks.reload("ci", ctx.scopeKey);
    });
  },
};

export default plugin;

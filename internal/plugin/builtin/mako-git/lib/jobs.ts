import type { JobStatus, Mako } from "@mako/plugin";
import { asRuntimeState, ensureJobs, settleBusy, type CoreJobMeta } from "./state.js";
import type { PanelState } from "./types.js";

// Only not-found is conclusive when the host rejects a lookup.
export async function jobStatus(mako: Mako, id: string): Promise<JobStatus | "not-found" | undefined> {
  try {
    return (await mako.jobs.get(id)).job?.status;
  } catch (err) {
    if (err instanceof mako.Error && err.code === "not-found") return "not-found";
    return undefined;
  }
}

// A terminal event may reach the plugin after the originating panel closes.
// Retire the job on that exact state even if the panel remounts without a load.
export class PanelJobs {
  private readonly awaitingEvent = new Map<string, { panel: PanelState; meta: CoreJobMeta }>();

  track(panel: PanelState, id: string, meta: CoreJobMeta): void {
    ensureJobs(panel)[id] = meta;
    this.awaitingEvent.set(id, { panel, meta });
  }

  finish(id: string): CoreJobMeta {
    const entry = this.awaitingEvent.get(id);
    if (!entry) return {};
    this.awaitingEvent.delete(id);
    delete asRuntimeState(entry.panel).jobs[id];
    settleBusy(entry.panel);
    return entry.meta;
  }

  async reconcile(panel: PanelState, mako: Mako): Promise<void> {
    const jobs = asRuntimeState(panel).jobs;
    const ids = Object.keys(jobs || {});
    if (!ids.length) return;
    await Promise.all(ids.map(async (id) => {
      const status = await jobStatus(mako, id);
      // A terminal event may still be queued. It owns the action metadata
      // until delivery, even after this job stops counting toward the spinner.
      if (status === "completed" || status === "failed" || status === "not-found") delete jobs[id];
      if (status === "not-found") this.awaitingEvent.delete(id);
    }));
    settleBusy(panel);
  }
}

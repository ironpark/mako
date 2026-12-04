package daemon

import (
	"context"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// persistResumeHint saves the latest OSC 7577 resume hint for session id into
// sessions.json so it survives both graceful restarts and unexpected crashes.
func (d *Daemon) persistResumeHint(id string, hint *resume.Hint) {
	if id == "" {
		return
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	cur, ok := d.saved[id]
	if !ok {
		return
	}
	if cur.ResumeHint.Equal(hint) {
		return
	}
	cur.ResumeHint = hint.Clone()
	d.saved[id] = cur
	if err := d.saveSessionsLocked(); err != nil {
		d.log.Warn("failed to persist session resume hint", "id", id, "err", err)
	}
}

// markSessionStoppedLocked clears WasRunning for a session that exited
// naturally (outside daemon shutdown) so it is not auto-restored on restart.
func (d *Daemon) markSessionStopped(id string) {
	if id == "" || d.shuttingDown.Load() {
		return
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	// If the session was already restarted by a concurrent caller, leave WasRunning true.
	if live, ok := d.sessions.get(id); ok && live.Info().GetState() == protocol.StateRunning {
		return
	}
	cur, ok := d.saved[id]
	if !ok || !cur.WasRunning {
		return
	}
	cur.WasRunning = false
	d.saved[id] = cur
	if err := d.saveSessionsLocked(); err != nil {
		d.log.Warn("failed to persist session stopped state", "id", id, "err", err)
	}
}

// captureSessionsForShutdown snapshots running sessions' effective resume hints
// (preferring OSC 7577 over foreground-process inspection) and marks them
// WasRunning=true before live PTY processes are terminated on daemon exit.
func (d *Daemon) captureSessionsForShutdown() {
	d.shuttingDown.Store(true)
	live := d.sessions.all()
	if len(live) == 0 {
		return
	}
	type snapshot struct {
		id      string
		running bool
		hint    *resume.Hint
	}
	snaps := make([]snapshot, 0, len(live))
	for _, s := range live {
		info := s.Info()
		if info.GetState() != protocol.StateRunning {
			continue
		}
		snaps = append(snaps, snapshot{
			id:      s.ID(),
			running: true,
			hint:    s.EffectiveResumeHint(),
		})
	}
	if len(snaps) == 0 {
		return
	}

	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	changed := false
	for _, snap := range snaps {
		cur, ok := d.saved[snap.id]
		if !ok {
			continue
		}
		if !cur.WasRunning {
			cur.WasRunning = true
			changed = true
		}
		if snap.hint != nil && !cur.ResumeHint.Equal(snap.hint) {
			cur.ResumeHint = snap.hint.Clone()
			changed = true
		}
		d.saved[snap.id] = cur
	}
	if changed {
		if err := d.saveSessionsLocked(); err != nil {
			d.log.Warn("failed to save session resume state on shutdown", "err", err)
		}
	}
}

// applyResumeHint evaluates a saved session's persisted ResumeHint against the
// daemon's declarative restore trust policy. When allowed, launch.Command and
// launch.Shown are replaced with the filtered argv and any valid reported cwd
// is returned. When refused or untrusted, launch is left unchanged (e.g.
// falling back to a plain shell).
func (d *Daemon) applyResumeHint(id string, req *protocol.OpenSession, launch *agentspec.Launch, previous savedSession, existed bool) (workDir string) {
	if !existed || previous.ResumeHint == nil || launch.IsACP() {
		return ""
	}
	cfg := d.followed().restore
	dec := resume.Evaluate(cfg, previous.ResumeHint, req.GetProject())
	if !dec.Allowed {
		d.log.Info("skipping untrusted resume hint",
			"id", id,
			"program", firstArg(previous.ResumeHint.Argv),
			"source", previous.ResumeHint.Source,
			"reason", dec.Reason,
		)
		return ""
	}
	launch.Command = slices.Clone(dec.Argv)
	launch.Shown = slices.Clone(dec.Argv)
	if dec.CWD != "" {
		if fi, err := os.Stat(dec.CWD); err == nil && fi.IsDir() {
			workDir = dec.CWD
		}
	}
	d.log.Info("resuming trusted program",
		"id", id,
		"rule", dec.MatchedRule,
		"program", firstArg(dec.Argv),
		"source", previous.ResumeHint.Source,
		"dropped_flags", dec.DroppedFlags,
	)
	return workDir
}

// autoRestoreSessions automatically restarts sessions that were running prior
// to a daemon restart when config.Restore.Enabled is true. Evaluation is
// fail-closed:
//   - If Restore.Enabled is false, nothing is started.
//   - Shell sessions with an allowed ResumeHint resume the trusted program with
//     filtered flags; if their ResumeHint is refused/untrusted (or absent),
//     they cleanly fall back to launching the plain shell.
//   - Non-shell sessions are only auto-started if their ResumeHint (or resolved
//     command when no hint is present) is explicitly allowed by a trust rule.
func (d *Daemon) autoRestoreSessions(ctx context.Context) {
	cfg := d.followed().restore
	if !cfg.Enabled {
		return
	}

	type candidate struct {
		id    string
		entry savedSession
	}
	d.sessionMu.Lock()
	var candidates []candidate
	for id, entry := range d.saved {
		if !entry.WasRunning {
			continue
		}
		if config.IsSSHNodeID(entry.Request.GetNodeId()) {
			continue
		}
		if _, live := d.sessions.get(id); live {
			continue
		}
		candidates = append(candidates, candidate{id: id, entry: entry})
	}
	d.sessionMu.Unlock()

	if len(candidates) == 0 {
		return
	}
	configured := d.agents()
	for _, c := range candidates {
		if ctx.Err() != nil {
			return
		}
		if !d.shouldAutoRestore(cfg, c.id, c.entry, configured) {
			continue
		}
		if _, err := d.startSession(ctx, c.id, c.entry.Request); err != nil {
			d.log.Warn("auto-restore session failed", "id", c.id, "agent", c.entry.Request.GetAgent(), "err", err)
		}
	}
}

func (d *Daemon) shouldAutoRestore(cfg config.Restore, id string, entry savedSession, configured map[string]agentspec.Agent) bool {
	agentName := entry.Request.GetAgent()
	isShell := agentName == "" || agentName == agentspec.ShellName

	if entry.ResumeHint != nil {
		dec := resume.Evaluate(cfg, entry.ResumeHint, entry.Request.GetProject())
		if dec.Allowed {
			return true
		}
		if isShell {
			// Shell sessions with an untrusted/refused hint cleanly fall back
			// to a plain shell without executing the untrusted program.
			d.log.Info("auto-restore falling back to plain shell",
				"id", id,
				"program", firstArg(entry.ResumeHint.Argv),
				"reason", dec.Reason,
			)
			return true
		}
		d.log.Info("auto-restore skipped untrusted session",
			"id", id,
			"agent", agentName,
			"reason", dec.Reason,
		)
		return false
	}

	if isShell {
		return true
	}

	// Non-shell session with no ResumeHint: evaluate its resolved launch
	// command against trust rules (fail-closed if no rule matches).
	launch, err := agentspec.ResolveWith(agentName, entry.Request.GetProfile(), entry.Request.GetArgs(), entry.Request.GetEnv(), agentspec.ResolveOptions{
		Model:   entry.Request.GetModel(),
		Effort:  entry.Request.GetEffort(),
		Yolo:    entry.Request.Yolo,
		WorkDir: entry.Request.GetProject(),
	}, configured)
	if err != nil || len(launch.Command) == 0 {
		return false
	}
	dec := resume.Evaluate(cfg, &resume.Hint{
		Argv:   launch.Command,
		CWD:    entry.Request.GetProject(),
		Source: resume.SourceOSC7577,
	}, entry.Request.GetProject())
	if !dec.Allowed {
		d.log.Info("auto-restore skipped untrusted agent session",
			"id", id,
			"agent", agentName,
			"reason", dec.Reason,
		)
		return false
	}
	return true
}

func firstArg(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return argv[0]
}

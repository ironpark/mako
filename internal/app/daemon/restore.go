package daemon

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type autoRestoreCtxKey struct{}

func withAutoRestore(ctx context.Context) context.Context {
	return context.WithValue(ctx, autoRestoreCtxKey{}, true)
}

func isAutoRestoring(ctx context.Context) bool {
	v, _ := ctx.Value(autoRestoreCtxKey{}).(bool)
	return v
}

func isShellAgent(agent string) bool {
	return agent == "" || agent == agentspec.ShellName
}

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
		id       string
		running  bool
		restored bool
		hint     *resume.Hint
	}
	snaps := make([]snapshot, 0, len(live))
	for _, s := range live {
		info := s.Info()
		if info.GetState() != protocol.StateRunning {
			continue
		}
		snaps = append(snaps, snapshot{
			id:       s.ID(),
			running:  true,
			restored: s.Restored(),
			hint:     s.EffectiveResumeHint(),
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
		if snap.hint != nil {
			if !cur.ResumeHint.Equal(snap.hint) {
				cur.ResumeHint = snap.hint.Clone()
				changed = true
			}
		} else if !snap.restored && cur.ResumeHint != nil {
			cur.ResumeHint = nil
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

// filterAutoRestoreAgentLaunch applies declarative restore flag filtering to a
// non-shell native agent's resolved launch command during auto-restore, before
// MCP, live, Codex bridge, and conversation wiring are appended. This ensures
// dropped flags (such as --dangerously-skip-permissions) are stripped without
// clobbering daemon-managed agent setup.
func (d *Daemon) filterAutoRestoreAgentLaunch(ctx context.Context, id string, req *protocol.OpenSession, launch *agentspec.Launch, previous savedSession) error {
	if !isAutoRestoring(ctx) || isShellAgent(req.GetAgent()) || len(launch.Command) == 0 {
		return nil
	}
	cfg := d.followed().restore
	dec := resume.Evaluate(cfg, &resume.Hint{
		Argv:   launch.Command,
		CWD:    req.GetProject(),
		Source: resume.SourceOSC7577,
	}, req.GetProject())
	if !dec.Allowed {
		d.log.Info("auto-restore blocked untrusted agent launch",
			"id", id,
			"agent", req.GetAgent(),
			"program", firstArg(launch.Command),
			"reason", dec.Reason,
		)
		return fmt.Errorf("auto-restore refused for agent %q: %s", req.GetAgent(), dec.Reason)
	}
	launch.Command = slices.Clone(dec.Argv)
	if len(dec.DroppedFlags) > 0 {
		d.log.Info("filtered auto-restore agent flags",
			"id", id,
			"agent", req.GetAgent(),
			"rule", dec.MatchedRule,
			"dropped_flags", dec.DroppedFlags,
		)
	}
	return nil
}

// applyResumeHint evaluates a saved shell session's persisted ResumeHint
// against the daemon's declarative restore trust policy. Command replacement is
// restricted to shell sessions so native-agent MCP, Codex bridge, and
// conversation wiring are never clobbered. When sandboxed (box != nil), any
// reported cwd must stay within sbRoots. When refused or untrusted, launch is
// left unchanged (falling back to a plain shell).
func (d *Daemon) applyResumeHint(id string, req *protocol.OpenSession, launch *agentspec.Launch, previous savedSession, existed bool, box *sandbox.Spec, sbRoots []string) (workDir string, appliedHint *resume.Hint) {
	if !existed || previous.ResumeHint == nil || launch.IsACP() || !isShellAgent(req.GetAgent()) {
		return "", nil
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
		return "", nil
	}
	if dec.CWD != "" {
		fi, err := os.Stat(dec.CWD)
		if err != nil || !fi.IsDir() {
			d.log.Info("skipping resume hint with non-existent working directory",
				"id", id,
				"cwd", dec.CWD,
			)
			return "", nil
		}
		if box != nil && !withinAnySandboxRoot(dec.CWD, sbRoots) {
			d.log.Warn("skipping resume hint with working directory outside sandbox roots",
				"id", id,
				"cwd", dec.CWD,
			)
			return "", nil
		}
		workDir = dec.CWD
	}
	launch.Command = slices.Clone(dec.Argv)
	launch.Shown = slices.Clone(dec.Argv)
	appliedHint = &resume.Hint{
		Argv:      slices.Clone(dec.Argv),
		CWD:       workDir,
		Source:    previous.ResumeHint.Source,
		UpdatedAt: previous.ResumeHint.UpdatedAt,
	}
	d.log.Info("resuming trusted program",
		"id", id,
		"rule", dec.MatchedRule,
		"program", firstArg(dec.Argv),
		"source", previous.ResumeHint.Source,
		"dropped_flags", dec.DroppedFlags,
	)
	return workDir, appliedHint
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
		if _, err := d.startSession(withAutoRestore(ctx), c.id, c.entry.Request); err != nil {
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

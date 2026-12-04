package daemon

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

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

func hasConfiguredSecretRefs(name, profile string, reqEnv map[string]string, configured map[string]agentspec.Agent) bool {
	if name == "" {
		name = agentspec.ShellName
	}
	a, ok := agentspec.Lookup(name, configured)
	if !ok {
		return false
	}
	refs := config.AgentSecretRefs(a, profile)
	for k := range reqEnv {
		delete(refs, k)
	}
	return len(refs) > 0
}

// flagNamesOnly strips values from dropped flag tokens before logging so
// sensitive argument values (tokens, passwords, keys) never appear in logs.
func flagNamesOnly(dropped []string) []string {
	if len(dropped) == 0 {
		return nil
	}
	out := make([]string, 0, len(dropped))
	for _, tok := range dropped {
		if len(tok) == 0 || (tok[0] != '-' && tok[0] != '+') {
			continue
		}
		name, _, _ := strings.Cut(tok, "=")
		out = append(out, name)
	}
	return out
}

const hintSaveDebounce = 250 * time.Millisecond

func (d *Daemon) scheduleHintSave() {
	d.hintSaveMu.Lock()
	defer d.hintSaveMu.Unlock()
	d.hintSaveDirty = true
	if d.hintSaveTimer != nil {
		return
	}
	d.hintSaveTimer = time.AfterFunc(hintSaveDebounce, func() {
		d.flushHintSave()
	})
}

func (d *Daemon) flushHintSave() {
	d.hintSaveMu.Lock()
	if d.hintSaveTimer != nil {
		d.hintSaveTimer.Stop()
		d.hintSaveTimer = nil
	}
	if !d.hintSaveDirty {
		d.hintSaveMu.Unlock()
		return
	}
	d.hintSaveDirty = false
	d.hintSaveMu.Unlock()

	d.sessionMu.Lock()
	err := d.saveSessionsLocked()
	d.sessionMu.Unlock()
	if err != nil {
		d.log.Warn("failed to persist session resume hint", "err", err)
		// Retain dirty state so a subsequent update or shutdown flushes again.
		d.hintSaveMu.Lock()
		d.hintSaveDirty = true
		d.hintSaveMu.Unlock()
	}
}

// persistResumeHint validates and saves the latest OSC 7577 resume hint for
// session id into sessions.json off the PTY pump path. When restore is disabled
// or the hint does not satisfy any trust rule, nothing is persisted so raw
// command arguments or secrets are never journaled to disk.
func (d *Daemon) persistResumeHint(id string, hint *resume.Hint) {
	if id == "" {
		return
	}
	cfg := d.followed().restore
	if !cfg.Enabled {
		return
	}

	d.sessionMu.Lock()
	cur, ok := d.saved[id]
	if !ok {
		d.sessionMu.Unlock()
		return
	}
	project := cur.Request.GetProject()
	if project == "" {
		project = cur.Info.GetProject()
	}
	isShell := isShellAgent(cur.Request.GetAgent())
	d.sessionMu.Unlock()

	if !isShell {
		return
	}

	var sanitized *resume.Hint
	if hint != nil {
		dec := resume.Evaluate(cfg, hint, project)
		if !dec.Allowed {
			// Do not persist untrusted/refused raw argv (may contain secrets).
			return
		}
		sanitized = &resume.Hint{
			Argv:      slices.Clone(dec.Argv),
			CWD:       dec.CWD,
			Source:    hint.Source,
			UpdatedAt: hint.UpdatedAt,
		}
	}

	d.sessionMu.Lock()
	cur, ok = d.saved[id]
	if !ok {
		d.sessionMu.Unlock()
		return
	}
	if cur.ResumeHint.Equal(sanitized) {
		d.sessionMu.Unlock()
		return
	}
	cur.ResumeHint = sanitized
	d.saved[id] = cur
	d.sessionMu.Unlock()

	d.scheduleHintSave()
}

// markSessionStopped clears WasRunning and any stale ResumeHint for a session
// that exited naturally (outside graceful daemon shutdown) so it is not
// auto-restored or resumed with a stale program later.
func (d *Daemon) markSessionStopped(id string) {
	if id == "" || d.exitingForShutdown.Load() {
		return
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	// If the session was already restarted by a concurrent caller, leave state intact.
	if live, ok := d.sessions.get(id); ok && live.Info().GetState() == protocol.StateRunning {
		return
	}
	cur, ok := d.saved[id]
	if !ok {
		return
	}
	if !cur.WasRunning && cur.ResumeHint == nil && !cur.Restored && cur.WorkDir == "" {
		return
	}
	cur.WasRunning = false
	cur.ResumeHint = nil
	cur.Restored = false
	cur.WorkDir = ""
	d.saved[id] = cur
	if err := d.saveSessionsLocked(); err != nil {
		d.log.Warn("failed to persist session stopped state", "id", id, "err", err)
	}
}

// captureSessionsForShutdown snapshots running sessions' trusted, filtered
// resume hints (preferring OSC 7577 over foreground-process inspection) and
// marks them WasRunning=true before live PTY processes are detached or
// terminated on daemon exit. When Restore.Enabled is false, no foreground
// inspection or hint persistence is performed.
func (d *Daemon) captureSessionsForShutdown() {
	d.exitingForShutdown.Store(true)
	d.flushHintSave()

	d.sessionMu.Lock()
	killMode := d.shuttingDown
	d.sessionMu.Unlock()
	if killMode {
		return
	}

	cfg := d.followed().restore
	live := d.sessions.all()
	if len(live) == 0 {
		return
	}
	type snapshot struct {
		id       string
		project  string
		isShell  bool
		restored bool
		hint     *resume.Hint
	}
	snaps := make([]snapshot, 0, len(live))
	for _, s := range live {
		info := s.Info()
		if info.GetState() != protocol.StateRunning {
			continue
		}
		isShell := isShellAgent(info.GetAgent())
		var hint *resume.Hint
		// Only inspect foreground processes or persist hints when restore is
		// explicitly enabled, and evaluate against trust rules before saving so
		// unfiltered command arguments/secrets never hit disk.
		if cfg.Enabled && isShell {
			if raw := s.EffectiveResumeHint(); raw != nil {
				if dec := resume.Evaluate(cfg, raw, info.GetProject()); dec.Allowed {
					hint = &resume.Hint{
						Argv:      slices.Clone(dec.Argv),
						CWD:       dec.CWD,
						Source:    raw.Source,
						UpdatedAt: raw.UpdatedAt,
					}
				}
			}
		}
		snaps = append(snaps, snapshot{
			id:       s.ID(),
			project:  info.GetProject(),
			isShell:  isShell,
			restored: s.Restored(),
			hint:     hint,
		})
	}
	if len(snaps) == 0 {
		return
	}

	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if d.shuttingDown {
		return
	}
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
		if cfg.Enabled && snap.isShell {
			if snap.hint != nil {
				if !cur.ResumeHint.Equal(snap.hint) {
					cur.ResumeHint = snap.hint.Clone()
					changed = true
				}
			} else if !snap.restored && cur.ResumeHint != nil {
				cur.ResumeHint = nil
				changed = true
			}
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
	if names := flagNamesOnly(dec.DroppedFlags); len(names) > 0 {
		d.log.Info("filtered auto-restore agent flags",
			"id", id,
			"agent", req.GetAgent(),
			"rule", dec.MatchedRule,
			"dropped_flags", names,
		)
	}
	return nil
}

// applyResumeHint evaluates a saved shell session's persisted ResumeHint
// against the daemon's declarative restore trust policy during automatic boot
// restore. Command replacement is restricted to auto-restoring shell sessions
// without secret references so manual resume/attach never replays stale hints
// and secrets granted to a shell consumer are never passed to another binary.
func (d *Daemon) applyResumeHint(ctx context.Context, id string, req *protocol.OpenSession, launch *agentspec.Launch, previous savedSession, existed, launchHasSecrets bool, box *sandbox.Spec, sbRoots []string) (workDir string, appliedHint *resume.Hint) {
	if !isAutoRestoring(ctx) || !existed || previous.ResumeHint == nil || launch.IsACP() || !isShellAgent(req.GetAgent()) {
		return "", nil
	}
	if launchHasSecrets {
		d.log.Warn("skipping resume hint command replacement on shell with secret references",
			"id", id,
			"program", firstArg(previous.ResumeHint.Argv),
		)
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
		"dropped_flags", flagNamesOnly(dec.DroppedFlags),
	)
	return workDir, appliedHint
}

// autoRestoreSessions automatically restarts sessions that were running prior
// to a daemon restart/reboot when config.Restore.Enabled is true. Evaluation is
// fail-closed:
//   - If Restore.Enabled is false, nothing is started.
//   - Shell sessions with an allowed ResumeHint resume the trusted program with
//     filtered flags; if their ResumeHint is refused/untrusted (or absent),
//     they cleanly fall back to launching an interactive plain shell with no
//     one-shot request arguments.
//   - Non-shell sessions are only auto-started if their resolved launch command
//     is explicitly allowed by a trust rule.
func (d *Daemon) autoRestoreSessions(ctx context.Context) {
	cfg := d.followed().restore
	if !cfg.Enabled {
		return
	}

	type candidate struct {
		id   string
		req  *protocol.OpenSession
		hint *resume.Hint
	}
	d.sessionMu.Lock()
	var candidates []candidate
	for id, entry := range d.saved {
		if !entry.WasRunning || entry.Request == nil {
			continue
		}
		if config.IsSSHNodeID(entry.Request.GetNodeId()) {
			continue
		}
		if _, live := d.sessions.get(id); live {
			continue
		}
		candidates = append(candidates, candidate{
			id:   id,
			req:  proto.CloneOf(entry.Request),
			hint: entry.ResumeHint.Clone(),
		})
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
		allow, fallbackPlainShell := d.shouldAutoRestore(cfg, c.id, c.req, c.hint, configured)
		if !allow {
			continue
		}
		// Re-verify under sessionMu immediately before starting so a session
		// closed or stopped by the user during boot is never recreated.
		d.sessionMu.Lock()
		cur, exists := d.saved[c.id]
		_, alreadyLive := d.sessions.get(c.id)
		stillEligible := exists && !alreadyLive && cur.WasRunning && !d.shuttingDown
		d.sessionMu.Unlock()
		if !stillEligible {
			continue
		}

		reqToStart := proto.CloneOf(c.req)
		if fallbackPlainShell && len(reqToStart.Args) > 0 {
			// Never re-execute one-shot shell command arguments on fallback.
			reqToStart.Args = nil
		}
		if _, err := d.startSession(withAutoRestore(ctx), c.id, reqToStart); err != nil {
			d.log.Warn("auto-restore session failed", "id", c.id, "agent", reqToStart.GetAgent(), "err", err)
		}
	}
}

func (d *Daemon) shouldAutoRestore(cfg config.Restore, id string, req *protocol.OpenSession, hint *resume.Hint, configured map[string]agentspec.Agent) (allow bool, fallbackPlainShell bool) {
	if req == nil {
		return false, false
	}
	agentName := req.GetAgent()
	isShell := isShellAgent(agentName)

	if isShell {
		if hint != nil {
			dec := resume.Evaluate(cfg, hint, req.GetProject())
			if dec.Allowed {
				return true, false
			}
			// Shell sessions with an untrusted/refused hint cleanly fall back
			// to an interactive plain shell without executing the untrusted
			// program or one-shot shell request arguments.
			d.log.Info("auto-restore falling back to plain shell",
				"id", id,
				"program", firstArg(hint.Argv),
				"reason", dec.Reason,
			)
			return true, true
		}
		return true, true
	}

	// Non-shell session: always evaluate its resolved launch command against
	// trust rules (never an untrusted child process ResumeHint).
	launch, err := agentspec.ResolveWith(agentName, req.GetProfile(), req.GetArgs(), req.GetEnv(), agentspec.ResolveOptions{
		Model:   req.GetModel(),
		Effort:  req.GetEffort(),
		Yolo:    req.Yolo,
		WorkDir: req.GetProject(),
	}, configured)
	if err != nil || len(launch.Command) == 0 {
		return false, false
	}
	dec := resume.Evaluate(cfg, &resume.Hint{
		Argv:   launch.Command,
		CWD:    req.GetProject(),
		Source: resume.SourceOSC7577,
	}, req.GetProject())
	if !dec.Allowed {
		d.log.Info("auto-restore skipped untrusted agent session",
			"id", id,
			"agent", agentName,
			"reason", dec.Reason,
		)
		return false, false
	}
	return true, false
}

func firstArg(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return argv[0]
}

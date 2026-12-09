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
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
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

	if err := d.flushSessions(); err != nil {
		d.log.Warn("failed to persist session resume hint", "err", err)
		// Retain dirty state so a subsequent update or shutdown flushes again.
		d.hintSaveMu.Lock()
		d.hintSaveDirty = true
		d.hintSaveMu.Unlock()
	}
}

// persistResumeHint validates and routes the latest OSC 7577 resume hint for
// run through the dual-phase RunSetHint sink:
//   - Pre-commit (PhaseStarting): stages into run.stagedHint (HintSlot{Set: true, Hint: sanitized})
//     so CommitRun preserves early set/clear hints and AbortRun discards them.
//   - Live (PhaseLive): updates Record.Restore.Hint and schedules a debounced flush.
//   - Stale run: no-op.
func (d *Daemon) persistResumeHint(run *sessionstore.Run, hint *resume.Hint) {
	if run == nil {
		return
	}
	cfg := d.followed().restore
	if !cfg.Enabled {
		return
	}
	rp := run.Persist()
	project := rp.Place.Project
	if project == "" {
		project = rp.Launch.Request.GetProject()
	}
	if !isShellAgent(rp.Launch.Agent) {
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

	accepted, changed := d.storeSessions().RunSetHint(run, sanitized)
	if accepted && changed && run.Phase() == sessionstore.PhaseLive {
		d.scheduleHintSave()
	}
}

// captureSessionsForShutdown snapshots running sessions' trusted, filtered
// resume hints (preferring OSC 7577 over foreground-process inspection) and
// marks them WasRunning=true before live PTY processes are detached or
// terminated on daemon exit.
func (d *Daemon) captureSessionsForShutdown() {
	d.exitingForShutdown.Store(true)
	d.flushHintSave()

	if d.storeSessions().IsShuttingDown() {
		return
	}

	cfg := d.followed().restore
	live := d.sessions.all()
	if len(live) == 0 {
		return
	}
	snaps := make([]sessionstore.ShutdownSnapshot, 0, len(live))
	for _, s := range live {
		if rp, ok := d.storeSessions().RunPersist(s.ID()); !ok || rp.Phase != sessionstore.PhaseLive {
			continue
		}
		info := s.Info()
		if info.GetState() != protocol.StateRunning {
			continue
		}
		isShell := isShellAgent(info.GetAgent())
		var hint *resume.Hint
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
		snaps = append(snaps, sessionstore.ShutdownSnapshot{
			SessionID:  s.ID(),
			IsShell:    isShell,
			Restored:   s.Restored(),
			Hint:       hint,
			RestoreCfg: cfg.Enabled,
		})
	}
	d.storeSessions().CaptureShutdown(snaps)
}

func (d *Daemon) filterAutoRestoreAgentLaunch(ctx context.Context, id string, req *protocol.OpenSession, launch *agentspec.Launch, _ *sessionstore.Record) error {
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
	if launch.Protocol == agentspec.ProtocolOMPRPC {
		i := slices.Index(launch.Command, "--")
		if i < 0 {
			i = len(launch.Command)
		}
		// Restore filtering must not strip the daemon-managed mode, or
		// confuse a positional "--mode" with an actual launch flag.
		if !slices.Contains(launch.Command[1:i], "--mode") {
			launch.Command = slices.Insert(launch.Command, i, "--mode", "rpc-ui")
		}
	}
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
func (d *Daemon) applyResumeHint(ctx context.Context, id string, req *protocol.OpenSession, launch *agentspec.Launch, previous *sessionstore.Record, existed, launchHasSecrets bool, box *sandbox.Spec, sbRoots []string) (workDir string, appliedHint *resume.Hint) {
	if !isAutoRestoring(ctx) || !existed || previous == nil || previous.Restore.Hint == nil || launch.IsACP() || !isShellAgent(req.GetAgent()) {
		return "", nil
	}
	prevHint := previous.Restore.Hint
	if launchHasSecrets {
		d.log.Warn("skipping resume hint command replacement on shell with secret references",
			"id", id,
			"program", firstArg(prevHint.Argv),
		)
		return "", nil
	}
	cfg := d.followed().restore
	dec := resume.Evaluate(cfg, prevHint, req.GetProject())
	if !dec.Allowed {
		d.log.Info("skipping untrusted resume hint",
			"id", id,
			"program", firstArg(prevHint.Argv),
			"source", prevHint.Source,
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
		Source:    prevHint.Source,
		UpdatedAt: prevHint.UpdatedAt,
	}
	d.log.Info("resuming trusted program",
		"id", id,
		"rule", dec.MatchedRule,
		"program", firstArg(dec.Argv),
		"source", prevHint.Source,
		"dropped_flags", flagNamesOnly(dec.DroppedFlags),
	)
	return workDir, appliedHint
}

// autoRestoreSessions automatically restarts sessions that were running prior
// to a daemon restart/reboot when config.Restore.Enabled is true.
// Collects (SessionID, ExpectedRev) tickets and re-verifies Record.Rev and
// current Record.Def.Request inside TryAcquireLease (closing #187-1).
func (d *Daemon) autoRestoreSessions(ctx context.Context) {
	cfg := d.followed().restore
	if !cfg.Enabled {
		return
	}

	tickets := d.storeSessions().RestoreTickets()
	if len(tickets) == 0 {
		return
	}
	configured := d.agents()
	for _, ticket := range tickets {
		if ctx.Err() != nil {
			return
		}
		lease, ok, err := d.storeSessions().TryAcquireLease(ticket.SessionID, sessionstore.LeaseRestore)
		if err != nil || !ok {
			continue
		}
		cur, exists := d.storeSessions().Get(ticket.SessionID)
		_, alreadyLive := d.sessions.get(ticket.SessionID)
		if !exists || alreadyLive ||
			cur.Rev != ticket.ExpectedRev ||
			!cur.Restore.WasRunning ||
			cur.Def.Request == nil ||
			config.IsSSHNodeID(cur.Def.NodeID) ||
			config.IsSSHNodeID(cur.Def.Request.GetNodeId()) ||
			d.storeSessions().HasRun(ticket.SessionID) ||
			d.storeSessions().IsShuttingDown() {
			lease.Release()
			continue
		}
		allow, fallbackPlainShell := d.shouldAutoRestore(cfg, cur.ID, cur, configured)
		if !allow {
			lease.Release()
			continue
		}
		reqToStart := proto.CloneOf(cur.Def.Request)
		if fallbackPlainShell && len(reqToStart.Args) > 0 {
			reqToStart.Args = nil
		}
		if _, err := d.startSessionWithLease(withAutoRestore(ctx), lease, reqToStart, cur.Def.ParentID, cur.Def.ParentNodeID, ""); err != nil {
			d.log.Warn("auto-restore session failed", "id", cur.ID, "agent", reqToStart.GetAgent(), "err", err)
		}
		lease.Release()
	}
}

func (d *Daemon) shouldAutoRestore(cfg config.Restore, id string, rec *sessionstore.Record, configured map[string]agentspec.Agent) (allow bool, fallbackPlainShell bool) {
	req, hint := rec.Def.Request, rec.Restore.Hint
	agentName := req.GetAgent()
	isShell := isShellAgent(agentName)

	if isShell {
		if hint != nil {
			dec := resume.Evaluate(cfg, hint, req.GetProject())
			if dec.Allowed {
				return true, false
			}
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
	launch, err := recordResolveLaunch(rec, req, req.GetEnv(), configured)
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

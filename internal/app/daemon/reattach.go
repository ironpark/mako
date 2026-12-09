package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// reattachCores groups the two Codex controllers under one durable owner.
// Stale generations have independent deadlines, as do unrelated sessions.
func (d *Daemon) reattachCores(ctx context.Context, run string) (map[string]bool, []corewire.Metadata, []corewire.Metadata, error) {
	return d.reattachCoresWithLegacy(ctx, run, "")
}

func (d *Daemon) reattachCoresWithLegacy(ctx context.Context, run, legacyRun string) (map[string]bool, []corewire.Metadata, []corewire.Metadata, error) {
	allRuns := d.storeSessions().AllRuns()
	runsByID := make(map[string]sessionstore.RunPersist, len(allRuns))
	for _, rp := range allRuns {
		runsByID[rp.SessionID] = rp
	}
	if _, err := makoenv.EnsureCoreSocketDir(run); err != nil {
		return nil, nil, nil, err
	}
	owned := make(map[string][]corewire.Metadata)
	corruptFiles := make(map[string]error)
	metaRun := make(map[string]string)
	var orphans []corewire.Metadata
	metaKey := func(sessionID, runID string) string { return sessionID + "\x00" + runID }
	scanDir := func(scanRun string, ignoreMissing bool) error {
		paths, err := os.ReadDir(filepath.Join(scanRun, "cores"))
		if err != nil {
			if os.IsNotExist(err) || ignoreMissing {
				return nil
			}
			return err
		}
		for _, path := range paths {
			if !path.Type().IsRegular() || filepath.Ext(path.Name()) != ".json" {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(scanRun, "cores", path.Name()))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				corruptFiles[path.Name()] = err
				d.log.Warn("ignoring unreadable core metadata during boot", "file", path.Name(), "err", err)
				continue
			}
			var m corewire.Metadata
			if err := json.Unmarshal(raw, &m); err != nil {
				corruptFiles[path.Name()] = err
				d.log.Warn("ignoring corrupt core metadata during boot", "file", path.Name(), "err", err)
				continue
			}
			key, err := corewire.FileKey(m.SessionID, m.RunID)
			if err != nil || key+".json" != path.Name() {
				corruptFiles[path.Name()] = fmt.Errorf("core identity mismatch: %s", path.Name())
				d.log.Warn("ignoring mismatched core metadata during boot", "file", path.Name(), "session", m.SessionID, "run", m.RunID)
				continue
			}
			mk := metaKey(m.SessionID, m.RunID)
			if _, seen := metaRun[mk]; seen {
				continue
			}
			metaRun[mk] = scanRun
			if rp, ok := runsByID[m.SessionID]; ok && (m.RunID == rp.Exec.RunID || m.RunID == rp.Exec.CodexRunID) {
				owned[m.SessionID] = append(owned[m.SessionID], m)
			} else {
				orphans = append(orphans, m)
			}
		}
		return nil
	}
	if err := scanDir(run, false); err != nil {
		return nil, nil, nil, err
	}
	if legacyRun != "" && legacyRun != run && makoenv.IsSecureExistingDir(legacyRun) && makoenv.IsSecureExistingDir(filepath.Join(legacyRun, "cores")) {
		_ = scanDir(legacyRun, true)
	}

	liveIDs := make(map[string]bool)
	var live, quarantine []corewire.Metadata
	var mu sync.Mutex
	var wg sync.WaitGroup
	var journalErr error
	var finished []string
	probe := func(id string, rp sessionstore.RunPersist, hasRun bool, metas []corewire.Metadata) {
		wg.Go(func() {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			rec, _ := d.storeSessions().Get(id)
			running, err := d.recoverCoreSession(probeCtx, run, metaRun, id, rec, rp, hasRun, metas)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				d.log.Warn("core recovery deferred", "session", id, "err", err)
				d.noteRecoveryErr(id, err)
				quarantine = append(quarantine, metas...)
				if len(metas) == 0 && hasRun && rp.Exec.DialsEndpoint() && (rp.Phase == sessionstore.PhaseLive || errors.Is(err, errSandboxEndpoint) || errors.Is(err, errEndpointSessionCore)) {
					quarantine = append(quarantine, corewire.Metadata{SessionID: id, ACP: rp.Exec.ACP})
				} else if len(metas) == 0 {
					journalErr = errors.Join(journalErr, err)
				}
			} else if running {
				liveIDs[id] = true
				live = append(live, metas...)
			} else if hasRun {
				finished = append(finished, id)
			}
		})
	}
	for id, rp := range runsByID {
		var corruptErr error
		for _, runID := range []string{rp.Exec.RunID, rp.Exec.CodexRunID} {
			if runID == "" {
				continue
			}
			if key, err := corewire.FileKey(id, runID); err == nil {
				if cerr, bad := corruptFiles[key+".json"]; bad {
					corruptErr = errors.Join(corruptErr, cerr)
				}
			}
		}
		if corruptErr != nil {
			d.log.Warn("core metadata corrupt; quarantining session", "session", id, "err", corruptErr)
			quarantine = append(quarantine, owned[id]...)
			for _, runID := range []string{rp.Exec.RunID, rp.Exec.CodexRunID} {
				if runID != "" {
					quarantine = append(quarantine, corewire.Metadata{SessionID: id, RunID: runID, ACP: rp.Exec.ACP})
				}
			}
			continue
		}
		probe(id, rp, true, owned[id])
	}
	for _, m := range orphans {
		probe(m.SessionID, sessionstore.RunPersist{}, false, []corewire.Metadata{m})
	}
	wg.Wait()

	protected := maps.Clone(liveIDs)
	for _, m := range quarantine {
		protected[m.SessionID] = true
	}
	for _, id := range finished {
		if !protected[id] {
			journalErr = errors.Join(journalErr, cleanupRecoveredFiles(run, id, runsByID[id], owned[id]))
			if legacyRun != "" && legacyRun != run {
				journalErr = errors.Join(journalErr, cleanupRecoveredFiles(legacyRun, id, runsByID[id], owned[id]))
			}
		}
	}
	return liveIDs, live, quarantine, errors.Join(journalErr, ctx.Err())
}

func (d *Daemon) noteRecoveryErr(id string, err error) {
	d.auxMu.Lock()
	defer d.auxMu.Unlock()
	if d.recoveryErrs == nil {
		d.recoveryErrs = map[string]error{}
	}
	d.recoveryErrs[id] = err
}

func (d *Daemon) unresolvedIntentError(id, intent string) error {
	d.auxMu.Lock()
	why := d.recoveryErrs[id]
	d.auxMu.Unlock()
	if why != nil {
		return fmt.Errorf("session %q has unresolved core intent %q: boot could not recover it: %w", id, intent, why)
	}
	return fmt.Errorf("session %q has unresolved core intent %q", id, intent)
}

type bootController struct {
	meta        corewire.Metadata
	runDir      string
	client      *core.Client
	stopTimeout func() bool
}

func (b *bootController) release() {
	if b.client != nil {
		b.stopTimeout()
		_ = b.client.Detach()
	}
}

func (d *Daemon) recoverCoreSession(ctx context.Context, run string, metaRun map[string]string, id string, rec *sessionstore.Record, rp sessionstore.RunPersist, hasRun bool, metas []corewire.Metadata) (bool, error) {
	var pty, server, acpPeer *bootController
	var controllers []*bootController
	defer func() {
		for _, b := range controllers {
			b.release()
		}
	}()
	var exitCode *int64
	for _, m := range metas {
		if m.ProtoVersion != corewire.ProtoVersion || (m.Mode != corewire.ModePTY && m.Mode != corewire.ModeExec && m.Mode != corewire.ModeStdio) {
			return false, fmt.Errorf("unsupported core version %d or mode %q", m.ProtoVersion, m.Mode)
		}
		mRun := run
		if r := metaRun[m.SessionID+"\x00"+m.RunID]; r != "" {
			mRun = r
		}
		addr, err := corewire.SocketAddr(mRun, id, m.RunID)
		if err != nil {
			return false, err
		}
		c, err := core.DialAddr(ctx, addr, m.Token, id, m.RunID)
		if err != nil {
			if corewire.IsMissingEndpoint(err) && coreGone(m.CorePID) {
				if m.Exited && (m.Mode == corewire.ModePTY || m.Role == "acp") {
					exitCode = new(m.ExitCode)
				}
				continue
			}
			return false, err
		}
		b := &bootController{meta: m, runDir: mRun, client: c, stopTimeout: context.AfterFunc(ctx, func() { _ = c.Detach() })}
		controllers = append(controllers, b)
		h := c.Hello()
		if h.ProtoVersion != corewire.ProtoVersion || h.Mode != m.Mode {
			return false, fmt.Errorf("core HELLO does not match metadata")
		}
		if !hasRun {
			continue
		}
		switch {
		case m.RunID == rp.Exec.RunID && m.Role == "acp" && (m.Mode == corewire.ModeStdio || m.Mode == corewire.ModeExec):
			acpPeer = b
			if h.Exited {
				exitCode = new(h.ExitCode)
			}
		case m.RunID == rp.Exec.RunID && m.Mode == corewire.ModePTY:
			pty = b
			if h.Exited {
				exitCode = new(h.ExitCode)
			}
		case m.RunID == rp.Exec.CodexRunID && m.Mode == corewire.ModeExec && m.Role == "codex-server":
			server = b
		default:
			return false, fmt.Errorf("unexpected mode for run %s", m.RunID)
		}
	}
	phase := sessionstore.RunPhase("")
	if hasRun {
		phase = rp.Phase
	}
	switch phase {
	case sessionstore.PhaseLive, sessionstore.PhaseStarting:
		if exitCode == nil && (acpPeer != nil || rp.Exec.DialsEndpoint()) {
			if acpPeer == nil || acpPeer.meta.ACP != nil && ((acpPeer.meta.Mode == corewire.ModeStdio && acpPeer.client.Hello().HasCheckpoint) || (acpPeer.meta.Mode == corewire.ModeExec && acpPeer.meta.ACP.AgentSessionID != "")) {
				return d.restoreACP(ctx, run, id, rec, rp, acpPeer)
			}
			if phase == sessionstore.PhaseLive {
				return false, errors.New("missing ACP metadata")
			}
		}
		if pty != nil && exitCode == nil && ((server == nil && rp.Exec.CodexRunID == "") || (server != nil && !server.client.Hello().Exited)) {
			return d.restorePTY(ctx, run, id, rec, rp, pty, server)
		}
	case sessionstore.PhaseStopping, sessionstore.PhaseClosing, "":
	default:
		return false, fmt.Errorf("unknown saved intent %q", phase)
	}

	// Persist the child's final result before REAP makes it unrecoverable.
	if exitCode != nil && hasRun {
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.RunSetExitCode(id, *exitCode)
		}); err != nil {
			return false, err
		}
	}
	for _, b := range controllers {
		var err error
		if b.client.Hello().Exited {
			err = b.client.Reap()
		} else {
			err = b.client.Close(time.Second)
		}
		if err != nil {
			return false, err
		}
		if b.meta.Role == "acp" {
			if key, err := corewire.FileKey(id, b.meta.RunID); err == nil {
				if err = os.Remove(filepath.Join(b.runDir, "cores", key+".acp-state")); err != nil && !os.IsNotExist(err) {
					return false, err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if !hasRun {
		return false, nil
	}
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseReattach)
	if err != nil {
		return false, err
	}
	defer lease.Release()
	if phase == sessionstore.PhaseClosing {
		return false, d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.DeleteSession(lease)
		})
	}
	var endOpts sessionstore.EndRunOpts
	if exitCode != nil {
		endOpts.ExitCode = exitCode
		endOpts.ClearRestore = true
	} else if phase == sessionstore.PhaseLive {
		wasRunning := true
		endOpts.SetWasRunning = &wasRunning
	} else {
		endOpts.ClearRestore = true
	}
	return false, d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.EndRun(id, nil, lease, endOpts)
	})
}

func (d *Daemon) restorePTY(ctx context.Context, run, id string, rec *sessionstore.Record, rp sessionstore.RunPersist, pty, server *bootController) (bool, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseReattach)
	if err != nil {
		return false, err
	}
	defer lease.Release()

	baseDef := rp.Launch
	basePlace := rp.Place
	if rec != nil {
		if baseDef.Agent == "" {
			baseDef = rec.Def.Clone()
		}
		if basePlace.Project == "" {
			basePlace = rec.Place.Clone()
		}
	}
	info := sessionstore.SynthesizeStoppedInfo(&sessionstore.Record{
		ID:    id,
		Def:   baseDef,
		Place: basePlace,
	}, d.config().NodeID)
	if rec != nil {
		info = sessionstore.SynthesizeStoppedInfo(rec, d.config().NodeID)
	}
	var workDir string
	var initialHint *resume.Hint
	var restoredFlag bool
	var convID, transcriptPath string
	if rec != nil {
		workDir = rec.Restore.WorkDir
		initialHint = rec.Restore.Hint.Clone()
		restoredFlag = rec.Restore.Restored
		convID = rec.Conv.ConversationID
		transcriptPath = rec.Conv.TranscriptPath
	}

	activeRun, _ := d.storeSessions().Run(id)
	if activeRun == nil {
		activeRun = d.storeSessions().ReattachRun(id, rp, nil)
	}

	spec := session.Spec{
		ID: id, NodeID: info.GetNodeId(), Agent: info.GetAgent(), Profile: info.GetProfile(),
		Project: info.GetProject(), WorkDir: workDir, Worktree: info.GetWorktree(),
		Env: pty.meta.TranscriptEnv, RunID: rp.Exec.RunID, OnChange: d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnLifecycleEvent:     d.pluginLifecycleEvent,
		OnResumeHint:         func(h *resume.Hint) { d.persistResumeHint(activeRun, h) },
		InitialResumeHint:    initialHint,
		Restored:             restoredFlag,
	}
	d.bindProcessHooks(&spec, activeRun)
	if d.coreBinary != "" {
		spec.Spawner = d.sessionSpawner(activeRun, run)
	}
	launch, launchErr := recordResolveLaunch(rec, baseDef.Request, baseDef.Request.GetEnv(), d.agents())
	var launchCmd []string
	if launchErr == nil && len(launch.Command) > 0 {
		launchCmd = slices.Clone(launch.Command)
		spec.Shown = launch.Command[:1]
	}
	usageEnv := maps.Clone(pty.meta.TranscriptEnv)
	if launchErr == nil && len(launch.Env) > 0 {
		if usageEnv == nil {
			usageEnv = make(map[string]string, len(launch.Env))
		}
		for k, v := range launch.Env {
			if _, exists := usageEnv[k]; !exists {
				usageEnv[k] = v
			}
		}
	}
	var codexUsageRep *codexUsageReporter
	var bindUsage func(*session.Session)
	var teardownUsage func()
	spec.UsageAccount, spec.OnUsageReport, codexUsageRep, bindUsage, teardownUsage = d.reattachedSessionUsageForRestore(
		info.GetAgent(), pty.meta.UsageAccount, usageEnv, baseDef.Sandbox, launchCmd, server != nil,
	)
	reattachOK := false
	defer func() {
		if !reattachOK && teardownUsage != nil {
			teardownUsage()
		}
	}()
	ptyRun := pty.runDir
	if ptyRun == "" {
		ptyRun = run
	}
	coreAddr, _ := corewire.SocketAddr(ptyRun, id, pty.meta.RunID)
	s, err := session.AttachCoreClientWithSpec(session.AttachSpec{
		Spec: spec, Scope: pty.meta.Scope, StartedAt: protocol.TimeOf(info.GetStartedAt()),
		ConversationID: convID, TranscriptPath: transcriptPath, Name: info.GetName(), AutoTitle: info.GetAutoTitle(),
		CoreAddr: coreAddr, CoreToken: pty.meta.Token,
	}, pty.client)
	if err != nil {
		return false, err
	}
	if !pty.stopTimeout() {
		_ = s.Detach()
		return false, ctx.Err()
	}
	pty.client = nil
	if bindUsage != nil {
		bindUsage(s)
	}
	reattachedExec, err := d.storeSessions().BeginExec(activeRun, sessionstore.ScopeBootstrap, rp.Exec.RunID, d.execOriginForRun(activeRun))
	if err != nil {
		_ = s.Detach()
		return false, err
	}
	defer func() {
		if !reattachOK {
			d.storeSessions().EndExec(reattachedExec, sessionstore.ErrExecEnded)
		}
	}()
	var bridge *codexBridge
	nextExec := rp.Exec.Clone()
	if server != nil {
		serverRun := server.runDir
		if serverRun == "" {
			serverRun = run
		}
		if !validCodexEndpoint(serverRun, id, baseDef.Sandbox, server.meta.Codex) {
			_ = s.Detach()
			return false, fmt.Errorf("invalid saved Codex endpoint")
		}
		var split appserver.RemoteLaunchSplit
		if len(launchCmd) > 0 {
			split = appserver.SplitRemoteLaunch(launchCmd)
		}
		serverEnv := maps.Clone(usageEnv)
		cfg := codexServerLaunchConfig{
			runDir: run, sessionID: id, project: spec.Project,
			split:       split,
			serverEnv:   serverEnv,
			stateDirKey: codexStateDirKey(serverEnv),
			CoreBinary:  d.coreBinary, BuildHash: d.coreBuildHash,
			CodexRunID: rp.Exec.CodexRunID, WriteAheadRunID: d.codexWriteAhead(activeRun),
			sandboxed:      baseDef.Sandbox != "",
			savedOverrides: rp.Exec.CodexOverrides,
			run:            activeRun,
			usageReporter:  codexUsageRep,
		}
		bridge, err = d.reattachCodexBridge(ctx, s, info, server.meta, server.client, &cfg)
		if err != nil {
			_ = s.Detach()
			return false, err
		}
		bridge.run = activeRun
		if !server.stopTimeout() {
			bridge.Detach()
			_ = s.Detach()
			return false, ctx.Err()
		}
		server.client = nil
		endpoint := *server.meta.Codex
		bridge.mu.Lock()
		bridge.restartServer = func(ctx context.Context, threadID string) (*codexRestartOutcome, error) {
			curRec, ok := d.savedRecord(id)
			curRP, hasCurRun := d.storeSessions().RunPersist(id)
			if !ok || !hasCurRun || curRP.Exec.CodexRunID == "" {
				return nil, fmt.Errorf("missing Codex restart journal")
			}
			cfg := cfg
			cfg.CodexRunID = curRP.Exec.CodexRunID
			bridge.mu.Lock()
			overrides := codexRestartOverrides{
				model:       cmp.Or(bridge.modelOverride, bridge.model),
				effort:      cmp.Or(bridge.effortOverride, bridge.effort),
				approval:    bridge.approvalPolicy,
				sandbox:     bridge.sandboxMode,
				serviceTier: bridge.serviceTierOverride,
			}
			bridge.mu.Unlock()
			return d.restartRecoveredCodex(ctx, curRec, endpoint, cfg, threadID, overrides)
		}
		bridge.mu.Unlock()
	} else {
		nextExec.CodexRunID = ""
	}
	if s.Info().GetTitle() == "" {
		s.SetTitle(info.GetTitle())
	}
	nextExec.AgentPID = s.PID()
	if baseDef.Sandbox != "" {
		nextExec.ExemptADBPorts = normalizeExemptADBPorts(append(slices.Clone(nextExec.ExemptADBPorts), extractExemptADBPortsFromEnv(pty.meta.TranscriptEnv)...))
	} else {
		nextExec.ExemptADBPorts = nil
	}

	liveInfo := s.Info()
	var committedRec *sessionstore.Record
	if rp.Phase == sessionstore.PhaseStarting {
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			var cerr error
			committedRec, cerr = tx.CommitRun(lease, activeRun, sessionstore.CommitRunOpts{
				Def:   baseDef,
				Place: basePlace,
				Conv: sessionstore.Conversation{
					ConversationID: convID,
					TranscriptPath: transcriptPath,
				},
				Provider: sessionstore.ProviderState{
					Controls: liveInfo.GetControls(),
					Goal:     liveInfo.GetGoal(),
					FastMode: liveInfo.GetFastMode(),
					Cols:     liveInfo.GetCols(),
					Rows:     liveInfo.GetRows(),
				},
				AppliedHint: initialHint,
				Restored:    restoredFlag,
				WorkDir:     workDir,
				Exec:        nextExec,
				Session:     s,
			})
			return cerr
		}); err != nil {
			if bridge != nil {
				bridge.Detach()
			}
			_ = s.Detach()
			return false, err
		}
	} else {
		if _, err := d.storeSessions().RunSetExec(activeRun, func(ex *sessionstore.ExecState) {
			*ex = nextExec.Clone()
		}); err != nil {
			if bridge != nil {
				bridge.Detach()
			}
			_ = s.Detach()
			return false, err
		}
		d.storeSessions().RunAttachSession(activeRun, s)
		reattachedExec.PromoteScope(sessionstore.ScopeLive)
		committedRec, _ = d.storeSessions().Get(id)
	}
	reattachOK = true

	release := d.restoreSessionTokens(run, baseDef, launch, pty.meta)
	d.bindSessionTokensToExec(id, reattachedExec.Ref())
	done := d.wireLiveSession(s, committedRec)
	d.pluginSessionStarted(s)
	finalRP := activeRun.Persist()
	d.postWireLiveSession(s, committedRec, activeRun, func() {
		if bridge != nil {
			bridge.Close()
		}
		if teardownUsage != nil {
			teardownUsage()
		}
		release()
		var metas []corewire.Metadata
		if server != nil {
			metas = append(metas, server.meta)
		}
		if err := cleanupRecoveredFiles(run, id, finalRP, metas); err != nil {
			d.log.Warn("clean recovered session files", "id", id, "err", err)
		}
	}, done)
	return true, nil
}

func (tokens *sessionTokens) restore(id, path string) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	if tokens.tokens == nil {
		tokens.tokens = map[string]sessionTokenEntry{}
	}
	tokens.tokens[id] = sessionTokenEntry{token: string(raw)}
}

func (d *Daemon) restoreSessionTokens(run string, def sessionstore.Definition, launch agentspec.Launch, m corewire.Metadata) func() {
	id := m.SessionID
	d.hookTokens.restore(id, hookTokenFile(run, id))
	d.liveTokens.restore(id, liveTokenFile(run, id))
	leaseGen, releaseLease := d.mcpLeases.restoreSession(run, id)
	raw, err := os.ReadFile(agentTokenFile(run, id))
	if err != nil || len(raw) == 0 {
		return releaseLease
	}
	release := d.projectAgents.registerPeer(d.ctx, id, def.ParentID, def.ParentNodeID, string(raw))
	d.projectAgents.setPluginAllowFromEnv(id, launch.Env)
	both := func() { release(); releaseLease() }
	if len(launch.Command) == 0 {
		return both
	}
	driver, _ := agentreg.ByProgram(launch.Command[0])
	takes, ok := driver.Driver.(agent.Servers)
	if !ok {
		return both
	}
	shared, ok := takes.(agent.SharedMCPConfig)
	perSession := !ok || !shared.SharesMCPConfig()
	leased, isLeased := takes.(agent.LeasedMCPConfig)
	if isLeased {
		d.projectAgents.setLeasedRefresh(id, func(ctx context.Context, info *protocol.SessionInfo) (mcpLeaseRefreshPlan, bool) {
			a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
			next := d.resolveExternalServers(ctx, profileContextServers(a, info.GetProfile()))
			if d.sessionAgentMCPEnabled(info) {
				next = append(next, agent.Server{ID: agentMCPName, Command: d.hookBinary, Args: []string{agentMCPArg, filepath.Join(run, "agents.sock")}, Env: map[string]string{"MAKO_SESSION": id}})
			}
			next = d.withSecretShims(next, id, perSession)
			refreshLaunch := &agent.Launch{Command: []string{launch.Command[0]}, Env: maps.Clone(m.TranscriptEnv)}
			cfgPath, err := leased.MCPConfigPath(refreshLaunch.Env)
			if err != nil {
				return mcpLeaseRefreshPlan{}, false
			}
			entries, _, err := leased.FormatMCPServers(refreshLaunch, next)
			if err != nil {
				return mcpLeaseRefreshPlan{}, false
			}
			return mcpLeaseRefreshPlan{
				Driver:    leased,
				RunDir:    run,
				CanonPath: canonicalConfigPath(cfgPath),
				Update: mcpLeaseRefreshUpdate{
					SessionID:  id,
					Agent:      info.GetAgent(),
					Gen:        leaseGen,
					ConfigPath: cfgPath,
					Entries:    entries,
				},
			}, true
		})
		return both
	}
	d.projectAgents.setRefresh(id, func(ctx context.Context, info *protocol.SessionInfo) {
		a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
		next := d.resolveExternalServers(ctx, profileContextServers(a, info.GetProfile()))
		if d.sessionAgentMCPEnabled(info) {
			next = append(next, agent.Server{ID: agentMCPName, Command: d.hookBinary, Args: []string{agentMCPArg, filepath.Join(run, "agents.sock")}, Env: map[string]string{"MAKO_SESSION": id}})
		}
		next = d.withSecretShims(next, id, perSession)
		refreshLaunch := &agent.Launch{Command: []string{launch.Command[0]}, Env: maps.Clone(m.TranscriptEnv)}
		_, _ = takes.WithServers(refreshLaunch, next, run, id)
	})
	return both
}

func (d *Daemon) closeUnattachedCores(id string, rp sessionstore.RunPersist) error {
	run, err := d.runDir()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	for _, runID := range []string{rp.Exec.RunID, rp.Exec.CodexRunID} {
		if runID == "" {
			continue
		}
		path, err := corewire.MetadataPath(run, id, runID)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		var m corewire.Metadata
		if err = json.Unmarshal(raw, &m); err != nil {
			return err
		}
		if m.SessionID != id || m.RunID != runID {
			return fmt.Errorf("core identity mismatch: %s", path)
		}
		if _, err = d.recoverCoreSession(ctx, run, nil, id, nil, sessionstore.RunPersist{}, false, []corewire.Metadata{m}); err != nil {
			return err
		}
	}
	return nil
}

func cleanupRecoveredFiles(run, id string, rp sessionstore.RunPersist, metas []corewire.Metadata) error {
	if !corewire.ValidSessionID(id) {
		return nil
	}
	var errs []error
	remove := func(path string) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	for _, name := range []string{"mcp-" + id + ".json", "pi-mcp-" + id + ".js", "codex-" + id + ".tok"} {
		remove(filepath.Join(run, name))
	}
	for _, m := range metas {
		if m.RunID != rp.Exec.CodexRunID || m.Codex == nil || m.Codex.Transport != "unix" || !validCodexEndpoint(run, id, rp.Launch.Sandbox, m.Codex) {
			continue
		}
		sock := strings.TrimPrefix(m.Codex.Addr, "unix://")
		remove(sock)
		if isPrivateCodexSocketDir(sock, "mako-cx-") || isPrivateCodexSocketDir(sock, "mako-codex-") {
			remove(filepath.Dir(sock))
		}
	}
	if rp.Launch.Sandbox != "" {
		errs = append(errs, os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)))
	}
	return errors.Join(errs...)
}

func isPrivateCodexSocketDir(sockPath, prefix string) bool {
	if filepath.Base(sockPath) != "s.sock" {
		return false
	}
	dir := filepath.Dir(sockPath)
	if !strings.HasPrefix(filepath.Base(dir), prefix) {
		return false
	}
	parent := filepath.Clean(filepath.Dir(dir))
	if parent == "/tmp" || parent == filepath.Clean(os.TempDir()) {
		return true
	}
	if realParent, err := filepath.EvalSymlinks(parent); err == nil {
		if realTmp, err := filepath.EvalSymlinks("/tmp"); err == nil && realParent == realTmp {
			return true
		}
		if realOS, err := filepath.EvalSymlinks(os.TempDir()); err == nil && realParent == realOS {
			return true
		}
	}
	return false
}

func validCodexEndpoint(run, id, sandboxMode string, endpoint *corewire.CodexMeta) bool {
	if endpoint == nil {
		return false
	}
	if runtime.GOOS == "windows" {
		u, err := url.Parse(endpoint.Addr)
		return err == nil && endpoint.Transport == "ws" && u.Scheme == "ws" && net.ParseIP(u.Hostname()).IsLoopback() && endpoint.TokenFile == filepath.Join(run, "codex-"+id+".tok")
	}
	path, ok := strings.CutPrefix(endpoint.Addr, "unix://")
	if !ok || endpoint.Transport != "unix" || endpoint.TokenFile != "" || filepath.Clean(path) != path {
		return false
	}
	if sandboxMode == "" {
		if path == filepath.Join(run, "codex-"+id+".sock") {
			return true
		}
		if !isPrivateCodexSocketDir(path, "mako-codex-") {
			return false
		}
		st, err := os.Lstat(filepath.Dir(path))
		return err == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 && st.Mode().Perm() == 0o700 && dirOwnedByCurrentUser(st)
	}
	if path == filepath.Join(os.TempDir(), "mako-sandbox-"+id, "codex.sock") {
		return true
	}
	dir := filepath.Dir(path)
	match, _ := filepath.Match("/tmp/mako-cx-*/s.sock", path)
	if !match {
		return false
	}
	st, err := os.Lstat(dir)
	return err == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 && st.Mode().Perm() == 0o700 && dirOwnedByCurrentUser(st)
}

func (d *Daemon) restartRecoveredCodex(ctx context.Context, rec *sessionstore.Record, endpoint corewire.CodexMeta, cfg codexServerLaunchConfig, threadID string, overrides codexRestartOverrides) (*codexRestartOutcome, error) {
	r := rec.Def.Request
	configured := d.agents()
	rawLaunch, err := resolveOpenLaunch(r, r.GetEnv(), configured)
	if err != nil {
		return nil, err
	}
	if len(rawLaunch.Command) == 0 || !isNative("codex", rawLaunch.Command[0]) {
		return nil, fmt.Errorf("native Codex launch unavailable")
	}
	id := cfg.sessionID
	extra := d.projectDirs(cfg.project)
	cl, err := d.checkLaunchAndSandbox(ctx, rawLaunch, checkLaunchOpts{
		RunID:     id,
		AgentName: "codex",
		Profile:   r.GetProfile(),
		Dir:       cfg.project,
		ExtraDirs: extra,
		Origin:    launchgate.SandboxOrigin{Prior: rec.Def.Sandbox, PriorPreserved: true},
	})
	if err != nil {
		return nil, err
	}
	cl, err = cl.MaterializeHome(d)
	if err != nil {
		return nil, err
	}
	launch := cl.Launch()
	if err = d.resolveLaunchSecretsWith(ctx, "codex", r.GetProfile(), r.GetEnv(), configured, &launch); err != nil {
		return nil, err
	}
	launch.SetEnv("MAKO_SESSION", id)
	d.setSessionEnv(id, rec.Def.ParentID, rec.Def.ParentNodeID, r, &launch)
	launch.Command = withProjectDirs("codex", launch.Command, extra)
	servers := d.resolveExternalServers(ctx, launch.ContextServers)
	if d.sessionAgentMCPEnabled(sessionstore.SynthesizeStoppedInfo(rec, d.config().NodeID)) && d.projectAgents.peer(id) != nil {
		servers = append(servers, agent.Server{ID: agentMCPName, Command: d.hookBinary, Args: []string{agentMCPArg, filepath.Join(cfg.runDir, "agents.sock")}, Env: map[string]string{"MAKO_SESSION": id}})
		launch.SetEnv("AGENT_MAKO_SOCKET", filepath.Join(cfg.runDir, agentCLISock))
	}
	if srv, ok := agentreg.As[agent.Servers]("codex"); ok {
		if _, err := srv.WithServers(&launch.Launch, d.withSecretShims(servers, id, true), cfg.runDir, id); err != nil {
			return nil, err
		}
	}
	if rec.Def.Sandbox != "" {
		var box *sandbox.Spec
		box, err = d.sandboxSpec(id, "codex", rec.Def.Sandbox, launchgate.Roots(cfg.project, extra), cl.SandboxHome())
		if err != nil {
			return nil, err
		}
		box.Temp = filepath.Join(os.TempDir(), "mako-sandbox-"+id)
		launch.SetEnv("TMPDIR", box.Temp)
		if path, ok := strings.CutPrefix(endpoint.Addr, "unix://"); ok && filepath.Dir(path) != box.Temp {
			box.Writable = append(box.Writable, path)
			box.Sockets = append(box.Sockets, path)
		}
		launch.Command = appserver.WithoutOwnSandboxTopLevel(launch.Command)
		cfg.sandbox = box
		cl = cl.WithSandboxSpec(box)
	}
	cl = cl.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })
	cfg.checked = cl
	cfg.sandboxed = rec.Def.Sandbox != ""
	cfg.serverEnv = cl.Env()
	cfg.split = appserver.SplitRemoteLaunch(cl.Command())
	cfg.stateDirKey = codexStateDirKey(cfg.serverEnv)
	out, err := d.restartManagedCodexServer(ctx, cfg, threadID, overrides)
	if err == nil {
		env := maps.Clone(cfg.serverEnv)
		maps.Copy(env, out.tuiEnv)
		out.tuiEnv = env
	}
	return out, err
}

func (d *Daemon) restoreACP(ctx context.Context, run, id string, rec *sessionstore.Record, rp sessionstore.RunPersist, peer *bootController) (bool, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseReattach)
	if err != nil {
		return false, err
	}
	defer lease.Release()

	baseDef := rp.Launch
	basePlace := rp.Place
	if rec != nil {
		if baseDef.Agent == "" {
			baseDef = rec.Def.Clone()
		}
		if basePlace.Project == "" {
			basePlace = rec.Place.Clone()
		}
	}
	info := sessionstore.SynthesizeStoppedInfo(&sessionstore.Record{
		ID:    id,
		Def:   baseDef,
		Place: basePlace,
	}, d.config().NodeID)
	if rec != nil {
		info = sessionstore.SynthesizeStoppedInfo(rec, d.config().NodeID)
	}
	var convID, transcriptPath, savedACPID string
	if rec != nil {
		convID = rec.Conv.ConversationID
		transcriptPath = rec.Conv.TranscriptPath
		savedACPID = rec.Conv.ACPSessionID
	}

	if peer == nil && baseDef.Sandbox != "" {
		return false, fmt.Errorf("agent %q: %w", info.GetAgent(), errSandboxEndpoint)
	}
	if peer == nil && d.coreBinary == "" {
		return false, fmt.Errorf("agent %q: %w", info.GetAgent(), errEndpointSessionCore)
	}
	launch, err := recordResolveLaunch(rec, baseDef.Request, baseDef.Request.GetEnv(), d.agents())
	if err != nil {
		return false, err
	}
	if !launch.IsACP() {
		return false, fmt.Errorf("saved agent %q no longer uses ACP", info.GetAgent())
	}
	if peer == nil && rp.Exec.ACP != nil {
		var acp agentspec.ACPSettings
		if launch.ACP != nil {
			acp = *launch.ACP
		}
		acp.Transport, acp.Endpoint = acpSpecTransport(rp.Exec.ACP.Transport), rp.Exec.ACP.Endpoint
		launch.ACP, launch.Command = &acp, nil
	}
	launch.Sandbox = baseDef.Sandbox
	dirs := d.projectDirs(info.GetProject())
	var box *sandbox.Spec
	if baseDef.Sandbox != "" {
		home, err := d.withSandboxHome(info.GetAgent(), &launch)
		if err != nil {
			return false, err
		}
		box, err = d.sandboxSpec(id, info.GetAgent(), baseDef.Sandbox, launchgate.Roots(info.GetProject(), dirs), home)
		if err != nil {
			return false, err
		}
		box.Temp = filepath.Join(os.TempDir(), "mako-sandbox-"+id)
	}
	activeRun, _ := d.storeSessions().Run(id)
	if activeRun == nil {
		activeRun = d.storeSessions().ReattachRun(id, rp, nil)
	}
	b := d.newACPBridge(nil, id, info.GetAgent(), info.GetProfile(), info.GetProject(), dirs, launch, box, convID, transcriptPath)
	b.run = activeRun
	b.runID = rp.Exec.RunID
	m := corewire.Metadata{SessionID: id}
	if peer != nil {
		m = peer.meta
		if rp.Exec.ACP != nil && (m.ACP.Endpoint != rp.Exec.ACP.Endpoint || m.ACP.Transport != rp.Exec.ACP.Transport) {
			b.cancel()
			return false, errors.New("core ACP endpoint differs from saved session")
		}
		if rp.Exec.ACP == nil && m.Mode == corewire.ModeExec {
			expected, err := launch.ACP.EffectiveTransport()
			if err != nil || launch.ACP == nil || acpMetaTransport(expected) != m.ACP.Transport {
				b.cancel()
				return false, errors.New("unexpected transport in starting ACP core")
			}
			configured, err := url.Parse(launch.ACP.Endpoint)
			if err != nil {
				b.cancel()
				return false, err
			}
			if m.ACP.Endpoint != launch.ACP.Endpoint && advertisedACPEndpoint(m.ACP.Endpoint, m.ACP.Transport, configured) != m.ACP.Endpoint {
				b.cancel()
				return false, errors.New("unexpected endpoint in starting ACP core")
			}
		}
		b.coreMeta = *m.ACP
		b.agentPID = m.AgentPID
	} else {
		b.coreMeta = *rp.Exec.ACP
	}
	b.protoVersion = b.coreMeta.ProtocolVersion
	b.acpSessionID.Store(b.coreMeta.AgentSessionID)
	if info.GetAgent() == "omp" {
		if savedACPID != "" && b.acpSessionID.Load() != "" && b.acpSessionID.Load() != savedACPID {
			b.cancel()
			return false, errors.New("core ACP session ID differs from saved OMP session")
		}
		b.acpSessionID.Store(cmp.Or(savedACPID, b.acpSessionID.Load()))
		if b.acpSessionID.Load() == "" && b.coreMeta.Transport != "stdio" {
			b.cancel()
			return false, errors.New("missing saved OMP ACP session ID")
		}
	}
	s, err := session.StartHeadless(session.Spec{
		ID: id, NodeID: info.GetNodeId(), Agent: b.agentName, Profile: b.profile,
		Project: b.project, Worktree: info.GetWorktree(), Caps: acp.Caps, OnChange: d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnLifecycleEvent:     d.pluginLifecycleEvent, OnClose: b.Close, OnDetach: b.Detach,
		OnProcessDown: func() { d.storeSessions().EndRunExec(activeRun, sessionstore.ErrExecEnded) },
	})
	if err != nil {
		b.cancel()
		return false, err
	}
	reattachedExec, err := d.storeSessions().BeginExec(activeRun, sessionstore.ScopeBootstrap, rp.Exec.RunID, d.execOriginForRun(activeRun))
	if err != nil {
		b.cancel()
		_ = s.Detach()
		return false, err
	}
	b.procMu.Lock()
	b.exec = reattachedExec
	b.procMu.Unlock()
	b.sess = s
	s.SetConversation(b.conversationID, b.transcriptPath)
	s.SetName(info.GetName())
	s.SetAutoTitle(info.GetAutoTitle())
	s.SetTitle(info.GetTitle())
	writer, err := acp.OpenWriter(b.transcriptPath, b.conversationID, b.acpSessionID.Load(), b.project, b.agentName, b.protoVersion)
	if err != nil {
		b.cancel()
		return false, err
	}
	b.logWriter.Store(writer)
	success := false
	defer func() {
		if !success {
			b.endCurrentExec(sessionstore.ErrExecEnded)
			if b.transport != nil {
				_ = b.Detach()
			} else {
				b.cancel()
				_ = writer.Close()
			}
			_ = s.Detach()
		}
	}()
	if b.coreMeta.Transport == "stdio" {
		if peer == nil {
			return false, errors.New("stdio session missing core")
		}
		if err := b.restoreStdio(ctx, peer.client); err != nil {
			return false, err
		}
	} else {
		if peer != nil {
			b.execCore = peer.client
			if err := b.attachExec(ctx, peer.client); err != nil {
				return false, err
			}
		}
		if err := b.restoreEndpoint(ctx, rp.Exec.ACPInit); err != nil {
			return false, err
		}
	}
	if peer != nil {
		if !peer.stopTimeout() {
			return false, ctx.Err()
		}
		peer.client = nil
	}
	b.attach(s)

	nextExec := rp.Exec.Clone()
	nextExec.AgentPID = b.agentPID
	cm := b.coreMeta
	nextExec.ACP = &cm
	if baseDef.Sandbox != "" {
		if peer != nil {
			nextExec.ExemptADBPorts = normalizeExemptADBPorts(append(slices.Clone(nextExec.ExemptADBPorts), extractExemptADBPortsFromEnv(peer.meta.TranscriptEnv)...))
		} else {
			nextExec.ExemptADBPorts = normalizeExemptADBPorts(nextExec.ExemptADBPorts)
		}
	} else {
		nextExec.ExemptADBPorts = nil
	}
	if b.coreMeta.ConnectionID != "" {
		nextExec.ACPInit, _ = b.checkpointInitRaw()
	}

	liveInfo := s.Info()
	acpSessID := b.acpSessionID.Load()
	var committedRec *sessionstore.Record
	if rp.Phase == sessionstore.PhaseStarting {
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			var cerr error
			committedRec, cerr = tx.CommitRun(lease, activeRun, sessionstore.CommitRunOpts{
				Def:   baseDef,
				Place: basePlace,
				Conv: sessionstore.Conversation{
					ConversationID: b.conversationID,
					TranscriptPath: b.transcriptPath,
					ACPSessionID:   acpSessID,
				},
				Provider: sessionstore.ProviderState{
					Controls: liveInfo.GetControls(),
					Goal:     liveInfo.GetGoal(),
					FastMode: liveInfo.GetFastMode(),
					Cols:     liveInfo.GetCols(),
					Rows:     liveInfo.GetRows(),
				},
				Exec:    nextExec,
				Session: s,
			})
			return cerr
		}); err != nil {
			return false, err
		}
	} else {
		if _, err := d.storeSessions().RunSetExec(activeRun, func(ex *sessionstore.ExecState) {
			*ex = nextExec.Clone()
		}); err != nil {
			return false, err
		}
		if acpSessID != savedACPID {
			_, _ = d.storeSessions().RunBindConversation(activeRun, sessionstore.ConversationUpdate{
				ACPSessionID: &acpSessID,
			})
		}
		d.storeSessions().RunAttachSession(activeRun, s)
		reattachedExec.PromoteScope(sessionstore.ScopeLive)
		committedRec, _ = d.storeSessions().Get(id)
	}

	release := d.restoreSessionTokens(run, baseDef, launch, m)
	d.bindSessionTokensToExec(id, reattachedExec.Ref())
	d.setACPBridge(id, b)
	done := d.wireLiveSession(s, committedRec)
	d.pluginSessionStarted(s)
	finalRP := activeRun.Persist()
	d.postWireLiveSession(s, committedRec, activeRun, func() {
		_ = b.Close()
		d.removeACPBridge(id, b)
		release()
		if err := cleanupRecoveredFiles(run, id, finalRP, nil); err != nil {
			d.log.Warn("clean recovered ACP files", "session", id, "err", err)
		}
	}, done)
	success = true
	b.watchStarted.Store(true)
	go b.watchProcess()
	if b.stdio != nil {
		go b.runCheckpoints()
	}
	if b.protoVersion == "v1" {
		go b.runV1TurnQueue()
	}
	return true, nil
}

func (b *acpBridge) restoreStdio(ctx context.Context, c *core.Client) error {
	h := c.Hello()
	if !h.HasCheckpoint {
		return errors.New("ACP core has no negotiated checkpoint")
	}
	sc, err := core.NewStdioClient(c)
	if err != nil {
		return err
	}
	b.stdio = sc
	if err = sc.Attach(h.CheckpointSeq, true); err != nil {
		_ = sc.Detach()
		return err
	}
	var event core.StdioEvent
	select {
	case <-ctx.Done():
		_ = sc.Detach()
		return ctx.Err()
	case event = <-sc.Events():
	}
	p := event.Checkpoint
	if event.Err != nil || p == nil || p.Seq != h.CheckpointSeq || (b.acpSessionID.Load() != "" && p.AgentSessID != b.acpSessionID.Load()) || (b.protoVersion != "" && p.ProtocolVer != b.protoVersion) {
		_ = sc.Detach()
		return fmt.Errorf("invalid ACP checkpoint at %d: %v", h.CheckpointSeq, event.Err)
	}
	var ref struct{ Spilled bool }
	if err = json.Unmarshal(p.OpenTurnState, &ref); err == nil && ref.Spilled {
		path, err := b.spillPath()
		if err != nil {
			_ = sc.Detach()
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			_ = sc.Detach()
			return err
		}
		var disk corewire.ACPCheckpointPayload
		if err = json.Unmarshal(raw, &disk); err != nil || disk.Seq < p.Seq || disk.Seq > h.HeadSeq || disk.AgentSessID != p.AgentSessID || disk.ProtocolVer != p.ProtocolVer {
			_ = sc.Detach()
			return errors.New("invalid ACP spill checkpoint")
		}
		p = &disk
	}
	if err = b.restoreACPCheckpoint(*p); err != nil {
		_ = sc.Detach()
		return err
	}
	if b.coreMeta.AgentSessionID == "" {
		b.coreMeta.AgentSessionID, b.coreMeta.ProtocolVersion = b.acpSessionID.Load(), b.protoVersion
		if err := b.publishACPMetadata(ctx); err != nil {
			_ = sc.Detach()
			return err
		}
	}
	var log struct {
		TranscriptOffset int64
		Status           string
		PromptActive     *bool
	}
	if err = json.Unmarshal(p.OpenTurnState, &log); err != nil {
		_ = sc.Detach()
		return err
	}
	f, err := os.Open(b.transcriptPath)
	if err != nil {
		_ = sc.Detach()
		return err
	}
	defer f.Close()
	if _, err = f.Seek(log.TranscriptOffset, io.SeekStart); err != nil {
		_ = sc.Detach()
		return err
	}
	dec := json.NewDecoder(f)
	for {
		var rec acp.Record
		err = dec.Decode(&rec)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = sc.Detach()
			return err
		}
		b.replayRecords = append(b.replayRecords, rec)
	}
	if log.Status == protocol.AgentWaiting {
		log.Status = protocol.AgentWorking
	}
	promptActive := log.PromptActive == nil || *log.PromptActive
	if b.protoVersion == "v1" && protocol.AtWork(log.Status) {
		if promptActive {
			b.restoredTurn = make(chan struct{})
		} else {
			// Checkpoint predated actual Prompt dispatch (or reply was already
			// consumed); avoid stranding the v1 turn queue in restoredTurn.
			log.Status = protocol.AgentIdle
		}
	}
	if log.Status != "" {
		b.sess.ReportStatus(log.Status, b.nextSeq())
	}
	if b.curStep != "" && (b.curText.Len() != 0 || b.curThought.Len() != 0) {
		b.d.live.take(livePost{Session: b.sessionID, Step: b.curStep, Pieces: []livePiece{
			{Kind: "text", Index: b.textIdx, Text: b.curText.String()},
			{Kind: "thinking", Index: b.thoughtIdx, Text: lastNonEmptyLine(b.curThought.String())},
		}})
	}
	// Keep the reader behind the restored state until both versioned handles
	// are installed. No initialize or session/load goes to this child.
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	b.applied = p.Seq
	b.transport = b.stdioTransport(sc)
	if b.protoVersion == "v1" {
		conn := acp1.ConnectAgent(b.ctx, b.transport, b.newV1Client)
		b.agent.V1, b.agent.Connection = conn, conn
		b.v1Sess = conn.Session(acp1.SessionID(b.acpSessionID.Load()))
	} else {
		conn := acp2.ConnectAgent(b.ctx, b.transport, b.newV2Client)
		b.agent.V2, b.agent.Connection = conn, conn
	}
	retainACPInitRaw(b.agent, p.InitRaw)
	b.checkpointReady.Store(true)
	return nil
}

func (b *acpBridge) restoreEndpoint(ctx context.Context, initRaw json.RawMessage) error {
	dial := func() (detachableTransport, error) {
		if b.execCore != nil {
			return dialACPEndpointWithClient(ctx, b.coreMeta, newACPLoopbackHTTPClient())
		}
		return dialACPEndpoint(ctx, b.coreMeta)
	}
	if b.protoVersion == "v2" && b.coreMeta.ConnectionID != "" && len(initRaw) > 0 {
		t, err := dial()
		if err != nil {
			return err
		}
		if httpTransport, ok := t.(*acpHTTPTransport); ok {
			// The SDK opens its SSE stream from the first initialize response.
			// Supply the saved response locally, then use the real session
			// resume RPC to verify the server still holds this connection.
			httpTransport.rt.base = newACPResumeHTTP(httpTransport.rt.base, initRaw, b.coreMeta.ConnectionID, b.acpSessionID.Load())
			if err := b.connectEndpoint(ctx, t); err == nil {
				return nil
			}
			_ = t.Detach()
			if b.agent != nil {
				_ = b.agent.Close()
				b.agent = nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		} else {
			_ = t.Detach()
		}
	}

	t, err := dial()
	if err != nil {
		return err
	}
	return b.connectEndpoint(ctx, t)
}

func (b *acpBridge) connectEndpoint(ctx context.Context, t detachableTransport) error {
	b.transport = t
	init := &acpInitializingTransport{detachableTransport: t}
	conn := router.NewClient()
	if b.protoVersion == "v1" {
		allowFS := b.launch.ACP != nil && b.launch.ACP.AllowFS
		allowTerm := b.launch.ACP != nil && b.launch.ACP.AllowTerminal
		conn.WithV1(b.newV1Client, b.buildV1InitRequest(allowFS, allowTerm))
	} else {
		conn.WithV2(b.newV2Client, b.buildV2InitRequest())
	}
	stop := context.AfterFunc(ctx, func() { _ = t.Detach() })
	defer stop()
	ra, err := conn.Connect(b.ctx, func(context.Context) (acpgo.Transport, error) { return init, nil })
	if err != nil {
		return err
	}
	b.agent = ra
	if err = init.retainInitializeResult(ra); err != nil {
		return err
	}
	if method := acpAuthMethod(b.launch.ACP); method != "" {
		if err = b.authenticate(ctx, method); err != nil {
			return err
		}
	}
	servers := b.d.resolveExternalServers(ctx, b.launch.ContextServers)
	if err = b.openOrResumeSession(ctx, servers, b.acpSessionID.Load(), true); err != nil {
		return err
	}
	if http, ok := t.(*acpHTTPTransport); ok {
		b.coreMeta.ConnectionID = http.ConnectionID()
	}
	return b.publishACPMetadata(ctx)
}

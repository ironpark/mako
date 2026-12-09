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
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

// reattachCores groups the two Codex controllers under one durable owner.
// Stale generations have independent deadlines, as do unrelated sessions.
func (d *Daemon) reattachCores(ctx context.Context, run string) (map[string]bool, []corewire.Metadata, []corewire.Metadata, error) {
	return d.reattachCoresWithLegacy(ctx, run, "")
}

func (d *Daemon) reattachCoresWithLegacy(ctx context.Context, run, legacyRun string) (map[string]bool, []corewire.Metadata, []corewire.Metadata, error) {
	d.sessionMu.Lock()
	entries := maps.Clone(d.saved)
	d.sessionMu.Unlock()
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
			e := entries[m.SessionID]
			if e.Intent != "" && (m.RunID == e.RunID || m.RunID == e.CodexRunID) {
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
	probe := func(id string, e savedSession, metas []corewire.Metadata) {
		wg.Go(func() {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			running, err := d.recoverCoreSession(probeCtx, run, metaRun, id, e, metas)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				d.log.Warn("core recovery deferred", "session", id, "err", err)
				d.noteRecoveryErr(id, err)
				quarantine = append(quarantine, metas...)
				if len(metas) == 0 && e.dialsEndpoint() && (e.Intent == "live" || errors.Is(err, errSandboxEndpoint) || errors.Is(err, errEndpointSessionCore)) {
					// An offline remote server has no local core metadata. Protect
					// its token files and continue booting the other sessions.
					quarantine = append(quarantine, corewire.Metadata{SessionID: id, ACP: e.ACP})
				} else if len(metas) == 0 {
					journalErr = errors.Join(journalErr, err)
				}
			} else if running {
				liveIDs[id] = true
				live = append(live, metas...)
			} else if e.Intent != "" {
				finished = append(finished, id)
			}
		})
	}
	for id, e := range entries {
		if e.Intent == "" {
			continue
		}
		// If any journaled run's metadata file is corrupt, quarantine the whole
		// session so neither its socket/tokens nor a healthy paired core is GC'd
		// or closed while all other sessions continue booting normally.
		var corruptErr error
		for _, runID := range []string{e.RunID, e.CodexRunID} {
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
			for _, runID := range []string{e.RunID, e.CodexRunID} {
				if runID != "" {
					quarantine = append(quarantine, corewire.Metadata{SessionID: id, RunID: runID, ACP: e.ACP})
				}
			}
			continue
		}
		probe(id, e, owned[id])
	}
	for _, m := range orphans {
		probe(m.SessionID, savedSession{}, []corewire.Metadata{m})
	}
	wg.Wait()
	// Resolve ownership across every generation before removing shared paths.
	protected := maps.Clone(liveIDs)
	for _, m := range quarantine {
		protected[m.SessionID] = true
	}
	for _, id := range finished {
		if !protected[id] {
			journalErr = errors.Join(journalErr, cleanupRecoveredFiles(run, id, entries[id], owned[id]))
			if legacyRun != "" && legacyRun != run {
				journalErr = errors.Join(journalErr, cleanupRecoveredFiles(legacyRun, id, entries[id], owned[id]))
			}
		}
	}
	return liveIDs, live, quarantine, errors.Join(journalErr, ctx.Err())
}

// noteRecoveryErr records why boot could not recover session id, for its
// opening to say.
func (d *Daemon) noteRecoveryErr(id string, err error) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if d.recoveryErrs == nil {
		d.recoveryErrs = map[string]error{}
	}
	d.recoveryErrs[id] = err
}

// unresolvedIntentError is why session id, left by a core operation (intent)
// that boot did not resolve, cannot be started: with why boot couldn't,
// when it said.
func (d *Daemon) unresolvedIntentError(id, intent string) error {
	d.sessionMu.Lock()
	why := d.recoveryErrs[id]
	d.sessionMu.Unlock()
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

func (d *Daemon) recoverCoreSession(ctx context.Context, run string, metaRun map[string]string, id string, e savedSession, metas []corewire.Metadata) (bool, error) {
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
		if e.Intent == "" {
			continue
		}
		switch {
		case m.RunID == e.RunID && m.Role == "acp" && (m.Mode == corewire.ModeStdio || m.Mode == corewire.ModeExec):
			acpPeer = b
			if h.Exited {
				exitCode = new(h.ExitCode)
			}
		case m.RunID == e.RunID && m.Mode == corewire.ModePTY:
			pty = b
			if h.Exited {
				exitCode = new(h.ExitCode)
			}
		case m.RunID == e.CodexRunID && m.Mode == corewire.ModeExec && m.Role == "codex-server":
			server = b
		default:
			return false, fmt.Errorf("unexpected mode for run %s", m.RunID)
		}
	}
	switch e.Intent {
	case "live", "starting":
		if exitCode == nil && (acpPeer != nil || e.dialsEndpoint()) {
			if acpPeer == nil || acpPeer.meta.ACP != nil && ((acpPeer.meta.Mode == corewire.ModeStdio && acpPeer.client.Hello().HasCheckpoint) || (acpPeer.meta.Mode == corewire.ModeExec && acpPeer.meta.ACP.AgentSessionID != "")) {
				return d.restoreACP(ctx, run, e, acpPeer)
			}
			if e.Intent == "live" {
				return false, errors.New("missing ACP metadata")
			}
		}
		if pty != nil && exitCode == nil && ((server == nil && e.CodexRunID == "") || (server != nil && !server.client.Hello().Exited)) {
			return d.restorePTY(ctx, run, e, pty, server)
		}
	case "stopping", "closing", "": // Finish the destructive operation or close the orphan.
	default:
		return false, fmt.Errorf("unknown saved intent %q", e.Intent)
	}

	// Persist the child's final result before REAP makes it unrecoverable.
	if exitCode != nil && e.Intent != "" {
		d.sessionMu.Lock()
		e.Info = proto.CloneOf(e.Info)
		e.Info.ExitCode = exitCode
		err := d.storeSessionLocked(id, e)
		d.sessionMu.Unlock()
		if err != nil {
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
	if e.Intent == "" {
		return false, nil
	}
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	if e.Intent == "closing" {
		delete(d.saved, id)
		if err := d.saveSessionsLocked(); err != nil {
			d.saved[id] = e
			return false, err
		}
		return false, nil
	}
	stopped := e.stopped(e.Info.ExitCode)
	if exitCode != nil {
		// Confirmed natural exit while daemon was away: never auto-restore.
		stopped.WasRunning = false
		stopped.ResumeHint = nil
		stopped.Restored = false
	} else if e.Intent == "live" {
		// Core vanished without confirmed exit (e.g. host reboot or crash):
		// preserve WasRunning and any sanitized ResumeHint so boot restore can
		// evaluate policy.
		stopped.WasRunning = true
	} else {
		stopped.WasRunning = false
		stopped.ResumeHint = nil
		stopped.Restored = false
	}
	return false, d.storeSessionLocked(id, stopped)
}

func (d *Daemon) restorePTY(ctx context.Context, run string, e savedSession, pty, server *bootController) (bool, error) {
	id := pty.meta.SessionID
	info := e.Info
	spec := session.Spec{ID: id, NodeID: info.GetNodeId(), Agent: info.GetAgent(), Profile: info.GetProfile(), Project: info.GetProject(), WorkDir: e.WorkDir, Worktree: info.GetWorktree(),
		Env: pty.meta.TranscriptEnv, RunID: e.RunID, OnChange: d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnLifecycleEvent:     d.pluginLifecycleEvent,
		OnResumeHint:         func(h *resume.Hint) { d.persistResumeHint(id, h) }, InitialResumeHint: e.ResumeHint.Clone(), Restored: e.Restored}
	if d.coreBinary != "" {
		spec.Spawner = d.sessionSpawner(run)
	}
	// The launch command may have held secrets, so it is never journaled.
	f := d.followed()
	configured := agentspec.WithShell(f.agents, f.shell)
	launch, launchErr := e.resolveLaunch(e.Request, e.Request.GetEnv(), configured)
	if launchErr == nil && len(launch.Command) > 0 {
		spec.Shown = launch.Command[:1]
	}
	// The environment its core kept, over its launch's as the
	// configuration resolves it now, in the home it gives it.
	usageEnv := agentspec.IsolatedHomeEnvForAgent(info.GetAgent(), f.isolateHome, configured)
	if usageEnv == nil {
		usageEnv = map[string]string{}
	}
	if launchErr == nil {
		maps.Copy(usageEnv, launch.Env)
	}
	maps.Copy(usageEnv, pty.meta.TranscriptEnv)
	spec.UsageAccount, spec.OnUsageReport = d.reattachedSessionUsage(info.GetAgent(), pty.meta.UsageAccount, usageEnv, e.Sandbox)
	ptyRun := pty.runDir
	if ptyRun == "" {
		ptyRun = run
	}
	coreAddr, _ := corewire.SocketAddr(ptyRun, id, pty.meta.RunID)
	s, err := session.AttachCoreClientWithSpec(session.AttachSpec{Spec: spec, Scope: pty.meta.Scope, StartedAt: protocol.TimeOf(info.GetStartedAt()),
		ConversationID: info.GetConversationId(), TranscriptPath: e.TranscriptPath, Name: info.GetName(), AutoTitle: info.GetAutoTitle(),
		CoreAddr: coreAddr, CoreToken: pty.meta.Token}, pty.client)
	if err != nil {
		return false, err
	}
	if !pty.stopTimeout() {
		_ = s.Detach()
		return false, ctx.Err()
	}
	pty.client = nil // the Session owns the connection now
	var bridge *codexBridge
	if server != nil {
		serverRun := server.runDir
		if serverRun == "" {
			serverRun = run
		}
		if !validCodexEndpoint(serverRun, e, server.meta.Codex) {
			_ = s.Detach()
			return false, fmt.Errorf("invalid saved Codex endpoint")
		}
		cfg := codexServerLaunchConfig{runDir: run, sessionID: id, project: spec.Project, CoreBinary: d.coreBinary, BuildHash: d.coreBuildHash, CodexRunID: e.CodexRunID, WriteAheadRunID: d.codexWriteAhead(id)}
		bridge, err = d.reattachCodexBridge(ctx, s, info, server.meta, server.client, &cfg)
		if err != nil {
			_ = s.Detach()
			return false, err
		}
		if !server.stopTimeout() {
			bridge.Detach()
			_ = s.Detach()
			return false, ctx.Err()
		}
		server.client = nil
		// Re-resolve the launch only when a force-restart is requested. No
		// resolved secret or executable argv needs to survive on disk.
		endpoint := *server.meta.Codex
		bridge.mu.Lock()
		bridge.restartServer = func(ctx context.Context, threadID string) (*codexRestartOutcome, error) {
			cur, ok := d.savedEntry(id)
			if !ok || cur.Intent != "starting" {
				return nil, fmt.Errorf("missing Codex restart journal")
			}
			cfg := cfg
			cfg.CodexRunID = cur.CodexRunID
			bridge.mu.Lock()
			overrides := codexRestartOverrides{
				model:       cmp.Or(bridge.modelOverride, bridge.model),
				effort:      cmp.Or(bridge.effortOverride, bridge.effort),
				approval:    bridge.approvalPolicy,
				sandbox:     bridge.sandboxMode,
				serviceTier: bridge.serviceTierOverride,
			}
			bridge.mu.Unlock()
			return d.restartRecoveredCodex(ctx, cur, endpoint, cfg, threadID, overrides)
		}
		bridge.mu.Unlock()
	} else {
		e.CodexRunID = ""
	}
	if s.Info().GetTitle() == "" {
		s.SetTitle(info.GetTitle())
	}
	e.Intent, e.AgentPID = "live", s.PID()
	if e.Sandbox != "" {
		e.ExemptADBPorts = normalizeExemptADBPorts(append(slices.Clone(e.ExemptADBPorts), extractExemptADBPortsFromEnv(pty.meta.TranscriptEnv)...))
	} else {
		e.ExemptADBPorts = nil
	}
	e.Info = s.Info()
	e.Info.Command = nil
	d.sessionMu.Lock()
	e.Run = d.newRunLocked() // a run of this daemon's, recovered
	if err := d.storeSessionLocked(id, e); err != nil {
		d.sessionMu.Unlock()
		if bridge != nil {
			bridge.Detach()
		}
		_ = s.Detach()
		return false, err
	}
	release := d.restoreSessionTokens(run, e, launch, pty.meta)
	done := d.wireLiveSessionLocked(s, e)
	d.sessionMu.Unlock()
	d.pluginSessionStarted(s)
	d.postWireLiveSession(s, e, func() {
		if bridge != nil {
			bridge.Close()
		}
		release()
		var metas []corewire.Metadata
		if server != nil {
			metas = append(metas, server.meta)
		}
		if err := cleanupRecoveredFiles(run, id, e, metas); err != nil {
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
		tokens.tokens = map[string]string{}
	}
	tokens.tokens[id] = string(raw)
}

func (d *Daemon) restoreSessionTokens(run string, e savedSession, launch agentspec.Launch, m corewire.Metadata) func() {
	id := m.SessionID
	d.hookTokens.restore(id, hookTokenFile(run, id))
	d.liveTokens.restore(id, liveTokenFile(run, id))
	leaseGen, releaseLease := d.mcpLeases.restoreSession(run, id)
	raw, err := os.ReadFile(agentTokenFile(run, id))
	if err != nil || len(raw) == 0 {
		return releaseLease
	}
	release := d.projectAgents.registerPeer(d.ctx, id, e.ParentID, e.ParentNodeID, string(raw))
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

// closeUnattachedCores retries a quarantined session on an explicit close.
// Each socket is derived from the durable identity. Keep "closing" on failure.
func (d *Daemon) closeUnattachedCores(id string, e savedSession) error {
	run, err := d.runDir()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	for _, runID := range []string{e.RunID, e.CodexRunID} {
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
		if _, err = d.recoverCoreSession(ctx, run, nil, id, savedSession{}, []corewire.Metadata{m}); err != nil {
			return err
		}
	}
	return nil
}

// Remove only paths derived from an owned generation. An orphan can share
// its session ID (and helper filenames) with the current generation.
func cleanupRecoveredFiles(run, id string, e savedSession, metas []corewire.Metadata) error {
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
		if m.RunID != e.CodexRunID || m.Codex == nil || m.Codex.Transport != "unix" || !validCodexEndpoint(run, e, m.Codex) {
			continue
		}
		sock := strings.TrimPrefix(m.Codex.Addr, "unix://")
		remove(sock)
		if isPrivateCodexSocketDir(sock, "mako-cx-") || isPrivateCodexSocketDir(sock, "mako-codex-") {
			remove(filepath.Dir(sock))
		}
	}
	if e.Sandbox != "" {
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

func validCodexEndpoint(run string, e savedSession, endpoint *corewire.CodexMeta) bool {
	if endpoint == nil {
		return false
	}
	id := e.Info.GetId()
	if runtime.GOOS == "windows" {
		u, err := url.Parse(endpoint.Addr)
		return err == nil && endpoint.Transport == "ws" && u.Scheme == "ws" && net.ParseIP(u.Hostname()).IsLoopback() && endpoint.TokenFile == filepath.Join(run, "codex-"+id+".tok")
	}
	path, ok := strings.CutPrefix(endpoint.Addr, "unix://")
	if !ok || endpoint.Transport != "unix" || endpoint.TokenFile != "" || filepath.Clean(path) != path {
		return false
	}
	if e.Sandbox == "" {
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

func (d *Daemon) restartRecoveredCodex(ctx context.Context, e savedSession, endpoint corewire.CodexMeta, cfg codexServerLaunchConfig, threadID string, overrides codexRestartOverrides) (*codexRestartOutcome, error) {
	r := e.Request
	// One configuration, read once, the launch is resolved and homed in.
	f := d.followed()
	configured := agentspec.WithShell(f.agents, f.shell)
	launch, err := resolveOpenLaunch(r, r.GetEnv(), configured)
	if err != nil {
		return nil, err
	}
	if len(launch.Command) == 0 || !isNative("codex", launch.Command[0]) {
		return nil, fmt.Errorf("native Codex launch unavailable")
	}
	launch.Sandbox = e.Sandbox
	home, err := d.withSandboxHome("codex", &launch, f.isolateHome)
	if err != nil {
		return nil, err
	}
	if err = d.resolveLaunchSecretsWith(ctx, "codex", r.GetProfile(), r.GetEnv(), configured, &launch); err != nil {
		return nil, err
	}
	id := cfg.sessionID
	launch.SetEnv("MAKO_SESSION", id)
	d.setSessionEnv(id, e.ParentID, e.ParentNodeID, r, &launch)
	extra := d.projectDirs(cfg.project)
	launch.Command = withProjectDirs("codex", launch.Command, extra)
	servers := d.resolveExternalServers(ctx, launch.ContextServers)
	if d.sessionAgentMCPEnabled(e.Info) && d.projectAgents.peer(id) != nil {
		servers = append(servers, agent.Server{ID: agentMCPName, Command: d.hookBinary, Args: []string{agentMCPArg, filepath.Join(cfg.runDir, "agents.sock")}, Env: map[string]string{"MAKO_SESSION": id}})
		launch.SetEnv("AGENT_MAKO_SOCKET", filepath.Join(cfg.runDir, agentCLISock))
	}
	if srv, ok := agentreg.As[agent.Servers]("codex"); ok {
		if _, err := srv.WithServers(&launch.Launch, d.withSecretShims(servers, id, true), cfg.runDir, id); err != nil {
			return nil, err
		}
	}
	if e.Sandbox != "" {
		var box *sandbox.Spec
		box, err = d.sandboxSpec(id, "codex", e.Sandbox, sandboxRoots(cfg.project, extra), home)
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
	}
	cfg.serverEnv = launch.Env
	cfg.split = appserver.SplitRemoteLaunch(launch.Command)
	cfg.stateDirKey = codexStateDirKey(launch.Env)
	out, err := d.restartManagedCodexServer(ctx, cfg, threadID, overrides)
	if err == nil {
		env := maps.Clone(launch.Env)
		maps.Copy(env, out.tuiEnv)
		out.tuiEnv = env
	}
	return out, err
}

func (d *Daemon) restoreACP(ctx context.Context, run string, e savedSession, peer *bootController) (bool, error) {
	info := e.Info
	id := info.GetId()
	if peer == nil && e.Sandbox != "" {
		// Without a core of its own, the session dials an agent mako did
		// not start, which its sandbox can't confine: one saved before
		// sandboxes were refused for those. It stays as saved, refused
		// before anything is done for it, until it is closed.
		return false, fmt.Errorf("agent %q: %w", info.GetAgent(), errSandboxEndpoint)
	}
	if peer == nil && d.coreBinary == "" {
		// Its connection is a core's to keep (errEndpointSessionCore): one
		// this daemon, without one, neither has nor makes.
		return false, fmt.Errorf("agent %q: %w", info.GetAgent(), errEndpointSessionCore)
	}
	launch, err := e.resolveLaunch(e.Request, e.Request.GetEnv(), d.agents())
	if err != nil {
		return false, err
	}
	if !launch.IsACP() {
		return false, fmt.Errorf("saved agent %q no longer uses ACP", info.GetAgent())
	}
	if peer == nil && e.ACP != nil {
		// The bridge speaks for the endpoint it reconnects to, which the
		// configuration may since have moved: the model catalog it records,
		// for one, is that endpoint's.
		// Its other settings are the configuration's, or none: one its
		// agent no longer has (as a stdio agent's, with no acp block).
		var acp agentspec.ACPSettings
		if launch.ACP != nil {
			acp = *launch.ACP
		}
		acp.Transport, acp.Endpoint = acpSpecTransport(e.ACP.Transport), e.ACP.Endpoint
		launch.ACP, launch.Command = &acp, nil
	}
	launch.Sandbox = e.Sandbox
	dirs := d.projectDirs(info.GetProject())
	var box *sandbox.Spec
	if e.Sandbox != "" {
		home, err := d.withSandboxHome(info.GetAgent(), &launch, d.isolateHome())
		if err != nil {
			return false, err
		}
		box, err = d.sandboxSpec(id, info.GetAgent(), e.Sandbox, sandboxRoots(info.GetProject(), dirs), home)
		if err != nil {
			return false, err
		}
		box.Temp = filepath.Join(os.TempDir(), "mako-sandbox-"+id)
	}
	b := d.newACPBridge(nil, id, info.GetAgent(), info.GetProfile(), info.GetProject(), dirs, launch, box, info.GetConversationId(), e.TranscriptPath)
	b.runID = e.RunID
	m := corewire.Metadata{SessionID: id}
	if peer != nil {
		m = peer.meta
		if e.ACP != nil && (m.ACP.Endpoint != e.ACP.Endpoint || m.ACP.Transport != e.ACP.Transport) {
			b.cancel()
			return false, errors.New("core ACP endpoint differs from saved session")
		}
		if e.ACP == nil && m.Mode == corewire.ModeExec {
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
		b.coreMeta = *e.ACP
	}
	b.protoVersion = b.coreMeta.ProtocolVersion
	b.acpSessionID.Store(b.coreMeta.AgentSessionID)
	if info.GetAgent() == "omp" {
		if e.ACPSessionID != "" && b.acpSessionID.Load() != "" && b.acpSessionID.Load() != e.ACPSessionID {
			b.cancel()
			return false, errors.New("core ACP session ID differs from saved OMP session")
		}
		b.acpSessionID.Store(cmp.Or(e.ACPSessionID, b.acpSessionID.Load()))
		if b.acpSessionID.Load() == "" && b.coreMeta.Transport != "stdio" {
			b.cancel()
			return false, errors.New("missing saved OMP ACP session ID")
		}
	}
	s, err := session.StartHeadless(session.Spec{ID: id, NodeID: info.GetNodeId(), Agent: b.agentName, Profile: b.profile, Project: b.project, Worktree: info.GetWorktree(), Caps: acp.Caps, OnChange: d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnLifecycleEvent:     d.pluginLifecycleEvent, OnClose: b.Close, OnDetach: b.Detach})
	if err != nil {
		b.cancel()
		return false, err
	}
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
		if err := b.restoreEndpoint(ctx, e.ACPInit); err != nil {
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
	e.ACPSessionID, e.Info, e.Intent, e.AgentPID, e.ACP = b.acpSessionID.Load(), s.Info(), "live", b.agentPID, &b.coreMeta
	if e.Sandbox != "" {
		if peer != nil {
			e.ExemptADBPorts = normalizeExemptADBPorts(append(slices.Clone(e.ExemptADBPorts), extractExemptADBPortsFromEnv(peer.meta.TranscriptEnv)...))
		} else {
			e.ExemptADBPorts = normalizeExemptADBPorts(e.ExemptADBPorts)
		}
	} else {
		e.ExemptADBPorts = nil
	}
	e.Info.Command = nil
	if b.coreMeta.ConnectionID != "" {
		e.ACPInit, _ = b.checkpointInitRaw()
	}
	d.sessionMu.Lock()
	e.Run = d.newRunLocked() // a run of this daemon's, recovered
	if err := d.storeSessionLocked(id, e); err != nil {
		d.sessionMu.Unlock()
		return false, err
	}
	release := d.restoreSessionTokens(run, e, launch, m)
	d.setACPBridge(id, b)
	done := d.wireLiveSessionLocked(s, e)
	d.sessionMu.Unlock()
	d.pluginSessionStarted(s)
	d.postWireLiveSession(s, e, func() {
		_ = b.Close()
		d.removeACPBridge(id, b)
		release()
		if err := cleanupRecoveredFiles(run, id, e, nil); err != nil {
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
	if b.protoVersion == "v2" && b.coreMeta.ConnectionID != "" && len(initRaw) > 0 {
		t, err := dialACPEndpoint(ctx, b.coreMeta)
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

	t, err := dialACPEndpoint(ctx, b.coreMeta)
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

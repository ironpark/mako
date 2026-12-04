package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/shim"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/shimwire"
	"google.golang.org/protobuf/proto"
)

// reattachShims groups the two Codex controllers under one durable owner.
// Stale generations have independent deadlines, as do unrelated sessions.
func (d *Daemon) reattachShims(ctx context.Context, run string) (map[string]bool, []shimwire.Metadata, []shimwire.Metadata, error) {
	d.sessionMu.Lock()
	entries := maps.Clone(d.saved)
	d.sessionMu.Unlock()
	if _, err := makoenv.EnsureShimSocketDir(run); err != nil {
		return nil, nil, nil, err
	}
	owned := make(map[string][]shimwire.Metadata)
	var orphans []shimwire.Metadata
	paths, err := os.ReadDir(filepath.Join(run, "shims"))
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, nil, err
	}
	for _, path := range paths {
		if !path.Type().IsRegular() || filepath.Ext(path.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(run, "shims", path.Name()))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		var m shimwire.Metadata
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, nil, nil, fmt.Errorf("read shim metadata %s: %w", path.Name(), err)
		}
		key, err := shimwire.FileKey(m.SessionID, m.RunID)
		if err != nil || key+".json" != path.Name() {
			return nil, nil, nil, fmt.Errorf("shim identity mismatch: %s", path.Name())
		}
		e := entries[m.SessionID]
		if e.Intent != "" && (m.RunID == e.RunID || m.RunID == e.CodexRunID) {
			owned[m.SessionID] = append(owned[m.SessionID], m)
		} else {
			orphans = append(orphans, m)
		}
	}

	liveIDs := make(map[string]bool)
	var live, quarantine []shimwire.Metadata
	var mu sync.Mutex
	var wg sync.WaitGroup
	var journalErr error
	var finished []string
	probe := func(id string, e savedSession, metas []shimwire.Metadata) {
		wg.Go(func() {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			running, err := d.recoverShimSession(probeCtx, run, id, e, metas)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				d.log.Warn("shim recovery deferred", "session", id, "err", err)
				quarantine = append(quarantine, metas...)
				if len(metas) == 0 {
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
		if e.Intent != "" {
			probe(id, e, owned[id])
		}
	}
	for _, m := range orphans {
		probe(m.SessionID, savedSession{}, []shimwire.Metadata{m})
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
		}
	}
	return liveIDs, live, quarantine, errors.Join(journalErr, ctx.Err())
}

type bootController struct {
	meta        shimwire.Metadata
	client      *shim.Client
	stopTimeout func() bool
}

func (b *bootController) release() {
	if b.client != nil {
		b.stopTimeout()
		_ = b.client.Detach()
	}
}

func (d *Daemon) recoverShimSession(ctx context.Context, run, id string, e savedSession, metas []shimwire.Metadata) (bool, error) {
	var pty, server *bootController
	var controllers []*bootController
	defer func() {
		for _, b := range controllers {
			b.release()
		}
	}()
	var exitCode *int64
	for _, m := range metas {
		if m.ProtoVersion != shimwire.ProtoVersion || (m.Mode != shimwire.ModePTY && m.Mode != shimwire.ModeExec) {
			return false, fmt.Errorf("unsupported shim version %d or mode %q", m.ProtoVersion, m.Mode)
		}
		addr, err := shimwire.SocketAddr(run, id, m.RunID)
		if err != nil {
			return false, err
		}
		c, err := shim.DialAddr(ctx, addr, m.Token, id, m.RunID)
		if err != nil {
			if (os.IsNotExist(err) || errors.Is(err, syscall.ECONNREFUSED)) && shimGone(m.ShimPID) {
				if m.Exited && m.Mode == shimwire.ModePTY {
					exitCode = new(m.ExitCode)
				}
				continue
			}
			return false, err
		}
		b := &bootController{meta: m, client: c, stopTimeout: context.AfterFunc(ctx, func() { _ = c.Detach() })}
		controllers = append(controllers, b)
		h := c.Hello()
		if h.ProtoVersion != shimwire.ProtoVersion || h.Mode != m.Mode {
			return false, fmt.Errorf("shim HELLO does not match metadata")
		}
		if e.Intent == "" {
			continue
		}
		switch {
		case m.RunID == e.RunID && m.Mode == shimwire.ModePTY:
			pty = b
			if h.Exited {
				exitCode = new(h.ExitCode)
			}
		case m.RunID == e.CodexRunID && m.Mode == shimwire.ModeExec && m.Role == "codex-server":
			server = b
		default:
			return false, fmt.Errorf("unexpected mode for run %s", m.RunID)
		}
	}
	switch e.Intent {
	case "live", "starting":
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
	return false, d.storeSessionLocked(id, e.stopped(e.Info.ExitCode))
}

func shimGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return errors.Is(err, os.ErrProcessDone)
	}
	defer p.Release()
	err = p.Signal(syscall.Signal(0))
	return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
}

func (d *Daemon) restorePTY(ctx context.Context, run string, e savedSession, pty, server *bootController) (bool, error) {
	id := pty.meta.SessionID
	info := e.Info
	spec := session.Spec{ID: id, NodeID: info.GetNodeId(), Agent: info.GetAgent(), Profile: info.GetProfile(), Project: info.GetProject(), Worktree: info.GetWorktree(),
		Env: pty.meta.TranscriptEnv, RunID: e.RunID, OnChange: d.pokeStatus}
	if d.shimBinary != "" {
		spec.Spawner = d.sessionSpawner(run)
	}
	// The launch command may have held secrets, so it is never journaled.
	launch, launchErr := resolveSavedLaunch(e, d.agents())
	if launchErr == nil && len(launch.Command) > 0 {
		spec.Shown = launch.Command[:1]
	}
	s, err := session.AttachShimClientWithSpec(session.AttachSpec{Spec: spec, Scope: pty.meta.Scope, StartedAt: protocol.TimeOf(info.GetStartedAt()),
		ConversationID: info.GetConversationId(), TranscriptPath: e.TranscriptPath, Name: info.GetName(), AutoTitle: info.GetAutoTitle()}, pty.client)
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
		if !validCodexEndpoint(run, e, server.meta.Codex) {
			_ = s.Detach()
			return false, fmt.Errorf("invalid saved Codex endpoint")
		}
		cfg := codexServerLaunchConfig{runDir: run, sessionID: id, project: spec.Project, ShimBinary: d.shimBinary, BuildHash: d.shimBuildHash, CodexRunID: e.CodexRunID, WriteAheadRunID: d.codexWriteAhead(id)}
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
			tier := bridge.serviceTierOverride
			bridge.mu.Unlock()
			return d.restartRecoveredCodex(ctx, cur, endpoint, cfg, threadID, tier)
		}
		bridge.mu.Unlock()
	} else {
		e.CodexRunID = ""
	}
	if s.Info().GetTitle() == "" {
		s.SetTitle(info.GetTitle())
	}
	e.Intent, e.AgentPID = "live", s.PID()
	e.Info = s.Info()
	e.Info.Command = nil
	d.sessionMu.Lock()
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
	d.postWireLiveSession(s, e, func() {
		if bridge != nil {
			bridge.Close()
		}
		release()
		var metas []shimwire.Metadata
		if server != nil {
			metas = append(metas, server.meta)
		}
		if err := cleanupRecoveredFiles(run, id, e, metas); err != nil {
			d.log.Warn("clean recovered session files", "id", id, "err", err)
		}
	}, done)
	return true, nil
}

func resolveSavedLaunch(e savedSession, configured map[string]agentspec.Agent) (agentspec.Launch, error) {
	r := e.Request
	return agentspec.ResolveWith(r.GetAgent(), r.GetProfile(), r.GetArgs(), r.GetEnv(), agentspec.ResolveOptions{Model: r.GetModel(), Effort: r.GetEffort(), Yolo: r.Yolo, WorkDir: r.GetProject()}, configured)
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

func (d *Daemon) restoreSessionTokens(run string, e savedSession, launch agentspec.Launch, m shimwire.Metadata) func() {
	id := m.SessionID
	d.hookTokens.restore(id, hookTokenFile(run, id))
	d.liveTokens.restore(id, liveTokenFile(run, id))
	raw, err := os.ReadFile(agentTokenFile(run, id))
	if err != nil || len(raw) == 0 {
		return func() {}
	}
	release := d.projectAgents.registerPeer(d.ctx, id, e.ParentID, e.ParentNodeID, string(raw))
	if len(launch.Command) == 0 {
		return release
	}
	driver, _ := agentreg.ByProgram(launch.Command[0])
	takes, ok := driver.Driver.(agent.Servers)
	if !ok {
		return release
	}
	shared, ok := takes.(agent.SharedMCPConfig)
	perSession := !ok || !shared.SharesMCPConfig()
	d.projectAgents.setRefresh(id, func(ctx context.Context, info *protocol.SessionInfo) {
		a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
		next := d.resolveExternalServers(ctx, profileContextServers(a, info.GetProfile()))
		if d.sessionAgentMCPEnabled(info) {
			next = append(next, agent.Server{ID: agentMCPName, Command: d.hookBinary, Args: []string{agentMCPArg, filepath.Join(run, "agents.sock")}, Env: map[string]string{"MAKO_SESSION": id}})
		}
		next = d.withSecretShims(next, id, perSession)
		_, _ = takes.WithServers(&agent.Launch{Command: []string{launch.Command[0]}, Env: maps.Clone(m.TranscriptEnv)}, next, run, id)
	})
	return release
}

// closeUnattachedShims retries a quarantined session on an explicit close.
// Each socket is derived from the durable identity. Keep "closing" on failure.
func (d *Daemon) closeUnattachedShims(id string, e savedSession) error {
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
		path, err := shimwire.MetadataPath(run, id, runID)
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
		var m shimwire.Metadata
		if err = json.Unmarshal(raw, &m); err != nil {
			return err
		}
		if m.SessionID != id || m.RunID != runID {
			return fmt.Errorf("shim identity mismatch: %s", path)
		}
		if _, err = d.recoverShimSession(ctx, run, id, savedSession{}, []shimwire.Metadata{m}); err != nil {
			return err
		}
	}
	return nil
}

// Remove only paths derived from an owned generation. An orphan can share
// its session ID (and helper filenames) with the current generation.
func cleanupRecoveredFiles(run, id string, e savedSession, metas []shimwire.Metadata) error {
	if !shimwire.ValidSessionID(id) {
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
		if match, _ := filepath.Match("/tmp/mako-cx-*/s.sock", sock); match {
			remove(filepath.Dir(sock))
		}
	}
	if e.Sandbox != "" {
		errs = append(errs, os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)))
	}
	return errors.Join(errs...)
}

func validCodexEndpoint(run string, e savedSession, endpoint *shimwire.CodexMeta) bool {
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
		return path == codexSocketPath(run, id)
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
	return err == nil && st.IsDir() && st.Mode().Perm() == 0700
}

func (d *Daemon) restartRecoveredCodex(ctx context.Context, e savedSession, endpoint shimwire.CodexMeta, cfg codexServerLaunchConfig, threadID, tier string) (*codexRestartOutcome, error) {
	r := e.Request
	configured := d.agents()
	launch, err := resolveSavedLaunch(e, configured)
	if err != nil {
		return nil, err
	}
	if len(launch.Command) == 0 || !isNative("codex", launch.Command[0]) {
		return nil, fmt.Errorf("native Codex launch unavailable")
	}
	launch.Sandbox = e.Sandbox
	home, err := d.withSandboxHome("codex", &launch)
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
	if _, err := new(codex.Agent).WithServers(&launch.Launch, d.withSecretShims(servers, id, true), cfg.runDir, id); err != nil {
		return nil, err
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
		launch.Command = codex.WithoutOwnSandboxTopLevel(launch.Command)
		cfg.sandbox = box
	}
	cfg.serverEnv = launch.Env
	cfg.split = codex.SplitRemoteLaunch(launch.Command)
	cfg.stateDirKey = codexStateDirKey(launch.Env)
	out, err := d.restartManagedCodexServer(ctx, cfg, threadID, tier)
	if err == nil {
		env := maps.Clone(launch.Env)
		maps.Copy(env, out.tuiEnv)
		out.tuiEnv = env
	}
	return out, err
}

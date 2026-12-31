package codexbridge

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

func newCodexCoreRunID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func newCodexCoreScope() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func drainCoreExecEvents(c *core.Client, exited chan struct{}, tail *stderrTail, onOutput func([]byte), onEnd func()) {
	var once sync.Once
	markExited := func() {
		if exited != nil {
			once.Do(func() { close(exited) })
		}
	}
	if c == nil {
		if onEnd != nil {
			onEnd()
		}
		markExited()
		return
	}
	defer func() {
		if onEnd != nil {
			onEnd()
		}
		markExited()
	}()
	for ev := range c.Events() {
		switch ev.Type {
		case corewire.FrameOutput:
			if len(ev.Data) > 0 {
				if tail != nil {
					_, _ = tail.Write(ev.Data)
				}
				if onOutput != nil {
					onOutput(ev.Data)
				}
			}
		case corewire.FrameExited:
			markExited()
		}
	}
}

// supportsCodexAppServer probes whether Codex supports managed app-server mode.
// Requires a validated launchgate.CheckedLaunch (Invariant I9). When cl is sandboxed,
// every probe subprocess is strictly wrapped inside cl's sandbox.Spec via
// launchgate.CheckedLaunch.Aux — an unconfined host probe is NEVER executed (#184-3).
func (m *Manager) SupportsAppServer(ctx context.Context, cl launchgate.CheckedLaunch, program string) bool {
	if !cl.Valid() || program == "" {
		return false
	}
	entry, ok := agentreg.ByProgram(program)
	if !ok {
		entry, ok = agentreg.Lookup("codex")
	}
	if !ok {
		return false
	}
	req := agent.ProbeRequest{
		Program: program,
		Env:     agent.SanitizeEnvMap(cl.Env()),
	}
	var res agent.ProbeResult
	if cl.Sandbox() != "" {
		runner := agent.ProbeRunnerFunc(func(pctx context.Context, prog string, args []string, timeout time.Duration, env map[string]string) agent.ProbeOutput {
			probeArgv := make([]string, 0, 1+len(args))
			probeArgv = append(probeArgv, prog)
			probeArgv = append(probeArgv, args...)
			aux := cl.Aux(probeArgv)
			wrapped, err := aux.CommandArgv()
			if err != nil {
				return agent.ProbeOutput{ExitCode: -1, Err: err}
			}
			mergedEnv := aux.Env()
			if mergedEnv == nil {
				mergedEnv = map[string]string{}
			}
			for k, v := range env {
				mergedEnv[k] = v
			}
			return m.probes.RunCommand(pctx, wrapped[0], wrapped[1:], timeout, mergedEnv)
		})
		res = m.probes.ProbeDriverWithRunner(ctx, entry.Driver, agent.ProbeAppServer, req, runner, "sandbox:"+cl.Sandbox())
	} else {
		res = m.probes.ProbeDriver(ctx, entry.Driver, agent.ProbeAppServer, req)
	}
	if res.Status == agent.SupportedUnknown {
		m.runtime().Logger().Warn("codex: app-server capability probe inconclusive", "program", program, "detail", res.Detail)
	}
	return res.Status.Supported()
}

// BuildServerCommand is the single shared command builder for `codex app-server`
// across normal start, crash-reattach restart, and offline Codex rewind
// (Invariant I9, #184-5). It preserves split.ServerArgs (including profile -c
// flags), inherits cl's isolated/sandbox home env, wraps the command via
// launchgate.CheckedLaunch.Aux when confined, and refuses ExternalRemote launches.
func BuildServerCommand(
	cl launchgate.CheckedLaunch,
	split appserver.RemoteLaunchSplit,
	listenArg string,
	extraServerArgs []string,
	envOverride map[string]string,
) ([]string, map[string]string, error) {
	if !cl.Valid() {
		return nil, nil, errors.New("codex app-server: unchecked launch")
	}
	if split.ExternalRemote || appserver.HasExternalRemoteFlag(cl.Command()) {
		return nil, nil, errors.New("codex app-server: external --remote sessions are not supported")
	}
	rawArgv, err := appserver.BuildServerArgv(split, listenArg, extraServerArgs, cl.Sandbox() != "")
	if err != nil {
		return nil, nil, err
	}
	aux := cl.Aux(rawArgv)
	argv, err := aux.CommandArgv()
	if err != nil {
		return nil, nil, err
	}
	env := aux.Env()
	if len(envOverride) > 0 {
		if env == nil {
			env = make(map[string]string, len(envOverride))
		}
		maps.Copy(env, envOverride)
	}
	return argv, env, nil
}

func (m *Manager) startAppServerProcess(ctx context.Context, cfg ServerLaunchConfig) (*codexStartedServer, error) {
	// Serialize per-CODEX_HOME startup so concurrent launches do not collide on
	// Codex's shared SQLite state database, and retry up to 3 times on SQLite
	// runtime init failure.
	queueCtx, queueCancel := context.WithTimeout(ctx, codexStartupQueueTimeout)
	releaseLane, err := m.startup.Acquire(queueCtx, cfg.StateDirKey)
	queueCancel()
	if err != nil {
		return nil, err
	}
	defer releaseLane()

	var (
		tr         *codexAppServerTransport
		coreClient *core.Client
		codexRunID string
		cmd        *exec.Cmd
		exited     chan struct{}
		client     *appserver.AppServerClient
		remoteAddr string
		initRes    appserver.InitializeResult
	)
	for attempt := 1; attempt <= codexStartupMaxAttempts; attempt++ {
		var attemptErr error
		tr, attemptErr = newCodexAppServerTransport(cfg.RunDir, SandboxSockForSpec(cfg.Sandbox), cfg.SessionID)
		if attemptErr != nil {
			return nil, attemptErr
		}

		var (
			argv      []string
			serverEnv map[string]string
		)
		argv, serverEnv, attemptErr = BuildServerCommand(cfg.Checked, cfg.Split, tr.listenArg, tr.extraServerArgs, cfg.ServerEnv)
		if attemptErr != nil {
			tr.cleanupFiles()
			return nil, attemptErr
		}

		tail := &stderrTail{}
		if cfg.CoreBinary != "" {
			runID := cfg.CodexRunID
			needWriteAhead := false
			if attempt > 1 || !corewire.ValidRunID(runID) {
				var idErr error
				runID, idErr = newCodexCoreRunID()
				if idErr != nil {
					tr.cleanupFiles()
					return nil, idErr
				}
				needWriteAhead = true
			}
			if needWriteAhead && cfg.WriteAheadRunID != nil {
				if waErr := cfg.WriteAheadRunID(runID); waErr != nil {
					tr.cleanupFiles()
					return nil, waErr
				}
			}
			scope, scopeErr := newCodexCoreScope()
			if scopeErr != nil {
				tr.cleanupFiles()
				return nil, scopeErr
			}
			buildHash := cfg.BuildHash
			if buildHash == "" {
				buildHash = core.StagedBuildHash(cfg.CoreBinary)
			}
			maxLogBytes := cfg.MaxDetachedLogBytes
			if maxLogBytes <= 0 {
				maxLogBytes = m.runtime().MaxDetachedLogBytes
			}
			bootCfg := corewire.BootConfig{
				SessionID:           cfg.SessionID,
				RunID:               runID,
				Role:                "codex-server",
				Mode:                corewire.ModeExec,
				BuildHash:           buildHash,
				Argv:                argv,
				Dir:                 cfg.Project,
				Env:                 MergeEnvSlice(os.Environ(), serverEnv),
				Scope:               scope,
				CleanupPaths:        tr.coreCleanupPaths(),
				Codex:               tr.initialCodexMeta(),
				MaxDetachedLogBytes: maxLogBytes,
			}
			var spawnErr error
			coreClient, _, spawnErr = core.Spawn(ctx, cfg.CoreBinary, cfg.RunDir, bootCfg)
			if spawnErr != nil {
				tr.cleanupFiles()
				return nil, spawnErr
			}
			codexRunID = runID
			cmd = nil
			exited = make(chan struct{})

			bootCtx, bootCancel := context.WithTimeout(ctx, codexServerBootTimeout)
			client, remoteAddr, attemptErr = tr.waitReadyCore(bootCtx, coreClient, exited, tail)
			if attemptErr == nil {
				initRes, attemptErr = client.Initialize(bootCtx, appserver.NonOriginatingClientName, appserver.NonOriginatingClientVersion, true)
			}
			bootCancel()
			if attemptErr == nil {
				return &codexStartedServer{
					tr:         tr,
					coreClient: coreClient,
					codexRunID: codexRunID,
					exited:     exited,
					client:     client,
					remoteAddr: remoteAddr,
					initRes:    initRes,
				}, nil
			}
		} else {
			cmd = exec.Command(argv[0], argv[1:]...)
			cmd.Dir = cfg.Project
			cmd.Stdout = io.Discard
			stderrPipe, pipeErr := cmd.StderrPipe()
			if pipeErr != nil {
				tr.cleanupFiles()
				return nil, pipeErr
			}
			cmd.Env = MergeEnvSlice(os.Environ(), serverEnv)
			ConfigureServerCmd(cmd)

			if startErr := safeexec.Start(cmd); startErr != nil {
				tr.cleanupFiles()
				return nil, startErr
			}
			startedCodexServerCmd(cmd)
			exited = make(chan struct{})
			go func(c *exec.Cmd, done chan struct{}) {
				_ = c.Wait()
				close(done)
			}(cmd, exited)

			bootCtx, bootCancel := context.WithTimeout(ctx, codexServerBootTimeout)
			client, remoteAddr, attemptErr = tr.waitReady(bootCtx, exited, stderrPipe, tail)
			if attemptErr == nil {
				initRes, attemptErr = client.Initialize(bootCtx, appserver.NonOriginatingClientName, appserver.NonOriginatingClientVersion, true)
			}
			bootCancel()
			if attemptErr == nil {
				return &codexStartedServer{
					tr:         tr,
					cmd:        cmd,
					exited:     exited,
					client:     client,
					remoteAddr: remoteAddr,
					initRes:    initRes,
				}, nil
			}
		}

		if client != nil {
			_ = client.Close()
			client = nil
		}
		if coreClient != nil {
			_ = coreClient.Close(2 * time.Second)
			coreClient = nil
		} else {
			stopCodexServerCmd(cmd, exited)
		}
		tr.cleanupFiles()

		stderrText := tail.String()
		if attempt < codexStartupMaxAttempts && ctx.Err() == nil && isCodexSQLiteStartupError(stderrText) {
			m.runtime().Logger().Warn("codex app-server: SQLite state startup failed; retrying with fresh process",
				"session", cfg.SessionID, "attempt", attempt, "max_attempts", codexStartupMaxAttempts, "err", attemptErr)
			continue
		}
		return nil, attemptErr
	}
	return nil, errors.New("codex app-server: startup attempts exhausted")
}

// buildCodexRemoteTUICommand constructs the `codex --remote` command line and
// transport environment overrides for either a resumed thread or a fresh session.
// Place `--` before positional args when a prompt is present so prompts starting
// with `-` (e.g. `-fix-me`) are never misparsed as CLI flags.
func buildCodexRemoteTUICommand(
	split appserver.RemoteLaunchSplit,
	tr *codexAppServerTransport,
	remoteAddr, threadID string,
	includeInitialPrompt bool,
) ([]string, map[string]string) {
	var extraArgs []string
	var extraEnv map[string]string
	if tr != nil {
		extraArgs = tr.extraTUIArgs
		extraEnv = tr.extraTUIEnv
	}
	tuiCmd := make([]string, 0, 6+len(extraArgs)+len(split.TUIArgs)+len(split.NewTUIArgs))
	tuiCmd = append(tuiCmd, split.Program, "--remote", remoteAddr)
	tuiCmd = append(tuiCmd, extraArgs...)
	if threadID != "" {
		tuiCmd = append(tuiCmd, "resume")
		tuiCmd = append(tuiCmd, split.TUIArgs...)
		if includeInitialPrompt && split.HasPrompt {
			tuiCmd = append(tuiCmd, "--", threadID, split.Prompt)
		} else {
			tuiCmd = append(tuiCmd, threadID)
		}
	} else {
		tuiCmd = append(tuiCmd, split.TUIArgs...)
		tuiCmd = append(tuiCmd, split.NewTUIArgs...)
		if includeInitialPrompt && split.HasPrompt {
			tuiCmd = append(tuiCmd, "--", split.Prompt)
		}
	}
	return tuiCmd, extraEnv
}

type RestartOverrides struct {
	Model       string
	Effort      string
	Approval    string
	Sandbox     string
	ServiceTier string
}

type BootSnapshot struct {
	Usage         *protocol.Usage
	BootAuth      appserver.EffectiveAuth
	ModelProvider string
	FastMode      bool
	Models        []agent.ModelInfo
	Entries       []appserver.ModelListEntry
	Model         string
	Effort        string
	Approval      string
	Sandbox       string
	CollabMode    string
	PermMode      string
}

func ResolveBootAuth(ctx context.Context, client *appserver.AppServerClient, env map[string]string, split appserver.RemoteLaunchSplit, modelProvider string) appserver.EffectiveAuth {
	if split.ExternalRemote {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
	}
	if split.OSS || split.LocalProvider != "" {
		prov := cmp.Or(split.LocalProvider, "oss")
		return appserver.EffectiveAuth{
			Kind:     appserver.CodexAuthExternalProv,
			Provider: prov,
			Via:      appserver.ExternalProviderLabel(prov),
		}
	}
	if profAuth := appserver.InspectProfileAuth(split.Profile, split.ProfileInvalid, split.ServerArgs, env); profAuth != nil {
		return *profAuth
	}
	auth, err := appserver.ResolveEffectiveAuth(ctx, client, modelProvider)
	if err != nil {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
	}
	return auth
}

func ReadBootSnapshot(ctx context.Context, client *appserver.AppServerClient, env map[string]string, split appserver.RemoteLaunchSplit) BootSnapshot {
	snap := BootSnapshot{Usage: &protocol.Usage{}}
	if rl, err := client.RateLimitsRead(ctx); err == nil {
		applyRateLimits(snap.Usage, rl.RateLimits)
	}
	var cfgRes appserver.ConfigReadResult
	if res, err := client.ConfigRead(ctx); err == nil {
		cfgRes = res
	}
	snap.ModelProvider = strings.TrimSpace(cfgRes.Config.ModelProvider)
	snap.BootAuth = ResolveBootAuth(ctx, client, env, split, snap.ModelProvider)
	entries, models, defaultModel, defaultEffort := FetchModelCatalog(ctx, client, env)
	snap.Entries = entries
	snap.Models = models

	snap.Model = cmp.Or(split.Model, cfgRes.Config.Model, defaultModel)
	snap.Effort = cmp.Or(split.Effort, cfgRes.Config.ModelReasoningEffort, defaultEffort)
	snap.Approval = cmp.Or(split.ApprovalPolicy, ParseApproval(cfgRes.Config.ApprovalPolicy))
	snap.Sandbox = cmp.Or(appserver.SandboxModeOf(split.Sandbox), appserver.SandboxModeOf(cfgRes.Config.SandboxMode))
	snap.PermMode = appserver.PermissionMode(snap.Approval, snap.Sandbox, "")

	if snap.Model != "" {
		snap.Usage.Model = snap.Model
	}
	if snap.Effort != "" {
		snap.Usage.Effort = snap.Effort
	}
	if snap.PermMode != "" {
		snap.Usage.PermissionMode = snap.PermMode
	}
	if tier := cmp.Or(split.ServiceTier, cfgRes.Config.ServiceTier); tier != "" {
		snap.FastMode = appserver.IsFastServiceTier(tier)
		snap.Usage.FastMode = new(snap.FastMode)
	}
	return snap
}

func (s *BootSnapshot) applyResumeResult(res appserver.ThreadResumeResult, fallbackTier string) {
	ApplyThreadMetadata(s.Usage, res.Model, res.ReasoningEffort, res.ApprovalPolicy, res.Sandbox, res.CollaborationMode)
	if s.Usage.GetModel() != "" {
		s.Model = s.Usage.GetModel()
	}
	if s.Usage.GetEffort() != "" {
		s.Effort = s.Usage.GetEffort()
	}
	if a := ParseApproval(res.ApprovalPolicy); a != "" {
		s.Approval = a
	}
	if sb := NormalizeSandbox(res.Sandbox); sb != "" {
		s.Sandbox = sb
	}
	if res.CollaborationMode != nil && res.CollaborationMode.Mode != "" {
		s.CollabMode = strings.TrimSpace(res.CollaborationMode.Mode)
	}
	if s.Usage.GetPermissionMode() != "" {
		s.PermMode = s.Usage.GetPermissionMode()
	}
	if res.ServiceTier != "" {
		s.FastMode = appserver.IsFastServiceTier(res.ServiceTier)
		s.Usage.FastMode = new(s.FastMode)
	} else if fallbackTier != "" {
		s.FastMode = appserver.IsFastServiceTier(fallbackTier)
		s.Usage.FastMode = new(s.FastMode)
	}
}

func (m *Manager) RestartManagedServer(ctx context.Context, cfg ServerLaunchConfig, prevThreadID string, overrides RestartOverrides) (*RestartOutcome, error) {
	started, err := m.startAppServerProcess(ctx, cfg)
	if err != nil {
		return nil, err
	}

	bootCtx, bootCancel := context.WithTimeout(ctx, codexServerBootTimeout)
	defer bootCancel()

	snap := ReadBootSnapshot(bootCtx, started.client, cfg.ServerEnv, cfg.Split)

	var (
		threadID      string
		threadPath    string
		resumedThread bool
		initGoal      *protocol.GoalStatus
	)
	if prevThreadID != "" {
		cwd := cmp.Or(cfg.Split.Cwd, cfg.Project)
		resumeParams := appserver.ThreadResumeParams{
			ThreadID:       prevThreadID,
			ExcludeTurns:   true,
			Cwd:            cwd,
			Model:          cmp.Or(overrides.Model, cfg.Split.Model),
			ServiceTier:    overrides.ServiceTier,
			ApprovalPolicy: cmp.Or(overrides.Approval, cfg.Split.ApprovalPolicy),
			Sandbox:        cmp.Or(overrides.Sandbox, cfg.Split.Sandbox),
		}
		if effort := cmp.Or(overrides.Effort, cfg.Split.Effort); effort != "" {
			resumeParams.Config = map[string]any{"model_reasoning_effort": effort}
		}
		res, err := ResumeThread(bootCtx, started.client, resumeParams)
		if err != nil {
			m.runtime().Logger().Warn("codex app-server: failed to resume thread after force restart",
				"session", cfg.SessionID, "thread", prevThreadID, "err", err)
		} else {
			threadID = cmp.Or(res.Thread.ID, prevThreadID)
			threadPath = res.Thread.Path
			resumedThread = threadID != ""
			snap.applyResumeResult(res, overrides.ServiceTier)
			if res.Thread.Goal != nil && threadID != "" {
				initGoal = appserver.MapThreadGoal(res.Thread.Goal, threadID, true, true, time.Now())
			}
		}
	}

	tuiCmd, tuiEnv := buildCodexRemoteTUICommand(cfg.Split, started.tr, started.remoteAddr, threadID, false)
	tuiCmd, err = m.SandboxedTUI(cfg.Sandbox, tuiCmd)
	if err != nil {
		_ = started.client.Close()
		if started.coreClient != nil {
			_ = started.coreClient.Close(2 * time.Second)
		} else {
			stopCodexServerCmd(started.cmd, started.exited)
		}
		started.tr.cleanupFiles()
		return nil, err
	}
	if agent.IsLoopbackURL(started.remoteAddr) {
		tmp := agent.Launch{Env: map[string]string{}}
		if v, ok := cfg.ServerEnv["NO_PROXY"]; ok {
			tmp.Env["NO_PROXY"] = v
		}
		if v, ok := cfg.ServerEnv["no_proxy"]; ok {
			tmp.Env["no_proxy"] = v
		}
		maps.Copy(tmp.Env, tuiEnv)
		agent.EnsureLocalProxyBypass(&tmp)
		tuiEnv = tmp.Env
	}
	initUsage := snap.Usage
	if initUsage.IsZero() {
		initUsage = nil
	}
	return &RestartOutcome{
		Client:        started.client,
		CoreClient:    started.coreClient,
		CodexRunID:    started.codexRunID,
		Cmd:           started.cmd,
		Exited:        started.exited,
		CleanupFiles:  started.tr.cleanupFiles,
		UserAgent:     started.initRes.UserAgent,
		InitUsage:     initUsage,
		BootAuth:      snap.BootAuth,
		ModelProvider: snap.ModelProvider,
		InitGoal:      initGoal,
		InitFastMode:  snap.FastMode,
		InitModels:    snap.Models,
		InitEntries:   snap.Entries,
		InitModel:     snap.Model,
		InitEffort:    snap.Effort,
		InitMode:      snap.PermMode,
		InitCollab:    snap.CollabMode,
		InitApproval:  snap.Approval,
		InitSandbox:   snap.Sandbox,
		ThreadID:      threadID,
		ThreadPath:    threadPath,
		ResumedThread: resumedThread,
		TUICmd:        tuiCmd,
		TUIEnv:        tuiEnv,
	}, nil
}

// sandboxedTUI is the command of a restarted session's TUI, in box when
// the session is sandboxed, as it was at the start: the TUI runs the
// session's shell and its ! commands.
func (m *Manager) SandboxedTUI(box *sandbox.Spec, tuiCmd []string) ([]string, error) {
	if box == nil {
		return tuiCmd, nil
	}
	return m.runtime().EffectiveConfinement().Command(*box, tuiCmd)
}

type CoreOptions struct {
	CoreBinary          string
	BuildHash           string
	CodexRunID          string
	MaxDetachedLogBytes int64
	WriteAheadRunID     func(codexRunID string) error
}

// prepareCodexAppServer starts a per-session `codex app-server` for native Codex
// sessions when supported by the installed CLI, establishes Mako's JSON-RPC client,
// pre-creates or resumes the thread, and rewrites launchgate.CheckedLaunch's command to
// `codex --remote`. If unsupported or startup fails, cl is left untouched so
// Mako falls back cleanly to direct PTY execution. Requires launchgate.CheckedLaunch (I9).
func (m *Manager) Prepare(
	ctx context.Context,
	sessionID string,
	cl launchgate.CheckedLaunch,
	conversationID, transcriptPath *string,
) (launchgate.CheckedLaunch, *Bridge, func()) {
	return m.PrepareWithCore(ctx, sessionID, cl, nil, conversationID, transcriptPath, CoreOptions{})
}

func (m *Manager) PrepareWithCore(
	ctx context.Context,
	sessionID string,
	cl launchgate.CheckedLaunch,
	run *sessionstore.Run,
	conversationID, transcriptPath *string,
	coreOpts CoreOptions,
) (launchgate.CheckedLaunch, *Bridge, func()) {
	noop := func() {}
	if !cl.Valid() {
		return cl, nil, noop
	}
	cmdLine := cl.Command()
	if len(cmdLine) == 0 {
		return cl, nil, noop
	}
	if _, native := agentreg.Native("codex", cmdLine[0]); !native {
		return cl, nil, noop
	}
	split := appserver.SplitRemoteLaunch(cmdLine)
	if split.SkipRemote || split.ExternalRemote {
		return cl, nil, noop
	}
	if !m.SupportsAppServer(ctx, cl, split.Program) {
		return cl, nil, noop
	}

	rt := m.runtime()
	runDir, err := rt.GetRunDir()
	if err == nil && runDir == "" {
		err = errors.New("empty run dir")
	}
	if err != nil {
		rt.Logger().Warn("codex app-server: no run dir; falling back to direct PTY", "session", sessionID, "err", err)
		return cl, nil, noop
	}

	project := cl.Dir()
	box := cl.Box()
	serverEnv := cl.Env()
	if serverEnv == nil {
		serverEnv = map[string]string{}
	}
	// Hooks configured via -c run inside codex app-server; pass MAKO_SESSION so
	// `mako hook` routes events back to this session.
	serverEnv["MAKO_SESSION"] = sessionID

	maxLogBytes := coreOpts.MaxDetachedLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = rt.MaxDetachedLogBytes
	}
	cfg := ServerLaunchConfig{
		RunDir:              runDir,
		SessionID:           sessionID,
		Project:             project,
		Split:               split,
		ServerEnv:           serverEnv,
		StateDirKey:         StateDirKey(serverEnv),
		CoreBinary:          coreOpts.CoreBinary,
		BuildHash:           coreOpts.BuildHash,
		CodexRunID:          coreOpts.CodexRunID,
		MaxDetachedLogBytes: maxLogBytes,
		WriteAheadRunID:     coreOpts.WriteAheadRunID,
		Checked:             cl,
		Sandbox:             box,
		Sandboxed:           cl.Sandbox() != "",
		Run:                 run,
	}

	started, err := m.startAppServerProcess(ctx, cfg)
	if err != nil {
		rt.Logger().Warn("codex app-server: startup failed; falling back to direct PTY", "session", sessionID, "err", err)
		return cl, nil, noop
	}
	if started.codexRunID != "" {
		cfg.CodexRunID = started.codexRunID
	}

	bridge := NewBridge(rt.Lifetime, sessionID, started.client, started.cmd, started.exited, started.tr.cleanupFiles)
	bridge.store = m.store
	bridge.run = run
	bridge.sandboxed = cl.Sandbox() != ""
	bridge.coreClient = started.coreClient
	bridge.launchCfg = &cfg
	bridge.serverUserAgent = started.initRes.UserAgent
	fail := func(msg string, err error) (launchgate.CheckedLaunch, *Bridge, func()) {
		m.runtime().Logger().Warn("codex app-server: "+msg+"; falling back to direct PTY", "session", sessionID, "err", err)
		bridge.Close()
		return cl, nil, noop
	}

	bootCtx, bootCancel := context.WithTimeout(ctx, codexServerBootTimeout)
	defer bootCancel()

	snap := ReadBootSnapshot(bootCtx, started.client, serverEnv, split)

	cwd := cmp.Or(split.Cwd, project)
	targetID := cmp.Or(*conversationID, split.ResumeID)
	var threadID, threadPath string
	if targetID != "" {
		resumeParams := appserver.ThreadResumeParams{
			ThreadID:       targetID,
			ExcludeTurns:   true,
			Cwd:            cwd,
			Model:          split.Model,
			ServiceTier:    split.ServiceTier,
			ApprovalPolicy: split.ApprovalPolicy,
			Sandbox:        split.Sandbox,
		}
		if split.Effort != "" {
			resumeParams.Config = map[string]any{"model_reasoning_effort": split.Effort}
		}
		res, err := ResumeThread(bootCtx, started.client, resumeParams)
		if err != nil {
			return fail("thread/resume failed", err)
		}
		threadID = cmp.Or(res.Thread.ID, targetID)
		if threadID == "" {
			return fail("empty thread id", errors.New("server returned empty thread id"))
		}
		threadPath = res.Thread.Path
		snap.applyResumeResult(res, "")

		bridge.mu.Lock()
		bridge.tid = threadID
		bridge.holdQueueLocked()
		bridge.pendingPath = threadPath
		bridge.subscribed = true
		bridge.applyBootSnapshotLocked(snap)
		if split.ServiceTier != "" {
			bridge.serviceTierOverride = split.ServiceTier
		}
		if res.Thread.Goal != nil {
			bridge.initGoal = appserver.MapThreadGoal(res.Thread.Goal, threadID, true, true, time.Now())
		}
		*conversationID = threadID
		if threadPath != "" && *transcriptPath == "" && homefs.CheckConfined(threadPath) == nil {
			if _, err := homefs.Stat(threadPath); err == nil {
				*transcriptPath = threadPath
			}
		}
		bridge.bound = *transcriptPath != ""
		bridge.mu.Unlock()
	} else {
		// Brand-new session: let the connected `--remote` TUI bootstrap its own
		// thread on this managed app-server rather than pre-creating an unmaterialized
		// 0-turn thread and passing `resume <id>`, which Codex rejects with
		// `no rollout found for thread id ... (code -32600)`.
		// The bridge receives `thread/started` as soon as the TUI creates the thread
		// and subscribes via `thread/resume` once the rollout materializes.
		bridge.mu.Lock()
		bridge.applyBootSnapshotLocked(snap)
		if split.ServiceTier != "" {
			bridge.serviceTierOverride = split.ServiceTier
		}
		bridge.mu.Unlock()
	}

	tuiCmd, tuiEnv := buildCodexRemoteTUICommand(split, started.tr, started.remoteAddr, threadID, true)
	cl = cl.MutateLaunch(func(dst *agentspec.Launch) {
		dst.Command = tuiCmd
		for k, v := range tuiEnv {
			dst.SetEnv(k, v)
		}
		if agent.IsLoopbackURL(started.remoteAddr) {
			agent.EnsureLocalProxyBypass(&dst.Launch)
		}
	})
	bridge.persistOverrides()

	m.runtime().Logger().Info("codex app-server ready", "session", sessionID, "thread", threadID, "remote", started.remoteAddr)
	return cl, bridge, bridge.Close
}

func (m *Manager) Attach(s *session.Session, b *Bridge) {
	if s == nil || b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.ensureInitLocked()
	initUsage := b.initUsage
	bootAuth := b.bootAuth
	bootEpoch := b.epoch
	reporter := b.usageReporter
	initGoal := b.initGoal
	initFastMode := b.initFastMode || b.fastMode
	b.fastMode = initFastMode
	b.store = m.store
	if b.run == nil && m.store != nil {
		if curRun, ok := m.store.Run(s.ID()); ok {
			b.run = curRun
		}
	}
	store, run := b.store, b.run
	b.session = s
	b.onTaskRelease = func() { m.hooks.RefreshActivity(s) }
	unsupported := b.bgUnsupported
	modes, modelIDs, efforts, protoCatalog, hasControls := b.controlsSnapshotLocked()
	b.mu.Unlock()

	if !unsupported {
		taskEpoch := s.BindTaskBridge()
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			s.ReleaseTaskBridge(taskEpoch)
			return
		}
		if b.bgUnsupported {
			b.mu.Unlock()
			s.ReleaseTaskBridge(taskEpoch)
		} else {
			b.taskEpoch = taskEpoch
			b.mu.Unlock()
		}
	}

	m.mu.Lock()
	if m.bridges == nil {
		m.bridges = map[string]*Bridge{}
	}
	m.bridges[s.ID()] = b
	if hasControls {
		s.SetDynamicControls(modes, modelIDs, efforts, protoCatalog)
	}
	s.SetFastModeSupported(true)
	m.mu.Unlock()

	s.ReportFastMode(initFastMode)
	if reporter != nil {
		reporter.EnsureBootResolved(bootEpoch, bootAuth)
	}
	if initUsage != nil && !initUsage.IsZero() {
		s.Report(initUsage)
	}
	if initGoal != nil {
		s.ReportBridgeGoal(initGoal)
	}
	if run != nil && store != nil {
		upd := sessionstore.ProviderUpdate{
			FastMode:    &initFastMode,
			Controls:    s.Info().GetControls(),
			SetControls: hasControls,
		}
		if initGoal != nil {
			upd.Goal = initGoal
			upd.SetGoal = true
		}
		store.RunReportProvider(run, upd)
	}
	go m.runBridge(s, b)
	if b.ThreadID() != "" {
		b.ScheduleBackgroundRefresh(s)
	}
}

func dialCodexAppServerMeta(ctx context.Context, meta corewire.CodexMeta) (*appserver.AppServerClient, func(), error) {
	addr := strings.TrimSpace(meta.Addr)
	if addr == "" {
		return nil, nil, errors.New("codex app-server: empty metadata address")
	}
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	switch {
	case meta.Transport == "unix" || strings.HasPrefix(addr, "unix://") || strings.HasPrefix(addr, "/"):
		sockPath := strings.TrimPrefix(addr, "unix://")
		client, err := appserver.DialAppServerUnix(dialCtx, sockPath)
		if err != nil {
			return nil, nil, err
		}
		cleanupFiles := func() {
			if sockPath != "" {
				_ = os.Remove(sockPath)
				dir := filepath.Dir(sockPath)
				base := filepath.Base(dir)
				if filepath.Base(sockPath) == "s.sock" && (strings.HasPrefix(base, "mako-codex-") || strings.HasPrefix(base, "mako-cx-")) {
					_ = os.Remove(dir)
				}
			}
		}
		return client, cleanupFiles, nil

	case meta.Transport == "ws" || strings.HasPrefix(addr, "ws://") || strings.HasPrefix(addr, "wss://"):
		var token string
		if meta.TokenFile != "" {
			raw, err := os.ReadFile(meta.TokenFile)
			if err != nil {
				return nil, nil, fmt.Errorf("codex app-server read token file %s: %w", meta.TokenFile, err)
			}
			token = strings.TrimSpace(string(raw))
		}
		client, err := appserver.DialAppServerWS(dialCtx, addr, token)
		if err != nil {
			return nil, nil, err
		}
		tokPath := meta.TokenFile
		cleanupFiles := func() {
			if tokPath != "" {
				_ = os.Remove(tokPath)
			}
		}
		return client, cleanupFiles, nil

	default:
		return nil, nil, fmt.Errorf("codex app-server: unsupported transport %q (%s)", meta.Transport, addr)
	}
}

// reattachCodexBridge reconnects a running session's Codex bridge to an
// already-running `codex app-server` hosted by a `codex-server` core, syncs
// thread/turn/usage/goal/approval state via thread/loaded/list + thread/read,
// and resumes live notifications via thread/resume(excludeTurns=true).
func (m *Manager) Reattach(
	ctx context.Context,
	s *session.Session,
	info *protocol.SessionInfo,
	meta corewire.Metadata,
	coreClient *core.Client,
	cfg *ServerLaunchConfig,
) (*Bridge, error) {
	if s == nil {
		return nil, errors.New("codex app-server: nil session")
	}
	if meta.Codex == nil || strings.TrimSpace(meta.Codex.Addr) == "" {
		return nil, errors.New("codex app-server: missing codex transport metadata")
	}
	if ctx == nil {
		ctx = m.runtime().LifetimeOr(context.Background())
	}

	client, cleanupFiles, err := dialCodexAppServerMeta(ctx, *meta.Codex)
	if err != nil {
		return nil, err
	}

	bootCtx, bootCancel := context.WithTimeout(ctx, codexServerBootTimeout)
	defer bootCancel()

	initRes, err := client.Initialize(bootCtx, appserver.NonOriginatingClientName, appserver.NonOriginatingClientVersion, true)
	if err != nil {
		_ = client.Close()
		return nil, err
	}

	var split appserver.RemoteLaunchSplit
	var serverEnv map[string]string
	if cfg != nil {
		split = cfg.Split
		serverEnv = cfg.ServerEnv
	}
	snap := ReadBootSnapshot(bootCtx, client, serverEnv, split)

	threadID := ""
	if info != nil {
		threadID = info.GetConversationId()
	}
	if threadID == "" {
		threadID = s.Info().GetConversationId()
	}
	if loaded, err := client.ThreadLoadedList(bootCtx); err == nil && threadID == "" && len(loaded.Data) == 1 && loaded.Data[0] != "" {
		threadID = loaded.Data[0]
	}

	var (
		threadPath   string
		subscribed   bool
		activeTurnID string
		threadStatus appserver.ThreadStatus
		initGoal     *protocol.GoalStatus
		readOK       bool
	)
	if threadID != "" {
		readRes, readErr := client.ThreadRead(bootCtx, threadID, false)
		if readErr == nil {
			if readRes.Thread.Ephemeral || readRes.Thread.IsSubagent() {
				threadID = ""
			} else {
				readOK = true
				if readRes.Thread.ID != "" {
					threadID = readRes.Thread.ID
				}
				threadPath = readRes.Thread.Path
				threadStatus = readRes.Thread.Status
				ApplyThreadMetadata(snap.Usage, readRes.Thread.Model, readRes.Thread.ReasoningEffort, nil, nil, nil)
				if readRes.Thread.Model != "" {
					snap.Model = readRes.Thread.Model
				}
				if readRes.Thread.ReasoningEffort != "" {
					snap.Effort = readRes.Thread.ReasoningEffort
				}
				if readRes.ServiceTier != "" {
					snap.FastMode = appserver.IsFastServiceTier(readRes.ServiceTier)
					snap.Usage.FastMode = new(snap.FastMode)
				}
				if readRes.Thread.Goal != nil {
					initGoal = appserver.MapThreadGoal(readRes.Thread.Goal, threadID, true, true, time.Now())
				}
			}
		}
	}

	if threadID != "" {
		res, resumeErr := ResumeThread(bootCtx, client, appserver.ThreadResumeParams{
			ThreadID:     threadID,
			ExcludeTurns: true,
		})
		if resumeErr != nil {
			m.runtime().Logger().Warn("codex app-server: thread/resume failed on reattach; continuing with thread/read state",
				"session", s.ID(), "thread", threadID, "err", resumeErr)
		} else {
			subscribed = true
			if res.Thread.ID != "" {
				threadID = res.Thread.ID
			}
			if res.Thread.Path != "" {
				threadPath = res.Thread.Path
			}
			if !readOK && res.Thread.Status.Type != "" {
				threadStatus = res.Thread.Status
			}
			snap.applyResumeResult(res, "")
			if res.Thread.Goal != nil {
				initGoal = appserver.MapThreadGoal(res.Thread.Goal, threadID, true, true, time.Now())
			}
		}
		if threadStatus.Type == "active" {
			activeTurnID, _ = client.ActiveTurn(bootCtx, threadID)
		}
	}

	var exited chan struct{}
	if coreClient != nil {
		exited = make(chan struct{})
		if coreClient.Hello().Exited {
			close(exited)
		} else {
			_ = coreClient.Attach(coreClient.Hello().HeadSeq, false)
			go drainCoreExecEvents(coreClient, exited, nil, nil, nil)
		}
	}

	bridgeParent := m.runtime().LifetimeOr(context.Background())
	bridge := NewBridge(bridgeParent, s.ID(), client, nil, exited, cleanupFiles)
	bridge.store = m.store
	bridge.coreClient = coreClient
	bridge.serverUserAgent = initRes.UserAgent
	if cfg != nil {
		cfgCopy := *cfg
		if cfgCopy.CodexRunID == "" {
			cfgCopy.CodexRunID = meta.RunID
		}
		if cfgCopy.MaxDetachedLogBytes <= 0 {
			cfgCopy.MaxDetachedLogBytes = m.runtime().MaxDetachedLogBytes
		}
		bridge.launchCfg = &cfgCopy
		bridge.sandboxed = cfgCopy.Sandboxed || cfgCopy.Sandbox != nil
		if cfgCopy.Run != nil {
			bridge.run = cfgCopy.Run
		}
		if cfgCopy.UsageReporter != nil {
			bridge.usageReporter = cfgCopy.UsageReporter
		}
	}

	bridge.mu.Lock()
	bridge.tid = threadID
	bridge.holdQueueLocked()
	bridge.pendingPath = threadPath
	bridge.subscribed = subscribed
	bridge.applyBootSnapshotLocked(snap)
	if snap.FastMode {
		bridge.serviceTierOverride = appserver.ServiceTierForFastMode(true)
	}
	if cfg != nil && len(cfg.SavedOverrides) > 0 {
		bridge.applyPersistedOverridesLocked(cfg.SavedOverrides, &snap)
	}
	if !snap.Usage.IsZero() {
		bridge.initUsage = snap.Usage
	}
	bridge.initGoal = initGoal
	switch threadStatus.Type {
	case "active":
		if activeTurnID != "" {
			bridge.resetTurnLocked(activeTurnID)
		}
		bridge.noteTurnStartedLocked(activeTurnID)
	case "idle", "systemError":
		bridge.settleTurnLocked()
	}
	if threadID != "" {
		verified := verifiedTranscriptPath(s, threadID, threadPath)
		if verified != "" && s.TranscriptPath() == "" {
			s.SetConversation(threadID, verified)
		} else if s.Info().GetConversationId() == "" && s.TranscriptPath() != "" && verifiedTranscriptPath(s, threadID, s.TranscriptPath()) != "" {
			s.SetConversation(threadID, s.TranscriptPath())
		}
		bridge.bound = s.Info().GetConversationId() == threadID && s.TranscriptPath() != ""
	}
	bound := bridge.bound
	bridge.mu.Unlock()

	if threadStatus.Type != "" {
		seq := max(time.Now().UnixNano(), s.StatusWatermark()+1)
		bridge.advanceSeq(seq)
		switch threadStatus.Type {
		case "active":
			if slices.Contains(threadStatus.ActiveFlags, "waitingOnApproval") || slices.Contains(threadStatus.ActiveFlags, "waitingOnUserInput") {
				s.ReportToolStatus(protocol.AgentWaiting, seq)
			} else {
				s.ReportToolStatus(protocol.AgentWorking, seq)
			}
		case "idle", "systemError":
			if s.Info().GetStatus() != protocol.AgentDone {
				s.ReportStatus(protocol.AgentIdle, seq)
			}
		}
	}

	m.Attach(s, bridge)
	m.hooks.RefreshDynamicCaps(s)
	if threadID != "" && !bound && threadPath != "" {
		m.maybeBindThread(s, bridge, 1)
	}
	// Settings the last daemon could not deliver, or that must be put again,
	// apply before the thread's next turn, whoever starts it.
	bridge.flushPendingSettings(s, 1)
	return bridge, nil
}

func (m *Manager) DeliverStatus(ctx context.Context, sessionID, text string) (bridgehost.DeliveryStatus, error) {
	b := m.Get(sessionID)
	if b == nil {
		return bridgehost.DeliveryUnsupported, nil
	}
	st, err := b.DeliverMessageStatus(ctx, text)
	if st == bridgehost.DeliveryUnsentError {
		m.runtime().Logger().Warn("codex app-server delivery failed; falling back to PTY", "session", sessionID, "err", err)
	} else if st == bridgehost.DeliveryUncertain {
		m.runtime().Logger().Warn("codex app-server delivery uncertain; skipping PTY fallback to prevent duplicate submission", "session", sessionID, "err", err)
	}
	return st, err
}

func (m *Manager) Deliver(ctx context.Context, sessionID, text string) bool {
	st, _ := m.DeliverStatus(ctx, sessionID, text)
	return st == bridgehost.DeliveryAccepted
}

// abortCodexTurn requests graceful turn cancellation (`turn/interrupt`) and
// waits up to the configured grace period for the turn to settle. If the turn
// stays wedged past the grace period, it force-restarts the managed
// `codex app-server`, resumes the previous thread, and respawns the session's
// `--remote` PTY TUI cleanly. Concurrent abort calls are deduplicated.
func (m *Manager) AbortTurn(ctx context.Context, s *session.Session, b *Bridge, opts AbortOptions) AbortResult {
	if b == nil {
		return AbortResult{}
	}
	if ctx == nil {
		ctx = b.ctx
	}
	grace := opts.GracePeriod
	if grace <= 0 {
		grace = AbortGracePeriod
	}
	forceRestart := true
	if opts.ForceRestartOnTimeout != nil {
		forceRestart = *opts.ForceRestartOnTimeout
	}

	b.mu.Lock()
	b.ensureInitLocked()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return AbortResult{}
	}
	if inFlight := b.aborting; inFlight != nil {
		b.mu.Unlock()
		select {
		case <-inFlight.done:
			return inFlight.result
		case <-ctx.Done():
			return AbortResult{HadActiveTurn: true, Err: ctx.Err()}
		case <-b.ctx.Done():
			return AbortResult{HadActiveTurn: true, Err: b.ctx.Err()}
		}
	}
	hadTurn := b.turnActive || b.activeTurnID != ""
	if !hadTurn && s != nil {
		info := s.Info()
		st := info.GetStatus()
		if protocol.AtWork(st) || (st == protocol.AgentWaiting && info.GetApproval() != nil) {
			hadTurn = true
			b.noteTurnStartedLocked("")
		}
	}
	if !hadTurn {
		b.mu.Unlock()
		return AbortResult{HadActiveTurn: false}
	}
	if b.turnDone == nil {
		b.turnDone = make(chan struct{})
	}
	turnDone := b.turnDone
	inFlight := &inFlightAbort{done: make(chan struct{})}
	b.aborting = inFlight
	b.mu.Unlock()

	// Execute on a goroutine tied to b.ctx so an RPC caller cancelling mid-abort
	// cannot leave a force-restart halfway completed.
	go func() {
		res := m.executeAbort(s, b, turnDone, grace, forceRestart)
		b.mu.Lock()
		inFlight.result = res
		if b.aborting == inFlight {
			b.aborting = nil
		}
		close(inFlight.done)
		b.mu.Unlock()
	}()

	select {
	case <-inFlight.done:
		return inFlight.result
	case <-ctx.Done():
		return AbortResult{HadActiveTurn: true, Err: ctx.Err()}
	case <-b.ctx.Done():
		return AbortResult{HadActiveTurn: true, Err: b.ctx.Err()}
	}
}

func (m *Manager) executeAbort(s *session.Session, b *Bridge, turnDone chan struct{}, grace time.Duration, forceRestart bool) AbortResult {
	// Resolve any pending PermissionRequest approvals first so a blocked tool
	// prompt does not wedge turn cancellation.
	if s != nil {
		m.hooks.AbortApprovals(s.ID())
		m.hooks.AbortSecretAsks(s.ID())
	}

	b.mu.Lock()
	client := b.client
	tid := b.tid
	turnID := b.activeTurnID
	b.mu.Unlock()

	if tid == "" && s != nil {
		tid = s.Info().GetConversationId()
	}

	lookupTimeout := min(grace/2, codexTurnLookupTimeout)
	if lookupTimeout <= 0 {
		lookupTimeout = 50 * time.Millisecond
	}
	if tid == "" && client != nil {
		lctx, lcancel := context.WithTimeout(b.ctx, lookupTimeout)
		if res, err := client.ThreadLoadedList(lctx); err == nil && len(res.Data) == 1 && res.Data[0] != "" {
			tid = res.Data[0]
			b.mu.Lock()
			if b.tid == "" && !b.ignored[tid] {
				b.tid = tid
			}
			b.mu.Unlock()
		}
		lcancel()
	}
	if turnID == "" && tid != "" && client != nil {
		lctx, lcancel := context.WithTimeout(b.ctx, lookupTimeout)
		if turnID, _ = client.ActiveTurn(lctx, tid); turnID != "" {
			b.mu.Lock()
			if b.turnActive && b.activeTurnID == "" {
				b.activeTurnID = turnID
			}
			b.mu.Unlock()
		}
		lcancel()
	}

	// Best-effort turn/interrupt first without blocking the grace timer on the
	// RPC itself: a wedged tool/subagent/MCP call can prevent the app-server
	// from responding at all, and the restart fallback handles that case.
	// StartTurnInterrupt registers the pending interrupt synchronously so a
	// subsequent TurnStart/ThreadQueueAdd cannot slip ahead of it on fast settles.
	if client != nil && tid != "" && turnID != "" {
		intCtx, intCancel := context.WithTimeout(b.ctx, max(grace, time.Millisecond))
		intDone := client.StartTurnInterrupt(intCtx, appserver.TurnInterruptParams{
			ThreadID: tid,
			TurnID:   turnID,
		})
		go func() {
			defer intCancel()
			if err := <-intDone; err != nil && !errors.Is(err, context.Canceled) {
				m.runtime().Logger().Debug("codex app-server: turn/interrupt error", "session", b.sessionID, "err", err)
			}
		}()
	} else if s != nil {
		// No server turn ID was discovered (e.g. brand-new unsubscribed turn);
		// nudge the --remote PTY TUI with Escape before waiting out the grace window.
		_, _ = s.Write([]byte("\x1b"))
	}

	if b.waitTurnSettled(s, turnDone, grace) {
		return AbortResult{HadActiveTurn: true, Aborted: true}
	}
	if !forceRestart {
		return AbortResult{HadActiveTurn: true, Aborted: false}
	}

	m.runtime().Logger().Warn("codex app-server: interrupt did not settle turn within grace period; force-restarting backend",
		"session", b.sessionID, "grace", grace)
	resumed, err := m.ForceRestart(s, b)
	return AbortResult{
		HadActiveTurn: true,
		Aborted:       true,
		ForcedRestart: true,
		ResumedThread: resumed,
		Err:           err,
	}
}

// waitTurnSettled waits until the turn of done is over and s shows it, and
// reports whether it is over within timeout.
func (b *Bridge) waitTurnSettled(s *session.Session, done chan struct{}, timeout time.Duration) bool {
	deadline := time.NewTimer(max(timeout, time.Millisecond))
	defer deadline.Stop()
	for {
		b.mu.Lock()
		on := b.turnDone == done
		noServerTurnID := on && b.activeTurnID == ""
		b.mu.Unlock()
		var sessChanged <-chan struct{}
		if s != nil {
			sessChanged = s.Changed()
			info := s.Info()
			if info.GetState() == protocol.StateExited {
				return true
			}
			if noServerTurnID && (info.GetStatus() == protocol.AgentIdle || info.GetStatus() == protocol.AgentDone) {
				b.mu.Lock()
				if b.turnDone == done && b.activeTurnID == "" {
					b.settleTurnLocked()
				}
				b.mu.Unlock()
				return true
			}
		}
		select {
		case <-done:
			return true
		case <-sessChanged:
			continue
		case <-b.ctx.Done():
			return true
		case <-deadline.C:
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.turnDone != done
		}
	}
}

func (m *Manager) ForceRestart(s *session.Session, b *Bridge) (bool, error) {
	b.mu.Lock()
	b.ensureInitLocked()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return false, context.Canceled
	}
	prevThreadID := b.tid
	if prevThreadID == "" && s != nil {
		prevThreadID = s.Info().GetConversationId()
	}
	if b.bgTimer != nil {
		b.bgTimer.Stop()
		b.bgTimer = nil
	}
	// Advance epoch and mark restarting BEFORE tearing down the old generation
	// so runCodexBridge stays parked waiting for the new client and stale exits
	// or late notifications from the previous generation are ignored.
	b.epoch++
	targetEpoch := b.epoch
	reporter := b.usageReporter
	oldTaskEpoch := b.taskEpoch
	oldSess := b.session
	b.taskEpoch = 0
	b.restarting = true
	b.settleTurnLocked()
	b.resetTurnLocked("")
	b.failSideWaitersLocked(errors.New("codex app-server: restarting"))
	b.completedTurns = map[string]bool{}
	b.bgUnsupported = false
	b.bgInFlight = false
	b.bgDirty = false
	b.bgStarted = map[string]int64{}
	b.bgHasTasks = false
	oldClient := b.client
	oldCoreClient := b.coreClient
	oldCmd := b.cmd
	oldExited := b.exited
	oldCleanup := b.cleanupFiles
	b.client = nil
	b.coreClient = nil
	b.cmd = nil
	b.cleanupFiles = nil
	b.signalSwapLocked()
	restartFn := b.restartServer
	var launchCfg *ServerLaunchConfig
	if b.launchCfg != nil {
		cfgCopy := *b.launchCfg
		launchCfg = &cfgCopy
	}
	desiredServiceTier := b.serviceTierOverride
	if desiredServiceTier == "" && b.fastMode {
		desiredServiceTier = appserver.ServiceTierForFastMode(true)
	}
	restartOverrides := RestartOverrides{
		Model:       cmp.Or(b.modelOverride, b.model),
		Effort:      cmp.Or(b.effortOverride, b.effort),
		Approval:    b.approvalPolicy,
		Sandbox:     b.sandboxMode,
		ServiceTier: desiredServiceTier,
	}
	b.mu.Unlock()

	var restartSeq uint64
	if reporter != nil {
		// Immediately advance the usage reporter onto targetEpoch, canceling
		// any in-flight prior-epoch async account/updated probe and clearing
		// old resolved/pending state before tearing down the old generation.
		restartSeq, _ = reporter.BeginResolve(targetEpoch, true)
	}

	if s != nil {
		m.hooks.ClearLive(s.ID())
		rebound := false
		b.mu.Lock()
		if !b.closed && b.epoch == targetEpoch {
			b.taskEpoch = s.BindTaskBridge()
			rebound = true
		}
		b.mu.Unlock()
		if !rebound && oldTaskEpoch != 0 {
			s.ReleaseTaskBridge(oldTaskEpoch)
		}
		s.SetStatus(protocol.AgentIdle)
	} else if oldSess != nil && oldTaskEpoch != 0 {
		oldSess.ReleaseTaskBridge(oldTaskEpoch)
	}

	var teardownOnce sync.Once
	teardownOld := func() {
		teardownOnce.Do(func() {
			if oldClient != nil {
				_ = oldClient.Close()
			}
			if oldCoreClient != nil {
				_ = oldCoreClient.Close(2 * time.Second)
			} else {
				stopCodexServerCmd(oldCmd, oldExited)
			}
			if oldCleanup != nil {
				oldCleanup()
			}
		})
	}

	var outcome *RestartOutcome
	prepareRestart := func(rctx context.Context) ([]string, map[string]string, error) {
		ctx, cancel := context.WithCancel(b.ctx)
		defer cancel()
		if rctx != nil {
			stop := context.AfterFunc(rctx, cancel)
			defer stop()
		}

		if launchCfg != nil && (launchCfg.CoreBinary != "" || launchCfg.WriteAheadRunID != nil) {
			newCodexRunID, err := newCodexCoreRunID()
			if err != nil {
				return nil, nil, err
			}
			launchCfg.CodexRunID = newCodexRunID
			if launchCfg.WriteAheadRunID != nil {
				if err := launchCfg.WriteAheadRunID(newCodexRunID); err != nil {
					return nil, nil, err
				}
			}
		}

		teardownOld()
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		var err error
		switch {
		case restartFn != nil:
			outcome, err = restartFn(ctx, prevThreadID, restartOverrides)
		case launchCfg != nil:
			outcome, err = m.RestartManagedServer(ctx, *launchCfg, prevThreadID, restartOverrides)
		default:
			err = errors.New("codex app-server: restart unavailable")
		}
		if err != nil {
			return nil, nil, err
		}
		if outcome == nil || outcome.Client == nil {
			return nil, nil, errors.New("codex app-server: restart returned nil client")
		}
		cleanupOutcome := func() {
			_ = outcome.Client.Close()
			if outcome.CoreClient != nil {
				_ = outcome.CoreClient.Close(2 * time.Second)
			} else {
				stopCodexServerCmd(outcome.Cmd, outcome.Exited)
			}
			if outcome.CleanupFiles != nil {
				outcome.CleanupFiles()
			}
		}

		// Resolve usage attribution on targetEpoch BEFORE acquiring b.mu and
		// calling b.signalSwapLocked(), so notifications emitted by the new
		// client immediately after swap (and outcome.InitUsage / session
		// restart spec) already see the new generation's effective auth.
		b.mu.Lock()
		staleBeforeResolve := b.closed || b.ctx.Err() != nil || b.epoch != targetEpoch
		curReporter := b.usageReporter
		b.mu.Unlock()
		if staleBeforeResolve {
			cleanupOutcome()
			return nil, nil, context.Canceled
		}
		if curReporter != nil {
			curReporter.ResolveBoot(targetEpoch, restartSeq, outcome.BootAuth)
		}

		b.mu.Lock()
		if b.closed || b.ctx.Err() != nil || b.epoch != targetEpoch {
			b.mu.Unlock()
			cleanupOutcome()
			return nil, nil, context.Canceled
		}
		b.client = outcome.Client
		b.coreClient = outcome.CoreClient
		b.AttachSideRequestHandler(outcome.Client)
		b.cmd = outcome.Cmd
		b.exited = outcome.Exited
		b.cleanupFiles = outcome.CleanupFiles
		b.bgUnsupported = false
		if s != nil && b.taskEpoch == 0 {
			b.taskEpoch = s.BindTaskBridge()
		}
		if b.launchCfg != nil && outcome.CodexRunID != "" {
			b.launchCfg.CodexRunID = outcome.CodexRunID
		}
		if outcome.UserAgent != "" {
			b.serverUserAgent = outcome.UserAgent
		}
		b.restarting = false
		b.ignored = map[string]bool{}
		b.abandoned = map[string]bool{}
		b.bootAuth = outcome.BootAuth
		b.modelProvider = outcome.ModelProvider
		b.fastMode = outcome.InitFastMode
		b.initFastMode = outcome.InitFastMode
		if len(outcome.InitModels) > 0 {
			b.modelCatalog = outcome.InitModels
			b.modelEntries = outcome.InitEntries
		}
		if outcome.InitModel != "" {
			b.model = outcome.InitModel
		}
		if outcome.InitEffort != "" {
			b.effort = outcome.InitEffort
		}
		if outcome.InitMode != "" {
			b.permissionMode = outcome.InitMode
		}
		if outcome.InitCollab != "" {
			b.collabMode = outcome.InitCollab
		}
		if outcome.InitApproval != "" {
			b.approvalPolicy = outcome.InitApproval
		}
		if outcome.InitSandbox != "" {
			b.sandboxMode = outcome.InitSandbox
		}
		if outcome.ResumedThread && outcome.ThreadID != "" {
			b.serviceTierOverride = appserver.ServiceTierForFastMode(outcome.InitFastMode)
		} else {
			b.serviceTierOverride = ""
		}
		b.serviceTierDirty = false
		b.modelDirty = false
		b.effortDirty = false
		b.modeDirty = false
		if outcome.ResumedThread && outcome.ThreadID != "" {
			b.tid = outcome.ThreadID
			b.holdQueueLocked()
			b.subscribed = true
			if outcome.ThreadPath != "" {
				b.pendingPath = outcome.ThreadPath
			}
			b.bound = s != nil && s.TranscriptPath() != "" && s.Info().GetConversationId() == outcome.ThreadID
		} else {
			b.tid = ""
			b.pendingPath = ""
			b.subscribed = false
			b.bound = false
		}
		b.signalSwapLocked()
		gen := b.epoch
		exited := outcome.Exited
		store, run := b.store, b.run
		b.mu.Unlock()

		b.persistOverrides()

		if exited != nil {
			b.watchProcessExit(exited, gen)
		}
		if s != nil {
			b.publishControls(s)
			s.ReportFastMode(outcome.InitFastMode)
			if outcome.InitUsage != nil && !outcome.InitUsage.IsZero() {
				s.Report(outcome.InitUsage)
				m.hooks.NotifyLiveChanged(s.ID())
			}
			if outcome.ResumedThread && outcome.ThreadID != "" {
				if outcome.InitGoal != nil {
					goal := proto.CloneOf(outcome.InitGoal)
					if goal.Active() {
						canEdit, canClear := b.GoalActionCapabilities()
						goal.CanEdit = canEdit
						goal.CanClear = canClear
					}
					s.ReportBridgeGoal(goal)
				}
			} else {
				s.ClearGoal()
			}
			if run != nil && store != nil {
				fast := outcome.InitFastMode
				upd := sessionstore.ProviderUpdate{
					FastMode:    &fast,
					Controls:    s.Info().GetControls(),
					SetControls: true,
					Goal:        s.Info().GetGoal(),
					SetGoal:     true,
				}
				store.RunReportProvider(run, upd)
			}
		}
		return outcome.TUICmd, outcome.TUIEnv, nil
	}

	var restartErr error
	if s != nil && s.Info().GetState() == protocol.StateRunning {
		// The process the secrets were given to goes.
		m.hooks.EndSessionSecrets(s.ID())
		restartErr = s.Restart(prepareRestart)
	} else {
		_, _, restartErr = prepareRestart(b.ctx)
	}
	if restartErr != nil {
		teardownOld()
		b.mu.Lock()
		if b.epoch == targetEpoch && b.restarting {
			b.restarting = false
			b.signalSwapLocked()
		}
		b.mu.Unlock()
		b.releaseTaskBridge(s)
	}

	resumed := outcome != nil && outcome.ResumedThread
	if s != nil {
		s.SetStatus(protocol.AgentIdle)
		b.advanceSeq(s.StatusWatermark())
		switch {
		case restartErr != nil:
			s.PostNotice("Codex task force-stopped",
				"Force-stopped active task after interrupt timeout, but restarting Codex failed: "+restartErr.Error())
		case resumed:
			s.PostNotice("Codex task force-stopped",
				"Force-stopped active task after interrupt timeout. Codex backend was restarted and the previous thread was resumed.")
		default:
			s.PostNotice("Codex task force-stopped",
				"Force-stopped active task after interrupt timeout. Codex backend was restarted, but the previous thread could not be resumed.")
		}
		if restartErr == nil && resumed && b.ThreadID() != "" {
			m.maybeBindThread(s, b, targetEpoch)
			b.ScheduleBackgroundRefresh(s)
		}
	}
	return resumed, restartErr
}

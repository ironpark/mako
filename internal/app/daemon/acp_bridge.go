package daemon

import (
	"context"
	"errors"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// acpMgr returns the daemon's lazily initialized ACP bridge manager.
func (d *Daemon) acpMgr() *acpbridge.Manager {
	d.acpOnce.Do(func() {
		d.acp = acpbridge.NewManager(acpbridge.ManagerConfig{
			Store:     d.storeSessions(),
			Hooks:     d.bridgeHooks(),
			Runtime:   d.bridgeRuntime,
			Sandboxer: d,
			ResolveLaunchSecrets: func(ctx context.Context, agentName string, configured map[string]agentspec.Agent, launch *agentspec.Launch) error {
				return d.resolveLaunchSecretsWith(ctx, agentName, "", nil, configured, launch)
			},
			ResolveExternalServers: func(ctx context.Context, names []string) []agent.Server {
				return d.resolveExternalServers(ctx, &names)
			},
			ShouldRecordCatalog: func(agentName string) bool {
				return agentName != "omp" || agentspec.IsACP(agentName, d.followed().agents)
			},
			ShouldPublishModelCatalog: func(agentName string) bool {
				return agentName == "omp"
			},
		})
	})
	return d.acp
}

func (d *Daemon) acpBridge(id string) *acpbridge.Bridge {
	return d.acpMgr().Get(id)
}

func (d *Daemon) setACPBridge(id string, b *acpbridge.Bridge) {
	d.acpMgr().Set(id, b)
}

func (d *Daemon) removeACPBridge(id string, match *acpbridge.Bridge) {
	d.acpMgr().Remove(id, match)
}

func (d *Daemon) closeAllACPBridges() {
	d.acpMgr().CloseAll()
}

func (d *Daemon) detachAllACPBridges() {
	d.acpMgr().DetachAll()
}

func (d *Daemon) acpSessionResumable(id string) bool {
	return d.acpMgr().SessionResumable(id)
}

func (d *Daemon) startACPBridge(
	ctx context.Context,
	sess *session.Session,
	run *sessionstore.Run,
	sessionID string,
	cl launchgate.CheckedLaunch,
	mcpServers []agent.Server,
	conversationID, transcriptPath, resumeACPSessionID string,
	requireResume bool,
) (*acpbridge.Bridge, error) {
	return d.acpMgr().Start(
		ctx, sess, run, sessionID, cl,
		mcpServers, conversationID, transcriptPath, resumeACPSessionID, requireResume,
	)
}

func (d *Daemon) runACPOneShot(
	ctx context.Context,
	req *protocol.RunAgentPrompt,
	format string,
	cl launchgate.CheckedLaunch,
	runID string,
) (*protocol.AgentPromptResult, error) {
	return d.acpMgr().RunOneShot(ctx, req, format, cl, runID, defaultOneShotTimeout)
}

func (d *Daemon) rewindACPSession(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	userTurnIndex int,
	forkTip bool,
	expectedConvID string,
) (forkedConvID, forkedPath, forkedACPSessionID string, zeroTurns bool, err error) {
	return d.acpMgr().RewindSession(ctx, sessionID, info, saved, userTurnIndex, forkTip, expectedConvID)
}

func (d *Daemon) listACPModelsLocal(
	ctx context.Context,
	name string,
	configured map[string]agentspec.Agent,
	refresh bool,
) (*protocol.AgentModels, error) {
	return d.acpMgr().ListModelsLocal(ctx, name, configured, refresh)
}

func (d *Daemon) recordACPModelCatalog(agentName string, launch agentspec.Launch, models []agent.ModelInfo) {
	d.acpMgr().RecordModelCatalog(agentName, launch, models)
}

// Daemon MCP resolution & provider launch validation for ACP -----------------

func (d *Daemon) resolveACPMCPServers(ctx context.Context, launch *agentspec.Launch, sessionID, parent string) ([]agent.Server, func()) {
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	servers := d.resolveExternalServers(rctx, launch.ContextServers)
	release := func() {}
	hasAgentMCP := d.projectAgents.socket != ""
	if hasAgentMCP {
		var builtin agent.Server
		builtin, release = d.projectAgents.server(d.ctx, d.hookBinary, sessionID, parent)
		d.projectAgents.setPluginAllowFromEnv(sessionID, launch.Env)
		if d.agentMCPEnabled(launch.ContextServers) {
			if builtin.Command != "" {
				servers = append(servers, builtin)
			}
			if d.projectAgents.cliSocket != "" {
				launch.SetEnv("AGENT_MAKO_SOCKET", d.projectAgents.cliSocket)
			}
		}
	}
	servers = d.withSecretShims(servers, sessionID, true)
	if agent.HasLoopbackURL(servers) {
		agent.EnsureLocalProxyBypass(&launch.Launch)
	}
	return servers, release
}

// validateACPLaunchResume enforces provider-specific ACP resume requirements
// (kept in allowlisted acp_bridge.go for TestRuntimeProviderSwitchAllowlist).
func validateACPLaunchResume(agentName string, existed, prevForceFresh bool, resumeACPID string, rewound bool) (bool, error) {
	omp := agentName == "omp"
	if omp && existed && !prevForceFresh && resumeACPID == "" {
		return false, errors.New("cannot resume OMP ACP: missing saved ACP session ID")
	}
	return resumeACPID != "" && (omp || rewound), nil
}

// validateACPStartupModel resolves and validates the startup model to apply
// after ACP bridge initialization (kept in allowlisted acp_bridge.go).
func validateACPStartupModel(ctx context.Context, req *protocol.OpenSession, startupModel string, existed bool, resumeACPID string, bridge *acpbridge.Bridge) (string, error) {
	if req.GetAgent() == "omp" && resumeACPID != "" {
		return "", nil
	}
	if !existed && req.GetAgent() == "omp" && req.GetModel() != "" {
		if err := bridge.RequireStartupModel(ctx, startupModel); err != nil {
			return "", err
		}
		return "", nil
	}
	return startupModel, nil
}

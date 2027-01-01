package daemon

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/dev/mcp"
	mcpresolver "github.com/ironpark/mako/internal/dev/mcp/resolver"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// resolveTimeout bounds how long a session's start waits on the MCP
// servers, the first time an extension installs one; a server not ready
// by then is left out of that session.
const resolveTimeout = 45 * time.Second

func newResolver(log *slog.Logger) *mcpresolver.Resolver {
	ext, err := config.ExtensionsDir()
	if err != nil {
		return nil
	}
	work, err := config.ExtensionsWorkDir()
	if err != nil {
		return nil
	}
	return &mcpresolver.Resolver{Extensions: ext, Work: work, Log: log}
}

func (d *Daemon) handleListMCPExtensionConfigs(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errors.New("MCP extension configuration lookup is local-only")
	}
	res, err := d.listMCPExtensionConfigs(ctx)
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeMCPExtensionConfigs, env.GetId(), res)
}

func (d *Daemon) listMCPExtensionConfigs(ctx context.Context) (*protocol.MCPExtensionConfigs, error) {
	out := &protocol.MCPExtensionConfigs{}
	extDir := ""
	workDir := ""
	if d.mcp != nil {
		extDir = d.mcp.Extensions
		workDir = d.mcp.Work
	}
	if extDir == "" {
		dir, err := config.ExtensionsDir()
		if err != nil {
			return out, nil
		}
		extDir = dir
	}
	if workDir == "" {
		dir, err := config.ExtensionsWorkDir()
		if err != nil {
			return out, nil
		}
		workDir = dir
	}
	exts, err := (&zed.Store{Dir: extDir}).Installed()
	if err != nil {
		return out, nil
	}
	for _, e := range exts {
		for _, id := range e.ContextServerIDs() {
			cfgCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			cfg, err := mcpresolver.Configuration(cfgCtx, e, workDir, id)
			cancel()
			item := &protocol.MCPExtensionConfig{
				Id:        id,
				Extension: e.Name,
			}
			if cfg != nil {
				item.DefaultSettings = cfg.DefaultSettings
				item.SettingsSchema = cfg.SettingsSchema
				item.InstallationInstructions = cfg.InstallationInstructions
			}
			if err != nil {
				d.log.Warn("mcp extension config lookup failed", "id", id, "err", err)
				item.Error = err.Error()
			}
			out.Configs = append(out.Configs, item)
		}
	}
	return out, nil
}

// warmContextServers resolves the servers once at start, so the first
// session need not wait for an extension to install its server.
func (d *Daemon) warmContextServers(ctx context.Context) {
	if d.mcp == nil {
		return
	}
	d.mcp.Resolve(ctx, d.externalContextServers())
}

// pickedServers are the servers a launch with picks is given, as configured:
// those its profile picks, or the node's enabled ones.
func (d *Daemon) pickedServers(picks *[]string) map[string]mcp.Server {
	servers := maps.Clone(d.contextServers())
	maps.DeleteFunc(servers, func(name string, s mcp.Server) bool {
		if picks != nil {
			return !slices.Contains(*picks, name)
		}
		return !s.On()
	})
	return servers
}

func (d *Daemon) externalContextServers() map[string]mcp.Server {
	servers := maps.Clone(d.contextServers())
	delete(servers, agentMCPName)
	return servers
}

func (d *Daemon) resolveExternalServers(ctx context.Context, picks *[]string) []mcpresolver.Launch {
	if d.mcp == nil {
		return nil
	}
	if picks != nil { // the profile picks them
		names := slices.DeleteFunc(slices.Clone(*picks), func(name string) bool { return name == agentMCPName })
		return d.mcp.ResolveOnly(ctx, d.externalContextServers(), names)
	}
	return d.mcp.Resolve(ctx, d.externalContextServers())
}

// withContextServers gives an agent that takes MCP servers those this node
// has, or those its profile picks, in its launch, and returns what to clean
// up after the session. Any other launch stays as it is. For drivers backed by
// a shared MCP config file (LeasedMCPConfig, such as agy), an incompatible
// concurrent server set returns an explicit pre-launch error.
func (d *Daemon) withContextServers(ctx context.Context, launch *agentspec.Launch, session, parent string) (func(), error) {
	var takes agent.Servers
	var agentName string
	if len(launch.Command) > 0 {
		driver, _ := agentreg.ByProgram(launch.Command[0])
		takes, _ = driver.Driver.(agent.Servers)
		if driver.Driver != nil {
			agentName = driver.Driver.Info().Name
		}
	}
	if takes == nil {
		return func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	servers := d.resolveExternalServers(ctx, launch.ContextServers)
	release := func() {}
	var builtin agent.Server
	hasAgentMCP := d.projectAgents.socket != ""
	if hasAgentMCP {
		builtin, release = d.projectAgents.server(d.ctx, d.hookBinary, session, parent)
		d.projectAgents.setPluginAllowFromEnv(session, launch.Env)
		if d.agentMCPEnabled(launch.ContextServers) {
			if builtin.Command != "" {
				servers = append(servers, builtin)
			}
			// Expose the CLI socket path; helper commands read the session's
			// bearer token from its 0600 token file rather than process env.
			if d.projectAgents.cliSocket != "" {
				launch.SetEnv("AGENT_MAKO_SOCKET", d.projectAgents.cliSocket)
			}
		}
	}
	// Drivers with a shared MCP configuration file across all sessions have
	// their launchers take the session from the agent's environment instead.
	sharedConfig := false
	if sc, ok := takes.(agent.SharedMCPConfig); ok && sc.SharesMCPConfig() {
		sharedConfig = true
	}
	servers = d.withSecretShims(servers, session, !sharedConfig)
	leased, isLeased := takes.(agent.LeasedMCPConfig)
	if len(servers) == 0 && !isLeased {
		return release, nil
	}
	run, err := d.runDir()
	if err != nil {
		release()
		d.log.Warn("mcp: no directory for the agent's configuration", "err", err)
		return func() {}, nil
	}
	cmd0 := launch.Command[0]
	launchEnv := maps.Clone(launch.Env)
	var cleanup func()
	var leaseGen uint64
	if isLeased {
		leaseGen, cleanup, err = d.mcpLeases.acquire(leased, run, session, agentName, &launch.Launch, servers)
		if err != nil {
			release()
			return nil, err
		}
	} else {
		cleanup, err = takes.WithServers(&launch.Launch, servers, run, session)
		if err != nil {
			release()
			d.log.Warn("mcp: servers not given to the session", "session", session, "err", err)
			return func() {}, nil
		}
	}
	if agent.HasLoopbackURL(servers) {
		agent.EnsureLocalProxyBypass(&launch.Launch)
	}
	if hasAgentMCP {
		if isLeased {
			d.projectAgents.setLeasedRefresh(session, func(rctx context.Context, info *protocol.SessionInfo) (mcpLeaseRefreshPlan, bool) {
				a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
				picks := profileContextServers(a, info.GetProfile())
				next := d.resolveExternalServers(rctx, picks)
				if d.sessionAgentMCPEnabled(info) && builtin.Command != "" {
					next = append(next, builtin)
				}
				next = d.withSecretShims(next, session, !sharedConfig)
				refreshLaunch := &agent.Launch{Command: []string{cmd0}, Env: maps.Clone(launchEnv)}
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
						SessionID:  session,
						Agent:      agentName,
						Gen:        leaseGen,
						ConfigPath: cfgPath,
						Entries:    entries,
					},
				}, true
			})
		} else {
			d.projectAgents.setRefresh(session, func(rctx context.Context, info *protocol.SessionInfo) {
				a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
				picks := profileContextServers(a, info.GetProfile())
				next := d.resolveExternalServers(rctx, picks)
				if d.sessionAgentMCPEnabled(info) && builtin.Command != "" {
					next = append(next, builtin)
				}
				next = d.withSecretShims(next, session, !sharedConfig)
				refreshLaunch := &agent.Launch{Command: []string{cmd0}, Env: maps.Clone(launchEnv)}
				_, _ = takes.WithServers(refreshLaunch, next, run, session)
			})
		}
	}
	if len(servers) == 0 {
		return func() { release(); cleanup() }, nil
	}
	ids := make([]string, len(servers))
	for i, s := range servers {
		ids[i] = s.ID
	}
	d.log.Info("mcp: servers given to the session", "session", session, "servers", ids)
	return func() { release(); cleanup() }, nil
}

func (d *Daemon) agentMCPEnabled(picks *[]string) bool {
	if picks != nil {
		return slices.Contains(*picks, agentMCPName)
	}
	return d.contextServers()[agentMCPName].On()
}

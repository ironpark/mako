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
// up after the session. Any other launch stays as it is.
func (d *Daemon) withContextServers(ctx context.Context, launch *agentspec.Launch, session, parent string) func() {
	var takes agent.Servers
	if len(launch.Command) > 0 {
		driver, _ := agentreg.ByProgram(launch.Command[0])
		takes, _ = driver.Driver.(agent.Servers)
	}
	if takes == nil {
		return func() {}
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	servers := d.resolveExternalServers(ctx, launch.ContextServers)
	release := func() {}
	var builtin agent.Server
	hasAgentMCP := d.projectAgents.url != "" || d.projectAgents.socket != ""
	if hasAgentMCP {
		builtin, release = d.projectAgents.server(d.ctx, d.hookBinary, session, parent)
		// Some drivers pass HTTP bearer tokens via process environment variables
		// (readable across sessions on macOS via KERN_PROCARGS2). Prefer the
		// stdio bridge, which reads its token from the session's 0600 file.
		if stdio, ok := takes.(agent.StdioMCP); ok && stdio.PrefersStdioMCP() && builtin.Command != "" {
			builtin.URL, builtin.BearerToken = "", ""
		}
		if d.agentMCPEnabled(launch.ContextServers) {
			servers = append(servers, builtin)
			// Expose the CLI socket path; helper commands read the session's
			// bearer token from its 0600 token file rather than process env.
			if d.projectAgents.cliSocket != "" {
				launch.SetEnv("AGENT_MAKO_SOCKET", d.projectAgents.cliSocket)
			}
			if sidecar, ok := takes.(agent.SidecarInstaller); ok && launch.Sandbox == "" && d.hookBinary != "" && d.projectAgents.cliSocket != "" {
				_ = sidecar.EnsureSidecar(launch.Env, d.hookBinary, []string{agySidecarArg, d.projectAgents.cliSocket})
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
	if len(servers) == 0 {
		return release
	}
	run, err := d.runDir()
	if err != nil {
		release()
		d.log.Warn("mcp: no directory for the agent's configuration", "err", err)
		return func() {}
	}
	cmd0 := launch.Command[0]
	launchEnv := maps.Clone(launch.Env)
	cleanup, err := takes.WithServers(&launch.Launch, servers, run, session)
	if err != nil {
		release()
		d.log.Warn("mcp: servers not given to the session", "session", session, "err", err)
		return func() {}
	}
	if agent.HasLoopbackURL(servers) {
		agent.EnsureLocalProxyBypass(&launch.Launch)
	}
	if hasAgentMCP {
		d.projectAgents.setRefresh(session, func(rctx context.Context, info *protocol.SessionInfo) {
			a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
			picks := profileContextServers(a, info.GetProfile())
			next := d.resolveExternalServers(rctx, picks)
			if d.sessionAgentMCPEnabled(info) {
				next = append(next, builtin)
			}
			next = d.withSecretShims(next, session, !sharedConfig)
			_, _ = takes.WithServers(&agent.Launch{Command: []string{cmd0}, Env: maps.Clone(launchEnv)}, next, run, session)
		})
	}
	ids := make([]string, len(servers))
	for i, s := range servers {
		ids[i] = s.ID
	}
	d.log.Info("mcp: servers given to the session", "session", session, "servers", ids)
	return func() { release(); cleanup() }
}

func (d *Daemon) agentMCPEnabled(picks *[]string) bool {
	if picks != nil {
		return slices.Contains(*picks, agentMCPName)
	}
	return d.contextServers()[agentMCPName].On()
}

package codex

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

const codexProbeTimeout = 3 * time.Second

// ProbeSpecs declares Codex's runtime CLI capability probes.
func (a *Agent) ProbeSpecs() []agent.ProbeSpec {
	return []agent.ProbeSpec{
		{
			ID:          agent.ProbeCodexHooks,
			Description: "Codex CLI `features list` enables `hooks`",
			GateHook:    true,
			Run:         probeCodexHooks,
		},
		{
			ID:          agent.ProbeAppServer,
			Description: "Codex CLI supports managed `app-server --listen` and `--remote`",
			Run:         probeCodexAppServer,
		},
	}
}

func probeCodexHooks(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	out := runner.Run(ctx, req.Program, []string{"features", "list"}, codexProbeTimeout, req.Env)
	if out.StartOrTimeout() {
		return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err != nil {
		return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedFalse, Detail: "codex features list failed: " + out.Err.Error()}
	}
	listing := out.Stdout
	if strings.TrimSpace(listing) == "" {
		listing = out.Combined()
	}
	if enabled, found := agent.ParseFeatureEnabled(listing, "hooks"); found {
		if enabled {
			return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedTrue, Detail: "hooks feature enabled"}
		}
		return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedFalse, Detail: "hooks feature disabled"}
	}
	return agent.ProbeResult{ID: agent.ProbeCodexHooks, Status: agent.SupportedFalse, Detail: "hooks feature not listed"}
}

func probeCodexAppServer(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	listenRes := agent.ProbeSubcommandHelp(ctx, runner, req, agent.ProbeAppServer, "app-server", "--listen", false, codexProbeTimeout)
	if listenRes.Status != agent.SupportedTrue {
		return listenRes
	}
	remoteRes := agent.ProbeHelpContains(ctx, runner, req, agent.ProbeAppServer, []string{"--help"}, "--remote", codexProbeTimeout)
	if remoteRes.Status != agent.SupportedTrue {
		return remoteRes
	}
	return agent.ProbeResult{
		ID:     agent.ProbeAppServer,
		Status: agent.SupportedTrue,
		Detail: "app-server --listen and --remote supported",
	}
}

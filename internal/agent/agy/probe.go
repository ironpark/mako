package agy

import (
	"context"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

const agyProbeTimeout = 3 * time.Second

// minPreToolVersion is the minimum agy CLI release verified for Mako's
// PreToolUse hook contract (empty-stdout pass-through and fail-closed deny;
// PreToolFallbackReply emits "deny" because force_ask on 1.5.25 still executes
// tools under YOLO).
var minPreToolVersion = agent.SemVer{Major: 1, Minor: 5, Patch: 25}

// ProbeSpecs declares Antigravity CLI (`agy`) capability probes.
func (a *Agent) ProbeSpecs() []agent.ProbeSpec {
	return []agent.ProbeSpec{
		{
			ID:          agent.ProbePreToolHooks,
			Description: "agy CLI version >= 1.5.25 for PreToolUse hook contract",
			Run:         probeAgyPreToolHooks,
		},
		{
			ID:          agent.ProbePreToolForceAsk,
			Description: "agy CLI version >= 1.5.25 for PreToolUse fail-closed gate (force_ask probe)",
			Run:         probeAgyPreToolForceAsk,
		},
		{
			ID:          agent.ProbeACP,
			Description: "agy CLI exposes `acp` subcommand (`agy acp --help`)",
			Run:         probeAgyACP,
		},
		{
			ID:          agent.ProbeSettingsFlag,
			Description: "agy CLI accepts `--settings`",
			Run:         probeAgySettingsFlag,
		},
		{
			ID:          agent.ProbeMCPURLKey,
			Description: "agy mcp_config.json HTTP MCP schema expects `serverUrl` key",
			Static:      true,
			Run:         probeAgyMCPURLKey,
		},
	}
}

func probeAgyPreToolHooks(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeMinVersion(ctx, runner, req, agent.ProbePreToolHooks, minPreToolVersion, agyProbeTimeout)
}

func probeAgyPreToolForceAsk(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeMinVersion(ctx, runner, req, agent.ProbePreToolForceAsk, minPreToolVersion, agyProbeTimeout)
}

func probeAgyACP(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeSubcommandHelp(ctx, runner, req, agent.ProbeACP, "acp", "acp", true, agyProbeTimeout)
}

func probeAgySettingsFlag(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeHelpContains(ctx, runner, req, agent.ProbeSettingsFlag, []string{"--help"}, "--settings", agyProbeTimeout)
}

func probeAgyMCPURLKey(_ context.Context, _ agent.ProbeRunner, _ agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeResult{
		ID:     agent.ProbeMCPURLKey,
		Status: agent.SupportedTrue,
		Detail: "HTTP MCP entries in mcp_config.json use key \"" + mcpURLKey + "\"",
		Metadata: map[string]string{
			"key":    mcpURLKey,
			"config": "mcp_config.json",
		},
	}
}

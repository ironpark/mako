package agy

import (
	"context"
	"fmt"
	"strings"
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
			GateHook:    true,
			Run:         probeAgyPreToolHooks,
		},
		{
			ID:          agent.ProbePreToolForceAsk,
			Description: "agy CLI PreToolUse force_ask enforcement under YOLO (unsupported on <= 1.5.25)",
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
	out := runner.Run(ctx, req.Program, []string{"--version"}, agyProbeTimeout, req.Env)
	if out.StartOrTimeout() {
		return agent.ProbeResult{ID: agent.ProbePreToolForceAsk, Status: agent.SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err != nil {
		return agent.ProbeResult{
			ID:     agent.ProbePreToolForceAsk,
			Status: agent.SupportedUnknown,
			Detail: fmt.Sprintf("--version failed: %v", out.Err),
		}
	}
	combined := strings.TrimSpace(out.Combined())
	ver, ok := agent.ParseSemVerForProgram(combined, req.Program)
	if !ok || ver.IsZero() {
		return agent.ProbeResult{
			ID:     agent.ProbePreToolForceAsk,
			Status: agent.SupportedUnknown,
			Detail: fmt.Sprintf("unparseable CLI version %q", combined),
		}
	}
	if ver.Compare(minPreToolVersion) <= 0 {
		return agent.ProbeResult{
			ID:      agent.ProbePreToolForceAsk,
			Status:  agent.SupportedFalse,
			Version: ver.String(),
			Detail:  fmt.Sprintf("version %s <= %s: force_ask executes under YOLO on agy 1.5.25; Mako uses deny fallback", ver, minPreToolVersion),
		}
	}
	return agent.ProbeResult{
		ID:      agent.ProbePreToolForceAsk,
		Status:  agent.SupportedUnknown,
		Version: ver.String(),
		Detail:  fmt.Sprintf("version %s > %s: force_ask YOLO behavior is unverified on newer agy releases", ver, minPreToolVersion),
	}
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

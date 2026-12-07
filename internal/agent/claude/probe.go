package claude

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

const (
	claudeLiveProbeTimeout = 15 * time.Second
	claudeHelpProbeTimeout = 3 * time.Second
)

// ProbeSpecs declares Claude Code's runtime CLI capability probes.
func (a *Agent) ProbeSpecs() []agent.ProbeSpec {
	return []agent.ProbeSpec{
		{
			ID:          agent.ProbeLiveReplies,
			Description: "Claude Code CLI validates mako-live plugin (`plugin validate` reports `turn.step`)",
			Run:         a.probeLiveReplies,
		},
		{
			ID:          agent.ProbeSettingsFlag,
			Description: "Claude Code CLI accepts `--settings`",
			Run:         probeClaudeSettingsFlag,
		},
	}
}

func (a *Agent) probeLiveReplies(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	folder := strings.TrimSpace(req.ModDir)
	if folder == "" {
		tmp, err := os.MkdirTemp("", "mako-probe-claude-live-*")
		if err != nil {
			return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedUnknown, Detail: err.Error()}
		}
		defer os.RemoveAll(tmp)
		folder, err = a.LiveMod(tmp)
		if err != nil {
			return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedUnknown, Detail: err.Error()}
		}
	}
	out := runner.Run(ctx, req.Program, []string{"plugin", "validate", folder}, claudeLiveProbeTimeout, req.Env)
	if out.StartOrTimeout() {
		return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedUnknown, Detail: out.Err.Error()}
	}
	if out.Err == nil && strings.Contains(out.Combined(), "turn.step") {
		return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedTrue, Detail: "plugin validate confirmed turn.step"}
	}
	detail := "plugin validate did not report turn.step"
	if out.Err != nil {
		detail = "plugin validate failed: " + out.Err.Error()
	}
	return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedFalse, Detail: detail}
}

func probeClaudeSettingsFlag(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeHelpContains(ctx, runner, req, agent.ProbeSettingsFlag, []string{"--help"}, settingsFlag, claudeHelpProbeTimeout)
}

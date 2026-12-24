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
		{
			ID:          agent.ProbeInterruptHook,
			Description: "Claude Code CLI knows the `Interrupt` hook event (" + minInterruptHookVersion.String() + "+)",
			Run:         probeInterruptHook,
		},
	}
}

// minInterruptHookVersion is the first version that knows the Interrupt hook
// event. Those before it, by then checking the names of hook events, stop at
// a "Settings Warning" dialog when given it.
var minInterruptHookVersion = agent.SemVer{Major: 2, Minor: 1, Patch: 335}

func probeInterruptHook(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeMinVersion(ctx, runner, req, agent.ProbeInterruptHook, minInterruptHookVersion, claudeHelpProbeTimeout)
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
	combined := out.Combined()
	if out.Err != nil {
		if agent.IndicatesUnsupportedCLI(combined) || isClaudePluginValidationFailure(combined) {
			return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedFalse, Detail: "plugin validate failed: " + out.Err.Error()}
		}
		return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedUnknown, Detail: "plugin validate failed unexpectedly: " + out.Err.Error()}
	}
	if strings.Contains(combined, "turn.step") {
		return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedTrue, Detail: "plugin validate confirmed turn.step"}
	}
	return agent.ProbeResult{ID: agent.ProbeLiveReplies, Status: agent.SupportedFalse, Detail: "plugin validate did not report turn.step"}
}

func isClaudePluginValidationFailure(output string) bool {
	lower := strings.ToLower(output)
	for _, phrase := range []string{
		"validation failed",
		"invalid plugin",
		"invalid manifest",
		"unsupported hook",
		"unknown hook",
		"invalid hook",
		"unsupported event",
		"unknown event",
		"invalid event",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

func probeClaudeSettingsFlag(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeHelpContains(ctx, runner, req, agent.ProbeSettingsFlag, []string{"--help"}, settingsFlag, claudeHelpProbeTimeout)
}

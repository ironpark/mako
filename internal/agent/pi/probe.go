package pi

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

const ompProbeTimeout = 3 * time.Second

var _ agent.DriverProber = (*OMP)(nil)

// ProbeSpecs declares Oh-My-Pi (`omp`) runtime CLI capability probes.
func (*OMP) ProbeSpecs() []agent.ProbeSpec {
	return []agent.ProbeSpec{
		{
			ID:          agent.ProbeACP,
			Description: "omp CLI exposes `acp` subcommand (`omp acp --help`)",
			Run:         probeOMPACP,
		},
		{
			ID:          agent.ProbeRPCMode,
			Description: "omp CLI supports `--mode` RPC mode (`--help` lists `--mode` and `rpc`)",
			Run:         probeOMPRPCMode,
		},
	}
}

func probeOMPACP(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	return agent.ProbeSubcommandHelp(ctx, runner, req, agent.ProbeACP, "acp", "acp", true, ompProbeTimeout)
}

func probeOMPRPCMode(ctx context.Context, runner agent.ProbeRunner, req agent.ProbeRequest) agent.ProbeResult {
	out := runner.Run(ctx, req.Program, []string{"--help"}, ompProbeTimeout, req.Env)
	if out.StartOrTimeout() || out.Err != nil {
		detail := ""
		if out.Err != nil {
			detail = out.Err.Error()
		}
		return agent.ProbeResult{ID: agent.ProbeRPCMode, Status: agent.SupportedUnknown, Detail: detail}
	}
	help := out.Combined()
	if strings.Contains(help, "--mode") && strings.Contains(strings.ToLower(help), "rpc") {
		return agent.ProbeResult{ID: agent.ProbeRPCMode, Status: agent.SupportedTrue, Detail: "--mode rpc supported"}
	}
	return agent.ProbeResult{ID: agent.ProbeRPCMode, Status: agent.SupportedFalse, Detail: "--mode rpc not listed in --help"}
}

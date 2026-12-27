// Package helper implements the lightweight, reconnecting client helpers
// invoked by agent processes (hooks, status lines, clipboard shims, MCP stdio
// bridges, and agent CLI tools).
//
// This package keeps a minimal TCB: it depends only on stdlib, internal/sys/*,
// internal/agent/agentspec/spec, and internal/wire/agentcli; and, for the
// cloud sessions' program, internal/agent/cloud/runner, held to the same.
package helper

import (
	"fmt"
	"os"

	"github.com/ironpark/mako/internal/agent/cloud/runner"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

// Dispatch runs the helper subcommand named by args[0] when it matches one of
// the non-SSH helper commands and returns true (or exits with the helper's
// exit code). Returns false when args is empty or does not name a helper
// subcommand handled here.
func Dispatch(args []string) bool {
	if len(args) == 0 {
		return false
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case agentcli.ArgAgentMCP:
		if err := RunAgentMCP(rest, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "mako agent MCP:", err)
			os.Exit(1)
		}
		return true
	case agentcli.ArgAgentMCPExec:
		if err := RunAgentMCPExec(rest, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "mako agent-mcp-exec:", err)
			os.Exit(1)
		}
		return true
	case agentcli.ArgAgentMsg:
		os.Exit(RunAgentMsg(rest, os.Stdin, os.Stdout, os.Stderr))
	case agentcli.ArgAgentSecret:
		os.Exit(RunAgentSecret(rest, os.Stdin, os.Stdout, os.Stderr))
	case agentcli.ArgAgentSecretAskpass:
		os.Exit(RunAgentSecretAskpass(rest, os.Stdout, os.Stderr))
	case agentcli.ArgAgentPlugin:
		os.Exit(RunAgentPlugin(rest, os.Stdin, os.Stdout, os.Stderr))
	case agentcli.ArgAgentProject:
		os.Exit(RunAgentProject(rest, os.Stdin, os.Stdout, os.Stderr))
	case agentcli.ArgAgentOpen:
		os.Exit(RunAgentOpen(rest, os.Stdin, os.Stdout, os.Stderr))
	case agentcli.ArgCloud:
		os.Exit(runner.Run(rest, os.Stdin, os.Stdout))
	case agentcli.ArgHook:
		RunHook(rest, os.Stdin, os.Stdout)
		return true
	case agentcli.ArgClip:
		os.Exit(RunClip(rest, os.Stdin, os.Stdout, os.Stderr))
	case agentcli.ArgStatusLine:
		RunStatusLine(rest, os.Stdin, os.Stdout)
		return true
	default:
		return false
	}
	return false
}

package main

import (
	"fmt"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/daemonctl"
)

// helperArgs mirror daemon.HelperArgs (checked by a test) without linking the
// daemon into the app. Before makod was split out, the app's own daemon
// handed its agents this program as their hook, status line and MCP server,
// so agents it started still run `mako-gui hook …` and the like.
var helperArgs = []string{
	"agent-mcp", "agent-mcp-exec", "agent-msg", "agent-secret",
	"agent-secret-askpass", "agent-plugin", "agent-project", "agy-sidecar",
	"hook", "clip", "statusline",
}

// helperMain forwards such a call to makod, reporting false when args is no
// helper call. It never returns otherwise: a helper call must not open a
// window, or every hook an agent fires starts the app again.
func helperMain(args []string) bool {
	if len(args) == 0 || !slices.Contains(helperArgs, args[0]) {
		return false
	}
	prog, _, err := daemonctl.FindExecutable(daemonctl.StartOptions{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mako-gui %s: %v\n", args[0], err)
		os.Exit(1)
	}
	os.Exit(execHelper(prog, args))
	return true
}

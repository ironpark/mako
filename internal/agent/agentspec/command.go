package agentspec

import "github.com/ironpark/mako/internal/agent/agentspec/spec"

// CommandLine is args as a command line an agent hands its shell, as it
// runs a hook or a status line.
func CommandLine(args []string) string { return spec.CommandLine(args) }

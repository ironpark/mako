package codex

import (
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

// InstructionDelivery reports that Codex accepts developer instructions
// natively via `-c developer_instructions=...` (which also flows into
// `codex app-server` via SplitRemoteLaunch).
func (*Agent) InstructionDelivery() agent.InstructionDelivery {
	return agent.DeliverySystemAppend
}

// WithInstructions merges any existing user developer_instructions (from CLI
// `-c`/`--config`, `-p`/`--profile` layered config, and `$CODEX_HOME/config.toml`)
// with text, strips prior `developer_instructions` CLI overrides so the merged
// value is never shadowed, and inserts `-c developer_instructions=<toml-quoted>`
// before any subcommand.
func (*Agent) WithInstructions(l *agent.Launch, text, _ string) bool {
	if l == nil || len(l.Command) == 0 || strings.TrimSpace(text) == "" {
		return false
	}
	existing := appserver.ResolveDeveloperInstructions(l.Command, l.Env)
	merged := appserver.MergeDeveloperInstructions(existing, text)

	prefix, codexArgs := appserver.SplitCommandPrefix(l.Command)
	rest := appserver.StripDeveloperInstructionsArgs(codexArgs)

	out := make([]string, 0, len(prefix)+2+len(rest))
	out = append(out, prefix...)
	out = append(out, "-c", "developer_instructions="+tomlString(merged))
	out = append(out, rest...)
	l.Command = out
	return true
}

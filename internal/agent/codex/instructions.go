package codex

import (
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

const (
	// Conservative caps below Linux's 128 KiB MAX_ARG_STRLEN and Windows'
	// 32,767 UTF-16 code unit CreateProcess command-line limit.
	maxUnixArgBytes        = 112 * 1024
	maxWindowsCmdLineUnits = 24 * 1024
)

// targetGOOS is runtime.GOOS; overridden in tests to exercise Windows guards on Unix.
var targetGOOS = runtime.GOOS

// InstructionDelivery reports that Codex accepts developer instructions
// natively via `-c developer_instructions=...` (which also flows into
// `codex app-server` via SplitRemoteLaunch).
func (*Agent) InstructionDelivery() agent.InstructionDelivery {
	return agent.DeliverySystemAppend
}

// InstructionDeliveryDetail describes Codex's native instruction config key.
func (*Agent) InstructionDeliveryDetail() string {
	return "developer_instructions"
}

// RecordedInstructions reports that a resumed or forked Codex thread keeps the
// developer instructions it started with; Codex has no option to replace them.
func (a *Agent) RecordedInstructions(command []string) (recorded bool, fresh []string) {
	return len(command) > 0 && (a.Continues(command) || a.Subcommand(command) == "fork"), nil
}

// WithInstructions merges any existing user developer_instructions (from CLI
// `-c`/`--config`, `-p`/`--profile` layered config, and `$CODEX_HOME/config.toml`)
// with text, strips prior `developer_instructions` CLI overrides so the merged
// value is never shadowed, and inserts `-c developer_instructions=<toml-quoted>`
// before any subcommand.
//
// Returns false without mutating l.Command when text is empty, when the project
// has developer_instructions of its own that the override would replace, when launching
// through a Windows .cmd/.bat batch shim, or when the encoded argument or
// formatted Windows command line would exceed safe OS limits.
func (*Agent) WithInstructions(l *agent.Launch, text, _ string) bool {
	if l == nil || len(l.Command) == 0 || strings.TrimSpace(text) == "" {
		return false
	}
	if targetGOOS == "windows" && isWindowsBatchShim(l.Command[0]) {
		return false
	}
	existing, ok := appserver.ResolveDeveloperInstructions(l.Command, l.Env, l.Dir)
	if !ok {
		return false
	}
	merged := appserver.MergeDeveloperInstructions(existing, text)

	prefix, codexArgs := appserver.SplitCommandPrefix(l.Command)
	rest := appserver.StripDeveloperInstructionsArgs(codexArgs)
	encodedArg := "developer_instructions=" + tomlString(merged)

	out := make([]string, 0, len(prefix)+2+len(rest))
	out = append(out, prefix...)
	out = append(out, "-c", encodedArg)
	out = append(out, rest...)
	if !fitsArgvLimits(out, encodedArg) {
		return false
	}
	l.Command = out
	return true
}

func isWindowsBatchShim(argv0 string) bool {
	p := strings.TrimSpace(argv0)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		p = p[i+1:]
	}
	ext := strings.ToLower(filepath.Ext(p))
	return ext == ".cmd" || ext == ".bat"
}

func fitsArgvLimits(cmd []string, encodedArg string) bool {
	if targetGOOS == "windows" {
		return windowsCmdLineUTF16Len(cmd) <= maxWindowsCmdLineUnits
	}
	return len(encodedArg) <= maxUnixArgBytes
}

func windowsCmdLineUTF16Len(args []string) int {
	total := 0
	for i, a := range args {
		if i > 0 {
			total++ // separating space
		}
		total += windowsEscapedArgUTF16Len(a)
	}
	return total
}

// windowsEscapedArgUTF16Len computes the length in UTF-16 code units of s after
// Windows CreateProcess / syscall.EscapeArg quoting.
func windowsEscapedArgUTF16Len(s string) int {
	if len(s) == 0 {
		return 2 // ""
	}
	hasSpace := strings.ContainsAny(s, " \t")
	n := 0
	if hasSpace {
		n += 2 // surrounding quotes
	}
	slashes := 0
	for _, r := range s {
		switch r {
		case '\\':
			slashes++
			n++
		case '"':
			n += slashes + 2
			slashes = 0
		default:
			slashes = 0
			if r > 0xFFFF {
				n += 2
			} else {
				n++
			}
		}
	}
	if hasSpace {
		n += slashes
	}
	return n
}

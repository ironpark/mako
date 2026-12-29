package claude

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	appendSystemPromptFlag      = "--append-system-prompt"
	appendSystemPromptFileFlag  = "--append-system-prompt-file"
	systemPromptSnapshotFlag    = "--system-prompt-snapshot"
	instructionsFileName        = "instructions.md"
	maxUserInstructionFileBytes = 512 << 10
)

// InstructionDelivery reports that Claude Code accepts appended system
// instructions natively via --append-system-prompt-file.
func (*Agent) InstructionDelivery() agent.InstructionDelivery {
	return agent.DeliverySystemAppend
}

// InstructionDeliveryDetail describes Claude Code's native instruction flag.
func (*Agent) InstructionDeliveryDetail() string {
	return appendSystemPromptFileFlag
}

// WaitGuidance returns Claude Code's native push-delivery wait guidance.
func (*Agent) WaitGuidance(tools agent.WaitGuidanceTools) string {
	return fmt.Sprintf("Incoming Mako messages, child status notes, and %s notifications are pushed natively into your Claude Code session by the Mako mod as soon as your turn is idle (no PTY typing or polling needed). NEVER poll %s in a loop: once you have delegated work, simply report what you spawned and END YOUR TURN—Mako will automatically start a new turn with the child's reply or notification. Use %s (non-blocking) to register a push notification for a turn ending or terminal output matching text, or `mako-msg wait --all-children` via Bash(run_in_background=true) if you must wait while staying in-turn.", tools.Watch, tools.ReadMessage, tools.Watch)
}

// RecordedInstructions reports that Claude Code reuses the system prompt a
// conversation began with, appended text included, on every resume and fork
// unless --system-prompt-snapshot is off. A value the user chose stays.
func (a *Agent) RecordedInstructions(command []string) (recorded bool, fresh []string) {
	if len(command) == 0 || !a.Continues(command) {
		return false, nil
	}
	args := command[1:]
	var (
		found     bool
		lastValue string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == systemPromptSnapshotFlag:
			found = true
			if i+1 < len(args) {
				lastValue = args[i+1]
				i++
			} else {
				lastValue = ""
			}
		case strings.HasPrefix(arg, systemPromptSnapshotFlag+"="):
			found = true
			lastValue = strings.TrimPrefix(arg, systemPromptSnapshotFlag+"=")
		case strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") && a.takesNextValue(arg):
			if i+1 < len(args) {
				i++
			}
		}
	}
	if found {
		return lastValue != "off", nil
	}
	return true, []string{systemPromptSnapshotFlag, "off"}
}

type appendPromptSpan struct {
	start, end int
	isFile     bool
	raw        string
}

// WithInstructions writes composed instructions to a session-scoped file inside
// dir and attaches --append-system-prompt-file to l.Command. If l.Command
// already carries user-supplied --append-system-prompt and/or
// --append-system-prompt-file flags, their effective contents are merged ahead
// of text (preserving Claude Code's precedence: last file wins, last inline
// wins, and file precedes inline when both are present) and the old flags are
// replaced by the single session file.
//
// Returns false without mutating l.Command when text or dir is empty, or when
// an existing user flag is malformed or points to an unreadable file.
func (a *Agent) WithInstructions(l *agent.Launch, text, dir string) bool {
	if l == nil || len(l.Command) == 0 || strings.TrimSpace(text) == "" || strings.TrimSpace(dir) == "" {
		return false
	}

	args := l.Command[1:]
	spans, ok := a.scanAppendPromptSpans(args)
	if !ok {
		return false
	}

	var (
		hasFile    bool
		fileRaw    string
		hasInline  bool
		inlineText string
	)
	for _, sp := range spans {
		if sp.isFile {
			hasFile = true
			fileRaw = sp.raw
		} else {
			hasInline = true
			inlineText = sp.raw
		}
	}

	var parts []string
	if hasFile {
		body, err := readClaudeInstructionFile(fileRaw, l.Env, l.Dir)
		if err != nil {
			return false
		}
		if strings.TrimSpace(body) != "" {
			parts = append(parts, strings.TrimRight(body, "\r\n"))
		}
	}
	if hasInline && strings.TrimSpace(inlineText) != "" {
		parts = append(parts, strings.TrimRight(inlineText, "\r\n"))
	}

	merged := text
	if len(parts) > 0 {
		merged = strings.Join(append(parts, text), "\n\n")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	path := filepath.Join(dir, instructionsFileName)
	if err := fsutil.Write(path, []byte(merged)); err != nil {
		return false
	}

	out := make([]string, 0, len(l.Command)+2)
	out = append(out, l.Command[0], appendSystemPromptFileFlag, path)
	pos := 0
	for _, sp := range spans {
		out = append(out, args[pos:sp.start]...)
		pos = sp.end
	}
	out = append(out, args[pos:]...)
	l.Command = out
	return true
}

// scanAppendPromptSpans locates every --append-system-prompt and
// --append-system-prompt-file occurrence before "--", skipping values of other
// valued flags. Returns ok=false if an append flag is missing its operand.
func (a *Agent) scanAppendPromptSpans(args []string) ([]appendPromptSpan, bool) {
	var spans []appendPromptSpan
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == appendSystemPromptFlag:
			if i+1 >= len(args) {
				return nil, false
			}
			spans = append(spans, appendPromptSpan{start: i, end: i + 2, raw: args[i+1]})
			i++
		case strings.HasPrefix(arg, appendSystemPromptFlag+"="):
			spans = append(spans, appendPromptSpan{
				start: i,
				end:   i + 1,
				raw:   strings.TrimPrefix(arg, appendSystemPromptFlag+"="),
			})
		case arg == appendSystemPromptFileFlag:
			if i+1 >= len(args) {
				return nil, false
			}
			spans = append(spans, appendPromptSpan{start: i, end: i + 2, isFile: true, raw: args[i+1]})
			i++
		case strings.HasPrefix(arg, appendSystemPromptFileFlag+"="):
			spans = append(spans, appendPromptSpan{
				start:  i,
				end:    i + 1,
				isFile: true,
				raw:    strings.TrimPrefix(arg, appendSystemPromptFileFlag+"="),
			})
		case strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") && a.takesNextValue(arg):
			if i+1 < len(args) {
				i++
			}
		}
	}
	return spans, true
}

func readClaudeInstructionFile(raw string, env map[string]string, workDir string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("empty instruction file path")
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home := strings.TrimSpace(agent.LookupChildEnv(env, "HOME"))
		if home == "" {
			home = strings.TrimSpace(agent.LookupChildEnv(env, "USERPROFILE"))
		}
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home == "" {
			return "", errors.New("cannot resolve home directory")
		}
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		if strings.TrimSpace(workDir) == "" {
			return "", errors.New("relative path without working directory")
		}
		p = filepath.Join(workDir, p)
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("instruction file is not a regular file")
	}
	if info.Size() > maxUserInstructionFileBytes {
		return "", errors.New("instruction file exceeds size limit")
	}

	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("instruction file is not a regular file")
	}
	if fi.Size() > maxUserInstructionFileBytes {
		return "", errors.New("instruction file exceeds size limit")
	}

	body, err := io.ReadAll(io.LimitReader(f, maxUserInstructionFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxUserInstructionFileBytes {
		return "", errors.New("instruction file exceeds size limit")
	}
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	return string(body), nil
}

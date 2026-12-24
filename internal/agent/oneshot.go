package agent

import (
	"errors"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// OneShotRequest configures a single non-interactive prompt invocation.
type OneShotRequest struct {
	Prompt     string
	Format     string // "text" (default) or "json"
	JSONSchema string // optional JSON Schema string when Format == "json"
	NoTools    bool   // disable tool execution / keep read-only (used for side questions)
}

// OneShotPrepared describes how to run a prepared non-interactive command.
type OneShotPrepared struct {
	Stdin   string // optional text fed on stdin
	Cleanup func()
	Parse   func(stdout, stderr []byte) (string, error)
}

// ErrNoToolsUnsupported is returned by OneShot.PrepareOneShot when
// OneShotRequest.NoTools is requested on a driver that cannot genuinely
// disable all built-in tools, slash commands, and MCP servers.
var ErrNoToolsUnsupported = errors.New("agent does not support zero-tool one-shot execution")

// OneShot is an agent that can answer a single non-interactive prompt and
// exit without keeping a session alive.
type OneShot interface {
	PrepareOneShot(l *Launch, req OneShotRequest, workDir, tempDir string) (OneShotPrepared, error)
}

// NoToolsOneShot is implemented by OneShot drivers that genuinely enforce zero
// built-in tools, zero slash commands, and zero MCP servers when
// OneShotRequest.NoTools is true.
type NoToolsOneShot interface {
	OneShot
	SupportsNoToolsOneShot() bool
}

// FastOneShotModel is an optional capability implemented by OneShot drivers
// that provide a fast, low-cost model identifier for background utility tasks
// such as automatic session titling.
type FastOneShotModel interface {
	FastOneShotModel() string
}

// SideQuestionOneShot prepares a tool-free side question using the active
// session's model and effort without adding to its transcript.
type SideQuestionOneShot interface {
	OneShot
	PrepareSideQuestion(l *Launch, prompt, model, effort string) OneShotPrepared
}

// OneShotErrorClassifier is an optional capability for drivers that classify
// provider authentication failures from a failed one-shot run's stdout/stderr.
type OneShotErrorClassifier interface {
	ClassifyOneShotError(stdout, stderr []byte) *protocol.AuthError
}

// AppendFlagOnce appends flag to cmd unless it is already present.
func AppendFlagOnce(cmd []string, flag string) []string {
	if slices.Contains(cmd, flag) {
		return cmd
	}
	return append(cmd, flag)
}

// JSONPromptSuffix appends instructions asking the agent to emit raw JSON
// when the CLI does not enforce a schema natively.
func JSONPromptSuffix(prompt, format, schema string) string {
	if format != "json" {
		return prompt
	}
	var b strings.Builder
	b.WriteString(prompt)
	b.WriteString("\n\nRespond ONLY with valid JSON (no markdown fences or commentary).")
	if strings.TrimSpace(schema) != "" {
		b.WriteString("\nConform strictly to this JSON Schema:\n")
		b.WriteString(strings.TrimSpace(schema))
	}
	return b.String()
}

// ExtractJSON extracts and validates JSON from a model's raw text output,
// stripping optional markdown code fences or surrounding prose if needed.
func ExtractJSON(raw string) (string, error) {
	return textutil.ExtractJSON(raw)
}

// CompactJSON compacts valid JSON bytes or returns trimmed text.
func CompactJSON(b []byte) string {
	return textutil.CompactJSON(b)
}

package agent

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/sys/textutil"
)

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

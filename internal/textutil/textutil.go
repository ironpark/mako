// Package textutil provides pure string clipping and LLM JSON extraction helpers.
package textutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Clip returns s trimmed and truncated to at most n runes with an ellipsis.
func Clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

// OneLine returns the first line of s with whitespace collapsed, clipped to n runes.
func OneLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return Clip(strings.Join(strings.Fields(s), " "), n)
}

// ExtractJSON extracts and validates JSON from raw model text output,
// stripping optional markdown code fences or surrounding prose if needed.
func ExtractJSON(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("agent returned empty output instead of JSON")
	}
	if json.Valid([]byte(s)) {
		return s, nil
	}
	if stripped := stripJSONFence(s); stripped != "" && json.Valid([]byte(stripped)) {
		return stripped, nil
	}
	for _, pair := range [][2]byte{{'{', '}'}, {'[', ']'}} {
		start := strings.IndexByte(s, pair[0])
		end := strings.LastIndexByte(s, pair[1])
		if start >= 0 && end > start {
			sub := strings.TrimSpace(s[start : end+1])
			if json.Valid([]byte(sub)) {
				return sub, nil
			}
		}
	}
	return "", fmt.Errorf("agent output is not valid JSON: %s", Clip(s, 160))
}

func stripJSONFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return ""
	}
	_, after, ok := strings.Cut(s, "\n")
	if !ok {
		return ""
	}
	end := strings.LastIndex(after, "```")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(after[:end])
}

// CompactJSON compacts valid JSON bytes or returns trimmed text.
func CompactJSON(b []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, b) == nil {
		return buf.String()
	}
	return strings.TrimSpace(string(b))
}

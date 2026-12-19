// Package textutil provides pure string clipping, terminal/tag stripping, and
// JSON map and extraction helpers using only the Go standard library.
package textutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ironpark/ggrep/regexp"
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

// Fields unmarshals a JSON object into a map, returning nil for non-objects or invalid JSON.
func Fields(raw json.RawMessage) map[string]any {
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	return in
}

// Str returns the first non-empty string value in in under keys, or "".
func Str(in map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := in[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// List returns in[key] as a slice, or nil if absent or not a slice.
func List(in map[string]any, key string) []any {
	l, _ := in[key].([]any)
	return l
}

// ansi matches terminal escape sequences (CSI, OSC, DCS/PM/APC, and two-byte
// escapes) as well as carriage returns left by progress redraws.
var ansi = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[P^_][^\x1b]*\x1b\\|\x1b[ -/]*[0-~]|\r`)

// StripANSI returns s without terminal escape sequences or carriage returns.
func StripANSI(s string) string { return ansi.ReplaceAllString(s, "") }

// DropTags returns s with each named <tag>...</tag> element and its content removed.
func DropTags(s string, names ...string) string {
	for _, name := range names {
		s = dropTag(s, name)
	}
	return s
}

func dropTag(s, name string) string {
	open, end := "<"+name+">", "</"+name+">"
	for {
		i := strings.Index(s, open)
		if i < 0 {
			return s
		}
		j := strings.Index(s[i:], end)
		if j < 0 {
			return s[:i]
		}
		s = s[:i] + s[i+j+len(end):]
	}
}

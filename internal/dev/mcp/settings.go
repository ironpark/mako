package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
)

// ParseSettings reads a server's settings as written on the settings page:
// JSON, or the JSON with comments and trailing commas Zed writes default
// settings in. Blank or JSON null is no settings.
func ParseSettings(text string) (json.RawMessage, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	plain := stripJSONC(text)
	v, err := decodeSettingsValue([]byte(plain))
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	return json.RawMessage(b), err
}

func decodeSettingsValue(data []byte) (any, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON value")
		}
		return nil, err
	}
	return v, nil
}

// SameSettings reports whether two raw JSON settings payloads carry the same
// effective settings: nil, empty, and JSON null are identical, object key
// order and spacing do not matter, null object properties match omitted ones,
// and 64-bit integer precision is preserved.
func SameSettings(a, b json.RawMessage) bool {
	ca, okA := canonicalSettingsBytes(a)
	cb, okB := canonicalSettingsBytes(b)
	if okA != okB {
		return false
	}
	return bytes.Equal(ca, cb)
}

func canonicalSettingsBytes(raw json.RawMessage) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	v, err := decodeSettingsValue(trimmed)
	if err != nil {
		return trimmed, false
	}
	if v == nil {
		return nil, true
	}
	v = pruneNullObjectFields(v)
	out, err := json.Marshal(v)
	if err != nil {
		return trimmed, false
	}
	return out, true
}

func pruneNullObjectFields(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if val == nil {
				continue
			}
			out[k] = pruneNullObjectFields(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = pruneNullObjectFields(val)
		}
		return out
	default:
		return v
	}
}

// MergeSettings merges ours and theirs against base. When all non-empty inputs
// are JSON objects, properties are merged recursively by key; otherwise the
// settings value is merged as a single unit. Returns the merged settings and
// any property paths (relative to settings, "" for whole value) where ours
// overrode a concurrent change in theirs.
func MergeSettings(base, ours, theirs json.RawMessage) (merged json.RawMessage, overrode []string) {
	if SameSettings(ours, base) {
		return normalizeTopSettings(theirs), nil
	}
	if SameSettings(ours, theirs) {
		return normalizeTopSettings(theirs), nil
	}
	bObj, bOK := asSettingsObject(base)
	oObj, oOK := asSettingsObject(ours)
	tObj, tOK := asSettingsObject(theirs)
	if bOK && oOK && tOK && (oObj != nil || tObj != nil) {
		// If ours explicitly cleared settings to nil while base had an object,
		// keep concurrent property edits in theirs while dropping untouched ones.
		res, ov := mergeSettingsObjects("", bObj, oObj, tObj)
		if res == nil {
			return nil, ov
		}
		out, err := json.Marshal(res)
		if err != nil {
			return normalizeTopSettings(ours), ov
		}
		return json.RawMessage(out), ov
	}
	if !SameSettings(theirs, base) {
		overrode = []string{""}
	}
	return normalizeTopSettings(ours), overrode
}

func normalizeTopSettings(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return bytes.Clone(trimmed)
}

// asSettingsObject decodes raw as a JSON object; nil/empty/"null" returns
// (nil, true) so object-to-empty transitions still merge per property.
func asSettingsObject(raw json.RawMessage) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	v, err := decodeSettingsValue(trimmed)
	if err != nil {
		return nil, false
	}
	if v == nil {
		return nil, true
	}
	obj, ok := v.(map[string]any)
	return obj, ok
}

func mergeSettingsObjects(prefix string, base, ours, theirs map[string]any) (map[string]any, []string) {
	keys := map[string]bool{}
	for k := range base {
		keys[k] = true
	}
	for k := range ours {
		keys[k] = true
	}
	for k := range theirs {
		keys[k] = true
	}
	out := map[string]any{}
	var overrode []string
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		bVal := nonNullValue(base[k])
		oVal := nonNullValue(ours[k])
		tRaw, tPresent := theirs[k]
		tVal := nonNullValue(tRaw)

		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if sameSettingsAny(oVal, bVal) {
			if tPresent {
				out[k] = tRaw
			}
			continue
		}
		if sameSettingsAny(oVal, tVal) {
			if tPresent {
				out[k] = tRaw
			}
			continue
		}
		bSub, bSubOK := bVal.(map[string]any)
		oSub, oSubOK := oVal.(map[string]any)
		tSub, tSubOK := tVal.(map[string]any)
		if (bVal == nil || bSubOK) && oSubOK && (tVal == nil || tSubOK) && (bSub != nil || tSub != nil) {
			mergedSub, subOv := mergeSettingsObjects(path, bSub, oSub, tSub)
			overrode = append(overrode, subOv...)
			out[k] = mergedSub
			continue
		}
		if oVal == nil {
			// Deleted/nulled on page: if modified on disk since base, keep disk's edit.
			if tVal != nil && !sameSettingsAny(tVal, bVal) {
				out[k] = tRaw
			}
			continue
		}
		if !sameSettingsAny(tVal, bVal) {
			overrode = append(overrode, path)
		}
		out[k] = oVal
	}
	if ours == nil && len(out) == 0 {
		return nil, overrode
	}
	return out, overrode
}

func nonNullValue(v any) any {
	if v == nil {
		return nil
	}
	return v
}

func sameSettingsAny(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ja, errA := json.Marshal(pruneNullObjectFields(a))
	jb, errB := json.Marshal(pruneNullObjectFields(b))
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// stripJSONC drops // and /* */ comments outside strings, then the commas
// left before a closing bracket or brace.
func stripJSONC(s string) string {
	var b strings.Builder
	scan(s, func(i int, inString bool) int {
		if !inString && strings.HasPrefix(s[i:], "//") {
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return len(s)
			}
			return i + end
		}
		if !inString && strings.HasPrefix(s[i:], "/*") {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return len(s)
			}
			return i + 2 + end + 2
		}
		b.WriteByte(s[i])
		return i + 1
	})
	s = b.String()
	b.Reset()
	scan(s, func(i int, inString bool) int {
		if !inString && s[i] == ',' {
			rest := strings.TrimLeft(s[i+1:], " \t\r\n")
			if rest == "" || rest[0] == '}' || rest[0] == ']' {
				return i + 1
			}
		}
		b.WriteByte(s[i])
		return i + 1
	})
	return b.String()
}

// scan walks s, telling step at each byte whether it is inside a string;
// step returns where to go on.
func scan(s string, step func(i int, inString bool) int) {
	inString, escaped := false, false
	for i := 0; i < len(s); {
		c := s[i]
		in := inString
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
			in = true
		}
		i = step(i, in)
	}
}

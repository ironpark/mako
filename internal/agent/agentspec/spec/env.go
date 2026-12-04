package spec

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// EnvParseError reports a malformed line in a NAME=value environment block.
type EnvParseError struct {
	Line     int
	Unclosed rune // '"' or '\'' when a quoted value was not closed; 0 otherwise
}

func (e *EnvParseError) Error() string {
	if e.Unclosed != 0 {
		return fmt.Sprintf("line %d: unterminated %c quote", e.Line, e.Unclosed)
	}
	return fmt.Sprintf("line %d: write it as NAME=value", e.Line)
}

// ParseEnv reads NAME=value lines into an environment map. Blank lines and #
// comment lines are skipped. Values may be unquoted (trimmed of horizontal
// whitespace), single-quoted (literal), or double-quoted (supporting \", \\,
// \n, \r, and \t escapes while keeping unknown \x sequences literal as in
// Windows paths).
func ParseEnv(s string) (map[string]string, error) {
	var env map[string]string
	for i, rawLine := range strings.Split(s, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.Trim(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, rawVal, ok := strings.Cut(line, "=")
		k = strings.Trim(k, " \t")
		if !ok || k == "" || strings.ContainsFunc(k, isInvalidEnvKeyRune) {
			return nil, &EnvParseError{Line: i + 1}
		}
		val, err := parseEnvValue(rawVal, i+1)
		if err != nil {
			return nil, err
		}
		if env == nil {
			env = map[string]string{}
		}
		env[k] = val
	}
	return env, nil
}

func isInvalidEnvKeyRune(r rune) bool {
	return r <= ' ' || r == 0x7f
}

func parseEnvValue(raw string, lineNum int) (string, error) {
	v := strings.Trim(raw, " \t")
	if v == "" {
		return "", nil
	}
	switch v[0] {
	case '\'':
		end := strings.IndexByte(v[1:], '\'')
		if end < 0 {
			return "", &EnvParseError{Line: lineNum, Unclosed: '\''}
		}
		val := v[1 : 1+end]
		rest := strings.Trim(v[1+end+1:], " \t")
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", &EnvParseError{Line: lineNum}
		}
		return val, nil

	case '"':
		var b strings.Builder
		rs := []rune(v[1:])
		closed := false
		var rest string
		for i := 0; i < len(rs); i++ {
			r := rs[i]
			if r == '"' {
				closed = true
				rest = string(rs[i+1:])
				break
			}
			if r == '\\' {
				if i+1 >= len(rs) {
					return "", &EnvParseError{Line: lineNum, Unclosed: '"'}
				}
				i++
				switch rs[i] {
				case '"':
					b.WriteByte('"')
				case '\\':
					b.WriteByte('\\')
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte('\\')
					b.WriteRune(rs[i])
				}
				continue
			}
			b.WriteRune(r)
		}
		if !closed {
			return "", &EnvParseError{Line: lineNum, Unclosed: '"'}
		}
		rest = strings.Trim(rest, " \t")
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", &EnvParseError{Line: lineNum}
		}
		return b.String(), nil

	default:
		return v, nil
	}
}

// FormatEnv writes env as sorted NAME=value lines that ParseEnv reads back
// identically, quoting only values that have leading/trailing whitespace,
// control characters, or leading quotes.
func FormatEnv(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		b.WriteString(k)
		b.WriteByte('=')
		if needsEnvQuotes(v) {
			b.WriteByte('"')
			for _, r := range v {
				switch r {
				case '"':
					b.WriteString(`\"`)
				case '\\':
					b.WriteString(`\\`)
				case '\n':
					b.WriteString(`\n`)
				case '\r':
					b.WriteString(`\r`)
				case '\t':
					b.WriteString(`\t`)
				default:
					b.WriteRune(r)
				}
			}
			b.WriteByte('"')
		} else {
			b.WriteString(v)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func needsEnvQuotes(v string) bool {
	if v == "" {
		return false
	}
	if v[0] == ' ' || v[0] == '\t' || v[0] == '"' || v[0] == '\'' {
		return true
	}
	last := v[len(v)-1]
	if last == ' ' || last == '\t' {
		return true
	}
	return strings.ContainsFunc(v, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	})
}

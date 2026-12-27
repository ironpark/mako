package redact

import (
	"strings"

	"github.com/ironpark/ggrep/regexp"
)

// reKeyLine is the start of a line that gives a key its value in YAML, TOML
// or a .env file, a YAML list item's dashes before it: the indent, the key and
// the separator.
var reKeyLine = regexp.MustCompile(`^([ \t]*(?:-[ \t]+)*)(?:export\s+)?['"]?([A-Za-z0-9_.-]+)['"]?[ \t]*([:=])[ \t]*`)

// redactValueLines redacts the value lines[i] begins when it is a secret that
// a rule of one line cannot see the end of: a TOML multi-line string, a YAML
// block or a value folded over the lines indented under its key, or a string
// whose closing quote was cut off. It returns the one line that stands for the
// value and how many lines that took, 0 when lines[i] begins no such value.
// Every key of an env block is a secret's.
func redactValueLines(lines []string, i int, inEnv bool) (string, int) {
	line := strings.TrimSuffix(lines[i], "\r")
	m := reKeyLine.FindStringSubmatchIndex(line)
	if m == nil || !inEnv && !IsSensitiveKey(line[m[4]:m[5]]) {
		return "", 0
	}
	prefix, value := line[:m[1]], strings.TrimSpace(line[m[1]:])

	for _, quote := range []string{`"""`, `'''`} {
		rest, ok := strings.CutPrefix(value, quote)
		if !ok {
			continue
		}
		n := 1
		for !closesQuote(rest, quote) && i+n < len(lines) {
			rest = lines[i+n]
			n++
		}
		return prefix + quote + Placeholder + quote, n
	}

	if line[m[6]] == ':' {
		if n := indentedUnder(lines[i+1:], columnWidth(line[m[2]:m[3]]), value == ""); n > 0 {
			value := Placeholder
			if inEnv {
				value = `"` + value + `"` // as redactEnvBlockAssignment has it
			}
			return strings.TrimRight(prefix, " \t") + " " + value, n + 1
		}
	}

	if value != "" && (value[0] == '"' || value[0] == '\'') && !closesQuote(value[1:], value[:1]) {
		return prefix + value[:1] + Placeholder + value[:1], 1
	}
	return "", 0
}

// closesQuote reports whether a string opened by quote ends in s. A backslash
// escapes in a double-quoted one.
func closesQuote(s, quote string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && quote[0] == '"' {
			i++
			continue
		}
		if strings.HasPrefix(s[i:], quote) {
			return true
		}
	}
	return false
}

// indentedUnder is how many of lines are the value of a YAML key at column:
// those indented deeper, with the blank ones among them, and for a key with
// nothing after its colon a list's items too, which may stand at its column.
func indentedUnder(lines []string, column int, list bool) int {
	n := 0
	for i, line := range lines {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		indent := leadingIndentWidth(line)
		if indent <= column && !(list && indent == column && isListItem(text)) {
			break
		}
		n = i + 1
	}
	return n
}

// isListItem reports whether a trimmed YAML line is an item of a list.
func isListItem(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

// columnWidth is the column a key stands at after indent and list dashes, a
// tab as wide as leadingIndentWidth has it.
func columnWidth(prefix string) int {
	return len(prefix) + strings.Count(prefix, "\t")
}

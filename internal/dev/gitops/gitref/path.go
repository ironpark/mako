package gitref

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// A path in a repository is bytes, and a protocol message's text is UTF-8. One
// that is not, as a name kept in an older encoding, goes into a message with
// each such name in it quoted as git prints it, "\307\321.txt", and comes back
// from one as the bytes it was, so that the file a message names is the one it
// was sent for. Every other path is in a message as it is.

// ValidText is s with what is not UTF-8 replaced, for a message to hold text
// that is only to be shown.
func ValidText(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// WirePath is path as a protocol message holds it.
func WirePath(path string) string {
	if utf8.ValidString(path) && !strings.Contains(path, `"`) {
		return path
	}
	return eachName(path, func(name string) string {
		if wireQuoted(name) {
			return quoteName(name)
		}
		return name
	})
}

// DiskPath is the path a protocol message holds as WirePath gave it.
func DiskPath(path string) string {
	if !strings.Contains(path, `"`) {
		return path
	}
	return eachName(path, func(name string) string {
		if raw, ok := unquoteName(name); ok && wireQuoted(raw) {
			return raw
		}
		return name
	})
}

func eachName(path string, fn func(string) string) string {
	names := strings.Split(path, "/")
	for i, name := range names {
		names[i] = fn(name)
	}
	return strings.Join(names, "/")
}

// wireQuoted reports whether a message has name quoted: when it is not UTF-8,
// and when it is what another name reads as once quoted.
func wireQuoted(name string) bool {
	if !utf8.ValidString(name) {
		return true
	}
	raw, ok := unquoteName(name)
	return ok && wireQuoted(raw)
}

// quoteName is name in quotes, each byte but plain ASCII as its octal escape.
func quoteName(name string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range []byte(name) {
		if c < ' ' || c > '~' || c == '"' || c == '\\' {
			fmt.Fprintf(&b, `\%03o`, c)
		} else {
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// unquoteName is the name quoteName wrote as s, false for what it never writes.
func unquoteName(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", false
	}
	var name []byte
	for in := s[1 : len(s)-1]; in != ""; {
		if in[0] != '\\' {
			name, in = append(name, in[0]), in[1:]
			continue
		}
		if len(in) < 4 {
			return "", false
		}
		n := 0
		for _, c := range []byte(in[1:4]) {
			if c < '0' || c > '7' {
				return "", false
			}
			n = n<<3 | int(c-'0')
		}
		if n > 0xff {
			return "", false
		}
		name, in = append(name, byte(n)), in[4:]
	}
	return string(name), quoteName(string(name)) == s
}

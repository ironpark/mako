package gitref

import (
	"maps"
	"slices"
	"strings"
)

// FetchURLBytes parses a git config file's bytes and returns the fetch URL of
// remote "origin", or if absent the first remote lexicographically by name.
func FetchURLBytes(data []byte) string {
	remotes := map[string]string{}
	section := ""
	subsection := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s[0] == '#' || s[0] == ';' {
			continue
		}
		if s[0] == '[' {
			end := strings.IndexByte(s, ']')
			if end < 0 {
				continue
			}
			hdr := strings.TrimSpace(s[1:end])
			section, subsection = parseSectionHeader(hdr)
			continue
		}
		if !strings.EqualFold(section, "remote") || subsection == "" {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(k), "url") {
			continue
		}
		if _, exists := remotes[subsection]; exists {
			continue // keep first url = line, ahead of any extra URLs
		}
		val := parseConfigValue(v)
		if val != "" {
			remotes[subsection] = val
		}
	}
	if u := remotes["origin"]; u != "" {
		return u
	}
	for _, name := range slices.Sorted(maps.Keys(remotes)) {
		if u := remotes[name]; u != "" {
			return u
		}
	}
	return ""
}

func parseSectionHeader(hdr string) (section, subsection string) {
	if q := strings.IndexByte(hdr, '"'); q >= 0 {
		section = strings.TrimSpace(hdr[:q])
		rest := hdr[q+1:]
		var b strings.Builder
		for i := 0; i < len(rest); i++ {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
				b.WriteByte(rest[i])
				continue
			}
			if rest[i] == '"' {
				break
			}
			b.WriteByte(rest[i])
		}
		return section, b.String()
	}
	if dot := strings.IndexByte(hdr, '.'); dot >= 0 {
		return strings.TrimSpace(hdr[:dot]), strings.TrimSpace(hdr[dot+1:])
	}
	return hdr, ""
}

func parseConfigValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inQuote && (c == '#' || c == ';') {
			break
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

// ConfigRemote returns the owner and normalized remote of a repository from
// the bytes of its git config file.
func ConfigRemote(data []byte) (owner, remote string) {
	u := FetchURLBytes(data)
	return URLOwner(u), URLRemote(u)
}

// ConfigOption returns the last value of wantKey in [wantSection] (or
// [wantSection "wantSubsection"]) from a git config file's bytes.
func ConfigOption(data []byte, wantSection, wantSubsection, wantKey string) string {
	section := ""
	subsection := ""
	got := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s[0] == '#' || s[0] == ';' {
			continue
		}
		if s[0] == '[' {
			end := strings.IndexByte(s, ']')
			if end < 0 {
				continue
			}
			section, subsection = parseSectionHeader(strings.TrimSpace(s[1:end]))
			continue
		}
		if !strings.EqualFold(section, wantSection) || subsection != wantSubsection {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), wantKey) {
			continue
		}
		got = parseConfigValue(v)
	}
	return got
}

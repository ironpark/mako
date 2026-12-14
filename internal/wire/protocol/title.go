package protocol

import (
	"strings"
	"unicode"
)

const maxCleanTitleRunes = 60

// BareTitle is a terminal's title without the spinner an agent leads it
// with while it works, which turns several times a second and says only
// that it is at work: a window shows that with a dot, and the title stays
// put; a daemon takes two titles a turn of it apart as the same.
func BareTitle(title string) string {
	return strings.TrimSpace(strings.TrimLeftFunc(title, func(r rune) bool { return isSpinner(r) || unicode.IsSpace(r) }))
}

// CleanTitle derives a concise, single-line deterministic session title (up to
// 60 runes) from a raw user prompt or task description. It returns "" for
// empty input, slash commands, shell escapes, or punctuation-only strings.
func CleanTitle(raw string) string {
	s := strings.TrimSpace(Printable(raw))
	if s == "" {
		return ""
	}
	s = stripOuterTitleCodeFence(s)

	var line string
	inMakoHeader := false
	for l := range strings.Lines(s) {
		trimmed := strings.TrimSpace(BareTitle(l))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[Mako project task") {
			if !strings.Contains(trimmed, "]") {
				inMakoHeader = true
			}
			continue
		}
		if inMakoHeader {
			if strings.Contains(trimmed, "]") {
				inMakoHeader = false
			}
			continue
		}
		// Skip markdown horizontal rules or code fence delimiters.
		if isTitleNoiseLine(trimmed) {
			continue
		}
		line = trimmed
		break
	}
	if line == "" {
		return ""
	}

	// Ignore slash commands (/help, /clear) and shell escapes (!ls), while
	// keeping //meta-prompt invocations meaningful by stripping leading //.
	if strings.HasPrefix(line, "!") {
		return ""
	}
	if strings.HasPrefix(line, "/") && !strings.HasPrefix(line, "//") {
		return ""
	}
	line = strings.TrimPrefix(line, "//")

	// Strip common markdown heading, blockquote, and bullet prefixes.
	line = stripMarkdownTitlePrefix(line)
	for _, prefix := range []string{"Title:", "title:", "Task:", "task:", "Session:", "session:"} {
		if after, ok := strings.CutPrefix(line, prefix); ok {
			line = strings.TrimSpace(after)
			break
		}
	}
	line = strings.Trim(line, "\"'`*")
	line = strings.Join(strings.Fields(line), " ")
	line = strings.TrimRight(line, ".:;,")
	line = strings.TrimSpace(line)
	if !containsLetterOrDigit(line) {
		return ""
	}
	return clipTitleRunes(line, maxCleanTitleRunes)
}

func stripOuterTitleCodeFence(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") {
		return t
	}
	_, after, ok := strings.Cut(t, "\n")
	if !ok {
		return t
	}
	if end := strings.LastIndex(after, "```"); end >= 0 {
		if inner := strings.TrimSpace(after[:end]); inner != "" {
			return inner
		}
	}
	return t
}

func isTitleNoiseLine(s string) bool {
	if strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~") {
		return true
	}
	allRule := len(s) >= 3
	for _, r := range s {
		if r != '-' && r != '=' && r != '_' && r != '*' && !unicode.IsSpace(r) {
			allRule = false
			break
		}
	}
	return allRule
}

func stripMarkdownTitlePrefix(s string) string {
	for {
		trimmed := strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(trimmed, "#"):
			rest := strings.TrimLeft(trimmed, "#")
			if rest == trimmed || (rest != "" && !unicode.IsSpace(rune(rest[0]))) {
				return trimmed
			}
			s = strings.TrimSpace(rest)
		case strings.HasPrefix(trimmed, ">"):
			s = strings.TrimSpace(trimmed[1:])
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "+ "):
			s = strings.TrimSpace(trimmed[2:])
		default:
			return trimmed
		}
	}
}

func containsLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func clipTitleRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	limit := maxRunes - 1
	cut := limit
	// Prefer breaking at a word boundary within the final third of the title.
	minWordBreak := max(limit*2/3, 1)
	for i := limit; i >= minWordBreak; i-- {
		if unicode.IsSpace(r[i]) {
			cut = i
			break
		}
	}
	trimmed := strings.TrimRightFunc(string(r[:cut]), func(ch rune) bool {
		return unicode.IsSpace(ch) || strings.ContainsRune(".,;:-_/", ch)
	})
	if trimmed == "" {
		trimmed = strings.TrimRightFunc(string(r[:limit]), unicode.IsSpace)
	}
	return trimmed + "…"
}

// isSpinner reports whether r is a glyph agents animate in their titles:
// Braille dots, half circles, stars and the like, never a letter or digit.
func isSpinner(r rune) bool {
	switch {
	case r >= 0x2800 && r <= 0x28FF: // Braille
		return true
	case r >= 0x25A0 && r <= 0x25FF: // geometric shapes: ◐ ◑ ◒ ◓ ● ○
		return true
	case r >= 0x2700 && r <= 0x27BF: // dingbats: ✳ ✶ ✻ ✽ ✢
		return true
	case strings.ContainsRune("·•∙⋅*✱✲✳✴✵✶✷✸✹✺✻✼✽✾✿❀⁕⁎", r):
		return true
	}
	return false
}

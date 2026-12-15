package protocol

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxCleanTitleRunes = 60

// BareTitle is a terminal's title without the spinner an agent leads it
// with while it works, which turns several times a second and says only
// that it is at work: a window shows that with a dot, and the title stays
// put; a daemon takes two titles a turn of it apart as the same.
func BareTitle(title string) string {
	return strings.TrimSpace(strings.TrimLeftFunc(title, func(r rune) bool { return isSpinner(r) || unicode.IsSpace(r) }))
}

// SanitizeTitleLine normalizes raw into a single-line, valid UTF-8 title string
// with collapsed whitespace, stripping BOM, C0/C1 control characters, zero-width
// spoofing marks, and bidi overrides while preserving valid emoji ZWJ (\u200d)
// and variation selectors (\ufe0e, \ufe0f).
func SanitizeTitleLine(raw string) string {
	s := sanitizeTitleText(raw, false)
	s = strings.Join(strings.Fields(s), " ")
	s = trimOrphanEmojiJoiners(s)
	return strings.Join(strings.Fields(s), " ")
}

func sanitizeTitleText(raw string, preserveNewlines bool) string {
	if !utf8.ValidString(raw) {
		raw = strings.ToValidUTF8(raw, "")
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r == 0xFEFF || r == 0x200B || r == 0x200C || r == 0x2060:
			continue
		case (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C:
			continue
		case r == '\n' || r == 0x2028 || r == 0x2029:
			if preserveNewlines {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		case r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func trimOrphanEmojiJoiners(s string) string {
	s = strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\u200d' || (r >= 0xFE00 && r <= 0xFE0F)
	})
	s = strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\u200d'
	})
	return s
}

// CleanTitle derives a concise, single-line deterministic session title (up to
// 60 runes) from a raw user prompt or task description. It returns "" for
// empty input, Mako system-injected notifications, slash commands, shell
// escapes, or punctuation-only strings.
func CleanTitle(raw string) string {
	s := strings.TrimSpace(sanitizeTitleText(raw, true))
	if s == "" {
		return ""
	}
	s = stripOuterTitleCodeFence(s)

	var line string
	inUnclosedWrapperHeader := false
	inUnclosedSystemHeader := false
	skippingSystemBlock := false
	for l := range strings.Lines(s) {
		trimmed := strings.TrimSpace(BareTitle(l))
		if trimmed == "" {
			continue
		}
		if inUnclosedWrapperHeader {
			idx := strings.IndexByte(trimmed, ']')
			if idx < 0 {
				continue
			}
			inUnclosedWrapperHeader = false
			trimmed = strings.TrimSpace(trimmed[idx+1:])
			if trimmed == "" {
				continue
			}
		}
		if inUnclosedSystemHeader {
			if strings.Contains(trimmed, "]") {
				inUnclosedSystemHeader = false
			}
			skippingSystemBlock = true
			continue
		}
		if strings.HasPrefix(trimmed, "[Mako ") {
			if isMakoPromptWrapperHeader(trimmed) {
				skippingSystemBlock = false
				idx := strings.IndexByte(trimmed, ']')
				if idx < 0 {
					inUnclosedWrapperHeader = true
					continue
				}
				trimmed = strings.TrimSpace(trimmed[idx+1:])
				if trimmed == "" {
					continue
				}
			} else {
				skippingSystemBlock = true
				if !strings.Contains(trimmed, "]") {
					inUnclosedSystemHeader = true
				}
				continue
			}
		}
		if skippingSystemBlock {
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
	line = trimOrphanEmojiJoiners(line)
	line = strings.Join(strings.Fields(line), " ")
	if !hasTitleContent(line) {
		return ""
	}
	return clipTitleRunes(line, maxCleanTitleRunes)
}

// isMakoPromptWrapperHeader reports whether a "[Mako ..." header wraps an
// actual task description or user-typed prompt (whose body lines should be
// inspected) rather than a Mako system/inter-agent/worktree notification.
func isMakoPromptWrapperHeader(line string) bool {
	for _, prefix := range []string{
		"[Mako project task",
		"[Mako task from the plugin ",
		"[Mako meta prompt ",
		"[Mako template ",
		"[Mako team ",
	} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	if rest, ok := strings.CutPrefix(line, "[Mako message "); ok {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i > 0 {
			afterNum := strings.TrimLeft(rest[i:], " ")
			if strings.HasPrefix(afterNum, "from the user") {
				return true
			}
		}
	}
	return false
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
			if rest == trimmed || rest == "" {
				return trimmed
			}
			first, _ := utf8.DecodeRuneInString(rest)
			if first == utf8.RuneError || !unicode.IsSpace(first) {
				return trimmed
			}
			s = strings.TrimSpace(rest)
		case strings.HasPrefix(trimmed, ">"):
			s = strings.TrimSpace(trimmed[1:])
		case strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "+"):
			rest := trimmed[1:]
			first, _ := utf8.DecodeRuneInString(rest)
			if first == utf8.RuneError || !unicode.IsSpace(first) {
				return trimmed
			}
			s = strings.TrimSpace(rest)
		default:
			return trimmed
		}
	}
}

func hasTitleContent(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
		if r > 0x7F && unicode.IsSymbol(r) && !isSpinner(r) {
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
		return unicode.IsSpace(ch) || ch == '\u200d' || strings.ContainsRune(".,;:-_/", ch)
	})
	if trimmed == "" {
		trimmed = strings.TrimRightFunc(string(r[:limit]), func(ch rune) bool {
			return unicode.IsSpace(ch) || ch == '\u200d'
		})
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

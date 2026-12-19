package agy

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"
)

func formatExtractedLines(lines []string, cols int) string {
	// Trim trailing whitespace and measure minimum left margin.
	trimmed := make([]string, len(lines))
	minIndent := -1
	for i, l := range lines {
		l = strings.TrimRight(l, " \t")
		trimmed[i] = l
		if l == "" {
			continue
		}
		ind := leadingSpaces(l)
		if minIndent < 0 || ind < minIndent {
			minIndent = ind
		}
	}
	if minIndent < 0 {
		return ""
	}
	if minIndent > 0 {
		for i, l := range trimmed {
			if len(l) >= minIndent {
				trimmed[i] = l[minIndent:]
			}
		}
	}

	// Adjust effective column width after dedenting common margin.
	effCols := cols
	if effCols > minIndent {
		effCols -= minIndent
	}

	converted := markdownQuotes(convertBoxTables(trimmed))
	out := joinWrappedLines(converted, effCols)
	out = escapeRawHTMLInLines(out)
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// markdownQuotes turns the blockquotes glamour rendered ("│ Note") back
// into Markdown ("> Note"), outside code fences, once tables are converted
// so no table row is taken for one.
func markdownQuotes(lines []string) []string {
	kinds := classifyRows(lines)
	inFence := false
	for i, l := range lines {
		if isFenceLine(l) {
			inFence = !inFence
			continue
		}
		if inFence || kinds[i] != rowQuote {
			continue
		}
		ind := leadingSpaces(l)
		depth, body := cutQuoteMarkers(l[ind:])
		lines[i] = strings.TrimRight(l[:ind]+strings.Repeat("> ", depth)+body, " ")
	}
	return lines
}

func joinWrappedLines(lines []string, cols int) []string {
	if cols <= 0 {
		cols = 80
	}
	wrapCols := effectiveWrapCols(lines, cols)

	var out []string
	inFence := false
	rawPrev := ""
	var listStack []int
	inListItem := false
	activeItemIndent := 0
	activeItemBodyCol := 0

	for _, line := range lines {
		if isFenceLine(line) {
			inFence = !inFence
			out = append(out, line)
			rawPrev = ""
			inListItem = false
			if !inFence {
				listStack = nil
			}
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		if line == "" {
			// Collapse consecutive blank lines to one.
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			rawPrev = ""
			inListItem = false
			continue
		}

		ind := leadingSpaces(line)
		trimmed := strings.TrimSpace(line)

		if marker, body, rawMarkerW, ok := parseListItem(trimmed); ok {
			for len(listStack) > 0 && listStack[len(listStack)-1] > ind {
				listStack = listStack[:len(listStack)-1]
			}
			if len(listStack) == 0 || listStack[len(listStack)-1] < ind {
				listStack = append(listStack, ind)
			}
			level := len(listStack) - 1
			out = append(out, strings.Repeat("  ", level)+marker+body)
			rawPrev = line
			inListItem = true
			activeItemIndent = ind
			activeItemBodyCol = ind + rawMarkerW
			continue
		}

		// Hanging-indent continuation of the current list item (including 3rd+ wrapped lines).
		if inListItem && len(out) > 0 && rawPrev != "" &&
			!startsMarkdownBlock(trimmed) &&
			ind >= activeItemIndent+2 && ind <= activeItemBodyCol+2 &&
			!endsWithBlockColon(strings.TrimSpace(rawPrev)) {
			sep := joinSeparator(rawPrev, line, wrapCols)
			out[len(out)-1] += sep + trimmed
			rawPrev = line
			continue
		}

		inListItem = false
		if ind == 0 {
			listStack = nil
		}

		if len(out) > 0 && rawPrev != "" && shouldJoinWrap(rawPrev, line, wrapCols) {
			sep := joinSeparator(rawPrev, line, wrapCols)
			out[len(out)-1] += sep + trimmed
			rawPrev = line
			continue
		}
		out = append(out, line)
		rawPrev = line
	}
	return out
}

func effectiveWrapCols(lines []string, cols int) int {
	maxW := 0
	inFence := false
	for _, line := range lines {
		if isFenceLine(line) {
			inFence = !inFence
			continue
		}
		if inFence || isBoxLine(line) || isHorizontalRule(line) {
			continue
		}
		if w := displayWidth(line); w > maxW {
			maxW = w
		}
	}
	// If agy wraps prose to a narrower column width than the terminal composer
	// box (e.g. 80/100 cols inside a 140-col pane), adapt to the observed width
	// while never shrinking below 56 so short lines (like "Status: OK") stay intact.
	if maxW >= 56 && maxW < cols-8 {
		return maxW + 2
	}
	return cols
}

func endsWithBlockColon(trimmed string) bool {
	return strings.HasSuffix(trimmed, ":") && !strings.HasSuffix(trimmed, "://")
}

func shouldJoinWrap(prev, curr string, cols int) bool {
	if prev == "" || curr == "" {
		return false
	}
	pt := strings.TrimSpace(prev)
	ct := strings.TrimSpace(curr)
	if pt == "" || ct == "" {
		return false
	}
	// Never join when curr starts a new markdown block.
	if startsMarkdownBlock(ct) {
		return false
	}
	// Never join onto headings, tables, fences, rules, box borders, or lines ending in ':'.
	if strings.HasPrefix(pt, "#") || strings.HasPrefix(pt, "|") ||
		isFenceLine(pt) || isMarkdownRule(pt) || isBoxLine(pt) || endsWithBlockColon(pt) {
		return false
	}

	prevIndent := leadingSpaces(prev)
	currIndent := leadingSpaces(curr)
	if currIndent != prevIndent {
		// Allow wrapped continuation of a bullet or numbered list item.
		if _, _, rawW, ok := parseListItem(pt); !(ok && currIndent >= prevIndent+2 && currIndent <= prevIndent+rawW+2) {
			return false
		}
	}

	prevW := displayWidth(prev)
	firstW := firstWordWidth(ct)
	minWrapW := max(36, cols/2)
	return prevW >= minWrapW && prevW+1+firstW >= cols-10
}

// joinSeparator returns "" when prev and curr were split mid-token or at
// intra-token punctuation (e.g. "README.m"+"d", "README"+".md", "agent-cli."+"sock",
// "app-"+"server", "--"+"plugin-dir", ", /"+"live"), and " " for normal word wraps.
func joinSeparator(prev, curr string, cols int) string {
	pt := strings.TrimSpace(prev)
	ct := strings.TrimSpace(curr)
	if pt == "" || ct == "" {
		return " "
	}

	firstCurr, _ := utf8.DecodeRuneInString(ct)
	lastPrev, lastSz := utf8.DecodeLastRuneInString(pt)
	beforeLast := rune(0)
	if len(pt) > lastSz {
		beforeLast, _ = utf8.DecodeLastRuneInString(pt[:len(pt)-lastSz])
	}

	// Unclosed/split bold markers ("**" at boundary).
	oddBold := strings.Count(pt, "**")%2 == 1
	if (strings.HasSuffix(pt, "**") && oddBold) || (strings.HasPrefix(ct, "**") && oddBold) {
		return ""
	}

	// URL scheme break ("https://", "file://", "ws://").
	if strings.HasSuffix(pt, "://") && isASCIITokenStart(firstCurr) {
		return ""
	}

	// Double-dash CLI flag break ("--" + "plugin-dir").
	if strings.HasSuffix(pt, "--") && isASCIIIdentRune(firstCurr) {
		return ""
	}

	// Hyphenated identifier/flag break ("app-" + "server", "mako-" + "<hash>").
	if lastPrev == '-' && isASCIIWordOrDot(beforeLast) && (isASCIIIdentRune(firstCurr) || firstCurr == '<') {
		return ""
	}

	// Path or route slash break ("docs/agents/" + "README.md", ", /" + "live"),
	// while keeping spaced separators like "mako-msg / mako-plugin".
	if lastPrev == '/' && (isASCIITokenStart(firstCurr) || firstCurr == '<') {
		if beforeLast != 0 && !unicode.IsSpace(beforeLast) {
			return ""
		}
		// If preceded by space (" /"), check the rune before that space:
		// punctuation/delimiters (", /live", "(/mako)") mean a leading path/route,
		// whereas a word ("mako-msg / mako-plugin") means a binary slash separator.
		trimmedBeforeSlash := strings.TrimRight(pt[:len(pt)-lastSz], " \t")
		if trimmedBeforeSlash == "" {
			return ""
		}
		pre, _ := utf8.DecodeLastRuneInString(trimmedBeforeSlash)
		if !unicode.IsLetter(pre) && !unicode.IsDigit(pre) && pre != ')' && pre != ']' && pre != '`' && pre != '*' {
			return ""
		}
	}

	// Break right before a file extension or dot-member ("README" + ".md", "hooks" + ".sock").
	if firstCurr == '.' && len(ct) > 1 {
		nextR, _ := utf8.DecodeRuneInString(ct[1:])
		if isASCIIIdentRune(nextR) && (isASCIIIdentRune(lastPrev) || lastPrev == '-' || lastPrev == '*') {
			return ""
		}
	}

	// Break right after a dot in a filename or qualified symbol
	// ("agent-cli." + "sock", "mcp_config." + "json", "pi." + "registerMcpServer",
	// "SubAgentHooks." + "IsSubAgent", "registry." + "As[T]").
	if lastPrev == '.' && isASCIIIdentRune(beforeLast) {
		if firstCurr >= 'a' && firstCurr <= 'z' {
			return ""
		}
		if firstCurr >= 'A' && firstCurr <= 'Z' && looksLikeCodeSymbol(firstToken(ct)) {
			return ""
		}
	}

	// Hard-wrapped long path/URL/token split mid-word at the right margin
	// (e.g. "/Users/.../README.m" + "d", "/Users/.../READM" + "E.md").
	if isASCIITokenContinue(lastPrev) && isASCIITokenStart(firstCurr) {
		lastTok := lastToken(pt)
		firstTok := firstToken(ct)
		isPathOrLong := strings.ContainsRune(lastTok, '/') || displayWidth(lastTok) >= 32
		if isPathOrLong {
			if oddBold {
				return ""
			}
			if displayWidth(prev) >= cols-5 && isLikelyMidTokenContinuation(lastTok, firstTok) {
				return ""
			}
		}
	}

	return " "
}

func isASCIIIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func isASCIIWordOrDot(r rune) bool {
	return isASCIIIdentRune(r) || r == '.'
}

func isASCIITokenStart(r rune) bool {
	return isASCIIIdentRune(r) || r == '.' || r == '/' || r == '-' || r == '~'
}

func isASCIITokenContinue(r rune) bool {
	return isASCIIIdentRune(r) || r == '.' || r == '/' || r == '-' || r == ':'
}

func lastToken(s string) string {
	i := strings.LastIndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return s
	}
	return s[i+1:]
}

func firstToken(s string) string {
	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return s
	}
	return s[:i]
}

// looksLikeCodeSymbol reports whether an uppercase-initial token looks like a
// Go/JS/TS symbol (CamelCase, dotted, callable, generic, or snake_case) rather
// than a normal capitalized English sentence starter like "The" or "Next".
func looksLikeCodeSymbol(tok string) bool {
	tok = strings.TrimRight(tok, ".,;:!?)]}*`")
	if len(tok) < 2 {
		return false
	}
	hasLower := false
	for i, r := range tok {
		if i > 0 && r >= 'A' && r <= 'Z' && hasLower {
			return true // CamelCase (e.g. IsSubAgent)
		}
		if r >= 'a' && r <= 'z' {
			hasLower = true
		}
		if r == '(' || r == '[' || r == '_' || r == '.' {
			return true
		}
	}
	return false
}

// isLikelyMidTokenContinuation distinguishes a hard-split path/URL fragment
// (".../README.m" + "d", ".../READM" + "E.md") from a complete path followed
// by a normal word (".../README.md" + "explains").
func isLikelyMidTokenContinuation(lastTok, firstTok string) bool {
	cleanFirst := strings.TrimRight(firstTok, ",;:!?)")
	if strings.ContainsAny(cleanFirst, "./_*") {
		return true
	}
	// Very short 1-2 letter fragment (like "d" after "README.m") is a hard wrap.
	if len(cleanFirst) <= 2 && isAllASCIIAlphaNum(cleanFirst) {
		return true
	}
	// If the path's final segment has an incomplete 1-char extension (".m") or
	// ends in uppercase letters continued by uppercase ("READM" + "E").
	base := lastTok
	if slash := strings.LastIndexByte(base, '/'); slash >= 0 {
		base = base[slash+1:]
	}
	if dot := strings.LastIndexByte(base, '.'); dot >= 0 && len(base)-dot-1 == 1 {
		return true
	}
	return false
}

func isAllASCIIAlphaNum(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// escapeRawHTMLInLines escapes tag-like placeholders (e.g. <hash>, <id>,
// <task-notification>) outside fenced code blocks and inline code spans so
// Goldmark renders them verbatim instead of stripping them as raw HTML tags.
func escapeRawHTMLInLines(lines []string) []string {
	inFence := false
	for i, line := range lines {
		if isFenceLine(line) {
			inFence = !inFence
			continue
		}
		if inFence || !strings.ContainsRune(line, '<') {
			continue
		}
		lines[i] = escapeRawHTMLOutsideCode(line)
	}
	return lines
}

func escapeRawHTMLOutsideCode(line string) string {
	var b strings.Builder
	b.Grow(len(line) + 8)
	i := 0
	for i < len(line) {
		if line[i] == '`' {
			// Copy inline backtick code span verbatim.
			ticks := 0
			for i+ticks < len(line) && line[i+ticks] == '`' {
				ticks++
			}
			delim := line[i : i+ticks]
			if end := strings.Index(line[i+ticks:], delim); end >= 0 {
				next := i + ticks + end + ticks
				b.WriteString(line[i:next])
				i = next
				continue
			}
			b.WriteString(delim)
			i += ticks
			continue
		}
		if line[i] == '<' && (i == 0 || line[i-1] != '\\') {
			if loc := rawHTMLTagRe.FindStringIndex(line[i:]); loc != nil && loc[0] == 0 {
				b.WriteByte('\\')
				b.WriteString(line[i : i+loc[1]])
				i += loc[1]
				continue
			}
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String()
}

func startsMarkdownBlock(trimmed string) bool {
	if strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "> ") || trimmed == ">" ||
		strings.HasPrefix(trimmed, "|") ||
		isFenceLine(trimmed) || isMarkdownRule(trimmed) || isListItem(trimmed) || isBoxLine(trimmed) {
		return true
	}
	return false
}

// unicodeBulletPrefixes are bullet glyphs rendered by agy's TUI for markdown
// unordered list items, normalized back to "- " for Goldmark rendering.
var unicodeBulletPrefixes = []string{"• ", "◦ ", "▪ ", "▫ ", "‣ ", "∙ ", "▸ ", "· "}

// parseListItem parses a markdown or agy TUI-rendered list item line.
// It returns the normalized markdown marker ("- " for unicode bullets, or the
// original ASCII marker), the item body, the original marker's display width,
// and whether the line is a list item.
func parseListItem(trimmed string) (marker, body string, rawMarkerWidth int, ok bool) {
	for _, p := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(trimmed, p) {
			return p, trimmed[len(p):], 2, true
		}
	}
	for _, p := range unicodeBulletPrefixes {
		if strings.HasPrefix(trimmed, p) {
			return "- ", trimmed[len(p):], displayWidth(p), true
		}
	}
	if m := numberedListRe.FindStringSubmatch(trimmed); m != nil {
		return m[1], m[2], displayWidth(m[1]), true
	}
	return "", "", 0, false
}

func isListItem(trimmed string) bool {
	_, _, _, ok := parseListItem(trimmed)
	return ok
}

func isMarkdownRule(trimmed string) bool {
	if isHorizontalRule(trimmed) {
		return true
	}
	if len(trimmed) < 3 {
		return false
	}
	first := rune(trimmed[0])
	if first != '-' && first != '*' && first != '_' {
		return false
	}
	count := 0
	for _, r := range trimmed {
		if r == first {
			count++
		} else if r != ' ' {
			return false
		}
	}
	return count >= 3
}

func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeDisplayWidth(r)
	}
	return w
}

func runeDisplayWidth(r rune) int {
	if r < 0x20 || r == 0x7f || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

func firstWordWidth(s string) int {
	w := 0
	for _, r := range s {
		if unicode.IsSpace(r) {
			break
		}
		w += runeDisplayWidth(r)
	}
	return w
}

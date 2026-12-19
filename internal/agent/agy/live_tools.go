package agy

import (
	"strings"
)

func isToolHeader(line string) bool {
	if leadingSpaces(line) > 1 {
		// Indented lines are usually markdown content unless explicitly marked
		// as an agy collapsible tool call.
		return strings.Contains(line, "(ctrl+o to expand)") && startsWithToolGlyph(strings.TrimSpace(line))
	}
	return startsWithToolGlyph(strings.TrimSpace(line))
}

func startsWithToolGlyph(trimmed string) bool {
	for _, prefix := range []string{"● ", "○ ", "✓ ", "✔ ", "✗ ", "✘ ", "◆ ", "∴ "} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func isToolDetail(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "⎿")
}

func isBoxStart(line string) bool {
	t := strings.TrimSpace(line)
	// Exclude rendered markdown tables (e.g. "┌──┬──┐" / "╭──┬──╮"), which
	// include column tee junctions ('┬') and belong to assistant prose.
	return (strings.HasPrefix(t, "╭") || strings.HasPrefix(t, "┌")) &&
		strings.ContainsRune(t, '─') && !strings.ContainsRune(t, '┬')
}

func isBoxEnd(line string) bool {
	t := strings.TrimSpace(line)
	return (strings.HasPrefix(t, "╰") || strings.HasPrefix(t, "└")) && strings.ContainsRune(t, '─')
}

func isBoxLine(line string) bool {
	t := strings.TrimSpace(line)
	for _, prefix := range []string{"│", "┃", "├", "╭", "┌", "╰", "└"} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

// rowKind is what a line of a reply is a row of: a blockquote, a box, a
// table, or none of them.
type rowKind uint8

const (
	rowOther rowKind = iota
	rowQuote
	rowBox
	rowTable
)

// classifyRows tells, in one pass, what each of lines is a row of. A line
// led by glamour's "│ " indent tokens is a blockquote's unless it is in a
// box or a table: bars inside the quoted text are the writer's ("│ Use │
// to separate"), so what makes a barred line a box's or a table's row is
// the structure around it, not its own bars. A box runs from its top
// border to its bottom one, a box table likewise, and one whose top (or
// bottom) is off the screen from the start (to the end) of the block, the
// lines between blank ones; a block holding a borderless table's ─┼─ rule
// is that table's.
func classifyRows(lines []string) []rowKind {
	kinds := make([]rowKind, len(lines))
	for start := 0; start < len(lines); {
		if strings.TrimSpace(lines[start]) == "" {
			start++
			continue
		}
		end := start + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "" {
			end++
		}
		classifyBlock(lines[start:end], kinds[start:end])
		start = end
	}
	return kinds
}

func classifyBlock(lines []string, kinds []rowKind) {
	for _, l := range lines {
		if _, rule := isBorderlessTableMid(l); rule {
			for k := range kinds {
				kinds[k] = rowTable
			}
			return
		}
	}
	open := rowOther // the box or table a line is in
	seg := 0         // where a structure whose top is off the screen starts
	for k, l := range lines {
		switch {
		case open != rowOther:
			kinds[k] = open
			if open == rowBox && isBoxEnd(l) || open == rowTable && isBoxTableBottom(l) {
				open, seg = rowOther, k+1
			}
		case isBoxTableTop(l):
			kinds[k], open = rowTable, rowTable
		case isBoxStart(l):
			kinds[k], open = rowBox, rowBox
		case isBoxTableMid(l) || isBoxTableBottom(l) || isBoxEnd(l):
			kind := rowTable
			if isBoxEnd(l) && !isBoxTableBottom(l) {
				kind = rowBox
			}
			for j := seg; j <= k; j++ {
				kinds[j] = kind
			}
			if isBoxTableMid(l) {
				open = rowTable
			} else {
				seg = k + 1
			}
		default:
			if depth, _ := cutQuoteMarkers(strings.TrimLeft(l, " ")); depth > 0 {
				kinds[k] = rowQuote
			}
		}
	}
}

// isReplyQuote reports whether lines[i], of kind kinds[i], is a line of a
// blockquote in a reply: inside the document margin, as agy's own "│"
// frames (an expanded thought) start at column 0.
func isReplyQuote(lines []string, kinds []rowKind, i int) bool {
	return kinds[i] == rowQuote && leadingSpaces(lines[i]) >= 2
}

// isToolBoxLine reports whether lines[i], of kind kinds[i], is a line agy
// draws off a tool step (a box's, a "├"/"└" branch): barred, and no
// blockquote's or table's of the reply.
func isToolBoxLine(lines []string, kinds []rowKind, i int) bool {
	return isBoxLine(lines[i]) && kinds[i] != rowQuote && kinds[i] != rowTable
}

// cutQuoteMarkers splits the leading glamour blockquote tokens ("│ ", one a
// level) off s, which starts at the quote, returning how many there were
// and the quoted text, right-trimmed; depth is 0 when s is no blockquote
// line.
func cutQuoteMarkers(s string) (depth int, body string) {
	for {
		after, ok := strings.CutPrefix(s, "│")
		if !ok || (after != "" && after[0] != ' ') {
			break
		}
		depth++
		s = strings.TrimPrefix(after, " ")
	}
	if depth == 0 {
		return 0, ""
	}
	return depth, strings.TrimRight(s, " ")
}

func isAnnouncementLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "┃")
}

func isExpandHint(line string) bool {
	return expandHintRe.MatchString(strings.TrimSpace(line))
}

func isThoughtHeader(line string) bool {
	return thoughtHeaderRe.MatchString(line)
}

func isInterruptedBanner(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "Interrupted ·")
}

func isQuestionEchoLine(line string) bool {
	return strings.HasPrefix(line, "? ") && strings.TrimSpace(line[2:]) != ""
}

// skipThroughLastTool scans a turn's lines and returns the index immediately
// after the final tool call / tool output / thinking block / bordered box.
// Any assistant text preceding a tool call belonged to an earlier planner step.
func skipThroughLastTool(lines []string) int {
	kinds := classifyRows(lines)
	inFence := false
	afterLast := 0
	for i := 0; i < len(lines); {
		line := lines[i]
		if isFenceLine(line) {
			inFence = !inFence
			i++
			continue
		}
		if inFence {
			i++
			continue
		}
		switch {
		case isThoughtHeader(line):
			i = consumeThoughtBlock(lines, i)
			afterLast = i
		case isToolHeader(line):
			i++
			i = consumeToolBody(lines, kinds, i)
			afterLast = i
		case isToolDetail(line):
			i = consumeDetailBlock(lines, kinds, i)
			afterLast = i
		case isQuestionEchoLine(line):
			i = consumeQuestionEcho(lines, i)
			afterLast = i
		case isBoxStart(line):
			i = consumeBox(lines, i)
			afterLast = i
		case isAnnouncementLine(line) || isTipLine(line) || isSwarmChromeLine(line) ||
			isTaskDockLine(line) || isDockOverflowLine(line) || isExpandHint(line) ||
			isTitledDivider(line) || isInterruptedBanner(line):
			i++
			afterLast = i
		default:
			i++
		}
	}
	return afterLast
}

// consumeThoughtBlock skips an agy collapsible thinking header
// ("▸ Thought for 10s, 384 tokens", "▾ Thought for ...", or "│ ▾ Thought for ...")
// along with any immediately contiguous indented CoT preview lines or "│"-framed
// expanded thought lines. Assistant prose after a blank line is preserved.
func consumeThoughtBlock(lines []string, i int) int {
	i++ // consume the Thought header itself
	for i < len(lines) {
		l := lines[i]
		if strings.TrimSpace(l) == "" {
			break
		}
		if isToolHeader(l) || isThoughtHeader(l) || isToolDetail(l) || isHorizontalRule(l) || isTitledDivider(l) {
			break
		}
		if isBoxLine(l) || leadingSpaces(l) >= 2 || isExpandHint(l) {
			i++
			continue
		}
		break
	}
	return i
}

// consumeQuestionEcho skips an AskQuestion history prompt line ("? <question>")
// and any immediately wrapped continuation lines without a blank separator.
func consumeQuestionEcho(lines []string, i int) int {
	i++
	for i < len(lines) {
		l := lines[i]
		if strings.TrimSpace(l) == "" || isToolHeader(l) || isThoughtHeader(l) ||
			isQuestionEchoLine(l) || isHorizontalRule(l) || isTitledDivider(l) || isBoxStart(l) {
			break
		}
		if leadingSpaces(l) == 0 {
			i++
			continue
		}
		break
	}
	return i
}

// consumeToolBody skips what agy hangs off a tool step's header from
// lines[i]: its "⎿" details, boxes and branches, and a single blank line
// only when attached tool output follows it. A blockquote or a table of
// the reply right below (kinds) is the reply's.
func consumeToolBody(lines []string, kinds []rowKind, i int) int {
	for i < len(lines) {
		if strings.TrimSpace(lines[i]) == "" {
			if i+1 < len(lines) {
				next := lines[i+1]
				if isToolDetail(next) || isBoxStart(next) || isToolBoxLine(lines, kinds, i+1) || isExpandHint(next) {
					i++
					continue
				}
			}
			break
		}
		switch {
		case isToolDetail(lines[i]):
			i = consumeDetailBlock(lines, kinds, i)
		case isBoxStart(lines[i]):
			i = consumeBox(lines, i)
		case isToolBoxLine(lines, kinds, i), isExpandHint(lines[i]), isHorizontalRule(lines[i]):
			i++
		default:
			return i
		}
	}
	return i
}

// consumeDetailBlock skips a tool's "⎿" detail at lines[i] and the lines
// hanging under its text; a blockquote or table of the reply right below
// (kinds) is the reply's.
func consumeDetailBlock(lines []string, kinds []rowKind, i int) int {
	i++ // consume the "⎿" line itself
	for i < len(lines) {
		l := lines[i]
		if strings.TrimSpace(l) == "" || isToolHeader(l) || isToolDetail(l) {
			break
		}
		if leadingSpaces(l) >= 4 && kinds[i] == rowOther || isToolBoxLine(lines, kinds, i) || isExpandHint(l) {
			i++
			continue
		}
		break
	}
	return i
}

func consumeBox(lines []string, i int) int {
	i++ // consume top border
	for i < len(lines) {
		end := isBoxEnd(lines[i])
		if isBoxLine(lines[i]) || end {
			i++
			if end {
				break
			}
			continue
		}
		break
	}
	return i
}

package agy

import (
	"strings"
	"unicode/utf8"
)

// convertBoxTables converts Unicode box-drawing tables rendered by agy's TUI
// (e.g. ┌──┬──┐ / │ ... │ / ├──┼──┤ / └──┴──┘ or rounded ╭──┬──╮) into GFM pipe
// tables so Goldmark/mdview renders them as structured tables instead of a
// flattened paragraph. Multi-line wrapped cells and mid-stream tables without
// a closing bottom border are handled cleanly.
func convertBoxTables(lines []string) []string {
	var out []string
	inFence := false
	for i := 0; i < len(lines); {
		line := lines[i]
		if isFenceLine(line) {
			inFence = !inFence
			out = append(out, line)
			i++
			continue
		}
		if inFence {
			out = append(out, line)
			i++
			continue
		}
		var gfm []string
		end := i
		if isBoxTableStart(lines, i) {
			end = consumeBoxTable(lines, i)
			gfm = renderBoxTableAsGFM(lines[i:end])
		} else if cols, ok := isBorderlessTableStart(lines, i); ok {
			end = consumeBorderlessTable(lines, i, cols)
			gfm = renderBorderlessTableAsGFM(lines[i:end], cols)
		}
		if len(gfm) == 0 {
			out = append(out, line)
			i++
			continue
		}
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, gfm...)
		if end < len(lines) && strings.TrimSpace(lines[end]) != "" {
			out = append(out, "")
		}
		i = end
	}
	return out
}

func isBoxTableTop(line string) bool {
	t := strings.TrimSpace(line)
	return (strings.HasPrefix(t, "┌") || strings.HasPrefix(t, "╭")) &&
		strings.ContainsRune(t, '─') && strings.ContainsRune(t, '┬')
}

func isBoxTableMid(line string) bool {
	t := strings.TrimSpace(line)
	return (strings.HasPrefix(t, "├") || strings.HasPrefix(t, "╞")) &&
		(strings.ContainsRune(t, '┼') || strings.ContainsRune(t, '╪')) &&
		(strings.ContainsRune(t, '─') || strings.ContainsRune(t, '═'))
}

func isBoxTableBottom(line string) bool {
	t := strings.TrimSpace(line)
	return (strings.HasPrefix(t, "└") || strings.HasPrefix(t, "╰")) &&
		strings.ContainsRune(t, '─') && strings.ContainsRune(t, '┴')
}

func isBoxTableDataRow(line string) bool {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "│") && !strings.HasPrefix(t, "┃") {
		return false
	}
	return strings.Count(t, "│")+strings.Count(t, "┃") >= 2
}

func isBoxTableStart(lines []string, i int) bool {
	if isBoxTableTop(lines[i]) {
		return true
	}
	// Handle a table whose top border scrolled off the top of the buffer:
	// data row(s) followed within a few lines by a ├──┼──┤ divider.
	if isBoxTableDataRow(lines[i]) {
		limit := min(len(lines), i+4)
		for j := i + 1; j < limit; j++ {
			if isBoxTableMid(lines[j]) {
				return true
			}
			if !isBoxTableDataRow(lines[j]) {
				return false
			}
		}
	}
	return false
}

func consumeBoxTable(lines []string, start int) int {
	i := start
	if isBoxTableTop(lines[i]) {
		i++
	}
	for i < len(lines) {
		switch {
		case isBoxTableBottom(lines[i]):
			return i + 1
		case isBoxTableMid(lines[i]) || isBoxTableDataRow(lines[i]):
			i++
		default:
			return i
		}
	}
	return i
}

func splitBoxTableCells(line string) []string {
	t := strings.TrimSpace(line)
	// Strip leading border glyph ("│" or "┃").
	if after, ok := strings.CutPrefix(t, "│"); ok {
		t = after
	} else if after, ok := strings.CutPrefix(t, "┃"); ok {
		t = after
	}
	// Strip trailing border glyph if present (may be missing on a mid-stream line).
	if before, ok := strings.CutSuffix(t, "│"); ok {
		t = before
	} else if before, ok := strings.CutSuffix(t, "┃"); ok {
		t = before
	}
	// Split on either "│" or "┃".
	var cells []string
	start := 0
	for idx, r := range t {
		if r == '│' || r == '┃' {
			cells = append(cells, strings.TrimSpace(t[start:idx]))
			start = idx + utf8.RuneLen(r)
		}
	}
	cells = append(cells, strings.TrimSpace(t[start:]))
	return cells
}

func isBorderlessTableMid(line string) (cols int, ok bool) {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "├") || strings.HasPrefix(t, "╞") {
		return 0, false
	}
	cross, horiz := 0, 0
	for _, r := range t {
		switch r {
		case '─', '━', '═':
			horiz++
		case '┼', '╪', '╂', '┿':
			cross++
		case ' ':
		default:
			return 0, false
		}
	}
	if cross < 1 || horiz < 3 {
		return 0, false
	}
	return cross + 1, true
}

func isBorderlessTableRow(line string, wantCols int) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	pipes := strings.Count(t, "│") + strings.Count(t, "┃")
	if pipes < 1 {
		return false
	}
	if wantCols > 0 {
		return pipes+1 == wantCols
	}
	return !strings.HasPrefix(t, "│") && !strings.HasPrefix(t, "┃")
}

func isBorderlessTableStart(lines []string, i int) (int, bool) {
	if !isBorderlessTableRow(lines[i], 0) {
		return 0, false
	}
	limit := min(len(lines), i+4)
	for j := i + 1; j < limit; j++ {
		if cols, ok := isBorderlessTableMid(lines[j]); ok {
			for k := i; k < j; k++ {
				if !isBorderlessTableRow(lines[k], cols) {
					return 0, false
				}
			}
			return cols, true
		}
		if !isBorderlessTableRow(lines[j], 0) {
			return 0, false
		}
	}
	return 0, false
}

func consumeBorderlessTable(lines []string, start, wantCols int) int {
	i := start
	for i < len(lines) {
		if cols, ok := isBorderlessTableMid(lines[i]); ok && cols == wantCols {
			i++
			continue
		}
		if isBorderlessTableRow(lines[i], wantCols) {
			i++
			continue
		}
		break
	}
	return i
}

func splitBorderlessTableCells(line string) []string {
	var cells []string
	start := 0
	for idx, r := range line {
		if r == '│' || r == '┃' {
			cells = append(cells, strings.TrimSpace(line[start:idx]))
			start = idx + utf8.RuneLen(r)
		}
	}
	cells = append(cells, strings.TrimSpace(line[start:]))
	return cells
}

func renderBorderlessTableAsGFM(block []string, wantCols int) []string {
	var items []tableRawLine
	midCount := 0
	for _, line := range block {
		if cols, ok := isBorderlessTableMid(line); ok && cols == wantCols {
			midCount++
			items = append(items, tableRawLine{isMid: true})
			continue
		}
		if isBorderlessTableRow(line, wantCols) {
			items = append(items, tableRawLine{cells: splitBorderlessTableCells(line)})
		}
	}
	if wantCols < 2 || midCount == 0 || len(items) == 0 {
		return nil
	}
	return formatTableItemsAsGFM(items, wantCols, midCount)
}

func renderBoxTableAsGFM(block []string) []string {
	var items []tableRawLine
	midCount := 0
	numCols := 0
	for _, line := range block {
		switch {
		case isBoxTableTop(line) || isBoxTableBottom(line):
			continue
		case isBoxTableMid(line):
			midCount++
			items = append(items, tableRawLine{isMid: true})
		case isBoxTableDataRow(line):
			cells := splitBoxTableCells(line)
			if len(cells) > numCols {
				numCols = len(cells)
			}
			items = append(items, tableRawLine{cells: cells})
		}
	}
	if numCols < 2 || len(items) == 0 {
		return nil
	}
	return formatTableItemsAsGFM(items, numCols, midCount)
}

type tableRawLine struct {
	isMid bool
	cells []string
}

func formatTableItemsAsGFM(items []tableRawLine, numCols, midCount int) []string {

	// Partition lines into header group (before first mid border) and body groups.
	var headerLines [][]string
	var bodyGroups [][][]string
	seenFirstMid := false
	var curGroup [][]string

	flushGroup := func() {
		if len(curGroup) > 0 {
			bodyGroups = append(bodyGroups, curGroup)
			curGroup = nil
		}
	}

	for _, it := range items {
		if it.isMid {
			if !seenFirstMid {
				seenFirstMid = true
			} else {
				flushGroup()
			}
			continue
		}
		if !seenFirstMid {
			headerLines = append(headerLines, it.cells)
			continue
		}
		if midCount >= 2 {
			// Explicit row dividers between body rows: merge all lines within each divider band.
			curGroup = append(curGroup, it.cells)
		} else {
			// Compact table (only header divider): start a new row unless col 0 is
			// empty and another column continues a wrapped cell of the previous row.
			if len(curGroup) > 0 && len(it.cells) > 0 && it.cells[0] == "" && hasNonEmptyCell(it.cells[1:]) {
				curGroup = append(curGroup, it.cells)
			} else {
				flushGroup()
				curGroup = append(curGroup, it.cells)
			}
		}
	}
	flushGroup()

	if len(headerLines) == 0 {
		return nil
	}

	mergeRow := func(rows [][]string) []string {
		merged := make([]string, numCols)
		for col := range numCols {
			var parts []string
			for _, r := range rows {
				if col < len(r) && r[col] != "" {
					parts = append(parts, r[col])
				}
			}
			merged[col] = escapeTableCell(joinTableCellParts(parts))
		}
		return merged
	}

	formatRow := func(cells []string) string {
		return "| " + strings.Join(cells, " | ") + " |"
	}

	sepCells := make([]string, numCols)
	for i := range sepCells {
		sepCells[i] = "---"
	}

	out := make([]string, 0, 2+len(bodyGroups))
	out = append(out, formatRow(mergeRow(headerLines)))
	out = append(out, formatRow(sepCells))
	for _, g := range bodyGroups {
		out = append(out, formatRow(mergeRow(g)))
	}
	return out
}

func hasNonEmptyCell(cells []string) bool {
	for _, c := range cells {
		if c != "" {
			return true
		}
	}
	return false
}

func joinTableCellParts(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	var res strings.Builder
	res.WriteString(parts[0])
	for i := 1; i < len(parts); i++ {
		prev := parts[i-1]
		curr := parts[i]
		// Inside narrow table cells, column width is bounded by the cell itself.
		cellCols := max(displayWidth(prev), 12)
		sep := joinSeparator(prev, curr, cellCols)
		res.WriteString(sep + curr)
	}
	return res.String()
}

func escapeTableCell(s string) string {
	if !strings.ContainsRune(s, '|') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		if s[i] == '|' && (i == 0 || s[i-1] != '\\') {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

package gui

import (
	"math"
	"strconv"
	"strings"
	"unicode"
)

// A command's output often holds a table it never drew: lines of one form,
// each naming the same fields in the same order ("Footprint: 1.2 GB
// gfx=708M pid=[1]"), or columns laid out under each other, which a header
// line may name ("PID  CPU  RSS"). Lines that only have as many words, as
// code often does, are no table.
// outTable finds the longest run of such lines, so the chat can draw them
// as the table they are and say which number rose most down it.

// outTable is a run of an output's lines read as a table.
type outTable struct {
	Start, End int // the output's lines [Start, End) the table is read from, its header among them
	Columns    []string
	Rows       [][]string
	Rise       int    // the column whose numbers rose most from first row to last; -1 for none
	RiseBy     string // by how much, as "+612.3M"
}

// Tables are only of so many lines and fields: fewer is not a table, and
// more is a line of prose that happens to repeat.
const (
	tableMinRows   = 3
	tableMinFields = 3
	tableMaxFields = 24
)

// outField is a field of a line: what it is named, "" for one that is
// not, and its value.
type outField struct{ Name, Value string }

// lineFields reads a line's fields, split at its spaces: "key=value" is a
// field named key; "Key:" names the words after it up to the next field
// that is named; any other word is a field of its own.
func lineFields(line string) []outField {
	var out []outField
	named := false // the last field takes the words that follow it
	for _, w := range strings.Fields(line) {
		if k, v, ok := strings.Cut(w, "="); ok && fieldName(k) {
			out = append(out, outField{k, v})
			named = false
			continue
		}
		if k, ok := strings.CutSuffix(w, ":"); ok && fieldName(k) {
			out = append(out, outField{Name: k})
			named = true
			continue
		}
		if named {
			f := &out[len(out)-1]
			f.Value = strings.TrimSpace(f.Value + " " + w)
			continue
		}
		out = append(out, outField{Value: w})
	}
	return out
}

// fieldName reports whether s names a field: a word of letters, digits
// and _ . -, begun with a letter.
func fieldName(s string) bool {
	if s == "" || !unicode.IsLetter(rune(s[0])) {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_.-", r) {
			return false
		}
	}
	return true
}

// shape is what lines of one table share: their fields' names in order.
func shape(fields []outField) string {
	var b strings.Builder
	for _, f := range fields {
		b.WriteString(f.Name)
		b.WriteByte(0)
	}
	return b.String()
}

func anyNamed(fields []outField) bool {
	for _, f := range fields {
		if f.Name != "" {
			return true
		}
	}
	return false
}

// findTable finds the longest run of lines that read as one table; ok is
// false when there is none.
func findTable(lines []string) (outTable, bool) {
	fields := make([][]outField, len(lines))
	for i, l := range lines {
		fields[i] = lineFields(l)
	}
	bestStart, bestEnd := 0, 0
	for i := 0; i < len(lines); {
		n := len(fields[i])
		if n < tableMinFields || n > tableMaxFields {
			i++
			continue
		}
		s := shape(fields[i])
		// Columns no line names are a table only laid out as one.
		laidOut := !anyNamed(fields[i])
		j := i + 1
		for j < len(lines) && len(fields[j]) == n && shape(fields[j]) == s && (!laidOut || aligned(lines[i], lines[j])) {
			j++
		}
		if j-i >= tableMinRows && j-i > bestEnd-bestStart {
			bestStart, bestEnd = i, j
		}
		i = j
	}
	if bestEnd-bestStart < tableMinRows {
		return outTable{}, false
	}
	t := outTable{Start: bestStart, End: bestEnd, Rise: -1}
	// A header of as many words, none a number, has the shape of the rows
	// under it when no line names its fields.
	if !anyNamed(fields[bestStart]) && header(fields[bestStart]) && bestEnd-bestStart > tableMinRows {
		bestStart++
	}
	first := fields[bestStart]
	t.Columns = make([]string, len(first))
	for c, f := range first {
		t.Columns[c] = f.Name
		if f.Name == "" {
			t.Columns[c] = "$" + strconv.Itoa(c+1)
		}
	}
	// Columns no line names may be named by the line over them: a header
	// of as many words, none a number.
	if !anyNamed(first) && bestStart > 0 {
		if head := fields[bestStart-1]; len(head) == len(first) && !anyNamed(head) && header(head) && aligned(lines[bestStart], lines[bestStart-1]) {
			for c, f := range head {
				t.Columns[c] = f.Value
			}
			t.Start = bestStart - 1
		}
	}
	for _, row := range fields[bestStart:bestEnd] {
		vals := make([]string, len(row))
		for c, f := range row {
			vals[c] = f.Value
		}
		t.Rows = append(t.Rows, vals)
	}
	t.Rise, t.RiseBy = rise(t.Rows)
	return t, true
}

// aligned reports whether lines a and b, of as many words, lay them out as
// a table's columns: split at tabs alike, or each word of b beginning or
// ending where a's word of the column does, as text left or right aligned
// does. Tabs that indent a line split nothing.
func aligned(a, b string) bool {
	ta, tb := strings.Count(strings.TrimSpace(a), "\t"), strings.Count(strings.TrimSpace(b), "\t")
	if ta > 0 || tb > 0 {
		return ta >= tableMinFields-1 && ta == tb
	}
	wa, wb := wordSpans(a), wordSpans(b)
	if len(wa) != len(wb) {
		return false
	}
	for c := range wa {
		if wa[c][0] != wb[c][0] && wa[c][1] != wb[c][1] {
			return false
		}
	}
	return true
}

// wordSpans are where line's words begin and end, in runes.
func wordSpans(line string) [][2]int {
	var out [][2]int
	start, i := -1, 0
	for _, r := range line {
		switch space := unicode.IsSpace(r); {
		case !space && start < 0:
			start = i
		case space && start >= 0:
			out = append(out, [2]int{start, i})
			start = -1
		}
		i++
	}
	if start >= 0 {
		out = append(out, [2]int{start, i})
	}
	return out
}

// header reports whether fields read as a table's header: no word of it
// holds a digit.
func header(fields []outField) bool {
	for _, f := range fields {
		if strings.ContainsFunc(f.Value, unicode.IsDigit) {
			return false
		}
	}
	return true
}

// quantity is a number as an output writes it, with its unit: "412.3 MB",
// "96.0M", "62.4%", "48213".
type quantity struct {
	Value  float64 // in the unit's base: bytes for a size
	Unit   string  // as written, "" for none
	Scale  float64 // what one of Unit is in the base
	Digits int     // decimals written
}

// unitScales are the size units outputs write, in bytes.
var unitScales = map[string]float64{
	"": 1, "%": 1, "B": 1,
	"K": 1 << 10, "KB": 1 << 10, "KiB": 1 << 10, "k": 1 << 10,
	"M": 1 << 20, "MB": 1 << 20, "MiB": 1 << 20,
	"G": 1 << 30, "GB": 1 << 30, "GiB": 1 << 30,
	"T": 1 << 40, "TB": 1 << 40, "TiB": 1 << 40,
}

// readQuantity reads s as a quantity; ok is false for anything else.
func readQuantity(s string) (quantity, bool) {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && (s[end] >= '0' && s[end] <= '9' || s[end] == '.' || end == 0 && (s[end] == '-' || s[end] == '+')) {
		end++
	}
	num := s[:end]
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsInf(v, 0) || math.IsNaN(v) {
		return quantity{}, false
	}
	unit := strings.TrimSpace(s[end:])
	scale, ok := unitScales[unit]
	if !ok {
		return quantity{}, false
	}
	digits := 0
	if _, frac, ok := strings.Cut(num, "."); ok {
		digits = len(frac)
	}
	return quantity{Value: v * scale, Unit: unit, Scale: scale, Digits: digits}, true
}

// rise is the column whose numbers rose most, for their size, from the
// first row to the last, and by how much in the unit of the last; -1 for
// a table none of whose numbers rose by a twentieth.
func rise(rows [][]string) (int, string) {
	if len(rows) < 2 {
		return -1, ""
	}
	best, bestBy, bestText := -1, 0.05, ""
	for c := range rows[0] {
		first, ok1 := readQuantity(rows[0][c])
		last, ok2 := readQuantity(rows[len(rows)-1][c])
		if !ok1 || !ok2 || first.Value <= 0 {
			continue
		}
		numeric := true
		for _, r := range rows[1 : len(rows)-1] {
			if _, ok := readQuantity(r[c]); !ok {
				numeric = false
				break
			}
		}
		if !numeric {
			continue
		}
		by := (last.Value - first.Value) / first.Value
		if by > bestBy {
			digits := max(first.Digits, last.Digits)
			best, bestBy = c, by
			bestText = "+" + strconv.FormatFloat((last.Value-first.Value)/last.Scale, 'f', digits, 64) + last.Unit
		}
	}
	return best, bestText
}

package acp

import (
	"fmt"
	"strings"

	"github.com/sergi/go-diff/diffmatchpatch"
)

const maxDiffBytes = 16 << 10

// FormatDiff formats an ACP ToolCallContentDiff (path, oldText, newText) as a
// readable unified diff snippet bounded to maxDiffBytes.
func FormatDiff(path, oldText, newText string) string {
	headerPath := strings.TrimSpace(path)
	if headerPath == "" {
		headerPath = "file"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", headerPath, headerPath)

	if oldText == newText {
		b.WriteString("(no changes)")
		return b.String()
	}

	dmp := diffmatchpatch.New()
	a, bChars, lineArray := dmp.DiffLinesToChars(oldText, newText)
	diffs := dmp.DiffMain(a, bChars, false)
	diffs = dmp.DiffCharsToLines(diffs, lineArray)

	type diffLine struct {
		op   diffmatchpatch.Operation
		text string
	}
	var lines []diffLine
	for _, d := range diffs {
		parts := strings.Split(d.Text, "\n")
		if len(parts) > 0 && parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		for _, p := range parts {
			lines = append(lines, diffLine{op: d.Type, text: p})
		}
	}

	const contextLines = 2
	keep := make([]bool, len(lines))
	for i, l := range lines {
		if l.op == diffmatchpatch.DiffEqual {
			continue
		}
		lo := max(i-contextLines, 0)
		hi := min(i+contextLines, len(lines)-1)
		for j := lo; j <= hi; j++ {
			keep[j] = true
		}
	}

	prevKept := true
	for i, l := range lines {
		if !keep[i] {
			prevKept = false
			continue
		}
		if !prevKept && i > 0 {
			b.WriteString("@@ ... @@\n")
		}
		prevKept = true
		prefix := " "
		switch l.op {
		case diffmatchpatch.DiffDelete:
			prefix = "-"
		case diffmatchpatch.DiffInsert:
			prefix = "+"
		}
		if b.Len()+len(l.text)+2 > maxDiffBytes {
			b.WriteString("… (diff truncated)\n")
			break
		}
		b.WriteString(prefix)
		b.WriteString(l.text)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

package gitref

import (
	"fmt"
	"strings"

	"github.com/sergi/go-diff/diffmatchpatch"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// MaxDiffLines caps a diff's lines; the rest is left out as truncated.
const MaxDiffLines = 5000

const contextLines = 3

// TextDiff is the change from old to cur as unified diff hunks.
func TextDiff(old, cur string) []*protocol.DiffLine {
	lines, _ := Unified(old, cur)
	return lines
}

type diffLine struct {
	op       byte
	text     string
	old, cur int
}

func diffLines(src, dst string) []diffmatchpatch.Diff {
	dmp := diffmatchpatch.New()
	wSrc, wDst, warray := dmp.DiffLinesToChars(src, dst)
	diffs := dmp.DiffMain(wSrc, wDst, false)
	return dmp.DiffCharsToLines(diffs, warray)
}

// Unified cuts the line diff of two texts into hunks with context lines around
// each change, as git diff writes them.
func Unified(old, cur string) ([]*protocol.DiffLine, bool) {
	var lines []diffLine
	o, n := 1, 1
	for _, d := range diffLines(old, cur) {
		for _, t := range splitLines(d.Text) {
			switch d.Type {
			case diffmatchpatch.DiffEqual:
				lines = append(lines, diffLine{' ', t, o, n})
				o, n = o+1, n+1
			case diffmatchpatch.DiffDelete:
				lines = append(lines, diffLine{'-', t, o, 0})
				o++
			case diffmatchpatch.DiffInsert:
				lines = append(lines, diffLine{'+', t, 0, n})
				n++
			}
		}
	}
	var out []*protocol.DiffLine
	var at, oldBefore, newBefore int
	for i := 0; i < len(lines); {
		first := i
		for first < len(lines) && lines[first].op == ' ' {
			first++
		}
		if first == len(lines) {
			break
		}
		last := first
		for j := first; j < len(lines) && j-last <= 2*contextLines; j++ {
			if lines[j].op != ' ' {
				last = j
			}
		}
		start, end := max(first-contextLines, i), min(last+contextLines+1, len(lines))
		for _, l := range lines[at:start] {
			if l.op != '+' {
				oldBefore = l.old
			}
			if l.op != '-' {
				newBefore = l.cur
			}
		}
		at = start
		out = append(out, hunkHeader(lines[start:end], oldBefore, newBefore))
		for _, l := range lines[start:end] {
			out = append(out, &protocol.DiffLine{Op: string(l.op), Text: l.text, Old: int64(l.old), New: int64(l.cur)})
		}
		if len(out) > MaxDiffLines {
			return out[:MaxDiffLines], true
		}
		i = end
	}
	return out, false
}

func hunkHeader(hunk []diffLine, oldStart, newStart int) *protocol.DiffLine {
	var oldN, newN int
	for _, l := range hunk {
		if l.op != '+' {
			oldN++
		}
		if l.op != '-' {
			newN++
		}
	}
	if oldN > 0 {
		oldStart++
	}
	if newN > 0 {
		newStart++
	}
	return &protocol.DiffLine{Op: "@", Text: fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, oldN, newStart, newN)}
}

// CountLineChanges returns the number of lines added and removed between old and cur.
func CountLineChanges(old, cur string) (added, removed int) {
	for _, d := range diffLines(old, cur) {
		switch d.Type {
		case diffmatchpatch.DiffInsert:
			added += lineCount(d.Text)
		case diffmatchpatch.DiffDelete:
			removed += lineCount(d.Text)
		}
	}
	return added, removed
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// SplitLines splits text at its line breaks, without them.
func SplitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return []string{""}
	}
	return strings.Split(s, "\n")
}

func splitLines(s string) []string { return SplitLines(s) }

package gitref

import (
	"fmt"
	"iter"
	"slices"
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

// diffLine is a line of a diff, its text with the line break it ends in.
type diffLine struct {
	op       byte
	text     string
	old, cur int
}

// proto is l as a message holds it, what is not UTF-8 of it replaced: it is to
// be shown, and what it changes is taken from the texts themselves.
func (l diffLine) proto() *protocol.DiffLine {
	return &protocol.DiffLine{Op: string(l.op), Text: ValidText(strings.TrimSuffix(l.text, "\n")), Old: int64(l.old), New: int64(l.cur)}
}

func diffLines(src, dst string) []diffmatchpatch.Diff {
	dmp := diffmatchpatch.New()
	wSrc, wDst, warray := dmp.DiffLinesToChars(src, dst)
	diffs := dmp.DiffMain(wSrc, wDst, false)
	return dmp.DiffCharsToLines(diffs, warray)
}

// numberedLines is the line diff of two texts, every line of both in order.
func numberedLines(old, cur string) []diffLine {
	var lines []diffLine
	o, n := 1, 1
	for _, d := range diffLines(old, cur) {
		for t := range strings.Lines(d.Text) {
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
	return lines
}

// hunks yields where each hunk of lines starts and ends: its changes, with
// context lines around each.
func hunks(lines []diffLine) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		for i := 0; i < len(lines); {
			first := i
			for first < len(lines) && lines[first].op == ' ' {
				first++
			}
			if first == len(lines) {
				return
			}
			last := first
			for j := first; j < len(lines) && j-last <= 2*contextLines; j++ {
				if lines[j].op != ' ' {
					last = j
				}
			}
			start, end := max(first-contextLines, i), min(last+contextLines+1, len(lines))
			if !yield(start, end) {
				return
			}
			i = end
		}
	}
}

// Unified cuts the line diff of two texts into hunks with context lines around
// each change, as git diff writes them.
func Unified(old, cur string) ([]*protocol.DiffLine, bool) {
	lines := numberedLines(old, cur)
	var out []*protocol.DiffLine
	var at, oldBefore, newBefore int
	for start, end := range hunks(lines) {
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
			out = append(out, l.proto())
		}
		if len(out) > MaxDiffLines {
			return out[:MaxDiffLines], true
		}
	}
	return out, false
}

// RevertHunk is cur with one hunk of its changes since old undone: hunk's
// lines, as Unified gives them after their header. It reports false when the
// changes have no such hunk, whole: the texts are not those it was read from,
// or it was cut short with its diff.
func RevertHunk(old, cur string, hunk []*protocol.DiffLine) (string, bool) {
	lines := numberedLines(old, cur)
	for start, end := range hunks(lines) {
		if !slices.EqualFunc(lines[start:end], hunk, func(l diffLine, h *protocol.DiffLine) bool {
			return protocol.Same(l.proto(), h)
		}) {
			continue
		}
		var b strings.Builder
		for i, l := range lines {
			gone := byte('-') // from what old has to what cur has
			if start <= i && i < end {
				gone = '+'
			}
			if l.op != gone {
				b.WriteString(l.text)
			}
		}
		return b.String(), true
	}
	return "", false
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

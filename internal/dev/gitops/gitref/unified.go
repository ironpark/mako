package gitref

import (
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ParseUnifiedDiff reads a unified diff of many files, as git diff writes
// it, into each file's diff in the order it gives them, a file by its new
// path, a deleted file by its old. What comes before the first diff --git
// line, as git show's commit, is left out; with none, a diff of one file
// begins at its --- header or its first hunk, as diff -u writes it, named
// by its +++ header if it has one.
func ParseUnifiedDiff(text string) []*protocol.Diff {
	var out []*protocol.Diff
	var cur *protocol.Diff
	var oldN, newN int64
	inHunk := false
	for line := range strings.Lines(ValidText(text)) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if cur == nil && len(out) == 0 && (strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "@@")) {
			cur = &protocol.Diff{} // diff -u's, with no diff --git line
			out = append(out, cur)
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			cur = &protocol.Diff{Path: gitPath(line)}
			out = append(out, cur)
			inHunk = false
			continue
		case cur == nil:
			continue
		case strings.HasPrefix(line, "@@"):
			oldN, newN = hunkStart(line)
			inHunk = true
			cur.Lines = append(cur.Lines, &protocol.DiffLine{Op: "@", Text: line})
			continue
		case !inHunk:
			// The headers name the path more surely than the diff --git
			// line, which a path with spaces leaves unclear.
			switch {
			case strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch"):
				cur.Binary = true
			case strings.HasPrefix(line, "+++ ") && line != "+++ /dev/null":
				// diff -u writes the file's time after a tab.
				name, _, _ := strings.Cut(strings.TrimPrefix(line, "+++ "), "\t")
				cur.Path = cmpPath(strings.TrimPrefix(name, "b/"), cur.Path)
			case strings.HasPrefix(line, "rename to "):
				cur.Path = cmpPath(strings.TrimPrefix(line, "rename to "), cur.Path)
			}
			continue
		}
		if len(cur.Lines) >= MaxDiffLines {
			cur.Truncated = true
			continue
		}
		op, body := " ", line
		if line != "" {
			op, body = line[:1], line[1:]
		}
		switch op {
		case "+":
			cur.Lines = append(cur.Lines, &protocol.DiffLine{Op: "+", Text: body, New: newN})
			newN++
		case "-":
			cur.Lines = append(cur.Lines, &protocol.DiffLine{Op: "-", Text: body, Old: oldN})
			oldN++
		case " ":
			cur.Lines = append(cur.Lines, &protocol.DiffLine{Op: " ", Text: body, Old: oldN, New: newN})
			oldN, newN = oldN+1, newN+1
		case `\`: // no newline at the end of the file
		default:
			inHunk = false
		}
	}
	// A line before the first file's that only looked like a header.
	return slices.DeleteFunc(out, func(d *protocol.Diff) bool {
		return d.GetPath() == "" && len(d.GetLines()) == 0 && !d.GetBinary()
	})
}

func cmpPath(path, was string) string {
	if path == "" {
		return was
	}
	return path
}

// gitPath is the path a diff --git line names on its new side.
func gitPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	if i := strings.LastIndex(rest, " b/"); i >= 0 {
		return rest[i+3:]
	}
	return strings.TrimPrefix(rest, "a/")
}

// hunkStart is where a hunk starts on each side, from its @@ line.
func hunkStart(line string) (old, cur int64) {
	f := strings.Fields(line)
	if len(f) < 3 {
		return 0, 0
	}
	num := func(s string) int64 {
		s, _, _ = strings.Cut(s[1:], ",")
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	return num(f[1]), num(f[2])
}

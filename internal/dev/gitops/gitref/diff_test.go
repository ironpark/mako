package gitref

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// hunksOf are a diff's hunks, each the lines after its header.
func hunksOf(lines []*protocol.DiffLine) [][]*protocol.DiffLine {
	var out [][]*protocol.DiffLine
	for _, l := range lines {
		if l.GetOp() == "@" {
			out = append(out, nil)
			continue
		}
		out[len(out)-1] = append(out[len(out)-1], l)
	}
	return out
}

// Undoing a hunk of a diff, read again each time as the window does, comes to
// the old text to the byte; and part of a hunk is none.
func FuzzRevertHunk(f *testing.F) {
	f.Add("a\nb\nc\n", "a\nB\nc\n")
	f.Add("1\n2\n3\n4\n5\n6\n7\n8\n9\n", "0\n1\n2\n3\n4\n5\n6\n7\n8\n9")
	f.Add("a", "a\n")
	f.Add("", "x\r\ny")
	f.Add("x\n\n\n", "")
	f.Add("\xc7\xd1\n", "\xb1\xdb\n")
	f.Fuzz(func(t *testing.T, old, cur string) {
		text := cur
		for rounds := len(old) + len(cur); ; rounds-- {
			lines, truncated := Unified(old, text)
			if truncated {
				t.Skip()
			}
			hunks := hunksOf(lines)
			if len(hunks) == 0 {
				break
			}
			if rounds < 0 {
				t.Fatalf("undoing the hunks of %q to %q has no end", old, cur)
			}
			hunk := hunks[len(hunks)/2]
			if _, ok := RevertHunk(old, text, hunk[:len(hunk)-1]); ok {
				t.Fatalf("part of a hunk of %q to %q was undone", old, text)
			}
			next, ok := RevertHunk(old, text, hunk)
			if !ok {
				t.Fatalf("a hunk of %q to %q is not found", old, text)
			}
			text = next
		}
		if text != old {
			t.Fatalf("%q to %q, undone: %q", old, cur, text)
		}
	})
}

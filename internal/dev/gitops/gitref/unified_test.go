package gitref

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func summary(files []*protocol.Diff) string {
	var b strings.Builder
	for _, d := range files {
		fmt.Fprintf(&b, "[%s bin=%v", d.GetPath(), d.GetBinary())
		for _, l := range d.GetLines() {
			fmt.Fprintf(&b, " %s%d/%d", l.GetOp(), l.GetOld(), l.GetNew())
		}
		b.WriteString("]")
	}
	return b.String()
}

// A unified diff reads as each file's lines, numbered from its hunks: git's
// of many files, a commit's after its message, and diff -u's of one with no
// diff --git line.
func TestAUnifiedDiffReadsAsItsFiles(t *testing.T) {
	cases := []struct{ name, text, want string }{
		{"git, two files and a rename", "diff --git a/a.go b/a.go\nindex 1..2 100644\n--- a/a.go\n+++ b/a.go\n@@ -3,2 +3,2 @@ func a()\n x\n-y\n+z\ndiff --git a/old.go b/new.go\nrename from old.go\nrename to new.go\n",
			"[a.go bin=false @0/0  3/3 -4/0 +0/4][new.go bin=false]"},
		{"a commit, its message aside", "commit abc\n\n    --- not a header\n\ndiff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n",
			"[x bin=false @0/0 -1/0 +0/1]"},
		{"diff -u of one file", "--- a.txt\t2026-01-01\n+++ b.txt\t2026-01-02\n@@ -1,2 +1,2 @@\n a\n-b\n+c\n",
			"[b.txt bin=false @0/0  1/1 -2/0 +0/2]"},
		{"a hunk alone", "@@ -10 +10 @@\n-x\n+y\n\\ No newline at end of file\n", "[ bin=false @0/0 -10/0 +0/10]"},
		{"binary", "diff --git a/p.png b/p.png\nBinary files a/p.png and b/p.png differ\n", "[p.png bin=true]"},
		{"a deleted file", "diff --git a/gone.go b/gone.go\ndeleted file mode 100644\n--- a/gone.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n", "[gone.go bin=false @0/0 -1/0]"},
		{"no diff", "nothing changed\n", ""},
	}
	for _, c := range cases {
		if got := summary(ParseUnifiedDiff(c.text)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func FuzzParseUnifiedDiff(f *testing.F) {
	f.Add("diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1,2 +1,2 @@\n a\n-b\n+c\n")
	f.Add("--- x\n+++ y\n@@ -0,0 +1 @@\n+z\n")
	f.Add("@@ -a,b +c @@\n\\\n")
	f.Fuzz(func(t *testing.T, text string) {
		for _, d := range ParseUnifiedDiff(text) {
			if len(d.GetLines()) > MaxDiffLines {
				t.Fatalf("%d lines kept, over %d", len(d.GetLines()), MaxDiffLines)
			}
			if d.GetPath() == "" && len(d.GetLines()) == 0 && !d.GetBinary() {
				t.Fatal("an empty diff kept")
			}
		}
	})
}

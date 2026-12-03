package termview

import (
	"fmt"
	"strings"
	"testing"
)

func TestFindGoesThroughATerminalsScrollback(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s", link, 40, 6, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	// Twenty lines, three with the needle, most long scrolled out of view.
	var out strings.Builder
	for i := range 20 {
		if i == 2 || i == 9 || i == 17 {
			fmt.Fprintf(&out, "line %d needle\r\n", i)
		} else {
			fmt.Fprintf(&out, "line %d\r\n", i)
		}
	}
	link.output(t, out.String())
	waitFor(t, func() bool { _, n := conn.Find("needle", false); return n == 3 })
	seen := map[string]bool{}
	shown := map[string]bool{}
	for range 3 {
		at, n := conn.Find("needle", false)
		if n != 3 || at < 1 || at > 3 {
			t.Fatalf("find is at %d of %d, want one of 3", at, n)
		}
		seen[conn.Selection()] = true
		// The match is scrolled into the six rows in view.
		f, err := conn.Frame()
		if err != nil {
			t.Fatal(err)
		}
		for row := range f.rows {
			var line strings.Builder
			for col := range f.cols {
				if c := f.textAt(row*f.cols + col); c != "\x00" {
					line.WriteString(c)
				}
			}
			if text := strings.TrimSpace(line.String()); strings.Contains(text, "needle") {
				shown[text] = true
			}
		}
	}
	if !shown["line 2 needle"] || !shown["line 9 needle"] {
		t.Fatalf("the lines in view as the matches were found: %v; want lines 2 and 9 among them", shown)
	}
	if !seen["needle"] || len(seen) != 1 {
		t.Fatalf("the matches selected %v, want needle each time", seen)
	}
	if _, n := conn.Find("absent", false); n != 0 {
		t.Fatalf("%d matches of words not there", n)
	}
	conn.EndFind()
	if got := conn.Selection(); got != "" {
		t.Fatalf("closing the find left %q selected", got)
	}
}

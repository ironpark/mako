package gui

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// A command written on one line reads as its statements, each on a line
// of its own with the bodies of its loops left out, and lays out as a
// person would have written it.
func TestACommandReadsAsItsStatements(t *testing.T) {
	cmd := `D="$HOME/diag"; ls "$D" | grep footprint | sort | while read f; do p="$D/$f"; echo "$p"; done; echo; ps -o lstart= -p 99872`
	s, ok := readShell(cmd)
	if !ok {
		t.Fatal("not read")
	}
	want := []string{
		`D="$HOME/diag"`,
		`ls "$D" | grep footprint | sort | while read f; do … done`,
		`echo`,
		`ps -o lstart= -p 99872`,
	}
	if !slices.Equal(s.Statements, want) {
		t.Fatalf("statements\n%q\nwant\n%q", s.Statements, want)
	}
	if !strings.Contains(s.Tidy, "\n  p=\"$D/$f\"\n") || strings.Count(s.Tidy, "\n") < 6 {
		t.Fatalf("tidy:\n%s", s.Tidy)
	}
	if _, ok := readShell(`echo "unterminated`); ok {
		t.Fatal("a command neither shell reads was read")
	}
}

func footprintLines() []string {
	return []string{
		"",
		"20261212-2140 Footprint: 412.3 MB gfx=96.0M untagged=48.2M pid=[99872]",
		"20261212-2155 Footprint: 538.9 MB gfx=221.4M untagged=50.1M pid=[99872]",
		"20261212-2210 Footprint: 701.4 MB gfx=380.2M untagged=52.0M pid=[99872]",
		"20261212-2240 Footprint: 1.2 GB gfx=708.3M untagged=61.0M pid=[99872]",
		"",
		"mako-gui [99872]: 64-bit    Footprint: 1.2 GB (16384 bytes per page)",
	}
}

// Lines that name the same fields read as a table of them, named by
// their fields, the column that rose most for its size picked out.
func TestLinesOfOneFormReadAsATable(t *testing.T) {
	tb, ok := findTable(footprintLines())
	if !ok {
		t.Fatal("no table")
	}
	if tb.Start != 1 || tb.End != 5 {
		t.Fatalf("lines [%d,%d), want [1,5)", tb.Start, tb.End)
	}
	if want := []string{"$1", "Footprint", "gfx", "untagged", "pid"}; !slices.Equal(tb.Columns, want) {
		t.Fatalf("columns %q, want %q", tb.Columns, want)
	}
	if tb.Rows[3][1] != "1.2 GB" || tb.Rows[0][4] != "[99872]" {
		t.Fatalf("rows %q", tb.Rows)
	}
	if tb.Columns[tb.Rise] != "gfx" || tb.RiseBy != "+612.3M" {
		t.Fatalf("rise %d %q, want gfx +612.3M", tb.Rise, tb.RiseBy)
	}
}

// Columns laid out under each other are a table, which a header line
// names; lines that only have as many words, as code does, are none.
func TestAHeaderNamesItsColumns(t *testing.T) {
	tb, ok := findTable([]string{
		"  PID   CPU   RSS COMMAND",
		"48213  62.4  310M go",
		"48377 118.2 1240M go",
		"  402   3.1   24M bash",
	})
	if !ok || tb.Start != 0 || !slices.Equal(tb.Columns, []string{"PID", "CPU", "RSS", "COMMAND"}) {
		t.Fatalf("table %+v %v", tb, ok)
	}
	tb, ok = findTable([]string{"count\tname\tsize", "3\tgo\t12M", "14\tbash\t2M", "1\tzsh\t5M"})
	if !ok || !slices.Equal(tb.Columns, []string{"count", "name", "size"}) || len(tb.Rows) != 3 {
		t.Fatalf("tab-separated: %+v %v", tb, ok)
	}
	for _, lines := range [][]string{
		{"ok  	github.com/a	0.3s", "FAIL	github.com/b [build failed]", "done"},
		{
			`		Ghost().Pad(2).Radius(4).Name(Tf("Remove %s", baseName(p)))`,
			"		var item ggui.Widget",
			"		if isImage(p) {",
		},
	} {
		if tb, ok := findTable(lines); ok {
			t.Fatalf("%q read as a table: %+v", lines, tb)
		}
	}
}

// A search's output reads back as its matches, by file, with the lines
// of context about them and the tally its tool adds left out of the
// count.
func TestASearchsOutputReadsAsItsMatches(t *testing.T) {
	g := readGrep("src/rpc-mode.ts:102:import { X }\nsrc/rpc-mode.ts-103-ctx\n--\nsrc/a-1-b.ts:7:hit\n", "content")
	if g.Hits != 2 || len(g.Lines) != 4 {
		t.Fatalf("hits %d lines %+v", g.Hits, g.Lines)
	}
	if l := g.Lines[3]; l.File != "src/a-1-b.ts" || l.Line != 7 || l.Text != "hit" {
		t.Fatalf("a path with dashes read as %+v", l)
	}
	if !g.Lines[2].Gap {
		t.Fatal("the gap between runs of context")
	}
	g = readGrep("Found 2 files\nsrc/a.go\nsrc/b.go\n", "")
	if !g.Files || g.Hits != 2 {
		t.Fatalf("a list of files: %+v", g)
	}
	g = readGrep("12:func main() {\n13-\t// ctx\n", "content")
	if g.Hits != 1 || g.Lines[0].Line != 12 || g.Lines[1].File != "" {
		t.Fatalf("one file's matches: %+v", g)
	}
	if hits := grepHits(grepPattern(`model.?picker`), "get_model_picker and modelPicker"); len(hits) != 1 {
		t.Fatalf("hits %v", hits)
	}
	if grepPattern(`(?<=x)y`) != nil {
		t.Fatal("a pattern Go cannot read compiled")
	}
}

// Whatever an output holds, a table read from it lies within it, its rows
// as wide as its columns, and its rise names one of them.
func FuzzFindTable(f *testing.F) {
	f.Add(strings.Join(footprintLines(), "\n"))
	f.Add("PID CPU RSS\n1 2 3\n4 5 6\n7 8 9")
	f.Add("a=1 b=2 c: 3 x\na=1 b=2 c: 4 y\na=1 b=2 c: -5e308 z\n")
	f.Fuzz(func(t *testing.T, s string) {
		lines := strings.Split(s, "\n")
		tb, ok := findTable(lines)
		if !ok {
			return
		}
		if tb.Start < 0 || tb.End > len(lines) || tb.End-tb.Start < tableMinRows {
			t.Fatalf("lines [%d,%d) of %d", tb.Start, tb.End, len(lines))
		}
		for _, r := range tb.Rows {
			if len(r) != len(tb.Columns) {
				t.Fatalf("row %q under columns %q", r, tb.Columns)
			}
		}
		if tb.Rise >= len(tb.Columns) || (tb.Rise >= 0) != (tb.RiseBy != "") {
			t.Fatalf("rise %d %q of %d columns", tb.Rise, tb.RiseBy, len(tb.Columns))
		}
	})
}

// Whatever a search printed reads back without losing a line or splitting
// a character.
func FuzzReadGrep(f *testing.F) {
	f.Add("a.go:1:x\na.go-2-y\n--\n3:z", "content")
	f.Add("Found 1 file\nb.go", "")
	f.Fuzz(func(t *testing.T, s, mode string) {
		g := readGrep(s, mode)
		if g.Hits > len(g.Lines) {
			t.Fatalf("%d hits of %d lines", g.Hits, len(g.Lines))
		}
		for _, l := range g.Lines {
			if utf8.ValidString(s) && (!utf8.ValidString(l.File) || !utf8.ValidString(l.Text)) {
				t.Fatalf("split a character: %+v", l)
			}
		}
	})
}

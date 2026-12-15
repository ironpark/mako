package termview

import (
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

// What reads as a link around a place in a line, and what does not.
func TestLinksAreFoundInText(t *testing.T) {
	for _, c := range []struct {
		line, at, want string // at is a piece of the line the pointer is on
	}{
		{"see https://example.com/a?b=1.", "example", "https://example.com/a?b=1"},
		{"(url=https://x.dev/p)", "x.dev", "https://x.dev/p"},
		{"wrote /tmp/mako-drops/a/shot.png", "shot", "/tmp/mako-drops/a/shot.png"},
		{"⏺ Updated internal/gui/view.go:120:4 and", "view", "internal/gui/view.go:120:4"},
		{"Read README.md, then", "README", "README.md"},
		{"open ~/notes/todo.md", "todo", "~/notes/todo.md"},
		{"│ ./run.sh │", "run", "./run.sh"},
		{"file:///Users/me/a%20b.png", "Users", "file:///Users/me/a%20b.png"},
		{"[Image: source: /var/T/mako-drops/x/스크린샷 2026-10-27 오후 4.41.22.png]", "오후", "/var/T/mako-drops/x/스크린샷 2026-10-27 오후 4.41.22.png"},
		{"[Image: source: /var/T/스크린샷 2026-10-27 오후 4.41.22.png]", "source", ""},
		{"cat '/tmp/my notes/a b.txt' | less", "notes", "/tmp/my notes/a b.txt"},
		{`open /tmp/a\ b.png now`, "b.png", `/tmp/a\ b.png`},
		{`⏺ Updated C:\Users\me\x\main.go:12 and`, "main", `C:\Users\me\x\main.go:12`},
		{`Read src\gui\view.go, then`, "view", `src\gui\view.go`},
		{`│ .\run.ps1 │`, "run", `.\run.ps1`},
		{"cd /tmp/build then make", "then", ""},
		{"see /tmp/a.png and more.txt", "and", ""},
		{"e.g. this", "e.g", ""},
		{"v1.73.0 is out", "73", ""},
		{"a / b", "/", ""},
		{"--flag x", "flag", ""},
		{"plain words", "words", ""},
	} {
		line := []rune(c.line)
		i := len([]rune(c.line[:strings.Index(c.line, c.at)]))
		start, end, ok := linkIn(line, i)
		got := ""
		if ok {
			got = string(line[start:end])
		}
		if got != c.want {
			t.Errorf("%q at %q: link %q, want %q", c.line, c.at, got, c.want)
		}
	}
	for _, c := range []struct {
		target, path string
		line         int
	}{
		{"internal/gui/view.go:120:4", "internal/gui/view.go", 120},
		{"/a/b.md:7", "/a/b.md", 7},
		{"file:///Users/me/a%20b.png", "/Users/me/a b.png", 0},
		{"README.md", "README.md", 0},
		{"file:///C:/Users/me/a%20b.png", "C:/Users/me/a b.png", 0},
		{`C:\x\main.go:12:4`, `C:\x\main.go`, 12},
		{`/tmp/a\ b.png`, "/tmp/a b.png", 0},
	} {
		if p, line := LinkPath(c.target); p != c.path || line != c.line {
			t.Errorf("LinkPath(%q) = %q, %d; want %q, %d", c.target, p, line, c.path, c.line)
		}
	}
}

// A program's output names files: a link marked with OSC 8 and a path
// written plainly are found where the pointer is, over the wide runes
// before them.
func TestTerminalFindsLinksUnderThePointer(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s", link, 80, 6, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	link.output(t, "한글 ./shot.png done\r\n\x1b]8;;https://example.com/x\x1b\\docs\x1b]8;;\x1b\\ here")
	// Links are read from the screen as last painted.
	waitFor(t, func() bool {
		_, _ = conn.Frame()
		l, ok := conn.linkAt(1, 1)
		return ok && l.target == "https://example.com/x" && strings.Contains(screenText(conn), "here")
	})
	// 한글 takes four cells, and a space: the path starts at the sixth.
	l, ok := conn.linkAt(8, 0)
	if !ok || l.target != "./shot.png" || l.col0 != 5 || l.col1 != 15 {
		t.Fatalf("path link %+v %v", l, ok)
	}
	if l, _ := conn.linkAt(1, 1); l.col0 != 0 || l.col1 != 4 {
		t.Fatalf("OSC 8 link covers %d..%d, want 0..4", l.col0, l.col1)
	}
	if _, ok := conn.linkAt(17, 0); ok {
		t.Fatal("a plain word is a link")
	}
}

// A path too long for its row wraps onto the next, and is the one link
// from either row; the word after it on the second row is not part of it.
func TestWrappedLinksSpanTheirRows(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s", link, 20, 6, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(link.in); conn.Close() }()
	const path = "/tmp/mako-drops/abcd/shot.png" // 29 cells, from the fourth
	link.output(t, "at "+path+" ok\r\nnext")
	waitFor(t, func() bool { _, _ = conn.Frame(); return strings.Contains(screenText(conn), "next") })
	want := termLink{target: path, row0: 0, col0: 3, row1: 1, col1: 12}
	for _, at := range [][2]int{{10, 0}, {19, 0}, {0, 1}, {11, 1}} {
		if l, ok := conn.linkAt(at[0], at[1]); !ok || l != want {
			t.Fatalf("at %v: link %+v %v, want %+v", at, l, ok, want)
		}
	}
	if _, ok := conn.linkAt(13, 1); ok {
		t.Fatal("the word after the path is part of it")
	}
	if _, ok := conn.linkAt(1, 2); ok {
		t.Fatal("the row after an unwrapped one joined it")
	}
	var spans [][3]int
	want.spans(20, func(row, c0, c1 int) { spans = append(spans, [3]int{row, c0, c1}) })
	if len(spans) != 2 || spans[0] != [3]int{0, 3, 20} || spans[1] != [3]int{1, 0, 12} {
		t.Fatalf("spans %v", spans)
	}
}

// ⌘-click follows a link, before a program that asked for the mouse
// hears of it; a plain click is the program's.
func TestCommandClickFollowsALink(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	view := NewView(conn, defaultStyle, false)
	var followed []string
	view.OnLink(func(target, cwd string) { followed = append(followed, target) })
	p := ggui.NewProbe(surface.Widget(view), ggui.Sz(800, 400))
	defer func() { p.Close(); close(link.in); conn.Close() }()
	link.output(t, "\x1b[?1000h\x1b[?1006hsaved out/plot.png")
	// Links are found on the screen as last painted, which the output may
	// reach a frame after the terminal does.
	waitFor(t, func() bool { p.Frame(); _, ok := conn.linkAt(10, 0); return ok })

	follow := ggui.Mods{Meta: true}
	if runtime.GOOS != "darwin" {
		follow = ggui.Mods{Ctrl: true}
	}
	// Held over it, the keys underline the link.
	p.MoveWith(gridPoint(p, view, 10, 0), follow)
	p.Frame()
	if view.link == nil || view.link.col0 != 6 || view.link.col1 != 18 {
		t.Fatalf("hover link %+v, want cells 6 to 18", view.link)
	}
	if p.Cursor() != ggui.CursorShapePointer {
		t.Fatalf("cursor %v over a link, want the pointing hand", p.Cursor())
	}
	p.Move(gridPoint(p, view, 11, 0))
	if view.link != nil {
		t.Fatal("the link stayed underlined once the keys were let go")
	}
	p.ClickWith(gridPoint(p, view, 10, 0), follow)
	if len(followed) != 1 || followed[0] != "out/plot.png" {
		t.Fatalf("followed %q", followed)
	}
	if got := link.typed(); got != "" {
		t.Fatalf("the program heard %q of a followed link", got)
	}
	p.Click(gridPoint(p, view, 10, 0))
	if len(followed) != 1 || link.typed() == "" {
		t.Fatal("a plain click followed the link, or the program missed it")
	}
}

func TestLinkPathParsesFileURLLineFragments(t *testing.T) {
	cases := []struct {
		target string
		path   string
		line   int
	}{
		{"file:///Users/dev/main.go#L42-L50", "/Users/dev/main.go", 42},
		{"file:///Users/dev/main.go#L12", "/Users/dev/main.go", 12},
		{"file:///Users/dev/main.go#L12C4", "/Users/dev/main.go", 12},
		{"file:///Users/dev/main.go:19:3", "/Users/dev/main.go", 19},
		{"file:///Users/dev/my%20notes.md#L5", "/Users/dev/my notes.md", 5},
		{"file:///Users/dev/a%23b.go", "/Users/dev/a#b.go", 0},
		{"file:///C:/repo/app.go#L8", "C:/repo/app.go", 8},
		{"docs/guide.md#L15-L20", "docs/guide.md", 15},
		// Raw terminal paths preserve literal '#' unless it introduces a line anchor.
		{"C#/Program.cs:12", "C#/Program.cs", 12},
		{"C#/Program.cs#L12", "C#/Program.cs", 12},
		{"notes#1.md", "notes#1.md", 0},
		{"dir/#draft/a.go", "dir/#draft/a.go", 0},
		{"docs/guide.md#section", "docs/guide.md#section", 0},
	}
	for _, tc := range cases {
		gotPath, gotLine := LinkPath(tc.target)
		if gotPath != tc.path || gotLine != tc.line {
			t.Errorf("LinkPath(%q) = (%q, %d), want (%q, %d)", tc.target, gotPath, gotLine, tc.path, tc.line)
		}
	}
}

func TestLinkPathFileURLAuthorities(t *testing.T) {
	cases := []struct {
		name   string
		target string
		goos   string
		path   string
		line   int
	}{
		{"empty authority unix", "file:///Users/dev/main.go#L42", "darwin", "/Users/dev/main.go", 42},
		{"localhost unix", "file://localhost/Users/dev/main.go#L12", "linux", "/Users/dev/main.go", 12},
		{"localhost uppercase windows drive", "FILE://LOCALHOST/C:/repo/app.go#L8", "windows", "C:/repo/app.go", 8},
		{"windows unc file", "file://fileserver/share/dir/a%20b.go#L9", "windows", `\\fileserver\share\dir\a b.go`, 9},
		{"windows unc share root", "file://fileserver/share", "windows", `\\fileserver\share`, 0},
		{"remote host rejected on darwin", "file://fileserver/share/a.go#L9", "darwin", "", 0},
		{"remote host rejected on linux", "file://remote-host/etc/passwd", "linux", "", 0},
		{"windows unc missing share", "file://fileserver/", "windows", "", 0},
		{"windows unc empty share", "file://fileserver//a.go", "windows", "", 0},
		{"windows unc no path", "file://fileserver", "windows", "", 0},
		{"port rejected on windows", "file://fileserver:8080/share/a.go", "windows", "", 0},
		{"port rejected on localhost", "file://localhost:8080/Users/dev/main.go", "darwin", "", 0},
		{"userinfo rejected", "file://user@localhost/Users/dev/main.go", "darwin", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPath, gotLine := LinkPathForOS(tc.target, tc.goos)
			if gotPath != tc.path || gotLine != tc.line {
				t.Errorf("LinkPathForOS(%q, %q) = (%q, %d), want (%q, %d)", tc.target, tc.goos, gotPath, gotLine, tc.path, tc.line)
			}
		})
	}
}

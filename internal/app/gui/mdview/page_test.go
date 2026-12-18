package mdview

import (
	"runtime"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

func TestHTMLAttributes(t *testing.T) {
	tag := `<img width=40 SRC='a b.png' alt="x &amp; y">`
	if got := attr(tag, "src"); got != "a b.png" {
		t.Errorf("src %q", got)
	}
	if got := attr(tag, "alt"); got != "x & y" {
		t.Errorf("alt %q", got)
	}
	if got := attr(tag, "width"); got != "40" {
		t.Errorf("width %q", got)
	}
}

// A Markdown file selects as one page: a drag runs from block to block,
// and a click in the view, on the space around the blocks or on one of
// them, drops all of the selection, not the clicked block's alone.
func TestAMarkdownPageSelectsAsOne(t *testing.T) {
	p := ggui.NewProbe(Page(Base{}, "First paragraph here.\n\nMiddle one.\n\nLast one.\n"), ggui.Sz(900, 600))
	defer p.Close()
	p.Frame()
	find := func(name string) ggui.SemNode {
		t.Helper()
		n, ok := p.Semantics().Find(ggui.RoleText, name)
		if !ok {
			t.Fatalf("no %q", name)
		}
		return n
	}
	first, middle, last := find("First paragraph here."), find("Middle one."), find("Last one.")
	selected := func() int {
		n := 0
		for _, name := range []string{"First paragraph here.", "Middle one.", "Last one."} {
			if s := find(name); s.SelEnd > s.SelStart {
				n++
			}
		}
		return n
	}
	drag := func() {
		t.Helper()
		p.Press(first.Rect.Origin.Add(ggui.Pt(2, 5)))
		p.Move(last.Rect.Origin.Add(ggui.Pt(20, 5)))
		p.Release(last.Rect.Origin.Add(ggui.Pt(20, 5)))
		p.Frame()
		if n := selected(); n != 3 {
			t.Fatalf("a drag across the page selected %d blocks", n)
		}
	}
	drag()
	p.Click(ggui.Pt(880, 500))
	p.Frame()
	if n := selected(); n != 0 {
		t.Fatalf("a click beside the page left %d blocks selected", n)
	}
	drag()
	p.Click(middle.Rect.Origin.Add(ggui.Pt(10, 5)))
	p.Frame()
	if n := selected(); n != 0 {
		t.Fatalf("a click on a block left %d blocks selected", n)
	}
}

func TestEscapedAngleBracketsRenderLiterally(t *testing.T) {
	src := "- hooks.json(mako-\\<hash>) and brain/\\<id>\n  - \\<task-notification>\n\n| 항목 | 설명 |\n| --- | --- |\n| hooks.json | mako-\\<hash> 연결 |\n"
	p := ggui.NewProbe(Page(Base{}, src), ggui.Sz(900, 600))
	defer p.Close()
	p.Frame()
	for _, want := range []string{"hooks.json(mako-<hash>) and brain/<id>", "<task-notification>", "mako-<hash> 연결"} {
		if _, ok := p.Semantics().Find(ggui.RoleText, want); !ok {
			t.Fatalf("expected literal rendered text %q in semantics tree", want)
		}
	}
}

type linkSpyHost struct {
	Base
	opened   []string
	external []string
}

func (h *linkSpyHost) Open(dest string)         { h.opened = append(h.opened, dest) }
func (h *linkSpyHost) OpenExternal(dest string) { h.external = append(h.external, dest) }

func TestMarkdownLinkClickAndCmdClick(t *testing.T) {
	host := &linkSpyHost{}
	dest := "file:///Users/dev/project/main.go#L42"
	p := ggui.NewProbe(Column(host, "See [main.go]("+dest+").\n"), ggui.Sz(600, 200))
	defer p.Close()
	p.Frame()

	link, ok := p.Semantics().Find(ggui.RoleLink, dest)
	if !ok {
		t.Fatalf("link %q not found in semantics", dest)
	}
	center := ggui.Pt(link.Rect.Origin.X+link.Rect.Size.W/2, link.Rect.Origin.Y+link.Rect.Size.H/2)

	// Plain click routes to Host.Open.
	p.Click(center)
	p.Frame()
	if len(host.opened) != 1 || host.opened[0] != dest || len(host.external) != 0 {
		t.Fatalf("plain click: opened=%v external=%v", host.opened, host.external)
	}

	// Cmd+click (Ctrl+click outside macOS) routes to ExternalOpener.OpenExternal.
	cmdMods := ggui.Mods{Ctrl: true}
	if runtime.GOOS == "darwin" {
		cmdMods = ggui.Mods{Meta: true}
	}
	p.ClickWith(center, cmdMods)
	p.Frame()
	if len(host.opened) != 1 || len(host.external) != 1 || host.external[0] != dest {
		t.Fatalf("cmd+click: opened=%v external=%v", host.opened, host.external)
	}

	// Subsequent plain click does not retain stale command modifier.
	p.Click(center)
	p.Frame()
	if len(host.opened) != 2 || len(host.external) != 1 {
		t.Fatalf("second plain click: opened=%v external=%v", host.opened, host.external)
	}
}

func TestCodeBlockCopyOverlayButton(t *testing.T) {
	code := "fmt.Println(\"hello\")\nfmt.Println(\"world\")"
	src := "Before.\n\n```go\n" + code + "\n```\n\nAfter.\n"
	p := ggui.NewProbe(Page(Base{}, src), ggui.Sz(800, 500))
	defer p.Close()
	p.Frame()

	btn, ok := p.Semantics().Find(ggui.RoleButton, "Copy code")
	if !ok {
		t.Fatal("missing Copy code overlay button on code block")
	}
	if btn.Rect.Size.W <= 0 || btn.Rect.Size.H <= 0 {
		t.Fatalf("invalid copy button rect: %+v", btn.Rect)
	}
	p.Click(btn.Rect.Center())
	p.Frame()

	if got := p.Clipboard().Read(); got != code {
		t.Fatalf("clipboard = %q, want %q", got, code)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Copied"); !ok {
		t.Fatal("copy overlay button did not transition to Copied state")
	}
}

func TestStrikethroughRequiresDoubleTildes(t *testing.T) {
	countStrike := func(src string) (count int, texts []string) {
		b := []byte(src)
		doc := markdown.Parser().Parse(text.NewReader(b))
		_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
			if entering {
				if _, ok := n.(*east.Strikethrough); ok {
					count++
					var s string
					for c := n.FirstChild(); c != nil; c = c.NextSibling() {
						if tn, ok := c.(*ast.Text); ok {
							s += string(tn.Segment.Value(b))
						}
					}
					texts = append(texts, s)
				}
			}
			return ast.WalkContinue, nil
		})
		return count, texts
	}

	if n, _ := countStrike("Two-stage (~90–109 evals) vs Bitstream (~4,340–4,529 evals)"); n != 0 {
		t.Fatalf("single tildes produced %d strikethrough nodes, want 0", n)
	}
	if n, _ := countStrike("~TEXT~ and ~~~THREE~~~"); n != 0 {
		t.Fatalf("single or triple tildes produced %d strikethrough nodes, want 0", n)
	}
	n, got := countStrike("keep ~one~ and ~~TEXT~~ and ~~inner ~tilde~ ok~~")
	if n != 2 || len(got) != 2 || got[0] != "TEXT" || got[1] != "inner ~tilde~ ok" {
		t.Fatalf("double tilde strikethrough = (%d, %q), want (2, [\"TEXT\" \"inner ~tilde~ ok\"])", n, got)
	}
}

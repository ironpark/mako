package gui

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestMentionBoundaries(t *testing.T) {
	for _, s := range []string{"user@example.com", "echo foo@", "@@x", "//review @abc", "@abc def"} {
		if _, ok := mentionAt(widget.TextInputState{Text: s, Caret: len(s), Anchor: len(s)}); ok {
			t.Errorf("matched %q", s)
		}
	}
}

func TestComposerFileMentions(t *testing.T) {
	m, _, posted := linkedTestModel(t)
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"src/main.go", "src/main_test.go", "src/hello world.md", "README.md"} {
		if err := os.WriteFile(filepath.Join(project, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.sessions.Attached.Set([]string{"s"})
	m.sessions.Sessions.Set([]*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: project}})
	// Session state can outlive the view that first created it.
	dispose := ggui.Root(func() { m.chatState("s") })
	dispose()
	state := m.chatState("s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return composer(m, "s", state) }, ggui.Sz(600, 450))
	defer p.Close()
	p.Frame()
	field, _ := p.Semantics().Find(ggui.RoleTextField, T("Message"))
	p.Click(field.Rect.Center())
	p.Frame()
	before, _ := p.Semantics().Find(ggui.RoleTextField, T("Message"))
	p.Text("@")
	p.Frame()
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if got := ggui.Peek(state.draft); got != "@" {
		t.Fatalf("Enter while loading: %q", got)
	}
	runPosted(t, posted)
	p.Frame()
	names := func() string { return ggui.Untrack(func() string { return matchNames(m.menuItems("s", state)) }) }
	if got := names(); got != "README.md src/ src/hello world.md src/main.go src/main_test.go" {
		t.Fatalf("bare @: %q", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyBackspace)
	p.Text("리뷰 @main")
	p.Frame()
	p.Frame()
	if got := names(); got != "src/main.go src/main_test.go" {
		t.Fatalf("got %q", got)
	}
	after, _ := p.Semantics().Find(ggui.RoleTextField, T("Message"))
	if before.Rect != after.Rect {
		t.Fatalf("menu moved the editor: %v -> %v", before.Rect, after.Rect)
	}
	caret, ok := ggui.Peek(state.menu.files.query).input.CaretRect()
	row, shown := p.Semantics().Find(ggui.RoleText, "src/main.go")
	if !ok || !shown || row.Rect.Origin.X < caret.Origin.X || row.Rect.Origin.X > caret.Origin.X+60 || row.Rect.Origin.Y < caret.Origin.Y+caret.Size.H {
		t.Fatalf("menu should open beside the caret with room below: %v row %v", caret, row.Rect)
	}
	p.Type(ggui.Mods{}, ggui.KeyArrowDown)
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if got := ggui.Peek(state.draft); got != "리뷰 @src/main_test.go " {
		t.Fatalf("enter: %q", got)
	}
	p.Text("@hello")
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyTab)
	if got := ggui.Peek(state.draft); got != "리뷰 @src/main_test.go @'src/hello world.md' " {
		t.Fatalf("tab: %q", got)
	}
	chips := &state.menu.files.chips
	if got := chipTokens(chips, ggui.Peek(state.draft)); !slices.Equal(got, []string{"@src/main_test.go", "@'src/hello world.md'"}) {
		t.Fatalf("selected chips: %q", got)
	}
	p.Text("@rea")
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if got := names(); got != "" {
		t.Fatalf("escape: %q", got)
	}
	p.Text("d")
	p.Frame()
	row, ok = p.Semantics().Find(ggui.RoleText, "README.md")
	if !ok {
		t.Fatal("missing README completion")
	}
	p.Click(row.Rect.Center())
	p.Frame()
	p.Text("확인")
	if got := ggui.Peek(state.draft); got != "리뷰 @src/main_test.go @'src/hello world.md' @README.md 확인" {
		t.Fatalf("click: %q", got)
	}

	m.setComposerDraft("s", "앞 @mai 뒤")
	for range 2 {
		p.Type(ggui.Mods{}, ggui.KeyArrowLeft)
	}
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeyTab)
	p.Frame()
	p.Text("수정 ")
	if got := ggui.Peek(state.draft); got != "앞 @src/main.go 수정 뒤" {
		t.Fatalf("middle: %q", got)
	}
	// A narrow window shifts the menu left rather than clipping the paths.
	p.Resize(ggui.Sz(320, 390))
	p.Text("first line\nreview these files @main")
	for range 3 {
		p.Frame()
	}
	row, shown = p.Semantics().Find(ggui.RoleText, "src/main.go")
	if !shown || row.Rect.Origin.X < 8 || row.Rect.Origin.X+row.Rect.Size.W > 312 || row.Rect.Size.H == 0 {
		t.Fatalf("offscreen completion: %v names %q", row.Rect, names())
	}
	p.Click(ggui.Pt(2, 380))
	p.Frame()
	if got := names(); got != "" {
		t.Fatalf("outside click left menu open: %q", got)
	}
}

func chipTokens(c *mentionChips, text string) []string {
	var tokens []string
	for _, r := range c.colors(text) {
		tokens = append(tokens, text[r.Start:r.End])
	}
	return tokens
}

func TestMentionChipEdits(t *testing.T) {
	const file, dir = "@'a b.go'", "@src/"
	const draft = file + " and " + dir
	var chips mentionChips
	chips.add(draft, len(file+" and "), dir, true)
	chips.add(draft, 0, file, false)
	check := func(text string, want ...string) {
		t.Helper()
		if got := chipTokens(&chips, text); !slices.Equal(got, want) {
			t.Fatalf("chips in %q: %q, want %q", text, got, want)
		}
	}
	check(draft, file, dir)
	check("한"+draft, file, dir)
	check(draft, file, dir)
	prefix := "한글 @manual "
	chips.sync(prefix + draft)
	check(prefix+draft, file, dir)
	edited := prefix + "@'a c.go' and " + dir
	chips.sync(edited)
	check(edited, dir)
	chips.sync("")
	check(draft)
}

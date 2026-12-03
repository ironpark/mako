package gui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	prompttmpl "github.com/ironpark/mako/internal/agent/prompttmpl/spec"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// A {{name}} is coloured as an argument's, a built-in variable's, or one
// of neither; and coloured again once the arguments' names change, though
// the text does not.
func TestPlaceholderColors(t *testing.T) {
	args := []argDraft{{Name: "file"}}
	colors := memoColors(func() []argDraft { return args })
	got := colors("{{file}} as {{ agent }} in {{tone}}")
	if len(got) != 3 || got[0].Start != 0 || got[0].End != 8 {
		t.Fatalf("spans %+v", got)
	}
	if got[0].Color != skin.AccentBright || got[1].Color != skin.DotDone || got[2].Color != uitheme.Destructive {
		t.Fatalf("colours %+v", got)
	}
	args = []argDraft{{Name: "file"}, {Name: "tone"}}
	if got := colors("{{file}} as {{ agent }} in {{tone}}"); got[2].Color != skin.AccentBright {
		t.Fatalf("an argument added is still coloured %v", got[2].Color)
	}
}

// The list offers the arguments, then the built-in variables, those whose
// names begin as typed before those that hold it, and says what each
// built-in variable is; a block's tags for a tag begun; and for an arm, the
// values of the block's subject, then else.
func TestPlaceholderOptions(t *testing.T) {
	query := func(kind, typed, open, block string) placeholderQuery {
		return placeholderQuery{Active: true, Kind: kind, Typed: typed, Open: open, Block: block}
	}
	shown := func(opts []placeholderOption) []string {
		var out []string
		for _, o := range opts {
			out = append(out, o.Shown)
		}
		return out
	}
	if got := shown(placeholderOptions(nil, nil, query(prompttmpl.CompleteTag, "#ma", "", ""))); !slices.Equal(got, []string{"{#match …}"}) {
		t.Fatalf("the block's tag not offered: %v", got)
	}
	if got := shown(placeholderOptions(nil, nil, query(prompttmpl.CompleteTag, "/", "each", ""))); len(got) == 0 || got[0] != "{/each}" {
		t.Fatalf("the open block's end not first: %v", got)
	}
	tone := []argDraft{{Name: "tone", Type: prompttmpl.Choice, Options: "kind, blunt"}}
	if got := shown(placeholderOptions(tone, nil, query(prompttmpl.CompleteArm, "", "match", "tone"))); !slices.Equal(got, []string{"{:kind}", "{:blunt}", "{:else}"}) {
		t.Fatalf("arms offered %v", got)
	}
	if got := shown(placeholderOptions(nil, nil, query(prompttmpl.CompleteArm, "", "if", ""))); !slices.Equal(got, []string{"{:else if …}", "{:else}"}) {
		t.Fatalf("an if's elses offered %v", got)
	}
	if got := shown(placeholderOptions(nil, []string{"box"}, query(prompttmpl.CompleteName, "bo", "", ""))); !slices.Equal(got, []string{"{{box}}"}) {
		t.Fatalf("a name the prompt defines not offered: %v", got)
	}
	opts := placeholderOptions([]argDraft{{Name: "file", Type: prompttmpl.String}, {Name: "date"}}, nil, query(prompttmpl.CompleteSubject, "D", "", ""))
	var names []string
	for _, o := range opts {
		names = append(names, o.Name)
	}
	if !slices.Equal(names, []string{"date", "model"}) || opts[0].Color != skin.AccentBright || opts[1].Color != skin.DotDone {
		t.Fatalf("options %+v", opts)
	}
	for _, b := range prompttmpl.Builtins {
		if builtinLabels[b] == "" {
			t.Errorf("built-in variable %s says nothing of itself", b)
		}
	}
}

// Typed {{ and the start of a name, the list offers what begins so, and
// Enter puts in the name closed.
func TestPlaceholderCompletesInTheEditor(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	pg := newTemplatePage()
	if err := pg.add("review"); err != nil {
		t.Fatal(err)
	}
	id := ggui.Peek(pg.open)
	pg.addArg(id)
	pg.update(id, func(d *templateDraft) { d.Args[0].Name = "file" })
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	p := ggui.ProbeBuilder(func() ggui.Widget { return templateBody(pg, id, mono) }, ggui.Sz(500, 400))
	defer p.Close()
	p.Frame()
	field, ok := p.Semantics().Find(ggui.RoleTextField, T("Template prompt"))
	if !ok {
		t.Fatalf("no prompt:\n%s", p.Semantics().String())
	}
	p.Click(field.Rect.Origin.Add(ggui.Pt(10, 10)))
	p.Frame()
	p.Text("Review {{f")
	for range 3 {
		p.Frame()
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, "{{file}}") {
		t.Fatalf("no option offered:\n%s", sem)
	}
	p.Key("enter")
	for range 3 {
		p.Frame()
	}
	if got := pg.draft(id).Body; got != "Review {{file}}" {
		t.Fatalf("the prompt is %q", got)
	}
	if sem := p.Semantics().String(); strings.Contains(sem, T(templateTypeLabels["string"])) {
		t.Fatalf("the list stayed:\n%s", sem)
	}
	// A block is typed tag by tag: its tag, the name it matches, an arm.
	pg.addArg(id)
	pg.update(id, func(d *templateDraft) {
		d.Args[1].Name, d.Args[1].Type, d.Args[1].Options = "tone", prompttmpl.Choice, "kind, blunt"
	})
	for _, step := range []struct{ typed, want string }{
		{"\n{#ma", "Review {{file}}\n{#match "},
		{"to", "Review {{file}}\n{#match tone}"},
		{"\n{:", "Review {{file}}\n{#match tone}\n{:kind}"},
	} {
		p.Text(step.typed)
		for range 3 {
			p.Frame()
		}
		p.Key("enter")
		for range 3 {
			p.Frame()
		}
		if got := pg.draft(id).Body; got != step.want {
			t.Fatalf("after %q the prompt is %q", step.typed, got)
		}
	}
}

// A script's fences are coloured as a block's tags are; a {{name}} in its
// code is no placeholder.
func TestScriptColours(t *testing.T) {
	text := "a\n```js run\nvar x = \"{{nope}}\"\n```\nb"
	got := placeholderColors(text, nil)
	if len(got) != 2 || text[got[0].Start:got[0].End] != "```js run" || text[got[1].Start:got[1].End] != "```" {
		t.Fatalf("colours %+v", got)
	}
}

func TestFencedCodeBlocks(t *testing.T) {
	text := "intro\n```ts run\nconst x: number = 1;\n```\nmid\n~~~~go\nfunc f() {}\n~~~~\n```py\nprint(1)"
	got := fencedCodeBlocks(text)
	if len(got) != 3 {
		t.Fatalf("got %d blocks, want 3: %+v", len(got), got)
	}
	if got[0].lang != "ts" || text[got[0].codeStart:got[0].codeEnd] != "const x: number = 1;\n" || got[0].closeStart < 0 {
		t.Fatalf("block 0 = %+v (%q)", got[0], text[got[0].codeStart:got[0].codeEnd])
	}
	if got[1].lang != "go" || text[got[1].codeStart:got[1].codeEnd] != "func f() {}\n" || got[1].closeStart < 0 {
		t.Fatalf("block 1 = %+v (%q)", got[1], text[got[1].codeStart:got[1].codeEnd])
	}
	if got[2].lang != "py" || text[got[2].codeStart:got[2].codeEnd] != "print(1)" || got[2].closeStart != -1 {
		t.Fatalf("block 2 (unclosed) = %+v (%q)", got[2], text[got[2].codeStart:got[2].codeEnd])
	}
}

func TestTemplateCodeBlockHighlighting(t *testing.T) {
	h := newHighlighter()
	defer h.close()

	woke := make(chan struct{}, 16)
	codeHL := &templateCodeHighlighter{
		h: h,
		wake: func() {
			select {
			case woke <- struct{}{}:
			default:
			}
		},
	}

	pal := skin.Dark
	args := []argDraft{{Name: "name"}}
	colors := memoTemplateColors(
		func() []argDraft { return args },
		codeHL,
		func() skin.Palette { return pal },
	)

	await := func(text string) []widget.TextColor {
		t.Helper()
		colors(text)
		deadline := time.After(10 * time.Second)
		for {
			select {
			case <-woke:
				codeHL.mu.Lock()
				done := codeHL.src == text
				codeHL.mu.Unlock()
				if done {
					return colors(text)
				}
			case <-deadline:
				t.Fatalf("timed out waiting for code block highlight of %q", text)
			}
		}
	}

	assertSortedNonOverlapping := func(text string, spans []widget.TextColor) {
		t.Helper()
		for i, s := range spans {
			if s.Start < 0 || s.End > len(text) || s.Start >= s.End {
				t.Fatalf("invalid span %d: %+v (len=%d)", i, s, len(text))
			}
			if i > 0 && s.Start < spans[i-1].End {
				t.Fatalf("overlapping spans %d (%+v) and %d (%+v)", i-1, spans[i-1], i, s)
			}
		}
	}

	spanFor := func(text string, spans []widget.TextColor, needle string) (widget.TextColor, bool) {
		at := strings.Index(text, needle)
		if at < 0 {
			return widget.TextColor{}, false
		}
		for _, s := range spans {
			if s.Start == at && s.End == at+len(needle) {
				return s, true
			}
		}
		return widget.TextColor{}, false
	}

	// 1. JS + TS script blocks and a Go code block with a template placeholder.
	text := "Hello {{name}}\n```ts run\ninterface User { id: number }\nconst label: string = \"hi\";\n```\n```go\nfunc greet() string { return \"{{name}}\" }\n```\n"
	spans := await(text)
	assertSortedNonOverlapping(text, spans)

	// Script fence stays amber (DotWaiting), not overridden by comment tint.
	if s, ok := spanFor(text, spans, "```ts run"); !ok || s.Color != skin.DotWaiting {
		t.Fatalf("expected amber script fence, got ok=%v span=%+v", ok, s)
	}
	// TypeScript keyword and string inside the script block are syntax-highlighted.
	if s, ok := spanFor(text, spans, "const"); !ok || s.Color != captureColor("keyword", skin.Dark) {
		t.Fatalf("expected TS keyword highlight for const, got ok=%v span=%+v", ok, s)
	}
	if s, ok := spanFor(text, spans, `"hi"`); !ok || s.Color != captureColor("string", skin.Dark) {
		t.Fatalf("expected TS string highlight for \"hi\", got ok=%v span=%+v", ok, s)
	}
	// Go keyword highlighted, and {{name}} inside the Go block keeps its template placeholder color.
	if s, ok := spanFor(text, spans, "func"); !ok || s.Color != captureColor("keyword", skin.Dark) {
		t.Fatalf("expected Go keyword highlight for func, got ok=%v span=%+v", ok, s)
	}
	placeholderIdx := strings.LastIndex(text, "{{name}}")
	foundPlaceholder := false
	for _, s := range spans {
		if s.Start == placeholderIdx && s.End == placeholderIdx+len("{{name}}") && s.Color == skin.AccentBright {
			foundPlaceholder = true
		}
	}
	if !foundPlaceholder {
		t.Fatalf("expected {{name}} inside Go block to keep AccentBright color; spans=%+v", spans)
	}

	// 2. Switching theme to Light updates code token colors immediately.
	pal = skin.Light
	lightSpans := colors(text)
	assertSortedNonOverlapping(text, lightSpans)
	if s, ok := spanFor(text, lightSpans, "const"); !ok || s.Color != captureColor("keyword", skin.Light) {
		t.Fatalf("expected Light keyword highlight for const, got ok=%v span=%+v", ok, s)
	}

	// 3. Unclosed TS block (actively typing) still highlights live.
	typing := "```ts\nconst n: number = 42"
	typingSpans := await(typing)
	assertSortedNonOverlapping(typing, typingSpans)
	if s, ok := spanFor(typing, typingSpans, "const"); !ok || s.Color != captureColor("keyword", skin.Light) {
		t.Fatalf("expected live highlight for unclosed TS block, got ok=%v span=%+v", ok, s)
	}

	// 4. Markdown codeView injection handles ```ts run and ```js run info strings.
	md, ok := h.languageNamed("markdown")
	if !ok {
		t.Fatal("builtin markdown language missing")
	}
	mdWoke := make(chan struct{}, 8)
	ds := &docSyntax{h: h, lang: md, wake: func() { mdWoke <- struct{}{} }}
	doc := "```ts run\nconst answer: number = 42;\n```\n"
	mdSpans := awaitColors(t, ds, mdWoke, doc)
	constAt := strings.Index(doc, "const")
	foundConst := false
	for _, s := range mdSpans {
		if s.Start == constAt && s.End == constAt+len("const") && s.Color == captureColor("keyword", skin.Dark) {
			foundConst = true
		}
	}
	if !foundConst {
		t.Fatalf("expected markdown injection to highlight ```ts run; spans=%+v", mdSpans)
	}
}

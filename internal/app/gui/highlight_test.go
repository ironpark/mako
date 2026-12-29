package gui

import (
	"bytes"
	"errors"
	"image/color"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/syntax"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
)

// installTOML installs a Zed extension for TOML into dir, from the grammar
// and query the syntax package tests with.
func installTOML(t *testing.T, dir string) {
	t.Helper()
	ext := filepath.Join(dir, "toml")
	files := map[string]string{
		"extension.toml":             "id = \"toml\"\nname = \"TOML\"\nversion = \"0.1.0\"\nschema_version = 1\n\n[grammars.toml]\nrepository = \"x\"\n",
		"languages/toml/config.toml": "name = \"TOML\"\ngrammar = \"toml\"\npath_suffixes = [\"toml\", \"Cargo.lock\"]\nline_comments = [\"# \"]\n",
	}
	for name, body := range files {
		writeFile(t, filepath.Join(ext, name), []byte(body))
	}
	for from, to := range map[string]string{"toml.wasm": "grammars/toml.wasm", "highlights.scm": "languages/toml/highlights.scm"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "dev", "syntax", "testdata", "toml", from))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(ext, to), data)
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHighlightsWithAZedExtension(t *testing.T) {
	dir := t.TempDir()
	installTOML(t, dir)
	exts, err := (&zed.Store{Dir: dir}).Installed()
	if err != nil {
		t.Fatal(err)
	}
	h := newHighlighter()
	defer h.close()
	h.setLanguages(zed.Languages(exts))
	if _, ok := h.languageFor("/p/notes.txt", "hello"); ok {
		t.Fatal("a text file got a language")
	}
	l, ok := h.languageFor("/p/Cargo.lock", "")
	if !ok || l.Name != "TOML" || l.Comment != "# " {
		t.Fatalf("language %+v, %v", l, ok)
	}

	woke := make(chan struct{}, 8)
	d := &docSyntax{h: h, lang: l, wake: func() { woke <- struct{}{} }}
	text := "name = \"mako\" # hi\n"
	d.colors(text, skin.Dark)
	select {
	case <-woke:
	case <-time.After(10 * time.Second):
		t.Fatal("no spans")
	}
	spans := d.colors(text, skin.Dark)
	at := func(sub string) styleSpan {
		i := strings.Index(text, sub)
		for _, s := range spans {
			if s.Start <= i && i < s.End {
				return s
			}
		}
		t.Fatalf("nothing colours %q in %+v", sub, spans)
		return styleSpan{}
	}
	if c := at("mako").Color; c != captureColor("string", skin.Dark) {
		t.Fatalf("string coloured %v", c)
	}
	if c := at("# hi").Color; c != captureColor("comment", skin.Dark) {
		t.Fatalf("comment coloured %v", c)
	}

	// Typed into before it is parsed again, the colours move along.
	edited := "x" + text
	moved := d.colors(edited, skin.Dark)
	if len(moved) == 0 || moved[0].Start != spans[0].Start+1 {
		t.Fatalf("spans did not move: %+v", moved)
	}
}

func TestCaptureColorFallsBackByPrefix(t *testing.T) {
	if captureColor("function.method.call", skin.Dark) != captureColor("function", skin.Dark) {
		t.Fatal("no fallback to function")
	}
	if captureColor("variable", skin.Dark) != nil {
		t.Fatal("a plain variable got a colour")
	}
}

// awaitColors asks d for the colours of text until its worker has them.
func awaitColors(t *testing.T, d *docSyntax, woke chan struct{}, text string) []styleSpan {
	t.Helper()
	d.colors(text, skin.Dark)
	select {
	case <-woke:
	case <-time.After(20 * time.Second):
		t.Fatal("no spans")
	}
	return d.colors(text, skin.Dark)
}

// colorAt is the colour of the first byte of sub in text.
func colorAt(spans []styleSpan, text, sub string) color.Color {
	i := strings.Index(text, sub)
	for _, s := range spans {
		if s.Start <= i && i < s.End {
			return s.Color
		}
	}
	return nil
}

func TestBuiltinLanguagesAndInjections(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	l, ok := h.languageFor("/p/main.go", "")
	if !ok || l.Grammar != "go" || l.Comment != "// " {
		t.Fatalf("main.go: %+v, %v", l, ok)
	}
	if l, ok := h.languageFor("/p/run", "#!/usr/bin/env python3\n"); !ok || l.Grammar != "python" {
		t.Fatalf("a python script: %+v, %v", l, ok)
	}

	woke := make(chan struct{}, 64)
	wake := func() { woke <- struct{}{} }
	src := "package main\n\nfunc main() { return }\n"
	spans := awaitColors(t, &docSyntax{h: h, lang: l, wake: wake}, woke, src)
	if colorAt(spans, src, "func") != captureColor("keyword", skin.Dark) {
		t.Fatalf("func not a keyword: %+v", spans)
	}

	// Markdown colours a fenced block in its language, and its inline
	// text in markdown's inline grammar.
	md, _ := h.languageFor("/p/README.md", "")
	doc := "# Title\n\nSome `code` here.\n\n```go\nfunc f() {}\n```\n"
	spans = awaitColors(t, &docSyntax{h: h, lang: md, wake: wake}, woke, doc)
	if colorAt(spans, doc, "func") != captureColor("keyword", skin.Dark) {
		t.Fatalf("the fenced go is not coloured as go: %+v", spans)
	}
	if colorAt(spans, doc, "Title") == nil {
		t.Fatal("the heading has no colour")
	}
	if colorAt(spans, doc, "code") == nil {
		t.Fatal("the inline code has no colour")
	}

	// HTML, TOML, and SQL are now built-in via ggui/syntax/builtin.
	for _, tc := range []struct {
		path, src, token string
	}{
		{"/p/index.html", "<div class=\"hero\">hi</div>", "div"},
		{"/p/config.toml", "[server]\nname = \"mako\"\n", "\"mako\""},
		{"/p/query.sql", "SELECT id FROM users WHERE active = TRUE;", "SELECT"},
	} {
		gl, ok := h.languageFor(tc.path, "")
		if !ok {
			t.Fatalf("%s: no builtin language resolved", tc.path)
		}
		got := awaitColors(t, &docSyntax{h: h, lang: gl, wake: wake}, woke, tc.src)
		if colorAt(got, tc.src, tc.token) == nil {
			t.Fatalf("%s: %q has no highlight colour", tc.path, tc.token)
		}
	}
}

// A language is looked up, as the window's goroutine does, while a grammar
// is being compiled, and a second worker asking for that language waits
// for the one load.
func TestLookupsDoNotWaitOnACompile(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	l, _ := h.languageFor("/p/Main.java", "")
	h.rtMu.Lock() // a compile under way
	loads := make(chan *loadedLanguage, 2)
	for range 2 {
		go func() { ll, _ := h.load(l); loads <- ll }()
	}
	looked := make(chan bool)
	go func() {
		_, ok := h.languageFor("/p/x.py", "")
		_, named := h.languageNamed("go")
		looked <- ok && named
	}()
	select {
	case ok := <-looked:
		if !ok {
			t.Fatal("the languages were not found")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a lookup waited on a compile")
	}
	h.rtMu.Unlock()
	a, b := <-loads, <-loads
	if a != b || a.err != nil || a.query == nil {
		t.Fatalf("two loads: %p %p, %v", a, b, a.err)
	}
}

func TestCutSpanLeavesTheHoles(t *testing.T) {
	from := 0
	got := cutSpan(0, 10, [][2]int{{2, 4}, {6, 7}}, &from)
	if len(got) != 3 || got[0] != [2]int{0, 2} || got[1] != [2]int{4, 6} || got[2] != [2]int{7, 10} {
		t.Fatalf("got %v", got)
	}
}

func TestSetLanguagesInvalidatesZedExtensionCache(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir := t.TempDir()
	installTOML(t, dir)

	m := newModel(config.Default(), "")
	defer m.hl.close()
	woke := make(chan struct{}, 16)
	m.post = func(fn func()) {
		fn()
		select {
		case woke <- struct{}{}:
		default:
		}
	}

	exts, err := (&zed.Store{Dir: dir}).Installed()
	if err != nil {
		t.Fatal(err)
	}
	m.hl.setLanguages(zed.Languages(exts))
	m.ext.langGen = 1

	id := docTabID("local", "/p/Cargo.lock")
	signal.Set(m.layout.Docs, maps.Clone(map[string]docInfo{id: {Node: "local", Path: "/p/Cargo.lock"}}))

	docColors := m.docColors(id)
	colors := func(text string, pal skin.Palette) []styleSpan { return docColors(text, 0, len(text), pal) }
	text := "name = \"mako\" # hi\n"
	colors(text, skin.Dark)
	select {
	case <-woke:
	case <-time.After(10 * time.Second):
		t.Fatal("initial highlight did not complete")
	}
	spans := colors(text, skin.Dark)
	if c := colorAt(spans, text, "mako"); c != captureColor("string", skin.Dark) {
		t.Fatalf("initial string color = %v, want string capture", c)
	}

	// Update the extension's query on disk so strings map to @comment instead.
	writeFile(t, filepath.Join(dir, "toml", "languages", "toml", "highlights.scm"), []byte("(string) @comment\n"))
	exts, err = (&zed.Store{Dir: dir}).Installed()
	if err != nil {
		t.Fatal(err)
	}
	m.hl.setLanguages(zed.Languages(exts))
	m.ext.langGen++

	// Trigger docColors again; non-builtin docSyntax must refresh and pick up the new query.
	_ = colors(text, skin.Dark)
	deadline := time.Now().Add(10 * time.Second)
	for {
		spans = colors(text, skin.Dark)
		if colorAt(spans, text, "mako") == captureColor("comment", skin.Dark) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("updated extension query did not take effect: %+v", spans)
		}
		select {
		case <-woke:
		case <-time.After(20 * time.Millisecond):
		}
	}
	if signal.Peek(m.layout.Docs)[id].Path != "/p/Cargo.lock" {
		t.Fatal("unexpected doc state")
	}
}

// awaitIdle waits until d has nothing left to parse.
func awaitIdle(t *testing.T, d *docSyntax) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		d.mu.Lock()
		running := d.running
		d.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("still parsing")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTypingInAStringKeepsItsColour(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	l, _ := h.languageFor("/p/Main.java", "")
	d := &docSyntax{h: h, lang: l, wake: func() {}}
	text := "class X {\nString s = \"a long string literal\";\n}\n"
	d.colors(text, skin.Dark)
	awaitIdle(t, d)
	str := captureColor("string", skin.Dark)
	if c := colorAt(d.colors(text, skin.Dark), text, "literal"); c != str {
		t.Fatalf("the string is coloured %v", c)
	}

	// The worker waits for the runtime, so what shows is the colours moved.
	h.rtMu.Lock()
	h.mu.Lock()
	h.loaded = map[string]*loadedLanguage{}
	h.mu.Unlock()
	typed := strings.Replace(text, "long", "very long", 1)
	spans := d.colors(typed, skin.Dark)
	for _, sub := range []string{"a very", "very", "literal"} {
		if c := colorAt(spans, typed, sub); c != str {
			t.Errorf("typed into, %q of the string is coloured %v", sub, c)
		}
	}
	// Cut out and put back before any of it is parsed, it has its colours.
	d.colors(strings.Replace(text, "a long string literal", "", 1), skin.Dark)
	back := d.colors(text, skin.Dark)
	h.rtMu.Unlock()
	if c := colorAt(back, text, "literal"); c != str {
		t.Errorf("undone, the string is coloured %v", c)
	}
	awaitIdle(t, d)
	if c := colorAt(d.colors(text, skin.Dark), text, "literal"); c != str {
		t.Errorf("undone and parsed, the string is coloured %v", c)
	}
}

// Moved with an edit, every byte outside it keeps its colour, and the spans
// stay in order and apart.
func FuzzShiftSpans(f *testing.F) {
	f.Add("aabbb  cc", "aabb  cc")
	f.Add("aaaa", "aaxaa")
	f.Add("aabbcc", "aaxxcc")
	f.Add("a한한b", "a한글한b")
	f.Fuzz(func(t *testing.T, a, b string) {
		// Each run of a letter is a span, coloured by it.
		var spans []styleSpan
		for i := 0; i < len(a); i++ {
			if a[i] == ' ' {
				continue
			}
			if n := len(spans); n > 0 && spans[n-1].End == i && a[i-1] == a[i] {
				spans[n-1].End++
				continue
			}
			spans = append(spans, styleSpan{Start: i, End: i + 1, Color: color.Gray{Y: a[i]}})
		}
		e := editBetween(a, b)
		got := make([]color.Color, len(b))
		at := 0
		for _, s := range shiftSpans(spans, e) {
			if s.Start < at || s.End <= s.Start || s.End > len(b) {
				t.Fatalf("%q to %q: a span %d..%d after %d", a, b, s.Start, s.End, at)
			}
			for at = s.Start; at < s.End; at++ {
				got[at] = s.Color
			}
		}
		for i := range len(b) {
			if i >= e.StartByte && i < e.NewEndByte {
				continue
			}
			var want color.Color
			if b[i] != ' ' {
				want = color.Gray{Y: b[i]}
			}
			if got[i] != want {
				t.Fatalf("%q to %q: byte %d is %v, want %v", a, b, i, got[i], want)
			}
		}
	})
}

// A text whose query would run for minutes is given up, and shown in one
// colour; the texts beside it lose the runtime with it and are highlighted in
// a new one, as is the one that comes after.
func TestASlowTextDoesNotHoldUpTheOthers(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	doc := func(path string) *docSyntax {
		l, ok := h.languageFor(path, "")
		if !ok {
			t.Fatalf("no language for %s", path)
		}
		return &docSyntax{h: h, lang: l, wake: func() {}}
	}
	keyword := captureColor("keyword", skin.Dark)
	src := "class X { void f() {} }\n"
	slowText := src + strings.Repeat("(", 300<<10)
	prompt := "```go\nfunc g() {}\n```\n"

	before, slow, beside := doc("/p/a.java"), doc("/p/slow.java"), doc("/p/b.rb")
	before.colors(src, skin.Dark)
	awaitIdle(t, before)
	slow.colors(src, skin.Dark)
	awaitIdle(t, slow)
	if colorAt(slow.colors(src, skin.Dark), src, "class") != keyword {
		t.Fatal("class is no keyword")
	}
	rt := h.rt

	slow.colors(slowText, skin.Dark)
	rb := "def f\n  return 1\nend\n"
	beside.colors(rb, skin.Dark)
	code := &metaPromptCodeHighlighter{h: h}
	code.colors(prompt, skin.Dark)
	awaitIdle(t, slow)
	awaitIdle(t, beside)
	if got := slow.colors(slowText, skin.Dark); len(got) != 0 {
		t.Errorf("the slow text has %d colours", len(got))
	}
	if colorAt(beside.colors(rb, skin.Dark), rb, "def") != keyword {
		t.Error("the file beside it was not highlighted")
	}
	// One parsed before goes on in the new runtime, in the same language.
	typed := src + "\nclass Y {}\n"
	before.colors(typed, skin.Dark)
	awaitIdle(t, before)
	if colorAt(before.colors(typed, skin.Dark), typed, "class") != keyword {
		t.Error("a file edited after it was not highlighted")
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		if spans, _ := code.colors(prompt, skin.Dark); colorAt(spans, prompt, "func") == keyword {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the prompt beside it was not highlighted")
		}
	}
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	if h.rt == rt || h.rt.Err() != nil {
		t.Errorf("the runtime was not replaced: %v", h.rt.Err())
	}
}

// A grammar that crashes is turned off, alone: a file in it has no colours,
// while files in other languages continue to highlight normally.
func TestACrashingGrammarIsTurnedOff(t *testing.T) {
	h := newHighlighter()
	defer h.close()
	loads := 0
	var lang language
	for i := range h.langs {
		l := &h.langs[i]
		if l.Grammar != "ruby" {
			continue
		}
		wasm := l.wasm
		l.wasm = func() ([]byte, error) {
			loads++
			b, err := wasm()
			// Its scanner calls a function the runtime lacks.
			return bytes.Replace(b, []byte("calloc"), []byte("CALLOC"), 1), err
		}
		lang = *l
	}
	block := "def f(x)\n  return \"a\"\nend\n"
	f := &docSyntax{h: h, lang: lang, wake: func() {}}
	f.colors(block, skin.Dark)
	awaitIdle(t, f)
	if got := f.colors(block, skin.Dark); len(got) != 0 {
		t.Fatalf("a file in it has the colours %+v", got)
	}
	if _, err := h.load(lang); !errors.Is(err, syntax.ErrTrap) || loads != 1 {
		t.Fatalf("loaded %d times, now with %v", loads, err)
	}
	javaLang, _ := h.languageFor("/p/App.java", "")
	javaSrc := "class App { void run() {} }\n"
	jd := &docSyntax{h: h, lang: javaLang, wake: func() {}}
	jd.colors(javaSrc, skin.Dark)
	awaitIdle(t, jd)
	if colorAt(jd.colors(javaSrc, skin.Dark), javaSrc, "class") != captureColor("keyword", skin.Dark) {
		t.Fatal("other languages did not recover after a grammar crashed")
	}
}

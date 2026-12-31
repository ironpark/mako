package gui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	ggcodesyn "github.com/ggstaxx/ggcode/syntax"
	ggcodets "github.com/ggstaxx/ggcode/treesitter"
	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/syntax"
	"github.com/ironpark/mako/internal/dev/syntax/builtin"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
)

// Highlighting: a file is parsed with the tree-sitter grammar of its
// language and coloured by the language's highlight query, and the parts
// in another language, as a fenced code block or a script in HTML, by
// that one's, as its injection query finds them. The languages come from
// the Zed extensions installed, which carry their grammars as wasm, and
// from the ones mako ships for the languages Zed builds in. Parsing runs
// on a worker, again after each edit from the tree before it, and only the
// text around what shows is queried; until it is done the editor shows the
// colours from before, moved along with the edit.

// language is a language the editor can highlight.
type language struct {
	Key        string // where it is from and its name, unique
	Name       string
	Grammar    string // as in tree_sitter_<Grammar>
	Comment    string // its line comment
	TabSize    int    // 0 is the editor's default
	gguiKey    string // non-empty when backed by ggui/syntax/builtin (wasm2go)
	wasm       func() ([]byte, error)
	highlights func() (string, error)
	injections func() (string, error)
	// matches is a Zed language's test of a file's name and first line;
	// a builtin one, nil, is found through ggui/syntax/builtin or builtin.ForPath,
	// and firstLine is its test of a script's first line.
	matches   func(name, firstLine string) bool
	firstLine *regexp.Regexp
}

// zedLanguage is a language from an installed Zed extension.
func zedLanguage(l zed.Language) language {
	return language{
		Key: "zed:" + l.Extension + "/" + l.Config.Name, Name: l.Config.Name, Grammar: l.Config.Grammar,
		Comment: l.Config.Comment(), TabSize: l.Config.TabSize,
		wasm:       func() ([]byte, error) { return os.ReadFile(l.Grammar) },
		highlights: func() (string, error) { return l.Query("highlights") },
		injections: func() (string, error) { return l.Query("injections") },
		matches:    l.Matches,
	}
}

// builtinLanguages are the languages mako ships: ggcode/treesitter's
// 18 ahead-of-time compiled tree-sitter languages plus mako's extra wasmtime
// grammars (Dockerfile, Java, Ruby, PHP).
func builtinLanguages() []language {
	var out []language
	for _, key := range ggcodets.Languages() {
		cfg, ok := ggcodets.Lookup(ggcodesyn.DocumentSpec{Language: key})
		if !ok {
			continue
		}
		out = append(out, language{
			Key:     "builtin:" + cfg.Key,
			Name:    cfg.Info.Name,
			Grammar: cfg.Key,
			Comment: cfg.Comment,
			TabSize: cfg.TabSize,
			gguiKey: cfg.Key,
		})
	}
	for _, l := range builtin.Languages() {
		lang := language{
			Key: "builtin:" + l.Grammar, Name: l.Name, Grammar: l.Grammar, Comment: l.LineComment,
			wasm:       l.Wasm,
			highlights: func() (string, error) { return l.Highlights, nil },
			injections: func() (string, error) { return l.Injections, nil },
		}
		if l.FirstLine != "" {
			lang.firstLine = regexp.MustCompile(l.FirstLine)
		}
		out = append(out, lang)
	}
	return out
}

// gguiBuiltinEngine highlights the open files. The shared ggcodets.Registry
// gives a parse up after half a second, which a large file takes on a slow or
// busy machine, and a file given up stays without colours. A file is parsed
// on its own worker, where nothing waits for it, so what bounds a parse here
// is its steps alone, the same on every machine.
var gguiBuiltinEngine = sync.OnceValue(func() *ggcodets.Engine {
	return ggcodets.NewEngine(ggcodets.WithTimeout(0), ggcodets.WithWorkers(2))
})

// gguiTokenNames maps each ggcode/syntax.Token index to the capture name
// expected by Mako's One Dark / One Light syntaxColors table.
var gguiTokenNames = [...]string{
	ggcodesyn.TokenPlain:        "",
	ggcodesyn.TokenComment:      "comment",
	ggcodesyn.TokenKeyword:      "keyword",
	ggcodesyn.TokenOperator:     "operator",
	ggcodesyn.TokenPunctuation:  "punctuation",
	ggcodesyn.TokenString:       "string",
	ggcodesyn.TokenStringEscape: "string.escape",
	ggcodesyn.TokenNumber:       "number",
	ggcodesyn.TokenConstant:     "constant",
	ggcodesyn.TokenType:         "type",
	ggcodesyn.TokenFunction:     "function",
	ggcodesyn.TokenMethod:       "method",
	ggcodesyn.TokenProperty:     "property",
	ggcodesyn.TokenVariable:     "",
	ggcodesyn.TokenParameter:    "variable.parameter",
	ggcodesyn.TokenTag:          "tag",
	ggcodesyn.TokenAttribute:    "attribute",
	ggcodesyn.TokenNamespace:    "namespace",
	ggcodesyn.TokenDiffAdd:      "diff.plus",
	ggcodesyn.TokenDiffDelete:   "diff.minus",
	ggcodesyn.TokenHeading:      "text.title",
	ggcodesyn.TokenEmphasis:     "emphasis",
	ggcodesyn.TokenStrong:       "emphasis.strong",
	ggcodesyn.TokenLink:         "link_uri",
	ggcodesyn.TokenCode:         "text.literal",
}

func gguiHighlightLayer(key, text string, from, to int) (hlLayer, error) {
	spans, err := gguiBuiltinEngine().HighlightRange(key, text, from, to)
	if err != nil {
		return hlLayer{}, err
	}
	caps := make([]syntax.Capture, 0, len(spans))
	for _, s := range spans {
		if int(s.Token) >= len(gguiTokenNames) || gguiTokenNames[s.Token] == "" {
			continue
		}
		caps = append(caps, syntax.Capture{
			Start: s.Start,
			End:   s.End,
			Index: int(s.Token),
		})
	}
	return hlLayer{spans: caps, names: gguiTokenNames[:]}, nil
}

// extensionsDir is where the Zed extensions are installed.
func extensionsDir() string {
	dir, err := config.ExtensionsDir()
	if err != nil {
		return ""
	}
	return dir
}

// highlighter parses and colours the open files. It is shared by the
// window's documents and safe for use from their workers.
type highlighter struct {
	// mu guards langs and loaded, and is held a moment only: a language
	// looked up, as the window's goroutine does, never waits on a grammar
	// being compiled. rtMu is held while one is, and guards rt.
	mu     sync.Mutex
	langs  []language
	loaded map[string]*loadedLanguage // by Key
	rtMu   sync.Mutex
	rt     *syntax.Runtime // made on first use, and again once one is lost
	rtErr  error
	trees  treeStore
}

// loadedLanguage is a language's grammar loaded into the runtime, with its
// queries. Its fields are set before ready is closed.
type loadedLanguage struct {
	ready      chan struct{}
	rt         *syntax.Runtime // the one it is loaded into
	lang       *syntax.Language
	query      *syntax.Query
	injections *syntax.Query // nil without any
	err        error
}

func newHighlighter() *highlighter {
	return &highlighter{loaded: map[string]*loadedLanguage{}, langs: builtinLanguages()}
}

// setLanguages replaces the languages files are matched against: the Zed
// extensions' first, then the built-in ones.
func (h *highlighter) setLanguages(zl []zed.Language) {
	var langs []language
	for _, l := range zl {
		if l.Grammar != "" {
			langs = append(langs, zedLanguage(l))
		}
	}
	langs = append(langs, builtinLanguages()...)
	h.mu.Lock()
	h.langs = langs
	for k := range h.loaded {
		if !strings.HasPrefix(k, "builtin:") {
			delete(h.loaded, k)
		}
	}
	h.mu.Unlock()
}

// languageFor is the language of a file, by its name or its first line.
func (h *highlighter) languageFor(path, text string) (language, bool) {
	first, _, _ := strings.Cut(text, "\n")
	h.mu.Lock()
	langs := h.langs
	h.mu.Unlock()
	return match(langs, baseName(path), first)
}

// match finds the language for a file name, or failing that for a first
// line: a Zed extension's before a builtin one.
func match(langs []language, name, first string) (language, bool) {
	for _, l := range langs {
		if l.matches != nil && l.matches(name, "") {
			return l, true
		}
	}
	if cfg, ok := ggcodets.Lookup(ggcodesyn.DocumentSpec{Path: name}); ok && !cfg.InternalOnly {
		for _, l := range langs {
			if l.matches == nil && l.gguiKey == cfg.Key {
				return l, true
			}
		}
	}
	if b, ok := builtin.ForPath(name); ok {
		for _, l := range langs {
			if l.matches == nil && l.Grammar == b.Grammar {
				return l, true
			}
		}
	}
	if first == "" {
		return language{}, false
	}
	for _, l := range langs {
		if l.matches != nil && l.matches(name, first) {
			return l, true
		}
	}
	if cfg, ok := ggcodets.Lookup(ggcodesyn.DocumentSpec{FirstLine: first}); ok && !cfg.InternalOnly {
		for _, l := range langs {
			if l.matches == nil && l.gguiKey == cfg.Key {
				return l, true
			}
		}
	}
	for _, l := range langs {
		if l.firstLine != nil && l.firstLine.MatchString(first) {
			return l, true
		}
	}
	return language{}, false
}

// languageNamed is the language an injection names: by its grammar or
// its name, or as a file extension, as a fenced code block's "py" does.
func (h *highlighter) languageNamed(name string) (language, bool) {
	h.mu.Lock()
	langs := h.langs
	h.mu.Unlock()
	for _, l := range langs {
		if strings.EqualFold(l.Grammar, name) || strings.EqualFold(l.Name, name) {
			return l, true
		}
	}
	if cfg, ok := ggcodets.Lookup(ggcodesyn.DocumentSpec{Language: name}); ok && !cfg.InternalOnly {
		for _, l := range langs {
			if l.matches == nil && l.gguiKey == cfg.Key {
				return l, true
			}
		}
	}
	return match(langs, "x."+strings.ToLower(name), "")
}

// syntaxFor is a new document's highlighting in a language.
func (m *model) syntaxFor(l language) *docSyntax {
	return &docSyntax{h: m.hl, lang: l, wake: m.wake}
}

// load is a language ready to parse with, loading it the first time, and
// again when the runtime it was in is lost. A worker asking for a language
// another is loading waits for that load.
func (h *highlighter) load(l language) (*loadedLanguage, error) {
	h.mu.Lock()
	for ll := h.loaded[l.Key]; ll != nil; ll = h.loaded[l.Key] {
		h.mu.Unlock()
		<-ll.ready
		if ll.err != nil || ll.rt.Err() == nil {
			return ll, ll.err
		}
		h.mu.Lock()
		if h.loaded[l.Key] == ll {
			delete(h.loaded, l.Key)
		}
	}
	ll := &loadedLanguage{ready: make(chan struct{})}
	h.loaded[l.Key] = ll
	h.mu.Unlock()
	defer close(ll.ready)
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	for {
		if ll.rt, ll.err = h.runtime(); ll.err != nil {
			return ll, ll.err
		}
		// A parse in another language can lose the runtime meanwhile.
		if ll.err = ll.load(l); !errors.Is(ll.err, syntax.ErrLost) {
			break
		}
	}
	if ll.err != nil {
		log.Printf("mako: highlighting %s: %v", l.Name, ll.err)
	}
	return ll, ll.err
}

// runtime is the runtime to load languages into: a new one after the last
// is lost. Callers hold rtMu.
func (h *highlighter) runtime() (*syntax.Runtime, error) {
	if h.rt != nil && h.rt.Err() != nil {
		h.rt.Close()
		h.rt = nil
	}
	if h.rt == nil && h.rtErr == nil {
		h.rt, h.rtErr = syntax.NewRuntime(context.Background())
	}
	return h.rt, h.rtErr
}

// load loads the grammar of l and its queries into ll's runtime.
func (ll *loadedLanguage) load(l language) error {
	wasm, err := l.wasm()
	if err != nil {
		return err
	}
	if ll.lang, err = ll.rt.LoadLanguage(l.Grammar, wasm); err != nil {
		return err
	}
	src, err := l.highlights()
	if err != nil {
		return err
	}
	if ll.query, err = ll.lang.NewQuery(src); err != nil {
		return err
	}
	// A language highlights without its injections if they do not
	// compile, as when they name a node its grammar lacks.
	if inj, err := l.injections(); err == nil && strings.TrimSpace(inj) != "" {
		if ll.injections, err = ll.lang.NewQuery(inj); lost(err) {
			return err
		} else if err != nil {
			log.Printf("mako: injections of %s: %v", l.Name, err)
		}
	}
	return nil
}

// lost reports whether a call ended with the runtime no longer usable,
// whether by its own doing or another's.
func lost(err error) bool {
	return errors.Is(err, syntax.ErrLost) || errors.Is(err, syntax.ErrTimeout) || errors.Is(err, syntax.ErrTrap)
}

// disable turns a language off whose grammar crashed, so the texts in it do
// not take the runtime from the others again and again. The extensions
// being read again gives one of theirs another try.
func (h *highlighter) disable(l language, err error) {
	log.Printf("mako: highlighting %s turned off: %v", l.Name, err)
	ll := &loadedLanguage{ready: make(chan struct{}), err: err}
	close(ll.ready)
	h.mu.Lock()
	h.loaded[l.Key] = ll
	h.mu.Unlock()
}

func (h *highlighter) close() {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	h.rtErr = syntax.ErrClosed
	if h.rt != nil {
		h.rt.Close()
	}
}

// spans is what ll's highlights colour of the bytes [from, to) of src,
// parsed as tree.
func (ll *loadedLanguage) spans(tree *syntax.Tree, src []byte, from, to int) ([]syntax.Capture, error) {
	caps, err := ll.query.Captures(tree, src, from, to)
	if err != nil {
		return nil, err
	}
	// What a node that goes on outside is coloured there is not known: the
	// nodes in it were not asked for.
	spans := syntax.Spans(caps)
	out := spans[:0]
	for _, s := range spans {
		s.Start, s.End = max(s.Start, from), min(s.End, to)
		if s.Start < s.End {
			out = append(out, s)
		}
	}
	return out, nil
}

// highlight is all of src in a language, without its injections.
func (h *highlighter) highlight(l language, src []byte) (hlLayer, error) {
	if l.gguiKey != "" {
		return gguiHighlightLayer(l.gguiKey, string(src), 0, len(src))
	}
	for {
		ll, err := h.load(l)
		if err != nil {
			return hlLayer{}, err
		}
		layer := hlLayer{names: ll.query.CaptureNames()}
		tree, err := ll.lang.Parse(src, nil)
		if err == nil {
			layer.spans, err = ll.spans(tree, src, 0, len(src))
			tree.Close()
		}
		switch {
		case errors.Is(err, syntax.ErrLost):
			continue // by another text: once more, in a new runtime
		case errors.Is(err, syntax.ErrTrap):
			h.disable(l, err)
		}
		return layer, err
	}
}

// hlLayer is the highlighting of one language in a file: the file's own,
// or a part of it another language was injected into.
type hlLayer struct {
	depth int // 0 for the file's own language
	spans []syntax.Capture
	names []string // its query's capture names
}

// Bounds on injections, so a file of many fenced blocks or a deep nest of
// them stays quick to highlight.
const (
	maxInjections = 2000
	maxDepth      = 2
)

// inject highlights the parts of the bytes [from, to) of src, parsed as tree
// with ll, that its injection query puts in another language, and theirs in
// turn. A part that cannot be is left out; the error is of the runtime lost,
// and tree with it.
func (h *highlighter) inject(ll *loadedLanguage, tree *syntax.Tree, src []byte, from, to, depth int, out []hlLayer) ([]hlLayer, error) {
	q := ll.injections
	if q == nil || depth >= maxDepth {
		return out, nil
	}
	ms, err := q.Matches(tree, src, from, to)
	if err != nil {
		return out, err
	}
	content, named := q.CaptureIndex("injection.content"), q.CaptureIndex("injection.language")
	for _, m := range ms {
		if len(out) >= maxInjections {
			break
		}
		props := q.PatternProperties(m.Pattern)
		if _, combined := props["injection.combined"]; combined {
			continue // pieces parsed as one document, as PHP's HTML is
		}
		name, a, b := props["injection.language"], -1, -1
		for _, c := range m.Captures {
			switch c.Index {
			case content:
				a, b = c.Start, c.End
			case named:
				if fields := strings.Fields(string(src[c.Start:c.End])); len(fields) > 0 {
					name = fields[0]
				}
			}
		}
		if a < 0 || b <= a || name == "" || b <= from || a >= to {
			continue
		}
		l, ok := h.languageNamed(name)
		if !ok {
			continue
		}
		sub, err := h.load(l)
		if err != nil {
			continue
		}
		own, err := h.injected(l, sub, src[a:b], max(from-a, 0), min(to, b)-a, depth+1)
		if lost(err) {
			return out, err
		}
		// From the part's start to the file's.
		for _, in := range own {
			for i := range in.spans {
				in.spans[i].Start += a
				in.spans[i].End += a
			}
			out = append(out, in)
		}
	}
	return out, nil
}

// injected is the layers of the bytes [from, to) of a part of a file in
// language l, and of those injected into it.
func (h *highlighter) injected(l language, ll *loadedLanguage, part []byte, from, to, depth int) ([]hlLayer, error) {
	tree, err := ll.lang.Parse(part, nil)
	if err != nil {
		return nil, h.blame(l, err)
	}
	defer tree.Close()
	spans, err := ll.spans(tree, part, from, to)
	if err != nil {
		return nil, h.blame(l, err)
	}
	layers, err := h.inject(ll, tree, part, from, to, depth, []hlLayer{{depth: depth, spans: spans, names: ll.query.CaptureNames()}})
	return layers, h.blame(l, err)
}

// blame turns l off if err is of its grammar crashing. The file the part is
// in can be highlighted without it then, so to that the runtime is only
// lost.
func (h *highlighter) blame(l language, err error) error {
	if !errors.Is(err, syntax.ErrTrap) {
		return err
	}
	h.disable(l, err)
	return fmt.Errorf("%w: %v", syntax.ErrLost, err)
}

// Bounds on what an edit costs.
const (
	// hlMargin is how many bytes are highlighted before and after the ones
	// asked for. Coming within half of it of the end asks for more, so
	// scrolling does not reach text without its colours.
	hlMargin = 16 << 10
	// settleAfter is how long a text stays as it is before it is parsed
	// from its start; see docSyntax.settle.
	settleAfter = 500 * time.Millisecond
)

// docSyntax is one open file's highlighting: what its worker parses, and
// the layers it last found.
type docSyntax struct {
	h    *highlighter
	lang language
	wake func() // asks for a frame, once spans are ready

	mu      sync.Mutex
	want    hlRequest // the latest asked for
	done    hlRequest // the latest answered
	running bool
	got     *highlighted
	failed  bool
	timer   *time.Timer // runs settle, while there is a reason to

	// On the window's goroutine: got's layers coloured for a palette, and
	// moved along to the text last painted.
	painted struct {
		from *highlighted
		text string
		pal  string
		out  []styleSpan
	}
}

// hlRequest is the bytes [from, to) of a text, to be highlighted.
type hlRequest struct {
	text     string
	from, to int
	settled  bool // from a tree no edit went into
}

// highlighted is what the bytes [from, to) of src are coloured.
type highlighted struct {
	src      string
	from, to int
	layers   []hlLayer // the file's own first
}

func (a *highlighted) equal(b *highlighted) bool {
	return a.from == b.from && a.to == b.to && a.src == b.src && slices.EqualFunc(a.layers, b.layers, func(a, b hlLayer) bool {
		return a.depth == b.depth && slices.Equal(a.spans, b.spans) && slices.Equal(a.names, b.names)
	})
}

// request asks for the spans of the bytes [from, to) of text, and some
// around them, parsed on the worker.
func (d *docSyntax) request(text string, from, to int) {
	around := func(margin int) (int, int) { return max(from-margin, 0), min(to+margin, len(text)) }
	d.mu.Lock()
	defer d.mu.Unlock()
	if lo, hi := around(hlMargin / 2); d.failed || text == d.want.text && d.want.from <= lo && hi <= d.want.to {
		return
	}
	d.want = hlRequest{text: text}
	d.want.from, d.want.to = around(hlMargin)
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if !d.running {
		d.running = true
		go d.work()
	}
}

// settle parses the text again from its start once it has not changed for a
// while. A tree edited into can differ from the one its text alone gives:
// tree-sitter recovers from an error by what it had, and some grammars'
// scanners keep state it cannot see. So the colours while typing are quick,
// and what is left in the end does not depend on how the text came to be.
func (d *docSyntax) settle() {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return
	}
	d.want.settled, d.running = true, true
	d.mu.Unlock()
	d.work()
}

// work answers requests until it has caught up with them, each from the
// tree before.
func (d *docSyntax) work() {
	last := d.h.trees.take(d)
	for {
		d.mu.Lock()
		want := d.want
		if d.failed || want == d.done {
			d.running = false
			if last != nil && !last.settled {
				d.timer = time.AfterFunc(settleAfter, d.settle)
			}
			// Before the next worker looks for it.
			dropped := d.h.trees.put(d, last)
			d.mu.Unlock()
			for _, p := range dropped {
				p.tree.Close() // which can wait for the runtime
			}
			return
		}
		d.mu.Unlock()

		next, layers, err := d.parse(want, last)
		if last != nil && last != next {
			last.tree.Close()
		}
		last = next
		if errors.Is(err, syntax.ErrLost) {
			continue // by another text: from the start, in a new runtime
		}
		// A text that cannot be highlighted is shown in one colour.
		got := &highlighted{src: want.text, from: want.from, to: want.to, layers: layers}
		d.mu.Lock()
		d.done, d.failed = want, err != nil
		same := d.got != nil && d.got.equal(got)
		if !same {
			d.got = got
		}
		d.mu.Unlock()
		if !same && !errors.Is(err, syntax.ErrClosed) {
			d.wake()
		}
	}
}

// parse is the layers of what is wanted and the text's tree: last, the one
// before, if it is the text's already, or one parsed from it. There is no
// tree with an error.
func (d *docSyntax) parse(want hlRequest, last *parsedText) (*parsedText, []hlLayer, error) {
	if d.lang.gguiKey != "" {
		layer, err := gguiHighlightLayer(d.lang.gguiKey, want.text, want.from, want.to)
		if err != nil {
			return nil, nil, err
		}
		return nil, []hlLayer{layer}, nil
	}
	ll, err := d.h.load(d.lang)
	if err != nil {
		return nil, nil, err
	}
	src := []byte(want.text)
	p := last
	switch {
	case last == nil || last.ll != ll || want.settled && !last.settled:
		p = &parsedText{ll: ll, src: want.text, settled: true}
		p.tree, err = ll.lang.Parse(src, nil)
	case last.src != want.text:
		p = &parsedText{ll: ll, src: want.text}
		last.tree.Edit(editBetween(last.src, want.text))
		p.tree, err = ll.lang.Parse(src, last.tree)
	}
	if err != nil {
		return nil, nil, d.blame(err)
	}
	spans, err := ll.spans(p.tree, src, want.from, want.to)
	layers := []hlLayer{{spans: spans, names: ll.query.CaptureNames()}}
	if err == nil {
		layers, err = d.h.inject(ll, p.tree, src, want.from, want.to, 0, layers)
	}
	if err != nil {
		if p != last {
			p.tree.Close()
		}
		return nil, nil, d.blame(err)
	}
	return p, layers, nil
}

// parsedText is a text's tree, kept to parse the next one from.
type parsedText struct {
	ll      *loadedLanguage
	tree    *syntax.Tree
	src     string
	settled bool // parsed from its start
}

// Bounds on the trees kept, which take many times their text in the
// runtime's memory. A text whose tree is dropped is parsed from its start at
// its next edit.
const (
	maxTrees     = 16
	maxTreeBytes = 8 << 20 // of the texts
)

// treeStore keeps the trees of the texts parsed last between their workers.
// A file closed leaves its tree here until others push it out.
type treeStore struct {
	mu   sync.Mutex
	kept []keptTree // the latest last
}

type keptTree struct {
	of *docSyntax
	*parsedText
}

// take takes d's tree out, or nil.
func (s *treeStore) take(d *docSyntax) *parsedText {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.kept, func(k keptTree) bool { return k.of == d })
	if i < 0 {
		return nil
	}
	p := s.kept[i].parsedText
	s.kept = slices.Delete(s.kept, i, i+1)
	return p
}

// put keeps p, if any, for d, and returns what it pushed out, to be closed.
func (s *treeStore) put(d *docSyntax, p *parsedText) (dropped []*parsedText) {
	if p == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kept = append(s.kept, keptTree{of: d, parsedText: p})
	size := 0
	for _, k := range s.kept {
		size += len(k.src)
	}
	n := 0
	for ; len(s.kept)-n > maxTrees || size > maxTreeBytes; n++ {
		size -= len(s.kept[n].src)
		dropped = append(dropped, s.kept[n].parsedText)
	}
	s.kept = slices.Delete(s.kept, 0, n)
	return dropped
}

// blame turns the file's language off if err is of its grammar crashing.
func (d *docSyntax) blame(err error) error {
	if errors.Is(err, syntax.ErrTrap) {
		d.h.disable(d.lang, err)
	}
	return err
}

// colors is the colours for text under a palette, all of it.
func (d *docSyntax) colors(text string, pal skin.Palette) []styleSpan {
	return d.colorsIn(text, 0, len(text), pal)
}

// colorsIn is the editor's colours for text under a palette, those of its
// bytes [from, to) at least: the layers last found, moved along with any
// edit made since.
func (d *docSyntax) colorsIn(text string, from, to int, pal skin.Palette) []styleSpan {
	d.request(text, from, to)
	d.mu.Lock()
	got := d.got
	d.mu.Unlock()
	if got == nil {
		return nil
	}
	p := &d.painted
	// Text that is back to the one parsed takes its colours whole again,
	// not what moving them there and back left of them.
	if p.from != got || p.pal != pal.Name || text == got.src && p.text != text {
		p.out = colorLayers(got.layers, pal)
		p.from, p.text, p.pal = got, got.src, pal.Name
	}
	if p.text != text {
		p.out = shiftSpans(p.out, editBetween(p.text, text))
		p.text = text
	}
	return p.out
}

// colorLayers flattens the layers into the editor's spans, in order. A
// layer injected into another colours over it where it has a colour of
// its own, and leaves it showing where it has none, as a heading's
// inline text keeps the heading's.
func colorLayers(layers []hlLayer, pal skin.Palette) []styleSpan {
	type colored struct {
		depth int
		spans []styleSpan
	}
	all := make([]colored, len(layers))
	deepest := 0
	for i, l := range layers {
		all[i].depth = l.depth
		deepest = max(deepest, l.depth)
		// Each capture's colour, looked up once for the layer.
		byIndex := make([]color.Color, len(l.names))
		for j, name := range l.names {
			byIndex[j] = captureColor(name, pal)
		}
		for _, s := range l.spans {
			if c := byIndex[s.Index]; c != nil {
				all[i].spans = append(all[i].spans, styleSpan{Start: s.Start, End: s.End, Color: c})
			}
		}
	}
	if deepest == 0 && len(all) == 1 && all[0].spans != nil {
		return all[0].spans // one layer, in order already
	}
	// What the layers deeper than each depth colour, which cuts that
	// depth's spans.
	holes := make([][][2]int, deepest+1)
	for d := range holes {
		var rs [][2]int
		for _, c := range all {
			if c.depth > d {
				for _, s := range c.spans {
					rs = append(rs, [2]int{s.Start, s.End})
				}
			}
		}
		holes[d] = mergeRanges(rs)
	}
	out := []styleSpan{}
	for _, c := range all {
		from := 0
		for _, s := range c.spans {
			for _, piece := range cutSpan(s.Start, s.End, holes[c.depth], &from) {
				out = append(out, styleSpan{Start: piece[0], End: piece[1], Color: s.Color})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b styleSpan) int { return a.Start - b.Start })
	return out
}

// mergeRanges sorts ranges and joins those that meet.
func mergeRanges(rs [][2]int) [][2]int {
	slices.SortFunc(rs, func(a, b [2]int) int { return a[0] - b[0] })
	out := rs[:0]
	for _, r := range rs {
		if n := len(out); n > 0 && r[0] <= out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], r[1])
			continue
		}
		out = append(out, r)
	}
	return out
}

// cutSpan is [start, end) without the holes, which are sorted; *from is
// the first hole that can still meet a span, as spans come in order.
func cutSpan(start, end int, holes [][2]int, from *int) [][2]int {
	for *from < len(holes) && holes[*from][1] <= start {
		*from++
	}
	at := start
	var out [][2]int
	for i := *from; i < len(holes) && holes[i][0] < end; i++ {
		if holes[i][0] > at {
			out = append(out, [2]int{at, holes[i][0]})
		}
		at = max(at, holes[i][1])
	}
	if at < end {
		out = append(out, [2]int{at, end})
	}
	return out
}

// editBetween is the edit that turns a into b: what lies between their
// common start and their common end.
func editBetween(a, b string) syntax.InputEdit {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	return syntax.InputEdit{
		StartByte: pre, OldEndByte: len(a) - suf, NewEndByte: len(b) - suf,
		StartPoint: pointAt(a, pre), OldEndPoint: pointAt(a, len(a)-suf), NewEndPoint: pointAt(b, len(b)-suf),
	}
}

// pointAt is the row and byte column of offset i in s.
func pointAt(s string, i int) syntax.Point {
	row := strings.Count(s[:i], "\n")
	col := i - (strings.LastIndexByte(s[:i], '\n') + 1)
	return syntax.Point{Row: row, Column: col}
}

// shiftSpans moves spans along with an edit: what is after it moves by its
// length and what it replaced is dropped. A span with text on both sides of
// it, as a comment typed into, takes in what was put there.
func shiftSpans(spans []styleSpan, e syntax.InputEdit) []styleSpan {
	delta := e.NewEndByte - e.OldEndByte
	out := make([]styleSpan, 0, len(spans))
	for _, s := range spans {
		before, after := s.Start < e.StartByte, s.End > e.OldEndByte
		switch {
		case s.End <= e.StartByte:
		case s.Start >= e.OldEndByte:
			s.Start += delta
			s.End += delta
		case before && after:
			s.End += delta
		case before:
			s.End = e.StartByte
		case after:
			s.Start = e.NewEndByte
			s.End += delta
		default:
			continue
		}
		out = append(out, s)
	}
	return out
}

// Colours ---------------------------------------------------------------------------

// syntaxColors are the colours of the highlight captures, after Zed's One
// themes, by the capture's name and its prefixes: "function.method.call"
// takes "function.method", else "function".
var syntaxColors = map[bool]map[string]uint32{
	true: { // dark
		"comment": 0x7A8180, "comment.doc": 0x878E8D,
		"keyword": 0xB477CF, "operator": 0x9AA0A6, "punctuation": 0x9AA0A6,
		"string": 0xA1C181, "string.escape": 0x56B6C2, "string.regex": 0x56B6C2, "string.special": 0x56B6C2,
		"character": 0xA1C181, "escape": 0x56B6C2,
		"number": 0xBF956A, "boolean": 0xBF956A, "constant": 0xBF956A, "constant.builtin": 0xBF956A,
		"function": 0x73ADE9, "constructor": 0x73ADE9, "method": 0x73ADE9,
		"type": 0x6EB4BF, "type.builtin": 0x6EB4BF, "namespace": 0xD8DEE4, "module": 0xD8DEE4,
		"variable.special": 0xD07277, "variable.builtin": 0xD07277, "variable.parameter": 0xD8DEE4,
		"property": 0xD07277, "field": 0xD07277, "attribute": 0xBF956A, "label": 0x73ADE9,
		"tag": 0xD07277, "title": 0xD07277, "emphasis": 0x73ADE9, "emphasis.strong": 0xBF956A,
		"text.title": 0xD07277, "text.literal": 0xA1C181, "text.uri": 0x6EB4BF, "text.reference": 0x73ADE9,
		"link_text": 0x73ADE9, "link_uri": 0x6EB4BF, "embedded": 0xD8DEE4,
		"preproc": 0xB477CF, "diff.plus": 0xA1C181, "diff.minus": 0xD07277,
	},
	false: { // light
		"comment": 0x8E9096, "comment.doc": 0x7E8086,
		"keyword": 0xA626A4, "operator": 0x5C5F66, "punctuation": 0x5C5F66,
		"string": 0x50A14F, "string.escape": 0x0184BC, "string.regex": 0x0184BC, "string.special": 0x0184BC,
		"character": 0x50A14F, "escape": 0x0184BC,
		"number": 0x986801, "boolean": 0x986801, "constant": 0x986801, "constant.builtin": 0x986801,
		"function": 0x4078F2, "constructor": 0x4078F2, "method": 0x4078F2,
		"type": 0xC18401, "type.builtin": 0xC18401, "namespace": 0x383A42, "module": 0x383A42,
		"variable.special": 0xE45649, "variable.builtin": 0xE45649, "variable.parameter": 0x383A42,
		"property": 0xE45649, "field": 0xE45649, "attribute": 0x986801, "label": 0x4078F2,
		"tag": 0xE45649, "title": 0xE45649, "emphasis": 0x4078F2, "emphasis.strong": 0x986801,
		"text.title": 0xE45649, "text.literal": 0x50A14F, "text.uri": 0x0184BC, "text.reference": 0x4078F2,
		"link_text": 0x4078F2, "link_uri": 0x0184BC, "embedded": 0x383A42,
		"preproc": 0xA626A4, "diff.plus": 0x50A14F, "diff.minus": 0xE45649,
	},
}

// captureColor is a capture's colour under a palette, or nil for the
// text's own, as a plain variable has.
func captureColor(name string, pal skin.Palette) color.Color {
	colors := syntaxColors[pal.Dark]
	for n := name; n != ""; {
		if v, ok := colors[n]; ok {
			return skin.Hex(v)
		}
		i := strings.LastIndexByte(n, '.')
		if i < 0 {
			break
		}
		n = n[:i]
	}
	return nil
}

// wake asks for the window to be painted again, from any goroutine, for a
// change no signal records, as fields a worker wrote: work posted alone
// repaints only what its signals reach.
func (m *model) wake() {
	if w := m.window; w != nil {
		w.Repaint()
		m.windows.repaintAll()
		return
	}
	if post := m.post; post != nil {
		post(func() {}) // a probe paints each frame whole
	}
}

// extensionStore is the Zed extensions installed for this machine.
func extensionStore() *zed.Store { return &zed.Store{Dir: extensionsDir()} }

// loadExtensions reads the extensions installed, off the window's
// goroutine, and highlights with their languages.
func (m *model) loadExtensions() {
	go func() {
		exts, err := extensionStore().Installed()
		if err != nil {
			log.Printf("mako: extensions: %v", err)
		}
		langs := zed.Languages(exts)
		m.hl.setLanguages(langs)
		m.post(func() {
			signal.Set(m.ext.Installed, exts)
			m.ext.langGen++
		})
		m.loadMCPInfo(exts)
	}()
}

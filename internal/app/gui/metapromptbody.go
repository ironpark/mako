package gui

import (
	"image/color"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/dev/syntax"
)

// A meta prompt's body is edited with its {{name}}s coloured, an argument's,
// a built-in variable's, and an unknown name apart, and while the caret is
// in a {{ or { tag not yet closed, a list under it completes arguments,
// built-ins, locals, tags ({#if}, {#each}, {#match}, {#snippet}, {#raw},
// {@const}, {@render}, {@use}), and mako.* host calls.

// builtinLabels describe each built-in variable, in English for T.
var builtinLabels = map[string]string{
	"agent":   "The agent's name",
	"profile": "The agent's profile",
	"model":   "The model the agent uses",
	"project": "The session's folder",
	"branch":  "The branch checked out there",
	"repo":    "The repository's name",
	"date":    "Today's date",
}

// placeholderColor colours a {{name}}: an argument's in accent, a built-in
// variable's in blue, and one of neither in red (as saving would fail).
func placeholderColor(name string, args []argDraft) color.Color {
	switch {
	case slices.ContainsFunc(args, func(a argDraft) bool { return a.Name == name }):
		return skin.AccentBright
	case spec.IsBuiltin(name):
		return skin.DotDone
	}
	return uitheme.Destructive
}

// placeholderColors colours the {{…}}s, tags, and script fences of text for a
// meta prompt whose arguments are args.
func placeholderColors(text string, args []argDraft) []widget.TextColor {
	var out []widget.TextColor
	locals := spec.Locals(text)
	for _, p := range spec.Placeholders(text) {
		c := placeholderColor(p.Name, args)
		if p.Expr != "" || slices.Contains(locals, p.Name) {
			c = localColor
		}
		out = append(out, widget.TextColor{Start: p.Start, End: p.End, Color: c})
	}
	for _, t := range spec.Tags(text) {
		c := color.Color(skin.DotWaiting)
		if t.Kind == spec.TagMatch && spec.IsName(t.Arg) && !slices.Contains(locals, t.Arg) && placeholderColor(t.Arg, args) == uitheme.Destructive {
			c = uitheme.Destructive
		}
		out = append(out, widget.TextColor{Start: t.Start, End: t.End, Color: c})
	}
	// A script's fences, in amber too; its code is highlighted by the
	// background tree-sitter worker when available.
	for _, s := range spec.Scripts(text) {
		open := s.Start + strings.IndexByte(text[s.Start:], '\n')
		closeEnd := s.End
		if strings.HasSuffix(text[s.Start:s.End], "\n") {
			closeEnd--
		}
		closeStart := strings.LastIndexByte(text[:closeEnd], '\n') + 1
		out = append(out,
			widget.TextColor{Start: s.Start, End: open, Color: skin.DotWaiting},
			widget.TextColor{Start: closeStart, End: closeEnd, Color: skin.DotWaiting})
	}
	slices.SortFunc(out, func(a, b widget.TextColor) int { return a.Start - b.Start })
	return out
}

// placeholderOption is one editor completion suggestion.
type placeholderOption struct {
	Name, About, Shown string
	Color              color.Color
}

// placeholderOptions returns the completion options for q given args and locals.
func placeholderOptions(args []argDraft, locals []string, q placeholderQuery) []placeholderOption {
	var all []placeholderOption
	tag := func(name, about string) placeholderOption {
		return placeholderOption{Name: name, About: about, Color: skin.DotWaiting}
	}
	switch q.Kind {
	case spec.CompleteTag:
		if q.Open != "" {
			all = append(all, tag("/"+q.Open, T("Close the block")))
		}
		if q.Open == spec.TagRaw {
			break // what it holds is text, up to its end
		}
		all = append(all,
			tag("#if", T("Show text while a condition holds")),
			tag("#each", T("Repeat text for each item of a list")),
			tag("#match", T("Pick text by a value, arm by arm")),
			tag("#snippet", T("Define text to render again")),
			tag("#raw", T("Keep text as it is written, tags and all")),
			tag("@const", T("Name a value within a block")),
			tag("@render", T("Put a snippet's text here")),
			tag("@use", T("Compose another meta prompt here")))
	case spec.CompleteArm:
		switch q.Open {
		case "match":
			for _, v := range armValues(args, q.Block) {
				all = append(all, tag(v, T("An arm for this value")))
			}
			all = append(all, tag("else", T("An arm for the rest")))
		case "if":
			all = append(all, tag("else if", T("Text when this condition holds instead")), tag("else", T("Text when no condition holds")))
		case "each":
			all = append(all, tag("else", T("Text for an empty list")))
		}
	default:
		for _, a := range args {
			if a.Name != "" {
				all = append(all, placeholderOption{Name: a.Name, About: T(metaPromptTypeLabels[string(a.Type)]), Color: skin.AccentBright})
			}
		}
		for _, b := range spec.Builtins {
			if !slices.ContainsFunc(all, func(o placeholderOption) bool { return o.Name == b }) {
				all = append(all, placeholderOption{Name: b, About: T(builtinLabels[b]), Color: skin.DotDone})
			}
		}
		for _, l := range locals {
			if !slices.ContainsFunc(all, func(o placeholderOption) bool { return o.Name == l }) {
				all = append(all, placeholderOption{Name: l, About: T("Defined in this prompt"), Color: localColor})
			}
		}
		if q.Kind == spec.CompleteName && strings.HasPrefix(strings.ToLower(q.Typed), "ma") {
			all = append(all,
				placeholderOption{Name: `await mako.git.status()`, About: T("Read Git branch and changed files"), Color: localColor},
				placeholderOption{Name: `await mako.git.diff()`, About: T("Read Git diff in the project"), Color: localColor},
				placeholderOption{Name: `await mako.git.log()`, About: T("Read recent Git commits"), Color: localColor},
				placeholderOption{Name: `await mako.fs.read("")`, About: T("Read a project file"), Color: localColor},
				placeholderOption{Name: `await mako.fs.glob("*")`, About: T("List project files matching a glob"), Color: localColor},
				placeholderOption{Name: `await mako.fs.grep("")`, About: T("Search project files with cached grep"), Color: localColor},
				placeholderOption{Name: `await mako.session.info()`, About: T("Inspect the current session"), Color: localColor},
				placeholderOption{Name: `await mako.use("", {})`, About: T("Compose another meta prompt"), Color: localColor},
				placeholderOption{Name: `mako.status("")`, About: T("Stream a live progress message"), Color: localColor},
				placeholderOption{Name: `await mako.tool("", {})`, About: T("Call a plugin MCP tool"), Color: localColor},
				placeholderOption{Name: `await mako.agents()`, About: T("List offered agents, models, efforts, and profiles"), Color: localColor},
				placeholderOption{Name: `await mako.spawn({ prompt: "" })`, About: T("Spawn a Mako sub-agent session"), Color: localColor},
				placeholderOption{Name: `await mako.ask({ prompt: "", format: "text" })`, About: T("Run a one-off agent prompt (text or json)"), Color: localColor},
				placeholderOption{Name: `await mako.decide.choice(state, [])`, About: T("Pick an option using a decision model"), Color: localColor},
				placeholderOption{Name: `await mako.decide.yes(state, "")`, About: T("Ask a yes/no decision question"), Color: localColor},
				placeholderOption{Name: `await mako.decide.score(state, [])`, About: T("Score state across criteria levels"), Color: localColor},
			)
		}
	}
	out := matchByName(all, strings.ToLower(q.Typed), func(o placeholderOption) string { return o.Name })
	for i := range out {
		out[i].Shown = shownAs(q.Kind, out[i].Name)
	}
	return out
}

// localColor is a name the prompt defines, or an expression, as coloured.
var localColor = skin.AccentBright

// shownAs formats name as the syntax completing a query of kind.
func shownAs(kind, name string) string {
	switch kind {
	case spec.CompleteName:
		return "{{" + name + "}}"
	case spec.CompleteArm:
		if name == "else if" {
			return "{:else if …}"
		}
		return "{:" + name + "}"
	case spec.CompleteTag:
		if name[0] == '/' {
			return "{" + name + "}"
		}
		return "{" + name + " …}"
	}
	return name
}

// armValues returns the discrete values a {#match} subject takes.
func armValues(args []argDraft, subject string) []string {
	i := slices.IndexFunc(args, func(a argDraft) bool { return a.Name == subject })
	if i < 0 {
		return nil
	}
	switch args[i].Type {
	case spec.Select:
		return splitOptions(args[i].Options)
	case spec.Boolean:
		return []string{"true", "false"}
	}
	return nil
}

// placeholderQuery is what the caret is in, not yet closed, and its offset.
type placeholderQuery struct {
	Active bool
	spec.Completion
	Caret int
}

// queryAt inspects the current editor state for an open placeholder or tag.
func queryAt(st widget.TextInputState) placeholderQuery {
	if !st.Focused || st.Composing || st.Anchor != st.Caret {
		return placeholderQuery{}
	}
	c, ok := spec.Complete(st.Text[:st.Caret])
	if !ok {
		return placeholderQuery{}
	}
	return placeholderQuery{Active: true, Completion: c, Caret: st.Caret}
}

// metaPromptBody is the prompt body editor of draft id, with syntax coloring
// and inline completion popup.
func metaPromptBody(pg *metaPromptPage, id int, mono ggui.TextStyle) ggui.Widget {
	query := ggui.State(placeholderQuery{})
	pick := ggui.State(0)
	dismissed := ggui.State(false)
	options := ggui.Derived(func(read ggui.Read) []placeholderOption {
		q := read.Get(query)
		if !q.Active || read.Get(dismissed) {
			return nil
		}
		return placeholderOptions(pg.draft(id).Args, spec.Locals(pg.draft(id).Body), q)
	})
	var codeHL *metaPromptCodeHighlighter
	if pg.hl != nil {
		codeHL = &metaPromptCodeHighlighter{h: pg.hl, wake: pg.wake}
	}
	palFn := pg.palette
	if palFn == nil {
		palFn = func() skin.Palette { return skin.Dark }
	}
	field := ui.TextField(pg.field(id, func(d *metaPromptDraft) *string { return &d.Body })).
		Multiline().Lines(6).Style(mono).Placeholder("Review {{file}} as {{agent}}.").Name(T("Meta prompt body")).
		Colors(memoMetaPromptColors(
			func() []argDraft { return signal.Untrack(func() []argDraft { return pg.draft(id).Args }) },
			codeHL,
			func() skin.Palette { return signal.Untrack(palFn) },
		))
	input := field.Input()
	take := func(o placeholderOption) {
		q := signal.Peek(query)
		after := input.EditingState().Text[q.Caret:]
		switch q.Kind {
		case spec.CompleteName:
			input.Select(q.Start, q.Caret+spec.Closing(after))
			input.Replace(o.Name + "}}")
		case spec.CompleteTag:
			input.Select(q.Brace, q.Caret+spec.ClosingOne(after))
			if o.Name[0] == '/' || o.Name == "#raw" {
				input.Replace("{" + o.Name + "}")
				break
			}
			input.Replace("{" + o.Name + " ")
			return
		case spec.CompleteArm:
			input.Select(q.Start, q.Caret+spec.ClosingOne(after))
			if o.Name == "else if" {
				input.Replace("else if ")
				return
			}
			input.Replace(o.Name + "}")
		default:
			input.Select(q.Start, q.Caret+spec.ClosingOne(after))
			input.Replace(o.Name + "}")
		}
		signal.Set(query, placeholderQuery{})
	}
	field = field.OnKey(func(ev ggui.KeyEvent) bool {
		opts := signal.Peek(options)
		if len(opts) == 0 || !plainKey(ev) {
			return false
		}
		switch ev.Key {
		case ggui.KeyEnter, ggui.KeyNumpadEnter, ggui.KeyTab:
			take(opts[min(signal.Peek(pick), len(opts)-1)])
		case ggui.KeyEscape:
			signal.Set(dismissed, true)
		default:
			return stepPick(pick, len(opts), ev.Key)
		}
		return true
	}).ClaimKeys(func(ev ggui.KeyEvent) bool {
		return (ev.Key == ggui.KeyTab || ev.Key == ggui.KeyEscape) && len(signal.Peek(options)) > 0
	})
	follow := &afterPaint{fn: func(*ggui.Canvas) {
		q, last := queryAt(input.EditingState()), signal.Peek(query)
		if q == last {
			return
		}
		if q.Start != last.Start || !q.Active {
			signal.Set(dismissed, false)
		}
		signal.Set(pick, 0)
		signal.Set(query, q)
	}}
	showing := ggui.Map(options, func(o []placeholderOption) bool { return len(o) > 0 })
	list := ggui.If(showing, func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			opts := signal.Get(options)
			at := min(signal.Get(pick), len(opts)-1)
			rows := make([]ggui.Widget, len(opts))
			for i, o := range opts {
				rows[i] = placeholderRow(o, i == at, func() { take(o) })
			}
			return menuPanel(widget.Column(rows...).Gap(2).Stretch())
		})
	})
	return widget.Stack(widget.Column(field, list).Gap(4).Stretch(), surface.Widget(follow))
}

// memoColors caches placeholder/tag colours across repaints while text and arg
// names are unchanged.
func memoColors(args func() []argDraft) func(string) []widget.TextColor {
	return memoMetaPromptColors(args, nil, nil)
}

// memoMetaPromptColors colours a prompt's placeholders, tags, script fences,
// and fenced code blocks (asynchronously via tree-sitter when codeHL is set),
// caching the merged result across repaints.
func memoMetaPromptColors(args func() []argDraft, codeHL *metaPromptCodeHighlighter, palette func() skin.Palette) func(string) []widget.TextColor {
	var text string
	var names []string
	var palName string
	var codeRev uint64
	var last []widget.TextColor
	asked := false
	return func(s string) []widget.TextColor {
		now := args()
		sameArgs := slices.EqualFunc(names, now, func(n string, a argDraft) bool { return n == a.Name })
		pal := skin.Dark
		if palette != nil {
			pal = palette()
		}
		var code []styleSpan
		var rev uint64
		if codeHL != nil {
			code, rev = codeHL.colors(s, pal)
		}
		if !asked || s != text || !sameArgs || (codeHL != nil && (pal.Name != palName || rev != codeRev)) {
			names = names[:0]
			for _, a := range now {
				names = append(names, a.Name)
			}
			base := placeholderColors(s, now)
			if codeHL != nil {
				base = mergeMetaPromptColors(base, code)
			}
			text, palName, codeRev, last, asked = s, pal.Name, rev, base, true
		}
		return last
	}
}

// fencedBlock is a markdown fenced code block in a prompt body.
type fencedBlock struct {
	lang       string
	openStart  int
	openEnd    int
	codeStart  int
	codeEnd    int
	closeStart int
	closeEnd   int
}

// fencedCodeBlocks scans text for ``` and ~~~ fenced code blocks, including
// unclosed blocks being typed so syntax highlighting stays live.
func fencedCodeBlocks(text string) []fencedBlock {
	var out []fencedBlock
	inFence := false
	var fenceChar byte
	fenceLen := 0
	var cur fencedBlock

	for i := 0; i < len(text); {
		lineStart := i
		nl := strings.IndexByte(text[i:], '\n')
		var lineEnd, next int
		if nl < 0 {
			lineEnd = len(text)
			next = len(text)
		} else {
			lineEnd = i + nl
			next = lineEnd + 1
		}
		line := strings.TrimSuffix(text[lineStart:lineEnd], "\r")
		trimmed := strings.TrimLeft(line, " \t")

		if !inFence {
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				ch := trimmed[0]
				n := 0
				for n < len(trimmed) && trimmed[n] == ch {
					n++
				}
				info := trimmed[n:]
				if n >= 3 && (ch != '`' || !strings.ContainsRune(info, '`')) {
					lang := ""
					if fields := strings.Fields(info); len(fields) > 0 {
						lang = fields[0]
					}
					inFence = true
					fenceChar = ch
					fenceLen = n
					cur = fencedBlock{
						lang:       lang,
						openStart:  lineStart,
						openEnd:    lineEnd,
						codeStart:  next,
						codeEnd:    len(text),
						closeStart: -1,
						closeEnd:   -1,
					}
				}
			}
		} else {
			if len(trimmed) >= fenceLen && trimmed[0] == fenceChar {
				n := 0
				for n < len(trimmed) && trimmed[n] == fenceChar {
					n++
				}
				if n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					cur.codeEnd = lineStart
					cur.closeStart = lineStart
					cur.closeEnd = lineEnd
					out = append(out, cur)
					inFence = false
				}
			}
		}
		i = next
	}
	if inFence {
		cur.codeEnd = len(text)
		out = append(out, cur)
	}
	return out
}

// metaPromptCodeHighlighter parses fenced code blocks inside a meta prompt
// body on a background worker using the shared tree-sitter highlighter.
type metaPromptCodeHighlighter struct {
	h    *highlighter
	wake func()

	mu      sync.Mutex
	want    string
	running bool
	src     string
	layers  []hlLayer
	rev     uint64

	painted struct {
		src, text string
		pal       string
		rev       uint64
		out       []styleSpan
	}
}

func (d *metaPromptCodeHighlighter) request(text string) {
	if d == nil || d.h == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if text == d.want {
		return
	}
	d.want = text
	if !d.running {
		d.running = true
		go d.work()
	}
}

func (d *metaPromptCodeHighlighter) work() {
	var parsed string
	hasParsed := false
	for {
		d.mu.Lock()
		text := d.want
		if hasParsed && text == parsed {
			d.running = false
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()

		layers := d.highlightBlocks(text)
		parsed, hasParsed = text, true

		d.mu.Lock()
		d.src = text
		d.layers = layers
		d.rev++
		d.mu.Unlock()

		if d.wake != nil {
			d.wake()
		}
	}
}

func (d *metaPromptCodeHighlighter) highlightBlocks(text string) []hlLayer {
	blocks := fencedCodeBlocks(text)
	if len(blocks) == 0 {
		return nil
	}
	var layers []hlLayer
	for _, b := range blocks {
		if b.lang == "" || b.codeEnd <= b.codeStart {
			continue
		}
		l, ok := d.h.languageNamed(b.lang)
		if !ok {
			continue
		}
		ll, err := d.h.load(l)
		if err != nil {
			continue
		}
		part := []byte(text[b.codeStart:b.codeEnd])
		tree, err := ll.lang.Parse(part, nil)
		if err != nil {
			continue
		}
		caps, err := ll.query.Captures(tree, part, 0, len(part))
		if err == nil {
			spans := syntax.Spans(caps)
			for i := range spans {
				spans[i].Start += b.codeStart
				spans[i].End += b.codeStart
			}
			layers = append(layers, hlLayer{
				depth: 0,
				spans: spans,
				names: ll.query.CaptureNames(),
			})
		}
		tree.Close()
	}
	return layers
}

func (d *metaPromptCodeHighlighter) colors(text string, pal skin.Palette) ([]styleSpan, uint64) {
	d.request(text)
	d.mu.Lock()
	src, layers, rev := d.src, d.layers, d.rev
	d.mu.Unlock()

	p := &d.painted
	if p.rev != rev || p.src != src || p.pal != pal.Name || p.out == nil || text == src && p.text != src {
		p.out = colorLayers(layers, pal)
		p.src, p.text, p.pal, p.rev = src, src, pal.Name, rev
	}
	if p.text != text {
		p.out = shiftSpans(p.out, editBetween(p.text, text))
		p.text = text
	}
	if fenceColor := captureColor("comment", pal); fenceColor != nil {
		var fences []styleSpan
		for _, b := range fencedCodeBlocks(text) {
			if b.openEnd > b.openStart {
				fences = append(fences, styleSpan{Start: b.openStart, End: b.openEnd, Color: fenceColor})
			}
			if b.closeStart >= 0 && b.closeEnd > b.closeStart {
				fences = append(fences, styleSpan{Start: b.closeStart, End: b.closeEnd, Color: fenceColor})
			}
		}
		if len(fences) > 0 {
			combined := make([]styleSpan, 0, len(p.out)+len(fences))
			combined = append(combined, p.out...)
			combined = append(combined, fences...)
			slices.SortFunc(combined, func(a, b styleSpan) int { return a.Start - b.Start })
			return combined, rev
		}
	}
	return p.out, rev
}

// mergeMetaPromptColors overlays syntax-highlighted code spans underneath
// meta prompt spans (placeholders, tags, script fences).
func mergeMetaPromptColors(base []widget.TextColor, code []styleSpan) []widget.TextColor {
	if len(code) == 0 {
		return base
	}
	holes := make([][2]int, 0, len(base))
	for _, b := range base {
		if b.End > b.Start {
			holes = append(holes, [2]int{b.Start, b.End})
		}
	}
	holes = mergeRanges(holes)
	out := make([]widget.TextColor, 0, len(base)+len(code))
	out = append(out, base...)
	from := 0
	for _, s := range code {
		if s.End <= s.Start || s.Color == nil {
			continue
		}
		for _, piece := range cutSpan(s.Start, s.End, holes, &from) {
			out = append(out, widget.TextColor{Start: piece[0], End: piece[1], Color: s.Color})
		}
	}
	slices.SortFunc(out, func(a, b widget.TextColor) int { return a.Start - b.Start })
	return out
}

func placeholderRow(o placeholderOption, chosen bool, take func()) ggui.Widget {
	return menuRowBox(widget.Row(
		widget.Text(o.Shown).Font(ggui.DefaultMonoFont()).Size(12.5).Color(o.Color).NoWrap(),
		widget.Expanded(muted(widget.Text(o.About).Size(12).NoWrap().Ellipsis())),
	).Gap(10).Align(widget.AlignCenter), chosen, take)
}

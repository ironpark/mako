package mdview

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
)

// findChunk is one rendered text leaf inside a top-level Markdown block.
// selectable is true when the leaf renders as a Selectable RichTextWidget
// registered with SelectionAreaWidget; false when rendered by another widget
// (such as a syntax-highlighted LinesWidget code block). visible, when non-nil,
// reports whether the chunk is currently shown (e.g. inside an open <details>
// fold or a diagram showing its code block).
type findChunk struct {
	text       string
	selectable bool
	visible    func() bool
}

// findBlock records the rendered text leaves of one top-level block in paint order.
type findBlock struct {
	idx    int
	chunks []findChunk
}

// findMatch locates one occurrence of a needle in a rendered Markdown page.
type findMatch struct {
	block  int // index into Finder.blocks
	areaN  int // 0-based match index among selectable chunks in block, or -1 if non-selectable
	offset int // monotonic position within block for incremental query anchoring
}

type blockMark struct {
	at     ggui.Rect
	serial int
}

// Finder indexes and navigates matches across a rendered Markdown page,
// including offscreen blocks in tall multi-screen documents. Its zero value is
// ready to pass to PageWithFind.
type Finder struct {
	scroll widget.ScrollController
	area   *widget.SelectionAreaWidget
	blocks []findBlock

	needle  string
	matches []findMatch
	cur     int // index into matches, or -1

	pending    *findMatch
	tries      int
	marks      map[int]blockMark
	scrollRect ggui.Rect
	serial     int

	rev       *ggui.StateValue[int]
	attachGen uint64
}

// PageWithFind renders src as a scrolling Markdown page wired to f for in-page
// search. When f is nil it renders a plain page with no find overhead.
func PageWithFind(h Host, src string, f *Finder) ggui.Widget {
	if f == nil {
		blocks := render(h, src)
		page := widget.Box(widget.Column(blocks...).Gap(14).Stretch()).MaxWidth(880)
		scroll := skin.Scroll(widget.Align(widget.Padding(page, 28, 36, 48, 36)).Top())
		return widget.Box(widget.SelectionArea(scroll)).Fill(skin.Surface0)
	}
	widgets, indexed, visDeps := renderFindBlocks(h, src, f)
	page := widget.Box(widget.Column(widgets...).Gap(14).Stretch()).MaxWidth(880)
	scroll := skin.Scroll(widget.Align(widget.Padding(page, 28, 36, 48, 36)).Top()).
		Controller(&f.scroll)
	markedScroll := &markedBlock{
		child: scroll,
		note: func(r ggui.Rect) {
			f.scrollRect = r
		},
	}
	area := widget.SelectionArea(surface.Widget(markedScroll))
	gen := f.attach(area, indexed)
	stackChildren := []ggui.Widget{area, surface.Widget(&afterPaint{fn: f.painted})}
	if len(visDeps) > 0 {
		stackChildren = append(stackChildren, f.visibilityWatcher(gen, visDeps))
	}
	return widget.Box(widget.Stack(stackChildren...).Expand()).Fill(skin.Surface0)
}

// Version returns a reactive counter that increments whenever PageWithFind
// attaches newly rendered blocks to f.
func (f *Finder) Version() ggui.Readable[int] {
	if f.rev == nil {
		f.rev = ggui.State(0)
	}
	return f.rev
}

// Query starts or updates an incremental search for needle top-to-bottom across
// the entire rendered Markdown document. Returns 1-based match index and total
// match count, or (0, 0) when cleared or not found.
func (f *Finder) Query(needle string) (at, count int) {
	if needle == "" {
		f.EndFind()
		return 0, 0
	}
	prevNeedle := f.needle
	prevValid := f.cur >= 0 && f.cur < len(f.matches)
	var prevMatch findMatch
	if prevValid {
		prevMatch = f.matches[f.cur]
	}
	f.needle = needle
	f.matches = computeMDMatches(f.blocks, needle)
	if len(f.matches) == 0 {
		f.cur = -1
		f.pending = nil
		f.clearSelection()
		ggui.RepaintAll()
		return 0, 0
	}
	if prevNeedle == "" || !prevValid {
		f.cur = 0
	} else {
		f.cur = 0
		for i, m := range f.matches {
			if m.block > prevMatch.block || (m.block == prevMatch.block && m.offset >= prevMatch.offset) {
				f.cur = i
				break
			}
		}
	}
	f.queueCurrent()
	return f.cur + 1, len(f.matches)
}

// Step advances to the next (forward == true) or previous (forward == false)
// match with wrap-around. Returns 1-based match index and total count.
func (f *Finder) Step(forward bool) (at, count int) {
	if f.needle == "" || len(f.matches) == 0 {
		return 0, 0
	}
	if f.cur < 0 || f.cur >= len(f.matches) {
		if forward {
			f.cur = 0
		} else {
			f.cur = len(f.matches) - 1
		}
	} else if forward {
		f.cur = (f.cur + 1) % len(f.matches)
	} else {
		f.cur = (f.cur - 1 + len(f.matches)) % len(f.matches)
	}
	f.queueCurrent()
	return f.cur + 1, len(f.matches)
}

// Find searches for needle top-to-bottom: a new needle starts a fresh query,
// while repeating the active needle steps forward or backward.
func (f *Finder) Find(needle string, forward bool) (at, count int) {
	if needle == "" {
		f.EndFind()
		return 0, 0
	}
	if needle != f.needle {
		return f.Query(needle)
	}
	return f.Step(forward)
}

// Refresh recomputes matches against the latest attached blocks for the active
// needle, preserving position cleanly.
func (f *Finder) Refresh() (at, count int) {
	if f.needle == "" {
		return 0, 0
	}
	f.recompute(false)
	if len(f.matches) == 0 || f.cur < 0 {
		return 0, 0
	}
	return f.cur + 1, len(f.matches)
}

// EndFind clears active find state, pending jumps, and any selection highlight.
func (f *Finder) EndFind() {
	f.needle = ""
	f.matches = nil
	f.cur = -1
	f.pending = nil
	f.tries = 0
	f.clearSelection()
	ggui.RepaintAll()
}

// ScrollOffset returns the current vertical scroll offset of the Markdown page.
func (f *Finder) ScrollOffset() float64 {
	return f.scroll.Offset()
}

func (f *Finder) attach(area *widget.SelectionAreaWidget, blocks []findBlock) uint64 {
	f.attachGen++
	f.area = area
	f.blocks = blocks
	f.marks = map[int]blockMark{}
	if f.needle != "" {
		f.recompute(true)
	}
	f.bumpVersion()
	return f.attachGen
}

func (f *Finder) bumpVersion() {
	if f.rev == nil {
		f.rev = ggui.State(1)
		return
	}
	signal.Set(f.rev, signal.Peek(f.rev)+1)
}

func (f *Finder) onVisibilityChange(gen uint64) {
	if f.attachGen != gen {
		return
	}
	if f.needle != "" {
		f.recompute(false)
	}
	f.bumpVersion()
}

// visibilityWatcher mounts a zero-size reactive observer that watches dynamic
// chunk visibility signals (<details> folds, diagram image/code state) and
// notifies f when any visibility state flips. Disposes automatically when the
// page unmounts or rebuilds.
func (f *Finder) visibilityWatcher(gen uint64, deps []func() bool) ggui.Widget {
	last := make([]bool, len(deps))
	for i, dep := range deps {
		last[i] = signal.Untrack(dep)
	}
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			changed := false
			for i, dep := range deps {
				cur := dep()
				if cur != last[i] {
					last[i] = cur
					changed = true
				}
			}
			if changed {
				f.onVisibilityChange(gen)
			}
			return nil
		})
		return widget.EmptyBox()
	})
}

func (f *Finder) recompute(queue bool) {
	prevValid := f.cur >= 0 && f.cur < len(f.matches)
	var prevMatch findMatch
	if prevValid {
		prevMatch = f.matches[f.cur]
	}
	f.matches = computeMDMatches(f.blocks, f.needle)
	if len(f.matches) == 0 {
		f.cur = -1
		f.pending = nil
		f.clearSelection()
		return
	}
	if !prevValid {
		f.cur = 0
	} else {
		f.cur = len(f.matches) - 1
		for i, m := range f.matches {
			if m.block > prevMatch.block || (m.block == prevMatch.block && m.offset >= prevMatch.offset) {
				f.cur = i
				break
			}
		}
	}
	if queue {
		f.queueCurrent()
	}
}

func (f *Finder) queueCurrent() {
	m := f.matches[f.cur]
	f.pending = &m
	f.tries = 0
	ggui.RepaintAll()
}

func (f *Finder) clearSelection() {
	if f.area == nil {
		return
	}
	// SelectionAreaWidget clears its selection on a plain left PointerDown.
	f.area.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerDown, Button: ggui.MouseButtonLeft})
}

func (f *Finder) painted(dst *ggui.Canvas) {
	if dst != nil && !dst.TakesInput() {
		return
	}
	defer func() { f.serial++ }()
	p := f.pending
	if p == nil || f.area == nil {
		return
	}
	mk, ok := f.marks[p.block]
	if !ok || mk.serial != f.serial {
		if f.tries++; f.tries < 6 {
			ggui.RepaintAll()
		} else {
			f.pending = nil
		}
		return
	}
	f.pending = nil
	if p.areaN >= 0 {
		if at, found := f.area.Find(f.needle, mk.at.Origin.Y-1, p.areaN); found &&
			at.Origin.Y < mk.at.Origin.Y+mk.at.Size.H+2 {
			f.revealRect(dst, at)
			return
		}
		f.clearSelection()
	} else {
		f.clearSelection()
	}
	target := mk.at
	if target.Size.H > 120 {
		target.Size.H = 120
	}
	f.revealRect(dst, target)
}

func (f *Finder) revealRect(dst *ggui.Canvas, at ggui.Rect) {
	const room = 48.0
	sr := f.scrollRect
	contentLeft := sr.Origin.X
	contentTop := sr.Origin.Y - f.scroll.Offset()
	rx := max(at.Origin.X-room, contentLeft)
	ry := max(at.Origin.Y-room, contentTop)
	rw := at.Origin.X + at.Size.W + room - rx
	rh := at.Origin.Y + at.Size.H + room - ry
	dst.RequestReveal(ggui.Rct(ggui.Pt(rx, ry), ggui.Sz(max(rw, at.Size.W), max(rh, at.Size.H))))
}

// renderFindBlocks renders src into top-level block widgets wrapped with
// markedBlock observers alongside each block's indexed text chunks and any
// reactive visibility probes (<details> folds, diagram code toggles).
func renderFindBlocks(h Host, src string, f *Finder) ([]ggui.Widget, []findBlock, []func() bool) {
	var visDeps []func() bool
	r := &mdRenderer{
		host: h,
		src:  []byte(src),
		onVisDep: func(dep func() bool) {
			visDeps = append(visDeps, dep)
		},
	}
	doc := markdown.Parser().Parse(text.NewReader(r.src))
	var topNodes []ast.Node
	for c := doc.FirstChild(); c != nil; c = c.NextSibling() {
		topNodes = append(topNodes, c)
	}
	groups := groupTopLevelBlocks(r, topNodes)
	widgets := make([]ggui.Widget, 0, len(groups))
	indexed := make([]findBlock, 0, len(groups))
	for _, grp := range groups {
		var chunks []findChunk
		r.onText = func(s string, selectable bool, visible func() bool) {
			chunks = append(chunks, findChunk{text: s, selectable: selectable, visible: visible})
		}
		ws := r.blockList(grp)
		r.onText = nil
		if len(ws) == 0 {
			continue
		}
		var w ggui.Widget
		if len(ws) == 1 {
			w = ws[0]
		} else {
			w = widget.Column(ws...).Gap(14).Stretch()
		}
		idx := len(indexed)
		indexed = append(indexed, findBlock{idx: idx, chunks: chunks})
		blockIdx := idx
		widgets = append(widgets, surface.Widget(&markedBlock{
			child: w,
			note: func(rect ggui.Rect) {
				if f.marks == nil {
					f.marks = map[int]blockMark{}
				}
				f.marks[blockIdx] = blockMark{at: rect, serial: f.serial}
			},
		}))
	}
	r.onVisDep = nil
	return widgets, indexed, visDeps
}

// groupTopLevelBlocks partitions top-level AST nodes so <details>...</details>
// sequences stay grouped together just as blockList renders them.
func groupTopLevelBlocks(r *mdRenderer, nodes []ast.Node) [][]ast.Node {
	var groups [][]ast.Node
	for i := 0; i < len(nodes); i++ {
		hb, ok := nodes[i].(*ast.HTMLBlock)
		if !ok {
			groups = append(groups, nodes[i:i+1])
			continue
		}
		s := r.htmlBlockText(hb)
		open := detailsOpen.FindStringIndex(s)
		if open == nil {
			groups = append(groups, nodes[i:i+1])
			continue
		}
		head := s[open[0]:]
		depth := len(detailsOpen.FindAllString(head, -1)) - len(detailsClose.FindAllString(head, -1))
		j := i
		for depth > 0 && j+1 < len(nodes) {
			j++
			if nhb, ok := nodes[j].(*ast.HTMLBlock); ok {
				t := r.htmlBlockText(nhb)
				depth += len(detailsOpen.FindAllString(t, -1)) - len(detailsClose.FindAllString(t, -1))
			}
		}
		groups = append(groups, nodes[i:j+1])
		i = j
	}
	return groups
}

func computeMDMatches(blocks []findBlock, needle string) []findMatch {
	if needle == "" {
		return nil
	}
	fm := gitref.NewFoldMatcher(needle)
	var out []findMatch
	for _, b := range blocks {
		areaN := 0
		baseOff := 0
		for _, ch := range b.chunks {
			if ch.visible == nil || ch.visible() {
				for from := 0; from < len(ch.text); {
					lo, hi := fm.Index(ch.text, from)
					if lo < 0 || hi <= lo {
						break
					}
					n := -1
					if ch.selectable {
						n = areaN
						areaN++
					}
					out = append(out, findMatch{
						block:  b.idx,
						areaN:  n,
						offset: baseOff + lo,
					})
					from = hi
				}
			}
			baseOff += len(ch.text) + 1
		}
	}
	return out
}

// markedBlock notes where its child was painted.
type markedBlock struct {
	child ggui.Widget
	note  func(ggui.Rect)
}

func (m *markedBlock) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(m.child, c, env)
}

func (m *markedBlock) Paint(dst *ggui.Canvas, at ggui.Rect) {
	if dst == nil || dst.TakesInput() {
		m.note(at)
	}
	dst.Paint(m.child, at)
}

// afterPaint runs fn after widgets painted before it in a Stack.
type afterPaint struct{ fn func(*ggui.Canvas) }

func (a *afterPaint) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size {
	return c.Constrain(ggui.Size{})
}

func (a *afterPaint) Paint(dst *ggui.Canvas, _ ggui.Rect) { a.fn(dst) }

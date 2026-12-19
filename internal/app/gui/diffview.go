package gui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A diff tab draws its file's hunks in one column, or side by side, its
// long lines cut or wrapped. Within a changed line paired with the line it
// replaced, the words that differ are marked. Lines are picked by clicking
// them, Shift extending the pick, and the picked lines go to an agent with
// a note; a hunk can be undone.

// diffMode is how a diff is drawn.
type diffMode struct {
	Split bool // old and new side by side
	Wrap  bool // long lines wrap rather than run on
}

// lineSel is the lines picked, as indexes into the diff's lines, From
// before To; none when To < From.
type lineSel struct{ From, To int }

func (s lineSel) empty() bool { return s.To < s.From }

func (s lineSel) has(i int) bool { return !s.empty() && i >= s.From && i <= s.To }

var noSel = lineSel{0, -1}

// untab is a line as the diff draws it.
func untab(s string) string { return strings.ReplaceAll(s, "\t", "    ") }

// wordSpan is the part of a line that differs from the line it pairs with,
// as byte offsets; none when Lo == Hi.
type wordSpan struct{ Lo, Hi int }

// changedWords pairs each removed line with the added line in its place,
// a run of removals followed by a run of additions taken in order, and
// marks where each differs from the other.
func changedWords(lines []*protocol.DiffLine) map[int]wordSpan {
	out := map[int]wordSpan{}
	for i := 0; i < len(lines); {
		if lines[i].GetOp() != "-" {
			i++
			continue
		}
		start := i
		for i < len(lines) && lines[i].GetOp() == "-" {
			i++
		}
		mid := i
		for i < len(lines) && lines[i].GetOp() == "+" {
			i++
		}
		for k := 0; start+k < mid && mid+k < i; k++ {
			a, b := untab(lines[start+k].GetText()), untab(lines[mid+k].GetText())
			sa, sb := differing(a, b)
			out[start+k], out[mid+k] = sa, sb
		}
	}
	return out
}

// differing is the middle of a and of b that the two do not share,
// widened to whole words, once their common start and end are taken off.
// Lines with little in common are left unmarked: the whole line differs.
func differing(a, b string) (wordSpan, wordSpan) {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	// A change that starts or ends inside a word marks the whole word.
	wordAt := func(t string, i int) bool { return i >= 0 && i < len(t) && isWord(t[i]) }
	for p > 0 && isWord(a[p-1]) && (wordAt(a, p) || wordAt(b, p)) {
		p--
	}
	for s > 0 && isWord(a[len(a)-s]) && (wordAt(a, len(a)-s-1) || wordAt(b, len(b)-s-1)) {
		s--
	}
	sa, sb := wordSpan{p, len(a) - s}, wordSpan{p, len(b) - s}
	if sa.Lo > sa.Hi || sb.Lo > sb.Hi {
		return wordSpan{}, wordSpan{}
	}
	// Mostly changed: marking it says nothing the line's tint does not.
	if 2*(p+s) < max(len(a), len(b)) {
		return wordSpan{}, wordSpan{}
	}
	return sa, sb
}

func isWord(c byte) bool {
	return c == '_' || c >= 0x80 || unicode.IsLetter(rune(c)) || unicode.IsDigit(rune(c))
}

// diffText is a line's text, the differing words in its side's colour.
func diffText(l *protocol.DiffLine, span wordSpan, mode diffMode, mono ggui.TextStyle, prefix string) ggui.Widget {
	return diffTextHighlighted(l, span, mode, mono, prefix, "", false)
}

// maxInlineSearchSpans caps highlighted search spans per line so a short query
// on a huge minified line never creates unbounded UI rich-text spans.
const maxInlineSearchSpans = 64

// diffTextHighlighted is diffText with optional local search match spans
// computed on raw text (matching backend search, including literal tabs and
// spaces) and mapped onto untab() byte offsets in O(N) time.
func diffTextHighlighted(l *protocol.DiffLine, span wordSpan, mode diffMode, mono ggui.TextStyle, prefix, searchQuery string, activeMatch bool) ggui.Widget {
	text, searchSpans := gitref.FindFoldSpansExpanded(l.GetText(), searchQuery, 4, maxInlineSearchSpans)
	// Side by side, a long line is cut at its half; in one column it runs
	// on, and the diff scrolls sideways.
	cut := mode.Split && !mode.Wrap
	if span.Lo == span.Hi && len(searchSpans) == 0 {
		t := widget.Text(prefix + text).Style(mono)
		if !mode.Wrap {
			t = t.NoWrap()
		}
		if cut {
			t = t.Ellipsis()
		}
		return t
	}
	mark := skin.DiffAdded
	if l.GetOp() == "-" {
		mark = skin.DiffRemoved
	}
	searchColor := skin.AccentBright
	if activeMatch {
		searchColor = skin.DotWaiting
	}

	// Collect cut boundaries across changed-word and search spans (O(K log K) with K <= 2*maxInlineSearchSpans+4).
	cuts := make([]int, 0, 4+2*len(searchSpans))
	cuts = append(cuts, 0, len(text))
	if span.Lo < span.Hi && span.Lo >= 0 && span.Hi <= len(text) {
		cuts = append(cuts, span.Lo, span.Hi)
	}
	for _, sp := range searchSpans {
		if sp[0] >= 0 && sp[1] <= len(text) && sp[0] < sp[1] {
			cuts = append(cuts, sp[0], sp[1])
		}
	}
	slices.Sort(cuts)
	uniq := cuts[:0]
	for _, c := range cuts {
		if len(uniq) == 0 || uniq[len(uniq)-1] != c {
			uniq = append(uniq, c)
		}
	}

	// Merge sorted cut intervals against ordered non-overlapping searchSpans
	// with a single moving cursor (strictly O(N)).
	rich := make([]widget.TextSpan, 0, len(uniq)+1)
	if prefix != "" {
		rich = append(rich, widget.Span(prefix))
	}
	spIdx := 0
	for i := 0; i+1 < len(uniq); i++ {
		lo, hi := uniq[i], uniq[i+1]
		if lo >= hi {
			continue
		}
		for spIdx < len(searchSpans) && searchSpans[spIdx][1] <= lo {
			spIdx++
		}
		inSearch := spIdx < len(searchSpans) && lo >= searchSpans[spIdx][0] && lo < searchSpans[spIdx][1]
		seg := widget.Span(text[lo:hi])
		switch {
		case inSearch:
			seg = seg.Color(searchColor).Weight(ggui.WeightBold)
		case span.Lo < span.Hi && lo >= span.Lo && hi <= span.Hi:
			seg = seg.Color(mark).Weight(ggui.WeightSemibold)
		}
		rich = append(rich, seg)
	}
	t := widget.RichText(rich...).Style(mono)
	if !mode.Wrap {
		t = t.NoWrap()
	}
	if cut {
		t = t.Ellipsis()
	}
	return t
}

// diffRowSearchOpts carries optional cross-file diff search highlight and
// scroll-to-match jump state into diffRowsWithSearch.
type diffRowSearchOpts struct {
	Query       string
	ActiveMatch *protocol.GitDiffSearchMatch
	JumpSeq     uint64
	Scroll      *diffScrollState
}

// diffKeyedRow is one virtualized row in diffRowsWithSearch, keyed stably for
// widget.VirtualList + ScrollController.JumpToKey.
type diffKeyedRow struct {
	Key   string
	Build func() ggui.Widget
}

// diffScrollState keeps a persistent ScrollController and retry-until-painted
// jump tracker per open diff tab (matching chatFinder in find.go).
type diffScrollState struct {
	scroll      *widget.ScrollController
	marks       map[string]rowMark
	serial      int
	jumpKey     string
	jumpTries   int
	lastJumpSeq uint64
}

func newDiffScrollState() *diffScrollState {
	return &diffScrollState{
		scroll: &widget.ScrollController{},
		marks:  map[string]rowMark{},
	}
}

func (s *diffScrollState) jumpTo(key string, seq uint64) {
	if s == nil || key == "" || seq == s.lastJumpSeq {
		return
	}
	s.lastJumpSeq = seq
	s.jumpKey = key
	s.jumpTries = 0
	s.scroll.JumpToKey(key)
}

func (s *diffScrollState) mark(key string, row ggui.Widget) ggui.Widget {
	if s == nil {
		return row
	}
	return surface.Widget(&markedRow{child: row, note: func(r ggui.Rect) { s.marks[key] = rowMark{at: r, serial: s.serial} }})
}

func (s *diffScrollState) painted(dst *ggui.Canvas) {
	if s == nil {
		return
	}
	defer func() { s.serial++ }()
	if s.jumpKey == "" {
		return
	}
	if mk, ok := s.marks[s.jumpKey]; ok && mk.serial == s.serial {
		s.jumpKey = ""
		const room = 24
		dst.RequestReveal(ggui.Rct(mk.at.Origin.Sub(ggui.Pt(0, room)), ggui.Sz(mk.at.Size.W, mk.at.Size.H+2*room)))
		return
	}
	// Wait while ScrollController.JumpToKey converges across frames;
	// calling JumpToKey mid-Paint would cancel its deferred offset step.
	if s.jumpTries++; s.jumpTries >= 10 {
		s.jumpKey = ""
	}
}

// findDiffMatchLine resolves a GitDiffSearchMatch to an index inside lines:
// first matching exact (op, sideLine), then falling back to newLine or oldLine.
func findDiffMatchLine(lines []*protocol.DiffLine, m *protocol.GitDiffSearchMatch) int {
	if m == nil || len(lines) == 0 {
		return -1
	}
	op := m.GetOp()
	oldLine := m.GetOldLine()
	newLine := m.GetNewLine()
	for i, l := range lines {
		if l.GetOp() != op {
			continue
		}
		switch op {
		case "-":
			if oldLine > 0 && l.GetOld() == oldLine {
				return i
			}
		case "+":
			if newLine > 0 && l.GetNew() == newLine {
				return i
			}
		case " ":
			if (newLine > 0 && l.GetNew() == newLine) || (oldLine > 0 && l.GetOld() == oldLine) {
				return i
			}
		}
	}
	// Fallback: match by newLine, then oldLine regardless of op.
	if newLine > 0 {
		for i, l := range lines {
			if l.GetOp() != "@" && l.GetNew() == newLine {
				return i
			}
		}
	}
	if oldLine > 0 {
		for i, l := range lines {
			if l.GetOp() != "@" && l.GetOld() == oldLine {
				return i
			}
		}
	}
	return -1
}

// diffRows draws a diff's lines, as many as the pane shows, in one column
// or side by side. pick is called with a line clicked and whether Shift
// was held; hunk with a hunk header's index, for its actions.
func diffRows(d *protocol.Diff, mode diffMode, sel lineSel, pick func(i int, extend bool), hunk func(i int) ggui.Widget) ggui.Widget {
	return diffRowsWithSearch(d, mode, sel, pick, hunk, diffRowSearchOpts{})
}

func diffRowsWithSearch(d *protocol.Diff, mode diffMode, sel lineSel, pick func(i int, extend bool), hunk func(i int) ggui.Widget, search diffRowSearchOpts) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}
	lines := d.GetLines()[:min(len(d.GetLines()), maxShownDiffLines)]
	words := changedWords(lines)
	activeLineIdx := findDiffMatchLine(lines, search.ActiveMatch)
	searchQuery := search.Query

	num := func(n int) ggui.Widget {
		s := ""
		if n > 0 {
			s = fmt.Sprint(n)
		}
		return widget.Box(widget.Text(s).Style(mono).Color(skin.ExtraMuted).NoWrap()).Width(34)
	}
	tint := func(op string, picked, isActive bool, w *widget.BoxWidget) ggui.Widget {
		switch {
		case picked:
			return w.Fill(skin.AccentBright.Alpha(0.22))
		case isActive:
			return w.Fill(skin.DotWaiting.Alpha(0.20))
		case op == "+":
			return w.Fill(skin.DiffAddedBg)
		case op == "-":
			return w.Fill(skin.DiffRemovedBg)
		}
		return w
	}
	clickable := func(w ggui.Widget, i int) ggui.Widget {
		return widget.Pointer(w).OnDown(func(ev ggui.PointerEvent) { pick(i, ev.Mods.Shift) })
	}
	// A row is made as it comes into view: a diff of thousands of lines
	// lays out the few dozen the pane shows.
	var rows []diffKeyedRow
	lineToRowKey := map[int]string{}
	widest, widestCells := -1, 0 // the longest line's row, in one column
	if !mode.Split {
		for i, l := range lines {
			if l.GetOp() == "@" {
				at := i
				line := l
				key := "h:" + strconv.Itoa(at)
				rows = append(rows, diffKeyedRow{
					Key:   key,
					Build: func() ggui.Widget { return hunkRow(line, mono, hunk(at)) },
				})
				continue
			}
			if n := textCells(untab(l.GetText())); n > widestCells {
				widest, widestCells = len(rows), n
			}
			at := i
			line := l
			key := "u:" + strconv.Itoa(at)
			lineToRowKey[at] = key
			isActive := at == activeLineIdx
			rows = append(rows, diffKeyedRow{
				Key: key,
				Build: func() ggui.Widget {
					row := widget.Box(widget.Row(
						num(int(line.GetOld())),
						num(int(line.GetNew())),
						widget.Expanded(diffTextHighlighted(line, words[at], mode, mono, line.GetOp()+" ", searchQuery, isActive)),
					).Gap(4)).Pad(1, 8)
					return clickable(tint(line.GetOp(), sel.has(at), isActive, row), at)
				},
			})
		}
	} else {
		// A side of a split row: the line's number and text, or an empty
		// cell where the other side has a line and this one none.
		side := func(i int, newSide bool) ggui.Widget {
			if i < 0 {
				return widget.Box(widget.Row(num(0))).Pad(1, 8).Fill(skin.Surface2)
			}
			l := lines[i]
			n := l.GetOld()
			if newSide {
				n = l.GetNew()
			}
			isActive := i == activeLineIdx
			cell := widget.Box(widget.Row(num(int(n)), widget.Expanded(diffTextHighlighted(l, words[i], mode, mono, "", searchQuery, isActive))).Gap(4)).Pad(1, 8)
			return clickable(tint(l.GetOp(), sel.has(i), isActive, cell), i)
		}
		for i := 0; i < len(lines); {
			l := lines[i]
			switch l.GetOp() {
			case "@":
				at := i
				line := l
				key := "h:" + strconv.Itoa(at)
				rows = append(rows, diffKeyedRow{
					Key:   key,
					Build: func() ggui.Widget { return hunkRow(line, mono, hunk(at)) },
				})
				i++
			case " ":
				at := i
				key := "s:" + strconv.Itoa(at) + ":" + strconv.Itoa(at)
				lineToRowKey[at] = key
				rows = append(rows, diffKeyedRow{
					Key: key,
					Build: func() ggui.Widget {
						return widget.Row(widget.Expanded(side(at, false)), vline(), widget.Expanded(side(at, true))).Stretch()
					},
				})
				i++
			default:
				var removed, added []int
				for i < len(lines) && lines[i].GetOp() == "-" {
					removed = append(removed, i)
					i++
				}
				for i < len(lines) && lines[i].GetOp() == "+" {
					added = append(added, i)
					i++
				}
				for k := range max(len(removed), len(added)) {
					left, right := -1, -1
					if k < len(removed) {
						left = removed[k]
					}
					if k < len(added) {
						right = added[k]
					}
					key := "s:" + strconv.Itoa(left) + ":" + strconv.Itoa(right)
					if left >= 0 {
						lineToRowKey[left] = key
					}
					if right >= 0 {
						lineToRowKey[right] = key
					}
					lIdx, rIdx := left, right
					rows = append(rows, diffKeyedRow{
						Key: key,
						Build: func() ggui.Widget {
							return widget.Row(widget.Expanded(side(lIdx, false)), vline(), widget.Expanded(side(rIdx, true))).Stretch()
						},
					})
				}
			}
		}
	}
	if len(lines) < len(d.GetLines()) || d.GetTruncated() {
		rows = append(rows, diffKeyedRow{
			Key: "trunc",
			Build: func() ggui.Widget {
				return widget.Box(muted(widget.Text(T("The rest of the diff is not shown.")).Size(11.5))).Pad(8, 12)
			},
		})
	}

	if search.Scroll != nil && activeLineIdx >= 0 && search.JumpSeq > 0 {
		if key, ok := lineToRowKey[activeLineIdx]; ok {
			search.Scroll.jumpTo(key, search.JumpSeq)
		}
	}

	col := widget.VirtualList(ggui.State(rows), func(r diffKeyedRow) string { return r.Key }, func(_ ggui.Build, _ string, item ggui.Source[diffKeyedRow]) ggui.Widget {
		r := signal.Peek(item)
		w := r.Build()
		if search.Scroll != nil {
			return search.Scroll.mark(r.Key, w)
		}
		return w
	}).Stretch().EstimatedExtent(diffRowEstimate)

	var scrollWidget *widget.ScrollWidget
	if mode.Wrap || mode.Split {
		scrollWidget = skin.Scroll(col)
	} else {
		// Long lines run on, and the whole diff scrolls sideways to them, as
		// far as the longest, which is laid out for its width alone.
		var wide ggui.Widget = col
		if widest >= 0 {
			wide = surface.Widget(&asWideAs{like: rows[widest].Build(), child: col})
		}
		scrollWidget = skin.Scroll(skin.Scroll(wide).Horizontal())
	}
	if search.Scroll != nil {
		scrollWidget = scrollWidget.Controller(search.Scroll.scroll)
		return widget.Stack(scrollWidget, surface.Widget(&afterPaint{fn: search.Scroll.painted})).Expand()
	}
	return scrollWidget
}

// diffRowEstimate is how tall a diff's row is taken to be until it is laid
// out: one line of 11.5pt mono and its padding.
const diffRowEstimate = 18

// textCells is how many cells s takes in a monospaced font.
func textCells(s string) int {
	n := 0
	for _, r := range s {
		n += runeCells(r)
	}
	return n
}

// asWideAs lays its child out as wide as like, at the least: a list that
// lays out only the rows in view, as wide as its widest row.
type asWideAs struct{ like, child ggui.Widget }

func (a *asWideAs) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := max(ggui.MeasureWidget(a.like, ggui.Loose(c.Max()), env).W, c.MinW)
	return ggui.MeasureWidget(a.child, ggui.Constraints{MinW: w, MaxW: w, MinH: c.MinH, MaxH: c.MaxH}, env)
}

func (a *asWideAs) Paint(dst *ggui.Canvas, r ggui.Rect) { dst.Paint(a.child, r) }

// hunkRow is a hunk's header line, with its actions on hover.
func hunkRow(l *protocol.DiffLine, mono ggui.TextStyle, actions ggui.Widget) ggui.Widget {
	hover := ggui.State(false)
	row := widget.Box(widget.Row(
		widget.Expanded(widget.Text(l.GetText()).Style(mono).Color(skin.Muted).NoWrap().Ellipsis()),
		widget.Box(ggui.If(hover, func() ggui.Widget { return actions })).Height(22),
	).Gap(8).Align(widget.AlignCenter)).Pad(2, 8, 2, 10).Fill(skin.Surface2)
	return widget.Pointer(row).OnHover(signal.Setter(hover))
}

// hunkAt is the hunk line i is in: its header's index and the lines after
// it, up to the next.
func hunkAt(lines []*protocol.DiffLine, i int) (int, []*protocol.DiffLine) {
	start := i
	for start > 0 && lines[start].GetOp() != "@" {
		start--
	}
	end := start + 1
	for end < len(lines) && lines[end].GetOp() != "@" {
		end++
	}
	return start, lines[start+1 : end]
}

// lineRef names lines of a file as an agent reads them: path:from-to, by
// their new numbers, or old ones for lines only the old side has.
func lineRef(path string, lines []*protocol.DiffLine) string {
	first, last := 0, 0
	for _, l := range lines {
		n := l.GetNew()
		if n == 0 {
			n = l.GetOld()
		}
		if n == 0 {
			continue
		}
		if first == 0 {
			first = int(n)
		}
		last = int(n)
	}
	switch {
	case first == 0:
		return path
	case first == last:
		return fmt.Sprintf("%s:%d", path, first)
	}
	return fmt.Sprintf("%s:%d-%d", path, first, last)
}

// agentNote is what picked lines send an agent: where they are, the lines
// as a diff, and the user's note on them.
func agentNote(path string, lines []*protocol.DiffLine, note string) string {
	var b strings.Builder
	b.WriteString(lineRef(path, lines))
	b.WriteString("\n```diff\n")
	for _, l := range lines {
		if l.GetOp() == "@" {
			continue
		}
		b.WriteString(l.GetOp())
		b.WriteString(l.GetText())
		b.WriteByte('\n')
	}
	b.WriteString("```")
	if note = strings.TrimSpace(note); note != "" {
		b.WriteString("\n")
		b.WriteString(note)
	}
	return b.String()
}

// agentsFor are the sessions in a project an agent's chat can take a note
// in, the one shown last first.
func (m *model) agentsFor(root fileRoot) []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	for _, s := range m.sessions.peekList() {
		if s.GetNodeId() != root.Node || !(pathscope.Within(s.GetProject(), root.Path) || pathscope.Within(root.Path, s.GetProject())) || !m.chatCapable(s.GetId()) {
			continue
		}
		if s.GetId() == m.layout.lastSessionID() {
			out = append([]*protocol.SessionInfo{s}, out...)
		} else {
			out = append(out, s)
		}
	}
	return out
}

// askAgent puts a note in a session's composer and shows its chat, for the
// user to finish and send.
func (m *model) askAgent(id, text string) {
	m.askAgentIn(nil, id, text)
}

// askAgentIn puts a note in a session's composer and shows its chat in sw (or
// the main workspace when sw is nil).
func (m *model) askAgentIn(sw *spaceWindowState, id, text string) {
	draft := strings.TrimRight(m.composerDraft(id), "\n")
	if draft != "" {
		draft += "\n\n"
	}
	m.setComposerDraft(id, draft+text)
	m.setChatMode(id, true)
	if sw != nil {
		m.spaceWindowSelectSession(sw, id)
		return
	}
	m.showTab(id)
}

// selectionBar is the bar under a diff while lines are picked: how many,
// a note, and the agents to send them to.
func selectionBar(m *model, root fileRoot, path string, lines []*protocol.DiffLine, sel *ggui.StateValue[lineSel]) ggui.Widget {
	note := ggui.State("")
	agents := m.agentsFor(root)
	send := func(id string) func() {
		return func() {
			s := signal.Peek(sel)
			m.askAgent(id, agentNote(path, lines[s.From:s.To+1], signal.Peek(note)))
			signal.Set(sel, noSel)
		}
	}
	var target ggui.Widget
	switch len(agents) {
	case 0:
		target = ui.Button(T("Ask agent"), func(ggui.UI) {}).Disabled(true).Name(T("No agent runs in this project"))
	case 1:
		target = ui.Button(Tf("Ask %s", sessionTitle(agents[0], m.sessions.peekTitles()[agents[0].GetId()])), signal.Action(send(agents[0].GetId())))
	default:
		items := make([]ui.MenuEntry, len(agents))
		for i, s := range agents {
			items[i] = ui.MenuItem(sessionTitle(s, m.sessions.peekTitles()[s.GetId()]), signal.Action(send(s.GetId())))
		}
		target = ui.MenuWith(widget.Text(T("Ask agent")), items...).Width(240).Name(T("Ask agent"))
	}
	addToReview := func() {
		s := signal.Peek(sel)
		if s.empty() || s.From < 0 || s.To >= len(lines) {
			return // the diff was read again, shorter, meanwhile
		}
		m.addDraftReviewComment(root, path, lines[s.From:s.To+1], signal.Peek(note))
		signal.Set(note, "")
		signal.Set(sel, noSel)
	}
	count := ggui.Map(sel, func(s lineSel) string {
		return lineRef(baseName(path), lines[s.From:s.To+1])
	})
	return widget.Column(hline(), widget.Box(widget.Row(
		icon("send-horizontal").Size(14).Color(skin.Muted),
		widget.TextOf(count).Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap(),
		widget.Expanded(m.bindKeymapTextField(
			ui.TextField(note).Placeholder(T("Note for the agent (optional)")).Name(T("Note for the agent")).
				OnSubmit(func(string) {
					if len(agents) > 0 {
						send(agents[0].GetId())()
					}
				}),
			nil, nil,
		)),
		ui.Button(T("Add to review"), signal.Action(addToReview)).Outline(),
		target,
		iconButton("x", T("Clear selection"), func() { signal.Set(sel, noSel) }),
	).Gap(10).Align(widget.AlignCenter)).Pad(8, 12).Fill(skin.Surface1)).Stretch()
}

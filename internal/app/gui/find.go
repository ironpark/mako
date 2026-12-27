package gui

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// ⌘F (Ctrl+F elsewhere) finds in the session or open file in view: a
// terminal's scrollback, a conversation, a file editor, or a rendered
// Markdown preview. A bar over the view's top-right corner takes the words.
// For sessions, Enter goes to the match before (further up and older) and
// Shift+Enter to the one after; for files, Enter goes to the next match down
// and Shift+Enter to the previous match up. Escape closes the bar. The words
// stay for the next find, in this tab or another.

// windowOwnerKey carries the owning window key ("", spaceID, or
// paneWindowOwner(ref)) through Layout env so views built without an explicit
// owner argument (such as sessionView) scope findBar to their own window.
var windowOwnerKey = ggui.NewEnvKey[string]("window owner")

// findPlace is where a find is: the match shown, from 1, of how many; At
// is 0 when there is none.
type findPlace struct{ At, Count int }

// finder is what a tab's view finds with: run steps to the match before or
// after the one shown (starting afresh for new words), optional query runs an
// incremental query without advancing past an active match, optional watch +
// refresh update the match count on live content edits, and end releases find
// highlights as the bar closes.
type finder struct {
	run     func(needle string, forward bool) findPlace
	query   func(needle string) findPlace
	refresh func() findPlace
	watch   func(onChange func())
	end     func()
	topDown bool   // true for files (Enter = next/down, Shift+Enter = prev/up)
	name    string // accessible field name; defaults to T("Find in session")
}

// openFind opens cross-file diff search when a native diff tab is focused,
// or opens the find bar when a session or searchable file tab is focused.
func (m *model) openFind() {
	m.openFindForTab("", m.layout.peekActiveTab())
}

// openFindForTab opens find for tab id in the window named by owner ("" for
// the main window, spaceID for a Space window, or paneWindowOwner for a
// detached pane window).
func (m *model) openFindForTab(owner, id string) {
	if id == "" {
		return
	}
	if isDiffTab(id) {
		m.openDiffSearchForTab(id)
		return
	}
	if isDocTab(id) {
		d, ok := m.doc(id)
		if !ok || m.layout.docModel(id) == nil || d.Binary || d.PDF() || d.Loading || d.Err != "" {
			return
		}
	} else if !isSessionTab(id) {
		return
	}
	if owner == "" {
		if m.layout.peekActiveTab() != id && m.layout.hasTab(id) {
			m.showTab(id)
		}
	} else if ref, ok := paneOfOwner(owner); ok {
		if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil && g.Active != id && slices.Contains(g.Tabs, id) {
			m.activateTabInKey(ref.Key, ref.GroupID, id)
		}
	} else if sw := m.layout.spaceWindow(owner); sw != nil {
		if key := sw.peekLayoutKey(); m.spaceWindowActiveTab(sw) != id {
			if g := m.peekLayoutForKey(key).groupOf(id); g != nil {
				focus := m.activateTabInKey(key, g.ID, id)
				signal.Set(sw.focusGroup, focus)
			}
		}
	}
	m.closeDiffSearch()
	m.overlays.openFind(owner, id)
}

func (m *model) findFocusFor(owner string) *ggui.FocusRef {
	return m.overlays.findFocusFor(owner)
}

func (m *model) findActiveFor(owner, id string) bool {
	return m.overlays.findActiveFor(owner, id, m.layout.peekActiveTab())
}

func (m *model) closeFindIn(owner string) bool {
	return m.overlays.closeFindIn(owner)
}

// clearFindForTab closes the find bar and resets its target when tab id is the
// active find target. Call before layout edits change m.layout.Selected.
func (m *model) clearFindForTab(id string) {
	m.overlays.clearFindForTab(id, m.layout.peekActiveTab())
}

// stepSearch steps the active main-window find bar when open, or falls back to
// cross-file diff search stepping.
func (m *model) stepSearch(dir int) {
	if m.overlays.stepFindIn("", dir) {
		return
	}
	m.stepDiffSearch(dir)
}

// stepFindIn steps the active find bar owned by owner (secondary windows).
func (m *model) stepFindIn(owner string, dir int) {
	m.overlays.stepFindIn(owner, dir)
}

// findBar is the find bar over tab id's view, scoped to its enclosing window
// via windowOwnerKey (defaulting to the main window "").
func findBar(m *model, id string, f finder) ggui.Widget {
	owner := ggui.State("")
	return surface.Widget(&captureOwner{
		child: findBarOwned(m, owner, id, f),
		owner: owner,
	})
}

// findBarIn is the find bar over tab id's view inside window owner.
func findBarIn(m *model, owner, id string, f finder) ggui.Widget {
	return findBarOwned(m, ggui.Const(owner), id, f)
}

func findBarOwned(m *model, owner ggui.Readable[string], id string, f finder) ggui.Widget {
	shown := ggui.Derived(func(read ggui.Read) bool {
		if !read.Get(m.overlays.FindOpen) {
			return false
		}
		o := read.Get(owner)
		if read.Get(m.overlays.FindOwner) != o {
			return false
		}
		target := read.Get(m.overlays.FindTab)
		if target == "" && o == "" {
			target = m.layout.activeTab()
		}
		return target == id
	})
	return ggui.If(shown, func() ggui.Widget {
		curOwner := signal.Peek(owner)
		place := ggui.State(findPlace{})
		runStep := func(forward bool) {
			if f.run != nil {
				signal.Set(place, f.run(signal.Peek(m.overlays.FindText), forward))
			}
		}
		runQuery := func() {
			needle := signal.Peek(m.overlays.FindText)
			if f.query != nil {
				signal.Set(place, f.query(needle))
				return
			}
			runStep(false)
		}
		runRefresh := func() {
			if f.refresh != nil {
				signal.Set(place, f.refresh())
				return
			}
			runQuery()
		}
		endFn := f.end
		if endFn == nil {
			endFn = func() {}
		}
		closeBar := func() {
			endFn()
			signal.Set(m.overlays.FindOpen, false)
		}
		unbindStep := m.overlays.bindFindStep(func(dir int) {
			runStep(dir > 0)
		})
		signal.OnCleanup(func() {
			endFn()
			unbindStep()
		})
		if f.watch != nil {
			f.watch(runRefresh)
		}
		// The words the bar opens with are found at once.
		runQuery()
		fieldName := f.name
		if fieldName == "" {
			fieldName = T("Find in session")
		}
		enterForward := f.topDown
		field := m.bindKeymapTextField(
			ui.TextField(m.overlays.FindText).Placeholder(T("Find")).Name(fieldName).
				OnChange(func(string) { runQuery() }).
				OnSubmit(func(string) { runStep(enterForward) }),
			nil,
			func(ev ggui.KeyEvent) bool {
				if ev.Kind != ggui.KeyPress {
					return false
				}
				switch {
				case ev.Key == ggui.KeyEscape:
					closeBar()
					return true
				case ev.Key == ggui.KeyEnter && ev.Mods.Shift:
					runStep(!enterForward)
					return true
				case isDocTab(id) && chordMatches(ev, m.shortcutChord("toggle_preview")):
					m.togglePreview(id)
					return true
				}
				return false
			},
		)
		focus := m.findFocusFor(curOwner).Attach(widget.Box(field).Width(220))
		count := ggui.Map(place, func(p findPlace) string {
			switch {
			case signal.Peek(m.overlays.FindText) == "":
				return ""
			case p.Count == 0:
				return T("No matches")
			case p.At == 0:
				return fmt.Sprint(p.Count)
			}
			return fmt.Sprintf("%d/%d", p.At, p.Count)
		})
		bar := widget.Row(
			icon("search").Size(14).Color(skin.Muted),
			focus,
			widget.Box(muted(widget.TextOf(count).Size(12).NoWrap())).Width(56),
			iconButton("chevron-up", T("Previous match"), func() { runStep(false) }),
			iconButton("chevron-down", T("Next match"), func() { runStep(true) }),
			iconButton("x", T("Close find"), closeBar),
		).Gap(6).Align(widget.AlignCenter)
		return widget.Align(widget.Padding(widget.Box(bar).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(4, 6, 4, 10), 8, 12)).At(1, 0)
	})
}

func chordMatches(ev ggui.KeyEvent, chord string) bool {
	if chord == "" {
		return false
	}
	if got, ok := chordFromKeyEvent(ev); ok {
		return sameShortcutChord(got, chord)
	}
	return false
}

// captureOwner captures windowOwnerKey from Layout env into owner so views
// without an explicit owner argument scope their findBar to their window.
type captureOwner struct {
	child ggui.Widget
	owner *ggui.StateValue[string]
}

func (c *captureOwner) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	if o, ok := env.Get(windowOwnerKey); ok && signal.Peek(c.owner) != o {
		signal.Set(c.owner, o)
	}
	return ggui.MeasureWidget(c.child, cs, env)
}

func (c *captureOwner) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(c.child, r)
}

// docFindBar overlays findBar on an open file tab, automatically transitioning
// between the source editor finder and the Markdown preview finder when state
// flips between "text" and "preview".
func docFindBar(m *model, owner, id string, state ggui.Readable[string]) ggui.Widget {
	return ggui.Remount(state, func(_ ggui.Build, s string) ggui.Widget {
		switch s {
		case "text":
			return findBarIn(m, owner, id, m.docEditorFinder(id))
		case "preview":
			return findBarIn(m, owner, id, m.docMarkdownFinder(id))
		default:
			return widget.EmptyBox()
		}
	})
}

func (m *model) docEditorFinder(id string) finder {
	doc := m.layout.docModel(id)
	if doc == nil {
		return finder{topDown: true, name: T("Find in file")}
	}
	ed := m.docEditor(id)
	return finder{
		topDown: true,
		name:    T("Find in file"),
		query: func(needle string) findPlace {
			at, count := ed.FindQuery(needle)
			return findPlace{At: at, Count: count}
		},
		run: func(needle string, forward bool) findPlace {
			at, count := ed.Find(needle, forward)
			return findPlace{At: at, Count: count}
		},
		refresh: func() findPlace {
			at, count := ed.FindRefresh()
			return findPlace{At: at, Count: count}
		},
		watch: func(onChange func()) {
			signal.Watch(doc.text, func(string) { onChange() })
		},
		end: ed.EndFind,
	}
}

func (m *model) docMDFinder(id string) *mdview.Finder {
	doc := m.layout.docModel(id)
	if doc == nil {
		return nil
	}
	if doc.mdFind == nil {
		doc.mdFind = &mdview.Finder{}
	}
	return doc.mdFind
}

func (m *model) docMarkdownFinder(id string) finder {
	doc := m.layout.docModel(id)
	mdFind := m.docMDFinder(id)
	if doc == nil || mdFind == nil {
		return finder{topDown: true, name: T("Find in file")}
	}
	return finder{
		topDown: true,
		name:    T("Find in file"),
		query: func(needle string) findPlace {
			at, count := mdFind.Query(needle)
			return findPlace{At: at, Count: count}
		},
		run: func(needle string, forward bool) findPlace {
			at, count := mdFind.Find(needle, forward)
			return findPlace{At: at, Count: count}
		},
		refresh: func() findPlace {
			at, count := mdFind.Refresh()
			return findPlace{At: at, Count: count}
		},
		watch: func(onChange func()) {
			signal.Watch(doc.text, func(string) { onChange() })
			signal.Watch(mdFind.Version(), func(int) { onChange() })
		},
		end: mdFind.EndFind,
	}
}

// terminalFinder finds in a terminal's scrollback.
func terminalFinder(conn *termConn) finder {
	if conn == nil {
		return finder{run: func(string, bool) findPlace { return findPlace{} }, end: func() {}}
	}
	return finder{
		run: func(needle string, forward bool) findPlace {
			at, count := conn.Find(needle, forward)
			return findPlace{At: at, Count: count}
		},
		end: conn.EndFind,
	}
}

// chatMatch is a match in a conversation: the turn it is in, and which
// of the turn's matches it is, from 0.
type chatMatch struct {
	run, excerpt string
	call         int
	key          string
	n            int
}

// chatMatches are the matches of needle in the turns' words, the user's
// and the agent's, oldest first. A tool's call and output are left out:
// a folded one shows neither.
func chatMatches(turns []chatTurnItem, needle string) []chatMatch {
	if needle == "" {
		return nil
	}
	var out []chatMatch
	for _, t := range turns {
		if len(t.Messages) == 0 || t.Messages[0].GetRole() == "tool" {
			continue
		}
		text := t.Messages[0].GetText()
		for i, n := 0, 0; ; n++ {
			lo, hi := indexFold(text, needle, i)
			if lo < 0 {
				break
			}
			out = append(out, chatMatch{key: t.Key, n: n})
			i = hi
		}
	}
	return out
}

// Explicit tool: searches yield one stop per call, even for repeated log lines.
func toolMatches(turns []chatTurnItem, needle string) []chatMatch {
	if needle == "" {
		return nil
	}
	matcher := gitref.NewFoldMatcher(needle)
	var hits []chatMatch
	for _, t := range turns {
		for i, msg := range t.Messages {
			if msg.GetRole() != "tool" || msg.GetKind() == protocol.ToolSecret {
				continue
			}
			for _, field := range []string{msg.GetTool(), msg.GetText(), msg.GetDetail(), msg.GetResult()} {
				lo, hi := matcher.Index(field, 0)
				if lo < 0 {
					continue
				}
				lo = max(0, lo-72)
				hi = min(len(field), hi+72)
				for lo > 0 && !utf8.RuneStart(field[lo]) {
					lo--
				}
				for hi < len(field) && !utf8.RuneStart(field[hi]) {
					hi++
				}
				hits = append(hits, chatMatch{key: "found:" + t.Key, run: t.Key, call: i, excerpt: strings.Clone(field[lo:hi])})
				break
			}
		}
	}
	return hits
}

// Split out just the selected call before applying the visibility preference.
func revealToolMatch(raw []chatTurnItem, hit chatMatch) []chatTurnItem {
	if hit.run == "" {
		return raw
	}
	for i, t := range raw {
		if t.Key != hit.run || hit.call >= len(t.Messages) {
			continue
		}
		out := make([]chatTurnItem, 0, len(raw)+2)
		out = append(out, raw[:i]...)
		if hit.call > 0 {
			out = append(out, activitySlice(t, 0, hit.call))
		}
		found := activitySlice(t, hit.call, hit.call+1)
		found.Key, found.Excerpt = hit.key, hit.excerpt
		out = append(out, found)
		if hit.call+1 < len(t.Messages) {
			out = append(out, activitySlice(t, hit.call+1, len(t.Messages)))
		}
		return append(out, raw[i+1:]...)
	}
	return raw
}

// chatFinder finds in a conversation. Only the turns near the window are
// laid out, so a match is found in the turns' words, its turn scrolled to,
// and the match then selected in what was painted of it, as the turn
// comes to be. New words start from the latest match.
type chatFinder struct {
	toolHit *ggui.StateValue[chatMatch]
	query   string
	turns   ggui.Readable[[]chatTurnItem]
	scroll  *widget.ScrollController
	area    *widget.SelectionAreaWidget

	needle  string
	matches []chatMatch
	cur     int

	pending *chatMatch // scrolled to, to select once its turn is painted
	pinned  bool       // explicit navigation; keep anchored until reader scrolls or returns to latest
	tries   int
	marks   map[string]rowMark // where each turn was last painted
	serial  int                // counts the paints of the feed
}

// rowMark is where a turn was painted, and in which paint of the feed.
type rowMark struct {
	at     ggui.Rect
	serial int
}

func (c *chatFinder) finder() finder {
	return finder{run: c.run, end: c.end}
}

func (c *chatFinder) run(needle string, forward bool) findPlace {
	turns := signal.Peek(c.turns)
	query := needle
	var matches []chatMatch
	if c.toolHit != nil && strings.HasPrefix(query, "tool:") {
		needle = strings.TrimSpace(strings.TrimPrefix(query, "tool:"))
		matches = toolMatches(turns, needle)
	} else {
		matches = chatMatches(turns, needle)
	}
	previous := c.query
	c.query = query
	switch {
	case len(matches) == 0:
		c.end()
		c.needle, c.matches = needle, nil
		return findPlace{}
	case query != previous || len(matches) != len(c.matches):
		c.cur = len(matches) - 1
	case forward:
		c.cur = (c.cur + 1) % len(matches)
	default:
		c.cur = (c.cur - 1 + len(matches)) % len(matches)
	}
	c.needle, c.matches = needle, matches
	m := matches[c.cur]
	if c.toolHit != nil {
		signal.Set(c.toolHit, m)
	}
	c.pending, c.pinned, c.tries = &m, true, 0
	c.scroll.JumpToKey(m.key)
	// Counted from the latest, as the terminal's find counts.
	return findPlace{At: len(matches) - c.cur, Count: len(matches)}
}

// show goes to the first match of needle in the turn key, as run would step
// to it.
func (c *chatFinder) show(needle, key string) {
	c.query, c.needle, c.matches = needle, needle, chatMatches(signal.Peek(c.turns), needle)
	c.cur = max(slices.IndexFunc(c.matches, func(m chatMatch) bool { return m.key == key }), 0)
	c.pending, c.pinned, c.tries = &chatMatch{key: key}, true, 0
	c.scroll.JumpToKey(key)
}

func (c *chatFinder) end() {
	c.pending = nil
	if c.toolHit != nil {
		signal.Set(c.toolHit, chatMatch{})
	}
}

// jumpTo takes the feed to the turn key, its top at the top.
// ScrollController.JumpToKey converges across virtualized frames on its own.
func (c *chatFinder) jumpTo(key string) {
	c.pinned = true
	c.scroll.JumpToKey(key)
}

// mark wraps a turn's row so that its place is noted as it is painted.
func (c *chatFinder) mark(key string, row ggui.Widget) ggui.Widget {
	return surface.Widget(&markedRow{child: row, note: func(r ggui.Rect) { c.marks[key] = rowMark{at: r, serial: c.serial} }})
}

// painted runs after each paint of the feed: once the turn a match is in
// has been painted, the match is selected in it and brought into view.
// Do not re-issue ScrollController.JumpToKey from Paint: ScrollController
// defers its offset step via host.Post guarded by placeSeq, so calling
// JumpToKey mid-Paint would cancel the in-flight jump.
func (c *chatFinder) painted(dst *ggui.Canvas) {
	defer func() { c.serial++ }()
	p := c.pending
	if p == nil {
		return
	}
	if mk, ok := c.marks[p.key]; ok && mk.serial == c.serial {
		if at, ok := c.area.Find(c.needle, mk.at.Origin.Y, p.n); ok {
			c.pending = nil
			c.pinned = true
			const room = 24 // around the match, so it is not at the window's edge
			dst.RequestReveal(ggui.Rct(at.Origin.Sub(ggui.Pt(room, room)), ggui.Sz(at.Size.W+2*room, at.Size.H+2*room)))
			return
		}
	}
	// Wait while ScrollController.JumpToKey converges across frames.
	if c.tries++; c.tries >= 10 {
		c.pending = nil
	}
}

// markedRow notes where its child was painted.
type markedRow struct {
	child ggui.Widget
	note  func(ggui.Rect)
}

func (r *markedRow) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(r.child, c, env)
}

func (r *markedRow) Paint(dst *ggui.Canvas, at ggui.Rect) {
	r.note(at)
	dst.Paint(r.child, at)
}

// afterPaint runs fn each time it is painted, after what is painted
// before it.
type afterPaint struct{ fn func(*ggui.Canvas) }

func (a *afterPaint) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size {
	return c.Constrain(ggui.Size{})
}

func (a *afterPaint) Paint(dst *ggui.Canvas, _ ggui.Rect) { a.fn(dst) }

// indexFold delegates to gitref.IndexFold so session find and cross-file diff
// search share identical Unicode case-folding semantics.
func indexFold(s, needle string, from int) (lo, hi int) {
	return gitref.IndexFold(s, needle, from)
}

var _ = unicode.IsLetter

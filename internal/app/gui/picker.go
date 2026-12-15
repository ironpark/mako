package gui

import (
	"image/color"
	goruntime "runtime"
	"strings"
	"unicode"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/hangul"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/keymap"
)

// A picker is a search over a list, as Zed's command palette and file
// finder are: a field on top, the rows that match under it, best first,
// with the letters typed marked, and a footer naming what Enter does. The
// arrows move through the rows and Enter runs the one picked; its source
// ranks the rows for what is typed.

// pickRow is a row a picker lists.
type pickRow struct {
	Label      string
	Hits       []int  // the runes of Label the query matched
	Detail     string // muted, after the label
	DetailHits []int
	Icon       ggui.Widget // before the label, if any
	Shortcut   string      // a chord, as "cmd+shift+p"
	Recent     bool        // marked as recently run
	Disabled   bool
	Run        func()
}

// pickRowHeight is a row's height, the same for every row so the list
// can bring the one picked into view.
const pickRowHeight = 34

// pickerTop is how far below the window's top a picker sits, as Zed's
// do, so it stays put as its rows come and go.
const pickerTop = 72

// picker is a picker over the window, opened and closed through open.
// Its rows are its source's for the query, asked again when the query
// changes or refresh bumps gen.
type picker struct {
	open   *ggui.StateValue[bool]
	query  *ggui.StateValue[string]
	gen    *ggui.StateValue[int]
	rows   ggui.Readable[[]pickRow]
	sel    *ggui.StateValue[int]
	offset *ggui.StateValue[float64]

	Placeholder, Empty, Action, Name string
	Width, Height                    float64
}

func newPicker(open *ggui.StateValue[bool], query *ggui.StateValue[string], source func(string) []pickRow) *picker {
	p := &picker{open: open, query: query, gen: ggui.State(0), sel: ggui.State(0), offset: ggui.State(0.0), Width: 620, Height: 400}
	// Rows hold functions, which do not compare: each asking is new.
	p.rows = ggui.Derived(func(read ggui.Read) []pickRow {
		read.Get(p.gen)
		return source(read.Get(p.query))
	}).WithEqual(func(a, b []pickRow) bool { return false })
	return p
}

// refresh asks the source for the rows again.
func (p *picker) refresh() { signal.Set(p.gen, signal.Peek(p.gen)+1) }

// step is the enabled row d rows on from i, wrapping; -1 for none.
func (p *picker) step(rows []pickRow, i, d int) int {
	for range rows {
		i = (i + d + len(rows)) % len(rows)
		if !rows[i].Disabled {
			return i
		}
	}
	return -1
}

// move picks the row d rows on and brings it into view.
func (p *picker) move(d int) {
	rows := signal.Peek(p.rows)
	i := p.step(rows, signal.Peek(p.sel), d)
	if i < 0 {
		return
	}
	signal.Set(p.sel, i)
	top, bottom := float64(i)*pickRowHeight, float64(i+1)*pickRowHeight
	view := min(p.Height, float64(len(rows))*pickRowHeight)
	switch off := signal.Peek(p.offset); {
	case top < off:
		signal.Set(p.offset, top)
	case bottom > off+view:
		signal.Set(p.offset, bottom-view)
	}
}

// run closes the picker and runs row i.
func (p *picker) run(i int) {
	rows := signal.Peek(p.rows)
	if i < 0 || i >= len(rows) || rows[i].Disabled {
		return
	}
	signal.Set(p.open, false)
	if rows[i].Run != nil {
		rows[i].Run()
	}
}

func (p *picker) key(ev ggui.KeyEvent) bool {
	if ev.Mods != (ggui.Mods{}) {
		return false
	}
	switch ev.Key {
	case ggui.KeyArrowDown:
		p.move(1)
	case ggui.KeyArrowUp:
		p.move(-1)
	case ggui.KeyPageDown:
		p.move(8)
	case ggui.KeyPageUp:
		p.move(-8)
	case ggui.KeyEnter, ggui.KeyNumpadEnter:
		p.run(signal.Peek(p.sel))
	default:
		return false
	}
	return true
}

// dialog is the picker over the window.
func (p *picker) dialog() ggui.Widget {
	// New rows pick their first and show from the top.
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		rows := read.Get(p.rows)
		signal.UntrackDo(func() {
			signal.Set(p.sel, p.step(rows, -1, 1))
			signal.Set(p.offset, 0)
		})
		return nil
	})
	input := widget.TextInput(p.query).Placeholder(p.Placeholder).Name(p.Name).
		Style(ggui.TextStyle{Size: 15}).OnKey(p.key)
	// The rows are built when they change; moving the pick only fills
	// another.
	list := ggui.View(p.rows, func(rows []pickRow) ggui.Widget {
		if len(rows) == 0 {
			return widget.Box(muted(widget.Text(p.Empty).Size(13))).Pad(14, 16)
		}
		out := make([]ggui.Widget, len(rows))
		for i, r := range rows {
			out[i] = p.row(i, r)
		}
		return widget.Column(out...).Gap(0).Stretch()
	})
	scroll := skin.Scroll(widget.Padding(list, 6, 0, 6, 6)).BindOffset(p.offset).Gutter()
	footer := widget.Row(widget.Spacer(),
		widget.Text(p.Action).Size(12.5).Color(skin.Fg).NoWrap(),
		widget.Text("↵").Size(12.5).Color(skin.Muted).NoWrap(),
	).Gap(6).Align(widget.AlignCenter)
	body := widget.Column(
		widget.Box(input).Pad(14, 16),
		hline(),
		widget.Box(scroll).BindHeight(ggui.Map(p.rows, func(rows []pickRow) float64 {
			return min(p.Height, float64(max(len(rows), 1))*pickRowHeight) + 12
		})),
		hline(),
		widget.Box(footer).Pad(8, 16),
	).Gap(0).Stretch()
	return surface.Present(p.open, ui.Dialog("", body).Compact().Top(pickerTop).Name(p.Name).Width(p.Width))
}

// row is row i, filled while it is the one picked.
func (p *picker) row(i int, r pickRow) ggui.Widget {
	var fg color.Color = skin.Fg
	if r.Disabled {
		fg = skin.ExtraMuted
	}
	line := []ggui.Widget{}
	if r.Icon != nil {
		line = append(line, r.Icon)
	}
	text := []ggui.Widget{hitText(r.Label, r.Hits, fg)}
	if r.Detail != "" {
		text = append(text, widget.Expanded(hitText(r.Detail, r.DetailHits, skin.Muted)))
	} else {
		text = append(text, widget.Spacer())
	}
	line = append(line, widget.Expanded(widget.Row(text...).Gap(10).Align(widget.AlignCenter)))
	if r.Shortcut != "" {
		line = append(line, keyCaps(chordLabel(r.Shortcut)))
	}
	if r.Recent {
		line = append(line, icon("history").Size(14).Color(skin.ExtraMuted))
	}
	content := widget.Box(widget.Row(line...).Gap(10).Align(widget.AlignCenter)).Height(pickRowHeight).Pad(0, 10)
	btn := ui.ButtonWith(content, func(ggui.UI) { p.run(i) }).Ghost().Pad(0).Radius(6).Disabled(r.Disabled).Name(r.Label)
	picked := ggui.Map(p.sel, func(s int) bool { return s == i })
	return ggui.View(picked, func(on bool) ggui.Widget {
		return widget.Box(btn).Fill(pick[color.Color](on, skin.Surface3, color.Transparent)).Radius(6)
	})
}

// hitText is s with the runes at hits marked as matched.
func hitText(s string, hits []int, fg color.Color) ggui.Widget {
	style := func(t widget.TextSpan, hit bool) widget.TextSpan {
		t = t.Size(13.5)
		if hit {
			return t.Color(skin.AccentBright).Weight(ggui.WeightSemibold)
		}
		return t.Color(fg)
	}
	// Runs of runes alike, marked or not, are a span each; hits are in
	// order, so one cursor walks them.
	var spans []widget.TextSpan
	var run strings.Builder
	runHit, next := false, 0
	for i, r := range []rune(s) {
		hit := next < len(hits) && hits[next] == i
		if hit {
			next++
		}
		if hit != runHit && run.Len() > 0 {
			spans = append(spans, style(widget.Span(run.String()), runHit))
			run.Reset()
		}
		runHit = hit
		run.WriteRune(r)
	}
	spans = append(spans, style(widget.Span(run.String()), runHit))
	return widget.RichText(spans...).NoWrap().Ellipsis()
}

// chordLabel is a chord or '>' key sequence such as "cmd+shift+p" or
// "ctrl+b>c" as the platform writes it, or the text as it is when it is not one.
func chordLabel(chord string) string {
	if seq, err := keymap.ParseSequence(chord); err == nil {
		if len(seq.Steps) == 1 {
			if ch, err := ggui.ParseChord(seq.Steps[0].String()); err == nil {
				return ch.Label()
			}
		}
		return seq.Label(goruntime.GOOS)
	}
	if ch, err := ggui.ParseChord(chord); err == nil {
		return ch.Label()
	}
	return chord
}

// keyCaps is a chord's label as Zed shows one: its keys spaced, muted.
func keyCaps(label string) ggui.Widget {
	var keys []ggui.Widget
	for _, r := range label {
		keys = append(keys, widget.Text(string(r)).Size(12.5).Color(skin.Muted).NoWrap())
	}
	return widget.Row(keys...).Gap(3).Align(widget.AlignCenter)
}

// fuzzyMatch reports whether s holds q's runes in order, ignoring case
// and matching Hangul as it is typed (matchHangul), with a score that is
// higher for runes together and at the starts of words, and the runes of s
// matched. Each rune of q takes the first of s it can, after the last.
func fuzzyMatch(s, q string) (score int, hits []int, ok bool) {
	q = strings.ToLower(strings.ReplaceAll(q, " ", ""))
	if q == "" {
		return 0, nil, true
	}
	runes := []rune(s)
	want := []rune(q)
	// The last rune, maybe still being typed, matches by its keys.
	lastKeys := hangul.Keys([]rune{}, want[len(want)-1])
	prev := -2
	j := 0
	for i := 0; i < len(runes) && j < len(want); i++ {
		take := 1
		if unicode.ToLower(runes[i]) != want[j] {
			take = hangul.Match(runes, i, want[j], pick(j == len(want)-1, lastKeys, nil))
		}
		if take == 0 {
			continue
		}
		switch {
		case i == prev+1:
			score += 6 // together
		case i == 0 || wordStart(runes, i):
			score += 4
		}
		for k := range take {
			hits = append(hits, i+k)
		}
		i += take - 1
		prev = i
		j++
	}
	if j < len(want) {
		return 0, nil, false
	}
	return score, hits, true
}

// wordStart reports whether runes[i] starts a word: after a separator, or
// an upper-case letter after one that is not.
func wordStart(runes []rune, i int) bool {
	before := runes[i-1]
	return strings.ContainsRune("/_-.: ", before) || unicode.IsUpper(runes[i]) && !unicode.IsUpper(before)
}

// splitHits splits the hits of a string at rune n: those before it, and
// those after, counted from n.
func splitHits(hits []int, n int) (before, after []int) {
	for _, h := range hits {
		if h < n {
			before = append(before, h)
		} else {
			after = append(after, h-n)
		}
	}
	return before, after
}

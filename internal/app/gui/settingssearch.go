package gui

import (
	"cmp"
	"image/color"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// The settings are searched through settingsEntries: settingsIndex, every setting's title
// and hint as its section's page writes them, read from this package's
// source by TestSettingsIndexIsCurrent, and the shortcuts, beside the
// sections' own names.

// settingsEntry is a setting in the index, its words in English: the
// section that shows it, the heading it is under there, and its title and
// hint.
type settingsEntry struct {
	Section, Heading, Title, Hint string
}

// settingsEntries are the settings to search: those of the index, and each
// shortcut, which its own list names.
var settingsEntries = func() []settingsEntry {
	out := slices.Clone(settingsIndex)
	for _, spec := range shortcutList {
		out = append(out, settingsEntry{Section: "shortcuts", Title: spec.Action})
	}
	return out
}()

// settingsHit is a setting a search found, in the window's language.
type settingsHit struct {
	settingsEntry
	// Page is where it shows: its page's name, its tab's, and its heading on it.
	Page string
}

// searchSettings is the settings of the sections shown whose words hold
// every word of query, in the window's language or in English: those
// whose title does first, then in the sidebar's order. A section's name
// finds the section itself. The plugins' entries are searched beside the
// index, which holds only mako's own settings.
func searchSettings(query string, shown map[string]bool, plugins ...settingsEntry) []settingsHit {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return nil
	}
	label := map[string]string{}
	var order []string
	for _, g := range settingsNav {
		for _, p := range g.pages {
			for _, s := range p.sections {
				label[s.id] = T(p.label)
				if s.label != "" {
					label[s.id] += " › " + T(s.label)
				}
				order = append(order, s.id)
			}
		}
	}
	rank := func(id string) int { return slices.Index(order, id) }

	type scored struct {
		settingsHit
		title bool
	}
	var found []scored
	consider := func(e settingsEntry, title string, rest ...string) {
		hay := strings.ToLower(strings.Join(append([]string{title}, rest...), "\n"))
		for _, w := range words {
			if !strings.Contains(hay, w) {
				return
			}
		}
		lowTitle := strings.ToLower(title)
		inTitle := true
		for _, w := range words {
			inTitle = inTitle && strings.Contains(lowTitle, w)
		}
		page := label[e.Section]
		if e.Heading != "" {
			page += " › " + T(e.Heading)
		}
		found = append(found, scored{settingsHit{e, page}, inTitle})
	}
	for _, id := range order {
		if shown[id] {
			consider(settingsEntry{Section: id}, label[id])
		}
	}
	for _, e := range slices.Concat(settingsEntries, plugins) {
		if !shown[e.Section] {
			continue
		}
		consider(e, T(e.Title), T(e.Hint), T(e.Heading), label[e.Section], e.Title, e.Hint)
	}
	slices.SortStableFunc(found, func(a, b scored) int {
		if a.title != b.title {
			return pick(a.title, -1, 1)
		}
		return cmp.Compare(rank(a.Section), rank(b.Section))
	})
	hits := make([]settingsHit, len(found))
	for i, f := range found {
		hits[i] = f.settingsHit
	}
	return hits
}

// pluginEntries is an entry for each plugin the daemon has, leading to its
// card, with the names of its blocks and settings as its hint.
func pluginEntries(m *model) []settingsEntry {
	var out []settingsEntry
	for _, p := range signal.Peek(m.plugins.List) {
		var names []string
		for _, b := range p.GetBlocks() {
			names = append(names, b.GetTitle())
		}
		for _, s := range p.GetSettings() {
			names = append(names, s.GetLabel())
		}
		out = append(out, settingsEntry{Section: pluginsSection, Title: p.GetId(), Hint: strings.Join(names, ", ")})
	}
	return out
}

// settingsResults is what the search found, each leading to its setting.
func settingsResults(m *model) ggui.Widget {
	return ggui.View(m.settings.Query, func(q string) ggui.Widget {
		hits := searchSettings(q, settingsShown(m), pluginEntries(m)...)
		if len(hits) == 0 {
			return widget.Box(widget.Center(muted(widget.Text(Tf("No settings match “%s”", strings.TrimSpace(q))).Size(13)))).Pad(48)
		}
		rows := []ggui.Widget{muted(widget.Text(Tf("%d results", len(hits))).Size(12.5))}
		for _, h := range hits {
			rows = append(rows, settingsResult(m, h))
		}
		list := widget.Column(rows...).Gap(4).Stretch()
		return skin.Scroll(widget.Align(widget.Box(widget.Padding(list, 28, 32)).MaxWidth(840)).Top())
	})
}

// settingsResult is one setting found: its title, where it is and its
// hint, which lead to it.
func settingsResult(m *model, h settingsHit) ggui.Widget {
	title := cmp.Or(T(h.Title), h.Page)
	lines := []ggui.Widget{
		widget.Row(
			widget.Text(title).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis(),
			muted(widget.Text(h.Page).Size(12).NoWrap().Ellipsis()),
		).Gap(10).Align(widget.AlignBaseline),
	}
	if h.Hint != "" {
		lines = append(lines, muted(widget.Text(T(h.Hint)).Size(12).MaxLines(2)))
	}
	return ui.ButtonWith(widget.Column(lines...).Gap(3).Stretch(), func(ggui.UI) { m.settings.show(h.Section, h.Title) }).
		Ghost().Start().Pad(10, 12).Radius(8).Name(title)
}

// settingsTargetKey is the title, in the window's language, of the setting
// a search led to on the page shown.
var settingsTargetKey = ggui.NewEnvKey[string]("settings target")

// settingsRevealRoom is how much is shown above and below a setting a
// search led to.
const settingsRevealRoom = 160

// settingsRow is a setting's row, marked and scrolled to when a search led
// to it.
type settingsRow struct {
	title    string
	child    ggui.Widget
	target   bool
	revealed bool
	mark     color.Color
}

func (r *settingsRow) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	want, _ := env.Get(settingsTargetKey)
	r.target = want != "" && want == r.title
	if r.target {
		if sought, _ := env.Get(soughtKey); sought != nil {
			*sought = true
		}
		// The accent, faint, over the card.
		c := color.NRGBAModel.Convert(ggui.ResolveColor(skin.AccentBright, env)).(color.NRGBA)
		c.A = 0x2e
		r.mark = c
	}
	return ggui.MeasureWidget(r.child, c, env)
}

func (r *settingsRow) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	if r.target {
		dst.FillRoundRect(rect, 8, r.mark)
		if !r.revealed {
			r.revealed = true
			// With room round it, so it does not land on the edge.
			dst.RequestReveal(ggui.Rct(ggui.Pt(rect.Origin.X, rect.Origin.Y-settingsRevealRoom), ggui.Sz(rect.Size.W, rect.Size.H+2*settingsRevealRoom)))
		}
	}
	dst.Paint(r.child, rect)
}

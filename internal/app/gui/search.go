package gui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Quick open (⌘P) finds a file of the project shown by the letters of its
// path, in order, and opens it. Search (⌘⇧F) finds a text in the project's
// files, in the right panel's Search tab, and opens a file at the line.
// Both ask the project's node, and leave out what .gitignore does.

// quickFiles is the project's files, as quick open last read them.
type quickFiles struct {
	Root    fileRoot
	Files   []string
	Loading bool
	Err     string
}

// openQuickOpen shows quick open, reading the project's files again.
func (m *model) openQuickOpen() {
	root := signal.Untrack(m.filesRoot)
	if root.Path == "" {
		return
	}
	signal.Set(m.pickers.QuickQuery, "")
	cur := m.pickers.quickFiles
	if cur.Root != root {
		cur = quickFiles{Root: root}
	}
	cur.Loading = true
	m.pickers.quickFiles = cur
	m.refreshQuick()
	signal.Set(m.pickers.QuickOpen, true)
	m.listProjectFiles(root, func(r *protocol.SearchResult, err error) {
		if m.pickers.quickFiles.Root != root {
			return
		}
		next := quickFiles{Root: root, Files: r.GetFiles()}
		if err != nil {
			next.Files, next.Err = m.pickers.quickFiles.Files, nodeErr(err)
		}
		m.pickers.quickFiles = next
		m.refreshQuick()
	})
}

// Quick Open and composer mentions use the same node and ignore rules.
func (m *model) listProjectFiles(root fileRoot, done func(*protocol.SearchResult, error)) {
	req := &protocol.Search{NodeId: m.remoteID(root.Node), Root: root.Path, Files: true}
	fetch(m, 25*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SearchResult, error) {
		return c.Search(ctx, req)
	}, done)
}

// maxQuick is how many files quick open lists for a search.
const maxQuick = 80

// refreshQuick lists the files that match what is typed again.
func (m *model) refreshQuick() {
	if m.pickers.quick != nil {
		m.pickers.quick.refresh()
	}
}

// quickRows are the files that match q, best first: the name and the
// folder it is in, their letters typed marked.
func (m *model) quickRows(q string) []pickRow {
	qf := m.pickers.quickFiles
	var rows []pickRow
	for _, f := range rankFiles(qf.Files, q, maxQuick) {
		p := f.Path
		it := fileItem{Key: dirKey(qf.Root.Node, joinPath(qf.Root.Path, p)), Node: qf.Root.Node, Path: joinPath(qf.Root.Path, p), Name: baseName(p)}
		dir := strings.TrimSuffix(strings.TrimSuffix(p, it.Name), "/")
		inDir, inName := splitHits(f.Hits, utf8.RuneCountInString(p)-utf8.RuneCountInString(it.Name))
		rows = append(rows, pickRow{Label: it.Name, Hits: inName, Detail: dir, DetailHits: inDir,
			Icon: icon(fileIconName(it.Name)).Size(15).Color(skin.Muted), Run: func() { m.openFile(it) }})
	}
	return rows
}

// rankedFile is a path that matched, and the runes of it that did.
type rankedFile struct {
	Path string
	Hits []int
}

// rankFiles is the paths holding q's letters in order, best first: the
// letters together, at the starts of words, and in the file's name score
// higher, and shorter paths before longer.
func rankFiles(paths []string, q string, n int) []rankedFile {
	type scored struct {
		rankedFile
		score int
	}
	var hits []scored
	for _, p := range paths {
		score, at, ok := fuzzyMatch(p, q)
		if !ok {
			continue
		}
		name := utf8.RuneCountInString(p[:strings.LastIndexByte(p, '/')+1])
		for _, i := range at {
			if i >= name {
				score += 2 // in the file's name
			}
		}
		hits = append(hits, scored{rankedFile{p, at}, score - len(p)/16})
		if q == "" && len(hits) == n {
			break
		}
	}
	if q != "" {
		slices.SortStableFunc(hits, func(a, b scored) int {
			if a.score != b.score {
				return b.score - a.score
			}
			return len(a.Path) - len(b.Path)
		})
	}
	out := make([]rankedFile, 0, min(len(hits), n))
	for _, h := range hits[:min(len(hits), n)] {
		out = append(out, h.rankedFile)
	}
	return out
}

// quickOpenDialog is quick open over the window.
func quickOpenDialog(m *model) ggui.Widget {
	m.pickers.quick = newPicker(m.pickers.QuickOpen, m.pickers.QuickQuery, m.quickRows)
	m.pickers.quick.Placeholder = T("Go to a file by its name…")
	m.pickers.quick.Name = T("Go to file")
	m.pickers.quick.Empty = T("No files match")
	m.pickers.quick.Action = T("Open")
	return m.pickers.quick.dialog()
}

// searchView is what the search last found.
type searchView struct {
	Root    fileRoot
	Query   string
	Result  *protocol.SearchResult
	Err     string
	Loading bool
}

// openSearch shows the search of the project, its field ready to type in.
func (m *model) openSearch() { m.overlays.openSearch() }

// searchDialog is the search of the project shown, over the window: a
// line found opens its file there and closes it.
func searchDialog(m *model) ggui.Widget {
	content := ggui.If(m.overlays.SearchOpen, func() ggui.Widget { return widget.Box(searchPanel(m)).Height(560) })
	return surface.Present(m.overlays.SearchOpen, ui.Dialog(T("Search the project"), content).Width(760))
}

// runSearch searches the project shown for what the Search field holds.
func (m *model) runSearch() {
	root := signal.Untrack(m.filesRoot)
	q := signal.Peek(m.overlays.SearchQuery)
	if root.Path == "" || strings.TrimSpace(q) == "" {
		return
	}
	signal.Set(m.overlays.Search, searchView{Root: root, Query: q, Loading: true})
	req := &protocol.Search{NodeId: m.remoteID(root.Node), Root: root.Path, Query: q}
	fetch(m, 25*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SearchResult, error) {
		return c.Search(ctx, req)
	}, func(r *protocol.SearchResult, err error) {
		if cur := signal.Peek(m.overlays.Search); cur.Root != root || cur.Query != q {
			return // another search since
		}
		next := searchView{Root: root, Query: q, Result: r}
		if err != nil {
			next.Err = nodeErr(err)
		}
		signal.Set(m.overlays.Search, next)
	})
}

// searchPanel is the search: a field, and the lines found, by file.
func searchPanel(m *model) ggui.Widget {
	field := ui.TextField(m.overlays.SearchQuery).Placeholder(T("Search the project's files")).Name(T("Search")).
		OnSubmit(func(string) { m.runSearch() })
	focus := m.overlays.attachSearchField(field)
	results := ggui.View(m.overlays.Search, func(v searchView) ggui.Widget {
		switch {
		case v.Loading:
			return widget.Box(widget.Center(ui.Spinner())).Height(80)
		case v.Err != "":
			return widget.Box(muted(widget.Text(v.Err).Size(12.5))).Pad(14, 16)
		case v.Query == "":
			return widget.Box(muted(widget.Text(T("Type a text and press Enter. A capital letter matches the case.")).Size(12.5))).Pad(14, 16)
		case len(v.Result.GetMatches()) == 0:
			return widget.Box(muted(widget.Text(T("Nothing found.")).Size(12.5))).Pad(14, 16)
		}
		return searchResults(m, v)
	})
	return widget.Column(
		widget.Box(widget.Row(widget.Expanded(focus), iconButton("search", T("Search"), m.runSearch)).Gap(6)).Pad(8, 10),
		hline(),
		widget.Expanded(skin.Scroll(results)),
	).Stretch()
}

// searchResults lists the lines found under their files.
func searchResults(m *model, v searchView) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}
	fold := strings.IndexFunc(v.Query, unicode.IsUpper) < 0
	var rows []ggui.Widget
	files := 0
	for i, match := range v.Result.GetMatches() {
		if i == 0 || v.Result.GetMatches()[i-1].GetPath() != match.GetPath() {
			files++
			n := 0
			for _, o := range v.Result.GetMatches()[i:] {
				if o.GetPath() != match.GetPath() {
					break
				}
				n++
			}
			rows = append(rows, widget.Box(widget.Row(
				icon(fileIconName(baseName(match.GetPath()))).Size(14),
				widget.Expanded(widget.Text(match.GetPath()).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
				muted(widget.Text(fmt.Sprint(n)).Size(11.5)),
			).Gap(7)).Pad(6, 12, 2, 12))
		}
		it := fileItem{Key: dirKey(v.Root.Node, joinPath(v.Root.Path, match.GetPath())), Node: v.Root.Node, Path: joinPath(v.Root.Path, match.GetPath()), Name: baseName(match.GetPath())}
		line := match.GetLine()
		text := strings.TrimLeft(untab(match.GetText()), " ")
		row := widget.Row(
			widget.Box(widget.Text(fmt.Sprint(match.GetLine())).Style(mono).Color(skin.ExtraMuted).NoWrap()).Width(36),
			widget.Expanded(markQuery(text, v.Query, fold, mono)),
		).Gap(4)
		rows = append(rows, ui.ButtonWith(row, func(ggui.UI) { m.overlays.closeSearch(); m.openFileAt(it, int(line)) }).Ghost().Pad(2, 12, 2, 18).Radius(0).
			Name(fmt.Sprintf("%s:%d", match.GetPath(), match.GetLine())))
	}
	note := Tf("%d results in %d files", len(v.Result.GetMatches()), files)
	if v.Result.GetTruncated() {
		note = Tf("The first %d results, in %d files", len(v.Result.GetMatches()), files)
	}
	head := widget.Box(muted(widget.Text(note).Size(11.5))).Pad(8, 12, 2, 12)
	return widget.Column(append([]ggui.Widget{head}, rows...)...).Stretch()
}

// markQuery is a found line, the query in it marked.
func markQuery(text, q string, fold bool, mono ggui.TextStyle) ggui.Widget {
	hay := text
	if fold {
		hay, q = strings.ToLower(text), strings.ToLower(q)
	}
	i := strings.Index(hay, q)
	if i < 0 || len(hay) != len(text) {
		return widget.Text(text).Style(mono).NoWrap().Ellipsis()
	}
	return widget.RichText(
		widget.Span(text[:i]),
		widget.Span(text[i:i+len(q)]).Color(skin.AccentBright).Weight(ggui.WeightSemibold),
		widget.Span(text[i+len(q):]),
	).Style(mono).NoWrap().Ellipsis()
}

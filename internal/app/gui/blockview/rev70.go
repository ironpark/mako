package blockview

import (
	"fmt"
	"image/color"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// logLineItem wraps a protocol.UiLogLine with a stable key for widget.LinesKeyed.
type logLineItem struct {
	key  string
	line *protocol.UiLogLine
}

// logNode renders a virtualized rich-text log/output viewer backed by ggui's
// widget.LinesKeyed so multi-thousand-line outputs stay smooth and support
// cross-line selection and copy.
func (v *treeView) logNode(n *protocol.UiNode) ggui.Widget {
	id := n.GetId()
	rawLines := n.GetLogLines()
	filterSt := v.form.local(id+"\x00logfilter", "")
	copied := ggui.State(false)

	allText := func() string {
		var b strings.Builder
		for i, l := range rawLines {
			if i > 0 {
				b.WriteByte('\n')
			}
			if ts := l.GetTs(); ts != "" {
				b.WriteString(ts)
				b.WriteByte(' ')
			}
			if p := l.GetPrefix(); p != "" {
				b.WriteString(p)
				b.WriteByte(' ')
			}
			b.WriteString(l.GetText())
		}
		return b.String()
	}

	copyBtn := ggui.View(copied, func(done bool) ggui.Widget {
		glyph := pick(done, "check", "copy")
		col := pick[color.Color](done, skin.DiffAdded, skin.Muted)
		tip := pick(done, T("Copied"), T("Copy log"))
		return ui.Tooltip(ui.ButtonWith(icon(glyph).Size(12).Color(col), func(turn ggui.UI) {
			ggui.CurrentClipboard().Write(allText())
			turn.Set(copied, true)
		}).Ghost().Pad(4).Radius(5).Name(tip), tip)
	})

	filtered := ggui.Map(filterSt, func(q string) []logLineItem {
		needle := strings.ToLower(strings.TrimSpace(q))
		out := make([]logLineItem, 0, len(rawLines))
		for i, l := range rawLines {
			if needle != "" {
				if !strings.Contains(strings.ToLower(l.GetText()), needle) &&
					!strings.Contains(strings.ToLower(l.GetPrefix()), needle) &&
					!strings.Contains(strings.ToLower(l.GetTs()), needle) {
					continue
				}
			}
			key := l.GetId()
			if key == "" {
				key = fmt.Sprintf("#%d", i)
			}
			out = append(out, logLineItem{key: key, line: l})
		}
		return out
	})

	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5, Color: skin.Fg}
	linesW := widget.LinesKeyed(filtered, func(it logLineItem) string { return it.key }, func(it logLineItem) []widget.TextSpan {
		l := it.line
		spans := make([]widget.TextSpan, 0, 3)
		if ts := l.GetTs(); ts != "" {
			spans = append(spans, widget.Span(ts+" ").Color(skin.ExtraMuted))
		}
		if p := l.GetPrefix(); p != "" {
			pCol := toneColor(cmpTone(l.GetTone(), "muted"))
			spans = append(spans, widget.Span(p+" ").Color(pCol).Weight(ggui.WeightSemibold))
		}
		msgCol := toneColor(l.GetTone())
		spans = append(spans, widget.Span(l.GetText()).Color(msgCol))
		return spans
	}).Style(mono).Wrap(true)

	sc := skin.Scroll(widget.Box(linesW).Pad(6, 8)).
		Key(v.block + "\x00" + v.scope + "\x00log\x00" + id).
		Gutter()
	if n.GetVariant() == "follow" {
		sc = sc.FollowEnd()
	}

	var body ggui.Widget = sc
	if h := n.GetMaxHeight(); h > 0 {
		body = widget.Box(sc).Height(h)
	} else if !n.GetFill() {
		estH := min(float64(max(len(rawLines), 1))*18+24, 320)
		if estH < 96 {
			estH = 96
		}
		body = widget.Box(sc).Height(estH)
	}

	filterField := v.bindHostKeys(ui.TextField(filterSt).
		Key(v.block + "\x00" + v.scope + "\x00logfilter\x00" + id).
		Placeholder(T("Filter log…")).
		Name(T("Filter log")))

	var headParts []ggui.Widget
	headParts = append(headParts, icon("terminal").Size(13).Color(skin.Muted))
	if capTxt := n.GetText(); capTxt != "" {
		headParts = append(headParts, widget.Text(capTxt).Size(12).Weight(ggui.WeightMedium).Color(skin.Fg).NoWrap())
	}
	if desc := n.GetDescription(); desc != "" {
		headParts = append(headParts, widget.Text(desc).Size(11).Color(skin.Muted).NoWrap().Ellipsis())
	}
	headParts = append(headParts,
		widget.Text(fmt.Sprintf("%d", len(rawLines))).Size(11).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted).NoWrap(),
		widget.Spacer(),
		widget.Box(filterField).Width(160),
		copyBtn,
	)
	header := widget.Box(widget.Row(headParts...).Gap(6).Align(widget.AlignCenter)).Pad(4, 8).Fill(skin.Surface2).
		Corners(ggui.Corners{TopLeft: 7, TopRight: 7})

	var colItems []ggui.Widget
	colItems = append(colItems, header, hline())
	if n.GetFill() {
		colItems = append(colItems, widget.Expanded(body))
	} else {
		colItems = append(colItems, body)
	}
	return widget.Box(widget.Column(colItems...).Stretch()).
		Fill(skin.Surface1).Border(1, skin.Border).Radius(8)
}

// kvNode renders a structured key-value metadata table with optional icons,
// monospace values, OverflowTooltip truncation, and 1-click copy buttons.
func (v *treeView) kvNode(n *protocol.UiNode) ggui.Widget {
	items := n.GetKvItems()
	variant := n.GetVariant()
	compact := variant == "compact"
	striped := variant == "striped"
	padV, padH := 6.0, 10.0
	if compact {
		padV, padH = 3.5, 8.0
	}

	var rows []ggui.Widget
	if n.GetText() != "" || n.GetDescription() != "" {
		var hdr []ggui.Widget
		if n.GetText() != "" {
			hdr = append(hdr, widget.Text(n.GetText()).Size(12).Weight(ggui.WeightSemibold).Color(skin.Fg).NoWrap())
		}
		if n.GetDescription() != "" {
			hdr = append(hdr, widget.Text(n.GetDescription()).Size(11).Color(skin.Muted).NoWrap().Ellipsis())
		}
		headBox := widget.Box(widget.Row(hdr...).Gap(8).Align(widget.AlignCenter)).Pad(5, padH).Fill(skin.Surface2)
		if len(items) == 0 {
			headBox = headBox.Radius(7)
		} else {
			headBox = headBox.Corners(ggui.Corners{TopLeft: 7, TopRight: 7})
		}
		rows = append(rows, headBox)
		if len(items) > 0 {
			rows = append(rows, hline())
		}
	}

	for i, it := range items {
		if i > 0 {
			rows = append(rows, hline())
		}
		var keyParts []ggui.Widget
		if ic := it.GetIcon(); ic != "" {
			keyParts = append(keyParts, pluginIcon(ic).Size(12.5).Color(skin.Muted))
		}
		keyTxt := widget.Text(it.GetKey()).Size(12).Color(skin.Muted).NoWrap().Ellipsis()
		keyParts = append(keyParts, widget.Shrinkable(ui.OverflowTooltip(keyTxt)))
		keyCell := widget.Row(keyParts...).Gap(5).Align(widget.AlignCenter)

		valTxt := widget.Text(it.GetValue()).Size(12).Color(toneColor(it.GetTone())).NoWrap().Ellipsis()
		if it.GetMono() {
			valTxt = valTxt.Font(ggui.DefaultMonoFont()).Size(11.5)
		}
		var valParts []ggui.Widget
		valParts = append(valParts, widget.Expanded(ui.OverflowTooltip(valTxt)))
		if it.GetCopyable() && it.GetValue() != "" {
			val := it.GetValue()
			copied := ggui.State(false)
			valParts = append(valParts, ggui.View(copied, func(done bool) ggui.Widget {
				glyph := pick(done, "check", "copy")
				col := pick[color.Color](done, skin.DiffAdded, skin.Muted)
				tip := pick(done, T("Copied"), T("Copy"))
				return ui.Tooltip(ui.ButtonWith(icon(glyph).Size(11.5).Color(col), func(turn ggui.UI) {
					ggui.CurrentClipboard().Write(val)
					turn.Set(copied, true)
				}).Ghost().Pad(3).Radius(4).Name(tip), tip)
			}))
		}
		valCell := widget.Row(valParts...).Gap(4).Align(widget.AlignCenter)

		rowW := widget.Row(
			widget.Flex(keyCell, 0.38),
			widget.Flex(valCell, 0.62),
		).Gap(8).Align(widget.AlignCenter)
		box := widget.Box(rowW).Pad(padV, padH)
		if striped && i%2 == 1 {
			box = box.Fill(skin.Surface1)
			if i == len(items)-1 {
				box = box.Corners(ggui.Corners{BottomLeft: 7, BottomRight: 7})
			}
		}
		rows = append(rows, box)
	}
	if len(rows) == 0 {
		return widget.EmptyBox()
	}
	return widget.Box(widget.Column(rows...).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8)
}

// comboboxNode renders a searchable filterable option selector supporting up to
// 500 options with autoFocus and optional debounceMs.
func (v *treeView) comboboxNode(n *protocol.UiNode, fullWidth bool) ggui.Widget {
	id := n.GetId()
	opts := n.GetOptions()
	field := v.form.field(id, n.GetValue())
	openSt := v.form.local(id+"\x00cbopen", "false")
	lastSent := v.form.local(id+"\x00cblast", n.GetValue())
	ph := cmpTone(n.GetPlaceholder(), cmpTone(n.GetText(), T("Search or choose…")))
	delayMs := int(n.GetDebounceMs())

	commit := func(s string, immediate bool) {
		signal.Set(field, s)
		if !n.GetChange() {
			return
		}
		if immediate || delayMs <= 0 {
			v.form.cancelDebounce(id)
			if s == signal.Get(lastSent) {
				return
			}
			signal.Set(lastSent, s)
			v.send(id, protocol.UiChange, s)
			return
		}
		v.form.sendDebounced(id, delayMs, func() {
			if s == signal.Get(lastSent) {
				return
			}
			signal.Set(lastSent, s)
			v.send(id, protocol.UiChange, s)
		})
	}

	tf := v.bindHostKeys(ui.TextField(field).
		Key(v.block + "\x00" + v.scope + "\x00" + v.instance + id).
		Placeholder(ph).
		Name(cmpTone(ph, T("Combobox"))).
		Disabled(n.GetDisabled())).
		OnChange(func(s string) {
			signal.Set(openSt, "true")
			if delayMs > 0 {
				commit(s, false)
			}
		}).
		OnBlur(func(s string) {
			if delayMs <= 0 {
				commit(s, true)
			}
		}).
		OnSubmit(func(s string) {
			v.form.cancelDebounce(id)
			// Snap to first matching option when user presses Enter on a filter prefix.
			picked := s
			if q := strings.ToLower(strings.TrimSpace(s)); q != "" {
				for _, o := range opts {
					if strings.ToLower(o) == q {
						picked = o
						break
					}
				}
				if picked == s {
					for _, o := range opts {
						if strings.Contains(strings.ToLower(o), q) {
							picked = o
							break
						}
					}
				}
			}
			signal.Set(field, picked)
			signal.Set(lastSent, picked)
			signal.Set(openSt, "false")
			if n.GetChange() {
				v.send(id, protocol.UiSubmit, picked)
			}
		})

	toggleBtn := ui.ButtonWith(icon("chevron-down").Size(13).Color(skin.Muted), func(turn ggui.UI) {
		if signal.Get(openSt) == "true" {
			turn.Set(openSt, "false")
		} else {
			turn.Set(openSt, "true")
		}
	}).Ghost().Pad(4).Radius(5).Disabled(n.GetDisabled()).Name(T("Toggle options"))

	header := widget.Row(widget.Expanded(v.maybeAutoFocus(id, n.GetAutoFocus(), tf)), toggleBtn).Gap(4).Align(widget.AlignCenter)

	dropdown := ggui.Reactive(func() ggui.Widget {
		if signal.Get(openSt) != "true" || n.GetDisabled() || len(opts) == 0 {
			return widget.EmptyBox()
		}
		cur := signal.Get(field)
		needle := strings.ToLower(strings.TrimSpace(cur))
		matches := make([]string, 0, min(len(opts), 32))
		for _, o := range opts {
			if needle == "" || strings.Contains(strings.ToLower(o), needle) {
				matches = append(matches, o)
			}
		}
		if len(matches) == 0 {
			return widget.Box(muted(widget.Text(T("No matching options")).Size(11.5))).
				Pad(6, 8).Fill(skin.Surface1).Border(1, skin.Border).Radius(6)
		}
		btns := make([]ggui.Widget, 0, len(matches))
		for _, opt := range matches {
			o := opt
			selected := o == cur
			lbl := widget.Text(o).Size(12).
				Weight(pick(selected, ggui.WeightSemibold, ggui.WeightRegular)).
				Color(pick[color.Color](selected, skin.AccentBright, skin.Fg)).
				NoWrap().Ellipsis()
			btns = append(btns, ui.ButtonWith(lbl, func(turn ggui.UI) {
				turn.Set(openSt, "false")
				commit(o, true)
			}).Start().Ghost().Pad(4, 8).Radius(4).Name(o))
		}
		list := widget.Column(btns...).Gap(1).Stretch()
		return widget.Box(skin.Scroll(list).Gutter()).
			MaxHeight(200).Fill(skin.Surface1).Border(1, skin.Border).Radius(6).Pad(3)
	})

	col := widget.Column(header, dropdown).Gap(4).Stretch()
	if fullWidth {
		return col
	}
	return widget.Box(col).MaxWidth(280)
}

// dataTableNode renders a virtualized data-driven table (up to 2,000 rows)
// using widget.Each inside a guttered scroll container.
func (v *treeView) dataTableNode(n *protocol.UiNode, bare bool) ggui.Widget {
	hdrs := n.GetLabels()
	rows := n.GetTableRows()
	numCols := len(hdrs)
	for _, r := range rows {
		if len(r.GetCells()) > numCols {
			numCols = len(r.GetCells())
		}
	}
	if numCols == 0 {
		numCols = 1
	}

	variant := n.GetVariant()
	compact := variant == "compact"
	striped := variant == "striped"
	rowPadV, rowPadH := 6.0, 10.0
	estRowH := 32.0
	if compact {
		rowPadV, rowPadH = 3.5, 8.0
		estRowH = 24.0
	}

	sortCol, sortDir := "", ""
	if val := n.GetValue(); val != "" {
		if c, d, ok := strings.Cut(val, ":"); ok {
			sortCol, sortDir = c, d
		} else {
			sortCol = val
		}
	}
	sortable := !bare && n.GetChange() && !n.GetDisabled()
	tappable := !bare && n.GetTap() && !n.GetDisabled()
	tableID := n.GetId()
	const colGap = 8.0

	var parts []ggui.Widget
	if desc := n.GetDescription(); desc != "" {
		parts = append(parts, widget.Box(widget.Text(desc).Size(11.5).Color(skin.Muted)).Pad(4, rowPadH).Fill(skin.Surface2), hline())
	}
	if len(hdrs) > 0 {
		cols := make([]ggui.Widget, numCols)
		for i := range numCols {
			label := ""
			if i < len(hdrs) {
				label = hdrs[i]
			}
			activeSort := label != "" && label == sortCol
			hdrColor := color.Color(skin.Muted)
			if activeSort {
				hdrColor = skin.Fg
			}
			hdrTxt := widget.Text(label).Size(11.5).Weight(ggui.WeightSemibold).Color(hdrColor).NoWrap().Ellipsis()
			var hdr ggui.Widget = ui.OverflowTooltip(hdrTxt)
			if activeSort {
				chev := "chevron-up"
				if sortDir == "desc" {
					chev = "chevron-down"
				}
				hdr = widget.Row(widget.Shrinkable(hdr), icon(chev).Size(12).Color(skin.AccentBright)).Gap(3).Align(widget.AlignCenter)
			}
			if sortable && label != "" {
				colName := label
				hdr = ui.ButtonWith(hdr, func(ggui.UI) { v.send(tableID, protocol.UiChange, colName) }).
					Ghost().Pad(2, 4).Radius(4).Name(Tf("Sort by %s", colName))
			}
			cols[i] = widget.Flex(widget.HugY(widget.Align(hdr).At(0, 0.5)), 1)
		}
		parts = append(parts, widget.Box(widget.Row(cols...).Gap(colGap).Align(widget.AlignCenter)).Pad(rowPadV, rowPadH).Fill(skin.Surface1), hline())
	}

	type indexedRow struct {
		idx int
		row *protocol.UiTableRow
	}
	entries := make([]indexedRow, len(rows))
	for i, r := range rows {
		entries[i] = indexedRow{idx: i, row: r}
	}

	list := widget.VirtualList(ggui.Const(entries), func(e indexedRow) int { return e.idx }, func(_ ggui.Build, _ int, item ggui.Source[indexedRow]) ggui.Widget {
		return ggui.View(item, func(ir indexedRow) ggui.Widget {
			r := ir.row
			cells := r.GetCells()
			cols := make([]ggui.Widget, numCols)
			rowTone := toneColor(r.GetTone())
			for j := range numCols {
				txt := ""
				if j < len(cells) {
					txt = cells[j]
				}
				tw := widget.Text(txt).Size(12).Color(rowTone).NoWrap().Ellipsis()
				var cell ggui.Widget = ui.OverflowTooltip(tw)
				if j == numCols-1 && len(r.GetBadges()) > 0 {
					cell = widget.Row(widget.Shrinkable(cell), widget.Row(renderBadges(r.GetBadges())...).Gap(4)).Gap(6).Align(widget.AlignCenter)
				}
				cols[j] = widget.Flex(widget.HugY(widget.Align(cell).At(0, 0.5)), 1)
			}
			rowW := widget.Row(cols...).Gap(colGap).Align(widget.AlignCenter)
			rowID := r.GetId()
			var wrapped ggui.Widget
			if tappable {
				btn := ui.ButtonWith(rowW, func(ggui.UI) { v.send(tableID, protocol.UiTap, rowID) }).
					Ghost().Pad(rowPadV, rowPadH).Radius(0).Name(strings.Join(cells, " "))
				if striped && ir.idx%2 == 1 {
					wrapped = widget.Box(btn).Fill(skin.Surface1)
				} else {
					wrapped = btn
				}
			} else {
				box := widget.Box(rowW).Pad(rowPadV, rowPadH)
				if striped && ir.idx%2 == 1 {
					box = box.Fill(skin.Surface1)
				}
				wrapped = box
			}
			if !bare && n.GetContextMenu() != "" {
				wrapped = v.withContextMenu(wrapped, n, rowID, strings.Join(cells, " "))
			}
			if ir.idx > 0 {
				return widget.Column(hline(), wrapped).Stretch()
			}
			return wrapped
		})
	}).Stretch().EstimatedExtent(estRowH)

	maxH := n.GetMaxHeight()
	if maxH <= 0 {
		maxH = min(float64(len(rows))*estRowH+8, 360)
		if maxH < 48 {
			maxH = 48
		}
	}
	sc := skin.Scroll(list).
		Key(v.block + "\x00" + v.scope + "\x00table\x00" + tableID).
		Gutter()
	if n.GetFill() {
		parts = append(parts, widget.Expanded(sc))
	} else {
		parts = append(parts, widget.Box(sc).Height(maxH))
	}

	return v.maybeDragDrop(widget.Box(widget.Column(parts...).Stretch()).Border(1, skin.Border).Radius(8).Clip(), n, bare)
}

// Shortcut binding support ---------------------------------------------------

type shortcutBinding struct {
	chord  ggui.Chord
	nodeID string
}

func (v *treeView) indexShortcuts(root *protocol.UiNode) {
	v.shortcuts = nil
	var walk func(n *protocol.UiNode)
	walk = func(n *protocol.UiNode) {
		if n == nil {
			return
		}
		// Context menu items depend on the right-clicked target's contextArg,
		// so skip registering global chords for them (their shortcut hints are
		// still rendered inside the menu itself).
		if n.GetKind() == "menu" && n.GetVariant() == "context" {
			return
		}
		if sc := n.GetShortcut(); sc != "" && n.GetTap() && !n.GetDisabled() {
			if ch, ok := parseShortcutChord(sc); ok {
				v.shortcuts = append(v.shortcuts, shortcutBinding{chord: ch, nodeID: n.GetId()})
			}
		}
		for _, c := range n.GetChildren() {
			walk(c)
		}
	}
	walk(root)
}

func (v *treeView) withShortcuts(w ggui.Widget) ggui.Widget {
	if len(v.shortcuts) == 0 {
		return w
	}
	first := v.shortcuts[0]
	firstID := first.nodeID
	sc := widget.Shortcut(w, first.chord, func() { v.send(firstID, protocol.UiTap, "") })
	for _, b := range v.shortcuts[1:] {
		id := b.nodeID
		sc = sc.Add(b.chord, func() { v.send(id, protocol.UiTap, "") })
	}
	return sc
}

// parseShortcutChord normalizes plugin shortcut specs (mapping "mod"/"command"
// to ggui's platform-aware "cmd" modifier and "opt" to "alt") and parses them
// via ggui.ParseChord.
func parseShortcutChord(spec string) (ggui.Chord, bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(spec)), "+")
	if len(parts) == 0 {
		return ggui.Chord{}, false
	}
	norm := make([]string, 0, len(parts))
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return ggui.Chord{}, false
		}
		if i < len(parts)-1 {
			switch p {
			case "mod", "command":
				p = "cmd"
			case "opt":
				p = "alt"
			}
		}
		norm = append(norm, p)
	}
	ch, err := ggui.ParseChord(strings.Join(norm, "+"))
	if err != nil {
		return ggui.Chord{}, false
	}
	return ch, true
}

func formatShortcutHint(spec string) string {
	if ch, ok := parseShortcutChord(spec); ok {
		return ch.Label()
	}
	return strings.ToUpper(strings.TrimSpace(spec))
}

// Auto-focus support on blockForm --------------------------------------------

func (v *treeView) maybeAutoFocus(id string, want bool, w ggui.Widget) ggui.Widget {
	if !want {
		return w
	}
	return widget.AutoFocus(w).Key(v.block + "\x00" + v.scope + "\x00" + v.instance + "\x00af\x00" + id)
}

// Debounce support on blockForm ----------------------------------------------

type debounceEntry struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
	seq    map[string]uint64
}

func (f *blockForm) sendDebounced(id string, delayMs int, fn func()) {
	if f.debounces == nil {
		f.debounces = &debounceEntry{
			timers: map[string]*time.Timer{},
			seq:    map[string]uint64{},
		}
	}
	host, hasHost := ggui.LookupHost()
	f.debounces.mu.Lock()
	if prev := f.debounces.timers[id]; prev != nil {
		prev.Stop()
	}
	seq := f.debounces.seq[id] + 1
	f.debounces.seq[id] = seq
	run := func() {
		f.debounces.mu.Lock()
		ok := f.debounces.seq[id] == seq
		if ok {
			delete(f.debounces.timers, id)
		}
		f.debounces.mu.Unlock()
		if ok {
			fn()
		}
	}
	f.debounces.timers[id] = time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
		if hasHost && host != nil {
			host.Post(run)
		} else {
			run()
		}
	})
	f.debounces.mu.Unlock()
}

func (f *blockForm) cancelDebounce(id string) {
	if f.debounces == nil {
		return
	}
	f.debounces.mu.Lock()
	f.debounces.seq[id]++
	if prev := f.debounces.timers[id]; prev != nil {
		prev.Stop()
		delete(f.debounces.timers, id)
	}
	f.debounces.mu.Unlock()
}

func (f *blockForm) cancelAllDebounces() {
	if f.debounces == nil {
		return
	}
	f.debounces.mu.Lock()
	for id, t := range f.debounces.timers {
		// Bump the sequence too: a timer that already fired has posted
		// its run, which must now find itself superseded.
		f.debounces.seq[id]++
		t.Stop()
		delete(f.debounces.timers, id)
	}
	f.debounces.mu.Unlock()
}

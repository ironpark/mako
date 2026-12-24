package gui

import (
	"cmp"
	"encoding/json"
	"image/color"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	gitops "github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The work log is what an agent did between two things it said: consecutive
// calls of the same tool share one tile. Calls of a sort that read as one
// share a row: the files it read, its edits (a tab a file), the subagents
// it started and the agents it had mako spawn. A row opens to what the
// call did: an edit's diff, a search's matches with what matched marked, a
// command's statements, laid out, and its output, read as the table it
// often is.

// workKind is what a call does, as the log colours it.
type workKind uint8

const (
	workEdit workKind = iota
	workSearch
	workRead
	workRun
	workDelegate
	workWeb
	workPlan
	workMessage
	workOther
	workKinds
)

func workKindOf(msg *protocol.ChatMessage) workKind {
	switch msg.GetKind() {
	case protocol.ToolPatch, protocol.ToolEdit, protocol.ToolMultiEdit, protocol.ToolWrite:
		return workEdit
	case protocol.ToolSearch:
		return workSearch
	case protocol.ToolRead:
		return workRead
	case protocol.ToolShell, protocol.ToolCommand:
		return workRun
	case protocol.ToolTask, protocol.ToolSpawn:
		return workDelegate
	case protocol.ToolFetch, protocol.ToolWebSearch:
		return workWeb
	case protocol.ToolTodo, protocol.ToolPlan, protocol.ToolExitPlan:
		return workPlan
	case protocol.ToolMessage:
		return workMessage
	}
	return workOther
}

// workRow is the calls the log draws under one tile, with the subagent each
// started, if any.
type workRow struct {
	msgs   []*protocol.ChatMessage
	agents []*protocol.SubAgent
}

// Rows of several calls, by what joins them.
const (
	mergeRead   = "read"
	mergeEdit   = "edit"
	mergeTask   = "task"
	mergeSpawn  = "spawn"
	mergeSwarm  = "swarm"
	mergeSingle = ""
)

// workMerge is the sort of row a call shares with a call of its sort just
// before it, mergeSingle for one that has a row of its own.
func workMerge(msg *protocol.ChatMessage) string {
	if isSwarmSyncTool(msg) {
		return mergeSwarm
	}
	if msg.GetOutput() {
		return mergeSingle
	}
	switch msg.GetKind() {
	case protocol.ToolRead:
		return mergeRead
	case protocol.ToolPatch, protocol.ToolEdit, protocol.ToolMultiEdit, protocol.ToolWrite:
		return mergeEdit
	case protocol.ToolTask:
		return mergeTask
	case protocol.ToolSpawn:
		return mergeSpawn
	}
	if msg.GetTool() != "" {
		return "tool:" + msg.GetTool()
	}
	return mergeSingle
}

// workRows cuts a run of calls into the log's rows.
func workRows(msgs []*protocol.ChatMessage, agents []*protocol.SubAgent) []workRow {
	var rows []workRow
	last := mergeSingle
	for i, msg := range msgs {
		var a *protocol.SubAgent
		if i < len(agents) {
			a = agents[i]
		}
		merge := workMerge(msg)
		if merge != mergeSingle && merge == last {
			r := &rows[len(rows)-1]
			r.msgs = append(r.msgs, msg)
			r.agents = append(r.agents, a)
			continue
		}
		rows = append(rows, workRow{msgs: []*protocol.ChatMessage{msg}, agents: []*protocol.SubAgent{a}})
		last = merge
	}
	return rows
}

// workLog draws a run of calls, a row for each set of calls that read as
// one, on a spine through their tiles.
func workLog(m *model, id string, state *chatState, t chatTurnItem) ggui.Widget {
	rows := workRows(t.Messages, t.Agents)
	views := make([]ggui.Widget, len(rows))
	for i, r := range rows {
		views[i] = workRowView(m, id, state, r, workLinks{before: i > 0, after: i+1 < len(rows)})
	}
	return workColumn(views)
}

// tookText says how long something took: "820ms", "1.8s", "2m 05s".
func tookText(ms int64) string {
	switch {
	case ms < 1000:
		return Tf("%dms", ms)
	case ms < 60_000:
		return Tf("%.1fs", float64(ms)/1000)
	}
	s := ms / 1000
	return Tf("%dm %02ds", s/60, s%60)
}

// workTileSize is a row's tile, and the room its fold's chevron takes in
// the log's line.
const workTileSize = 26
const workRowGap = 3

type workLinks struct {
	before, after bool
	continuation  bool // the summary above this row already shows its tile
}

// workRowView is a row of the log, as its calls' sort draws it.
func workRowView(m *model, id string, state *chatState, r workRow, links workLinks) ggui.Widget {
	first := r.msgs[0]
	kind := workMerge(first)
	if len(r.msgs) > 1 && strings.HasPrefix(kind, "tool:") {
		if !links.continuation {
			return repeatedCalls(m, id, state, r, links.before, links.after)
		}
		rows := make([]ggui.Widget, len(r.msgs))
		for i, msg := range r.msgs {
			rows[i] = callContinuation(m, id, state, msg, i == len(rows)-1, links.after)
		}
		return workColumn(rows)
	}
	var tile ggui.Widget
	if links.continuation {
		tile = workMarker(first, true)
	} else {
		tile = workTile(m, id, r, workTileSize)
	}
	var row ggui.Widget
	switch kind {
	case mergeRead:
		row = readRow(m, id, r, tile)
	case mergeEdit:
		row = editRow(m, id, state, r, tile)
	case mergeTask:
		row = subagentRow(m, id, r, tile)
	case mergeSpawn:
		row = spawnRow(m, id, r, tile)
	case mergeSwarm:
		row = swarmRow(m, id, state, r, tile)
	default:
		row = singleCall(m, id, state, first, tile).view()
	}
	return surface.Widget(&workSpine{child: row, before: links.before, after: links.after})
}

// A summary already owns the group's tile. Continue on its axis, with
// only a dot on the last call and independent folds for each result.
func workMarker(msg *protocol.ChatMessage, last bool) ggui.Widget {
	if !last {
		return widget.EmptyBox().Size(workTileSize, workTileSize)
	}
	_, hue := workLook(msg)
	if msg.GetError() {
		hue = skin.DotDown
	}
	return widget.Box(widget.Center(sizedDot(7, hue))).Size(workTileSize, workTileSize)
}

func callContinuation(m *model, id string, state *chatState, msg *protocol.ChatMessage, last, after bool) ggui.Widget {
	row := singleCall(m, id, state, msg, workMarker(msg, last))
	return surface.Widget(&workSpine{child: row.view(), before: true, after: after || !last})
}

// The group and its individual results fold independently. Keep the group
// keyed to its first call so appending another call preserves the fold.
func repeatedCalls(m *model, id string, state *chatState, r workRow, before, after bool) ggui.Widget {
	first := r.msgs[0]
	open := state.toolOpen("group:"+chatMessageKey(first), true)
	name, _ := toolDisplay(first)
	count := Tf("%d tool calls", len(r.msgs))
	label := name + " · " + count
	expanded := signal.Derived(signal.Getter(open))
	collapse := Tf("Collapse %s", label)
	tile := func() ggui.Widget {
		return hoverZoom(workTile(m, id, r, workTileSize))
	}
	button := ui.ButtonWith(tile(), func(turn ggui.UI) { turn.Set(open, false) }).Ghost().Pad(0).Radius(9).Name(collapse)
	firstCall := singleCall(m, id, state, first, ui.Tooltip(button, collapse))

	// Only the header changes in place. Reveal the first result and the
	// remaining calls together so an open result never jumps out of view.
	head := crossfade(expanded, func(show bool) ggui.Widget {
		if show {
			return surface.Widget(&workSpine{child: firstCall.head, before: before, after: true})
		}
		summary := workHead(open, tile(), name, workMid(count, skin.Muted), nil, Tf("Expand %s", label))
		return surface.Widget(&workSpine{child: summary, before: before, after: after})
	})
	body := reveal(expanded, func() ggui.Widget {
		rows := make([]ggui.Widget, len(r.msgs))
		rows[0] = surface.Widget(&workSpine{child: firstCall.body(), before: true, after: true})
		for i := 1; i < len(r.msgs); i++ {
			rows[i] = callContinuation(m, id, state, r.msgs[i], i == len(r.msgs)-1, after)
		}
		return workColumn(rows)
	})
	return widget.Column(head, body).Stretch()
}

func singleCall(m *model, id string, state *chatState, msg *protocol.ChatMessage, tile ggui.Widget) callFold {
	var row callFold
	switch msg.GetKind() {
	case protocol.ToolShell:
		row = shellRow(m, id, state, msg, tile)
	case protocol.ToolSearch:
		row = searchRow(m, id, state, msg, tile)
	default:
		row = plainRow(m, id, state, msg, tile)
	}
	images := msg.GetImages()
	if len(images) == 0 {
		return row
	}
	// What the call gave back to look at, a screenshot say, shows without
	// unfolding the row, unless the user would rather open it.
	always, open := toolImagesShown(m), state.toolOpen(chatMessageKey(msg), msg.GetError())
	shown := ggui.Derived(func(read ggui.Read) bool { return read.Get(always) || read.Get(open) })
	card := row.body
	row.body = func() ggui.Widget {
		return widget.Column(reveal(shown, func() ggui.Widget { return workImages(m, id, images) }), card()).Stretch()
	}
	return row
}

// workImages are a row's images, set in under its name.
func workImages(m *model, id string, images []string) ggui.Widget {
	info, _ := m.session(id)
	return widget.Box(chatImages(m, info.GetNodeId(), images, nil)).Pad(2, 0, 4, workTileSize+10)
}

// workLook is a call's tile: its glyph and hue.
func workLook(msg *protocol.ChatMessage) (string, uitheme.Color) {
	switch msg.GetKind() {
	case protocol.ToolSpawn:
		return "users", skin.HueMagenta
	case protocol.ToolMessage:
		return "send-horizontal", skin.HueMagenta
	case protocol.ToolTask:
		return "git-fork", skin.Muted
	}
	switch workKindOf(msg) {
	case workEdit:
		return "pencil", skin.HueGreen
	case workSearch:
		return "search", skin.HueBlue
	case workRead:
		return "file-text", skin.HueYellow
	case workRun:
		return "square-terminal", skin.Muted
	case workWeb:
		return "globe", skin.HueCyan
	case workPlan:
		return "list", skin.HueYellow
	}
	return toolRowGlyph(msg), skin.Muted
}

// workTile is a row's tile: its calls' glyph on a wash of their hue, red
// for a call that failed, a spinner while one is at work.
func workTile(m *model, id string, r workRow, size float64) ggui.Widget {
	glyph, hue := workLook(r.msgs[0])
	var live bool
	for i, msg := range r.msgs {
		if msg.GetError() {
			hue = skin.DotDown
		}
		live = live || msg.GetPending() || r.agents[i].GetRunning()
	}
	var mark ggui.Widget = icon(glyph).Size(size / 2).Color(hue)
	if live {
		still := mark
		mark = ggui.Reactive(func() ggui.Widget {
			for i, msg := range r.msgs {
				if toolLive(m, id, msg, r.agents[i]) {
					return ui.Spinner().Size(size / 2)
				}
			}
			return still
		})
	}
	// Over the workspace's own colour, so the line through the log's
	// tiles stops at each.
	wash := widget.Box(widget.Center(mark)).Size(size, size).
		Fill(hue.Alpha(0.15)).Border(1, hue.Alpha(0.28)).Radius(size * 0.34)
	return widget.Box(wash).Fill(skin.Surface0).Radius(size * 0.34)
}

// workHead is a row's line: its tile, the call's name, what the call
// worked on, and a note at its end. With open it is a button that folds
// what the row opens to, with a chevron after the note.
func workHead(open ggui.Binding[bool], tile ggui.Widget, name string, mid, note ggui.Widget, label string) ggui.Widget {
	parts := []ggui.Widget{tile, widget.Text(name).Size(13).Weight(ggui.WeightSemibold).NoWrap()}
	parts = append(parts, widget.Expanded(cmp.Or[ggui.Widget](mid, widget.EmptyBox())))
	if note != nil {
		parts = append(parts, note)
	}
	if open == nil {
		return widget.Box(widget.Row(parts...).Gap(10).Align(widget.AlignCenter)).Pad(4, 12, 4, 0)
	}
	parts = append(parts, chevron(open, 12, skin.ExtraMuted))
	content := widget.Box(widget.Row(parts...).Gap(10).Align(widget.AlignCenter)).Pad(4, 12, 4, 0)
	return ui.ButtonWith(widget.Pointer(content).Cursor(ggui.CursorShapePointer),
		func(turn ggui.UI) { turn.Set(open, !turn.Peek(open)) }).Ghost().Pad(0).Radius(10).Name(label)
}

// workMid is a row's account of what its calls worked on: a line of mono
// text that ends in an ellipsis where it runs out of room.
func workMid(s string, c color.Color) ggui.Widget {
	return widget.Text(s).Size(12).Font(ggui.DefaultMonoFont()).Color(c).NoWrap().Ellipsis()
}

// workCard is what a row opens to: a card set in under the row's name.
func workCard(w ggui.Widget) ggui.Widget {
	return widget.Padding(widget.Box(w).Fill(skin.Surface1).Border(1, skin.Border).Radius(12).Clip(), 2, 0, 10, workTileSize+10)
}

type callFold struct {
	head ggui.Widget
	body func() ggui.Widget
}

func workFold(open ggui.Binding[bool], head ggui.Widget, card func() ggui.Widget) callFold {
	return callFold{head: head, body: func() ggui.Widget {
		return reveal(open, func() ggui.Widget { return workCard(card()) })
	}}
}

func (f callFold) view() ggui.Widget {
	return widget.Column(f.head, f.body()).Stretch()
}

// counts is "+added −removed", each in its colour, nothing for none.
func workCounts(added, removed int) ggui.Widget {
	var parts []ggui.Widget
	if added > 0 {
		parts = append(parts, widget.Text("+"+strconv.Itoa(added)).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.DiffAdded).NoWrap())
	}
	if removed > 0 {
		parts = append(parts, widget.Text("−"+strconv.Itoa(removed)).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.DiffRemoved).NoWrap())
	}
	if len(parts) == 0 {
		return nil
	}
	return widget.Row(parts...).Gap(6)
}

// plainRow is a call of a sort the log draws no way of its own: its
// detail, and its fold as the tool view draws it.
func plainRow(m *model, id string, state *chatState, msg *protocol.ChatMessage, tile ggui.Widget) callFold {
	name, detail := toolDisplay(msg)
	open := state.toolOpen(chatMessageKey(msg), msg.GetError())
	var note ggui.Widget
	if msg.ExitCode != nil {
		note = exitBadge(int(msg.GetExitCode()))
	}
	head := workHead(open, tile, name, workMid(detail, skin.Muted), note, strings.TrimSpace(name+"  "+detail))
	return workFold(open, head, func() ggui.Widget { return widget.Padding(toolBodyFor(m, id, msg), 6, 8, 2, 0) })
}

// swarmRow is a run of an agent's coordination calls: how many of each,
// and under it a row a call.
func swarmRow(m *model, id string, state *chatState, r workRow, tile ggui.Widget) ggui.Widget {
	if len(r.msgs) == 1 {
		return plainRow(m, id, state, r.msgs[0], tile).view()
	}
	open := state.toolOpen("run:"+chatMessageKey(r.msgs[0]), slices.ContainsFunc(r.msgs, (*protocol.ChatMessage).GetError))
	title := Tf("Swarm sync · %d calls", len(r.msgs))
	head := workHead(open, tile, title, workMid(swarmSyncSummary(r.msgs), skin.Muted), nil, title)
	return workFold(open, head, func() ggui.Widget {
		rows := make([]ggui.Widget, len(r.msgs))
		for i, msg := range r.msgs {
			rows[i] = toolRow(m, id, state, msg, r.agents[i])
		}
		return widget.Box(widget.Column(rows...).Gap(2).Stretch()).Pad(6, 8)
	}).view()
}

// workPath is a path as a row shows it: its folder faint, its name not.
func workPath(p string, size float64) *widget.RichTextWidget {
	dir, base := path.Split(p)
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: size}
	return widget.RichText(widget.Span(dir).Color(skin.Muted), widget.Span(base).Color(skin.Fg)).Style(mono)
}

// readRow is the files a run of reads read, a chip a file with the lines
// it read; a chip opens what the read gave back, under the row. Images read
// show as thumbnails under it from the first, and their chips open them.
func readRow(m *model, id string, r workRow, tile ggui.Widget) ggui.Widget {
	host := sessionPageHost(m, id, "")
	info, _ := m.session(id)
	shown := ggui.State(-1)
	chips := make([]ggui.Widget, len(r.msgs))
	var images []string
	for i, msg := range r.msgs {
		in := toolArgs(msg)
		p := agent.Str(in, "path")
		tap := func() { signal.Set(shown, pick(signal.Peek(shown) == i, -1, i)) }
		// The image as it was when read, if the log holds it: the file may
		// have changed since.
		images = append(images, msg.GetImages()...)
		if isImage(p) && !msg.GetError() {
			if len(msg.GetImages()) == 0 {
				images = append(images, resolvePath(info.GetProject(), p))
			}
			tap = func() { host.openLiteralPath(p, 0) }
		}
		spans := []widget.TextSpan{}
		dir, base := path.Split(p)
		spans = append(spans, widget.Span(dir).Color(skin.Muted), widget.Span(base).Color(pick[color.Color](msg.GetError(), skin.DotDown, skin.Fg)))
		if rng := readLines(in); rng != "" {
			spans = append(spans, widget.Span("  "+rng).Color(skin.Muted))
		}
		face := widget.RichText(spans...).Style(ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}).NoWrap().Ellipsis()
		chip := ui.ButtonWith(face, signal.Action(tap)).
			Ghost().Pad(2, 9).Radius(7).Name(cmp.Or(p, T("Read")))
		chips[i] = ui.ContextMenuFunc(widget.Box(chip).Border(1, skin.BorderAccent).Radius(7).Clip(), func() []ui.MenuEntry { return host.literalPathMenu(p, 0) })
	}
	name, _ := toolDisplay(r.msgs[0])
	var head ggui.Widget = widget.Box(widget.Row(
		tile,
		widget.Text(name).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		widget.Expanded(widget.Wrap(chips...).Gap(4).Align(widget.AlignCenter)),
	).Gap(10).Align(widget.AlignCenter)).Pad(4, 12, 4, 0)
	if len(images) > 0 {
		head = widget.Column(head, reveal(toolImagesShown(m), func() ggui.Widget { return workImages(m, id, images) })).Stretch()
	}
	open := ggui.Map(shown, func(i int) bool { return i >= 0 })
	return widget.Column(head, reveal(open, func() ggui.Widget {
		return ggui.View(shown, func(i int) ggui.Widget {
			if i < 0 || i >= len(r.msgs) {
				return widget.EmptyBox()
			}
			msg := r.msgs[i]
			in := toolArgs(msg)
			p := agent.Str(in, "path")
			bar := widget.Box(widget.Row(
				widget.Expanded(workPath(p, 12).NoWrap().Ellipsis()),
				ui.ButtonWith(widget.Row(widget.Text(T("Open file")).Size(12), icon("external-link").Size(12)).Gap(6),
					func(ggui.UI) { host.openLiteralPath(p, readFirst(in)) }).Ghost().Pad(3, 8).Radius(6).Name(T("Open file")),
			).Gap(8).Align(widget.AlignCenter)).Pad(5, 6, 5, 14).Fill(skin.Surface2)
			var body ggui.Widget
			switch {
			case msg.GetError():
				body = widget.Padding(toolBlock(cmp.Or(msg.GetResult(), T("The tool failed without output.")), true), 8)
			default:
				body = codeView(m, p, msg.GetResult())
			}
			return workCard(widget.Column(bar, body).Stretch())
		})
	})).Stretch()
}

// toolArgs is a call's arguments, nil for output whose call is not in the
// window or arguments that are not an object.
func toolArgs(msg *protocol.ChatMessage) map[string]any {
	if msg.GetOutput() {
		return nil
	}
	var in map[string]any
	_ = json.Unmarshal([]byte(msg.GetText()), &in)
	return in
}

// readLines is the lines a read asked for, as "1–55"; "" for all of them.
func readLines(in map[string]any) string {
	offset, _ := in["offset"].(float64)
	limit, _ := in["limit"].(float64)
	first := max(int(offset), 1)
	switch {
	case limit > 0:
		return strconv.Itoa(first) + "–" + strconv.Itoa(first+int(limit)-1)
	case offset > 0:
		return strconv.Itoa(first) + "–"
	}
	return ""
}

func readFirst(in map[string]any) int {
	offset, _ := in["offset"].(float64)
	return int(offset)
}

// editFile is what a run of edits did to one file.
type editFile struct {
	Path           string
	Note           string // "New file", "Deleted"; "" for a change
	Lines          []*protocol.DiffLine
	Added, Removed int
}

// editFiles is what a run of edits did, a file at a time in the order the
// run first touched them, the edits of a file one after the other.
func editFiles(msgs []*protocol.ChatMessage) []editFile {
	var files []editFile
	at := map[string]int{}
	add := func(p, note string, lines []*protocol.DiffLine) {
		i, ok := at[p]
		if !ok {
			i = len(files)
			at[p] = i
			files = append(files, editFile{Path: p, Note: note})
		}
		f := &files[i]
		if len(f.Lines) > 0 && len(lines) > 0 && lines[0].GetOp() != "@" {
			f.Lines = append(f.Lines, &protocol.DiffLine{Op: "@"})
		}
		f.Lines = append(f.Lines, lines...)
		for _, l := range lines {
			switch l.GetOp() {
			case "+":
				f.Added++
			case "-":
				f.Removed++
			}
		}
	}
	for _, msg := range msgs {
		in := toolArgs(msg)
		p := agent.Str(in, "path")
		switch msg.GetKind() {
		case protocol.ToolEdit:
			add(p, "", gitops.TextDiff(agent.Str(in, "old"), agent.Str(in, "new")))
		case protocol.ToolMultiEdit:
			for _, e := range agent.List(in, "edits") {
				if e, ok := e.(map[string]any); ok {
					add(p, "", gitops.TextDiff(agent.Str(e, "old"), agent.Str(e, "new")))
				}
			}
		case protocol.ToolWrite:
			add(p, T("Written"), gitops.TextDiff("", agent.Str(in, "content")))
		case protocol.ToolPatch:
			for _, f := range parsePatch(agent.Str(in, "patch")) {
				target := f.Path
				if _, after, ok := strings.Cut(f.Path, " → "); ok {
					target = after
				}
				note := map[string]string{"add": T("New file"), "delete": T("Deleted")}[f.Op]
				add(target, note, f.Lines)
			}
		}
	}
	return files
}

// editPreview is how many of a file's diff lines an edit's card shows
// before it is asked for the rest.
const editPreview = 12

// editRow is a run of edits: the files changed and by how much, opening to
// a tab a file with its diff.
func editRow(m *model, id string, state *chatState, r workRow, tile ggui.Widget) ggui.Widget {
	files := editFiles(r.msgs)
	var added, removed int
	names := make([]string, len(files))
	for i, f := range files {
		added += f.Added
		removed += f.Removed
		names[i] = path.Base(f.Path)
	}
	failed := slices.ContainsFunc(r.msgs, (*protocol.ChatMessage).GetError)
	open := state.toolOpen(chatMessageKey(r.msgs[0]), failed)
	name, _ := toolDisplay(r.msgs[0])
	head := workHead(open, tile, name, workMid(strings.Join(names, ", "), skin.Fg),
		workCounts(added, removed), strings.TrimSpace(name+"  "+strings.Join(names, ", ")))
	return workFold(open, head, func() ggui.Widget { return editCard(m, id, r, files) }).view()
}

// editCard is a run of edits' card: a tab a file, the file's diff, and the
// errors of the edits that failed.
func editCard(m *model, id string, r workRow, files []editFile) ggui.Widget {
	host := sessionPageHost(m, id, "")
	tab := ggui.State(0)
	more := ggui.State(false)
	var rows []ggui.Widget
	if len(files) > 0 {
		tabs := make([]ggui.Widget, len(files))
		for i, f := range files {
			face := widget.Row(widget.Shrinkable(workPath(f.Path, 12).NoWrap().Ellipsis()), cmp.Or[ggui.Widget](workCounts(f.Added, f.Removed), widget.EmptyBox())).Gap(8).Align(widget.AlignCenter)
			tabs[i] = ggui.Reactive(func() ggui.Widget {
				btn := ui.ButtonWith(face, func(turn ggui.UI) { turn.Set(tab, i); turn.Set(more, false) }).Ghost().Pad(4, 11).Radius(7).Name(f.Path)
				if signal.Get(tab) == i && len(files) > 1 {
					return widget.Box(btn).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(7).Clip()
				}
				return btn
			})
		}
		openFile := ui.ButtonWith(widget.Row(widget.Text(T("Open file")).Size(12), icon("external-link").Size(12)).Gap(6),
			func(turn ggui.UI) { host.openLiteralPath(files[turn.Peek(tab)].Path, 0) }).Ghost().Pad(4, 9).Radius(6).Name(T("Open file"))
		rows = append(rows, widget.Box(widget.Row(widget.Expanded(widget.Wrap(tabs...).Gap(2).Align(widget.AlignCenter)), openFile).Gap(8).Align(widget.AlignCenter)).
			Pad(5).Fill(skin.Surface2.Alpha(0.5)))
		rows = append(rows, ggui.Reactive(func() ggui.Widget {
			f := files[signal.Get(tab)]
			lines, all := f.Lines, signal.Get(more)
			cut := !all && len(lines) > editPreview
			if cut {
				lines = lines[:editPreview]
			}
			parts := []ggui.Widget{scrolled(widget.Padding(diffColumn(lines), 4, 0))}
			if len(f.Lines) > editPreview {
				label := pick(all, T("Show less"), Tf("Show %d more lines", len(f.Lines)-editPreview))
				parts = append(parts, widget.Box(ui.ButtonWith(widget.Text(label).Size(12).Color(skin.Muted),
					func(turn ggui.UI) { turn.Set(more, !turn.Peek(more)) }).Ghost().Pad(4, 11).Radius(6).Name(label)).Pad(5))
			}
			if f.Note != "" {
				parts = append([]ggui.Widget{widget.Box(muted(widget.Text(f.Note).Size(11.5))).Pad(6, 12, 0, 12)}, parts...)
			}
			return widget.Column(parts...).Stretch()
		}))
	}
	for _, msg := range r.msgs {
		if msg.GetError() {
			rows = append(rows, widget.Padding(toolBlock(cmp.Or(msg.GetResult(), T("The tool failed without output.")), true), 8))
		}
	}
	return widget.Column(rows...).Stretch()
}

// searchRow is a search: its pattern, where it looked and how much it
// found, opening to its matches by file, what matched marked.
func searchRow(m *model, id string, state *chatState, msg *protocol.ChatMessage, tile ggui.Widget) callFold {
	in := toolArgs(msg)
	name, detail := toolDisplay(msg)
	pattern := agent.Str(in, "pattern")
	where := cmp.Or(agent.Str(in, "path"), agent.Str(in, "glob"))
	g := readGrep(msg.GetResult(), agent.Str(in, "mode"))
	var note ggui.Widget
	if !msg.GetPending() && !msg.GetError() {
		n := pick(g.Files, Tf("%d files", g.Hits), Tf("%d matches", g.Hits))
		note = muted(widget.Text(n).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap())
	}
	var mid ggui.Widget = workMid(detail, skin.Muted)
	if pattern != "" {
		chip := widget.Box(widget.Text(pattern).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()).
			Pad(1, 8).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(6)
		mid = widget.Row(widget.Shrinkable(chip), widget.Expanded(workMid(where, skin.Muted))).Gap(8).Align(widget.AlignCenter)
	}
	open := state.toolOpen(chatMessageKey(msg), msg.GetError())
	head := workHead(open, tile, name, mid, note, strings.TrimSpace(name+"  "+detail))
	return workFold(open, head, func() ggui.Widget {
		if msg.GetError() || len(g.Lines) == 0 {
			return widget.Padding(toolBodyFor(m, id, msg), 6, 8, 2, 0)
		}
		return grepCard(m, id, g, grepPattern(pattern), agent.Str(in, "path"))
	})
}

// grepCard is a search's matches, a header a file over its lines, each
// numbered, what matched marked; a line opens its file there.
func grepCard(m *model, id string, g grepOutput, re *regexp.Regexp, searched string) ggui.Widget {
	host := sessionPageHost(m, id, "")
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 12, LineHeight: 1.5}
	const lineH, headH = 18.0, 26.0
	var rows []pinnedRow
	file := "\x00"
	for i, l := range g.Lines {
		if i == maxToolLines {
			rows = append(rows, pinnedRow{body: widget.Box(muted(widget.Text(Tf("%d more lines", len(g.Lines)-maxToolLines)).Size(11.5))).Pad(4, 14), h: headH})
			break
		}
		if l.Gap {
			rows = append(rows, pinnedRow{body: widget.Box(muted(widget.Text("⋮").Style(mono))).Pad(0, 14, 0, 0), h: lineH})
			continue
		}
		if g.Files {
			p := l.File
			rows = append(rows, pinnedRow{body: widget.Box(workPath(p, 12).NoWrap()).Pad(2, 14, 2, 0), h: headH, tap: func() { host.openLiteralPath(p, 0) }})
			continue
		}
		if l.File != "" && l.File != file {
			file = l.File
			rows = append(rows, pinnedRow{body: widget.Box(workPath(l.File, 12).NoWrap()).Pad(4, 14, 4, 0), h: headH, fill: skin.Surface2.Alpha(0.5)})
		}
		row := pinnedRow{body: widget.Box(grepText(l.Text, grepHits(re, l.Text), mono)).Pad(0, 14, 0, 0), h: lineH}
		if l.Line > 0 {
			row.num = strconv.Itoa(l.Line)
		}
		if p, at := cmp.Or(l.File, searched), l.Line; p != "" && at > 0 {
			row.tap = func() { host.openLiteralPath(p, at) }
		}
		rows = append(rows, row)
	}
	return scrolled(widget.Box(pinnedRows(rows, mono)).Pad(6, 0))
}

// grepText is a line a search matched, the spans of it that matched marked.
func grepText(text string, hits [][2]int, mono ggui.TextStyle) ggui.Widget {
	text = untab(text)
	if len(hits) == 0 {
		return widget.Text(text).Style(mono).NoWrap()
	}
	var spans []widget.TextSpan
	at := 0
	for _, h := range hits {
		if h[0] < at || h[1] > len(text) {
			continue
		}
		spans = append(spans, widget.Span(text[at:h[0]]),
			widget.Span(text[h[0]:h[1]]).Background(skin.HueYellow.Alpha(0.22)).Color(skin.Fg).Radius(3))
		at = h[1]
	}
	spans = append(spans, widget.Span(text[at:]))
	return widget.RichText(spans...).Style(mono).NoWrap()
}

// shellRow is a command: what it was for and the command on a line, how
// it ended, opening to its statements, laid out or as written, and its
// output, read as what the command prints (outform.go).
func shellRow(m *model, id string, state *chatState, msg *protocol.ChatMessage, tile ggui.Widget) callFold {
	in := toolArgs(msg)
	name, detail := toolDisplay(msg)
	cmd, cwd, ok := formatShellToolInput(in)
	if !ok {
		return plainRow(m, id, state, msg, tile)
	}
	var facts []ggui.Widget
	if took := msg.GetTook(); took > 0 {
		facts = append(facts, muted(widget.Text(tookText(took)).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap()))
	}
	if msg.ExitCode != nil {
		code := int(msg.GetExitCode())
		facts = append(facts, widget.Text(Tf("exit %d", code)).Size(11.5).Font(ggui.DefaultMonoFont()).
			Color(pick[color.Color](code == 0, skin.Muted, skin.DotDown)).NoWrap())
	}
	var note ggui.Widget
	if len(facts) > 0 {
		note = widget.Row(facts...).Gap(8)
	}
	open := state.toolOpen(chatMessageKey(msg), msg.GetError())
	// Only the description gets prose emphasis, even when the command
	// is the only text beside the tool name.
	command := workMid(agent.OneLine(cmd, 400), skin.Muted)
	mid := command
	if d := agent.OneLine(agent.Str(in, "description"), 200); d != "" {
		mid = widget.Row(
			// The command keeps room for its start however long the word is.
			widget.Shrinkable(widget.Box(widget.Text(d).Size(12.5).Color(skin.Fg).NoWrap().Ellipsis()).MaxWidth(420)),
			widget.Expanded(command),
		).Gap(10).Align(widget.AlignCenter)
	}
	head := workHead(open, tile, name, mid, note,
		strings.TrimSpace(name+"  "+detail))
	return workFold(open, head, func() ggui.Widget { return shellCard(m, id, msg, cmd, cwd) })
}

// cmdView is how a command's card shows a part of it: laid out, or as
// written.
type cmdView string

const (
	cmdTidy  cmdView = "tidy"
	cmdRaw   cmdView = "raw"
	cmdTable cmdView = "table"
)

// shellCard is a command's card: its statements, the command laid out or
// as written, and its output; what it was for is on its row.
func shellCard(m *model, id string, msg *protocol.ChatMessage, cmd, cwd string) ggui.Widget {
	script, parsed := readShell(cmd)
	var rows []ggui.Widget
	if parsed && len(script.Statements) > 1 {
		chips := make([]ggui.Widget, len(script.Statements))
		for i, s := range script.Statements {
			chips[i] = widget.Box(widget.Row(
				muted(widget.Text(strconv.Itoa(i+1)).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap()),
				widget.Flex(widget.Text(s).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis(), 1),
			).Gap(8).Align(widget.AlignCenter)).Pad(5, 10).Fill(skin.Surface2).Radius(8).MaxWidth(360)
		}
		rows = append(rows, widget.Box(widget.Wrap(chips...).Gap(6)).Pad(10, 12), hline())
	}
	view := ggui.State(pick(parsed, cmdTidy, cmdRaw))
	facts := []string{}
	if parsed {
		facts = append(facts, Tf("%d statements", len(script.Statements)))
	}
	if cwd != "" {
		facts = append(facts, cwd)
	}
	var toggle ggui.Widget = widget.EmptyBox()
	if parsed && script.Tidy != strings.TrimSpace(cmd) {
		toggle = ui.ToggleGroup(view).Options([]cmdView{cmdTidy, cmdRaw}).Format(func(v cmdView) string {
			return pick(v == cmdTidy, T("Tidy"), T("As written"))
		}).Name(T("Command"))
	}
	rows = append(rows, workSection(T("Command"), strings.Join(facts, " · "), toggle, copyButton(m, cmd)))
	rows = append(rows, ggui.View(view, func(v cmdView) ggui.Widget {
		if v == cmdTidy {
			l, ok := m.hl.languageFor("command.sh", script.Tidy)
			return scrolled(skin.Scroll(widget.Padding(codeText(m, script.Tidy, l, ok, 12), 2, 14, 10, 14)).Horizontal())
		}
		return scrolled(widget.Box(widget.Text(cmd).Size(12).Font(ggui.DefaultMonoFont()).LineHeight(1.5).Selectable()).Pad(2, 14, 10, 14))
	}))
	if out := commandOutput(m, id, msg, cmd, cwd); out != nil {
		rows = append(rows, hline(), out)
	}
	return widget.Column(rows...).Stretch()
}

// workSection is the line over a part of a card: its name, a note, and
// controls at its end.
func workSection(name, note string, controls ...ggui.Widget) ggui.Widget {
	parts := []ggui.Widget{
		widget.Text(name).Size(12).Weight(ggui.WeightSemibold).NoWrap(),
		widget.Expanded(muted(widget.Text(note).Size(11.5).NoWrap().Ellipsis())),
	}
	parts = append(parts, controls...)
	return widget.Box(widget.Row(parts...).Gap(8).Align(widget.AlignCenter)).Pad(6, 8, 6, 14)
}

// outputLines are an output's lines, numbered from 1.
func outputLines(lines []string, failed bool) ggui.Widget {
	nums := make([]int, len(lines))
	for i := range lines {
		nums[i] = i + 1
	}
	return numberedLines(lines, nums, failed)
}

// numberedLines are lines of an output, each with its number in it.
func numberedLines(lines []string, at []int, failed bool) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 12}
	nums := make([]string, len(at))
	for i, n := range at {
		nums[i] = strconv.Itoa(n)
	}
	mono.LineHeight = 1.5
	text := widget.Text(strings.Join(lines, "\n")).Style(mono).Selectable()
	if failed {
		text = text.Color(skin.DotDown)
	}
	return scrolled(widget.Box(pinnedLines(nums, mono, widget.Box(text).Pad(0, 14, 0, 0))).Pad(0, 0, 10, 0))
}

// outputTable is a table an output held, a column a field, the column that
// rose most in its hue and said under it, and the lines about the table.
func outputTable(tb outTable, lines []string) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 12}
	widths := make([]float64, len(tb.Columns))
	for c, name := range tb.Columns {
		w := len([]rune(name))
		for _, r := range tb.Rows {
			w = max(w, len([]rune(r[c])))
		}
		widths[c] = min(float64(w)*7.4+20, 280)
	}
	cell := func(s string, c int, col color.Color) ggui.Widget {
		t := widget.Text(s).Style(mono).Color(col).NoWrap().Ellipsis()
		return widget.Box(t).Width(widths[c])
	}
	head := make([]ggui.Widget, len(tb.Columns))
	for c, name := range tb.Columns {
		head[c] = cell(name, c, skin.Muted)
	}
	rows := []ggui.Widget{widget.Box(widget.Row(head...)).Pad(4, 14)}
	for _, r := range tb.Rows {
		cells := make([]ggui.Widget, len(r))
		for c, v := range r {
			cells[c] = cell(v, c, pick[color.Color](c == tb.Rise, skin.HueYellow, skin.Fg))
		}
		rows = append(rows, widget.Box(widget.Row(cells...)).Pad(4, 14))
	}
	parts := []ggui.Widget{skin.Scroll(widget.Column(rows...).Stretch()).Horizontal()}
	if tb.Rise >= 0 {
		parts = append(parts, widget.Box(widget.Row(
			muted(widget.Text(T("Rose most")).Size(12).NoWrap()),
			widget.Text(tb.Columns[tb.Rise]+" "+tb.RiseBy).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.HueYellow).NoWrap(),
		).Gap(8).Align(widget.AlignCenter)).Pad(2, 14, 8, 14))
	}
	// The lines about the table, by their numbers in the output, without
	// the blank ones that set it apart.
	var rest []string
	var at []int
	for i, l := range lines {
		if (i < tb.Start || i >= tb.End) && strings.TrimSpace(l) != "" {
			rest, at = append(rest, l), append(at, i+1)
		}
	}
	if len(rest) > 0 {
		parts = append(parts, hline(), workSection(Tf("%d other lines", len(rest)), ""), numberedLines(rest, at, false))
	}
	return widget.Column(parts...).Stretch()
}

// subagentRow is a run of calls that started subagents: a chip a subagent,
// which opens its conversation.
func subagentRow(m *model, id string, r workRow, tile ggui.Widget) ggui.Widget {
	name, _ := toolDisplay(r.msgs[0])
	chips := make([]ggui.Widget, len(r.msgs))
	for i, msg := range r.msgs {
		a := r.agents[i]
		in := toolArgs(msg)
		title := cmp.Or(a.GetDescription(), agent.Str(in, "description"), a.GetKind(), agent.Str(in, "agent"), T("Subagent"))
		face := []ggui.Widget{}
		if a.GetRunning() {
			face = append(face, sizedDot(6, skin.DotRunning))
		}
		face = append(face, widget.Shrinkable(widget.Text(title).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()))
		chip := widget.Box(widget.Row(face...).Gap(6).Align(widget.AlignCenter)).Pad(2, 8).Border(1, skin.BorderAccent).Radius(7).Clip()
		if a != nil && m.nodeHas(id, protocol.RevisionAgentChat) {
			chips[i] = ui.Tooltip(ui.ButtonWith(chip, func(ggui.UI) { m.openAgent(id, a.GetId()) }).Ghost().Pad(0).Radius(7).Name(title), T("Open its conversation"))
		} else {
			chips[i] = chip
		}
	}
	return widget.Box(widget.Row(
		tile,
		widget.Text(name).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		muted(widget.Text(Tf("%d subagents", len(r.msgs))).Size(12.5).NoWrap()),
		widget.Expanded(widget.Wrap(chips...).Gap(4).Align(widget.AlignCenter)),
	).Gap(10).Align(widget.AlignCenter)).Pad(4, 12, 4, 0)
}

// spawned is the agent a spawn_agent call started, as it answered.
type spawned struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
	Name  string `json:"name"`
}

// spawnRow is a run of calls that had mako start agents: a chip an agent,
// which shows its session.
func spawnRow(m *model, id string, r workRow, tile ggui.Widget) ggui.Widget {
	chips := make([]ggui.Widget, len(r.msgs))
	for i, msg := range r.msgs {
		in := toolArgs(msg)
		var s spawned
		if !msg.GetError() {
			_ = json.Unmarshal([]byte(msg.GetResult()), &s)
		}
		who := cmp.Or(s.Agent, agent.Str(in, "agent"), T("Agent"))
		role := cmp.Or(s.Name, agent.Str(in, "name"))
		face := []ggui.Widget{agentGlyph(who, skin.Fg).Size(13), widget.Shrinkable(widget.Text(who).Size(12).NoWrap().Ellipsis())}
		if role != "" {
			face = append(face, widget.Shrinkable(muted(widget.Text(role).Size(12).NoWrap().Ellipsis())))
		}
		if msg.GetError() {
			face = append(face, icon("circle-x").Size(12).Color(skin.DotDown))
		}
		chip := widget.Box(widget.Row(face...).Gap(6).Align(widget.AlignCenter)).Pad(2, 9, 2, 5).Border(1, skin.BorderAccent).Radius(7).Clip()
		if sid := s.ID; sid != "" {
			chips[i] = ui.ButtonWith(chip, func(ggui.UI) { m.showTab(sid) }).Ghost().Pad(0).Radius(7).Name(strings.TrimSpace(who + " " + role))
		} else {
			chips[i] = chip
		}
	}
	return widget.Box(widget.Row(
		tile,
		widget.Text("Spawn").Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		muted(widget.Text(Tf("%d agents through mako", len(r.msgs))).Size(12.5).NoWrap()),
		widget.Expanded(widget.Wrap(chips...).Gap(4).Align(widget.AlignCenter)),
	).Gap(10).Align(widget.AlignCenter)).Pad(4, 12, 4, 0)
}

// Keep the gap and its connector outside each group's animated height.
func workColumn(rows []ggui.Widget) ggui.Widget {
	var parts []ggui.Widget
	for i, row := range rows {
		if i > 0 {
			parts = append(parts, surface.Widget(&workSpine{child: widget.EmptyBox().Height(workRowGap), before: true, after: true}))
		}
		parts = append(parts, row)
	}
	return widget.Column(parts...).Stretch()
}

// Join adjacent rows through their header centers. The final connector
// stops at the marker even when the last result opens below it.
type workSpine struct {
	child         ggui.Widget
	before, after bool
	line          color.Color
}

func (s *workSpine) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	s.line = skin.Border.Resolve(env)
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *workSpine) Paint(dst *ggui.Canvas, r ggui.Rect) {
	const center float64 = 4 + workTileSize/2
	top, bottom := pick(s.before, 0.0, center), pick(s.after, r.Size.H, center)
	if bottom > top {
		dst.FillRect(ggui.Rct(r.Origin.Add(ggui.Pt(workTileSize/2, top)), ggui.Sz(1, bottom-top)), s.line)
	}
	dst.Paint(s.child, r)
}

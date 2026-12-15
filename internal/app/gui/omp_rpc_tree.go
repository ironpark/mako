package gui

import (
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/ompview"
)

func (m *model) ompTreePanel(id string, open ggui.Binding[bool]) ggui.Widget {
	tree := ggui.State(ompview.Tree{})
	selected := ggui.State(ompview.TreeEntry{})
	query, label, instructions := ggui.State(""), ggui.State(""), ggui.State("")
	summary := ggui.State(false)
	busy, problem := ggui.State(""), ggui.State("")
	choose := func(entry ompview.TreeEntry) {
		signal.Set(selected, entry)
		signal.Set(label, entry.Label)
	}
	finish := func(err error) bool {
		signal.Set(busy, "")
		if err == nil {
			return true
		}
		signal.Set(problem, nodeErr(err))
		return false
	}
	begin := func(op string) {
		signal.Set(busy, op)
		signal.Set(problem, "")
	}
	load := func() {
		begin("list")
		ompAction(m, id, "tree.list", struct{}{}, func(result ompview.Tree, err error) {
			if !finish(err) {
				return
			}
			signal.Set(tree, result)
			for _, candidate := range []string{signal.Peek(selected).ID, result.LeafID} {
				if i := slices.IndexFunc(result.Entries, func(e ompview.TreeEntry) bool { return e.ID == candidate }); i >= 0 {
					choose(result.Entries[i])
					return
				}
			}
			choose(ompview.TreeEntry{})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if read.Get(open) && signal.Peek(busy) == "" {
			signal.Set(query, "")
			load()
		}
		return nil
	})

	body := ggui.Reactive(func() ggui.Widget {
		if !signal.Get(open) {
			return widget.EmptyBox()
		}
		running := signal.Get(busy)
		entry := signal.Get(selected)
		nodes, tip := signal.Get(tree).Entries, signal.Get(tree).LeafID
		filter := strings.ToLower(strings.TrimSpace(signal.Get(query)))
		rows := make([]ggui.Widget, 0, len(nodes))
		for _, node := range nodes {
			kind := ompTreeKind(node.Kind)
			name := kind
			if node.Label != "" {
				name = node.Label + " · " + name
			}
			if node.Preview != "" {
				name += ": " + node.Preview
			}
			if filter != "" && !strings.Contains(strings.ToLower(name), filter) && !strings.Contains(strings.ToLower(node.ID), filter) {
				continue
			}
			mark, color := "git-branch", skin.Muted
			if node.ID == tip {
				mark, color = "circle-dot", skin.AccentBright
				name += " · " + T("Current position")
			} else if node.Active {
				mark, color = "circle", skin.AccentBright
			}
			content := widget.Row(icon(mark).Size(13).Color(color), widget.Expanded(widget.Text(name).Size(12.5).NoWrap().Ellipsis())).Gap(8).Align(widget.AlignCenter).Stretch()
			button := ui.ButtonWith(content, func(ggui.UI) { choose(node) }).Name(name).Disabled(running != "")
			if node.ID == entry.ID {
				button.Outline()
			} else {
				button.Ghost()
			}
			rows = append(rows, widget.Box(button).Pad(0, 0, 0, float64(min(node.Depth, 7)*13)))
		}
		if len(rows) == 0 && running != "list" {
			message := T("No conversation entries yet.")
			if filter != "" {
				message = T("No matching entries.")
			}
			rows = append(rows, muted(widget.Text(message).Size(12.5)))
		}
		items := []ggui.Widget{
			widget.Row(widget.Expanded(m.bindKeymapTextField(ui.TextField(query).Placeholder(T("Filter tree entries")).Name(T("Filter tree entries")), nil, nil)),
				ui.Button(T("Refresh"), signal.Action(load)).Ghost().Disabled(running != "")).Gap(8).Stretch(),
			widget.Box(widget.HugY(skin.Scroll(widget.Column(rows...).Gap(2).Stretch()))).MaxHeight(290),
		}
		if err := signal.Get(problem); err != "" {
			items = append(items, widget.Text(err).Size(12).Color(skin.DotDown).Selectable())
		}
		if entry.ID != "" {
			target := ompview.TreeTarget{EntryID: entry.ID}
			locked := running != ""
			setLabel := func(value string) {
				begin("label")
				ompAction(m, id, "tree.label", ompview.TreeLabel{TreeTarget: target, Label: value}, func(_ struct{}, err error) {
					if finish(err) && signal.Peek(open) {
						load()
					}
				})
			}
			items = append(items,
				muted(widget.Text(Tf("Selected entry: %s", entry.ID)).Size(11.5).Selectable()),
				widget.Row(widget.Expanded(m.bindKeymapTextField(ui.TextField(label).Placeholder(T("Entry label")).Name(T("Entry label")).Disabled(locked), nil, nil)),
					ui.Button(T("Save label"), func(turn ggui.UI) { setLabel(turn.Peek(label)) }).Outline().Disabled(locked),
					ui.Button(T("Clear label"), func(ggui.UI) { setLabel("") }).Ghost().Disabled(locked || entry.Label == "")).Gap(8).Stretch(),
				ui.Checkbox(summary, T("Summarize the branch I leave")).Disabled(locked),
			)
			if signal.Get(summary) {
				items = append(items, m.bindKeymapTextField(ui.TextField(instructions).Placeholder(T("Optional summary instructions")).Name(T("Summary instructions")).Disabled(locked), nil, nil))
			}
			navigate := ui.Button(T("Navigate here"), func(turn ggui.UI) {
				req := ompview.TreeNavigate{TreeTarget: target, Summarize: turn.Peek(summary)}
				if req.Summarize {
					req.Instructions = strings.TrimSpace(turn.Peek(instructions))
					begin("summarize")
				} else {
					begin("navigate")
				}
				ompAction(m, id, "tree.navigate", req, func(result ompview.TreeNavigation, err error) {
					if !finish(err) {
						return
					}
					if result.Cancelled {
						signal.Set(problem, pick(result.Aborted, T("Summary cancelled. The conversation did not move."), T("Navigation cancelled.")))
						return
					}
					if result.EditorText != nil {
						m.setComposerDraft(id, *result.EditorText)
					}
					state := m.chatState(id)
					state.whole = true
					if state.loading {
						state.reread = true
					} else {
						m.loadChat(id, state)
					}
					signal.Set(open, false)
				})
			}).Disabled(locked)
			fork := ui.Button(T("Branch into new tab"), func(ggui.UI) {
				begin("fork")
				source, _ := m.session(id)
				ompAction(m, id, "tree.fork", target, func(result ompview.TreeFork, err error) {
					if !finish(err) {
						return
					}
					newInfo := result.Session
					newInfo.NodeId = source.GetNodeId()
					m.noteRepoHooks(newInfo)
					m.noteOpenedSession(newInfo)
					newID := newInfo.GetId()
					m.sessions.appendIfMissing(newInfo)
					signal.Set(open, false)
					m.setChatMode(newID, true)
					m.selectSession(newID)
				})
			}).Outline().Disabled(locked || !entry.Forkable)
			buttons := []ggui.Widget{navigate, fork}
			if running == "summarize" {
				buttons = append(buttons, ui.Button(T("Cancel summary"), func(ggui.UI) {
					ompAction(m, id, "tree.cancel_summary", struct{}{}, func(_ struct{}, err error) {
						if err != nil {
							signal.Set(problem, nodeErr(err))
						}
					})
				}).Ghost())
			}
			items = append(items, widget.Wrap(buttons...).Gap(8).RunGap(8).Align(widget.AlignCenter))
		}
		if running != "" {
			status := T("Updating conversation tree…")
			switch running {
			case "list":
				status = T("Loading conversation tree…")
			case "summarize":
				status = T("Summarizing branch…")
			case "fork":
				status = T("Creating new branch…")
			}
			items = append(items, widget.Row(ui.Spinner().Size(13), muted(widget.Text(status).Size(12.5))).Gap(8).Align(widget.AlignCenter))
		}
		return widget.Column(items...).Gap(10).Stretch()
	})
	return surface.Present(open, ui.Dialog(T("Conversation tree"), skin.ScrollControls(body)).Width(660))
}

func ompTreeKind(kind string) string {
	switch kind {
	case "user":
		return T("User")
	case "assistant":
		return T("Assistant")
	case "toolResult":
		return T("Tool result")
	case "compaction":
		return T("Compaction")
	case "branch_summary":
		return T("Branch summary")
	default:
		return strings.ReplaceAll(kind, "_", " ")
	}
}

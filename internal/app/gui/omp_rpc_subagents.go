package gui

import (
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (m *model) ompSubagentsPanel(id string, open ggui.Binding[bool]) ggui.Widget {
	body := ggui.If(open, func() ggui.Widget {
		return widget.Box(m.ompSubagentRoster(id, open)).Height(520)
	})
	return surface.Present(open, ui.Dialog(T("Subagents"), body).Width(880))
}

func (m *model) ompSubagentRoster(id string, open ggui.Readable[bool]) ggui.Widget {
	rows := ggui.State[[]ompview.Subagent](nil).WithEqual(slices.Equal[[]ompview.Subagent])
	selected := ggui.State(ompview.SubagentRef{})
	loaded, problem := ggui.State(false), ggui.State("")
	mounted, loading := false, false
	shown := func() bool { return mounted && signal.Peek(open) }
	refresh := func() {
		if !shown() || loading {
			return
		}
		loading = true
		ompAction(m, id, "subagents.list", nil, func(next []ompview.Subagent, err error) {
			loading = false
			if !shown() {
				return
			}
			signal.Set(loaded, true)
			if err != nil {
				signal.Set(problem, nodeErr(err))
				return
			}
			signal.Set(problem, "")
			signal.Set(rows, next)
			cur := signal.Peek(selected)
			if !slices.ContainsFunc(next, func(a ompview.Subagent) bool { return a.SubagentRef == cur }) {
				if len(next) == 0 {
					signal.Set(selected, ompview.SubagentRef{})
				} else {
					signal.Set(selected, next[0].SubagentRef)
				}
			}
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		mounted = true
		signal.UntrackDo(refresh)
		stop := m.every(2*time.Second, refresh)
		return func() { mounted = false; stop() }
	})

	list := widget.EachKeyed(rows, func(a ompview.Subagent) string { return a.Run }, func(_ ggui.Build, _ string, item ggui.Source[ompview.Subagent]) ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			a := signal.Get(item)
			status := muted(widget.Text(ompSubagentStatus(a.Status)).Size(11.5).NoWrap())
			content := widget.Column(
				widget.Row(widget.Expanded(widget.Text(a.ID).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()), status).Gap(6),
				muted(widget.Text(a.Description).Size(11.5).NoWrap().Ellipsis()),
			).Gap(3).Stretch()
			btn := ui.ButtonWith(content, func(turn ggui.UI) { turn.Set(selected, a.SubagentRef) }).Ghost().Pad(7, 8).Name(a.ID)
			return widget.Box(btn).Fill(pick(signal.Get(selected) == a.SubagentRef, skin.Surface2, skin.Surface1)).Radius(6)
		})
	}).Gap(4).Stretch()
	side := widget.Column(
		ggui.Reactive(func() ggui.Widget {
			if err := signal.Get(problem); err != "" {
				return widget.Text(err).Size(12).Color(skin.DotDown).Selectable()
			}
			if !signal.Get(loaded) {
				return widget.Box(ui.Spinner().Size(14)).Pad(8)
			}
			if len(signal.Get(rows)) == 0 {
				return muted(widget.Text(T("No subagents yet.")).Size(12))
			}
			return widget.EmptyBox()
		}),
		widget.Expanded(skin.Scroll(list)),
	).Gap(6).Stretch()

	return widget.Row(
		widget.Box(side).Width(250), vline(),
		widget.Expanded(ggui.View(selected, func(ref ompview.SubagentRef) ggui.Widget {
			if ref.Run == "" {
				return widget.EmptyBox()
			}
			row := ggui.Derived(func(read ggui.Read) ompview.Subagent {
				for _, a := range read.Get(rows) {
					if a.SubagentRef == ref {
						return a
					}
				}
				return ompview.Subagent{}
			})
			return m.ompSubagentConversation(id, ref, row, shown, refresh)
		})),
	).Gap(10).Stretch()
}

func (m *model) ompSubagentConversation(id string, ref ompview.SubagentRef, row ggui.Readable[ompview.Subagent], shown func() bool, refresh func()) ggui.Widget {
	sub := newChatState()
	signal.Set(sub.agent, ref.ID) // Subagent turns must not offer to rewind the parent conversation.
	var from int64
	calls := make(map[string]int)
	mounted, loading, settled := false, false, false
	visible := func() bool { return mounted && shown() }
	load := func() {
		if !visible() || loading {
			return
		}
		a := signal.Peek(row)
		if !a.Transcript {
			return
		}
		active := a.Status.Active()
		if active {
			settled = false
		} else if settled {
			return
		}
		loading = true
		ompAction(m, id, "subagents.messages", ompview.SubagentMessagesRequest{SubagentRef: ref, FromByte: from}, func(page ompview.SubagentMessages, err error) {
			loading = false
			if !visible() {
				return
			}
			settled = !active
			old := signal.Peek(sub.result)
			if err != nil {
				signal.Set(sub.result, chatResult{Chat: old.Chat, Err: nodeErr(err), Loaded: true})
				return
			}
			from = page.NextByte
			if old.Loaded && old.Err == "" && !page.Reset && len(page.Messages) == 0 {
				return
			}
			messages := old.Chat.GetMessages()
			if page.Reset {
				messages = nil
				clear(calls)
			}
			messages = appendOMPSubagentMessages(messages, page.Messages, calls)
			signal.Set(sub.result, chatResult{Chat: &protocol.Chat{Messages: messages}, Loaded: true})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		mounted = true
		signal.UntrackDo(load)
		stop := m.every(2*time.Second, load)
		return func() { mounted = false; stop() }
	})

	header := ggui.Reactive(func() ggui.Widget {
		a := signal.Get(row)
		var kind string
		if tools, ok := registry.As[agent.Tools]("omp"); ok {
			kind, _ = tools.Tool(a.Tool, nil)
		}
		progress := &protocol.SubAgent{Kind: a.Kind, ToolCalls: a.ToolCalls, Tool: a.Tool, Detail: a.Detail, ToolKind: kind}
		var stage ggui.Widget = widget.EmptyBox()
		if a.Tool == "" && a.Detail != "" {
			stage = muted(widget.Text(a.Detail).Size(11.5).NoWrap().Ellipsis())
		}
		return widget.Box(widget.Column(
			widget.Row(widget.Expanded(widget.Text(a.ID).Size(14).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
				muted(widget.Text(ompSubagentStatus(a.Status)).Size(11.5))).Gap(8),
			ui.OverflowTooltip(widget.Text(a.Description).Size(12.5).NoWrap().Ellipsis()),
			agentProgress(progress), stage,
		).Gap(3).Stretch()).Fill(skin.Surface1).Pad(8, 12)
	})
	head := ggui.Reactive(func() ggui.Widget {
		v := signal.Get(sub.result)
		a := signal.Get(row)
		switch {
		case v.Err != "":
			return widget.Text(v.Err).Size(13).Color(skin.DotDown).Selectable()
		case !a.Transcript && !a.Status.Active():
			return muted(widget.Text(T("No transcript was saved.")))
		case !a.Transcript:
			return muted(widget.Text(T("No messages yet. The conversation updates as the agent saves it.")))
		case !v.Loaded:
			return muted(widget.Text(T("Loading conversation…")))
		case len(v.Chat.GetMessages()) == 0:
			return muted(widget.Text(T("No messages yet. The conversation updates as the agent saves it.")))
		default:
			return widget.EmptyBox()
		}
	})
	return widget.Column(header, hline(), widget.Expanded(agentConversation(m, id, sub, head)),
		m.ompSubagentControls(id, ref, row, visible, refresh, load),
	).Stretch()
}

func (m *model) ompSubagentControls(id string, ref ompview.SubagentRef, row ggui.Readable[ompview.Subagent], visible func() bool, refresh, load func()) ggui.Widget {
	draft, problem := ggui.State(""), ggui.State("")
	busy, confirm := ggui.State(false), ggui.State(false)
	canAct := ggui.Derived(func(read ggui.Read) bool {
		a := read.Get(row)
		return a.Transcript && a.Status.Active()
	})
	start := func() bool {
		if !visible() || signal.Peek(busy) || !signal.Peek(canAct) {
			return false
		}
		signal.Set(problem, "")
		signal.Set(busy, true)
		return true
	}
	finish := func(err error) {
		signal.Set(busy, false)
		if !visible() {
			return
		}
		if err != nil {
			signal.Set(problem, nodeErr(err))
		}
		refresh()
		load()
	}
	steer := func() {
		text := signal.Peek(draft)
		if strings.TrimSpace(text) == "" || !start() {
			return
		}
		ompAction(m, id, "subagents.steer", ompview.SubagentSteerRequest{SubagentRef: ref, Message: text}, func(_ struct{}, err error) {
			if err == nil && visible() && signal.Peek(draft) == text {
				signal.Set(draft, "")
			}
			finish(err)
		})
	}
	cancel := func() {
		if !start() {
			return
		}
		ompAction(m, id, "subagents.cancel", ref, func(result ompview.SubagentCancelResult, err error) {
			if err == nil && visible() && !result.Cancelled {
				signal.Set(problem, T("The subagent is no longer running."))
			}
			finish(err)
		})
	}
	return widget.Column(
		ggui.View(problem, func(text string) ggui.Widget {
			if text == "" {
				return widget.EmptyBox()
			}
			return widget.Box(widget.Text(text).Color(skin.DotDown).Size(12).Selectable()).Pad(4, 8)
		}),
		ggui.If(canAct, func() ggui.Widget {
			input := m.bindKeymapTextField(
				ui.TextField(draft).Placeholder(T("Message for the subagent")).Name(T("Message for the subagent")).OnSubmit(func(string) { steer() }),
				nil, nil,
			)
			buttons := ggui.Reactive(func() ggui.Widget {
				inFlight := signal.Get(busy)
				return widget.Row(
					ui.Button(T("Steer"), signal.Action(steer)).Disabled(inFlight || strings.TrimSpace(signal.Get(draft)) == ""),
					ui.Button(T("Cancel subagent"), func(turn ggui.UI) { turn.Set(confirm, true) }).Outline().Disabled(inFlight),
				).Gap(6)
			})
			return widget.Box(widget.Row(widget.Expanded(input), buttons).Gap(8).Align(widget.AlignCenter)).Pad(8)
		}),
		alertDialog(alertAsk{
			Open: confirm, Title: T("Cancel subagent"), Body: T("Stop this subagent without stopping the session?"),
			Action: T("Stop subagent"), Destructive: true, Confirm: cancel,
		}),
	).Stretch()
}

func ompSubagentStatus(status ompview.SubagentStatus) string {
	switch status {
	case ompview.SubagentPending:
		return T("Starting…")
	case ompview.SubagentRunning:
		return T("Running")
	case ompview.SubagentCompleted:
		return T("Finished")
	case ompview.SubagentFailed:
		return T("Failed")
	case ompview.SubagentAborted:
		return T("Stopped")
	default:
		return ""
	}
}

// A tool's result can be in a later page. Replace its row without mutating
// the previous snapshot, which the virtual chat feed may still be rendering.
func appendOMPSubagentMessages(old, added []*protocol.ChatMessage, calls map[string]int) []*protocol.ChatMessage {
	out := old
	shared := true
	tools, hasTools := registry.As[agent.Tools]("omp")
	for _, msg := range added {
		if msg.GetRole() == "tool" && msg.GetId() != "" {
			id := msg.GetId()
			if msg.GetOutput() {
				if at, ok := calls[id]; ok {
					if shared && at < len(old) {
						out, shared = slices.Clone(out), false
					}
					call := proto.CloneOf(out[at])
					result, exit := msg.GetText(), -1
					if hasTools {
						result, exit = tools.Output(call.GetKind(), result)
					}
					call.Result, call.Error, call.Pending = result, msg.GetError(), false
					if exit >= 0 {
						call.ExitCode = new(int32(exit))
					}
					out[at] = call
					delete(calls, id)
					continue
				}
			} else if msg.GetResult() == "" {
				msg.Pending = true
				calls[id] = len(out)
			}
		}
		out = append(out, msg)
	}
	return out
}

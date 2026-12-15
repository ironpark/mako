package gui

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type ompWorkSubmit func(op string, input any, applied func())
type ompWorkGoalSubmit func(action, goalID string)

func ompWorkGoalButton(m *model, id, goalID, op, glyph, label string) ggui.Widget {
	button := ui.ButtonWith(icon(glyph).Size(13).Color(skin.Muted), func(ggui.UI) {
		ompAction(m, id, "work."+op, ompview.WorkGoalTarget{ID: goalID}, func(_ struct{}, err error) {
			if err != nil {
				m.connErr(err)
			}
		})
	}).Ghost().Pad(4).Radius(6).Name(label)
	return ui.Tooltip(button, label)
}

func (m *model) ompWorkPanel(id string, open ggui.Binding[bool]) ggui.Widget {
	body := ggui.If(open, func() ggui.Widget {
		return m.ompWorkControls(id, open)
	})
	return surface.Present(open, ui.Dialog(T("OMP work controls"), skin.ScrollControls(body)).Width(660))
}

func (m *model) ompWorkControls(id string, open ggui.Binding[bool]) ggui.Widget {
	snapshot := ggui.State(ompview.WorkSnapshot{})
	status := ggui.State(ompview.WorkStatus{})
	pending := ggui.State("")
	errText := ggui.State("")
	compacted := ggui.State(false)
	busy := ggui.Map(pending, func(op string) bool { return op != "" })
	var reading, disposed bool

	refresh := func(explicit bool) {
		if reading || disposed || !signal.Peek(open) || !m.ompRPCControls(id) {
			return
		}
		reading = true
		ompAction(m, id, "work.status", nil, func(s ompview.WorkStatus, err error) {
			if disposed || !signal.Peek(open) {
				reading = false
				return
			}
			if err != nil {
				reading = false
				if explicit {
					signal.Set(errText, err.Error())
				}
				return
			}
			if !reflect.DeepEqual(s, signal.Peek(status)) {
				signal.Set(status, s)
			}
			if s.Compacting || signal.Peek(pending) == "compact" || !explicit && s.Revision == signal.Peek(snapshot).Revision {
				reading = false
				return
			}
			ompAction(m, id, "work.state", nil, func(data ompview.WorkSnapshot, err error) {
				reading = false
				if disposed || !signal.Peek(open) {
					return
				}
				if err == nil {
					signal.Set(snapshot, data)
				} else if explicit {
					signal.Set(errText, err.Error())
				}
			})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		signal.UntrackDo(func() { refresh(true) })
		if m.post == nil {
			return func() { disposed = true }
		}
		stop := m.every(time.Second, func() { refresh(false) })
		return func() {
			disposed = true
			stop()
		}
	})
	submit := func(op string, input any, applied func()) {
		if signal.Peek(pending) != "" {
			return
		}
		signal.Set(errText, "")
		signal.Set(pending, op)
		ompAction(m, id, "work."+op, input, func(_ struct{}, err error) {
			if disposed || !signal.Peek(open) {
				return
			}
			signal.Set(pending, "")
			if err != nil {
				signal.Set(errText, err.Error())
			} else if applied != nil {
				applied()
			}
			refresh(false)
		})
	}

	submitGoal := func(action, goalID string) {
		if signal.Peek(pending) != "" {
			return
		}
		s, ok := m.session(id)
		if !ok {
			return
		}
		if !nodeSupportsRevision(m.sessions.peekConn(), m.sessions.peekNodes(), s.GetNodeId(), protocol.RevisionProviderParity) {
			legacyOp := "drop_goal"
			switch action {
			case protocol.GoalActionPause:
				legacyOp = "pause_goal"
			case protocol.GoalActionResume:
				legacyOp = "resume_goal"
			}
			submit(legacyOp, ompview.WorkGoalTarget{ID: goalID}, nil)
			return
		}
		signal.Set(errText, "")
		signal.Set(pending, action)
		req := &protocol.GoalAction{
			NodeId:         m.remoteID(s.GetNodeId()),
			SessionId:      id,
			Action:         action,
			TargetRevision: goalID,
		}
		fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
			return c.GoalAction(ctx, req)
		}, func(updated *protocol.SessionInfo, err error) {
			if disposed || !signal.Peek(open) {
				return
			}
			signal.Set(pending, "")
			if err != nil {
				signal.Set(errText, err.Error())
			} else {
				m.editSession(id, func(cur *protocol.SessionInfo) { cur.Goal = updated.GetGoal() })
				m.link.pollNow()
			}
			refresh(true)
		})
	}

	settings := ompWorkSettings(m, snapshot, status, pending, busy, compacted, submit)
	gotState := ggui.Map(snapshot, func(v ompview.WorkSnapshot) bool { return v.Revision != 0 })
	lanes := ggui.View(gotState, func(loaded bool) ggui.Widget {
		if !loaded {
			return widget.Row(ui.Spinner().Size(14), muted(widget.Text(T("Loading work controls…")))).Gap(8).Align(widget.AlignCenter)
		}
		return widget.Column(
			ompWorkGoalCard(m, snapshot, busy, errText, submit, submitGoal),
			ompWorkTodoCard(m, snapshot, busy, submit),
		).Gap(18).Stretch()
	})
	content := widget.Column(settings, hline(), lanes).Gap(18).Stretch()
	footer := widget.Row(
		widget.Expanded(widget.TextOf(errText).Size(12).Color(skin.DotDown)),
		ui.Button(T("Refresh"), func(turn ggui.UI) { turn.Set(errText, ""); refresh(true) }).Ghost(),
		ui.Button(T("Close"), func(turn ggui.UI) { turn.Set(open, false) }).Outline(),
	).Gap(8).Align(widget.AlignCenter)
	return widget.Box(widget.Column(
		widget.Expanded(skin.Scroll(content).Gutter()),
		hline(), footer,
	).Gap(12).Stretch()).Height(590)
}

func ompWorkSettings(m *model, snapshot ggui.Readable[ompview.WorkSnapshot], status ggui.Readable[ompview.WorkStatus], pending ggui.Readable[string], busy ggui.Readable[bool], compacted *ggui.StateValue[bool], submit ompWorkSubmit) ggui.Widget {
	instructions := ggui.State("")
	compacting := ggui.Derived(func(read ggui.Read) bool { return read.Get(status).Compacting || read.Get(pending) == "compact" })
	compactDisabled := ggui.Derived(func(read ggui.Read) bool { return read.Get(compacting) || read.Get(busy) })
	autoCompactDisabled := ggui.Derived(func(read ggui.Read) bool { return read.Get(busy) || read.Get(snapshot).Revision == 0 })
	autoCompact := ggui.Bind(func(read ggui.Read) bool { return read.Get(snapshot).AutoCompaction }, func(turn ggui.UI, on bool) {
		submit("set_auto_compaction", ompview.WorkToggle{Enabled: &on}, nil)
	})
	autoRetry := ggui.Bind(func(read ggui.Read) string {
		on := read.Get(status).AutoRetry
		if on == nil {
			return ""
		}
		if *on {
			return "on"
		}
		return "off"
	}, func(turn ggui.UI, v string) {
		on := v == "on"
		submit("set_auto_retry", ompview.WorkToggle{Enabled: &on}, nil)
	})
	cacheMode := ggui.Bind(func(read ggui.Read) omprpc.CacheWarmingMode { return read.Get(status).CacheMode }, func(turn ggui.UI, mode omprpc.CacheWarmingMode) {
		submit("set_cache_warming", ompview.WorkCacheMode{Mode: mode}, nil)
	})
	compact := func() {
		if signal.Peek(compactDisabled) {
			return
		}
		signal.Set(compacted, false)
		submit("compact", ompview.WorkCompact{Instructions: signal.Peek(instructions)}, func() {
			signal.Set(instructions, "")
			signal.Set(compacted, true)
		})
	}
	progress := ggui.Reactive(func() ggui.Widget {
		var rows []ggui.Widget
		if signal.Get(compacting) {
			rows = append(rows, widget.Row(ui.Spinner().Size(13), muted(widget.Text(T("Compacting conversation…")))).Gap(8).Align(widget.AlignCenter))
		} else if signal.Get(compacted) {
			rows = append(rows, muted(widget.Text(T("Conversation compacted"))))
		}
		if retry := signal.Get(status).Retry; retry != nil {
			rows = append(rows, widget.Row(
				widget.Expanded(muted(widget.Text(Tf("Retrying (%d of %d)", retry.Attempt, retry.MaxAttempts)))),
				ui.Button(T("Cancel retry"), func(ggui.UI) { submit("abort_retry", nil, nil) }).Outline().BindDisabled(busy),
			).Gap(8).Align(widget.AlignCenter))
		}
		return widget.Column(rows...).Gap(8).Stretch()
	})
	return widget.Column(
		widget.Text(T("Compaction and recovery")).Weight(ggui.WeightMedium),
		widget.Row(
			widget.Expanded(m.bindKeymapTextField(ui.TextField(instructions).Name(T("Compaction instructions")).Placeholder(T("Optional compaction instructions")).BindDisabled(compactDisabled), nil, nil)),
			ui.Button(T("Compact now"), signal.Action(compact)).Outline().BindDisabled(compactDisabled),
		).Gap(8).Align(widget.AlignCenter),
		muted(widget.Text(T("Manual compaction interrupts the current turn.")).Size(12)),
		ui.Checkbox(autoCompact, T("Automatic compaction")).BindDisabled(autoCompactDisabled),
		widget.Row(
			widget.Expanded(ui.Field(T("Automatic retry"), ui.Select(autoRetry).Options([]string{"on", "off"}).Format(func(v string) string {
				if v == "on" {
					return T("On")
				}
				return T("Off")
			}).Placeholder(T("Not reported")).BindDisabled(busy))),
			widget.Expanded(ui.Field(T("Cache warming"), ui.Select(cacheMode).Options([]omprpc.CacheWarmingMode{
				omprpc.CacheWarmingModeOff, omprpc.CacheWarmingModeStreaming, omprpc.CacheWarmingModeIdle,
			}).Format(ompWorkCacheLabel).Placeholder(T("Not reported")).BindDisabled(busy))),
		).Gap(12), progress,
	).Gap(8).Stretch()
}

func ompWorkCacheLabel(mode omprpc.CacheWarmingMode) string {
	switch mode {
	case omprpc.CacheWarmingModeStreaming:
		return T("While streaming")
	case omprpc.CacheWarmingModeIdle:
		return T("Streaming and idle")
	default:
		return T("Off")
	}
}

func ompWorkGoalCard(m *model, snapshot ggui.Readable[ompview.WorkSnapshot], busy ggui.Readable[bool], errText *ggui.StateValue[string], submit ompWorkSubmit, submitGoal ompWorkGoalSubmit) ggui.Widget {
	objective, budget := ggui.State(""), ggui.State("")
	return ggui.View(snapshot, func(state ompview.WorkSnapshot) ggui.Widget {
		title := widget.Text(T("Goal")).Weight(ggui.WeightMedium)
		if g := state.Goal; g != nil {
			label := T("Active")
			var controls []ggui.Widget
			goalID := g.ID
			switch g.Status {
			case omprpc.GoalStatusActive:
				controls = append(controls, ui.Button(T("Pause goal"), func(ggui.UI) { submitGoal(protocol.GoalActionPause, goalID) }).Outline().BindDisabled(busy))
			case omprpc.GoalStatusBudgetLimited:
				label = T("Budget limited")
			case omprpc.GoalStatusPaused:
				label = T("Paused")
				controls = append(controls, ui.Button(T("Resume goal"), func(ggui.UI) { submitGoal(protocol.GoalActionResume, goalID) }).Outline().BindDisabled(busy))
			case omprpc.GoalStatusComplete:
				label = T("Completed")
			case omprpc.GoalStatusDropped:
				label = T("Dropped")
			}
			if g.Status != omprpc.GoalStatusComplete && g.Status != omprpc.GoalStatusDropped {
				controls = append(controls, ui.Button(T("Drop goal"), func(ggui.UI) { submitGoal(protocol.GoalActionDrop, goalID) }).Ghost().BindDisabled(busy))
			}
			usage := Tf("%d tokens used", g.TokensUsed)
			if g.TokenBudget != nil {
				usage = Tf("%d of %d tokens used", g.TokensUsed, *g.TokenBudget)
			}
			return widget.Column(title, widget.Text(g.Objective), muted(widget.Text(label+" · "+usage).Size(12)),
				widget.Row(controls...).Gap(8).Justify(widget.JustifyEnd),
			).Gap(8).Stretch()
		}
		create := func() {
			p := ompview.WorkGoalCreate{Objective: strings.TrimSpace(signal.Peek(objective))}
			if p.Objective == "" {
				signal.Set(errText, T("Goal objective cannot be empty"))
				return
			}
			if text := strings.TrimSpace(signal.Peek(budget)); text != "" {
				n, err := strconv.ParseInt(text, 10, 64)
				if err != nil || n <= 0 || n > 1<<53-1 {
					signal.Set(errText, T("Enter a positive whole number for the token budget."))
					return
				}
				p.TokenBudget = &n
			}
			submit("create_goal", p, func() { signal.Set(objective, ""); signal.Set(budget, "") })
		}
		return widget.Column(title,
			m.bindKeymapTextField(ui.TextField(objective).Name(T("Goal objective")).Placeholder(T("Describe the objective to work toward")).BindDisabled(busy), nil, nil),
			widget.Row(
				widget.Expanded(m.bindKeymapTextField(ui.TextField(budget).Name(T("Token budget")).Placeholder(T("Optional token budget")).BindDisabled(busy), nil, nil)),
				ui.Button(T("Create goal"), signal.Action(create)).BindDisabled(busy),
			).Gap(8).Align(widget.AlignCenter),
		).Gap(8).Stretch()
	})
}

func ompWorkTodoCard(m *model, snapshot ggui.Readable[ompview.WorkSnapshot], busy ggui.Readable[bool], submit ompWorkSubmit) ggui.Widget {
	phase, content := ggui.State(""), ggui.State("")
	addDisabled := ggui.Derived(func(read ggui.Read) bool { return read.Get(busy) || strings.TrimSpace(read.Get(content)) == "" })
	add := func() {
		if signal.Peek(addDisabled) {
			return
		}
		name := strings.TrimSpace(signal.Peek(phase))
		if name == "" {
			name = "Todos"
		}
		submit("add_todo", ompview.WorkTodoTarget{Phase: name, Content: signal.Peek(content)}, func() { signal.Set(content, "") })
	}
	rows := ggui.View(snapshot, func(state ompview.WorkSnapshot) ggui.Widget {
		if len(state.Todos) == 0 {
			return muted(widget.Text(T("No todos")).Size(12))
		}
		var rows []ggui.Widget
		for _, phase := range state.Todos {
			rows = append(rows, muted(widget.Text(phase.Name).Weight(ggui.WeightMedium)))
			for _, task := range phase.Tasks {
				rows = append(rows, ompWorkTodoRow(phase.Name, task, busy, submit))
			}
		}
		return widget.Column(rows...).Gap(6).Stretch()
	})
	return widget.Column(
		widget.Text(T("Todos")).Weight(ggui.WeightMedium), rows,
		widget.Row(
			widget.Box(m.bindKeymapTextField(ui.TextField(phase).Name(T("Todo phase")).Placeholder(T("Phase (optional)")).BindDisabled(busy), nil, nil)).Width(150),
			widget.Expanded(m.bindKeymapTextField(ui.TextField(content).Name(T("Todo task")).Placeholder(T("Add a task")).OnSubmit(func(string) { add() }).BindDisabled(busy), nil, nil)),
			ui.Button(T("Add"), signal.Action(add)).Outline().BindDisabled(addDisabled),
		).Gap(8).Align(widget.AlignCenter),
	).Gap(8).Stretch()
}

func ompWorkTodoRow(phase string, task omprpc.TodoItem, busy ggui.Readable[bool], submit ompWorkSubmit) ggui.Widget {
	target := ompview.WorkTodoTarget{Phase: phase, Content: task.Content}
	status := ggui.Bind(func(read ggui.Read) omprpc.TodoStatus { return task.Status }, func(turn ggui.UI, v omprpc.TodoStatus) {
		submit("set_todo_status", ompview.WorkTodoStatus{WorkTodoTarget: target, Status: v}, nil)
	})
	text := []ggui.Widget{widget.Text(task.Content).Size(12.5)}
	if task.Details != nil && *task.Details != "" {
		text = append(text, muted(widget.Text(*task.Details).Size(12)))
	}
	for _, note := range task.Notes {
		text = append(text, muted(widget.Text(note).Size(12)))
	}
	glyph, color := "circle", skin.ExtraMuted
	switch task.Status {
	case omprpc.TodoStatusInProgress:
		glyph, color = "circle-dot", skin.AccentBright
	case omprpc.TodoStatusCompleted:
		glyph, color = "circle-check", skin.DiffAdded
	case omprpc.TodoStatusAbandoned:
		glyph, color = "circle-x", skin.DiffRemoved
	}
	remove := ui.ButtonWith(icon("x").Size(13).Color(skin.Muted), func(ggui.UI) { submit("remove_todo", target, nil) }).
		Ghost().Pad(4).Radius(6).Name(T("Remove todo")).BindDisabled(busy)
	return widget.Row(
		icon(glyph).Size(14).Color(color),
		widget.Expanded(widget.Column(text...).Gap(2).Stretch()),
		ui.Select(status).Options([]omprpc.TodoStatus{
			omprpc.TodoStatusPending, omprpc.TodoStatusInProgress, omprpc.TodoStatusCompleted, omprpc.TodoStatusAbandoned,
		}).Format(ompWorkTodoLabel).Small().Name(T("Todo status")).BindDisabled(busy),
		ui.Tooltip(remove, T("Remove todo")),
	).Gap(8).Align(widget.AlignCenter)
}

func ompWorkTodoLabel(status omprpc.TodoStatus) string {
	switch status {
	case omprpc.TodoStatusInProgress:
		return T("In progress")
	case omprpc.TodoStatusCompleted:
		return T("Completed")
	case omprpc.TodoStatusAbandoned:
		return T("Abandoned")
	default:
		return T("Pending")
	}
}

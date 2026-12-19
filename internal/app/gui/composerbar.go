package gui

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The composer's bar, under what is typed: on the left a cohesive inline
// strip with +, the session's model picker, effort picker, permission mode
// picker and optional fast mode toggle; on the right the optional terminal
// escape hatch and the send/stop button.

// composerRadius rounds the composer's box.
const composerRadius = 20

type composerParts struct {
	attach, controls, actions ggui.Widget
}

// Keep the same controls in both layouts. The compact editor puts the
// attachment and send actions on either side of the text.
func composerBar(m *model, id string, state *chatState, input *widget.TextInputWidget, disabled ggui.Readable[bool], compact bool) composerParts {
	attach := ui.Tooltip(ui.ButtonWith(icon("plus").Size(17).Color(skin.Muted), func(ggui.UI) { m.attachFiles(id) }).
		Ghost().Pad(5).Radius(8).Name(T("Attach files")).BindDisabled(disabled), T("Attach files"))
	usage := ggui.Distinct(ggui.Map(state.result, func(v chatResult) *protocol.Usage { return v.Chat.GetUsage() }), protocol.Same)
	// What the agent says it runs with, what it may be set to, and whether
	// fast mode is enabled. Only these of its usage, whose counts move with
	// every reply.
	type running struct {
		agent, profile, mode, model, effort                 string
		orchPlanner, orchExecutor                           string
		fastMode, linked, ompStructured, ompRunning, ompRPC bool
		controls                                            *protocol.AgentControls
		catalog                                             []*protocol.AgentModel
	}
	now := ggui.Distinct(ggui.Combine4(m.sessions.Sessions, usage, m.settings.AgentCatalogs, m.sessions.Conn, func(sessions []*protocol.SessionInfo, u *protocol.Usage, catalogs map[string][]*protocol.AgentModel, conn connState) running {
		s, _ := sessionIn(sessions, id)
		agentName := s.GetAgent()
		fastMode := s.GetFastMode()
		if !s.GetControls().GetFastMode() && u != nil && u.FastMode != nil {
			fastMode = u.GetFastMode()
		}
		var catalog []*protocol.AgentModel
		ompStructured := isOMPStructuredSession(s)
		if sessionCat := s.GetControls().GetModelCatalog(); len(sessionCat) > 0 {
			catalog = sessionCat
		} else if !ompStructured && agentName != "" {
			catalog = catalogs[agentName]
		}
		orchPlanner := u.GetOrchestratorPlanner()
		orchExecutor := u.GetOrchestratorExecutor()
		if _, ok := registry.As[agent.OrchestratorSettingsReader](agentName); ok && (orchPlanner == "" || orchExecutor == "") {
			caps := launchCapsFor(conn, m.sessions.peekNodes(), m.cfg, s.GetNodeId(), agentspec.Target(agentName, s.GetProfile()))
			if orchPlanner == "" {
				orchPlanner = caps.defaultOrchPlanner
			}
			if orchExecutor == "" {
				orchExecutor = caps.defaultOrchExecutor
			}
		}
		linked := conn.OK || (m.link != nil && m.link.isLinked())
		return running{
			agent:         agentName,
			profile:       s.GetProfile(),
			mode:          u.GetPermissionMode(),
			model:         u.GetModel(),
			effort:        u.GetEffort(),
			orchPlanner:   orchPlanner,
			orchExecutor:  orchExecutor,
			fastMode:      fastMode,
			linked:        linked,
			ompStructured: ompStructured,
			ompRunning:    isRunningOMPStructuredSession(s),
			ompRPC:        isOMPRPCSession(s),
			controls:      s.GetControls(),
			catalog:       catalog,
		}
	}), func(a, b running) bool {
		return a.agent == b.agent && a.profile == b.profile && a.mode == b.mode && a.model == b.model &&
			a.effort == b.effort && a.orchPlanner == b.orchPlanner && a.orchExecutor == b.orchExecutor &&
			a.fastMode == b.fastMode && a.linked == b.linked && a.ompStructured == b.ompStructured &&
			a.ompRunning == b.ompRunning && a.ompRPC == b.ompRPC &&
			proto.Equal(a.controls, b.controls) &&
			slices.EqualFunc(a.catalog, b.catalog, func(x, y *protocol.AgentModel) bool { return proto.Equal(x, y) })
	})
	skills := liveSkillPicker(m, id, state, input, ggui.Map(now, func(r running) bool { return r.ompRunning }),
		ggui.Map(now, func(r running) bool { return r.ompRPC }))
	leftControls := ggui.View(now, func(r running) ggui.Widget {
		if r.linked && !r.ompStructured && r.agent != "" && len(r.catalog) == 0 {
			m.ensureAgentCatalog(r.agent)
		}
		models := r.controls.GetModels()
		if len(models) == 0 && len(r.catalog) > 0 {
			if _, ok := registry.As[agent.Models](r.agent); ok {
				models = make([]string, 0, len(r.catalog))
				for _, cm := range r.catalog {
					if cm.GetId() != "" {
						models = append(models, cm.GetId())
					}
				}
			}
		}
		_, canSetOrchestrator := registry.As[agent.OrchestratorSetter](r.agent)
		isOrchestrator := canSetOrchestrator && agy.IsOrchestratorModel(r.model)
		efforts := r.controls.GetEfforts()
		if isOrchestrator {
			efforts = nil
		} else if len(efforts) > 0 && r.model != "" && len(r.catalog) > 0 {
			if cm := matchCatalogModel(r.model, r.catalog); cm != nil {
				efforts = intersectEfforts(cm.GetEfforts(), efforts)
			}
		}
		var items []ggui.Widget
		if !compact {
			items = append(items, attach)
		}
		if w := agentSwitchMenu(m, id, r.agent, r.profile); w != nil {
			items = append(items, w)
		}
		if r.ompStructured && (r.ompRunning || len(models) > 0) {
			choices := liveModelChoices(models, r.catalog)
			picker := state.modelPicker
			trigger := modelChipFor(r.agent, r.model, r.effort, true, r.catalog)
			choose := func(to, role string) {
				if to != r.model || role != "" {
					m.configureAgent(id, &protocol.ConfigureAgent{Model: to, ModelRole: role})
				}
			}
			var pop *ui.PopoverWidget
			if r.ompRPC {
				trigger = ompRPCModelChip(r.model, r.effort, r.catalog)
				list := ggui.If(picker.open, func() ggui.Widget {
					if !m.ompRPCControls(id) {
						models := ompRPCModelPickerList(picker, choices, r.model, true, choose)
						if effort := effortMenu(m, id, r.agent, r.effort, efforts, state.effortOpen); effort != nil {
							return widget.Column(effort, models).Stretch()
						}
						return models
					}
					return m.ompLiveModelBrowser(id, picker, choices, r.model, r.effort, efforts, func(model, role, effort string) {
						if model == r.model && role == "" {
							model = ""
						}
						if model != "" || role != "" || effort != "" && effort != r.effort {
							m.configureAgent(id, &protocol.ConfigureAgent{Model: model, ModelRole: role, Effort: effort})
						}
					})
				})
				pop = pickerPopover(trigger, picker, list, T("Model")).Width(540)
			} else {
				pop = pickerPopover(trigger, picker, modelPickerList(picker, choices, r.model, func(to string) { choose(to, "") }), T("Model"))
			}
			items = append(items, pop)
		} else if w := modelMenu(m, id, r.agent, r.model, r.effort, models, r.catalog); w != nil {
			items = append(items, w)
		}
		items = append(items, skills)
		if isOrchestrator {
			orchChip := composerChip("git-fork", orchestratorChipSummary(r.orchPlanner, r.orchExecutor, r.catalog), true)
			orchTrigger := ui.Tooltip(orchChip, orchestratorRoleTooltip(r.orchPlanner, r.orchExecutor, r.catalog))
			orchPop := orchestratorRolesPopover(
				orchTrigger,
				state.orchOpen,
				r.catalog,
				r.orchPlanner, r.orchExecutor, "", "",
				false,
				func(planner, executor string) {
					m.configureAgent(id, &protocol.ConfigureAgent{
						Model:                orchestratorCatalogID(r.catalog),
						OrchestratorPlanner:  planner,
						OrchestratorExecutor: executor,
					})
				},
				nil,
			)
			items = append(items, orchPop)
		} else if !r.ompRPC {
			if w := effortMenu(m, id, r.agent, r.effort, efforts, state.effortOpen); w != nil {
				items = append(items, w)
			}
		}
		if w := modeMenu(m, id, r.mode, r.controls.GetModes()); w != nil {
			items = append(items, w)
		}
		if w := fastModeButton(m, id, r.fastMode, r.controls.GetFastMode(), disabled); w != nil {
			items = append(items, w)
		}
		if compact {
			items = append(items, contextChip(usage), ghostAcceptChip(m, id, state, input, disabled))
		}
		return widget.Row(items...).Gap(4).Align(widget.AlignCenter)
	})
	leftScroll := widget.Scroll(leftControls).Horizontal().Bar(nil).FadeEdges(12)
	// The agent at work on a turn, with nothing to send, can be stopped; when
	// working with a sendable draft on a Queue/Steer-capable session, primary
	// submission queues for the next turn alongside a secondary Steer action.
	type primaryMode uint8
	const (
		primarySend primaryMode = iota
		primaryStop
		primaryQueue
	)
	primary := ggui.Derived(func(read ggui.Read) primaryMode {
		s, ok := sessionIn(m.sessions.list(), id)
		if !ok || s.GetStatus() != protocol.AgentWorking {
			return primarySend
		}
		if !state.sendable() {
			return primaryStop
		}
		if m.canQueueSteer(id) {
			return primaryQueue
		}
		return primarySend
	})
	steerVisible := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(primary) == primaryQueue
	})
	steerBtn := ggui.If(steerVisible, func() ggui.Widget {
		label := T("Steer with draft")
		return ui.Tooltip(ui.ButtonWith(icon("send-horizontal").Size(16).Color(skin.Muted), func(ggui.UI) {
			m.sendComposerWithMode(id, protocol.SubmitMode_SUBMIT_MODE_STEER)
		}).Ghost().Pad(5).Radius(8).Name(label).BindDisabled(disabled), label)
	})
	button := ggui.View(primary, func(pm primaryMode) ggui.Widget {
		switch pm {
		case primaryStop:
			return ui.Tooltip(roundButton("square", T("Stop"), func() { m.stopTurn(id) }, disabled), T("Stop the agent's turn"))
		case primaryQueue:
			return ui.Tooltip(roundButton("clock", T("Queue"), func() {
				m.sendComposerWithMode(id, protocol.SubmitMode_SUBMIT_MODE_QUEUE)
			}, disabled), T("Queue for next turn"))
		default:
			return roundButton("arrow-up", T("Send"), func() { m.sendComposer(id) }, disabled)
		}
	})
	var row []ggui.Widget
	if !compact {
		row = append(row, contextChip(usage), ghostAcceptChip(m, id, state, input, disabled))
	}
	row = append(row, sideQuestionButton(m, id, state, disabled))
	if state.inTerminal != nil {
		// The agent's terminal, here, for what only it takes: a dialog no
		// card shows, a key the agent asks for.
		row = append(row, ggui.If(ggui.Map(now, func(r running) bool { return !r.ompRPC }), func() ggui.Widget {
			return ui.Tooltip(ui.ButtonWith(icon("square-terminal").Size(16).Color(skin.Muted), signal.Action(state.inTerminal)).
				Ghost().Pad(5).Radius(8).Name(T("Type in the terminal")).BindDisabled(disabled), T("Type in the terminal"))
		}))
	}
	row = append(row, m.ompSteerButton(id, state, disabled), steerBtn, button)
	return composerParts{attach: attach, controls: widget.HugX(leftScroll), actions: widget.Row(row...).Gap(6).Align(widget.AlignCenter)}
}

// roundButton is the composer's main button: a light disc with glyph.
func roundButton(glyph, name string, fn func(), disabled ggui.Readable[bool]) ggui.Widget {
	return ui.ButtonWith(iconColored(glyph, uitheme.PrimaryFg).Size(16), signal.Action(fn)).
		Pad(7).Radius(16).Name(name).BindDisabled(disabled)
}

// composerMenuTrigger styles a composer bar menu button like a borderless
// ghost control in both light and dark themes, while preserving theme borders
// for dividers inside its popup menu.
func composerMenuTrigger(menu *ui.MenuWidget) ggui.Widget {
	menu.Trigger().Ghost().Pad(0)
	return menu
}

// composerChip is a calm, monochrome inline toolbar chip: leading icon, label,
// and an optional trailing dropdown chevron when selectable.
func composerChip(glyph, label string, selectable bool) ggui.Widget {
	parts := []ggui.Widget{
		icon(glyph).Size(15).Color(skin.Muted),
		widget.Text(label).Size(13).Color(skin.Muted).NoWrap(),
	}
	if selectable {
		parts = append(parts, icon("chevron-down").Size(13).Color(skin.Muted))
	}
	return widget.Box(widget.Row(parts...).Gap(5).Align(widget.AlignCenter)).Pad(4, 6)
}

// attachFiles asks for files on this machine and attaches them to session
// id's draft, sending them over first to a session on another node.
func (m *model) attachFiles(id string) {
	dialogs := ggui.CurrentHost().Dialogs()
	signal.Async(func() ([]string, error) {
		return dialogs.OpenFiles(platform.FileDialog{Title: T("Attach files")})
	}, func(paths []string, err error) {
		if err == nil && len(paths) > 0 {
			m.handOver(id, paths, func(paths []string) { m.attachTo(id, paths) })
		}
	})
}

// stopTurn interrupts the turn session id's agent is on, routing through the
// daemon's Send RPC when linked (so managed agents such as Codex can run
// graceful turn/interrupt with force-restart fallback) and falling back to
// writing the interrupt key directly to the terminal attachment.
func (m *model) stopTurn(id string) {
	s, ok := m.session(id)
	if m.ompRPCControls(id) {
		m.abortOMPQueue(id)
		return
	}
	known, _ := registry.Lookup(s.GetAgent())
	keys := agent.Interrupt(known.Driver)
	conn := m.sessions.connOf(id)
	if !ok || !m.link.isLinked() {
		if conn != nil {
			conn.Send(keys)
		}
		return
	}
	nodeID := m.remoteID(s.GetNodeId())
	signal.Async(func() (struct{}, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return struct{}{}, err
		}
		_, err = c.Send(ctx, &protocol.Send{NodeId: nodeID, SessionId: id, Keys: keys})
		return struct{}{}, err
	}, func(_ struct{}, err error) {
		if err == nil {
			return
		}
		if conn != nil && (client.Unreachable(err) || protocol.HasCode(err, protocol.CodeUnsupported)) {
			conn.Send(keys)
			return
		}
		m.chatState(id).host.setSendNote(Tf("Could not stop the turn: %s", err.Error()))
	})
}

// modeIcon returns the Lucide icon name for a permission mode.
func modeIcon(mode string) string {
	switch mode {
	case "bypassPermissions":
		return "shield-off"
	case "readOnly":
		return "lock"
	case "acceptEdits":
		return "pencil"
	case "plan":
		return "list"
	case "default", "auto", "dontAsk":
		return "shield"
	default:
		return "shield"
	}
}

// permissionChip says what the agent may do unasked, by the mode it names.
// Nothing for an agent that says none.
func permissionChip(mode string, selectable bool) ggui.Widget {
	if mode == "" {
		return widget.EmptyBox()
	}
	return composerChip(modeIcon(mode), modeLabel(mode), selectable)
}

// modeMenu is the permission chip, which switches the agent to one of
// modes, where it has any.
func modeMenu(m *model, id, mode string, modes []string) ggui.Widget {
	tip := T("What the agent may do without asking, as its terminal sets it.")
	if len(modes) == 0 {
		if mode == "" {
			return nil
		}
		return ui.Tooltip(permissionChip(mode, false), tip)
	}
	if mode == "" {
		mode = "default"
	}
	items := make([]ui.MenuEntry, len(modes))
	for i, to := range modes {
		items[i] = ui.MenuItem(modeLabel(to), func(ggui.UI) {
			m.configureAgent(id, &protocol.ConfigureAgent{Mode: to})
		}).Leading(icon(modeIcon(to)).Size(14)).Checked(to == mode)
	}
	menu := ui.MenuWith(permissionChip(mode, true), items...).Width(220).Name(T("Permission mode"))
	return ui.Tooltip(composerMenuTrigger(menu), tip)
}

// modelChip names the model the latest reply was made with alongside the
// session's agent glyph, or the fallback label when selectable and unset.
func modelChip(agentName, current string, selectable bool, catalog ...*protocol.AgentModel) ggui.Widget {
	return modelChipFor(agentName, current, "", selectable, catalog)
}

func modelChipFor(agentName, current, effort string, selectable bool, catalog []*protocol.AgentModel) ggui.Widget {
	label := modelChipLabel(current, effort, catalog)
	if label == "" {
		if !selectable {
			return widget.EmptyBox()
		}
		label = T("Model")
	}
	return composerChip(agentIcon(agentName), label, selectable)
}

func ompRPCModelChip(current, effort string, catalog []*protocol.AgentModel) ggui.Widget {
	label := modelChipLabel(current, effort, catalog)
	if label == "" {
		label = T("Model")
	}
	if effort = strings.ToLower(strings.TrimSpace(effort)); effort != "" {
		if base, _, ok := stripEffortParen(label); ok {
			label = base
		}
		label += " (" + effort + ")"
	}
	return composerChip("brain", label, true)
}

type modelPickerState struct {
	open  *ggui.StateValue[bool]
	query *ggui.StateValue[string]
}

func newModelPickerState() *modelPickerState {
	return &modelPickerState{open: ggui.State(false), query: ggui.State("")}
}

func pickerPopover(trigger ggui.Widget, state *modelPickerState, content ggui.Widget, name string) *ui.PopoverWidget {
	pop := ui.PopoverWith(trigger, content).
		Key(state).Width(340).Pad(0).Side(widget.PopupTop).Align(widget.PopupStart).Name(name).
		BindOpen(signal.Bind(signal.Getter(state.open), signal.Setter(state.open))).OnClose(func() { signal.Set(state.query, "") })
	pop.Popup().FocusOnOpen(true)
	pop.Trigger().Ghost().Pad(0)
	return pop
}

func modelPickerList(state *modelPickerState, models []*protocol.AgentModel, current string, choose func(string)) ggui.Widget {
	entries := make([]ui.CommandEntry, 0, len(models))
	for _, model := range models {
		id := model.GetId()
		if id == "" {
			continue
		}
		entries = append(entries, ui.CommandItem(cmp.Or(model.GetName(), id), func(turn ggui.UI) {
			turn.Set(state.open, false)
			turn.Set(state.query, "")
			choose(id)
		}).Keywords(id).Checked(id == current))
	}
	return ui.Command(signal.Bind(signal.Getter(state.query), signal.Setter(state.query)), entries...).
		Borderless().Placeholder(T("Search models")).Name(T("Search models"))
}

func ompRPCModelPickerList(state *modelPickerState, models []*protocol.AgentModel, current string, quickRoles bool, choose func(string, string)) ggui.Widget {
	entries := make([]ui.CommandEntry, 0, len(models))
	selectModel := func(id, role string) func() {
		return func() {
			signal.Set(state.open, false)
			signal.Set(state.query, "")
			choose(id, role)
		}
	}
	if quickRoles {
		for _, model := range models {
			for _, role := range model.GetQuickRoles() {
				id := model.GetId()
				entries = append(entries, ui.CommandItem("@"+role+"  "+cmp.Or(model.GetName(), id)+"\n"+id, signal.Action(selectModel(id, role))).
					Group(T("Quick roles")).Keywords(role, id))
			}
		}
	}
	for _, model := range models {
		id := model.GetId()
		if id == "" {
			continue
		}
		label := cmp.Or(model.GetName(), id)
		if roles := model.GetRoles(); len(roles) > 0 {
			label += " [" + strings.Join(roles, ", ") + "]"
		}
		if label != id {
			label += "\n" + id
		}
		entries = append(entries, ui.CommandItem(label, signal.Action(selectModel(id, ""))).
			Group(T("Available models")).Checked(id == current))
	}
	return ui.Command(state.query, entries...).Borderless().Placeholder(T("Search models")).Name(T("Search models"))
}

func liveModelChoices(ids []string, catalog []*protocol.AgentModel) []*protocol.AgentModel {
	if len(ids) == 0 || slices.EqualFunc(ids, catalog, func(id string, model *protocol.AgentModel) bool {
		return id == model.GetId()
	}) {
		return catalog
	}
	byID := make(map[string]*protocol.AgentModel, len(catalog))
	for _, model := range catalog {
		byID[model.GetId()] = model
	}
	choices := make([]*protocol.AgentModel, 0, len(ids))
	for _, id := range ids {
		model := byID[id]
		if model == nil {
			model = &protocol.AgentModel{Id: id}
		}
		choices = append(choices, model)
	}
	return choices
}

// modelSettingsScopeNote explains whether changing model/effort persists as
// the agent's global default (slash-command drivers like Claude/Agy) or stays
// scoped to this session (Codex app-server, ACP, OMP).
func modelSettingsScopeNote(agentName string) string {
	if _, ok := registry.As[agent.Models](agentName); ok {
		return T("The agent keeps these as your default")
	}
	return T("Applies to this session only")
}

// modelMenu is the dedicated model chip, which sets the agent's model to one
// of those it offers.
func modelMenu(m *model, id, agentName, current, effort string, models []string, catalog []*protocol.AgentModel) ggui.Widget {
	label := modelChipLabel(current, effort, catalog)
	if len(models) == 0 {
		if current == "" {
			return nil
		}
		chip := modelChipFor(agentName, current, effort, false, catalog)
		if current != label {
			return ui.Tooltip(chip, current)
		}
		return chip
	}
	items := make([]ui.MenuEntry, 0, len(models)+2)
	for _, to := range models {
		items = append(items, ui.MenuItem(modelOptionLabel(to, catalog), func(ggui.UI) {
			m.configureAgent(id, &protocol.ConfigureAgent{Model: to})
		}).Checked(modelMatches(current, to, catalog)))
	}
	items = append(items, ui.MenuSeparator(), ui.MenuItem(modelSettingsScopeNote(agentName), nil).Disabled(true))
	menu := ui.MenuWith(modelChipFor(agentName, current, effort, true, catalog), items...).Width(260).Name(T("Model"))
	trigger := composerMenuTrigger(menu)
	if current != "" && current != label {
		return ui.Tooltip(trigger, current)
	}
	return trigger
}

// effortChip names the reasoning effort alongside the brain icon, or the
// fallback label when selectable and unset.
func effortChip(effort string, selectable bool) ggui.Widget {
	label := effortLabel(effort)
	if label == "" {
		if !selectable {
			return widget.EmptyBox()
		}
		label = T("Effort")
	}
	return composerChip("brain", label, selectable)
}

// effortMenu is the dedicated reasoning effort chip, opening a stepped slider
// popover over the offered effort tiers.
func effortMenu(m *model, id, agentName, current string, efforts []string, open *ggui.StateValue[bool]) ggui.Widget {
	if len(efforts) == 0 {
		if current == "" {
			return nil
		}
		return ui.Tooltip(effortChip(current, false), Tf("%s effort", effortLabel(current)))
	}
	initialIdx := effortIndex(current, efforts)
	sliderVal := ggui.State(float64(initialIdx))
	activeIdx := ggui.Map(sliderVal, func(v float64) int {
		return clampEffortIndex(int(math.Round(v)), len(efforts))
	})
	lastCommitted := current
	commit := func(idx int) {
		idx = clampEffortIndex(idx, len(efforts))
		signal.Set(sliderVal, float64(idx))
		target := efforts[idx]
		if !strings.EqualFold(target, lastCommitted) {
			lastCommitted = target
			m.configureAgent(id, &protocol.ConfigureAgent{Effort: target})
		}
	}

	header := widget.Row(
		widget.Shrinkable(ui.OverflowTooltip(widget.Text(T("Reasoning effort")).Size(12.5).Weight(ggui.WeightMedium).Color(skin.Muted).NoWrap().Ellipsis())),
		widget.Spacer(),
		ggui.View(activeIdx, func(idx int) ggui.Widget {
			return widget.Text(effortLabel(efforts[idx])).Size(12.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright).NoWrap()
		}),
	).Align(widget.AlignCenter)

	slider := uitheme.Override(func(t *uitheme.Tokens) {
		t.Muted = skin.Surface3.In(uitheme.New(*t))
	}, ui.Slider(sliderVal, 0, float64(max(len(efforts)-1, 0))).
		Step(1).LargeStep(1).
		Name(T("Reasoning effort")).
		Disabled(len(efforts) <= 1).
		OnCommit(func(v float64) {
			commit(int(math.Round(v)))
		}))

	ticks := ggui.View(activeIdx, func(idx int) ggui.Widget {
		cols := make([]ggui.Widget, 0, max(len(efforts)*2-1, 1))
		for i, to := range efforts {
			if i > 0 {
				cols = append(cols, widget.Spacer())
			}
			label := effortLabel(to)
			txt := widget.Text(label).Size(11).NoWrap()
			if i == idx {
				txt = txt.Weight(ggui.WeightSemibold).Color(skin.Fg)
			} else {
				txt = txt.Color(skin.Muted)
			}
			stop := i
			cols = append(cols, ui.ButtonWith(txt, func(ggui.UI) { commit(stop) }).
				Ghost().Pad(2, 3).Radius(6).Name(label))
		}
		return widget.Row(cols...).Align(widget.AlignCenter)
	})

	body := widget.Column(
		header,
		widget.Column(slider, ticks).Gap(4).Stretch(),
		widget.EmptyBox().Height(1).Fill(skin.Surface3),
		ui.OverflowTooltip(widget.Text(modelSettingsScopeNote(agentName)).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()),
	).Gap(10).Stretch()

	popWidth := float64(min(max(264, len(efforts)*52), 360))
	pop := ui.PopoverWith(effortChip(current, true), body).
		Width(popWidth).Pad(12).
		Side(widget.PopupTop).
		Align(widget.PopupStart).
		Name(T("Effort")).
		OnClose(func() {
			signal.Set(sliderVal, float64(effortIndex(lastCommitted, efforts)))
		})
	if open != nil {
		pop = pop.Key(open).BindOpen(signal.Bind(signal.Getter(open), signal.Setter(open)))
	}
	pop.Trigger().Ghost().Pad(0).Radius(8)
	if current != "" {
		return ui.Tooltip(pop, Tf("%s effort", effortLabel(current)))
	}
	return pop
}

func effortIndex(current string, efforts []string) int {
	if len(efforts) == 0 {
		return 0
	}
	if current != "" {
		for i, e := range efforts {
			if strings.EqualFold(e, current) {
				return i
			}
		}
	}
	for i, e := range efforts {
		if strings.EqualFold(e, "medium") {
			return i
		}
	}
	return 0
}

func clampEffortIndex(idx, n int) int {
	if n <= 1 || idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}

// fastModeButton is the lightning toggle at the trailing slot of the composer
// toolbar, shown only for fast-mode-capable sessions (such as managed Codex
// sessions) or sessions whose latest turn explicitly reported fast mode.
func fastModeButton(m *model, id string, enabled, selectable bool, disabled ggui.Readable[bool]) ggui.Widget {
	if !selectable && !enabled {
		return nil
	}
	if !selectable {
		return ui.Tooltip(
			widget.Box(icon("zap").Size(16).Color(skin.AccentBright)).Pad(5),
			T("Fast mode"),
		)
	}
	glyphColor := skin.Muted
	tip := T("Fast mode: off")
	if enabled {
		glyphColor = skin.AccentBright
		tip = T("Fast mode: on")
	}
	var btn ggui.Widget = ui.ButtonWith(icon("zap").Size(16).Color(glyphColor), func(ggui.UI) {
		m.configureAgent(id, &protocol.ConfigureAgent{FastMode: new(!enabled)})
	}).Ghost().Pad(5).Radius(8).Name(T("Fast mode")).BindDisabled(disabled)
	if enabled {
		btn = surface.Widget(&washed{child: btn, color: skin.AccentBright, radius: 8})
	}
	return ui.Tooltip(btn, tip)
}

// configureAgent sets what req gives of session id's agent.
func (m *model) configureAgent(id string, req *protocol.ConfigureAgent) {
	info, ok := m.session(id)
	if !ok {
		return
	}
	req.NodeId, req.SessionId = m.remoteID(info.GetNodeId()), id
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.ConfigureAgent(ctx, req)
	}, func(updated *protocol.SessionInfo, err error) {
		if err != nil {
			m.connErr(err)
		} else if updated != nil {
			m.editSession(id, func(cur *protocol.SessionInfo) {
				cur.FastMode = updated.GetFastMode()
				cur.Controls = proto.CloneOf(updated.GetControls())
			})
			if req.GetModel() != "" || req.GetEffort() != "" || req.GetMode() != "" || req.GetOrchestratorPlanner() != "" || req.GetOrchestratorExecutor() != "" {
				if state := m.sessions.chatOf(id); state != nil {
					state.reread = state.loading
					m.loadChat(id, state)
				}
			}
		}
		m.link.pollNow()
	})
}

// modeLabel names a permission mode.
func modeLabel(mode string) string {
	switch mode {
	case "bypassPermissions":
		return T("Full access")
	case "acceptEdits":
		return T("Accept edits")
	case "plan":
		return T("Plan mode")
	case "default":
		return T("Ask first")
	case "auto":
		return T("Auto")
	case "dontAsk":
		return T("Don't ask")
	case "readOnly":
		return T("Read only")
	}
	return mode
}

// effortLabel formats a reasoning effort tier for display.
func effortLabel(effort string) string {
	trimmed := strings.TrimSpace(effort)
	switch strings.ToLower(trimmed) {
	case "":
		return ""
	case "xhigh":
		return "XHigh"
	default:
		return capitalized(trimmed)
	}
}

// modelOptionLabel formats a selectable model alias or ID for the model menu,
// preferring the agent catalog's human-readable display name when present.
func modelOptionLabel(id string, catalog []*protocol.AgentModel) string {
	if cm := catalogModelByID(catalog, id); cm != nil && cm.GetName() != "" && cm.GetName() != cm.GetId() {
		return cm.GetName()
	}
	if strings.HasPrefix(id, "claude-") {
		return modelName(id)
	}
	if strings.ContainsAny(id, "-._/") {
		return id
	}
	return capitalized(id)
}

func intersectEfforts(catalogEfforts, allowed []string) []string {
	if len(catalogEfforts) == 0 || len(allowed) == 0 {
		return nil
	}
	out := make([]string, 0, len(catalogEfforts))
	for _, e := range catalogEfforts {
		for _, a := range allowed {
			if strings.EqualFold(e, a) {
				if !slices.Contains(out, a) {
					out = append(out, a)
				}
				break
			}
		}
	}
	return out
}

func catalogModelByID(catalog []*protocol.AgentModel, id string) *protocol.AgentModel {
	if id == "" {
		return nil
	}
	for _, cm := range catalog {
		if strings.EqualFold(cm.GetId(), id) {
			return cm
		}
	}
	return nil
}

func isKnownEffortTier(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return true
	}
	return false
}

func stripEffortParen(s string) (base, tier string, ok bool) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasSuffix(trimmed, ")") {
		return "", "", false
	}
	open := strings.LastIndexByte(trimmed, '(')
	if open <= 0 {
		return "", "", false
	}
	inside := strings.TrimSpace(trimmed[open+1 : len(trimmed)-1])
	if !isKnownEffortTier(inside) {
		return "", "", false
	}
	return strings.TrimSpace(trimmed[:open]), strings.ToLower(inside), true
}

func stripEffortDash(s string) (base, tier string, ok bool) {
	trimmed := strings.TrimSpace(s)
	i := strings.LastIndexByte(trimmed, '-')
	if i <= 0 || i+1 >= len(trimmed) {
		return "", "", false
	}
	inside := strings.ToLower(strings.TrimSpace(trimmed[i+1:]))
	if !isKnownEffortTier(inside) {
		return "", "", false
	}
	return trimmed[:i], inside, true
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

func matchCatalogModel(current string, catalog []*protocol.AgentModel) *protocol.AgentModel {
	cur := strings.TrimSpace(current)
	if cur == "" || len(catalog) == 0 {
		return nil
	}
	// Pass 1: exact ID or exact display name match (preserves single-tier models
	// like "GPT-OSS 120B (Medium)" and distinct presets when both are present).
	for _, cm := range catalog {
		if strings.EqualFold(cm.GetId(), cur) || (cm.GetName() != "" && strings.EqualFold(cm.GetName(), cur)) {
			return cm
		}
	}
	// Pass 1b: agy's unified Orchestrator entry matches any Orchestrator display
	// name or ID ("Orchestrator (Neon)", "Orchestrator (Gemini Carbon)", etc.)
	// when the catalog holds a single unified Orchestrator entry.
	if agy.IsOrchestratorModel(cur) {
		var orch *protocol.AgentModel
		orchCount := 0
		for _, cm := range catalog {
			if agy.IsOrchestratorModel(cm.GetId()) || strings.EqualFold(cm.GetName(), "Orchestrator") {
				orch = cm
				orchCount++
			}
		}
		if orchCount == 1 {
			return orch
		}
	}
	// Pass 2: multi-tier variant ID ("gemini-4-neon-high") or display name with
	// trailing effort suffix ("Gemini 4 Neon (High)").
	if base, tier, ok := stripEffortDash(cur); ok {
		for _, cm := range catalog {
			if len(cm.GetEfforts()) > 0 && strings.EqualFold(cm.GetId(), base) && containsFold(cm.GetEfforts(), tier) {
				return cm
			}
		}
	}
	if base, tier, ok := stripEffortParen(cur); ok {
		for _, cm := range catalog {
			if len(cm.GetEfforts()) > 0 && cm.GetName() != "" && strings.EqualFold(cm.GetName(), base) && containsFold(cm.GetEfforts(), tier) {
				return cm
			}
		}
		for _, cm := range catalog {
			if len(cm.GetEfforts()) > 0 && cm.GetName() != "" && strings.EqualFold(cm.GetName(), base) {
				return cm
			}
		}
	}
	return nil
}

// modelChipLabel formats the active model for the composer chip, stripping
// redundant multi-tier effort suffixes while preserving single-tier and
// non-effort parenthetical qualifiers.
func modelChipLabel(current, effort string, catalog []*protocol.AgentModel) string {
	cur := strings.TrimSpace(current)
	if cur == "" {
		return ""
	}
	if strings.HasPrefix(cur, "claude-") {
		return modelName(cur)
	}
	if cm := matchCatalogModel(cur, catalog); cm != nil {
		if cm.GetName() != "" {
			return cm.GetName()
		}
		return cm.GetId()
	}
	if effort != "" {
		if base, tier, ok := stripEffortParen(cur); ok && strings.EqualFold(tier, effort) {
			return base
		}
	}
	if !strings.ContainsAny(cur, "-._/ ") {
		return capitalized(cur)
	}
	return modelName(cur)
}

// modelMatches reports whether the active model name/ID matches a selectable
// option, using catalog metadata when available and supporting Claude aliases.
func modelMatches(current, option string, catalog []*protocol.AgentModel) bool {
	cur := strings.ToLower(strings.TrimSpace(current))
	opt := strings.ToLower(strings.TrimSpace(option))
	if cur == "" || opt == "" {
		return false
	}
	if cur == opt {
		return true
	}
	if cm := catalogModelByID(catalog, option); cm != nil {
		optName := strings.ToLower(strings.TrimSpace(cm.GetName()))
		if optName != "" && cur == optName {
			return true
		}
		if len(cm.GetEfforts()) > 0 {
			if base, _, ok := stripEffortDash(cur); ok && base == opt {
				return true
			}
			if base, _, ok := stripEffortParen(cur); ok && optName != "" && base == optName {
				return true
			}
		}
	}
	if base, _, ok := stripEffortDash(cur); ok && base == opt {
		return true
	}
	// Short alias matching (e.g. Claude's "opus"/"sonnet"/"haiku" against "claude-opus-5-5").
	if !strings.ContainsAny(opt, "-._/ ") {
		if slices.Contains(strings.FieldsFunc(cur, func(r rune) bool {
			return r == '-' || r == '_' || r == ' ' || r == '/'
		}), opt) {
			return true
		}
	}
	return false
}

// modelName is a model as people say it: claude-opus-5-5 is Opus 5.5, and
// claude-sonnet-4-5-20250929 Sonnet 4.5. Another agent's stays as it is.
func modelName(id string) string {
	rest, ok := strings.CutPrefix(id, "claude-")
	if !ok {
		return id
	}
	var name, version []string
	for part := range strings.SplitSeq(rest, "-") {
		switch {
		case part == "":
		case isDigits(part) && len(part) >= 8: // a date
		case isDigits(part):
			version = append(version, part)
		default:
			name = append(name, capitalized(part))
		}
	}
	if len(name) == 0 {
		return id
	}
	if len(version) == 0 {
		return strings.Join(name, " ")
	}
	return strings.Join(name, " ") + " " + strings.Join(version, ".")
}

func isDigits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsDigit(r) }) < 0
}

// capitalized is s with its first letter upper case.
func capitalized(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

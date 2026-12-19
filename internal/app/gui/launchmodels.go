package gui

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const launchModeNative = "native"

type launchModelState struct {
	picker  *modelPickerState
	catalog *ggui.StateValue[*launchModelCatalog]
}

type launchModelTarget struct{ nodeID, agent, mode, project string }

type launchModelCatalog struct {
	target  launchModelTarget
	loading bool
	models  []*protocol.AgentModel
	err     error
}

// launchAgentCaps captures the pre-launch override capabilities and configured
// defaults of a target agent on a node.
type launchAgentCaps struct {
	nodeID              string
	agent               string
	profile             string
	modelMode           string // ProtocolOMPRPC, ProtocolACP, launchModeNative, or ""
	supportsOverrides   bool
	supportsEffort      bool
	supportsYolo        bool
	defaultModel        string
	defaultEffort       string
	defaultOrchPlanner  string
	defaultOrchExecutor string
	defaultYolo         bool
}

func newLaunchModelState() launchModelState {
	return launchModelState{
		picker:  newModelPickerState(),
		catalog: ggui.State[*launchModelCatalog](nil),
	}
}

func (s launchModelState) reset() {
	signal.Set(s.picker.query, "")
	signal.Set(s.picker.open, false)
	signal.Set(s.catalog, nil)
}

func launchNodeFor(conn connState, nodes []*protocol.Node, nodeID string) (string, *protocol.Node, bool) {
	if !conn.OK {
		return "", nil, false
	}
	selfID := conn.Self.GetId()
	if nodeID == "" {
		nodeID = selfID
	}
	if nodeID == "" {
		return "", nil, false
	}
	node, ok := nodeIn(nodes, nodeID)
	if !ok && nodeID == selfID {
		node = conn.Self
	}
	if node == nil || (nodeID != selfID && (!reachable(node) || (linkDown(node) && node.GetVia() == ""))) {
		return "", nil, false
	}
	return nodeID, node, true
}

func launchAgentInfo(node *protocol.Node, agentName, profile string) (*protocol.AgentInfo, *protocol.AgentProfileInfo) {
	if node == nil || agentName == "" {
		return nil, nil
	}
	for _, info := range node.GetAgents() {
		if info.GetName() != agentName {
			continue
		}
		if profile != "" && !slices.Contains(info.GetProfiles(), profile) {
			return nil, nil
		}
		var profInfo *protocol.AgentProfileInfo
		if profile != "" {
			for _, pd := range info.GetProfileDetails() {
				if pd.GetName() == profile {
					profInfo = pd
					break
				}
			}
		}
		return info, profInfo
	}
	return nil, nil
}

func ompTargetProtocol(conn connState, nodes []*protocol.Node, nodeID, target string) string {
	agentName, profile := agentspec.SplitTarget(target)
	if agentName != "omp" {
		return ""
	}
	resolvedID, node, ok := launchNodeFor(conn, nodes, nodeID)
	if !ok {
		return ""
	}
	info, _ := launchAgentInfo(node, agentName, profile)
	if info == nil {
		return ""
	}
	if info.GetCaps()&protocol.CapOMPRPC != 0 && nodeSupportsRevision(conn, nodes, resolvedID, protocol.RevisionOMPRPC) {
		return agentspec.ProtocolOMPRPC
	}
	if info.GetCaps()&protocol.CapACP != 0 {
		return agentspec.ProtocolACP
	}
	return ""
}

func nativeDriverCaps(agentName string) (hasModel, hasEffort, hasYolo, hasCatalog bool) {
	entry, ok := registry.Lookup(agentName)
	if !ok || entry.Driver == nil {
		return false, false, false, false
	}
	if mf, ok := entry.Driver.(agent.ModelFlag); ok && mf.ModelArgs("x") != nil {
		hasModel = true
	}
	if ef, ok := entry.Driver.(agent.EffortFlag); ok && ef.EffortArgs("high") != nil {
		hasEffort = true
	}
	if _, ok := entry.Driver.(agent.YoloFlag); ok {
		hasYolo = true
	}
	if _, ok := entry.Driver.(agent.ModelCatalog); ok {
		hasCatalog = true
	} else if _, ok := entry.Driver.(agent.Models); ok {
		hasCatalog = true
	}
	return hasModel, hasEffort, hasYolo, hasCatalog
}

func launchCapsFor(conn connState, nodes []*protocol.Node, cfg *config.Config, nodeID, target string) launchAgentCaps {
	agentName, profile := agentspec.SplitTarget(target)
	if agentName == "" || agentName == "shell" {
		return launchAgentCaps{}
	}
	resolvedID, node, ok := launchNodeFor(conn, nodes, nodeID)
	if !ok {
		return launchAgentCaps{}
	}
	info, profInfo := launchAgentInfo(node, agentName, profile)
	if info == nil {
		return launchAgentCaps{}
	}
	supportsOverrides := nodeSupportsRevision(conn, nodes, resolvedID, protocol.RevisionTemplatesAndDecisions)
	caps := launchAgentCaps{
		nodeID:            resolvedID,
		agent:             agentName,
		profile:           profile,
		supportsOverrides: supportsOverrides,
	}
	if profInfo != nil {
		caps.defaultModel = cmp.Or(profInfo.GetModel(), info.GetModel())
		caps.defaultEffort = cmp.Or(profInfo.GetEffort(), info.GetEffort())
		caps.defaultOrchPlanner = cmp.Or(profInfo.GetOrchestratorPlanner(), info.GetOrchestratorPlanner())
		caps.defaultOrchExecutor = cmp.Or(profInfo.GetOrchestratorExecutor(), info.GetOrchestratorExecutor())
		caps.defaultYolo = profInfo.GetYolo()
	} else {
		caps.defaultYolo = info.GetYolo()
		caps.defaultModel = info.GetModel()
		caps.defaultEffort = info.GetEffort()
		caps.defaultOrchPlanner = info.GetOrchestratorPlanner()
		caps.defaultOrchExecutor = info.GetOrchestratorExecutor()
		if resolvedID == conn.Self.GetId() && cfg != nil {
			if a, ok := cfg.Agents[agentName]; ok {
				caps.defaultModel = cmp.Or(caps.defaultModel, a.Model)
				caps.defaultEffort = cmp.Or(caps.defaultEffort, a.Effort)
				caps.defaultOrchPlanner = cmp.Or(caps.defaultOrchPlanner, a.Agy.OrchestratorPlanner)
				caps.defaultOrchExecutor = cmp.Or(caps.defaultOrchExecutor, a.Agy.OrchestratorExecutor)
			}
		}
	}

	isACP := info.GetCaps()&protocol.CapACP != 0
	isOMPRPC := agentName == "omp" && info.GetCaps()&protocol.CapOMPRPC != 0 &&
		nodeSupportsRevision(conn, nodes, resolvedID, protocol.RevisionOMPRPC)
	driverModel, driverEffort, driverYolo, driverCatalog := nativeDriverCaps(agentName)

	switch {
	case isOMPRPC:
		caps.modelMode = agentspec.ProtocolOMPRPC
	case isACP:
		caps.modelMode = agentspec.ProtocolACP
	case supportsOverrides && (driverModel || driverCatalog):
		caps.modelMode = launchModeNative
	}

	if supportsOverrides {
		switch {
		case isOMPRPC:
			caps.supportsEffort = true
		case isACP:
			caps.supportsEffort = false
		default:
			caps.supportsEffort = driverEffort
		}
		caps.supportsYolo = driverYolo || isACP || caps.defaultYolo
	}
	return caps
}

func launchEffortChoices(models []*protocol.AgentModel, effectiveModel, agentName, mode string) []string {
	if agentName == "agy" && agy.IsOrchestratorModel(effectiveModel) {
		return nil
	}
	if effectiveModel != "" && len(models) > 0 {
		if cm := matchCatalogModel(effectiveModel, models); cm != nil {
			return slices.Clone(cm.GetEfforts())
		}
	}
	if mode == agentspec.ProtocolACP {
		return nil
	}
	var out []string
	for _, pass := range []bool{false, true} {
		for _, am := range models {
			if am.GetOverflow() != pass {
				continue
			}
			for _, e := range am.GetEfforts() {
				if e != "" && !slices.Contains(out, e) {
					out = append(out, e)
				}
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	if mode == agentspec.ProtocolOMPRPC {
		return nil
	}
	if entry, ok := registry.Lookup(agentName); ok && entry.Driver != nil {
		if known, ok := entry.Driver.(agent.Models); ok {
			return slices.Clone(known.Efforts())
		}
	}
	return nil
}

func launchCatalogModelsFor(selfID string, catalogs map[string][]*protocol.AgentModel, target launchModelTarget, catalog *launchModelCatalog) []*protocol.AgentModel {
	if catalog != nil && catalog.target == target {
		return catalog.models
	}
	if target.mode == launchModeNative && target.nodeID != "" && target.nodeID == selfID {
		agentName, _ := agentspec.SplitTarget(target.agent)
		if cached := catalogs[agentName]; len(cached) > 0 {
			return cached
		}
	}
	return nil
}

func launchModelPicker(m *model, id string, l *launchState, target ggui.Readable[launchModelTarget], caps ggui.Readable[launchAgentCaps], available ggui.Readable[bool]) ggui.Widget {
	state := l.Models
	customDraft := ggui.State("")
	load := func(refresh bool) {
		if !signal.Peek(available) {
			return
		}
		key := signal.Peek(target)
		if key == (launchModelTarget{}) {
			return
		}
		pending := &launchModelCatalog{target: key, loading: true}
		signal.Set(state.catalog, pending)
		agentName, profile := agentspec.SplitTarget(key.agent)
		req := &protocol.ListAgentModels{NodeId: m.remoteID(key.nodeID), Agent: agentName, Refresh: refresh}
		if key.mode == agentspec.ProtocolOMPRPC {
			req.Profile, req.Project = profile, key.project
		}
		if m.post == nil || m.link == nil {
			var fallback []*protocol.AgentModel
			if key.mode == launchModeNative {
				if cached := signal.Peek(m.settings.AgentCatalogs)[agentName]; len(cached) > 0 {
					fallback = cached
				} else if entry, ok := registry.Lookup(agentName); ok && entry.Driver != nil {
					if known, ok := entry.Driver.(agent.Models); ok {
						efforts := known.Efforts()
						for _, mid := range known.Models() {
							fallback = append(fallback, &protocol.AgentModel{Id: mid, Name: mid, Efforts: slices.Clone(efforts)})
						}
					}
				}
			}
			signal.Set(state.catalog, &launchModelCatalog{target: key, models: fallback})
			return
		}
		fetch(m, 55*time.Second, func(ctx context.Context, c *client.Client) (*protocol.AgentModels, error) {
			res, err := c.ListAgentModels(ctx, req)
			if key.mode == agentspec.ProtocolACP && !refresh && err == nil && len(res.GetModels()) == 0 {
				// The user opened the picker; a cache miss may now probe the agent.
				req.Refresh = true
				return c.ListAgentModels(ctx, req)
			}
			return res, err
		}, func(res *protocol.AgentModels, err error) {
			if m.sessions.peekLaunch(id) != l || signal.Peek(target) != key || signal.Peek(state.catalog) != pending {
				return
			}
			signal.Set(state.catalog, &launchModelCatalog{target: key, models: res.GetModels(), err: err})
		})
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		key := read.Get(target)
		catalog := signal.Peek(state.catalog)
		if key == (launchModelTarget{}) || (catalog != nil && catalog.target != key) {
			state.reset()
			if catalog != nil && catalog.target.mode == agentspec.ProtocolOMPRPC {
				f := signal.Peek(l.Form)
				f.Model, f.Effort = "", ""
				signal.Set(l.Form, f)
			}
			catalog = nil
		}
		if !read.Get(available) {
			signal.Set(state.picker.open, false)
			return nil
		}
		if catalog == nil {
			agentName, _ := agentspec.SplitTarget(key.agent)
			if key.mode == launchModeNative && key.nodeID == read.Get(m.sessions.Conn).Self.GetId() {
				if cached := read.Get(m.settings.AgentCatalogs)[agentName]; len(cached) > 0 {
					signal.Set(state.catalog, &launchModelCatalog{target: key, models: cached})
					return nil
				}
			}
			if read.Get(state.picker.open) {
				load(false)
			} else if key.mode == launchModeNative && m.post != nil && m.link != nil {
				_, _, _, hasCatalog := nativeDriverCaps(agentName)
				if hasCatalog {
					load(false)
				}
			}
		}
		return nil
	})
	current := l.Form.Field(func(f *newSession) *string { return &f.Model })
	return ggui.If(available, func() ggui.Widget {
		trigger := ggui.Reactive(func() ggui.Widget {
			model := signal.Get(current)
			c := signal.Get(caps)
			t := signal.Get(target)
			selfID := signal.Get(m.sessions.Conn).Self.GetId()
			models := launchCatalogModelsFor(selfID, signal.Get(m.settings.AgentCatalogs), t, signal.Get(state.catalog))
			display := model
			if display == "" {
				display = c.defaultModel
			}
			label := modelChipLabel(display, "", models)
			if label == "" {
				label = T("Model")
			}
			chip := launchOverrideChip(agentIcon(c.agent), label, model != "")
			if model != "" && model != label {
				return ui.Tooltip(chip, model)
			}
			if model == "" && c.defaultModel != "" {
				return ui.Tooltip(chip, Tf("Default model: %s", label))
			}
			return chip
		})
		body := ggui.Reactive(func() ggui.Widget {
			t := signal.Get(target)
			c := signal.Get(caps)
			catalog := signal.Get(state.catalog)
			if catalog == nil || catalog.loading || catalog.target != t {
				return widget.Box(widget.Row(ui.Spinner().Size(14), muted(widget.Text(T("Loading models…")).Size(13))).Gap(8).Align(widget.AlignCenter)).Pad(12)
			}
			choose := func(modelID string) {
				if !signal.Peek(available) || signal.Peek(target) != catalog.target || signal.Peek(state.catalog) != catalog {
					return
				}
				f := signal.Peek(l.Form)
				f.NodeID, f.Model = catalog.target.nodeID, modelID
				if effModel := cmp.Or(modelID, signal.Peek(caps).defaultModel); !agy.IsOrchestratorModel(effModel) {
					f.OrchestratorPlanner, f.OrchestratorExecutor = "", ""
				}
				if f.Effort != "" {
					effModel := cmp.Or(modelID, signal.Peek(caps).defaultModel)
					allowed := launchEffortChoices(catalog.models, effModel, signal.Peek(caps).agent, catalog.target.mode)
					if len(allowed) == 0 || !containsFold(allowed, f.Effort) {
						f.Effort = ""
					}
				}
				signal.Set(l.Form, f)
			}
			curModel := signal.Get(current)
			defaultLabel := T("Default")
			if c.defaultModel != "" {
				defaultLabel = Tf("Default (%s)", modelOptionLabel(c.defaultModel, catalog.models))
			}
			if len(catalog.models) > 0 {
				var list ggui.Widget
				if catalog.target.mode == agentspec.ProtocolOMPRPC {
					list = launchOMPRPCModelPickerList(state.picker, catalog.models, curModel, defaultLabel, choose)
				} else {
					list = launchModelPickerList(state.picker, catalog.models, curModel, defaultLabel, choose)
				}
				footer := widget.Box(widget.Row(
					muted(widget.Text(T("Applies to this session only")).Size(11.5)),
					widget.Spacer(),
					ui.Tooltip(ui.ButtonWith(icon("refresh-cw").Size(12).Color(skin.Muted), func(ggui.UI) { load(true) }).
						Ghost().Pad(3, 6).Radius(6).Name(T("Refresh models")), T("Refresh models")),
				).Gap(6).Align(widget.AlignCenter)).Pad(4, 10, 6, 10)
				return widget.Column(
					widget.AutoFocus(list),
					widget.EmptyBox().Height(1).Fill(skin.Surface3),
					footer,
				).Stretch()
			}
			if catalog.err != nil {
				return widget.Box(widget.Column(
					widget.Row(widget.Expanded(widget.Text(T("Could not load models")).Size(13)), ui.Button(T("Retry"), func(ggui.UI) { load(true) }).Outline()).Gap(8).Align(widget.AlignCenter),
					muted(widget.Text(nodeErr(catalog.err)).Size(12)),
				).Gap(6).Stretch()).Pad(12)
			}
			// Agent supports --model but has no catalog (e.g. opencode/pi): allow typing a model ID.
			if signal.Peek(customDraft) == "" && curModel != "" {
				signal.Set(customDraft, curModel)
			}
			apply := func() {
				val := strings.TrimSpace(signal.Peek(customDraft))
				choose(val)
				signal.Set(state.picker.open, false)
			}
			clearDefault := func() {
				signal.Set(customDraft, "")
				choose("")
				signal.Set(state.picker.open, false)
			}
			actions := []ggui.Widget{
				ui.Tooltip(ui.ButtonWith(icon("refresh-cw").Size(12).Color(skin.Muted), func(ggui.UI) { load(true) }).
					Ghost().Pad(4, 6).Radius(6).Name(T("Refresh models")), T("Refresh models")),
				widget.Spacer(),
			}
			if curModel != "" {
				actions = append(actions, ui.Button(T("Default"), func(ggui.UI) { clearDefault() }).Ghost().Pad(4, 8).Radius(6))
			}
			actions = append(actions, ui.Button(T("Apply"), func(ggui.UI) { apply() }).Outline().Pad(4, 10).Radius(6))
			return widget.Box(widget.Column(
				muted(widget.Text(T("Model ID")).Size(12)),
				widget.AutoFocus(ui.TextField(customDraft).Placeholder(defaultLabel).Name(T("Model ID")).OnSubmit(func(string) { apply() })),
				widget.Row(actions...).Gap(6).Align(widget.AlignCenter),
			).Gap(8).Stretch()).Pad(12)
		})
		pop := pickerPopover(trigger, state.picker, body, T("Model"))
		if signal.Get(target).mode == agentspec.ProtocolOMPRPC {
			pop.Width(480)
		}
		return pop
	})
}

func launchModelPickerList(state *modelPickerState, models []*protocol.AgentModel, current, defaultLabel string, choose func(string)) ggui.Widget {
	entries := make([]ui.CommandEntry, 0, len(models)+1)
	selectID := func(id string) func(ggui.UI) {
		return func(turn ggui.UI) {
			turn.Set(state.open, false)
			turn.Set(state.query, "")
			choose(id)
		}
	}
	entries = append(entries, ui.CommandItem(defaultLabel, selectID("")).Keywords("default").Checked(current == ""))
	// Primary models first, then overflow models.
	for _, pass := range []bool{false, true} {
		for _, model := range models {
			if model.GetOverflow() != pass {
				continue
			}
			id := model.GetId()
			if id == "" {
				continue
			}
			entries = append(entries, ui.CommandItem(cmp.Or(model.GetName(), id), selectID(id)).
				Keywords(id).Checked(id == current))
		}
	}
	return ui.Command(signal.Bind(signal.Getter(state.query), signal.Setter(state.query)), entries...).
		Borderless().Placeholder(T("Search models")).Name(T("Search models"))
}

func launchOMPRPCModelPickerList(state *modelPickerState, models []*protocol.AgentModel, current, defaultLabel string, choose func(string)) ggui.Widget {
	entries := make([]ui.CommandEntry, 0, len(models)+1)
	selectID := func(id string) func() {
		return func() {
			signal.Set(state.open, false)
			signal.Set(state.query, "")
			choose(id)
		}
	}
	entries = append(entries, ui.CommandItem(defaultLabel, signal.Action(selectID(""))).Keywords("default").Checked(current == ""))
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
		entries = append(entries, ui.CommandItem(label, signal.Action(selectID(id))).
			Group(T("Available models")).Keywords(id).Checked(id == current))
	}
	return ui.Command(state.query, entries...).Borderless().Placeholder(T("Search models")).Name(T("Search models"))
}

func launchOverrideChip(glyph, label string, active bool) ggui.Widget {
	iconCol := pick(active, skin.AccentBright, skin.Muted)
	textCol := pick(active, skin.Fg, skin.Muted)
	return widget.Box(widget.Row(
		icon(glyph).Size(15).Color(iconCol),
		widget.Text(label).Size(13).Color(textCol).NoWrap(),
		icon("chevron-down").Size(13).Color(skin.Muted),
	).Gap(5).Align(widget.AlignCenter)).Pad(4, 6)
}

func launchEffortPicker(m *model, l *launchState, target ggui.Readable[launchModelTarget], caps ggui.Readable[launchAgentCaps], comparing ggui.Readable[bool]) ggui.Widget {
	type effortView struct {
		efforts       []string
		current       string
		defaultEffort string
	}
	view := ggui.Derived(func(read ggui.Read) effortView {
		if read.Get(comparing) || read.Get(l.Starting) {
			return effortView{}
		}
		c := read.Get(caps)
		if !c.supportsEffort {
			return effortView{}
		}
		f := read.Get(l.Form)
		t := read.Get(target)
		selfID := read.Get(m.sessions.Conn).Self.GetId()
		models := launchCatalogModelsFor(selfID, read.Get(m.settings.AgentCatalogs), t, read.Get(l.Models.catalog))
		effectiveModel := cmp.Or(f.Model, c.defaultModel)
		efforts := launchEffortChoices(models, effectiveModel, c.agent, c.modelMode)
		if len(efforts) == 0 {
			return effortView{}
		}
		return effortView{
			efforts:       efforts,
			current:       f.Effort,
			defaultEffort: c.defaultEffort,
		}
	}).WithEqual(func(a, b effortView) bool {
		return a.current == b.current && a.defaultEffort == b.defaultEffort && slices.Equal(a.efforts, b.efforts)
	})
	open := ggui.State(false)
	available := ggui.Map(view, func(v effortView) bool { return len(v.efforts) > 0 })
	effortCount := ggui.Map(view, func(v effortView) int { return len(v.efforts) })
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if !read.Get(available) {
			signal.Set(open, false)
		}
		return nil
	})

	return ggui.If(available, func() ggui.Widget {
		trigger := ggui.Reactive(func() ggui.Widget {
			v := signal.Get(view)
			display := cmp.Or(v.current, v.defaultEffort)
			label := effortLabel(display)
			if label == "" {
				label = T("Effort")
			}
			chip := launchOverrideChip("brain", label, v.current != "")
			if v.current != "" {
				return ui.Tooltip(chip, Tf("%s effort", effortLabel(v.current)))
			}
			if v.defaultEffort != "" {
				return ui.Tooltip(chip, Tf("Default effort: %s", effortLabel(v.defaultEffort)))
			}
			return chip
		})
		body := ggui.Reactive(func() ggui.Widget {
			v := signal.Get(view)
			if len(v.efforts) == 0 {
				return widget.EmptyBox()
			}
			display := cmp.Or(v.current, v.defaultEffort)
			initialIdx := effortIndex(display, v.efforts)
			sliderVal := ggui.State(float64(initialIdx))
			activeIdx := ggui.Map(sliderVal, func(val float64) int {
				return clampEffortIndex(int(math.Round(val)), len(v.efforts))
			})
			setEffort := func(val string) {
				signal.Update(l.Form, func(f newSession) newSession {
					f.Effort = val
					return f
				})
			}
			commit := func(idx int) {
				idx = clampEffortIndex(idx, len(v.efforts))
				signal.Set(sliderVal, float64(idx))
				setEffort(v.efforts[idx])
			}

			header := widget.Row(
				widget.Shrinkable(ui.OverflowTooltip(widget.Text(T("Reasoning effort")).Size(12.5).Weight(ggui.WeightMedium).Color(skin.Muted).NoWrap().Ellipsis())),
				widget.Spacer(),
				ggui.View(activeIdx, func(idx int) ggui.Widget {
					if v.current == "" && idx == initialIdx {
						if v.defaultEffort != "" {
							return widget.Text(Tf("Default (%s)", effortLabel(v.defaultEffort))).Size(12).Color(skin.Muted).NoWrap()
						}
						return widget.Text(T("Default")).Size(12).Color(skin.Muted).NoWrap()
					}
					return widget.Text(effortLabel(v.efforts[idx])).Size(12.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright).NoWrap()
				}),
			).Align(widget.AlignCenter)

			slider := uitheme.Override(func(t *uitheme.Tokens) {
				t.Muted = skin.Surface3.In(uitheme.New(*t))
			}, ui.Slider(sliderVal, 0, float64(max(len(v.efforts)-1, 0))).
				Step(1).LargeStep(1).
				Name(T("Reasoning effort")).
				Disabled(len(v.efforts) <= 1).
				OnCommit(func(val float64) {
					commit(int(math.Round(val)))
				}))

			ticks := ggui.View(activeIdx, func(idx int) ggui.Widget {
				cols := make([]ggui.Widget, 0, max(len(v.efforts)*2-1, 1))
				for i, to := range v.efforts {
					if i > 0 {
						cols = append(cols, widget.Spacer())
					}
					lbl := effortLabel(to)
					txt := widget.Text(lbl).Size(11).NoWrap()
					if i == idx && (v.current != "" || v.defaultEffort != "") {
						txt = txt.Weight(ggui.WeightSemibold).Color(skin.Fg)
					} else {
						txt = txt.Color(skin.Muted)
					}
					stop := i
					cols = append(cols, ui.ButtonWith(txt, func(ggui.UI) { commit(stop) }).
						Ghost().Pad(2, 3).Radius(6).Name(lbl))
				}
				return widget.Row(cols...).Align(widget.AlignCenter)
			})

			footerItems := []ggui.Widget{
				widget.Expanded(ui.OverflowTooltip(widget.Text(T("Applies to this session only")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis())),
			}
			if v.current != "" {
				footerItems = append(footerItems, ui.Button(T("Default"), func(ggui.UI) { setEffort("") }).Ghost().Pad(2, 6).Radius(6))
			}
			return widget.Column(
				header,
				widget.Column(slider, ticks).Gap(4).Stretch(),
				widget.EmptyBox().Height(1).Fill(skin.Surface3),
				widget.Row(footerItems...).Gap(6).Align(widget.AlignCenter),
			).Gap(10).Stretch()
		})

		popWidth := float64(min(max(264, signal.Get(effortCount)*52), 360))
		pop := ui.PopoverWith(trigger, body).
			Key(open).
			Width(popWidth).Pad(12).
			Side(widget.PopupTop).
			Align(widget.PopupStart).
			Name(T("Effort")).
			BindOpen(signal.Bind(signal.Getter(open), signal.Setter(open)))
		pop.Trigger().Ghost().Pad(0).Radius(8)
		return pop
	})
}

// launchOrchestratorPicker appears in the New Session launch bar in place of
// the standalone Effort chip whenever agy's active or default model is
// Orchestrator, allowing per-session Planner and Executor model+effort picks.
func launchOrchestratorPicker(m *model, l *launchState, target ggui.Readable[launchModelTarget], caps ggui.Readable[launchAgentCaps], comparing ggui.Readable[bool]) ggui.Widget {
	type orchView struct {
		visible        bool
		curPlanner     string
		curExecutor    string
		defaultPlanner string
		defaultExec    string
		models         []*protocol.AgentModel
	}
	view := ggui.Derived(func(read ggui.Read) orchView {
		if read.Get(comparing) || read.Get(l.Starting) {
			return orchView{}
		}
		c := read.Get(caps)
		if !c.supportsOverrides || c.agent != "agy" || c.modelMode != launchModeNative {
			return orchView{}
		}
		f := read.Get(l.Form)
		effectiveModel := cmp.Or(f.Model, c.defaultModel)
		if !agy.IsOrchestratorModel(effectiveModel) {
			return orchView{}
		}
		t := read.Get(target)
		selfID := read.Get(m.sessions.Conn).Self.GetId()
		models := launchCatalogModelsFor(selfID, read.Get(m.settings.AgentCatalogs), t, read.Get(l.Models.catalog))
		return orchView{
			visible:        true,
			curPlanner:     f.OrchestratorPlanner,
			curExecutor:    f.OrchestratorExecutor,
			defaultPlanner: c.defaultOrchPlanner,
			defaultExec:    c.defaultOrchExecutor,
			models:         models,
		}
	}).WithEqual(func(a, b orchView) bool {
		return a.visible == b.visible &&
			a.curPlanner == b.curPlanner && a.curExecutor == b.curExecutor &&
			a.defaultPlanner == b.defaultPlanner && a.defaultExec == b.defaultExec &&
			slices.EqualFunc(a.models, b.models, func(x, y *protocol.AgentModel) bool {
				return x.GetId() == y.GetId() && x.GetName() == y.GetName() && slices.Equal(x.GetEfforts(), y.GetEfforts())
			})
	})
	open := ggui.State(false)
	available := ggui.Map(view, func(v orchView) bool { return v.visible })
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if !read.Get(available) {
			signal.Set(open, false)
		}
		return nil
	})
	return ggui.If(available, func() ggui.Widget {
		return ggui.View(view, func(v orchView) ggui.Widget {
			if !v.visible {
				return widget.EmptyBox()
			}
			effPlanner := cmp.Or(v.curPlanner, v.defaultPlanner)
			effExecutor := cmp.Or(v.curExecutor, v.defaultExec)
			active := v.curPlanner != "" || v.curExecutor != ""
			chip := launchOverrideChip("git-fork", orchestratorChipSummary(effPlanner, effExecutor, v.models), active)
			trigger := ui.Tooltip(chip, orchestratorRoleTooltip(effPlanner, effExecutor, v.models))
			return orchestratorRolesPopover(
				trigger,
				open,
				v.models,
				v.curPlanner, v.curExecutor, v.defaultPlanner, v.defaultExec,
				true,
				func(planner, executor string) {
					signal.Update(l.Form, func(f newSession) newSession {
						f.OrchestratorPlanner = planner
						f.OrchestratorExecutor = executor
						return f
					})
				},
				func() {
					signal.Update(l.Form, func(f newSession) newSession {
						f.OrchestratorPlanner = ""
						f.OrchestratorExecutor = ""
						return f
					})
				},
			)
		})
	})
}

func launchYoloToggle(l *launchState, caps ggui.Readable[launchAgentCaps], comparing ggui.Readable[bool]) ggui.Widget {
	type yoloView struct {
		visible     bool
		active      bool
		defaultYolo bool
	}
	view := ggui.Derived(func(read ggui.Read) yoloView {
		if read.Get(comparing) || read.Get(l.Starting) {
			return yoloView{}
		}
		c := read.Get(caps)
		if !c.supportsYolo {
			return yoloView{}
		}
		f := read.Get(l.Form)
		active := c.defaultYolo
		if f.Yolo != nil {
			active = *f.Yolo
		}
		return yoloView{visible: true, active: active, defaultYolo: c.defaultYolo}
	}).WithEqual(func(a, b yoloView) bool { return a == b })

	return ggui.View(view, func(v yoloView) ggui.Widget {
		if !v.visible {
			return widget.EmptyBox()
		}
		glyph := pick(v.active, "shield-off", "shield")
		iconCol := pick(v.active, skin.DotWaiting, skin.Muted)
		textCol := pick(v.active, skin.Fg, skin.Muted)
		tip := T("Skip permission prompts for this session (YOLO).")
		if v.active {
			tip = T("Skip permission prompts is enabled (YOLO). Click to require confirmations.")
		}
		return ui.Tooltip(ui.ButtonWith(
			widget.Row(
				icon(glyph).Size(14).Color(iconCol),
				widget.Text(T("YOLO")).Size(12.5).Color(textCol).NoWrap(),
			).Gap(5).Align(widget.AlignCenter),
			func(turn ggui.UI) {
				next := !v.active
				turn.Update(l.Form, func(f newSession) newSession {
					if next == v.defaultYolo {
						f.Yolo = nil
					} else {
						val := next
						f.Yolo = &val
					}
					return f
				})
			},
		).Ghost().Pad(4, 8).Radius(8).Name(T("Skip permissions (YOLO)")), tip)
	})
}

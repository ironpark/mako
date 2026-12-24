package gui

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var (
	fallbackPlannerModels = []*protocol.AgentModel{
		{Id: "gemini-4-neon", Name: "Gemini Neon", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "gemini-4-carbon", Name: "Gemini Carbon", Efforts: []string{"low", "medium", "high"}},
		{Id: "claude-opus-5-5", Name: "Claude Opus 5.5", Efforts: []string{"low", "medium", "high"}},
	}
	fallbackExecutorModels = []*protocol.AgentModel{
		{Id: "gemini-4-hydrogen", Name: "Gemini Hydrogen", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "gemini-helium", Name: "Gemini Helium", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "gemini-4-neon", Name: "Gemini Neon", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", Efforts: []string{"low", "medium", "high"}},
	}
)

// orchestratorCatalogID returns the catalog ID to pass to agy for Orchestrator
// mode, falling back to "gemini-pro-orchestrator-neon" when the catalog has
// not loaded yet.
func orchestratorCatalogID(catalog []*protocol.AgentModel) string {
	for _, cm := range catalog {
		if agy.IsOrchestratorModel(cm.GetId()) {
			return cm.GetId()
		}
	}
	return "gemini-pro-orchestrator-neon"
}

// orchestratorCandidates returns eligible models for the Orchestrator Planner
// (isPlanner=true) or Executor (isPlanner=false) role from catalog, preserving
// catalog order and falling back to agy's known defaults when catalog is empty.
func orchestratorCandidates(catalog []*protocol.AgentModel, isPlanner bool) []*protocol.AgentModel {
	if len(catalog) > 0 {
		var out []*protocol.AgentModel
		for _, cm := range catalog {
			id := cm.GetId()
			if isPlanner && agy.IsEligibleOrchestratorPlanner(id) {
				out = append(out, cm)
			} else if !isPlanner && agy.IsEligibleOrchestratorExecutor(id) {
				out = append(out, cm)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if isPlanner {
		return fallbackPlannerModels
	}
	return fallbackExecutorModels
}

// normalizeAgyModelKey strips optional generation numerals ("Gemini 4 Neon" ->
// "gemini neon") so settings.json labels match agy models display names.
func normalizeAgyModelKey(s string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(s)))
	out := make([]string, 0, len(fields))
	for i, f := range fields {
		if i == 1 && len(f) == 1 && f[0] >= '0' && f[0] <= '9' && fields[0] == "gemini" {
			continue
		}
		out = append(out, f)
	}
	return strings.Join(out, " ")
}

func matchOrchestratorCatalogModel(spec string, candidates []*protocol.AgentModel) *protocol.AgentModel {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return nil
	}
	base := raw
	if b, _, ok := stripEffortParen(raw); ok {
		base = b
	} else if b, _, ok := stripEffortDash(raw); ok {
		base = b
	}
	if cm := matchCatalogModel(raw, candidates); cm != nil {
		return cm
	}
	if cm := matchCatalogModel(base, candidates); cm != nil {
		return cm
	}
	normBase := normalizeAgyModelKey(base)
	for _, cm := range candidates {
		if normalizeAgyModelKey(cm.GetName()) == normBase || strings.EqualFold(cm.GetId(), base) {
			return cm
		}
	}
	return nil
}

// splitOrchestratorRoleSpec splits an agy orchestrator role value (variant ID
// like "gemini-4-carbon-medium" or display label like "Gemini 4 Carbon (Medium)")
// into its catalog base model ID and effort tier.
func splitOrchestratorRoleSpec(spec string, candidates []*protocol.AgentModel) (baseID, effort string) {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return "", ""
	}
	if _, tier, ok := stripEffortParen(raw); ok {
		effort = tier
	} else if _, tier, ok := stripEffortDash(raw); ok {
		effort = tier
	}
	if cm := matchOrchestratorCatalogModel(raw, candidates); cm != nil {
		baseID = cm.GetId()
		if effort != "" && len(cm.GetEfforts()) > 0 && !containsFold(cm.GetEfforts(), effort) {
			effort = ""
		}
		return baseID, effort
	}
	if b, _, ok := stripEffortDash(raw); ok {
		return b, effort
	}
	if b, _, ok := stripEffortParen(raw); ok {
		return b, effort
	}
	return raw, effort
}

func defaultOrchestratorEffort(efforts []string) string {
	if len(efforts) == 0 {
		return ""
	}
	if containsFold(efforts, "high") {
		return "high"
	}
	return efforts[len(efforts)-1]
}

// joinOrchestratorRoleSpec formats a catalog base model ID and effort tier
// into agy's canonical variant ID (e.g. "gemini-4-carbon-medium").
func joinOrchestratorRoleSpec(baseID, effort string, candidates []*protocol.AgentModel) string {
	baseID = strings.TrimSpace(baseID)
	if baseID == "" {
		return ""
	}
	cm := matchOrchestratorCatalogModel(baseID, candidates)
	if cm == nil {
		if effort != "" {
			return baseID + "-" + strings.ToLower(strings.TrimSpace(effort))
		}
		return baseID
	}
	efforts := cm.GetEfforts()
	if len(efforts) == 0 {
		return cm.GetId()
	}
	tier := strings.ToLower(strings.TrimSpace(effort))
	if tier == "" || !containsFold(efforts, tier) {
		tier = defaultOrchestratorEffort(efforts)
	}
	return cm.GetId() + "-" + tier
}

func orchestratorRoleDisplayName(spec string, catalog []*protocol.AgentModel, isPlanner bool) string {
	if strings.TrimSpace(spec) == "" {
		return T("Default")
	}
	cands := orchestratorCandidates(catalog, isPlanner)
	baseID, effort := splitOrchestratorRoleSpec(spec, cands)
	name := baseID
	if cm := matchOrchestratorCatalogModel(baseID, cands); cm != nil {
		name = cmp.Or(cm.GetName(), cm.GetId())
	} else if cm := matchOrchestratorCatalogModel(baseID, catalog); cm != nil {
		name = cmp.Or(cm.GetName(), cm.GetId())
	}
	if effort != "" {
		return fmt.Sprintf("%s (%s)", name, effortLabel(effort))
	}
	return name
}

func orchestratorRoleShortName(spec string, catalog []*protocol.AgentModel, isPlanner bool) string {
	if strings.TrimSpace(spec) == "" {
		return ""
	}
	cands := orchestratorCandidates(catalog, isPlanner)
	baseID, _ := splitOrchestratorRoleSpec(spec, cands)
	name := baseID
	if cm := matchOrchestratorCatalogModel(baseID, cands); cm != nil {
		name = cmp.Or(cm.GetName(), cm.GetId())
	} else if cm := matchOrchestratorCatalogModel(baseID, catalog); cm != nil {
		name = cmp.Or(cm.GetName(), cm.GetId())
	}
	name = strings.TrimPrefix(name, "Gemini 4 ")
	name = strings.TrimPrefix(name, "Gemini ")
	name = strings.TrimPrefix(name, "Claude ")
	return strings.TrimSpace(name)
}

func orchestratorChipSummary(planner, executor string, catalog []*protocol.AgentModel) string {
	p := orchestratorRoleShortName(planner, catalog, true)
	e := orchestratorRoleShortName(executor, catalog, false)
	switch {
	case p != "" && e != "":
		return p + " · " + e
	case p != "":
		return p + " · " + T("Executor")
	case e != "":
		return T("Planner") + " · " + e
	default:
		return T("Planner") + " · " + T("Executor")
	}
}

func orchestratorRoleTooltip(planner, executor string, catalog []*protocol.AgentModel) string {
	return Tf("Planner: %s · Executor: %s",
		orchestratorRoleDisplayName(planner, catalog, true),
		orchestratorRoleDisplayName(executor, catalog, false),
	)
}

func defaultRoleModelFor(candidates []*protocol.AgentModel, isPlanner bool) *protocol.AgentModel {
	if len(candidates) == 0 {
		return nil
	}
	prefer := "hydrogen"
	if isPlanner {
		prefer = "neon"
	}
	for _, cm := range candidates {
		if strings.Contains(strings.ToLower(cm.GetId()), prefer) {
			return cm
		}
	}
	return candidates[0]
}

// orchestratorRolesPopover renders the shared Planner + Executor interactive
// popover used by both the New Session launch bar and the Chat composer bar.
func orchestratorRolesPopover(
	trigger ggui.Widget,
	open *ggui.StateValue[bool],
	catalog []*protocol.AgentModel,
	curPlanner, curExecutor, defPlanner, defExecutor string,
	allowReset bool,
	onChange func(planner, executor string),
	onReset func(),
) ggui.Widget {
	effPlanner := cmp.Or(strings.TrimSpace(curPlanner), strings.TrimSpace(defPlanner))
	effExecutor := cmp.Or(strings.TrimSpace(curExecutor), strings.TrimSpace(defExecutor))

	plannerCands := orchestratorCandidates(catalog, true)
	executorCands := orchestratorCandidates(catalog, false)

	resolveRole := func(spec string, cands []*protocol.AgentModel, isPlanner bool) (int, string, []string) {
		baseID, effort := splitOrchestratorRoleSpec(spec, cands)
		idx := -1
		for i, cm := range cands {
			if strings.EqualFold(cm.GetId(), baseID) {
				idx = i
				break
			}
		}
		if idx < 0 {
			def := defaultRoleModelFor(cands, isPlanner)
			for i, cm := range cands {
				if def != nil && cm.GetId() == def.GetId() {
					idx = i
					break
				}
			}
			if idx < 0 {
				idx = 0
			}
		}
		if idx >= len(cands) {
			return 0, effort, nil
		}
		efforts := cands[idx].GetEfforts()
		if effort == "" || !containsFold(efforts, effort) {
			effort = defaultOrchestratorEffort(efforts)
		}
		return idx, effort, efforts
	}

	pIdx, pEffort, pEfforts := resolveRole(effPlanner, plannerCands, true)
	eIdx, eEffort, eEfforts := resolveRole(effExecutor, executorCands, false)

	resolvedPlannerSpec := func(idx int, effort string) string {
		if idx < 0 || idx >= len(plannerCands) {
			return effPlanner
		}
		return joinOrchestratorRoleSpec(plannerCands[idx].GetId(), effort, plannerCands)
	}
	resolvedExecutorSpec := func(idx int, effort string) string {
		if idx < 0 || idx >= len(executorCands) {
			return effExecutor
		}
		return joinOrchestratorRoleSpec(executorCands[idx].GetId(), effort, executorCands)
	}

	roleSection := func(roleTitle, roleName string, cands []*protocol.AgentModel, idx int, effort string, efforts []string, setRole func(nextIdx int, nextEffort string)) ggui.Widget {
		if len(cands) == 0 {
			return widget.EmptyBox()
		}
		cm := cands[idx]
		modelName := cmp.Or(cm.GetName(), cm.GetId())
		step := func(delta int) {
			nextIdx := (idx + delta + len(cands)) % len(cands)
			nextEfforts := cands[nextIdx].GetEfforts()
			nextEffort := effort
			if !containsFold(nextEfforts, nextEffort) {
				nextEffort = defaultOrchestratorEffort(nextEfforts)
			}
			setRole(nextIdx, nextEffort)
		}
		canCycle := len(cands) > 1
		prevBtn := ui.ButtonWith(icon("chevron-left").Size(13).Color(skin.Muted), func(ggui.UI) { step(-1) }).
			Ghost().Pad(2, 4).Radius(5).Disabled(!canCycle).Name(Tf("Previous %s model", roleName))
		nextBtn := ui.ButtonWith(icon("chevron-right").Size(13).Color(skin.Muted), func(ggui.UI) { step(1) }).
			Ghost().Pad(2, 4).Radius(5).Disabled(!canCycle).Name(Tf("Next %s model", roleName))

		modelRow := widget.Row(
			widget.Text(roleTitle).Size(12.5).Weight(ggui.WeightSemibold).Color(skin.Fg).NoWrap(),
			widget.Spacer(),
			widget.Row(
				prevBtn,
				widget.Text(modelName).Size(12.5).Weight(ggui.WeightMedium).Color(skin.AccentBright).NoWrap(),
				nextBtn,
				widget.Text(fmt.Sprintf("%d/%d", idx+1, len(cands))).Size(11).Color(skin.ExtraMuted).NoWrap(),
			).Gap(4).Align(widget.AlignCenter),
		).Gap(8).Align(widget.AlignCenter)

		if len(efforts) == 0 {
			return modelRow
		}
		initialEffortIdx := effortIndex(effort, efforts)
		sliderVal := ggui.State(float64(initialEffortIdx))
		activeIdx := ggui.Map(sliderVal, func(v float64) int {
			return clampEffortIndex(int(math.Round(v)), len(efforts))
		})
		commitEffort := func(ei int) {
			ei = clampEffortIndex(ei, len(efforts))
			signal.Set(sliderVal, float64(ei))
			setRole(idx, efforts[ei])
		}
		effortHeader := widget.Row(
			widget.Text(T("Effort")).Size(11.5).Color(skin.Muted).NoWrap(),
			widget.Spacer(),
			ggui.View(activeIdx, func(ei int) ggui.Widget {
				return widget.Text(effortLabel(efforts[ei])).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright).NoWrap()
			}),
		).Align(widget.AlignCenter)

		slider := uitheme.Override(func(t *uitheme.Tokens) {
			t.Muted = skin.Surface3.In(uitheme.New(*t))
		}, ui.Slider(sliderVal, 0, float64(max(len(efforts)-1, 0))).
			Step(1).LargeStep(1).
			Name(Tf("%s effort", roleName)).
			Disabled(len(efforts) <= 1).
			OnCommit(func(v float64) {
				commitEffort(int(math.Round(v)))
			}))

		ticks := ggui.View(activeIdx, func(ei int) ggui.Widget {
			cols := make([]ggui.Widget, 0, max(len(efforts)*2-1, 1))
			for i, tier := range efforts {
				if i > 0 {
					cols = append(cols, widget.Spacer())
				}
				label := effortLabel(tier)
				txt := widget.Text(label).Size(11).NoWrap()
				if i == ei {
					txt = txt.Weight(ggui.WeightSemibold).Color(skin.Fg)
				} else {
					txt = txt.Color(skin.Muted)
				}
				stop := i
				cols = append(cols, ui.ButtonWith(txt, func(ggui.UI) { commitEffort(stop) }).
					Ghost().Pad(2, 3).Radius(6).Name(Tf("%s %s", roleName, label)))
			}
			return widget.Row(cols...).Align(widget.AlignCenter)
		})

		return widget.Column(
			modelRow,
			widget.Column(effortHeader, slider, ticks).Gap(4).Stretch(),
		).Gap(6).Stretch()
	}

	headerItems := []ggui.Widget{
		widget.Text(T("Orchestrator")).Size(13).Weight(ggui.WeightSemibold).Color(skin.Fg).NoWrap(),
		widget.Spacer(),
	}
	if allowReset && onReset != nil && (strings.TrimSpace(curPlanner) != "" || strings.TrimSpace(curExecutor) != "") {
		headerItems = append(headerItems, ui.Button(T("Reset"), func(ggui.UI) { onReset() }).
			Ghost().Pad(2, 6).Radius(5).Name(T("Reset orchestrator roles")))
	}

	plannerBlock := roleSection(T("Planner"), "Planner", plannerCands, pIdx, pEffort, pEfforts, func(nextIdx int, nextEffort string) {
		pSpec := resolvedPlannerSpec(nextIdx, nextEffort)
		eSpec := resolvedExecutorSpec(eIdx, eEffort)
		onChange(pSpec, eSpec)
	})
	executorBlock := roleSection(T("Executor"), "Executor", executorCands, eIdx, eEffort, eEfforts, func(nextIdx int, nextEffort string) {
		pSpec := resolvedPlannerSpec(pIdx, pEffort)
		eSpec := resolvedExecutorSpec(nextIdx, nextEffort)
		onChange(pSpec, eSpec)
	})

	body := widget.Column(
		widget.Column(
			widget.Row(headerItems...).Gap(8).Align(widget.AlignCenter),
			muted(widget.Text(T("Planner plans and reviews; Executor carries out edits and tests.")).Size(11.5)),
		).Gap(2).Stretch(),
		widget.EmptyBox().Height(1).Fill(skin.Surface3),
		plannerBlock,
		widget.EmptyBox().Height(1).Fill(skin.Surface3),
		executorBlock,
	).Gap(10).Stretch()

	pop := ui.PopoverWith(trigger, body).
		Width(340).Pad(12).
		Side(widget.PopupTop).
		Align(widget.PopupStart).
		Name(T("Orchestrator roles"))
	if open != nil {
		pop = pop.Key(open).BindOpen(signal.Bind(signal.Getter(open), signal.Setter(open)))
	}
	pop.Trigger().Ghost().Pad(0)
	return pop
}

// agyOrchestratorSettingsSection renders the Planner + Executor model & effort
// selectors in Settings ▸ Agents whenever an agy agent or profile uses
// Orchestrator.
func agyOrchestratorSettingsSection(m *model, rowDraft agentDraft, target string, catalog []*protocol.AgentModel) ggui.Widget {
	roleRow := func(label, roleName string, isPlanner bool, getSpec func(agentDraft) string, setSpec func(*agentDraft, string)) ggui.Widget {
		cands := orchestratorCandidates(catalog, isPlanner)
		row := m.agentRow(rowDraft.ID)
		curSpec := getSpec(row)
		curBase, curEffort := splitOrchestratorRoleSpec(curSpec, cands)

		modelOpts := []string{""}
		modelLabels := map[string]string{}
		for _, cm := range cands {
			id := cm.GetId()
			if id == "" || slices.Contains(modelOpts, id) {
				continue
			}
			modelOpts = append(modelOpts, id)
			modelLabels[id] = cmp.Or(cm.GetName(), id)
		}
		if curBase != "" && !slices.Contains(modelOpts, curBase) {
			modelOpts = append(modelOpts, curBase)
			modelLabels[curBase] = curBase
		}

		modelBind := ggui.Bind(func(read ggui.Read) string {
			b, _ := splitOrchestratorRoleSpec(getSpec(m.agentRow(rowDraft.ID)), cands)
			return b
		}, func(turn ggui.UI, nextBase string) {
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != rowDraft.ID {
					continue
				}
				if nextBase == "" {
					setSpec(&rows[i], "")
				} else {
					_, prevEffort := splitOrchestratorRoleSpec(getSpec(rows[i]), cands)
					setSpec(&rows[i], joinOrchestratorRoleSpec(nextBase, prevEffort, cands))
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		modelSel := ui.Select(modelBind).Options(modelOpts).Format(func(s string) string {
			if s == "" {
				return m.unsetLabel(rowDraft.ID, T("The agent's default"), func(a agentDraft) string {
					base, _ := splitOrchestratorRoleSpec(getSpec(a), cands)
					return cmp.Or(modelLabels[base], base)
				})
			}
			return cmp.Or(modelLabels[s], s)
		}).Name(Tf("%s orchestrator %s model", target, roleName))

		var efforts []string
		if cm := matchOrchestratorCatalogModel(curBase, cands); cm != nil {
			efforts = cm.GetEfforts()
		}
		effortOpts := []string{""}
		if len(efforts) > 0 {
			effortOpts = append(effortOpts, efforts...)
		}
		if curEffort != "" && !slices.Contains(effortOpts, curEffort) {
			effortOpts = append(effortOpts, curEffort)
		}
		effortBind := ggui.Bind(func(read ggui.Read) string {
			_, e := splitOrchestratorRoleSpec(getSpec(m.agentRow(rowDraft.ID)), cands)
			return e
		}, func(turn ggui.UI, nextEffort string) {
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != rowDraft.ID {
					continue
				}
				base, _ := splitOrchestratorRoleSpec(getSpec(rows[i]), cands)
				if base == "" {
					break
				}
				if nextEffort == "" {
					setSpec(&rows[i], joinOrchestratorRoleSpec(base, "", cands))
				} else {
					setSpec(&rows[i], joinOrchestratorRoleSpec(base, nextEffort, cands))
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		effortSel := ui.Select(effortBind).Options(effortOpts).Format(func(s string) string {
			if s == "" {
				return T("Default")
			}
			return effortLabel(s)
		}).Disabled(curBase == "" || len(efforts) == 0).Name(Tf("%s orchestrator %s effort", target, roleName))

		return widget.Row(
			widget.Box(widget.Text(label).Size(12).Weight(ggui.WeightMedium).Color(skin.Muted).NoWrap()).Width(72),
			widget.Expanded(modelSel),
			widget.Box(effortSel).Width(124),
		).Gap(8).Align(widget.AlignCenter)
	}

	return widget.Box(widget.Column(
		hintedLabel(T("Orchestrator"), T("Orchestrator pairs a Planner model (planning and review) with an Executor model (edits, builds, and tests).")),
		roleRow(T("Planner"), "planner", true,
			func(d agentDraft) string { return d.AgyOrchestratorPlanner },
			func(d *agentDraft, v string) { d.AgyOrchestratorPlanner = v },
		),
		roleRow(T("Executor"), "executor", false,
			func(d agentDraft) string { return d.AgyOrchestratorExecutor },
			func(d *agentDraft, v string) { d.AgyOrchestratorExecutor = v },
		),
	).Gap(8).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

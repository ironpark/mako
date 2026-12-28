package gui

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// modelEffortPermissionRow is the rows of the model, the effort and the
// permission mode, YOLO among them, that the sessions start with.
func modelEffortPermissionRow(m *model, rowDraft agentDraft, target string, mono ggui.TextStyle, isProfile bool) ggui.Widget {
	entry, _ := registry.Lookup(rowDraft.Agent)
	driver := nativeDriverCaps(entry.Driver)
	var permModes []string
	if lc, ok := entry.Driver.(agent.LaunchConfigurer); ok {
		permModes = lc.LaunchCapabilities().PermissionModes
	}
	hasCatalog := driver.dynamicCatalog

	field := func(ctrl ggui.Widget) ggui.Widget { return widget.Box(ctrl).Width(fieldWidth) }
	return ggui.Reactive(func() ggui.Widget {
		isACP := m.isDraftACP(rowDraft.Agent)
		hasModel := driver.model || isACP
		hasEffort := driver.effort || isACP
		hasYolo := driver.yolo || isACP
		hasPerm := len(permModes) > 0 || hasYolo
		if !hasModel && !hasEffort && !hasPerm {
			return nil
		}
		catalog := signal.Get(m.settings.AgentCatalogs)[rowDraft.Agent]
		loading := signal.Get(m.settings.AgentCatalogLoading)[rowDraft.Agent]
		draftRows := signal.Get(m.settings.AgentDraft)
		draft := m.agentRow(rowDraft.ID)
		if draft.ID == 0 {
			return nil
		}
		var savedAgents map[string]agentspec.Agent
		if m.cfg != nil {
			savedAgents = m.cfg.Agents
		}
		draftRepointed := isACP && draftACPCatalogIdentityChanged(rowDraft.Agent, draftRows, savedAgents)
		models := catalog
		if draftRepointed {
			models = nil
		}
		if len(models) == 0 && !isACP {
			if known, ok := entry.Driver.(agent.Models); ok {
				efforts := known.Efforts()
				for _, id := range known.Models() {
					models = append(models, &protocol.AgentModel{Id: id, Name: id, Efforts: efforts})
				}
			}
		}

		var rows []ggui.Widget

		if hasModel {
			var modelCtrl ggui.Widget
			unset := func(name func(id string) string) string {
				return m.unsetLabel(rowDraft.ID, T("The agent's default"), func(a agentDraft) string { return name(a.Model) })
			}
			if len(models) == 0 {
				modelBind := agentField(m, rowDraft.ID, func(d *agentDraft) *string { return &d.Model })
				modelCtrl = ui.TextField(modelBind).Style(mono).Placeholder(unset(func(id string) string { return id })).Name(Tf("%s model", target))
			} else {
				options := []string{""}
				labels := map[string]string{}
				var overflow []string
				for _, am := range models {
					id := am.GetId()
					if id == "" {
						continue
					}
					label := id
					if am.GetName() != "" && am.GetName() != id {
						label = am.GetName()
					}
					labels[id] = label
					if am.GetOverflow() {
						overflow = append(overflow, id)
					} else if !slices.Contains(options, id) {
						options = append(options, id)
					}
				}
				for _, id := range overflow {
					if !slices.Contains(options, id) {
						options = append(options, id)
					}
				}
				if draft.Model != "" && !slices.Contains(options, draft.Model) {
					options = append(options, draft.Model)
					labels[draft.Model] = draft.Model
				}
				modelBind := ggui.Bind(func(read ggui.Read) string {
					return m.agentRow(rowDraft.ID).Model
				}, func(turn ggui.UI, v string) {
					rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
					for i := range rows {
						if rows[i].ID == rowDraft.ID {
							rows[i].Model = v
							if v != "" {
								if found := matchCatalogModel(v, models); found != nil {
									if len(found.GetEfforts()) == 0 || (rows[i].Effort != "" && !slices.Contains(found.GetEfforts(), rows[i].Effort)) {
										rows[i].Effort = ""
									}
								}
							}
						}
					}
					turn.Set(m.settings.AgentDraft, rows)
				})
				modelCtrl = ui.Select(modelBind).Options(options).Format(func(s string) string {
					named := func(id string) string { return cmp.Or(labels[id], id) }
					if s == "" {
						return unset(named)
					}
					return named(s)
				}).Name(Tf("%s model", target))
			}

			control := []ggui.Widget{field(modelCtrl)}
			if hasCatalog || isACP {
				refreshBtn := ui.Tooltip(ui.ButtonWith(icon("refresh-cw").Size(12).Color(skin.Muted), func(turn ggui.UI) {
					var curSaved map[string]agentspec.Agent
					if m.cfg != nil {
						curSaved = m.cfg.Agents
					}
					if isACP && draftACPCatalogIdentityChanged(rowDraft.Agent, turn.Peek(m.settings.AgentDraft), curSaved) {
						m.toaster.Push(ui.Toast(T("Save changes first"), T("Save changes first to refresh models for the new endpoint.")))
						return
					}
					m.loadAgentCatalog(rowDraft.Agent, true)
				}).Ghost().Pad(2, 4).Radius(5).BindDisabled(ggui.Const(loading)).Name(Tf("Refresh %s models", rowDraft.Agent)), T("Refresh models"))
				control = append([]ggui.Widget{refreshBtn}, control...)
			}
			rows = append(rows, row(T("Model"), m.setApart(rowDraft.ID, func(d *agentDraft) *string { return &d.Model }),
				widget.Row(control...).Gap(6).Align(widget.AlignCenter)))
		}

		effortModel := draft.Model
		if isProfile && effortModel == "" {
			for _, r := range draftRows {
				if !r.IsProfile && r.Agent == rowDraft.Agent {
					effortModel = r.Model
					break
				}
			}
		}
		isOrchestrator := !isACP && orchestrates(rowDraft.Agent, effortModel)

		if hasEffort && !isOrchestrator {
			effortRow := func(ctrl ggui.Widget) {
				rows = append(rows, row(T("Effort"), m.setApart(rowDraft.ID, func(d *agentDraft) *string { return &d.Effort }), field(ctrl)))
			}
			var effortDriver agent.Driver
			if !isACP {
				effortDriver = entry.Driver
			}
			unset := m.unsetLabel(rowDraft.ID, T("The agent's default"), func(a agentDraft) string { return capitalized(a.Effort) })
			efforts := effortChoices(models, effortModel, effortDriver)
			if isACP && len(efforts) == 0 {
				effortBind := agentField(m, rowDraft.ID, func(d *agentDraft) *string { return &d.Effort })
				effortCtrl := ui.TextField(effortBind).Style(mono).Placeholder(unset).Name(Tf("%s effort", target))
				effortRow(effortCtrl)
			} else if len(efforts) > 0 || draft.Effort != "" {
				options := append([]string{""}, efforts...)
				if draft.Effort != "" && !slices.Contains(options, draft.Effort) {
					options = append(options, draft.Effort)
				}
				effortBind := agentField(m, rowDraft.ID, func(d *agentDraft) *string { return &d.Effort })
				effortCtrl := ui.Select(effortBind).Options(options).Format(func(s string) string {
					if s == "" {
						return unset
					}
					return capitalized(s)
				}).Name(Tf("%s effort", target))
				effortRow(effortCtrl)
			}
		}

		if hasPerm {
			options := []string{""}
			if isProfile {
				options = append(options, agentspec.PermissionDefault)
			}
			for _, pm := range permModes {
				if !slices.Contains(options, pm) {
					options = append(options, pm)
				}
			}
			if hasYolo {
				options = append(options, agentspec.PermissionYOLO)
			}
			if draft.Permission != "" && !slices.Contains(options, draft.Permission) {
				options = append(options, draft.Permission)
			}
			permBind := agentField(m, rowDraft.ID, func(d *agentDraft) *string { return &d.Permission })
			permCtrl := ui.Select(permBind).Options(options).Format(func(s string) string {
				if s == "" {
					return m.unsetLabel(rowDraft.ID, permissionOptionLabel(""), func(a agentDraft) string {
						return pick(a.Permission == "", "", permissionOptionLabel(a.Permission))
					})
				}
				return permissionOptionLabel(s)
			}).Name(Tf("%s permission", target))
			about := ""
			switch {
			case hasYolo:
				about = T("YOLO skips every question.")
			case draft.Permission == agentspec.PermissionYOLO:
				about = T("There is no YOLO here, so the agent's default is used.")
			}
			hint := strings.TrimSpace(about + " " + m.setApart(rowDraft.ID, func(d *agentDraft) *string { return &d.Permission }))
			rows = append(rows, row(T("Permission mode"), hint, field(permCtrl)))
		}
		if isOrchestrator {
			rows = append(rows, widget.Padding(agyOrchestratorSettingsSection(m, rowDraft, target, models), 12, 16))
		}
		return ruled(rows...)
	})
}

package gui

import (
	"fmt"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func acpTransportBadge(transport string) string {
	switch normDraftACPTransport(transport) {
	case agentspec.ACPTransportHTTP:
		return "HTTP"
	case agentspec.ACPTransportWS:
		return "WS"
	case agentspec.ACPTransportUnix:
		return "UNIX"
	case agentspec.ACPTransportUnixHTTP:
		return "UNIX-HTTP"
	default:
		return "STDIO"
	}
}

func acpTransportOptionLabel(transport string) string {
	switch normDraftACPTransport(transport) {
	case "":
		return T("Stdio (local command)")
	case agentspec.ACPTransportHTTP:
		return "HTTP"
	case agentspec.ACPTransportWS:
		return "WebSocket"
	case agentspec.ACPTransportUnix:
		return T("Unix socket")
	case agentspec.ACPTransportUnixHTTP:
		return T("HTTP over Unix socket")
	default:
		return transport
	}
}

func acpEndpointPlaceholder(transport string) string {
	switch normDraftACPTransport(transport) {
	case agentspec.ACPTransportWS:
		return "ws://127.0.0.1:8080/acp"
	case agentspec.ACPTransportUnix, agentspec.ACPTransportUnixHTTP:
		return "/path/to/agent.sock"
	default:
		return "http://127.0.0.1:8080/acp"
	}
}

// Page ------------------------------------------------------------------------

func agentSettings(m *model) ggui.Widget {
	// One agent unfolds at a time, by name, and stays so as rows come and
	// go; beside the list, on a wide page, the one open shows, or the
	// first while none is.
	open := ggui.State("")
	advancedOpen := ggui.State(map[int]bool{})
	shown := ggui.Derived(func(read ggui.Read) string {
		rows := read.Get(m.settings.AgentDraft)
		o := read.Get(open)
		if slices.ContainsFunc(rows, func(r agentDraft) bool { return !r.IsProfile && r.Agent == o }) {
			return o
		}
		for _, r := range rows {
			if !r.IsProfile {
				return r.Agent
			}
		}
		return ""
	})
	// The editors are rebuilt when rows come or go, not as their text is
	// typed, so a field keeps its focus.
	// An agent whose program is not installed moves to a card of its own,
	// below the ones that can start.
	shape := ggui.Derived(func(read ggui.Read) string {
		var b strings.Builder
		for _, r := range read.Get(m.settings.AgentDraft) {
			fmt.Fprintf(&b, "%d", r.ID)
			if !agentReady(r) {
				b.WriteByte('-')
			}
			b.WriteByte(',')
		}
		return b.String()
	})

	name := ggui.State("")
	note := ggui.State("")
	add := func() {
		n := strings.TrimSpace(signal.Peek(name))
		if err := m.addAgent(n); err != nil {
			signal.Set(note, err.Error())
			return
		}
		signal.Set(name, "")
		signal.Set(note, "")
		signal.Set(open, n)
	}
	addAgent := func(compact bool) ggui.Widget {
		return card(
			addField(T("Add an agent"), T("Any program that runs in a terminal, by a name sessions start it with."),
				"name", T("New agent name"), name, note, add, compact),
		)
	}
	acpPresets := func() ggui.Widget {
		mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
		rows := signal.Peek(m.settings.AgentDraft)
		presets := agentspec.ACPPresets()
		items := make([]ggui.Widget, 0, len(presets)*2+1)
		items = append(items, widget.Box(widget.Column(
			widget.Text(T("ACP presets")).Size(13).Weight(ggui.WeightMedium),
			muted(widget.Text(T("Quick-add well-known ACP CLIs with their recommended command, version, and sandbox settings.")).Size(11.5)),
		).Gap(2).Stretch()).Pad(10, 14, 6, 14))
		for _, p := range presets {
			preset := p
			already := slices.ContainsFunc(rows, func(r agentDraft) bool {
				return !r.IsProfile && strings.TrimSpace(r.Agent) == preset.ID
			})
			titleRow := []ggui.Widget{
				widget.Text(preset.Label).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis(),
			}
			if preset.Installed() {
				titleRow = append(titleRow,
					widget.Box(widget.Text(T("Installed")).Size(10.5).Color(skin.Muted)).
						Fill(skin.Surface2).Radius(999).Pad(1, 7),
				)
			}
			var action ggui.Widget
			if already {
				action = muted(widget.Text(T("Already added")).Size(11.5).NoWrap())
			} else {
				action = ui.Button(T("Add"), func(turn ggui.UI) {
					added, err := m.addACPPreset(preset.ID)
					if err != nil {
						turn.Set(note, err.Error())
						return
					}
					turn.Set(note, "")
					turn.Set(open, added)
				}).Outline().Pad(4, 10).Radius(6).Name(Tf("Add %s preset", preset.ID))
			}
			items = append(items,
				hline(),
				widget.Box(widget.Row(
					widget.Expanded(widget.Column(
						widget.Row(titleRow...).Gap(6).Align(widget.AlignCenter),
						muted(widget.Text(agentspec.JoinArgs(preset.Command)).Size(11.5).Style(mono).NoWrap().Ellipsis()),
					).Gap(2).Stretch()),
					action,
				).Gap(10).Align(widget.AlignCenter)).Pad(8, 14),
			)
		}
		return card(items...)
	}

	agents := ggui.Remount(shape, func(ggui.Build, string) ggui.Widget {
		groups := agentDraftGroups(signal.Peek(m.settings.AgentDraft))
		list := func(inline bool) ggui.Widget {
			var ready, missing []ggui.Widget
			for _, g := range groups {
				item := agentItem(m, open, shown, advancedOpen, g.agent, g.profiles, inline)
				if agentReady(g.agent) {
					ready = append(ready, item)
				} else {
					missing = append(missing, item)
				}
			}
			var out []ggui.Widget
			if len(ready) > 0 {
				out = append(out, card(ready...))
			}
			if len(missing) > 0 {
				out = append(out, section(T("Not installed"), card(missing...)))
			}
			return widget.Column(append(out, addAgent(!inline), acpPresets())...).Gap(pick[float64](inline, pageGap, 20)).Stretch()
		}
		detail := ggui.Remount(shown, func(_ ggui.Build, name string) ggui.Widget {
			for _, g := range groups {
				if g.agent.Agent == name {
					return agentDetailWithState(m, g.agent, g.profiles, advancedOpen)
				}
			}
			return widget.EmptyBox()
		})
		return listBeside(list(false), detail, list(true))
	})

	return page(
		// What waits for approval goes first.
		heldSecretsCard(m),
		agents,
		everyAgentSection(m),
	)
}

// everyAgentSection is what goes for every agent, whichever is chosen above.
func everyAgentSection(m *model) ggui.Widget {
	sleepOff := ggui.Map(m.Prefs, func(p prefs) bool { return !p.SleepIdle })
	sleepAfter := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.Prefs).SleepAfter) },
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs { p.SleepAfter = int(v); return p.normalized() })
		},
	)
	return section(T("Every agent"),
		responsiveGrid(settingsTwoCol, 2, settingsColumnGap, sectionGap,
			builtinMCPCard(m),
			card(
				handoffBudgetRow(m),
				prefSwitch(m, T("Put idle agents to sleep"), T("Stop the program of an agent out of view once it has rested at its prompt, with no subagent, background task or session of its own at work and nothing asked of you, to free its memory. It picks its conversation up again when you open it."),
					func(p *prefs) *bool { return &p.SleepIdle }),
				row(T("After"), T("Minutes at rest before an agent is put to sleep."),
					widget.Box(ui.NumberInput(sleepAfter).Range(minSleepAfter, maxSleepAfter).Step(1).Name(T("Minutes before sleep")).BindDisabled(sleepOff)).Width(120)),
				isolateHomeRow(m),
			),
		),
		syncLink(m, m.settings.AgentSync),
	)
}

var agentMCPModeOptions = []string{
	agentspec.MCPModeTools,
	agentspec.MCPModeHybrid,
	agentspec.MCPModeCode,
}

func normDraftMCPMode(raw string) string {
	if norm, err := agentspec.NormalizeMCPMode(raw); err == nil {
		return norm
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

func agentMCPModeLabel(mode string) string {
	switch mode {
	case agentspec.MCPModeTools:
		return T("Tools (default)")
	case agentspec.MCPModeHybrid:
		return T("Hybrid (Tools + Code Mode)")
	case agentspec.MCPModeCode:
		return T("Code Mode")
	default:
		return mode
	}
}

func (m *model) setAgentMCPMode(mode string) {
	norm, err := agentspec.NormalizeMCPMode(mode)
	if err != nil || norm == "" {
		norm = agentspec.MCPModeTools
	}
	res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.AgentMCPMode = norm
		doc.MarkSection("agent_mcp_mode")
		return config.MergeReport{}, nil
	})
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not save settings"), fmt.Sprintf("%v", err)).Destructive())
		}
		return
	}
	m.applyImmediateSave(res)
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}
}

func builtinMCPCard(m *model) ggui.Widget {
	on := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(m.ext.MCPServers)["mako"].On()
	}, func(turn ggui.UI, v bool) {
		m.setMCPServerEnabled("mako", v)
	})
	modeBind := ggui.Bind(func(read ggui.Read) string {
		return agentspec.EffectiveMCPMode(read.Get(m.settings.AgentMCPMode), "", "")
	}, func(_ ggui.UI, v string) {
		m.setAgentMCPMode(v)
	})
	mcpDisabled := ggui.Derived(func(read ggui.Read) bool {
		return !read.Get(m.ext.MCPServers)["mako"].On()
	})
	return card(
		row(
			T("Built-in Mako MCP"),
			T("Give supported agents built-in tools to spawn teammates, exchange messages, show UI blocks and propose layouts. Changes apply immediately to running sessions unless a profile overrides MCP servers."),
			ui.Switch(on, "").Name(T("Built-in Mako MCP")),
		),
		row(
			T("Built-in Mako MCP mode"),
			T("Choose whether Mako exposes discrete MCP tools, both discrete tools and QuickJS Code Mode (hybrid), or only Code Mode (search_mako_api + run_mako_script) for lower token overhead and scripted multi-step workflows."),
			ui.Select(modeBind).Options(agentMCPModeOptions).Format(agentMCPModeLabel).Name(T("Built-in Mako MCP mode")).
				BindDisabled(mcpDisabled),
		),
	)
}

// agentEntry is an agent's row of the draft and its profiles' after it.
type agentEntry struct {
	agent    agentDraft
	profiles []agentDraft
}

// agentDraftGroups are the draft's agents, each with its profiles.
func agentDraftGroups(rows []agentDraft) []agentEntry {
	var out []agentEntry
	for i := 0; i < len(rows); {
		j := i + 1
		for j < len(rows) && rows[j].IsProfile && rows[j].Agent == rows[i].Agent {
			j++
		}
		out = append(out, agentEntry{rows[i], rows[i+1 : j]})
		i = j
	}
	return out
}

// agentItem is an agent's line in the list: its glyph, its name, summary of
// its profiles and mode, and whether it is offered. Inline, tapped, it unfolds
// its settings and its profile cards under it; otherwise it is the one shown
// beside the list.
func agentItem(m *model, open *ggui.StateValue[string], shown ggui.Readable[string], advancedOpen *ggui.StateValue[map[int]bool], a agentDraft, profiles []agentDraft, inline bool) ggui.Widget {
	name := a.Agent
	offered := agentOffered(m, a.ID, name)
	summary := ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(a.ID)
		var parts []string
		if d.Protocol == agentspec.ProtocolACP {
			if draftIsRemoteACP(d) {
				parts = append(parts, "ACP", acpTransportBadge(d.ACPTransport))
				if ep := redactEndpointForDisplay(d.ACPEndpoint); ep != "" {
					parts = append(parts, ep)
				}
			} else {
				parts = append(parts, "ACP")
			}
		}
		if d.Model != "" {
			parts = append(parts, modelName(d.Model))
		}
		if d.Fast == "on" {
			parts = append(parts, T("Fast mode"))
		}
		if d.Permission != "" {
			parts = append(parts, permissionOptionLabel(d.Permission, false))
		}
		if d.Sandbox == agentspec.SandboxWorkspace || d.Sandbox == agentspec.SandboxWorkspaceSSH {
			parts = append(parts, T("Sandboxed"))
		}
		if n := m.profileCount(name); n > 0 {
			parts = append(parts, Tf("%d profiles", n))
		}
		if len(parts) == 0 {
			if args := strings.TrimSpace(d.Args); args != "" {
				parts = append(parts, args)
			}
		}
		return widget.Text(strings.Join(parts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})
	label := []ggui.Widget{
		draftAvatarFace(m, a.ID, 20, agentGlyph(name, skin.Muted).Size(15)),
		widget.Text(name).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(summary),
	}
	if !inline {
		chosen := ggui.Map(shown, func(s string) bool { return s == name })
		return widget.Box(widget.Row(
			widget.Expanded(listItem(widget.Row(label...).Gap(10).Align(widget.AlignCenter), chosen, func() { signal.Set(open, name) }, Tf("%s settings", name))),
			offered,
		).Gap(10).Align(widget.AlignCenter)).Pad(4, 8)
	}
	isOpen := ggui.Map(open, func(o string) bool { return o == name })
	head := widget.Row(
		widget.Expanded(ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(10).Align(widget.AlignCenter),
			func(turn ggui.UI) { turn.Set(open, pick(turn.Peek(open) == name, "", name)) }).
			Ghost().Pad(8, 10).Radius(7).Name(Tf("%s settings", name))),
		offered,
	).Gap(10).Align(widget.AlignCenter)
	return widget.Box(widget.Column(
		head,
		reveal(isOpen, func() ggui.Widget {
			return widget.Padding(agentEditorWithState(m, a, profiles, advancedOpen, false), 6, 10, 12, 24)
		}),
	).Stretch()).Pad(4, 8)
}

// agentDetail is the agent shown beside the list: a raised base-settings card
// followed by separated cards for each profile.
func agentDetail(m *model, a agentDraft, profiles []agentDraft) ggui.Widget {
	return agentDetailWithState(m, a, profiles, nil)
}

func agentDetailWithState(m *model, a agentDraft, profiles []agentDraft, advancedOpen *ggui.StateValue[map[int]bool]) ggui.Widget {
	return agentEditorWithState(m, a, profiles, advancedOpen, true)
}

// agentEditor renders an agent's base settings card followed by its separated
// per-profile cards.
func agentEditor(m *model, a agentDraft, profiles []agentDraft) ggui.Widget {
	return agentEditorWithState(m, a, profiles, nil, false)
}

func agentEditorWithState(m *model, a agentDraft, profiles []agentDraft, advancedOpen *ggui.StateValue[map[int]bool], wide bool) ggui.Widget {
	m.ensureAgentCatalog(a.Agent)
	_, builtin := agentspec.Builtin[a.Agent]
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}

	baseBody := agentBaseBody(m, a, mono, !builtin, advancedOpen)
	var baseCard ggui.Widget
	if wide {
		headItems := []ggui.Widget{
			avatarButton(m, a.ID, a.Agent, 32, agentGlyph(a.Agent, skin.Muted).Size(18)),
			widget.Text(a.Agent).Size(16).Weight(ggui.WeightSemibold).NoWrap(),
			widget.Spacer(),
		}
		if !builtin {
			id := a.ID
			headItems = append(headItems, ui.Button(T("Remove agent"), func(ggui.UI) { m.removeAgentRow(id) }).Ghost().Name(Tf("Remove %s", a.Agent)))
		}
		baseCard = detailCard(widget.Row(headItems...).Gap(10).Align(widget.AlignCenter), baseBody)
	} else {
		// The line this unfolds from is a button, so its avatar is picked here.
		baseBody = widget.Column(
			widget.Row(
				widget.Expanded(widget.Text(T("Avatar")).Size(12.5).Weight(ggui.WeightMedium)),
				avatarButton(m, a.ID, a.Agent, 28, agentGlyph(a.Agent, skin.Muted).Size(18)),
			).Gap(10).Align(widget.AlignCenter),
			baseBody,
		).Gap(12).Stretch()
		if !builtin {
			id := a.ID
			baseBody = widget.Column(
				baseBody,
				widget.Row(widget.Spacer(), ui.Button(T("Remove agent"), func(ggui.UI) { m.removeAgentRow(id) }).Ghost().Name(Tf("Remove %s", a.Agent))),
			).Gap(10).Stretch()
		}
		baseCard = widget.Box(baseBody).Fill(skin.Surface0).Border(1, skin.Border).Radius(10).Pad(14, 16)
	}

	cards := []ggui.Widget{baseCard}

	// Profiles section header + separated per-profile cards.
	profileHeadItems := []ggui.Widget{
		widget.Text(T("Profiles")).Size(13).Weight(ggui.WeightSemibold).Color(skin.Muted),
	}
	if len(profiles) > 0 {
		profileHeadItems = append(profileHeadItems,
			widget.Box(widget.Text(strconv.Itoa(len(profiles))).Size(11).Color(skin.Muted)).
				Fill(skin.Surface2).Radius(999).Pad(1, 7),
		)
	}
	profileHeadItems = append(profileHeadItems,
		widget.Spacer(),
		ui.ButtonWith(widget.Row(icon("plus").Size(14), widget.Text(T("Add profile")).Size(12.5)).Gap(6),
			func(ggui.UI) { m.addProfile(a.Agent) }).Outline().Pad(5, 10).Radius(7).Name(Tf("Add %s profile", a.Agent)),
	)
	cards = append(cards, widget.Box(widget.Row(profileHeadItems...).Gap(8).Align(widget.AlignCenter)).Pad(4, 2, 0, 2))

	if len(profiles) == 0 {
		emptyFill := pick(wide, skin.Surface1, skin.Surface0)
		cards = append(cards, widget.Box(
			muted(widget.Text(T("No profiles yet. Add a profile to customize model, effort, permission, flags, or MCP servers.")).Size(12)),
		).Fill(emptyFill).Border(1, skin.Border).Radius(10).Pad(14, 16))
	} else {
		for _, p := range profiles {
			cards = append(cards, profileCardWithState(m, p, mono, advancedOpen, wide))
		}
	}

	return widget.Column(cards...).Gap(12).Stretch()
}

func agentBaseBody(m *model, a agentDraft, mono ggui.TextStyle, showCommand bool, advancedOpen *ggui.StateValue[map[int]bool]) ggui.Widget {
	var children []ggui.Widget
	agentName := a.Agent
	signInNote := ggui.Derived(func(read ggui.Read) string {
		for _, ag := range m.sessions.conn().Self.GetAgents() {
			if ag.GetName() == agentName {
				return ag.GetSignInNote()
			}
		}
		return ""
	})
	children = append(children, ggui.View(signInNote, func(note string) ggui.Widget {
		if note == "" {
			return nil
		}
		return widget.Box(widget.Row(
			icon("info").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Column(
				widget.Text(T("Sign-in store")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(note).Size(11.5).Selectable()),
			).Gap(2).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(8, 10)
	}))
	children = append(children, ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(a.ID)
		spec, err := draftLaunchSpec(d)
		if err != nil || !spec.IsRemoteACP() || spec.ACP == nil {
			return nil
		}
		tBadge := acpTransportBadge(spec.ACP.Transport)
		ep := redactEndpointForDisplay(spec.ACP.Endpoint)
		locality := T("Remote endpoint")
		if spec.ACP.LocalEndpoint() {
			locality = T("Local endpoint")
		}
		return widget.Box(widget.Row(
			icon("info").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Column(
				widget.Row(
					widget.Text(Tf("ACP · %s · %s", tBadge, ep)).Size(12).Weight(ggui.WeightMedium).Style(mono),
					widget.Spacer(),
					widget.Box(widget.Text(locality).Size(11).Color(skin.Muted)).Fill(skin.Surface2).Radius(999).Pad(1, 8),
				).Gap(8).Align(widget.AlignCenter),
				muted(widget.Text(T("Reached via endpoint (no local binary required)")).Size(11.5)),
			).Gap(3).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(8, 10)
	}))
	syncConflict := ggui.Derived(func(read ggui.Read) string {
		self := m.sessions.conn().Self
		if msg := self.GetAgentSyncConflicts()[agentName]; msg != "" {
			return msg
		}
		for _, ag := range self.GetAgents() {
			if ag.GetName() == agentName {
				return ag.GetSyncConflict()
			}
		}
		return ""
	})
	children = append(children, ggui.View(syncConflict, func(msg string) ggui.Widget {
		if msg == "" {
			return nil
		}
		return widget.Box(widget.Row(
			icon("shield-alert").Size(14).Color(skin.DotWaiting),
			widget.Expanded(widget.Column(
				widget.Text(T("Sync conflict — local configuration kept")).Size(12).Weight(ggui.WeightMedium).Color(skin.DotWaiting),
				muted(widget.Text(msg).Size(11.5).Selectable()),
			).Gap(2).Stretch()),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface0).Border(1, skin.DotWaiting).Radius(8).Pad(8, 10)
	}))
	children = append(children,
		modelEffortPermissionRow(m, a, a.Agent, mono, false),
		fastModeSection(m, a.ID, a.Agent, a.Agent, false),
		claudeSettingsSection(m, a.ID, a.Agent, a.Agent, false),
		acpProtocolSection(m, a.ID, a.Agent, mono),
		sandboxSection(m, a.ID, a.Agent, false),
		mcpModeSection(m, a.ID, a.Agent, false),
		executionSwitches(m, a.ID, a.Agent, false),
		advancedOptionsSection(m, a, a.Agent, mono, false, showCommand, advancedOpen),
	)
	return widget.Column(children...).Gap(12).Stretch()
}

// compactField is a field under its label, its hint as the label's
// tooltip, for the list's unfolded agent.
func compactField(label, hint string, field ggui.Widget) ggui.Widget {
	return widget.Column(
		ui.Tooltip(widget.Text(label).Size(12).Color(skin.Muted), hint),
		field,
	).Gap(4).Stretch()
}

// agentOffered is an agent's switch, whether new sessions can start it.
// Until the user sets it, it follows whether the program is installed, as
// its command now reads.
func agentOffered(m *model, id int, name string) ggui.Widget {
	installed := ggui.Derived(func(read ggui.Read) bool { return draftInstalled(m.agentRow(id)) })
	on := ggui.Bind(func(read ggui.Read) bool {
		switch m.agentRow(id).Enabled {
		case "on":
			return true
		case "off":
			return false
		}
		return read.Get(installed)
	}, func(turn ggui.UI, v bool) {
		rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				rows[i].Enabled = pick(v, "on", "off")
			}
		}
		turn.Set(m.settings.AgentDraft, rows)
	})
	hint := T("Offered to start sessions with, in the new session dialog and beside the +.")
	return ui.Tooltip(ui.Switch(on, "").Name(Tf("Offer %s", name)), hint)
}

// profileCard is a standalone separated card for one agent profile: its name
// and delete action in the header, description, a single row for Model /
// Effort / Permission (including YOLO), execution switches, MCP server
// selection, and a collapsible Advanced section for Flags (with Append /
// Overwrite mode) and Environment.
func profileCard(m *model, p agentDraft, mono ggui.TextStyle) ggui.Widget {
	return profileCardWithState(m, p, mono, nil, true)
}

func profileCardWithState(m *model, p agentDraft, mono ggui.TextStyle, advancedOpen *ggui.StateValue[map[int]bool], raised bool) ggui.Widget {
	id := p.ID
	target := p.Agent + ":" + p.Profile
	nameField := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Profile })).
		Style(mono).Name(Tf("%s profile name", p.Agent))
	head := widget.Row(
		avatarButton(m, id, target, 24, icon("layers").Size(14).Color(skin.Muted)),
		muted(widget.Text(p.Agent+":").Size(13).Style(mono)),
		widget.Box(nameField).Size(180, agentControlHeight),
		widget.Spacer(),
		ui.ButtonWith(icon("trash-2").Size(14), func(ggui.UI) { m.removeAgentRow(id) }).Ghost().Pad(6).Radius(6).
			Name(Tf("Remove %s", target)),
	).Gap(8).Align(widget.AlignCenter)

	body := []ggui.Widget{
		compactField(T("Description"), T("Describe its specialties and when to choose it. Agents use this to select a profile when delegating work."),
			ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Description })).
				Multiline().Lines(2).Placeholder(T("For example: Reviews Go concurrency, cancellation and race conditions.")).
				Name(Tf("%s description", target))),
	}
	body = append(body,
		modelEffortPermissionRow(m, p, target, mono, true),
		fastModeSection(m, id, p.Agent, target, true),
		claudeSettingsSection(m, id, p.Agent, target, true),
		sandboxSection(m, id, target, true),
		mcpModeSection(m, id, target, true),
		executionSwitches(m, id, target, true),
		profileServers(m, id, target),
		advancedOptionsSection(m, p, target, mono, true, false, advancedOpen),
	)

	fill := pick(raised, skin.Surface1, skin.Surface0)
	return widget.Box(widget.Column(
		head,
		hline(),
		widget.Column(body...).Gap(12).Stretch(),
	).Gap(12).Stretch()).Fill(fill).Border(1, skin.Border).Radius(10).Pad(16, 20)
}

// advancedOptionsSection collapses Flags (with Append/Overwrite mode on
// profiles) and Environment behind a compact disclosure toggle.
func advancedOptionsSection(m *model, rowDraft agentDraft, target string, mono ggui.TextStyle, isProfile, showCommand bool, openMap *ggui.StateValue[map[int]bool]) ggui.Widget {
	id := rowDraft.ID
	var isOpen ggui.Readable[bool]
	var toggle func()
	if openMap != nil {
		isOpen = ggui.Map(openMap, func(cur map[int]bool) bool { return cur[id] })
		toggle = func() {
			next := maps.Clone(signal.Peek(openMap))
			if next == nil {
				next = map[int]bool{}
			}
			next[id] = !next[id]
			signal.Set(openMap, next)
		}
	} else {
		local := ggui.State(false)
		isOpen = local
		toggle = func() { signal.Set(local, !signal.Peek(local)) }
	}

	summary := ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(id)
		var parts []string
		if isProfile && d.ReplaceArgs {
			parts = append(parts, Tf("Flags (%s)", T("Overwrite")))
		} else if strings.TrimSpace(d.Args) != "" {
			parts = append(parts, T("Flags"))
		}
		if strings.TrimSpace(d.Env) != "" {
			parts = append(parts, T("Environment"))
		}
		if len(parts) == 0 {
			return widget.EmptyBox()
		}
		return widget.Text(strings.Join(parts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})

	head := ui.ButtonWith(widget.Row(
		icon("sliders-horizontal").Size(13).Color(skin.Muted),
		widget.Text(T("Advanced")).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(summary),
		chevron(isOpen, 13, skin.ExtraMuted),
	).Gap(8).Align(widget.AlignCenter), signal.Action(toggle)).Ghost().Pad(9, 12).Radius(8).Name(Tf("%s advanced options", target))

	body := reveal(isOpen, func() ggui.Widget {
		var fields []ggui.Widget
		if !isProfile {
			cmdMode := ggui.Derived(func(read ggui.Read) string {
				d := m.agentRow(id)
				if d.Protocol == agentspec.ProtocolACP && normDraftACPTransport(d.ACPTransport) != "" {
					return "optional"
				}
				if showCommand {
					return "required"
				}
				return "hidden"
			})
			fields = append(fields, ggui.View(cmdMode, func(mode string) ggui.Widget {
				switch mode {
				case "optional":
					return compactField(
						T("Command"),
						T("Optional — leave empty to connect to an already-running endpoint."),
						ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Command })).
							Style(mono).Placeholder(T("Endpoint only (leave empty)")).Name(Tf("%s command", target)),
					)
				case "required":
					return compactField(
						T("Command"),
						T("The program and any arguments it always needs."),
						ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Command })).
							Style(mono).Name(Tf("%s command", target)),
					)
				default:
					return widget.EmptyBox()
				}
			}))
		}

		flagsInput := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Args })).
			Style(mono).Placeholder("--flag value").Name(Tf("%s flags", target))
		if isProfile {
			flagsMode := ggui.Bind(func(read ggui.Read) string {
				if m.agentRow(id).ReplaceArgs {
					return "overwrite"
				}
				return "append"
			}, func(turn ggui.UI, v string) {
				rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
				for i := range rows {
					if rows[i].ID == id {
						rows[i].ReplaceArgs = v == "overwrite"
					}
				}
				turn.Set(m.settings.AgentDraft, rows)
			})
			modeToggle := ui.ToggleGroup(flagsMode).Options([]string{"append", "overwrite"}).
				Format(func(v string) string {
					if v == "overwrite" {
						return T("Overwrite")
					}
					return T("Append")
				}).Name(Tf("%s flags mode", target))
			flagsHint := ggui.Reactive(func() ggui.Widget {
				hint := T("Added after the agent's own.")
				if m.agentRow(id).ReplaceArgs {
					hint = T("Replaces the agent's base flags instead of appending to them.")
				}
				return muted(widget.Text(hint).Size(11.5))
			})
			fields = append(fields, widget.Column(
				widget.Row(
					widget.Text(T("Flags")).Size(12).Color(skin.Muted),
					widget.Spacer(),
					modeToggle,
				).Gap(8).Align(widget.AlignCenter),
				flagsInput,
				flagsHint,
			).Gap(5).Stretch())
		} else {
			fields = append(fields, compactField(T("Flags"), T("Added to every session of it, before a profile's. Quote as in a shell."), flagsInput))
		}

		envHint := T("One per line as NAME=value, added to the daemon's. $NAME, ${NAME} and a leading ~ expand when a session starts; $$ is a $.")
		if isProfile {
			envHint = T("NAME=value lines over the agent's own, which $NAME reads.")
		}
		fields = append(fields, compactField(T("Environment"), envHint,
			ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Env })).
				Multiline().Lines(2).Style(mono).Name(Tf("%s environment", target))))

		return widget.Column(
			hline(),
			widget.Box(widget.Column(fields...).Gap(10).Stretch()).Pad(10, 12, 12, 12),
		).Stretch()
	})

	return widget.Box(widget.Column(widget.Box(head).Height(agentControlHeight+2*agentSettingPad), body).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8)
}

const (
	agentControlHeight = 40
	agentSettingPad    = 6
	agentOptionWidth   = 180
)

func agentSettingRow(items ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Row(items...).Gap(10).Align(widget.AlignCenter)).Height(agentControlHeight)
}

func agentSettingCard(rows ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Column(rows...).Gap(8).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(agentSettingPad, 12)
}

func fastModeSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), agentName)
		if caps&protocol.CapLaunchFastFlag == 0 {
			return nil
		}
		fastBind := agentField(m, id, func(d *agentDraft) *string { return &d.Fast })
		fastCtrl := ui.Select(fastBind).Options([]string{"", "on", "off"}).Format(func(s string) string {
			return fastOptionLabel(s, isProfile)
		}).Name(Tf("%s fast mode", target))
		return agentSettingCard(widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Fast mode")).Size(12.5).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Start sessions with fast mode enabled or disabled, over the agent's default.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(fastCtrl).Size(200, agentControlHeight),
		).Gap(10).Align(widget.AlignCenter))
	})
}

func boolOverrideOptionLabel(mode string) string {
	switch mode {
	case "on":
		return T("On")
	case "off":
		return T("Off")
	default:
		return T("Inherit from agent")
	}
}

// boolSettingControl edits a draft field that is "on", "off" or unset. An
// agent's is a switch, which reads as def while unset; a profile's also offers
// taking the agent's.
func boolSettingControl(m *model, id int, name string, isProfile, def bool, field func(*agentDraft) *string) ggui.Widget {
	setting := agentField(m, id, field)
	if isProfile {
		return widget.Box(ui.Select(setting).Options([]string{"", "on", "off"}).Format(boolOverrideOptionLabel).
			Name(name)).Width(200)
	}
	on := ggui.Bind(func(read ggui.Read) bool {
		if v := read.Get(setting); v != "" {
			return v == "on"
		}
		return def
	}, func(turn ggui.UI, v bool) {
		turn.Set(setting, pick(v == def, "", pick(v, "on", "off")))
	})
	return ui.Switch(on, "").Name(name)
}

func claudeSettingsSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), agentName)
		hasCommitSig := caps&protocol.CapCommitSignature != 0
		hasAgentsMD := caps&protocol.CapAgentsMDFallback != 0
		hasAutoMemory := caps&protocol.CapAutoMemory != 0
		if !hasCommitSig && !hasAgentsMD && !hasAutoMemory {
			return nil
		}
		items := []ggui.Widget{
			widget.Text(T("Claude settings")).Size(12).Weight(ggui.WeightSemibold).Color(skin.Muted),
			hline(),
		}
		addRow := func(label, desc string, ctrl ggui.Widget) {
			items = append(items, widget.Row(
				widget.Expanded(widget.Column(
					widget.Text(label).Size(12.5).Weight(ggui.WeightMedium),
					muted(widget.Text(desc).Size(11.5)),
				).Gap(2).Stretch()),
				ctrl,
			).Gap(10).Align(widget.AlignCenter))
		}
		if hasCommitSig {
			desc := T("Include Claude's commit and PR attribution signatures (Co-Authored-By / Generated with Claude Code). Off by default.")
			if isProfile {
				desc = T("Include Claude's commit and PR attribution signatures (Co-Authored-By / Generated with Claude Code). Inherits from the agent by default.")
			}
			addRow(T("Commit signature"), desc, boolSettingControl(m, id, Tf("%s commit signature", target), isProfile, false,
				func(d *agentDraft) *string { return &d.ClaudeCommitSignature }))
		}
		if hasAgentsMD {
			desc := T("Read AGENTS.md as project instructions when no CLAUDE.md is present. On by default.")
			if isProfile {
				desc = T("Read AGENTS.md as project instructions when no CLAUDE.md is present. Inherits from the agent by default.")
			}
			addRow(T("AGENTS.md fallback"), desc, boolSettingControl(m, id, Tf("%s AGENTS.md fallback", target), isProfile, true,
				func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback }))
		}
		if hasAutoMemory {
			desc := T("Allow Claude to automatically save project memories across sessions. On by default.")
			if isProfile {
				desc = T("Allow Claude to automatically save project memories across sessions. Inherits from the agent by default.")
			}
			addRow(T("Auto memory"), desc, boolSettingControl(m, id, Tf("%s auto memory", target), isProfile, true,
				func(d *agentDraft) *string { return &d.ClaudeAutoMemory }))
		}
		return widget.Box(widget.Column(items...).Gap(8).Stretch()).
			Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
	})
}

// acpProtocolSection selects the launch protocol and shows the ACP options
// when ACP is enabled.
func acpProtocolSection(m *model, id int, target string, mono ggui.TextStyle) ggui.Widget {
	var head ggui.Widget
	if supportsOMPProtocol(target) {
		mode := ggui.Bind(func(read ggui.Read) string {
			return m.agentRow(id).Protocol
		}, func(turn ggui.UI, mode string) {
			rows := turn.Peek(m.settings.AgentDraft)
			for i, row := range rows {
				if row.ID != id {
					continue
				}
				if err := row.setOmpProtocol(mode); err != nil {
					turn.Set(m.settings.HostNote, Tf("%s, command: %v", target, err))
					return
				}
				next := slices.Clone(rows)
				next[i] = row
				turn.Set(m.settings.AgentDraft, next)
				return
			}
		})
		label := T("Protocol")
		protoSelect := ui.Select(mode).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP, agentspec.ProtocolOMPRPC}).
			Format(func(mode string) string {
				switch mode {
				case agentspec.ProtocolACP:
					return T("ACP (Agent Client Protocol)")
				case agentspec.ProtocolOMPRPC:
					return T("OMP native RPC")
				default:
					return T("Terminal (PTY)")
				}
			}).Name(Tf("%s protocol", target))
		head = widget.Row(
			widget.Shrinkable(hintedLabel(label, T("Applies to new OMP sessions. Existing sessions keep their protocol."))),
			widget.Spacer(),
			widget.Box(protoSelect).Size(200, agentControlHeight),
		).Gap(10).Align(widget.AlignCenter)
	} else {
		protoBind := ggui.Bind(func(read ggui.Read) string {
			return m.agentRow(id).Protocol
		}, func(turn ggui.UI, mode string) {
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != id {
					continue
				}
				rows[i].Protocol = mode
				if mode != agentspec.ProtocolACP && strings.TrimSpace(rows[i].Command) == "" {
					if def, builtin := agentspec.Builtin[rows[i].Agent]; builtin {
						rows[i].Command = agentspec.JoinArgs(def)
					}
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		protoSelect := ui.Select(protoBind).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP}).Format(func(v string) string {
			if v == agentspec.ProtocolACP {
				return T("ACP (Agent Client Protocol)")
			}
			return T("Terminal (PTY)")
		}).Name(Tf("%s protocol", target))

		head = widget.Row(
			widget.Shrinkable(hintedLabel(T("Protocol"), T("How Mako talks to this agent: interactive terminal (PTY) or structured Agent Client Protocol (ACP) over stdio or an HTTP, WebSocket, or Unix endpoint."))),
			widget.Spacer(),
			widget.Box(protoSelect).Size(200, agentControlHeight),
		).Gap(10).Align(widget.AlignCenter)
	}

	isACP := ggui.Derived(func(read ggui.Read) bool {
		return m.agentRow(id).Protocol == agentspec.ProtocolACP
	})
	acpDetails := ggui.View(isACP, func(show bool) ggui.Widget {
		if !show {
			return nil
		}

		transportBind := ggui.Bind(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		}, func(turn ggui.UI, v string) {
			t := normDraftACPTransport(v)
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != id {
					continue
				}
				rows[i].ACPTransport = t
				if t == "" && strings.TrimSpace(rows[i].Command) == "" {
					if def, builtin := agentspec.Builtin[rows[i].Agent]; builtin {
						cmd := slices.Clone(def)
						if supportsOMPProtocol(rows[i].Agent) {
							cmd = agentspec.WithOMPACPSubcommand(cmd, true)
						}
						rows[i].Command = agentspec.JoinArgs(cmd)
					}
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		transportSelect := ui.Select(transportBind).Options([]string{
			"",
			agentspec.ACPTransportHTTP,
			agentspec.ACPTransportWS,
			agentspec.ACPTransportUnix,
			agentspec.ACPTransportUnixHTTP,
		}).Format(acpTransportOptionLabel).Name(Tf("%s acp transport", target))

		transportRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("ACP transport")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Connect over local stdio, or reach an HTTP, WebSocket, or Unix socket ACP endpoint.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(transportSelect).Width(184),
		).Gap(10).Align(widget.AlignCenter)

		transportState := ggui.Derived(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		})
		endpointSection := ggui.View(transportState, func(t string) ggui.Widget {
			if t == "" {
				return nil
			}
			endpointField := compactField(
				T("ACP endpoint"),
				T("Target URL or Unix socket path. Stays local to this node and is not synced across nodes."),
				ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.ACPEndpoint })).
					Style(mono).Placeholder(acpEndpointPlaceholder(t)).Name(Tf("%s acp endpoint", target)),
			)
			cmdStatus := ggui.Reactive(func() ggui.Widget {
				d := m.agentRow(id)
				if strings.TrimSpace(d.Command) == "" {
					return muted(widget.Text(T("Endpoint only — no local command will be started.")).Size(11.5))
				}
				return widget.Row(
					widget.Expanded(muted(widget.Text(T("A local command is set. Clear it to connect endpoint-only.")).Size(11.5))),
					ui.Button(T("Endpoint only (clear command)"), func(turn ggui.UI) {
						rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
						for i := range rows {
							if rows[i].ID == id {
								rows[i].Command = ""
								break
							}
						}
						turn.Set(m.settings.AgentDraft, rows)
					}).Ghost().Pad(4, 8).Radius(6).Name(Tf("%s clear command", target)),
				).Gap(8).Align(widget.AlignCenter)
			})
			return widget.Column(endpointField, cmdStatus).Gap(6).Stretch()
		})

		verBind := agentField(m, id, func(d *agentDraft) *string { return &d.ACPVersion })
		verSelect := ui.Select(verBind).Options([]string{"", agentspec.ACPVersion2, agentspec.ACPVersion1}).Format(func(v string) string {
			switch v {
			case agentspec.ACPVersion2:
				return T("ACP v2")
			case agentspec.ACPVersion1:
				return T("ACP v1")
			default:
				return T("Auto (v2 → v1)")
			}
		}).Name(Tf("%s acp version", target))

		verRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("ACP version")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Auto negotiates v2 and falls back to v1 automatically.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(verSelect).Width(164),
		).Gap(10).Align(widget.AlignCenter)

		fsRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Allow client file access (v1)")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Handle ACP v1 fs/read_text_file and fs/write_text_file callbacks inside workspace roots, checked by Mako policies. Off by default.")).Size(11.5)),
			).Gap(2).Stretch()),
			ui.Switch(agentField(m, id, func(d *agentDraft) *bool { return &d.ACPAllowFS }), "").
				Name(Tf("%s acp allow fs", target)),
		).Gap(10).Align(widget.AlignCenter)

		termRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Allow client terminals (v1)")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Handle ACP v1 terminal/* callbacks, wrapped in the session's workspace sandbox and checked by Mako policies. Off by default.")).Size(11.5)),
			).Gap(2).Stretch()),
			ui.Switch(agentField(m, id, func(d *agentDraft) *bool { return &d.ACPAllowTerminal }), "").
				Name(Tf("%s acp allow terminal", target)),
		).Gap(10).Align(widget.AlignCenter)

		authRow := compactField(
			T("ACP auth method"),
			T("Optional authentication method ID advertised by the ACP agent during initialization."),
			ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.ACPAuthMethod })).
				Style(mono).Placeholder(T("Optional")).Name(Tf("%s acp auth method", target)),
		)

		return widget.Column(
			hline(),
			transportRow,
			endpointSection,
			hline(),
			verRow,
			hline(),
			fsRow,
			hline(),
			termRow,
			hline(),
			authRow,
		).Gap(8).Stretch()
	})

	return agentSettingCard(head, acpDetails)
}

// sandboxOptionLabel names a Sandbox choice.
func sandboxOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit from agent")
		}
		return T("Off")
	case agentspec.SandboxOff:
		return T("Off")
	case agentspec.SandboxWorkspace:
		return T("Workspace")
	case agentspec.SandboxWorkspaceSSH:
		return T("Workspace with SSH agent")
	default:
		return mode
	}
}

// sandboxSection chooses the OS sandbox sessions run in.
func sandboxSection(m *model, id int, target string, isProfile bool) ggui.Widget {
	options := []string{"", agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH}
	if isProfile {
		options = append(options, agentspec.SandboxOff)
	}
	bind := agentField(m, id, func(d *agentDraft) *string { return &d.Sandbox })
	if v := signal.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := ui.Select(bind).Options(options).Format(func(s string) string {
		return sandboxOptionLabel(s, isProfile)
	}).Name(Tf("%s sandbox", target))
	unconfinable := ggui.Derived(func(read ggui.Read) bool {
		return draftSandboxUnconfinable(read.Get(m.settings.AgentDraft), id, isProfile)
	})
	warnBanner := ggui.View(unconfinable, func(show bool) ggui.Widget {
		if !show {
			return nil
		}
		return widget.Box(widget.Row(
			icon("shield-alert").Size(14).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(T("A sandbox cannot confine an endpoint-only ACP agent because Mako does not start a local process for it. Choose Off or add a local command.")).Size(11.5).Color(skin.DotWaiting)),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(6).Pad(8, 10)
	})
	return agentSettingCard(
		agentSettingRow(
			widget.Shrinkable(hintedLabel(T("Workspace sandbox"), T("Run sessions in an OS sandbox that lets them write to their project but not to Mako's settings, git hooks, or agent settings, which would run code outside it. The agent keeps its own settings and sign-in for sandboxed sessions. With the SSH agent, sessions can also sign in to SSH hosts and push to git remotes over SSH, where what they run is outside the sandbox. A session keeps the sandbox it started in. macOS only: elsewhere, sandboxed sessions do not start."))),
			widget.Spacer(),
			widget.Box(choose).Size(240, agentControlHeight),
		),
		warnBanner,
	)
}

// dashedUnderlined paints a subtle dashed rule beneath its child, signaling
// that hovering the label reveals a tooltip explanation.
type dashedUnderlined struct {
	child    ggui.Widget
	color    color.Color
	resolved color.Color
	childSz  ggui.Size
}

func (d *dashedUnderlined) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	d.resolved = ggui.ResolveColor(d.color, env)
	const underPad = 2.0
	inner := c
	if inner.MaxH < math.Inf(1) {
		inner.MaxH = max(inner.MaxH-underPad, 0)
	}
	inner.MinH = max(inner.MinH-underPad, 0)
	d.childSz = ggui.MeasureWidget(d.child, inner, env)
	return c.Constrain(ggui.Sz(d.childSz.W, d.childSz.H+underPad))
}

func (d *dashedUnderlined) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(d.child, ggui.Rct(r.Origin, d.childSz))
	const (
		dash = 3.0
		gap  = 2.0
	)
	y := r.Origin.Y + r.Size.H - 1
	endX := r.Origin.X + min(d.childSz.W, r.Size.W)
	for x := r.Origin.X; x < endX; x += dash + gap {
		w := min(dash, endX-x)
		dst.FillRect(ggui.Rct(ggui.Pt(x, y), ggui.Sz(w, 1)), d.resolved)
	}
}

// hintedLabel renders a compact setting title with a subtle dashed underline
// whose full explanation appears on hover.
func hintedLabel(label, hint string) ggui.Widget {
	text := widget.Text(label).Size(12.5).Weight(ggui.WeightMedium).NoWrap()
	if hint == "" {
		return text
	}
	return ui.Tooltip(surface.Widget(&dashedUnderlined{child: text, color: skin.ExtraMuted}), hint)
}

func hintedLabelMuted(label, hint string) ggui.Widget {
	text := widget.Text(label).Size(12).Color(skin.Muted).NoWrap()
	if hint == "" {
		return text
	}
	return ui.Tooltip(surface.Widget(&dashedUnderlined{child: text, color: skin.ExtraMuted}), hint)
}

func mcpModeOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit")
		}
		return T("Global")
	case agentspec.MCPModeTools:
		return T("Tools")
	case agentspec.MCPModeHybrid:
		return T("Hybrid")
	case agentspec.MCPModeCode:
		return T("Code")
	default:
		return mode
	}
}

func mcpModeSection(m *model, id int, target string, isProfile bool) ggui.Widget {
	options := []string{"", agentspec.MCPModeTools, agentspec.MCPModeHybrid, agentspec.MCPModeCode}
	bind := agentField(m, id, func(d *agentDraft) *string { return &d.MCPMode })
	if v := signal.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := ui.ToggleGroup(bind).Options(options).Format(func(s string) string {
		return mcpModeOptionLabel(s, isProfile)
	}).Name(Tf("%s MCP mode", target))
	hint := T("Choose how Mako provides its built-in MCP tools to this agent's sessions. Global follows the global setting; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
	if isProfile {
		hint = T("Choose how Mako provides its built-in MCP tools to this profile's sessions. Inherit follows the agent setting; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
	}
	return agentSettingCard(agentSettingRow(
		widget.Shrinkable(hintedLabel(T("Mako tools"), hint)),
		widget.Spacer(),
		choose,
	))
}

// executionSwitches lets agents and meta prompts run an agent or profile: an
// agent's two switches share a row, and a profile's choices take one each.
func executionSwitches(m *model, id int, target string, isProfile bool) ggui.Widget {
	title := func() ggui.Widget {
		return widget.Text(T("Allow execution")).Size(12.5).Weight(ggui.WeightMedium).NoWrap()
	}
	agentCtrl := boolSettingControl(m, id, Tf("%s allow agent spawning", target), isProfile, true,
		func(d *agentDraft) *string { return &d.AllowAgent })
	metaCtrl := boolSettingControl(m, id, Tf("%s allow meta prompts", target), isProfile, true,
		func(d *agentDraft) *string { return &d.AllowMetaPrompt })
	if isProfile {
		row := func(label, hint string, ctrl ggui.Widget) ggui.Widget {
			return agentSettingCard(agentSettingRow(title(), hintedLabelMuted(label, hint), widget.Spacer(), ctrl))
		}
		return widget.Column(
			row(T("Agents / Models"), T("Let AI models discover and spawn this profile via MCP. Inherits from the agent by default."), agentCtrl),
			row(T("Meta Prompts"), T("Let meta prompts execute this profile via mako.ask or mako.spawn. Inherits from the agent by default."), metaCtrl),
		).Gap(12).Stretch()
	}
	return agentSettingCard(agentSettingRow(
		title(),
		widget.Spacer(),
		widget.Row(
			hintedLabelMuted(T("Agents / Models"), T("Let AI models discover and spawn this agent's default configuration via MCP.")),
			agentCtrl,
		).Gap(8).Align(widget.AlignCenter),
		widget.Box(vline()).Height(16),
		widget.Row(
			hintedLabelMuted(T("Meta Prompts"), T("Let meta prompts execute this agent's default configuration via mako.ask or mako.spawn.")),
			metaCtrl,
		).Gap(8).Align(widget.AlignCenter),
	))
}

// mcpServerIDs are the MCP servers this node has: the built-in mako server,
// installed extensions' servers, and those configured with a command, sorted.
func (m *model) mcpServerIDs() []string {
	ids := []string{"mako"}
	for _, e := range signal.Get(m.ext.Installed) {
		ids = append(ids, e.ContextServerIDs()...)
	}
	for id, s := range signal.Get(m.ext.MCPServers) {
		if s.Command != nil && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// profileServers chooses the MCP servers a profile's sessions get: every
// one enabled, or those ticked. It shows only when there are servers.
func profileServers(m *model, id int, name string) ggui.Widget {
	draft := func() agentDraft {
		for _, r := range signal.Peek(m.settings.AgentDraft) {
			if r.ID == id {
				return r
			}
		}
		return agentDraft{}
	}
	update := func(f func(*agentDraft)) {
		rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				f(&rows[i])
			}
		}
		signal.Set(m.settings.AgentDraft, rows)
	}
	return ggui.Reactive(func() ggui.Widget {
		signal.Get(m.settings.AgentDraft)
		d := draft()
		ids := m.mcpServerIDs()
		picked := lines(d.Servers)
		for _, p := range picked { // one since removed stays, to untick
			if !slices.Contains(ids, p) {
				ids = append(ids, p)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		pick := ggui.Bind(func(read ggui.Read) bool { return draft().PickServers }, func(turn ggui.UI, v bool) {
			update(func(d *agentDraft) {
				d.PickServers = v
				if v && d.Servers == "" { // start from what it gets now
					var on []string
					servers := signal.Peek(m.ext.MCPServers)
					for _, s := range m.mcpServerIDs() {
						if servers[s].On() {
							on = append(on, s)
						}
					}
					d.Servers = strings.Join(on, "\n")
				}
			})
		})
		hint := T("Every MCP server enabled for this node.")
		if d.PickServers {
			hint = T("Only the servers ticked, even one turned off for the node.")
		}
		rows := []ggui.Widget{agentSettingRow(
			widget.Expanded(hintedLabel(T("Choose its MCP servers"), hint)),
			ui.Switch(pick, "").Name(Tf("%s chooses its MCP servers", name)),
		)}
		if d.PickServers {
			boxes := make([]ggui.Widget, 0, len(ids))
			for _, s := range ids {
				on := ggui.Bind(func(read ggui.Read) bool { return slices.Contains(lines(draft().Servers), s) }, func(turn ggui.UI, v bool) {
					update(func(d *agentDraft) {
						cur := slices.DeleteFunc(lines(d.Servers), func(x string) bool { return x == s })
						if v {
							cur = append(cur, s)
							slices.Sort(cur)
						}
						d.Servers = strings.Join(cur, "\n")
					})
				})
				boxes = append(boxes, ui.Checkbox(on, s))
			}
			rows = append(rows, widget.Column(boxes...).Gap(8).Stretch())
		}
		return agentSettingCard(rows...)
	})
}

// permissionOptionLabel formats a startup permission value for the Permission
// dropdown (including YOLO).
func permissionOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit from agent")
		}
		return T("The agent's default")
	case agentspec.PermissionDefault:
		return T("The agent's default")
	case "manual":
		return T("Ask first")
	case agentspec.PermissionYOLO:
		return T("YOLO")
	default:
		return modeLabel(mode)
	}
}

func fastOptionLabel(mode string, isProfile bool) string {
	switch mode {
	case "":
		if isProfile {
			return T("Inherit from agent")
		}
		return T("The agent's default")
	case "on":
		return T("On")
	case "off":
		return T("Off")
	default:
		return mode
	}
}

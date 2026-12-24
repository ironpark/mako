package gui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// Settings ▸ Agents: the agents, each with its profiles under it, beside
// the settings of the one chosen. A profile's settings are its agent's
// wherever it sets none of its own, and say so.

// agentPage is the Agents page: which row of the draft is open, by its ID,
// and which rows have their advanced options unfolded.
type agentPage struct {
	m        *model
	open     *ggui.StateValue[int] // 0 for none
	advanced *ggui.StateValue[map[int]bool]
	// shown is the row beside the list on a wide page: the one open, or
	// the first while none is.
	shown ggui.Readable[int]
}

func newAgentPage(m *model) *agentPage {
	open := ggui.State(0)
	return &agentPage{
		m: m, open: open, advanced: ggui.State(map[int]bool{}),
		shown: ggui.Derived(func(read ggui.Read) int {
			rows, o := read.Get(m.settings.AgentDraft), read.Get(open)
			if len(rows) == 0 || slices.ContainsFunc(rows, func(r agentDraft) bool { return r.ID == o }) {
				return o
			}
			return rows[0].ID
		}),
	}
}

func agentSettings(m *model) ggui.Widget {
	return page(
		// What waits for approval goes first.
		heldSecretsCard(m),
		newAgentPage(m).view(),
		everyAgentSection(m),
	)
}

func (pg *agentPage) view() ggui.Widget {
	m := pg.m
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
	name, note := ggui.State(""), ggui.State("")
	return ggui.Remount(shape, func(ggui.Build, string) ggui.Widget {
		groups := agentDraftGroups(signal.Peek(m.settings.AgentDraft))
		list := func(inline bool) ggui.Widget {
			var ready, missing []ggui.Widget
			for _, g := range groups {
				item := pg.group(g, inline)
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
			return widget.Column(append(out, pg.addAgent(name, note, !inline), pg.presets(note))...).Gap(pick[float64](inline, pageGap, 20)).Stretch()
		}
		detail := ggui.Remount(pg.shown, func(_ ggui.Build, id int) ggui.Widget {
			for _, r := range signal.Peek(m.settings.AgentDraft) {
				if r.ID == id {
					return pg.editor(r, true)
				}
			}
			return widget.EmptyBox()
		})
		return listBeside(list(false), detail, list(true))
	})
}

// addAgent adds an agent by a name typed, and opens it.
func (pg *agentPage) addAgent(name, note *ggui.StateValue[string], compact bool) ggui.Widget {
	add := func() {
		id, err := pg.m.addAgent(strings.TrimSpace(signal.Peek(name)))
		if err != nil {
			signal.Set(note, err.Error())
			return
		}
		signal.Set(name, "")
		signal.Set(note, "")
		signal.Set(pg.open, id)
	}
	return card(
		addField(T("Add an agent"), T("Any program that runs in a terminal, by a name sessions start it with."),
			"name", T("New agent name"), name, note, add, compact),
	)
}

// presets are the well-known ACP agents, each to add with a tap.
func (pg *agentPage) presets(note *ggui.StateValue[string]) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	rows := signal.Peek(pg.m.settings.AgentDraft)
	list := agentspec.ACPPresets()
	items := make([]ggui.Widget, 0, len(list)+1)
	items = append(items, widget.Box(widget.Column(
		widget.Text(T("ACP presets")).Size(13).Weight(ggui.WeightMedium),
		muted(widget.Text(T("Quick-add well-known ACP CLIs with their recommended command, version, and sandbox settings.")).Size(11.5)),
	).Gap(2).Stretch()).Pad(10, 14))
	for _, preset := range list {
		title := []ggui.Widget{widget.Text(preset.Label).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()}
		if preset.Installed() {
			title = append(title, widget.Box(widget.Text(T("Installed")).Size(10.5).Color(skin.Muted)).
				Fill(skin.Surface2).Radius(999).Pad(1, 7))
		}
		var action ggui.Widget
		if slices.ContainsFunc(rows, func(r agentDraft) bool { return !r.IsProfile && strings.TrimSpace(r.Agent) == preset.ID }) {
			action = muted(widget.Text(T("Already added")).Size(11.5).NoWrap())
		} else {
			action = ui.Button(T("Add"), func(turn ggui.UI) {
				id, err := pg.m.addACPPreset(preset.ID)
				if err != nil {
					turn.Set(note, err.Error())
					return
				}
				turn.Set(note, "")
				turn.Set(pg.open, id)
			}).Outline().Pad(4, 10).Radius(6).Name(Tf("Add %s preset", preset.ID))
		}
		items = append(items, widget.Box(widget.Row(
			widget.Expanded(widget.Column(
				widget.Row(title...).Gap(6).Align(widget.AlignCenter),
				muted(widget.Text(agentspec.JoinArgs(preset.Command)).Size(11.5).Style(mono).NoWrap().Ellipsis()),
			).Gap(2).Stretch()),
			action,
		).Gap(10).Align(widget.AlignCenter)).Pad(8, 14))
	}
	return card(items...)
}

// group is an agent's line in the list with its profiles' under it.
func (pg *agentPage) group(g agentEntry, inline bool) ggui.Widget {
	lines := []ggui.Widget{pg.line(g.agent, inline)}
	for _, p := range g.profiles {
		lines = append(lines, widget.Box(pg.line(p, inline)).Pad(0, 0, 0, 22))
	}
	return widget.Box(widget.Column(lines...).Gap(2).Stretch()).Pad(4, 8)
}

// line is a row of the draft in the list: its avatar, its name, a summary
// of its settings and, for an agent, whether it is offered. Inline, tapped,
// it unfolds its settings under it; otherwise it is the one shown beside
// the list.
func (pg *agentPage) line(r agentDraft, inline bool) ggui.Widget {
	m, id := pg.m, r.ID
	glyph := agentGlyph(r.Agent, skin.Muted).Size(15)
	if r.IsProfile {
		glyph = icon("layers").Size(13).Color(skin.Muted)
	}
	name := ggui.Derived(func(ggui.Read) string {
		d := m.agentRow(id)
		return pick(d.IsProfile, d.Profile, d.Agent)
	})
	label := []ggui.Widget{
		draftAvatarFace(m, id, pick[float64](r.IsProfile, 17, 20), glyph),
		widget.TextOf(name).Size(pick(r.IsProfile, 13, 13.5)).Weight(pick(r.IsProfile, ggui.WeightRegular, ggui.WeightMedium)).NoWrap(),
		widget.Expanded(ggui.Reactive(func() ggui.Widget {
			return widget.Text(draftSummary(m.agentRow(id))).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
		})),
	}
	called := Tf("%s settings", r.target())
	row := func(button ggui.Widget) ggui.Widget {
		if r.IsProfile {
			return button
		}
		return widget.Row(widget.Expanded(button), agentOffered(m, id, r.Agent)).Gap(10).Align(widget.AlignCenter)
	}
	if !inline {
		chosen := ggui.Map(pg.shown, func(s int) bool { return s == id })
		return row(listItem(widget.Row(label...).Gap(10).Align(widget.AlignCenter), chosen, func() { signal.Set(pg.open, id) }, called))
	}
	isOpen := ggui.Map(pg.open, func(o int) bool { return o == id })
	return widget.Column(
		row(ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(10).Align(widget.AlignCenter),
			func(turn ggui.UI) { turn.Set(pg.open, pick(turn.Peek(pg.open) == id, 0, id)) }).
			Ghost().Pad(8, 10).Radius(7).Name(called)),
		reveal(isOpen, func() ggui.Widget { return widget.Padding(pg.editor(r, false), 6, 0, 10, 0) }),
	).Stretch()
}

// target names the row as sessions start it: agent, or agent:profile.
func (d agentDraft) target() string {
	if d.IsProfile {
		return d.Agent + ":" + d.Profile
	}
	return d.Agent
}

// draftSummary is what a row sets, in short.
func draftSummary(d agentDraft) string {
	var parts []string
	if d.Protocol == agentspec.ProtocolACP {
		parts = append(parts, "ACP")
		if draftIsRemoteACP(d) {
			parts = append(parts, acpTransportBadge(d.ACPTransport))
			if ep := redactEndpointForDisplay(d.ACPEndpoint); ep != "" {
				parts = append(parts, ep)
			}
		}
	}
	if d.Model != "" {
		parts = append(parts, modelName(d.Model))
	}
	if d.Fast == "on" {
		parts = append(parts, T("Fast mode"))
	}
	if d.Permission != "" {
		parts = append(parts, permissionOptionLabel(d.Permission))
	}
	if d.Sandbox == agentspec.SandboxWorkspace || d.Sandbox == agentspec.SandboxWorkspaceSSH {
		parts = append(parts, T("Sandboxed"))
	}
	if len(parts) == 0 {
		if args := strings.TrimSpace(d.Args); args != "" {
			parts = append(parts, args)
		}
	}
	return strings.Join(parts, " · ")
}

// editor is the settings of a row of the draft, raised beside the list, or
// under its line in it.
func (pg *agentPage) editor(r agentDraft, raised bool) ggui.Widget {
	if r.IsProfile {
		return pg.profileCard(r, raised)
	}
	return pg.agentCard(r, raised)
}

// editorCard is an editor's heading over its settings.
func editorCard(head, body ggui.Widget, raised bool) ggui.Widget {
	if raised {
		return detailCard(head, body)
	}
	return widget.Box(widget.Column(head, hline(), body).Gap(12).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(10).Pad(14, 16)
}

// agentCard is an agent's own settings, which its profiles follow.
func (pg *agentPage) agentCard(a agentDraft, raised bool) ggui.Widget {
	m := pg.m
	m.ensureAgentCatalog(a.Agent)
	_, builtin := agentspec.Builtin[a.Agent]
	title := []ggui.Widget{widget.Text(a.Agent).Size(16).Weight(ggui.WeightSemibold).NoWrap()}
	if m.profileCount(a.Agent) > 0 {
		title = append(title, muted(widget.Text(T("Its profiles follow these settings, but for those they set themselves.")).Size(12)))
	}
	head := []ggui.Widget{
		avatarButton(m, a.ID, a.Agent, 32, agentGlyph(a.Agent, skin.Muted).Size(18)),
		widget.Expanded(widget.Column(title...).Gap(2).Stretch()),
	}
	if !builtin {
		head = append(head, ui.Button(T("Remove agent"), func(ggui.UI) { m.removeAgentRow(a.ID) }).Ghost().Name(Tf("Remove %s", a.Agent)))
	}
	head = append(head, ui.ButtonWith(widget.Row(icon("plus").Size(14), widget.Text(T("Add profile")).Size(12.5)).Gap(6),
		func(ggui.UI) { signal.Set(pg.open, m.addProfile(a.Agent)) }).Outline().Pad(5, 10).Radius(7).Name(Tf("Add %s profile", a.Agent)))
	return editorCard(widget.Row(head...).Gap(10).Align(widget.AlignCenter),
		agentFields(m, a, ggui.TextStyle{Font: ggui.DefaultMonoFont()}, !builtin, pg.advanced), raised)
}

// profileCard is a profile's settings: its name and description, which of
// its settings are its own, and each of them.
func (pg *agentPage) profileCard(p agentDraft, raised bool) ggui.Widget {
	m, id, target := pg.m, p.ID, p.target()
	m.ensureAgentCatalog(p.Agent)
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	nameField := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Profile })).
		Style(mono).Name(Tf("%s profile name", p.Agent))
	remove := func(ggui.UI) {
		if i := slices.IndexFunc(signal.Peek(m.settings.AgentDraft), func(r agentDraft) bool { return !r.IsProfile && r.Agent == p.Agent }); i >= 0 {
			signal.Set(pg.open, signal.Peek(m.settings.AgentDraft)[i].ID)
		}
		m.removeAgentRow(id)
	}
	head := widget.Row(
		avatarButton(m, id, target, pick[float64](raised, 32, 24), icon("layers").Size(14).Color(skin.Muted)),
		muted(widget.Text(p.Agent+":").Size(13).Style(mono)),
		widget.Box(nameField).Width(180),
		widget.Spacer(),
		ui.ButtonWith(icon("trash-2").Size(14), remove).Ghost().Pad(6).Radius(6).Name(Tf("Remove %s", target)),
	).Gap(8).Align(widget.AlignCenter)
	return editorCard(head, widget.Column(
		profileOrigin(m, id),
		compactField(T("Description"), T("Describe its specialties and when to choose it. Agents use this to select a profile when delegating work."),
			ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Description })).
				Multiline().Lines(2).Placeholder(T("For example: Reviews Go concurrency, cancellation and race conditions.")).
				Name(Tf("%s description", target))),
		modelEffortPermissionRow(m, p, target, mono, true),
		fastModeSection(m, id, p.Agent, target, true),
		claudeSettingsSection(m, id, p.Agent, target, true),
		sandboxSection(m, id, target, true),
		mcpModeSection(m, id, target, true),
		executionSwitches(m, id, target, true),
		profileServers(m, id, target),
		advancedOptionsSection(m, p, target, mono, true, false, pg.advanced),
	).Gap(12).Stretch(), raised)
}

// Inheritance -----------------------------------------------------------------

// ownSetting is a setting a profile either sets or takes from its agent.
type ownSetting struct {
	label string
	set   func(d agentDraft) bool
	clear func(d *agentDraft)
}

// ownSettings are the settings of a profile that follow its agent until it
// sets them, or add to the agent's.
func ownSettings() []ownSetting {
	text := func(label string, field func(*agentDraft) *string) ownSetting {
		return ownSetting{label,
			func(d agentDraft) bool { return strings.TrimSpace(*field(&d)) != "" },
			func(d *agentDraft) { *field(d) = "" }}
	}
	return []ownSetting{
		text(T("Model"), func(d *agentDraft) *string { return &d.Model }),
		text(T("Effort"), func(d *agentDraft) *string { return &d.Effort }),
		text(T("Planner"), func(d *agentDraft) *string { return &d.AgyOrchestratorPlanner }),
		text(T("Executor"), func(d *agentDraft) *string { return &d.AgyOrchestratorExecutor }),
		text(T("Permission"), func(d *agentDraft) *string { return &d.Permission }),
		text(T("Fast mode"), func(d *agentDraft) *string { return &d.Fast }),
		text(T("Commit signature"), func(d *agentDraft) *string { return &d.ClaudeCommitSignature }),
		text(T("AGENTS.md fallback"), func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback }),
		text(T("Auto memory"), func(d *agentDraft) *string { return &d.ClaudeAutoMemory }),
		text(T("Workspace sandbox"), func(d *agentDraft) *string { return &d.Sandbox }),
		text(T("Mako tools"), func(d *agentDraft) *string { return &d.MCPMode }),
		text(T("Agents / Models"), func(d *agentDraft) *string { return &d.AllowAgent }),
		text(T("Meta Prompts"), func(d *agentDraft) *string { return &d.AllowMetaPrompt }),
		{T("MCP servers"), func(d agentDraft) bool { return d.PickServers }, func(d *agentDraft) { d.PickServers, d.Servers = false, "" }},
		{T("Flags"), func(d agentDraft) bool { return d.ReplaceArgs || strings.TrimSpace(d.Args) != "" }, func(d *agentDraft) { d.ReplaceArgs, d.Args = false, "" }},
		text(T("Environment"), func(d *agentDraft) *string { return &d.Env }),
	}
}

// profileOrigin says which settings of the profile of row id are its own,
// and gives them all up for its agent's.
func profileOrigin(m *model, id int) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(id)
		var own []string
		for _, s := range ownSettings() {
			if s.set(d) {
				own = append(own, s.label)
			}
		}
		says := Tf("Follows %s in everything.", d.Agent)
		if len(own) > 0 {
			says = Tf("Set here: %s. The rest follows %s.", strings.Join(own, ", "), d.Agent)
		}
		line := []ggui.Widget{widget.Expanded(muted(widget.Text(says).Size(12.5)))}
		if len(own) > 0 {
			label := Tf("Follow %s in everything", d.Agent)
			line = append(line, ui.ButtonWith(widget.Text(label).Size(12.5), func(ggui.UI) { m.followAgent(id) }).
				Ghost().Pad(5, 8).Radius(6).Name(label))
		}
		return widget.Row(line...).Gap(10).Align(widget.AlignCenter)
	})
}

// followAgent gives up the settings the profile of row id has of its own.
func (m *model) followAgent(id int) {
	rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].ID == id {
			for _, s := range ownSettings() {
				s.clear(&rows[i])
			}
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
}

// unsetLabel is what a choice of the row id reads while it sets nothing: an
// agent's, def; a profile's, that it goes as its agent does, and how that
// is, which value says of the agent's row, unless it is "". Reactive.
func (m *model) unsetLabel(id int, def string, value func(agent agentDraft) string) string {
	rows := signal.Get(m.settings.AgentDraft)
	i := slices.IndexFunc(rows, func(r agentDraft) bool { return r.ID == id })
	if i < 0 || !rows[i].IsProfile {
		return def
	}
	for _, r := range rows {
		if !r.IsProfile && r.Agent == rows[i].Agent {
			if v := value(r); v != "" {
				return Tf("As %s · %s", r.Agent, v)
			}
		}
	}
	return Tf("As %s", rows[i].Agent)
}

// unsetChoice is build with what unsetLabel says, built again once that
// changes.
func (m *model) unsetChoice(id int, def string, value func(agent agentDraft) string, build func(unset string) ggui.Widget) ggui.Widget {
	return ggui.View(signal.Derived(func() string { return m.unsetLabel(id, def, value) }), build)
}

// Fields ----------------------------------------------------------------------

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

// agentFields are the settings of an agent, under what there is to say of
// its sign-in, its endpoint and a clash with another node's.
func agentFields(m *model, a agentDraft, mono ggui.TextStyle, showCommand bool, advancedOpen *ggui.StateValue[map[int]bool]) ggui.Widget {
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

package gui

import (
	"cmp"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Settings ▸ Agents: what goes for every agent, then the agents, each with
// its profiles under it, beside the settings of the one chosen. A profile's
// settings are its agent's wherever it sets none of its own, and say so.

// What may be open beside the agents' rows of the draft, whose IDs are over 0.
const (
	everyAgentOpen = -1
	addAgentOpen   = -2
)

// agentPage is the Agents page: which row of the draft is open, by its ID,
// and which parts of a row are unfolded.
type agentPage struct {
	m     *model
	open  *ggui.StateValue[int] // 0 for none
	folds *ggui.StateValue[map[agentPart]bool]
	// shown is what is beside the list on a wide page: what is open, or the
	// first agent while nothing is.
	shown ggui.Readable[int]
	every func(*model) ggui.Widget
}

// agentPart is a part of the settings of a row of the draft.
type agentPart struct {
	row  int
	part string
}

func newAgentPage(m *model) *agentPage {
	open := ggui.State(0)
	if t := signal.Peek(m.settings.Target); t.Section == "agents" && t.Title != "" {
		// Of this page's settings a search finds those of every agent.
		signal.Set(open, everyAgentOpen)
	}
	return &agentPage{
		m: m, open: open, folds: ggui.State(map[agentPart]bool{}), every: everyAgentSettings,
		shown: ggui.Derived(func(read ggui.Read) int {
			rows, o := read.Get(m.settings.AgentDraft), read.Get(open)
			if o < 0 || len(rows) == 0 || slices.ContainsFunc(rows, func(r agentDraft) bool { return r.ID == o }) {
				return o
			}
			return rows[0].ID
		}),
	}
}

func agentSettings(m *model) ggui.Widget {
	pg := newAgentPage(m)
	return page(
		// What waits for approval goes first.
		heldSecretsCard(m),
		pg.view(),
	)
}

func (pg *agentPage) view() ggui.Widget {
	m := pg.m
	// The editors are rebuilt when rows come or go, not as their text is
	// typed, so a field keeps its focus.
	// An agent whose program is not installed is listed below the ones that
	// can start.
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
	return ggui.Remount(shape, func(ggui.Build, string) ggui.Widget {
		groups, _ := withoutCloud(agentDraftGroups(signal.Peek(m.settings.AgentDraft)))
		list := func(inline bool) ggui.Widget {
			ready := []ggui.Widget{pg.item(everyAgentOpen, inline, T("Every agent"), []ggui.Widget{
				widget.Box(widget.Center(icon("layers").Size(15).Color(skin.Muted))).Width(20),
				widget.Expanded(widget.Text(T("Every agent")).Size(13.5).Weight(ggui.WeightMedium).NoWrap()),
			})}
			var missing []ggui.Widget
			for _, g := range groups {
				item := pg.group(g, inline)
				if agentReady(g.agent) {
					ready = append(ready, item)
				} else {
					missing = append(missing, item)
				}
			}
			if len(missing) > 0 {
				ready = append(ready, widget.Box(muted(widget.Text(T("Not installed")).Size(12))).Pad(12, 10, 2, 10))
				ready = append(ready, missing...)
			}
			ready = append(ready, pg.item(addAgentOpen, inline, T("Add an agent"), addLabel(T("Add an agent"))))
			return widget.Column(ready...).Gap(2).Stretch()
		}
		detail := ggui.Remount(pg.shown, func(_ ggui.Build, id int) ggui.Widget { return pg.detail(id) })
		return listBeside(list(false), detail, list(true))
	})
}

// addLabel is a line of a list that adds to it.
func addLabel(text string) []ggui.Widget {
	return []ggui.Widget{
		widget.Box(widget.Center(icon("plus").Size(14).Color(skin.Muted))).Width(20),
		widget.Expanded(muted(widget.Text(text).Size(13).NoWrap())),
	}
}

// detail is what the line of the list with id opens.
func (pg *agentPage) detail(id int) ggui.Widget {
	switch id {
	case everyAgentOpen:
		return pg.every(pg.m)
	case addAgentOpen:
		return pg.addAgent()
	}
	for _, r := range signal.Peek(pg.m.settings.AgentDraft) {
		if r.ID == id {
			if r.IsProfile {
				return pg.profileCard(r)
			}
			return pg.agentCard(r)
		}
	}
	return widget.EmptyBox()
}

// addAgent adds an agent by a name typed, or a well-known ACP agent, and
// opens it.
func (pg *agentPage) addAgent() ggui.Widget {
	name, note := ggui.State(""), ggui.State("")
	added := func(id int, err error) {
		if err != nil {
			signal.Set(note, err.Error())
			return
		}
		signal.Set(name, "")
		signal.Set(note, "")
		signal.Set(pg.open, id)
	}
	return section("",
		card(addField(T("Add an agent"), T("Any program that runs in a terminal, by the name sessions start it with."),
			"name", T("New agent name"), name, note, func() { added(pg.m.addAgent(strings.TrimSpace(signal.Peek(name)))) }, false)),
		pg.presets(added),
	)
}

// presets are the well-known ACP agents, each to add with a tap.
func (pg *agentPage) presets(added func(id int, err error)) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	rows := signal.Peek(pg.m.settings.AgentDraft)
	list := agentspec.ACPPresets()
	items := make([]ggui.Widget, 0, len(list))
	for _, preset := range list {
		title := []ggui.Widget{widget.Text(preset.Label).Size(13.5).NoWrap().Ellipsis()}
		if preset.Installed() {
			title = append(title, badge(T("Installed"), skin.DotRunning))
		}
		var action ggui.Widget
		if slices.ContainsFunc(rows, func(r agentDraft) bool { return !r.IsProfile && strings.TrimSpace(r.Agent) == preset.ID }) {
			action = muted(widget.Text(T("Already added")).Size(12).NoWrap())
		} else {
			action = ui.Button(T("Add"), func(ggui.UI) { added(pg.m.addACPPreset(preset.ID)) }).Outline().Name(Tf("Add %s preset", preset.ID))
		}
		items = append(items, widget.Box(widget.Row(
			widget.Expanded(widget.Column(
				widget.Row(title...).Gap(8).Align(widget.AlignCenter),
				muted(widget.Text(agentspec.JoinArgs(preset.Command)).Size(12).Style(mono).NoWrap().Ellipsis()),
			).Gap(3).Stretch()),
			action,
		).Gap(16).Align(widget.AlignCenter)).Pad(10, 16))
	}
	return section(T("ACP presets"), card(items...),
		footnote(T("With the command, version and sandbox each works best with.")))
}

// group is an agent's line in the list, and on a branch under it its
// profiles' and the one that adds to them.
func (pg *agentPage) group(g agentEntry, inline bool) ggui.Widget {
	a := g.agent
	if !agentReady(a) && len(g.profiles) == 0 {
		return pg.line(a, inline)
	}
	add := ui.ButtonWith(widget.Row(addLabel(T("New profile"))...).Gap(8).Align(widget.AlignCenter),
		func(ggui.UI) { signal.Set(pg.open, pg.m.addProfile(a.Agent)) }).
		Ghost().Start().Pad(6, 10).Radius(7).Name(Tf("Add %s profile", a.Agent))
	under := make([]ggui.Widget, 0, len(g.profiles)+1)
	for _, p := range g.profiles {
		under = append(under, pg.line(p, inline))
	}
	return widget.Column(
		pg.line(a, inline),
		surface.Widget(&branch{child: widget.Column(append(under, add)...).Gap(1).Stretch()}),
	).Gap(2).Stretch()
}

// branch stands its child in from the line above it, a rule down its side.
type branch struct {
	child ggui.Widget
	line  color.Color
}

const branchIndent = 24

func (b *branch) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	b.line = skin.BorderAccent.Resolve(env)
	w := max(c.MaxW-branchIndent, 0)
	h := ggui.MeasureWidget(b.child, ggui.Constraints{MinW: w, MaxW: w, MaxH: c.MaxH}, env).H
	return c.Constrain(ggui.Sz(c.MaxW, h))
}

func (b *branch) Paint(dst *ggui.Canvas, r ggui.Rect) {
	// Under the middle of the agent's avatar.
	dst.FillRect(ggui.Rct(r.Origin.Add(ggui.Pt(19, 0)), ggui.Sz(1, r.Size.H)), b.line)
	dst.Paint(b.child, ggui.Rct(r.Origin.Add(ggui.Pt(branchIndent, 0)), ggui.Sz(r.Size.W-branchIndent, r.Size.H)))
}

// line is a row of the draft in the list: its avatar and its name, over what
// a profile sets of its own.
func (pg *agentPage) line(r agentDraft, inline bool) ggui.Widget {
	m, id := pg.m, r.ID
	glyph := agentGlyph(r.Agent, skin.Muted).Size(16)
	if r.IsProfile {
		glyph = icon("layers").Size(14).Color(skin.Muted)
	}
	text := ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(id)
		label := pick(d.IsProfile, d.Profile, d.Agent)
		if d.IsProfile && isCloudTarget(d.Agent) {
			label = T("claude cloud") + " · " + d.Profile
		}
		name := widget.Text(label).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()
		if !d.IsProfile && !draftOffered(d) {
			name = name.Color(skin.Muted)
		}
		lines := []ggui.Widget{name}
		if sum := draftSummary(d); sum != "" {
			lines = append(lines, muted(widget.Text(sum).Size(12).NoWrap().Ellipsis()))
		}
		return widget.Column(lines...).Gap(1).Stretch()
	})
	return pg.item(id, inline, Tf("%s settings", r.target()), []ggui.Widget{
		widget.Box(widget.Center(draftAvatarFace(m, id, 20, glyph))).Width(20),
		widget.Expanded(text),
		pg.defaultBadge(id),
	})
}

// defaultBadge marks the agent or profile sessions start with.
func (pg *agentPage) defaultBadge(id int) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		if d := pg.m.agentRow(id); d.target() == signal.Get(pg.m.Prefs).DefaultAgent {
			return badge(T("Default"), skin.AccentBright)
		}
		return widget.EmptyBox()
	})
}

// item is a line of the list. Inline, tapped, it unfolds what it opens under
// it; otherwise that is beside the list.
func (pg *agentPage) item(id int, inline bool, called string, label []ggui.Widget) ggui.Widget {
	if !inline {
		chosen := ggui.Map(pg.shown, func(s int) bool { return s == id })
		return listItem(widget.Row(label...).Gap(8).Align(widget.AlignCenter), chosen, func() { signal.Set(pg.open, id) }, called)
	}
	isOpen := ggui.Map(pg.open, func(o int) bool { return o == id })
	return widget.Column(
		ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(8).Align(widget.AlignCenter),
			func(turn ggui.UI) { turn.Set(pg.open, pick(turn.Peek(pg.open) == id, 0, id)) }).
			Ghost().Start().Pad(8, 10).Radius(7).Name(called),
		reveal(isOpen, func() ggui.Widget { return widget.Padding(pg.detail(id), 8, 0, 16, 0) }),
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

// agentCard is an agent's own settings, which its profiles follow.
func (pg *agentPage) agentCard(a agentDraft) ggui.Widget {
	m := pg.m
	m.ensureAgentCatalog(a.Agent)
	_, builtin := agentspec.Builtin[a.Agent]
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	head := []ggui.Widget{
		avatarButton(m, a.ID, a.Agent, 32, agentGlyph(a.Agent, skin.Muted).Size(18)),
		widget.Text(a.Agent).Size(17).Weight(ggui.WeightSemibold).NoWrap(),
		pg.defaultBadge(a.ID),
		widget.Spacer(),
	}
	if !builtin {
		head = append(head, ui.ButtonWith(icon("trash-2").Size(14), func(ggui.UI) { m.removeAgentRow(a.ID) }).
			Ghost().Pad(6).Radius(6).Name(Tf("Remove %s", a.Agent)))
	}
	parts := []ggui.Widget{widget.Row(append(head, agentOffered(m, a.ID, a.Agent))...).Gap(8).Align(widget.AlignCenter)}
	if m.profileCount(a.Agent) > 0 {
		parts = append(parts, footnote(T("Its profiles follow these settings, but for those they set themselves.")))
	}
	parts = append(parts, agentNotes(m, a, mono)...)
	parts = append(parts,
		card(
			modelEffortPermissionRow(m, a, a.Agent, mono, false),
			fastModeSection(m, a.ID, a.Agent, a.Agent, false),
		),
		card(
			pg.claudeFold(a, a.Agent),
			pg.instructionsFold(a, a.Agent),
			pg.accessFold(a, a.Agent),
			pg.flagsFold(a, a.Agent, mono),
			pg.connectionFold(a, mono, !builtin),
		),
	)
	if a.Agent == claudeAgent {
		if _, cloud := withoutCloud(agentDraftGroups(signal.Peek(m.settings.AgentDraft))); cloud != nil {
			parts = append(parts, pg.cloudSection(cloud.agent, mono)...)
		}
	}
	return section("", append(parts, footnote(T("Changes apply to the next session.")))...)
}

// profileCard is a profile's settings: its name and description, which of
// its settings are its own, and each of them.
func (pg *agentPage) profileCard(p agentDraft) ggui.Widget {
	m, id, target := pg.m, p.ID, p.target()
	m.ensureAgentCatalog(p.Agent)
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	nameField := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Profile })).
		Style(mono).Name(Tf("%s profile name", p.Agent))
	remove := func(ggui.UI) {
		rows := signal.Peek(m.settings.AgentDraft)
		owner := p.Agent
		if isCloudTarget(owner) && slices.ContainsFunc(rows, func(r agentDraft) bool { return !r.IsProfile && r.Agent == claudeAgent }) {
			owner = claudeAgent
		}
		if i := slices.IndexFunc(rows, func(r agentDraft) bool { return !r.IsProfile && r.Agent == owner }); i >= 0 {
			signal.Set(pg.open, rows[i].ID)
		}
		m.removeAgentRow(id)
	}
	return section("",
		widget.Row(
			avatarButton(m, id, target, 32, icon("layers").Size(16).Color(skin.Muted)),
			muted(widget.Text(p.Agent+":").Size(13).Style(mono)),
			widget.Box(nameField).Width(180),
			pg.defaultBadge(id),
			widget.Spacer(),
			ui.ButtonWith(icon("trash-2").Size(14), remove).Ghost().Pad(6).Radius(6).Name(Tf("Remove %s", target)),
		).Gap(8).Align(widget.AlignCenter),
		profileOrigin(m, id),
		card(
			stackedRow(T("Description"), T("What it is good at. Agents choose whom to hand work to by it."),
				ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Description })).
					Multiline().Lines(2).Placeholder(T("For example: Reviews Go concurrency, cancellation and race conditions.")).
					Name(Tf("%s description", target))),
			modelEffortPermissionRow(m, p, target, mono, true),
			fastModeSection(m, id, p.Agent, target, true),
		),
		card(
			pg.claudeFold(p, target),
			pg.instructionsFold(p, target),
			pg.accessFold(p, target),
			pg.flagsFold(p, target, mono),
		),
		footnote(T("Changes apply to the next session.")),
	)
}

// Folds -----------------------------------------------------------------------

// fold is a part of the settings of row id in one line, what they come to
// under its title, which unfolds them.
func (pg *agentPage) fold(id int, target, glyph, title string, summary func() string, body func() ggui.Widget) ggui.Widget {
	key := agentPart{id, title}
	isOpen := ggui.Map(pg.folds, func(open map[agentPart]bool) bool { return open[key] })
	return fold{
		glyph: glyph, title: title, name: foldName(target, title), summary: summary, body: body, open: isOpen,
		toggle: func(turn ggui.UI) {
			turn.Update(pg.folds, func(open map[agentPart]bool) map[agentPart]bool {
				next := maps.Clone(open)
				next[key] = !next[key]
				return next
			})
		},
	}.view()
}

// foldName is what the line of a part of target's settings is called.
func foldName(target, title string) string { return target + " · " + title }

// claudeFold is what only claude has, for an agent that is claude's.
func (pg *agentPage) claudeFold(r agentDraft, target string) ggui.Widget {
	m := pg.m
	has := ggui.Derived(func(ggui.Read) bool {
		return m.draftCaps(r.Agent)&(protocol.CapCommitSignature|protocol.CapAgentsMDFallback|protocol.CapAutoMemory) != 0
	})
	return ggui.If(has, func() ggui.Widget {
		return pg.fold(r.ID, target, "settings", T("Claude settings"), func() string {
			on := func(def bool, field func(*agentDraft) *string) bool {
				v := m.settingOf(m.agentRow(r.ID), field)
				return v == "on" || v == "" && def
			}
			return strings.Join([]string{
				pick(on(false, func(d *agentDraft) *string { return &d.ClaudeCommitSignature }), T("Signs commits"), T("No commit signature")),
				pick(on(true, func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback }), T("reads AGENTS.md"), T("CLAUDE.md only")),
				pick(on(true, func(d *agentDraft) *string { return &d.ClaudeAutoMemory }), T("remembers projects"), T("remembers nothing")),
			}, ", ")
		}, func() ggui.Widget { return claudeSettingsSection(m, r.ID, r.Agent, target, r.IsProfile) })
	})
}

// instructionsFold shows how instructions are delivered to the agent/profile,
// which active instructions match it, and lets the user preview the assembled text.
func (pg *agentPage) instructionsFold(r agentDraft, target string) ggui.Widget {
	m := pg.m
	m.ensureInstructionsLoaded()
	return pg.fold(r.ID, target, "file-text", T("Instructions"), func() string {
		items := signal.Get(m.settings.Instructions)
		deliveries := signal.Get(m.settings.InstructionDeliveries)
		deliv, detail := agentDeliveryInfo(deliveries, r.Agent)
		matched := matchingActiveInstructions(items, r.Agent, r.Profile)
		return fmt.Sprintf("%s · %s", formatInstructionDelivery(deliv, detail), Tf("%d active", len(matched)))
	}, func() ggui.Widget {
		return agentInstructionsSection(m, r.Agent, r.Profile, target)
	})
}

// accessFold is what the sessions may reach, and who may start them.
func (pg *agentPage) accessFold(r agentDraft, target string) ggui.Widget {
	m := pg.m
	return pg.fold(r.ID, target, "shield", T("Access"), func() string {
		d := m.agentRow(r.ID)
		sandboxed := T("No sandbox")
		if v := m.settingOf(d, func(d *agentDraft) *string { return &d.Sandbox }); v != "" && v != agentspec.SandboxOff {
			sandboxed = T("Sandboxed")
		}
		servers := T("every MCP server")
		if d.PickServers {
			servers = Tf("MCP servers: %d", len(lines(d.Servers)))
		}
		starts := T("agents may start it")
		if m.settingOf(d, func(d *agentDraft) *string { return &d.AllowAgent }) == "off" {
			starts = T("agents may not start it")
		}
		return strings.Join([]string{sandboxed, servers, starts}, ", ")
	}, func() ggui.Widget {
		rows := []ggui.Widget{
			sandboxSection(m, r.ID, target, r.IsProfile),
			mcpModeSection(m, r.ID, target, r.IsProfile),
		}
		if r.IsProfile {
			rows = append(rows, profileServers(m, r.ID, target))
		}
		return ruled(append(rows, executionSwitches(m, r.ID, target, r.IsProfile))...)
	})
}

// flagsFold is the flags and the environment the sessions start with.
func (pg *agentPage) flagsFold(r agentDraft, target string, mono ggui.TextStyle) ggui.Widget {
	m := pg.m
	return pg.fold(r.ID, target, "square-terminal", T("Flags and variables"), func() string {
		d := m.agentRow(r.ID)
		var parts []string
		if args := strings.TrimSpace(d.Args); args != "" {
			parts = append(parts, args)
		} else if d.ReplaceArgs {
			parts = append(parts, T("No flags"))
		}
		if n := len(lines(d.Env)); n > 0 {
			parts = append(parts, Tf("Variables: %d", n))
		}
		return cmp.Or(strings.Join(parts, " · "), pick(r.IsProfile, Tf("As %s", r.Agent), T("None")))
	}, func() ggui.Widget { return flagsSection(m, r.ID, target, mono, r.IsProfile) })
}

// connectionFold is how Mako reaches the agent's sessions.
func (pg *agentPage) connectionFold(a agentDraft, mono ggui.TextStyle, custom bool) ggui.Widget {
	m := pg.m
	return pg.fold(a.ID, a.Agent, "network", T("Connection"), func() string { return connectionSummary(m.agentRow(a.ID)) }, func() ggui.Widget {
		return ruled(
			commandSection(m, a.ID, a.Agent, mono, custom),
			acpProtocolSection(m, a.ID, a.Agent, mono),
		)
	})
}

// cloudSection is the settings of Claude Code's cloud sessions, c, on
// claude's page under a title of their own: to the user they are claude
// somewhere else, not another agent.
func (pg *agentPage) cloudSection(c agentDraft, mono ggui.TextStyle) []ggui.Widget {
	m := pg.m
	return []ggui.Widget{
		widget.Box(widget.Row(
			avatarButton(m, c.ID, c.Agent, 32, agentGlyph(c.Agent, skin.Muted).Size(18)),
			widget.Text(T("claude cloud")).Size(17).Weight(ggui.WeightSemibold).NoWrap(),
			widget.Spacer(),
			agentOffered(m, c.ID, c.Agent),
		).Gap(8).Align(widget.AlignCenter)).Pad(20, 0, 0, 0),
		card(
			modelEffortPermissionRow(m, c, c.Agent, mono, false),
			prefSwitch(m, T("Attach pictures and larger files"),
				T("They go on a temporary branch of the project's GitHub repository, which mako deletes after a day. Only private repositories are used, never public ones."),
				func(p *prefs) *bool { return &p.CloudFiles }),
			pg.accessFold(c, c.Agent),
			pg.flagsFold(c, c.Agent, mono),
			pg.connectionFold(c, mono, false),
		),
	}
}

// connectionSummary is how Mako reaches d's sessions.
func connectionSummary(d agentDraft) string {
	switch d.Protocol {
	case agentspec.ProtocolACP:
		return strings.Join([]string{"ACP", acpTransportBadge(d.ACPTransport)}, " · ")
	case agentspec.ProtocolOMPRPC:
		return T("OMP native RPC")
	}
	return T("Terminal (PTY)")
}

// settingOf is a setting of d, a profile's its agent's while it sets none.
func (m *model) settingOf(d agentDraft, field func(*agentDraft) *string) string {
	if v := *field(&d); v != "" || !d.IsProfile {
		return v
	}
	for _, r := range signal.Get(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == d.Agent {
			return *field(&r)
		}
	}
	return ""
}

// draftCaps is what the program agent name now names can be started with.
func (m *model) draftCaps(name string) uint32 {
	return draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), name)
}

// setApart names the profiles of the agent of row id that have a value of
// their own for a setting, for its row to say that a change passes them by.
func (m *model) setApart(id int, field func(*agentDraft) *string) string {
	rows := signal.Get(m.settings.AgentDraft)
	i := slices.IndexFunc(rows, func(r agentDraft) bool { return r.ID == id })
	if i < 0 || rows[i].IsProfile {
		return ""
	}
	var names []string
	for _, r := range rows {
		if r.IsProfile && r.Agent == rows[i].Agent && *field(&r) != "" {
			names = append(names, r.Profile)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return Tf("Set apart in %s.", strings.Join(names, ", "))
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
		text(T("Permission mode"), func(d *agentDraft) *string { return &d.Permission }),
		text(T("Fast mode"), func(d *agentDraft) *string { return &d.Fast }),
		text(T("Commit signature"), func(d *agentDraft) *string { return &d.ClaudeCommitSignature }),
		text(T("AGENTS.md fallback"), func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback }),
		text(T("Auto memory"), func(d *agentDraft) *string { return &d.ClaudeAutoMemory }),
		text(T("Workspace sandbox"), func(d *agentDraft) *string { return &d.Sandbox }),
		text(T("Mako tools"), func(d *agentDraft) *string { return &d.MCPMode }),
		text(T("Agents may start it"), func(d *agentDraft) *string { return &d.AllowAgent }),
		text(T("Meta prompts may start it"), func(d *agentDraft) *string { return &d.AllowMetaPrompt }),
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

// everyAgentSettings is what goes for every agent, whichever is started.
func everyAgentSettings(m *model) ggui.Widget {
	sleeps := ggui.Map(m.Prefs, func(p prefs) bool { return p.SleepIdle })
	sleepAfter := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.Prefs).SleepAfter) },
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs { p.SleepAfter = int(v); return p.normalized() })
		},
	)
	return section(T("Every agent"),
		builtinMCPCard(m),
		instructionsSummaryCard(m),
		card(
			handoffBudgetRow(m),
			prefSwitch(m, T("Put idle agents to sleep"), T("Frees memory. The conversation resumes when you open it."),
				func(p *prefs) *bool { return &p.SleepIdle }),
			rowsUnder(sleeps, row(T("After"), T("Minutes at rest."),
				widget.Box(ui.NumberInput(sleepAfter).Range(minSleepAfter, maxSleepAfter).Step(1).Name(T("Minutes before sleep")).BindDisabled(ggui.Not(sleeps))).Width(numberWidth))),
			isolateHomeRow(m),
		),
		messageLinksCard(m),
		startLinksCard(m),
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

// withoutCloud is groups with Claude Code's cloud sessions, returned as cloud,
// under claude: their settings are on its page, and their profiles, if any,
// after its own. With no claude they stay an agent of their own.
func withoutCloud(groups []agentEntry) (rest []agentEntry, cloud *agentEntry) {
	at := slices.IndexFunc(groups, func(g agentEntry) bool { return isCloudTarget(g.agent.Agent) })
	if at < 0 || !slices.ContainsFunc(groups, func(g agentEntry) bool { return g.agent.Agent == claudeAgent }) {
		return groups, nil
	}
	cloud = &groups[at]
	for i, g := range groups {
		if i == at {
			continue
		}
		if g.agent.Agent == claudeAgent {
			g.profiles = slices.Concat(g.profiles, cloud.profiles)
		}
		rest = append(rest, g)
	}
	return rest, cloud
}

// draftOffered is whether new sessions can start the agent d. Until the user
// sets it, it follows whether the program is installed, as its command now
// reads.
func draftOffered(d agentDraft) bool {
	switch d.Enabled {
	case "on":
		return true
	case "off":
		return false
	}
	return draftInstalled(d)
}

// agentOffered is the switch of draftOffered.
func agentOffered(m *model, id int, name string) ggui.Widget {
	on := ggui.Bind(func(ggui.Read) bool { return draftOffered(m.agentRow(id)) }, func(turn ggui.UI, v bool) {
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

// agentNotes are what there is to say of an agent: of its sign-in, its
// endpoint and a clash with another node's.
func agentNotes(m *model, a agentDraft, mono ggui.TextStyle) []ggui.Widget {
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
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(10, 14)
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
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(10, 14)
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
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(10).Pad(10, 14)
	}))
	return children
}

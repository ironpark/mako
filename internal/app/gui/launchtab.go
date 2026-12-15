package gui

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// isShellTarget reports whether target launches a plain shell rather than an
// AI agent.
func isShellTarget(target string) bool {
	agent, _ := agentspec.SplitTarget(target)
	return agent == "shell"
}

// sessionAgentTargets removes plain shell targets from the choices offered
// when creating a new agent session.
func sessionAgentTargets(targets []string) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		if !isShellTarget(t) {
			out = append(out, t)
		}
	}
	return out
}

// A new session starts in a tab of its own, as a conversation does in a
// chat app: the tab asks what to work on, over a box like a session's
// composer, whose bar picks the folder, the node, the agent, a team and a
// worktree. What is typed in it is the agent's first prompt, given as it
// starts; the session then takes the tab's place. Each New session opens
// another such tab, with what it picks of its own; none is written down
// with the workspace.

// launchPrefix begins a new session's tab's ID, a number after it.
const launchPrefix = "new\x00"

// isLaunchTab reports whether a tab is a new session's.
func isLaunchTab(id string) bool { return strings.HasPrefix(id, launchPrefix) }

// launchState is what a new session's tab picks, and why the session it
// started did not start. UI goroutine.
type launchState struct {
	Form     *ggui.StateValue[newSession]
	Err      *ggui.StateValue[string]
	Starting *ggui.StateValue[bool]
	Models   launchModelState
	Skills   launchSkillState
}

// launchOf is the state of new session's tab id, made for one it has none
// of yet.
func (m *model) launchOf(id string) *launchState { return m.sessions.launchOf(id) }

// newLaunch opens a new session's tab for f, in the current pane, and
// shows it.
func (m *model) newLaunch(f newSession) (string, *launchState) {
	id, l := m.sessions.nextLaunch(f)
	m.showTab(id)
	return id, l
}

// launchShown is the state of the new session's tab shown, nil when the
// tab shown is not one.
func (m *model) launchShown() *launchState {
	if id := m.layout.peekActiveTab(); isLaunchTab(id) {
		return m.launchOf(id)
	}
	return nil
}

// launchTabFace is a new session's tab in a pane's bar.
func launchTabFace(m *model, id string, selected, focused bool) ggui.Widget {
	fg := pick(selected, skin.Fg, skin.Muted)
	return ui.EditorTab(T("New session"), func() { m.showTab(id) }).
		Icon(icon("plus").Size(14).Color(fg)).
		MaxLabelWidth(168).Selected(selected).Current(focused).
		OnClose(func() { m.closeLaunch(id) }).CloseName(T("Close New session"))
}

// setAgent picks the new session's agent. Agents picked to compare with
// another go with it: a race of the new one is picked again.
func (l *launchState) setAgent(target string) {
	f := ggui.Peek(l.Form)
	if f.Agent != target {
		f.Agent, f.RaceTargets, f.Model = target, nil, ""
		l.Models.reset()
		l.Form.Set(f)
	}
}

// closeLaunch closes new session's tab id, forgetting what it held.
func (m *model) closeLaunch(id string) {
	m.closeTab(id)
	m.sessions.deleteLaunch(id)
}

// launchView is what new session's tab id shows: a greeting, and under it
// the box that starts the session.
func launchView(m *model, id string) ggui.Widget {
	l := m.launchOf(id)
	greeting := widget.Center(widget.Column(
		ggui.Reactive(func() ggui.Widget {
			return launchAvatar(m, l.Form.Get().Agent)
		}),
		widget.Text(T("What should we work on?")).Size(22).Weight(ggui.WeightMedium),
		ggui.Reactive(func() ggui.Widget {
			f := l.Form.Get()
			where := prettyPath(f.Project)
			if where == "" {
				where = T("The node's home folder")
			}
			return muted(widget.Text(nodeName(m.sessions.nodes(), f.NodeID) + " · " + where).Size(12.5).NoWrap().Ellipsis())
		}),
	).Gap(12).Align(widget.AlignCenter))
	return widget.Column(widget.Expanded(greeting), launchBox(m, id, l)).Stretch()
}

// launchBox is the box a new session starts from: where it runs over the
// prompt, and the agent and the button that starts it under it.
func launchBox(m *model, id string, l *launchState) ggui.Widget {
	prompt := l.Form.Field(func(f *newSession) *string { return &f.Prompt })
	agent := ggui.Bind(l.Form.Field(func(f *newSession) *string { return &f.Agent }).Get, l.setAgent)
	worktree := l.Form.Field(func(f *newSession) *bool { return &f.Worktree })
	branch := l.Form.Field(func(f *newSession) *string { return &f.Branch })
	where := ggui.Derived(func() launchWhere {
		f := l.Form.Get()
		return launchWhere{f.NodeID, f.Project, f.Agent, f.Team}
	}).WithEqual(func(a, b launchWhere) bool { return a == b })
	shell := ggui.Map(where, func(w launchWhere) bool { return w.Agent == "shell" })
	modelTarget := ggui.Derived(func() launchModelTarget {
		w, conn := where.Get(), m.sessions.conn()
		nodeID := cmp.Or(w.NodeID, conn.Self.GetId())
		mode := ompTargetProtocol(conn, m.sessions.nodes(), nodeID, w.Agent)
		if mode == "" {
			return launchModelTarget{}
		}
		target := launchModelTarget{nodeID: nodeID, agent: w.Agent, mode: mode}
		if mode == agentspec.ProtocolOMPRPC {
			target.project = w.Project
		}
		return target
	}).WithEqual(func(a, b launchModelTarget) bool { return a == b })
	targets := ggui.Derived(func() []string {
		return sessionAgentTargets(nodeTargets(m.sessions.nodes(), where.Get().NodeID, m.sessions.agents()))
	}).WithEqual(slices.Equal)
	// The agents picked to compare with, followed apart from the prompt.
	picked := ggui.Derived(func() []string { return l.Form.Get().RaceTargets }).WithEqual(slices.Equal)
	comparing := ggui.Map(picked, func(t []string) bool { return len(t) > 0 })
	pickerTarget := ggui.Derived(func() launchModelTarget {
		if comparing.Get() {
			return launchModelTarget{}
		}
		return modelTarget.Get()
	}).WithEqual(func(a, b launchModelTarget) bool { return a == b })
	modelAvailable := ggui.Derived(func() bool {
		return pickerTarget.Get() != (launchModelTarget{}) && !l.Starting.Get()
	}).WithEqual(func(a, b bool) bool { return a == b })
	skillTarget := ggui.Derived(func() launchSkillTarget {
		target := pickerTarget.Get()
		if target.nodeID == "" || !nodeSupportsRevision(m.sessions.conn(), m.sessions.nodes(), target.nodeID, protocol.RevisionOMPPrelaunchSkills) {
			return launchSkillTarget{}
		}
		return launchSkillTarget{launchModelTarget: target, project: where.Get().Project}
	}).WithEqual(func(a, b launchSkillTarget) bool { return a == b })
	skillAvailable := ggui.Derived(func() bool {
		return skillTarget.Get().nodeID != "" && !l.Starting.Get()
	}).WithEqual(func(a, b bool) bool { return a == b })
	openModel := func() {
		prompt.Set("")
		l.Err.Set("")
		l.Models.picker.open.Set(true)
	}
	openSkill := func(query string) {
		prompt.Set("")
		l.Err.Set("")
		l.Skills.picker.query.Set(query)
		l.Skills.picker.open.Set(true)
	}
	start := func() {
		if ggui.Peek(l.Starting) {
			return
		}
		draft := ggui.Peek(prompt)
		structuredOMP := ggui.Peek(modelTarget) != (launchModelTarget{})
		if structuredOMP {
			if _, side := parseSideQuestionCommand(draft); side {
				l.Err.Set(T("Start an OMP session before asking a side question."))
				return
			}
			if isSkillPickerCommand(draft) {
				switch {
				case ggui.Peek(comparing):
					l.Err.Set(T("Clear the comparison to choose a skill"))
				case !ggui.Peek(skillAvailable):
					l.Err.Set(T("Update Mako to browse OMP skills."))
				default:
					openSkill("")
				}
				return
			}
		}
		if isModelCommand(draft) && structuredOMP {
			if ggui.Peek(comparing) {
				l.Err.Set(T("Clear the comparison to choose a model"))
			} else {
				openModel()
			}
			return
		}
		if f := ggui.Peek(l.Form); f.Model != "" && ggui.Peek(pickerTarget) == (launchModelTarget{}) {
			l.Err.Set(T("The selected node no longer supports the OMP model picker."))
			return
		}
		m.submitLaunch(id)
	}
	suggestion, claim, key := launchCommandMenu(prompt, modelAvailable, skillAvailable, openModel, openSkill)
	var promptInput *widget.TextInputWidget
	field := ggui.View(shell, func(sh bool) ggui.Widget {
		editor := launchField(m, prompt, sh, start, claim, key)
		promptInput = editor.Input()
		return panePrimaryFocus(m, composerField(editor))
	})
	// The accounts' quotas are read as the tab opens, and again once the
	// window connects, so the warning below needs no visit to Account usage.
	connected := ggui.Map(m.sessions.Conn, func(c connState) bool { return c.OK })
	autoRefresh := ggui.Map(m.Prefs, func(p prefs) bool { return p.AccountUsageAutoRefresh })
	ggui.Effect(func() ggui.Cleanup {
		if connected.Get() {
			if autoRefresh.Get() {
				m.loadAccountUsage(false)
			} else {
				m.loadAccountUsageCached()
			}
		}
		return nil
	})
	agents := borderless(ui.Select(agent).BindOptions(targets).Format(targetLabel).Name(T("Agent")))
	models := launchModelPicker(m, id, l, pickerTarget, modelAvailable)
	skills := launchSkillPicker(m, id, l, skillTarget, skillAvailable, func(name string) {
		prefillSkillDraft(promptInput, prompt, name)
		l.Err.Set("")
	})
	gitToggle := ui.Tooltip(ui.ButtonWith(ggui.View(worktree, func(on bool) ggui.Widget {
		return widget.Row(icon("git-branch").Size(14).Color(pick(on, skin.AccentBright, skin.Muted)),
			widget.Text(T("Worktree")).Size(12.5).Color(pick(on, skin.Fg, skin.Muted)).NoWrap()).Gap(5).Align(widget.AlignCenter)
	}), func() { worktree.Set(!ggui.Peek(worktree)) }).Ghost().Pad(4, 8).Radius(8).Name(T("Work in a new worktree")),
		T("A worktree of the folder's repository, beside it, on a new branch: agents in one repository then keep out of each other's files."))
	location := widget.Wrap(folderMenu(m, l, where), nodeMenu(m, l, where)).Gap(4).RunGap(4).Align(widget.AlignCenter)
	top := widget.Row(widget.Expanded(location), gitToggle).Gap(4).Align(widget.AlignCenter)
	// A race names each agent's branch itself, so it asks for none.
	branchRow := ggui.If(comparing, func() ggui.Widget {
		return widget.Box(muted(widget.Text(T("Each compared agent works in a new worktree, on a branch of its own named after it.")).Size(12))).Pad(0, 6)
	}).ElseIf(worktree, func() ggui.Widget {
		return widget.Box(ui.TextField(branch).Placeholder(T("Branch, such as agent/fix-login. Empty names one after the repository")).Name(T("Branch")).
			OnSubmit(func(string) { start() })).Pad(0, 4)
	})
	hasErr := ggui.Map(l.Err, func(s string) bool { return s != "" })
	errLine := reveal(hasErr, func() ggui.Widget {
		return widget.Box(widget.TextOf(l.Err).Size(12).Color(skin.DotDown)).Pad(0, 6)
	})
	// It reads what the tab picks, not its prompt, so typing does not
	// rebuild it.
	quotaWarn := ggui.Reactive(func() ggui.Widget {
		agent := where.Get().Agent
		high, fallback := suggestFallbackAgent(m.AccountUsage.Data.Get(), agent, targets.Get(), m.sessions.minute())
		if !high {
			return widget.Box()
		}
		items := []ggui.Widget{
			icon("shield-alert").Size(13).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(Tf("%s is nearing its quota limit.", targetLabel(agent))).Size(12).Color(skin.DotWaiting)),
		}
		if fallback != "" {
			items = append(items, ui.Button(Tf("Switch to %s", targetLabel(fallback)), func() {
				l.setAgent(fallback)
			}).Ghost().Pad(2, 8).Radius(6))
		}
		return widget.Box(widget.Row(items...).Gap(6).Align(widget.AlignCenter)).Pad(2, 6)
	})
	options := widget.Wrap(agents, models, skills,
		launchCompareMenu(m, l, where, targets, picked),
		launchTeamMenu(m, l, where, comparing),
	).Gap(6).RunGap(4).Align(widget.AlignCenter)
	content := widget.Column(
		top,
		field,
		branchRow,
		quotaWarn,
		widget.Row(widget.Expanded(options),
			roundButton("arrow-up", T("Start session"), start, l.Starting)).Gap(6).Align(widget.AlignCenter),
		errLine,
	).Gap(6).Stretch()
	box := widget.Box(content).Fill(skin.Surface1).Border(1, skin.Border).Radius(composerRadius).Pad(8, 12, 8, 12)
	return &lane{child: widget.Box(widget.Column(suggestion, box).Stretch()).Pad(10, 0, 18, 0)}
}

// launchWhere is what a new session's tab picks besides its prompt: the
// menus are built again only when it changes, not as the prompt is typed.
type launchWhere struct{ NodeID, Project, Agent, Team string }

// folderMenu picks where the new session works: a folder its node ran
// sessions in lately, or one browsed to.
func folderMenu(m *model, l *launchState, where ggui.Readable[launchWhere]) ggui.Widget {
	return ggui.View(where, func(f launchWhere) ggui.Widget {
		name := path.Base(strings.ReplaceAll(f.Project, `\`, "/"))
		if f.Project == "" || name == "." || name == "/" {
			name = T("Home folder")
		}
		var items []ggui.Widget
		for _, dir := range m.recentFolders(f.NodeID, 8) {
			items = append(items, ui.MenuItem(checked(prettyPath(dir), dir == f.Project), func() { l.setProject(dir) }))
		}
		if len(items) > 0 {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items, ui.MenuItem(T("Browse…"), func() { m.browseLaunchFolder(l) }))
		return dropMenu("folder", name, false, 320, T("Working directory"), items...)
	})
}

// nodeMenu picks the environment (local machine, mesh node, or remote SSH host)
// where the new session runs, and offers quick access to adding an SSH host.
func nodeMenu(m *model, l *launchState, where ggui.Readable[launchWhere]) ggui.Widget {
	ids := reachableNodeIDs(m)
	return ggui.Reactive(func() ggui.Widget {
		ids, f, nodes, sshHosts := ids.Get(), where.Get(), m.sessions.nodes(), m.settings.SSHHosts.Get()
		selectNode := func(id string) {
			f := ggui.Peek(l.Form)
			if f.NodeID != id {
				f.NodeID, f.Project, f.RaceTargets, f.Model = id, m.launchProject(id), nil, ""
				if isShellTarget(f.Agent) {
					f.Agent = m.defaultSessionAgent(id)
				}
				l.Models.reset()
				l.Form.Set(f)
			}
		}

		items := make([]ggui.Widget, 0, len(ids)+len(sshHosts)+3)
		shown := map[string]bool{}
		for _, id := range ids {
			nodeID := id
			shown[nodeID] = true
			label := nodeName(nodes, nodeID)
			if n, ok := nodeIn(nodes, nodeID); ok && n.GetSource() == "self" {
				label = Tf("%s (Local)", label)
			} else if n, ok := nodeIn(nodes, nodeID); ok && n.GetSource() == "ssh" {
				label = Tf("%s (SSH)", label)
			}
			items = append(items, ui.MenuItem(checked(label, nodeID == f.NodeID), func() { selectNode(nodeID) }))
		}
		// Also list offline or disabled SSH hosts so users can connect them right from the environment picker.
		for _, h := range sshHosts {
			host := h
			nodeID := host.NodeID()
			if shown[nodeID] {
				continue
			}
			status := T("offline")
			if host.Disabled {
				status = T("disconnected")
			} else if n, ok := nodeIn(nodes, nodeID); ok && n.GetLink() == protocol.LinkLinking {
				status = T("connecting…")
			}
			label := Tf("%s (SSH · %s)", host.DisplayName(), status)
			items = append(items, ui.MenuItem(label, func() {
				if host.Disabled {
					m.setSSHHostDisabled(host.ID, false)
				} else if n, ok := nodeIn(nodes, nodeID); ok {
					m.relink(n)
				}
			}))
		}
		if len(items) > 0 {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items,
			ui.MenuItem(T("Add SSH host…"), func() {
				m.openAddSSHHost(func(nodeID string) {
					// Pre-select the newly added SSH host once it comes online or in the picker.
					if n, ok := nodeIn(m.sessions.peekNodes(), nodeID); ok && reachable(n) {
						selectNode(nodeID)
					}
				})
			}).Icon(icon("plus").Size(14).Color(skin.Muted)),
			ui.MenuItem(T("Manage SSH hosts…"), func() { m.openSettings("nodes") }).Icon(icon("server").Size(14).Color(skin.Muted)),
		)

		glyph := "monitor"
		curLabel := nodeName(nodes, f.NodeID)
		if n, ok := nodeIn(nodes, f.NodeID); ok {
			switch n.GetSource() {
			case "self":
				glyph = "laptop"
				if len(ids) < 2 && len(sshHosts) == 0 {
					curLabel = T("Local")
				}
			case "ssh":
				glyph = "server"
			}
		} else if curLabel == "" {
			glyph = "laptop"
			curLabel = T("Local")
		}
		return dropMenu(glyph, curLabel, false, 260, T("Environment"), items...)
	})
}

// setProject sets the new session's folder; "" leaves it.
func (l *launchState) setProject(dir string) {
	if dir != "" {
		l.Form.Update(func(f newSession) newSession { f.Project = dir; return f })
	}
}

// browseLaunchFolder picks the folder of l's session: in this machine's
// own dialog for its folders, and through the daemons for another node's.
func (m *model) browseLaunchFolder(l *launchState) {
	f := ggui.Peek(l.Form)
	if f.NodeID != m.sessions.selfID() {
		m.pickFolder(l)
		return
	}
	browseInto(l.setProject, func(d platform.Dialogs) (string, error) {
		return d.PickFolder(platform.FileDialog{Title: T("Working directory"), Directory: f.Project})
	})
}

func launchCommandMenu(prompt ggui.Readable[string], models, skills ggui.Readable[bool], openModel func(), openSkill func(string)) (ggui.Widget, func(ggui.KeyEvent) bool, func(ggui.KeyEvent) bool) {
	dismissed, selected := ggui.State(""), ggui.State(0)
	ggui.Watch(prompt, func(string) { selected.Set(0) })
	items := ggui.Derived(func() []menuItem {
		draft := prompt.Get()
		query, ok := commandQuery(draft)
		if !ok || draft == dismissed.Get() {
			return nil
		}
		var list []menuItem
		if models.Get() && strings.HasPrefix(modelCommandAlias[1:], query) {
			list = append(list, menuItem{name: modelCommand, description: T("Choose a model"), take: openModel})
		}
		if skills.Get() {
			if item, ok := skillMenuItem(query, openSkill); ok {
				list = append(list, item)
			}
		}
		return list
	})
	suggestion := ggui.Reactive(func() ggui.Widget {
		list := items.Get()
		if len(list) == 0 {
			return widget.Box()
		}
		pick := min(selected.Get(), len(list)-1)
		rows := make([]ggui.Widget, len(list))
		for i, item := range list {
			rows[i] = menuRow(item, i == pick)
		}
		return widget.Box(menuPanel(widget.Column(rows...).Gap(2).Stretch())).Pad(0, 0, 6, 0)
	})
	claim := func(ev ggui.KeyEvent) bool {
		return ev.Key == ggui.KeyTab && plainKey(ev) && len(ggui.Peek(items)) > 0
	}
	key := func(ev ggui.KeyEvent) bool {
		list := ggui.Peek(items)
		if !plainKey(ev) || len(list) == 0 {
			return false
		}
		if stepPick(selected, len(list), ev.Key) {
			return true
		}
		switch ev.Key {
		case ggui.KeyEscape:
			dismissed.Set(ggui.Peek(prompt))
		case ggui.KeyEnter, ggui.KeyNumpadEnter, ggui.KeyTab:
			item := list[min(ggui.Peek(selected), len(list)-1)]
			if ev.Key != ggui.KeyTab && item.passEnter {
				return false
			}
			item.take()
		default:
			return false
		}
		return true
	}
	return suggestion, claim, key
}

// launchField is the new session's first prompt, which Enter starts it
// with: an agent's, or a command a shell gets typed at its prompt.
func launchField(m *model, prompt ggui.Binding[string], shell bool, start func(), claim, key func(ggui.KeyEvent) bool) *ui.TextFieldWidget {
	hint := T("Ask the agent anything. Enter to start")
	if shell {
		hint = T("Shell command. Enter to start")
	}
	return ui.TextField(prompt).Lines(2).Placeholder(hint).Name(T("First prompt")).
		ClaimKeys(func(ev ggui.KeyEvent) bool {
			if ev.Key == ggui.KeyTab && m.yieldKeyToKeymap(ev) {
				return true
			}
			return claim != nil && claim(ev)
		}).
		OnKey(func(ev ggui.KeyEvent) bool {
			if ev.Key == ggui.KeyTab && m.interceptKeymapTabFromWidget(ev) {
				return true
			}
			if key(ev) {
				return true
			}
			if (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter) && !ev.Mods.Shift && !ev.Mods.Alt {
				start()
				return true
			}
			return false
		})
}

// launchTeamMenu picks a team for the new session's agent to lead, started
// with it; nothing without a team to pick, or while agents are compared,
// as a race's agents lead none.
func launchTeamMenu(m *model, l *launchState, where ggui.Readable[launchWhere], comparing ggui.Readable[bool]) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		teams, f := startable(m.Prefs.Get().Teams), where.Get()
		if len(teams) == 0 || f.Agent == "shell" || comparing.Get() {
			return widget.Box()
		}
		set := func(team string) func() {
			return func() { l.Form.Update(func(f newSession) newSession { f.Team = team; return f }) }
		}
		_, on := m.teamNamed(f.Team)
		items := []ggui.Widget{ui.MenuItem(checked(T("No team"), !on), set(""))}
		for _, t := range teams {
			items = append(items, ui.MenuItem(checked(Tf("%s · %d agents", t.Name, len(t.Members)), t.Name == f.Team), set(t.Name)))
		}
		return dropMenu("users", pick(on, f.Team, T("No team")), on, 260, T("Team"), append(items, editTeamsItems(m)...)...)
	})
}

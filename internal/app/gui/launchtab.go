package gui

import (
	"cmp"
	"os"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// isShellTarget reports whether target launches a plain shell rather than an
// AI agent.
func isShellTarget(target string) bool {
	agent, _ := agentspec.SplitTarget(target)
	return agent == "shell"
}

// isCloudTarget reports whether target is Claude Code's cloud sessions, which
// a new session picks as where it runs, not as its agent.
func isCloudTarget(target string) bool {
	agent, _ := agentspec.SplitTarget(target)
	return agent == agentcli.CloudAgent
}

// sessionAgentTargets removes plain shell targets from the choices offered
// when creating a new agent session.
func sessionAgentTargets(targets []string) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		if !isShellTarget(t) && !isCloudTarget(t) {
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
// with the workspace, which is shared, but in a file of the window's own
// (launchsave.go).

// launchState is what a new session's tab picks, and why the session it
// started did not start. UI goroutine.
type launchState struct {
	Form     *ggui.StateValue[newSession]
	Err      *ggui.StateValue[string]
	Starting *ggui.StateValue[bool]
	// Placed is whether the user put it among its project's agents.
	Placed *ggui.StateValue[bool]
	// dropOver is whether files are held over the tab, to be attached.
	dropOver *ggui.StateValue[bool]
	// pasting counts the images pasted and not written yet, and
	// submitPasted is whether the session starts once they are.
	pasting      int
	submitPasted bool
	marks        imageMarks // what is drawn on the images attached
	Models       launchModelState
	Skills       launchSkillState
	Prompts      *metaPromptMenu // the meta prompts its prompt calls
	submitted    newSession      // the form whose prompt called one last
}

// launchMetaPrompts is new session's tab id, as a caller of meta prompts. It
// follows where the session starts and with which agents, not the rest of
// the form.
func (m *model) launchMetaPrompts(id string, l *launchState) metaPromptCaller {
	where := ggui.Derived(func(read ggui.Read) launchWhere {
		f := read.Get(l.Form)
		return launchWhere{f.NodeID, f.Project, f.Agent, f.Team}
	}).WithEqual(func(a, b launchWhere) bool { return a == b })
	compared := ggui.Derived(func(read ggui.Read) []string { return read.Get(l.Form).RaceTargets }).WithEqual(slices.Equal)
	return m.launchCaller(id, l, func() newSession {
		signal.Get(where)
		signal.Get(compared)
		return signal.Peek(l.Form)
	})
}

// submittedMetaPrompts is launchMetaPrompts for f, the form as it was
// submitted: all of a call is for f, and is dropped once the form is another,
// or starts a session already.
func (m *model) submittedMetaPrompts(id string, l *launchState, f newSession) metaPromptCaller {
	by := m.launchCaller(id, l, func() newSession { return f })
	open := by.alive
	by.alive = func() bool {
		return open() && !signal.Peek(l.Starting) && deepEqual(signal.Peek(l.Form), f)
	}
	return by
}

// launchCaller is new session's tab id, as a caller of meta prompts for form.
func (m *model) launchCaller(id string, l *launchState, form func() newSession) metaPromptCaller {
	prompt := l.Form.Field(func(f *newSession) *string { return &f.Prompt })
	return metaPromptCaller{
		menu: l.Prompts, draft: prompt,
		info: func() *protocol.SessionInfo {
			f := form()
			agent, profile := agentspec.SplitTarget(f.Agent)
			s := &protocol.SessionInfo{NodeId: cmp.Or(f.NodeID, signal.Get(m.sessions.Conn).Self.GetId()), Project: f.Project, Agent: agent, Profile: profile}
			switch {
			case len(raceTargetSet(f.Agent, f.RaceTargets)) >= 2:
				s.Worktree = &protocol.Worktree{} // each agent's is on a branch of its own
			case f.Worktree:
				s.Worktree = &protocol.Worktree{Branch: strings.TrimSpace(f.Branch)}
			}
			return s
		},
		// Agents compared get the same prompt, so it is for each of them.
		targets: func() []string {
			f := form()
			return raceTargetSet(f.Agent, f.RaceTargets)
		},
		alive:  func() bool { return m.sessions.peekLaunch(id) == l },
		model:  func() string { return signal.Untrack(form).Model },
		submit: func() { m.submitLaunch(id) },
		clear:  func() { signal.Set(prompt, "") },
		fail:   func(_, why string) { signal.Set(l.Err, why) },
	}
}

// formChanged stops a meta prompt called for the form as it was before f, as
// what it makes would start another session than the tab now shows.
func (l *launchState) formChanged(f newSession) {
	if !deepEqual(f, l.submitted) {
		l.stopRun()
	}
}

// stopRun stops the meta prompt called for the form, and says so.
func (l *launchState) stopRun() {
	if l.Prompts.cancel() {
		signal.Set(l.Err, T("The meta prompt was stopped, as the new session was changed. Start it again."))
	}
}

// launchOf is the state of new session's tab id, made for one it has none
// of yet.
func (m *model) launchOf(id string) *launchState { return m.sessions.launchOf(id) }

// newLaunch opens a new session's tab for f, in the current pane, and
// shows it.
func (m *model) newLaunch(f newSession) (string, *launchState) {
	id, l := m.sessions.nextLaunch(f)
	m.showTab(id)
	if m.link != nil {
		m.link.pollNow()
	}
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

// launchTabFace is a new session's tab in a pane's bar. It has no icon: a
// plus would read as the button after the tabs, which opens another.
func launchTabFace(m *model, id string, selected, focused bool) ggui.Widget {
	return ui.EditorTab(T("New session"), func() { m.showTab(id) }).
		MaxLabelWidth(168).Selected(selected).Current(focused).
		OnClose(func() { m.closeLaunch(id) }).CloseName(T("Close New session"))
}

// setAgent picks the new session's agent. Agents picked to compare with
// another go with it: a race of the new one is picked again.
func (l *launchState) setAgent(target string) {
	f := signal.Peek(l.Form)
	if f.Agent != target {
		f.Agent, f.RaceTargets, f.Model, f.Effort, f.OrchestratorPlanner, f.OrchestratorExecutor, f.Yolo = target, nil, "", "", "", "", nil
		l.Models.reset()
		signal.Set(l.Form, f)
	}
}

// setCloud has the session run in the cloud, as the agent target, or, for
// "", back on its node as local. What works in the node's folder or with
// other agents there goes.
func (l *launchState) setCloud(target, local string) {
	if target == "" {
		if isCloudTarget(signal.Peek(l.Form).Agent) {
			l.setAgent(local)
		}
		return
	}
	l.setAgent(target)
	signal.Update(l.Form, func(f newSession) newSession { f.Worktree, f.Team = false, ""; return f })
}

// taken reports whether the session starts already, with what it goes with.
// One whose meta prompt still runs does not: a change to it stops that.
func (l *launchState) taken() bool {
	return signal.Peek(l.Starting) && !signal.Peek(l.Prompts.running)
}

// attach adds the files at paths on this machine to what the first prompt
// goes with.
func (l *launchState) attach(paths []string) {
	if l.taken() {
		return
	}
	signal.Update(l.Form, func(f newSession) newSession { f.Attached = withFiles(f.Attached, paths); return f })
}

// attachments are the files the first prompt goes with, on this machine.
func (l *launchState) attachments(m *model) attachments {
	return attachments{
		paths: ggui.Derived(func(read ggui.Read) []string { return read.Get(l.Form).Attached }).WithEqual(slices.Equal),
		node:  m.sessions.selfID,
		marks: &l.marks,
		update: func(fn func([]string) []string) {
			signal.Update(l.Form, func(f newSession) newSession { f.Attached = fn(f.Attached); return f })
		},
		locked: func() bool { return signal.Peek(l.Starting) },
	}
}

// dropOnLaunch takes what is dropped on new session's tab id, at paths on this
// machine: files go with the first prompt, and a folder is where the
// session works, when it starts on this machine.
func (m *model) dropOnLaunch(id string, l *launchState, paths []string) {
	if l.taken() {
		return
	}
	signal.Set(l.Err, "")
	refused := ""
	var files []string
	for _, p := range paths {
		info, err := os.Stat(p)
		switch {
		case err != nil || !info.IsDir():
			files = append(files, p)
		case m.onThisMachine(signal.Peek(l.Form).NodeID):
			l.setProject(p)
		default:
			refused = Tf("%s is a folder; only files can be sent", baseName(p))
		}
	}
	if len(files) > 0 {
		l.stopRun() // before the files are kept, or the session starts without
	}
	if refused != "" {
		signal.Set(l.Err, strings.TrimSpace(signal.Peek(l.Err)+" "+refused))
	}
	if len(files) == 0 {
		return
	}
	l.pasting++
	m.keepScreenshots(files, func(kept []string, failed bool) {
		l.pasting--
		if m.sessions.peekLaunch(id) != l {
			return // closed meanwhile
		}
		if len(kept) > 0 {
			signal.Update(l.Form, func(f newSession) newSession { f.Attached = withFiles(f.Attached, kept); return f })
		}
		if !l.submitPasted || (!failed && l.pasting > 0) {
			return
		}
		l.submitPasted = false
		signal.Set(l.Starting, false)
		if !failed {
			m.submitLaunch(id)
		}
	})
}

// pasteOnLaunch attaches png, an image pasted in new session's tab id, once
// it is written to a file. A session asked to start meanwhile waits for it,
// and does not start without it when it cannot be written.
func (m *model) pasteOnLaunch(id string, l *launchState, png []byte) {
	if l.taken() {
		return
	}
	l.stopRun() // before the image is written, or the session starts without
	l.pasting++
	m.keepImage(png, func(path string) {
		l.pasting--
		if m.sessions.peekLaunch(id) != l {
			return // closed meanwhile
		}
		if path != "" {
			signal.Update(l.Form, func(f newSession) newSession { f.Attached = withFiles(f.Attached, []string{path}); return f })
		}
		if !l.submitPasted || path != "" && l.pasting > 0 {
			return
		}
		l.submitPasted = false
		signal.Set(l.Starting, false)
		if path != "" {
			m.submitLaunch(id)
		}
	})
}

// closeLaunch closes new session's tab id, in whichever layout has it,
// forgetting what it held.
func (m *model) closeLaunch(id string) {
	m.closeTabInKey(m.findLayoutOfTab(id), id)
	m.forgetLaunch(id)
}

// launchView is what new session's tab id shows: a greeting, and under it
// the box that starts the session.
func launchView(m *model, id string) ggui.Widget {
	l := m.launchOf(id)
	greeting := widget.Center(widget.Column(
		ggui.Reactive(func() ggui.Widget {
			return launchAvatar(m, id, signal.Get(l.Form).Agent)
		}),
		widget.Text(T("What should we work on?")).Size(22).Weight(ggui.WeightMedium),
		ggui.Reactive(func() ggui.Widget {
			f := signal.Get(l.Form)
			where := prettyPath(f.Project)
			if where == "" {
				where = T("The node's home folder")
			}
			return muted(widget.Text(nodeName(m.sessions.nodes(), f.NodeID) + " · " + where).Size(12.5).NoWrap().Ellipsis())
		}),
	).Gap(12).Align(widget.AlignCenter))
	page := widget.Column(widget.Expanded(greeting), launchBox(m, id, l)).Stretch()
	return dropOn(framed(page, l.dropOver), l.dropOver, func(d pathDrag) {
		if l.taken() {
			return
		}
		if !m.onThisMachine(d.Node) {
			signal.Set(l.Err, T("Only files on this computer can be attached to a new session."))
			return
		}
		m.dropOnLaunch(id, l, []string{d.Path})
	}, func(paths []string) { m.dropOnLaunch(id, l, paths) })
}

// launchBox is the box a new session starts from: where it runs over the
// prompt, and the agent and the button that starts it under it.
func launchBox(m *model, id string, l *launchState) ggui.Widget {
	prompt := l.Form.Field(func(f *newSession) *string { return &f.Prompt })
	agent := signal.Bind(signal.Getter(l.Form.Field(func(f *newSession) *string { return &f.Agent })), l.setAgent)
	worktree := l.Form.Field(func(f *newSession) *bool { return &f.Worktree })
	branch := l.Form.Field(func(f *newSession) *string { return &f.Branch })
	base := l.Form.Field(func(f *newSession) *string { return &f.Base })
	sessionName := l.Form.Field(func(f *newSession) *string { return &f.Name })
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		for _, path := range read.Get(l.Form).Attached {
			read.Get(l.marks.of(path).history)
		}
		m.saveLaunchesIn(launchSave)
		return nil
	})
	where := ggui.Derived(func(read ggui.Read) launchWhere {
		f := read.Get(l.Form)
		return launchWhere{f.NodeID, f.Project, f.Agent, f.Team}
	}).WithEqual(func(a, b launchWhere) bool { return a == b })
	shell := ggui.Map(where, func(w launchWhere) bool { return w.Agent == "shell" })
	agentCaps := ggui.Derived(func(read ggui.Read) launchAgentCaps {
		w := read.Get(where)
		return launchCapsFor(read.Get(m.sessions.Conn), read.Get(m.sessions.Nodes), m.cfg, w.NodeID, w.Agent)
	}).WithEqual(func(a, b launchAgentCaps) bool { return a == b })
	ompTarget := ggui.Derived(func(read ggui.Read) launchModelTarget {
		w := read.Get(where)
		conn, nodes := read.Get(m.sessions.Conn), read.Get(m.sessions.Nodes)
		nodeID := cmp.Or(w.NodeID, conn.Self.GetId())
		mode := ompTargetProtocol(conn, nodes, nodeID, w.Agent)
		if mode == "" {
			return launchModelTarget{}
		}
		target := launchModelTarget{nodeID: nodeID, agent: w.Agent, mode: mode}
		if mode == agentspec.ProtocolOMPRPC {
			target.project = w.Project
		}
		return target
	}).WithEqual(func(a, b launchModelTarget) bool { return a == b })
	modelTarget := ggui.Derived(func(read ggui.Read) launchModelTarget {
		w, c := read.Get(where), read.Get(agentCaps)
		if c.modelMode == "" {
			return launchModelTarget{}
		}
		target := launchModelTarget{nodeID: c.nodeID, agent: w.Agent, mode: c.modelMode}
		if c.modelMode == agentspec.ProtocolOMPRPC {
			target.project = w.Project
		}
		return target
	}).WithEqual(func(a, b launchModelTarget) bool { return a == b })
	targets := ggui.Derived(func(read ggui.Read) []string {
		w := read.Get(where)
		out := sessionAgentTargets(nodeTargets(read.Get(m.sessions.Nodes), w.NodeID, read.Get(m.sessions.Agents)))
		if isCloudTarget(w.Agent) {
			out = append(out, w.Agent) // picked in nodeMenu, shown here while it is
		}
		return out
	}).WithEqual(slices.Equal)
	onNode := ggui.Map(where, func(w launchWhere) bool { return !isCloudTarget(w.Agent) })
	// The agents picked to compare with, followed apart from the prompt.
	picked := ggui.Derived(func(read ggui.Read) []string { return read.Get(l.Form).RaceTargets }).WithEqual(slices.Equal)
	comparing := ggui.Map(picked, func(t []string) bool { return len(t) > 0 })
	pickerTarget := ggui.Derived(func(read ggui.Read) launchModelTarget {
		if read.Get(comparing) {
			return launchModelTarget{}
		}
		return read.Get(modelTarget)
	}).WithEqual(func(a, b launchModelTarget) bool { return a == b })
	modelAvailable := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(pickerTarget) != (launchModelTarget{}) && !read.Get(l.Starting)
	}).WithEqual(func(a, b bool) bool { return a == b })
	skillTarget := ggui.Derived(func(read ggui.Read) launchSkillTarget {
		if read.Get(comparing) {
			return launchSkillTarget{}
		}
		target := read.Get(ompTarget)
		if target.nodeID == "" || !nodeSupportsRevision(read.Get(m.sessions.Conn), read.Get(m.sessions.Nodes), target.nodeID, protocol.RevisionOMPPrelaunchSkills) {
			return launchSkillTarget{}
		}
		return launchSkillTarget{launchModelTarget: target, project: read.Get(where).Project}
	}).WithEqual(func(a, b launchSkillTarget) bool { return a == b })
	skillAvailable := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(skillTarget).nodeID != "" && !read.Get(l.Starting)
	}).WithEqual(func(a, b bool) bool { return a == b })
	openModel := func() {
		signal.Set(prompt, "")
		signal.Set(l.Err, "")
		signal.Set(l.Models.picker.open, true)
	}
	openSkill := func(query string) {
		signal.Set(prompt, "")
		signal.Set(l.Err, "")
		signal.Set(l.Skills.picker.query, query)
		signal.Set(l.Skills.picker.open, true)
	}
	start := func() {
		if signal.Peek(l.Starting) {
			return
		}
		draft := signal.Peek(prompt)
		structuredOMP := signal.Peek(ompTarget) != (launchModelTarget{})
		if structuredOMP {
			if _, side := parseSideQuestionCommand(draft); side {
				signal.Set(l.Err, T("Start an OMP session before asking a side question."))
				return
			}
			if isSkillPickerCommand(draft) {
				switch {
				case signal.Peek(comparing):
					signal.Set(l.Err, T("Clear the comparison to choose a skill"))
				case !signal.Peek(skillAvailable):
					signal.Set(l.Err, T("Update Mako to browse OMP skills."))
				default:
					openSkill("")
				}
				return
			}
		}
		if isModelCommand(draft) && signal.Peek(modelTarget) != (launchModelTarget{}) {
			if signal.Peek(comparing) {
				signal.Set(l.Err, T("Clear the comparison to choose a model"))
			} else {
				openModel()
			}
			return
		}
		if !signal.Peek(comparing) {
			f := signal.Peek(l.Form)
			if f.Model != "" && signal.Peek(pickerTarget) == (launchModelTarget{}) {
				signal.Set(l.Err, T("The selected node no longer supports model overrides."))
				return
			}
			if f.Effort != "" && !signal.Peek(agentCaps).supportsEffort {
				signal.Set(l.Err, T("The selected node no longer supports effort overrides."))
				return
			}
			if f.Yolo != nil && !signal.Peek(agentCaps).supportsYolo {
				signal.Set(l.Err, T("The selected node no longer supports YOLO overrides."))
				return
			}
		}
		m.submitLaunch(id)
	}
	prompts := m.launchMetaPrompts(id, l)
	prompts.submit = start
	m.followMetaPrompts(prompts)
	// Another folder or node has other meta prompts, and one may complete
	// for these agents that did not for those compared before.
	signal.Watch(where, func(launchWhere) { m.primeMetaPrompts(prompts) })
	signal.Watch(picked, func([]string) { m.primeMetaPrompts(prompts) })
	signal.Watch(l.Form, l.formChanged)
	suggestion, claim, key := launchCommandMenu(m, prompts, modelAvailable, skillAvailable, openModel, openSkill)
	var promptInput *widget.TextInputWidget
	field := ggui.View(shell, func(sh bool) ggui.Widget {
		editor := launchField(m, prompt, sh, start, claim, key).OnPasteImage(func(png []byte) bool {
			m.pasteOnLaunch(id, l, png)
			return true
		})
		promptInput = editor.Input()
		return panePrimaryFocus(m, composerField(m, editor))
	})
	// The accounts' quotas are read as the tab opens, and again once the
	// window connects, so the warning below needs no visit to Account usage.
	connected := ggui.Map(m.sessions.Conn, func(c connState) bool { return c.OK })
	autoRefresh := ggui.Map(m.Prefs, func(p prefs) bool { return p.AccountUsageAutoRefresh })
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if read.Get(connected) {
			if read.Get(autoRefresh) {
				m.loadAccountUsage(false)
			} else {
				m.loadAccountUsageCached()
			}
		}
		return nil
	})
	agents := borderless(ui.Select(agent).BindOptions(targets).Format(targetLabel).Name(T("Agent")))
	models := launchModelPicker(m, id, l, pickerTarget, agentCaps, modelAvailable)
	efforts := launchEffortPicker(m, l, pickerTarget, agentCaps, comparing)
	orchRoles := launchOrchestratorPicker(m, l, pickerTarget, agentCaps, comparing)
	yolo := launchYoloToggle(l, agentCaps, comparing)
	skills := launchSkillPicker(m, id, l, skillTarget, skillAvailable, func(name string) {
		prefillSkillDraft(promptInput, prompt, name)
		signal.Set(l.Err, "")
	})
	nameOpen := ggui.State(strings.TrimSpace(signal.Peek(sessionName)) != "")
	showName := ggui.Derived(func(read ggui.Read) bool {
		return !read.Get(comparing) && read.Get(nameOpen)
	}).WithEqual(func(a, b bool) bool { return a == b })
	nameToggle := ggui.If(ggui.Map(comparing, func(c bool) bool { return !c }), func() ggui.Widget {
		return ui.Tooltip(ui.ButtonWith(ggui.Reactive(func() ggui.Widget {
			cur := strings.TrimSpace(signal.Get(sessionName))
			on := signal.Get(nameOpen) || cur != ""
			label := T("Name")
			if cur != "" {
				label = cur
			}
			return widget.Row(icon("tag").Size(14).Color(pick(on, skin.AccentBright, skin.Muted)),
				widget.Text(label).Size(12.5).Color(pick(on, skin.Fg, skin.Muted)).NoWrap().Ellipsis()).Gap(5).Align(widget.AlignCenter)
		}), func(turn ggui.UI) {
			turn.Set(nameOpen, !turn.Peek(nameOpen))
		}).Ghost().Pad(4, 8).Radius(8).Name(T("Session name")),
			T("Give this session a custom name before starting it."))
	})
	gitToggle := ggui.If(onNode, func() ggui.Widget {
		return ui.Tooltip(ui.ButtonWith(ggui.View(worktree, func(on bool) ggui.Widget {
			return widget.Row(icon("git-branch").Size(14).Color(pick(on, skin.AccentBright, skin.Muted)),
				widget.Text(T("Worktree")).Size(12.5).Color(pick(on, skin.Fg, skin.Muted)).NoWrap()).Gap(5).Align(widget.AlignCenter)
		}), func(turn ggui.UI) { turn.Set(worktree, !turn.Peek(worktree)) }).Ghost().Pad(4, 8).Radius(8).Name(T("Work in a new worktree")),
			T("A worktree of the folder's repository, beside it, on a new branch: agents in one repository then keep out of each other's files."))
	})
	location := widget.Wrap(folderMenu(m, l, where), nodeMenu(m, l, where)).Gap(4).RunGap(4).Align(widget.AlignCenter)
	top := widget.Row(widget.Expanded(location), nameToggle, gitToggle).Gap(4).Align(widget.AlignCenter)
	nameRow := ggui.If(showName, func() ggui.Widget {
		return widget.Box(m.bindKeymapTextField(
			ui.TextField(sessionName).Placeholder(T("Session name (optional)")).Name(T("Session name")).
				OnSubmit(func(string) { start() }),
			l.Prompts.claimsEscape, l.Prompts.escape,
		)).Pad(0, 4)
	})
	// A race names each agent's branch itself, so it asks for none.
	branchRow := ggui.If(comparing, func() ggui.Widget {
		return widget.Box(muted(widget.Text(T("Each compared agent works in a new worktree, on a branch of its own named after it.")).Size(12))).Pad(0, 6)
	}).ElseIf(worktree, func() ggui.Widget {
		branchField := m.bindKeymapTextField(
			ui.TextField(branch).Placeholder(T("Branch, such as agent/fix-login. Empty names one after the repository")).Name(T("Branch")).
				OnSubmit(func(string) { start() }),
			l.Prompts.claimsEscape, l.Prompts.escape,
		)
		baseField := m.bindKeymapTextField(
			ui.TextField(base).Placeholder(T("Base branch (HEAD)")).Name(T("Base branch")).
				OnSubmit(func(string) { start() }),
			l.Prompts.claimsEscape, l.Prompts.escape,
		)
		return widget.Box(widget.Row(
			widget.Expanded(branchField),
			widget.Box(baseField).Width(170),
		).Gap(6).Align(widget.AlignCenter)).Pad(0, 4)
	})
	hasErr := ggui.Map(l.Err, func(s string) bool { return s != "" })
	cloudNote := ggui.If(ggui.Map(onNode, func(on bool) bool { return !on }), func() ggui.Widget {
		attached := ggui.Derived(func(read ggui.Read) bool { return len(read.Get(l.Form).Attached) > 0 && read.Get(m.Prefs).CloudFiles })
		return widget.Column(
			widget.Box(muted(widget.Text(T("Works on a clone of the branch as pushed. Your CLAUDE.md and memory are sent along.")).Size(12))).Pad(0, 6),
			ggui.If(attached, func() ggui.Widget {
				return widget.Box(muted(widget.Text(T("Attached pictures and larger files go on a temporary branch of the private repository, for a day.")).Size(12))).Pad(0, 6)
			}),
		)
	})
	errLine := reveal(hasErr, func() ggui.Widget {
		return widget.Box(widget.TextOf(l.Err).Size(12).Color(skin.DotDown)).Pad(0, 6)
	})
	// It reads what the tab picks, not its prompt, so typing does not
	// rebuild it.
	quotaWarn := ggui.Reactive(func() ggui.Widget {
		agent := signal.Get(where).Agent
		high, fallback := suggestFallbackAgent(signal.Get(m.AccountUsage.Data), agent, signal.Get(targets), m.sessions.minute())
		if !high {
			return widget.EmptyBox()
		}
		items := []ggui.Widget{
			icon("shield-alert").Size(13).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(Tf("%s is nearing its quota limit.", targetLabel(agent))).Size(12).Color(skin.DotWaiting)),
		}
		if fallback != "" {
			items = append(items, ui.Button(Tf("Switch to %s", targetLabel(fallback)), func(ggui.UI) {
				l.setAgent(fallback)
			}).Ghost().Pad(2, 8).Radius(6))
		}
		return widget.Box(widget.Row(items...).Gap(6).Align(widget.AlignCenter)).Pad(2, 6)
	})
	options := widget.Wrap(agents, models, efforts, orchRoles, skills, yolo,
		ggui.If(onNode, func() ggui.Widget { return launchCompareMenu(m, l, where, targets, picked) }),
		ggui.If(onNode, func() ggui.Widget { return launchTeamMenu(m, l, where, comparing) }),
	).Gap(6).RunGap(4).Align(widget.AlignCenter)
	content := widget.Column(
		top,
		attachmentStrip(m, l.attachments(m)),
		field,
		nameRow,
		branchRow,
		cloudNote,
		quotaWarn,
		widget.Row(widget.Expanded(options),
			roundButton("arrow-up", T("Start session"), start, l.Starting)).Gap(6).Align(widget.AlignCenter),
		errLine,
	).Gap(6).Stretch()
	box := widget.Box(content).Fill(skin.Surface1).Border(1, skin.Border).Radius(composerRadius).Pad(8, 12, 8, 12)
	return surface.Widget(&lane{child: widget.Box(widget.Column(metaPromptRunningBar(l.Prompts), suggestion, box).Stretch()).Pad(10, 0, 18, 0)})
}

// launchWhere is what a new session's tab picks besides its prompt: the
// menus are built again only when it changes, not as the prompt is typed.
type launchWhere struct{ NodeID, Project, Agent, Team string }

// folderMenu picks where the new session works: a folder its node ran
// sessions in lately, or one browsed to.
func folderMenu(m *model, l *launchState, where ggui.Readable[launchWhere]) ggui.Widget {
	return ggui.View(where, func(f launchWhere) ggui.Widget {
		name := m.launchFolder(f.NodeID, f.Project)
		home, homeName := m.homeFolder(f.NodeID)
		isHomeSel := m.isHomeLaunchFolder(f.NodeID, f.Project)
		items := []ui.MenuEntry{
			ui.MenuItem(checked(homeName, isHomeSel), func(ggui.UI) {
				signal.Update(l.Form, func(f newSession) newSession { f.Project = home; return f })
			}),
			ui.MenuSeparator(),
		}
		recent := len(items)
		for _, dir := range m.recentFolders(f.NodeID, 8) {
			if m.onThisMachine(f.NodeID) && isHome(dir) || strings.TrimRight(dir, `/\`) == "~" {
				continue
			}
			items = append(items, ui.MenuItem(checked(prettyPath(dir), !isHomeSel && dir == f.Project), func(ggui.UI) { l.setProject(dir) }))
		}
		if len(items) > recent {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items, ui.MenuItem(T("Browse…"), func(ggui.UI) { m.browseLaunchFolder(l) }))
		return dropMenu("folder", name, false, 320, T("Working directory"), items...)
	})
}

// nodeMenu picks the environment (local machine, mesh node, or remote SSH host)
// where the new session runs, and offers quick access to adding an SSH host.
func nodeMenu(m *model, l *launchState, where ggui.Readable[launchWhere]) ggui.Widget {
	ids := reachableNodeIDs(m)
	return ggui.Reactive(func() ggui.Widget {
		ids, f, nodes, sshHosts := signal.Get(ids), signal.Get(where), m.sessions.nodes(), signal.Get(m.settings.SSHHosts)
		selectNode := func(id string) {
			l.setCloud("", m.defaultSessionAgent(id))
			m.setLaunchNode(l, id)
		}
		inCloud := isCloudTarget(f.Agent)

		items := make([]ui.MenuEntry, 0, len(ids)+len(sshHosts)+3)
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
			items = append(items, ui.MenuItem(checked(label, nodeID == f.NodeID && !inCloud), func(ggui.UI) { selectNode(nodeID) }))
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
			items = append(items, ui.MenuItem(label, func(ggui.UI) {
				if host.Disabled {
					m.setSSHHostDisabled(host.ID, false)
				} else if n, ok := nodeIn(nodes, nodeID); ok {
					m.relink(n)
				}
			}))
		}
		if nodeOffersCloud(nodes, f.NodeID, m.sessions.selfID(), signal.Get(m.sessions.Agents)) {
			items = append(items, ui.MenuItem(checked(T("claude cloud"), inCloud), func(ggui.UI) { l.setCloud(agentcli.CloudAgent, "") }).
				Leading(icon("cloud").Size(14).Color(skin.Muted)))
		}
		if len(items) > 0 {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items,
			ui.MenuItem(T("Add SSH host…"), func(ggui.UI) {
				m.openAddSSHHost(func(nodeID string) {
					// Pre-select the newly added SSH host once it comes online or in the picker.
					if n, ok := nodeIn(m.sessions.peekNodes(), nodeID); ok && reachable(n) {
						selectNode(nodeID)
					}
				})
			}).Leading(icon("plus").Size(14).Color(skin.Muted)),
			ui.MenuItem(T("Manage SSH hosts…"), func(ggui.UI) { m.openSettings("devices") }).Leading(icon("server").Size(14).Color(skin.Muted)),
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
		if inCloud {
			glyph, curLabel = "cloud", T("Cloud")
		}
		return dropMenu(glyph, curLabel, false, 260, T("Environment"), items...)
	})
}

// setLaunchNode has l's session run on node id, in the folder new ones there
// start in, without what was picked for the node it leaves.
func (m *model) setLaunchNode(l *launchState, id string) {
	f := signal.Peek(l.Form)
	if f.NodeID == id {
		return
	}
	f.NodeID, f.Project, f.RaceTargets, f.Model, f.Effort, f.Yolo = id, m.launchProject(id), nil, "", "", nil
	f.OrchestratorPlanner, f.OrchestratorExecutor = "", ""
	targets := sessionAgentTargets(nodeTargets(m.sessions.peekNodes(), id, m.sessions.peekAgents()))
	switch {
	case isShellTarget(f.Agent):
		f.Agent = m.defaultSessionAgent(id)
	case len(targets) > 0 && !slices.Contains(targets, f.Agent):
		if base, _, ok := strings.Cut(f.Agent, ":"); ok && slices.Contains(targets, base) {
			f.Agent = base
		} else {
			f.Agent = targets[0]
		}
	case len(targets) == 0:
		if base, _, ok := strings.Cut(f.Agent, ":"); ok {
			f.Agent = base
		}
	}
	l.Models.reset()
	signal.Set(l.Form, f)
}

// setProject sets the new session's folder; "" leaves it.
func (l *launchState) setProject(dir string) {
	if dir != "" {
		signal.Update(l.Form, func(f newSession) newSession { f.Project = dir; return f })
	}
}

// browseLaunchFolder picks the folder of l's session: in this machine's
// own dialog for its folders, and through the daemons for another node's.
func (m *model) browseLaunchFolder(l *launchState) {
	f := signal.Peek(l.Form)
	if f.NodeID != m.sessions.selfID() {
		m.pickFolder(l)
		return
	}
	browseInto(l.setProject, func(d platform.Dialogs) (string, error) {
		return d.PickFolder(platform.FileDialog{Title: T("Working directory"), Directory: f.Project})
	})
}

// launchCommandMenu lists over a new session's prompt what it begins: a
// command, or a meta prompt and what that takes, as composerMenu does.
func launchCommandMenu(m *model, prompts metaPromptCaller, models, skills ggui.Readable[bool], openModel func(), openSkill func(string)) (ggui.Widget, func(ggui.KeyEvent) bool, func(ggui.KeyEvent) bool) {
	prompt := prompts.draft
	dismissed, selected, navigated := ggui.State(""), ggui.State(0), false
	signal.Watch(prompt, func(draft string) {
		signal.Set(selected, 0)
		navigated = false
		if signal.Peek(dismissed) != draft {
			signal.Set(dismissed, "")
		}
	})
	items := ggui.Derived(func(read ggui.Read) []menuItem {
		draft := read.Get(prompt)
		if draft == read.Get(dismissed) {
			return nil
		}
		if _, ok := spec.ParseDraft(draft); ok {
			return m.metaPromptItems(prompts, draft)
		}
		query, ok := commandQuery(draft)
		if !ok {
			return nil
		}
		var list []menuItem
		if read.Get(models) && strings.HasPrefix(modelCommandAlias[1:], query) {
			list = append(list, menuItem{name: modelCommand, description: T("Choose a model"), take: openModel})
		}
		if read.Get(skills) {
			if item, ok := skillMenuItem(query, openSkill); ok {
				list = append(list, item)
			}
		}
		return list
	})
	suggestion := ggui.Reactive(func() ggui.Widget {
		return menuList(signal.Get(items), selected, m.metaPromptHint(prompts))
	})
	claim := func(ev ggui.KeyEvent) bool {
		return ev.Key == ggui.KeyTab && plainKey(ev) && len(signal.Peek(items)) > 0 || prompts.menu.claimsEscape(ev)
	}
	key := func(ev ggui.KeyEvent) bool {
		if !plainKey(ev) {
			return false
		}
		if prompts.menu.escape(ev) {
			return true
		}
		list := signal.Peek(items)
		return len(list) > 0 && pressMenu(list, selected, &navigated, dismissed, prompt, ev)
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
	return m.bindKeymapTextField(
		ui.TextField(prompt).Lines(2).Placeholder(hint).Name(T("First prompt")),
		claim,
		func(ev ggui.KeyEvent) bool {
			if key != nil && key(ev) {
				return true
			}
			if (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter) && !ev.Mods.Shift && !ev.Mods.Alt {
				start()
				return true
			}
			return false
		},
	)
}

// launchTeamMenu picks a team for the new session's agent to lead, started
// with it; nothing without a team to pick, or while agents are compared,
// as a race's agents lead none.
func launchTeamMenu(m *model, l *launchState, where ggui.Readable[launchWhere], comparing ggui.Readable[bool]) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		teams, f := startable(signal.Get(m.Prefs).Teams), signal.Get(where)
		if len(teams) == 0 || f.Agent == "shell" || signal.Get(comparing) {
			return widget.EmptyBox()
		}
		set := func(team string) func() {
			return func() { signal.Update(l.Form, func(f newSession) newSession { f.Team = team; return f }) }
		}
		_, on := m.teamNamed(f.Team)
		items := []ui.MenuEntry{ui.MenuItem(checked(T("No team"), !on), signal.Action(set("")))}
		for _, t := range teams {
			items = append(items, ui.MenuItem(checked(Tf("%s · %d agents", t.Name, len(t.Members)), t.Name == f.Team), signal.Action(set(t.Name))))
		}
		return dropMenu("users", pick(on, f.Team, T("No team")), on, 260, T("Team"), append(items, editTeamsItems(m)...)...)
	})
}

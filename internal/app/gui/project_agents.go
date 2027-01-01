package gui

import (
	"cmp"
	"context"
	"fmt"
	"image/color"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type projectAgentsView struct {
	Root            fileRoot
	Data            *protocol.ProjectAgents
	Err             string
	Loading, Loaded bool
	Updated         time.Time
}

func (m *model) loadProjectAgents(root fileRoot) {
	if root.Path == "" {
		return
	}
	if m.sessions.isProjectAgentsBusy(root) {
		return
	}
	if node := m.sessions.nodeAtOrSelf(root.Node); node != nil && node.GetRevision() < protocol.RevisionProjectAgents {
		m.sessions.failProjectAgents(root, T("Update this node's daemon to monitor project agents."))
		return
	}
	if m.post == nil {
		return
	}
	gen := m.sessions.beginProjectAgents(root)
	req := &protocol.ReadProjectAgents{NodeId: m.remoteID(root.Node), Path: root.Path}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.ProjectAgents, error) {
		return c.ProjectAgents(ctx, req)
	}, func(data *protocol.ProjectAgents, err error) {
		m.sessions.finishProjectAgents(gen, root, data, err, time.Now())
	})
}

func projectAgentsPanel(m *model) ggui.Widget {
	return projectAgentsPanelBody(m, true)
}

func projectAgentsPanelView(m *model, at blockPlace) blockView {
	sw := at.SpaceWindow
	root := signal.Derived(func() fileRoot { return m.filesRootIn(sw) })
	hasRoot := ggui.Map(root, func(r fileRoot) bool { return r.Path != "" })
	tools := ggui.Reactive(func() ggui.Widget {
		r := signal.Get(root)
		if r.Path == "" {
			return widget.EmptyBox()
		}
		v := m.sessions.projectAgents()
		meta := T("Loading agents…")
		if !v.Updated.IsZero() {
			meta = Tf("Updated %s", v.Updated.Local().Format("15:04:05"))
		}
		items := make([]ggui.Widget, 0, 3)
		if !at.isSolo() {
			items = append(items, icon("users").Size(14).Color(skin.Muted))
		}
		items = append(items,
			widget.Expanded(ui.OverflowTooltip(widget.Text(projectName(r.Path)).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())),
			ui.Tooltip(iconButton("refresh-cw", T("Refresh agents"), func() { m.loadProjectAgents(r) }), meta),
		)
		return widget.Row(items...).Gap(7).Align(widget.AlignCenter)
	})
	return blockView{
		Body:     projectAgentsPanelBodyIn(m, sw, false),
		Tools:    tools,
		hasTools: hasRoot,
	}
}

func projectAgentsPanelBody(m *model, withHeader bool) ggui.Widget {
	return projectAgentsPanelBodyIn(m, nil, withHeader)
}

func projectAgentsPanelBodyIn(m *model, sw *spaceWindowState, withHeader bool) ggui.Widget {
	root := signal.Derived(func() fileRoot { return m.filesRootIn(sw) })
	pollWhileShownIn(m, sw, root, agentsTab, 2*time.Second, m.loadProjectAgents, nil)
	// The chosen session itself heads its project's agents.
	agents := ggui.Remount(root, func(_ ggui.Build, r fileRoot) ggui.Widget {
		if r.Path == "" {
			return widget.Box(muted(widget.Text(T("Open a session to monitor its project agents.")).Size(13))).Pad(16)
		}
		return projectAgentsBodyWithHeader(m, r, withHeader)
	})
	// The card is as tall as what it says while that fits, and scrolls in a
	// panel shorter than it, rather than its lines drawn over each other.
	card := widget.HugY(skin.Scroll(sessionCardIn(m, sw)))
	return widget.Column(card, hline(), widget.Expanded(agents)).Stretch()
}

// sessionCardIn is the chosen session at the top of the Agents tab: what it
// is, what it does and where, and the rest of what is known of it opened.
func sessionCardIn(m *model, sw *spaceWindowState) ggui.Widget {
	more := ggui.State(false)
	return ggui.Reactive(func() ggui.Widget {
		tabID := m.activeWorkspaceContext(sw).tabID
		s, ok := sessionIn(m.sessions.list(), tabID)
		if !ok {
			return widget.Box(muted(widget.Text(T("No session selected.")).Size(12.5))).Pad(10, 12)
		}
		open := signal.Get(more)
		status, tint := projectAgentStatus(s)
		chevron := pick(open, "chevron-down", "chevron-right")
		head := ui.ButtonWith(widget.Row(
			agentGlyph(s.GetAgent(), skin.Muted).Size(14),
			widget.Expanded(ui.OverflowTooltip(widget.Text(projectAgentName(s)).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis())),
			dot(tint),
			widget.Text(status).Size(11.5).Color(skin.Muted).NoWrap(),
			icon(chevron).Size(13).Color(skin.ExtraMuted),
		).Gap(7).Align(widget.AlignCenter), func(turn ggui.UI) { turn.Set(more, !open) }).Ghost().Pad(5, 6).Radius(5).Name(T("Session details"))
		pair := func(a, b ggui.Widget) ggui.Widget {
			return widget.Row(widget.Expanded(a), widget.Expanded(b)).Gap(12).Stretch()
		}
		where := prettyPath(s.GetProject())
		if w := s.GetWorktree(); w != nil {
			where = Tf("%s, from %s, of %s", w.GetBranch(), cmp.Or(w.GetBase(), "HEAD"), prettyPath(w.GetRepo()))
		}
		props := []ggui.Widget{
			pair(prop(T("Agent"), sessionLabel(s)), prop(T("Node"), nodeName(m.sessions.nodes(), s.GetNodeId()))),
			prop(pick(s.GetWorktree() != nil, T("Worktree"), T("Project")), where),
		}
		if open {
			code := "-"
			if s.ExitCode != nil {
				code = fmt.Sprint(*s.ExitCode)
			}
			if st := statusLabel(s); s.GetStatus() != "" && st != "" {
				props = append(props, prop(T("Doing"), st))
			}
			props = append(props,
				prop(T("Command"), strings.Join(s.GetCommand(), " ")),
				pair(prop(T("State"), stateLabel(s.GetState())), prop(T("Exit code"), code)),
				pair(prop(T("Started"), protocol.TimeOf(s.GetStartedAt()).Local().Format("Jan 2 15:04:05")),
					prop(T("Uptime"), time.Since(protocol.TimeOf(s.GetStartedAt())).Truncate(time.Second).String())),
				pair(prop(T("Size"), fmt.Sprintf("%d × %d", s.GetCols(), s.GetRows())), prop(T("Session"), s.GetId())),
			)
		}
		return widget.Box(widget.Column(head, widget.Box(widget.Column(props...).Gap(10).Stretch()).Pad(2, 6, 4, 6)).Gap(4).Stretch()).Pad(6, 6, 8, 6)
	})
}

// projectAgentsBody is the project's agents above, the messages they sent
// each other below, the divider between them moved as the user likes: a
// heading line each, a line an agent, two or so a message.
func projectAgentsBody(m *model, root fileRoot) ggui.Widget {
	return projectAgentsBodyWithHeader(m, root, true)
}

func projectAgentsBodyWithHeader(m *model, root fileRoot, withHeader bool) ggui.Widget {
	filter := ggui.State("")
	expanded := ggui.State(uint64(0))
	data := ggui.Distinct(ggui.Map(m.sessions.ProjectAgents, func(v projectAgentsView) *protocol.ProjectAgents {
		if v.Root != root {
			return nil
		}
		return v.Data
	}), protocol.Same)
	header := ggui.Reactive(func() ggui.Widget {
		v := m.sessions.projectAgents()
		meta := T("Loading agents…")
		if !v.Updated.IsZero() {
			meta = Tf("Updated %s", v.Updated.Local().Format("15:04:05"))
		}
		return widget.Box(widget.Row(
			icon("users").Size(14).Color(skin.Muted),
			widget.Expanded(ui.OverflowTooltip(widget.Text(projectName(root.Path)).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())),
			ui.Tooltip(iconButton("refresh-cw", T("Refresh agents"), func() { m.loadProjectAgents(root) }), meta),
		).Gap(7).Align(widget.AlignCenter)).Pad(4, 6, 4, 12)
	})
	status := ggui.Reactive(func() ggui.Widget {
		v := m.sessions.projectAgents()
		if v.Root != root || v.Err == "" {
			return widget.EmptyBox()
		}
		return widget.Box(widget.Text(v.Err).Size(12).Color(skin.DotWaiting).Selectable()).Pad(6, 12)
	})
	agents := ggui.Reactive(func() ggui.Widget {
		snapshot := signal.Get(data)
		if snapshot == nil {
			v := m.sessions.projectAgents()
			if !v.Loaded && v.Err == "" {
				return widget.Box(muted(widget.Text(T("Loading agents…")).Size(12))).Pad(12)
			}
			return widget.EmptyBox()
		}
		chosen := signal.Get(filter)
		byID := projectAgentsByID(snapshot)
		var rows []ggui.Widget
		for _, row := range projectAgentRows(snapshot.GetAgents()) {
			rows = append(rows, projectAgentRow(m, row.Agent, row.Depth, chosen, filter, byID))
		}
		if len(rows) == 0 {
			return widget.Box(emptyNote("users", T("No agents in this project."))).Height(120)
		}
		return widget.Box(widget.Column(rows...).Stretch()).Pad(2, 0)
	})
	agentsHead := ggui.Reactive(func() ggui.Widget {
		working, waiting, pending := projectAgentCounts(signal.Get(data))
		var clear ggui.Widget = widget.EmptyBox()
		if signal.Get(filter) != "" {
			clear = ui.Button(T("All agents"), func(turn ggui.UI) { turn.Set(filter, "") }).Ghost().Pad(1, 6).Name(T("All agents"))
		}
		// Each count in its state's colour, quiet while it is nothing.
		count := func(n int, label string, c color.Color) ggui.Widget {
			if n == 0 {
				c = skin.ExtraMuted
			}
			return pill(label, c)
		}
		counts := widget.Row(
			count(working, Tf("%d working", working), skin.DotRunning),
			count(waiting, Tf("%d waiting", waiting), skin.DotWaiting),
			count(int(pending), Tf("%d unread", pending), skin.DotDone),
		).Gap(4).Align(widget.AlignCenter)
		return panelHead(T("Agents"), widget.HugY(widget.Align(counts).Left()), clear)
	})
	messages := ggui.Reactive(func() ggui.Widget {
		snapshot := signal.Get(data)
		if snapshot == nil {
			return widget.EmptyBox()
		}
		byID := projectAgentsByID(snapshot)
		found := projectAgentMessages(snapshot.GetMessages(), signal.Get(filter))
		rows := make([]ggui.Widget, 0, len(found))
		for _, msg := range found {
			rows = append(rows, projectAgentMessage(msg, byID, expanded, signal.Get(filter)))
		}
		if len(rows) == 0 {
			return widget.Box(emptyNote("message-square", T("No messages yet."))).Height(120)
		}
		return widget.Box(widget.Column(rows...).Stretch()).Pad(4, 0)
	})
	messagesHead := ggui.Reactive(func() ggui.Widget {
		title := T("Recent messages")
		if a := projectAgentsByID(signal.Get(data))[signal.Get(filter)]; a != nil {
			title = Tf("Messages for %s", projectAgentName(a.GetSession()))
		}
		return panelHead(title, widget.EmptyBox(), widget.EmptyBox())
	})
	top := widget.Column(agentsHead, widget.Expanded(skin.Scroll(agents))).Stretch()
	// Oldest first, as a conversation reads, kept at the newest.
	bottom := widget.Column(messagesHead, widget.Expanded(skin.Scroll(messages).FollowEnd())).Stretch()
	split := ui.Resizable(m.chrome.AgentsSplit, top, bottom).Vertical().MinSizes(60, 80).Hairline().Name(T("Messages divider"))
	if !withHeader {
		return widget.Column(status, widget.Expanded(split)).Stretch()
	}
	return widget.Column(header, hline(), status, widget.Expanded(split)).Stretch()
}

// panelHead is a section's heading line in the agents panel: its title,
// what it says of the section, and an action at the end.
func panelHead(title string, about, action ggui.Widget) ggui.Widget {
	return widget.Box(widget.Row(
		widget.Shrinkable(ui.OverflowTooltip(widget.Text(title).Size(11.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis())),
		widget.Expanded(about),
		action,
	).Gap(8).Align(widget.AlignCenter)).Height(28).Pad(0, 8, 0, 12)
}

// projectAgentsByID indexes the snapshot's agents by their sessions.
func projectAgentsByID(snapshot *protocol.ProjectAgents) map[string]*protocol.ProjectAgent {
	byID := map[string]*protocol.ProjectAgent{}
	for _, a := range snapshot.GetAgents() {
		byID[a.GetSession().GetId()] = a
	}
	return byID
}

// projectAgentCounts counts the agents at work and waiting on the user,
// and the messages none has read yet.
func projectAgentCounts(snapshot *protocol.ProjectAgents) (working, waiting int, pending uint32) {
	for _, a := range snapshot.GetAgents() {
		s := a.GetSession()
		if s.GetState() == protocol.StateRunning {
			if protocol.AtWork(s.GetStatus()) || (s.GetStatus() == "" && s.GetBusy()) {
				working++
			}
			if s.GetStatus() == protocol.AgentWaiting || s.GetApproval() != nil {
				waiting++
			}
		}
		pending += a.GetPendingMessages()
	}
	return working, waiting, pending
}

type projectAgentRowItem struct {
	Agent *protocol.ProjectAgent
	Depth int
}

// Put children beside their parent. Orphans and malformed cycles remain
// visible rather than disappearing or recursively rebuilding the panel.
func projectAgentRows(agents []*protocol.ProjectAgent) []projectAgentRowItem {
	byID := map[string]*protocol.ProjectAgent{}
	children := map[string][]*protocol.ProjectAgent{}
	for _, a := range agents {
		byID[a.GetSession().GetId()] = a
		children[a.GetParentSessionId()] = append(children[a.GetParentSessionId()], a)
	}
	seen := map[string]bool{}
	var rows []projectAgentRowItem
	var visit func(*protocol.ProjectAgent, int)
	visit = func(a *protocol.ProjectAgent, depth int) {
		id := a.GetSession().GetId()
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		rows = append(rows, projectAgentRowItem{a, depth})
		for _, child := range children[id] {
			visit(child, depth+1)
		}
	}
	for _, a := range agents {
		if a.GetParentSessionId() == "" || byID[a.GetParentSessionId()] == nil {
			visit(a, 0)
		}
	}
	for _, a := range agents {
		visit(a, 0)
	}
	return rows
}

func projectAgentName(s *protocol.SessionInfo) string {
	return cmp.Or(s.GetName(), s.GetAutoTitle(), s.GetTitle(), sessionLabel(s), s.GetId())
}

func projectAgentStatus(s *protocol.SessionInfo) (string, color.Color) {
	if s.GetState() != protocol.StateRunning {
		return stateLabel(s.GetState()), skin.ExtraMuted
	}
	switch {
	case s.GetApproval() != nil || s.GetStatus() == protocol.AgentWaiting:
		return T("Waiting for you"), skin.DotWaiting
	case protocol.AtWork(s.GetStatus()) || (s.GetStatus() == "" && s.GetBusy()):
		return pick(s.GetStatus() == protocol.AgentCompacting, T("Compacting conversation…"), T("Working")), skin.DotRunning
	case s.GetStatus() == protocol.AgentError:
		return T("Command failed"), skin.DotDown
	case s.GetStatus() == protocol.AgentDone:
		return T("Finished"), skin.DotDone
	}
	return T("At its prompt"), skin.ExtraMuted
}

// projectAgentRow is an agent on one line, under the one that started it:
// its name, its pending messages and its state, and the rest of what is
// known of it in its tooltip. A tap shows its messages alone.
func projectAgentRow(m *model, a *protocol.ProjectAgent, depth int, selected string, filter *ggui.StateValue[string], byID map[string]*protocol.ProjectAgent) ggui.Widget {
	s := a.GetSession()
	name := projectAgentName(s)
	status, tint := projectAgentStatus(s)
	about := []string{status, sessionLabel(s)}
	if a.GetPendingMessages() > 0 {
		about = append(about, Tf("%d pending messages", a.GetPendingMessages()))
	}
	if !a.GetMessaging() {
		about = append(about, T("Messaging unavailable"))
	}
	if parent := a.GetParentSessionId(); parent != "" {
		label := parent
		if p := byID[parent]; p != nil {
			label = projectAgentName(p.GetSession())
		}
		about = append(about, Tf("From %s", label))
	}
	// Its name over its state, said in the state's colour.
	line := []ggui.Widget{
		agentGlyph(s.GetAgent(), skin.Muted).Size(15),
		widget.Expanded(widget.Column(
			widget.Text(name).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis(),
			widget.Text(status).Size(11).Color(tint).NoWrap().Ellipsis(),
		).Gap(1).Stretch()),
	}
	if n := a.GetPendingMessages(); n > 0 {
		line = append(line, widget.Row(icon("message-square").Size(11).Color(skin.DotWaiting),
			widget.Text(fmt.Sprint(n)).Size(10.5).Color(skin.DotWaiting)).Gap(2).Align(widget.AlignCenter))
	}
	line = append(line, dot(tint))
	button := ui.ButtonWith(widget.Row(line...).Gap(9).Align(widget.AlignCenter),
		func(turn ggui.UI) { turn.Set(filter, pick(selected == s.GetId(), "", s.GetId())) }).Ghost().Pad(6, 8).Radius(8).Name(Tf("Filter messages for %s", name))
	var content ggui.Widget = ui.Tooltip(button, strings.Join(about, " · "))
	if selected == s.GetId() {
		content = widget.Box(content).Radius(8).Fill(skin.Surface2)
	}
	open := ui.Tooltip(ui.ButtonWith(icon("chevron-right").Size(13), func(ggui.UI) { m.openProjectAgent(s) }).Ghost().Pad(4).Radius(5).Name(Tf("Open session %s", name)), Tf("Open session %s", name))
	return widget.Box(widget.Row(widget.Expanded(content), open).Gap(2).Align(widget.AlignCenter)).Pad(0, 6, 0, 6+float64(min(depth, 4))*14)
}

func (m *model) openProjectAgent(s *protocol.SessionInfo) {
	m.sessions.appendIfMissing(s)
	m.selectSession(s.GetId())
}

func projectAgentMessages(messages []*protocol.AgentMessage, id string) []*protocol.AgentMessage {
	if id == "" {
		return messages
	}
	var found []*protocol.AgentMessage
	for _, msg := range messages {
		if msg.GetFromSessionId() == id || msg.GetToSessionId() == id {
			found = append(found, msg)
		}
	}
	return found
}

// projectAgentMessage is a message between agents as a compact bubble
// under who sent it to whom and when, a long one cut until opened. With
// the messages filtered to one agent, those it sent sit on the right and
// name only their recipient, those it got on the left and only their
// sender. One not yet received says so.
func projectAgentMessage(msg *protocol.AgentMessage, byID map[string]*protocol.ProjectAgent, expanded *ggui.StateValue[uint64], self string) ggui.Widget {
	label := func(id string) string {
		if a := byID[id]; a != nil {
			return projectAgentName(a.GetSession())
		}
		return id
	}
	mine := self != "" && msg.GetFromSessionId() == self
	who := label(msg.GetFromSessionId()) + " → " + label(msg.GetToSessionId())
	switch {
	case msg.GetNote():
		// Mako wrote it, of the agent it is from.
		mine = false
		who = Tf("Mako note about %s", label(msg.GetFromSessionId()))
	case mine:
		who = "→ " + label(msg.GetToSessionId())
	case self != "":
		who = label(msg.GetFromSessionId())
	}
	var state string
	var tint color.Color = skin.ExtraMuted
	switch msg.GetState() {
	case "acknowledged", "delivered":
	case "removed":
		state = T("Recipient removed")
	case "withdrawn":
		state = T("Withdrawn")
	default:
		state, tint = T("Not yet received"), skin.DotWaiting
	}
	long := len([]rune(msg.GetText())) > 120 || strings.Contains(msg.GetText(), "\n")
	return ggui.Reactive(func() ggui.Widget {
		open := signal.Get(expanded) == msg.GetId()
		meta := []ggui.Widget{
			widget.Expanded(ui.OverflowTooltip(widget.Text(who).Size(10.5).Weight(ggui.WeightMedium).Color(skin.Muted).NoWrap().Ellipsis().Align(pick(mine, 1.0, 0.0)))),
		}
		if state != "" {
			meta = append(meta, widget.Text(state).Size(10).Color(tint).NoWrap())
		}
		meta = append(meta, widget.Text(protocol.TimeOf(msg.GetCreatedAt()).Local().Format("15:04")).Size(10).Color(skin.ExtraMuted).NoWrap())
		if long {
			meta = append(meta, ui.ButtonWith(icon(pick(open, "chevron-up", "chevron-down")).Size(11).Color(skin.Muted),
				func(turn ggui.UI) { turn.Set(expanded, pick(open, uint64(0), msg.GetId())) }).Ghost().Pad(1).Radius(4).Name(Tf("Toggle message %d", msg.GetId())))
		}
		text := widget.Text(msg.GetText()).Size(12).Color(skin.Fg).Selectable()
		if !open {
			text = widget.Text(projectMessagePreview(msg.GetText())).Size(12).Color(skin.Fg).MaxLines(3).Ellipsis().Selectable()
		}
		bubble := widget.Box(text).Fill(pick[color.Color](mine, skin.Surface3, skin.Surface2)).Radius(10).Pad(5, 9)
		line := widget.Row(bubble, widget.Spacer())
		if mine {
			line = widget.Row(widget.Spacer(), bubble)
		}
		return widget.Box(widget.Column(widget.Row(meta...).Gap(5).Align(widget.AlignCenter), line.Stretch()).Gap(2).Stretch()).
			Pad(3, pick(mine, 12.0, 36.0), 3, pick(mine, 36.0, 12.0))
	})
}

func projectMessagePreview(text string) string {
	const limit = 180
	var b strings.Builder
	b.Grow(min(len(text), limit+4))
	n := 0
	inSpace := false
	for _, r := range text {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' || (r >= 0x80 && unicode.IsSpace(r)) {
			if n > 0 {
				inSpace = true
			}
			continue
		}
		if inSpace {
			if n == limit {
				b.WriteString("…")
				return b.String()
			}
			b.WriteByte(' ')
			n++
			inSpace = false
		}
		if n == limit {
			b.WriteString("…")
			return b.String()
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

package gui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type tuiActionSpec struct {
	action      string
	slashName   string
	paletteID   string
	description string
	keys        []string
}

var canonicalTUIActions = []tuiActionSpec{
	{
		action:      agent.TUIActionToggleTranscript,
		slashName:   "transcript",
		paletteID:   i18n.N("Toggle terminal transcript"),
		description: i18n.N("Toggle transcript or expand tool output in the agent terminal"),
		keys:        []string{"transcript", "expand", "output", "tui"},
	},
	{
		action:      agent.TUIActionBackgroundTasks,
		slashName:   "tasks",
		paletteID:   i18n.N("Open terminal background tasks"),
		description: i18n.N("Open background tasks or sub-agents in the agent terminal"),
		keys:        []string{"background", "tasks", "subagents", "tui"},
	},
	{
		action:      agent.TUIActionArtifactReview,
		slashName:   "artifact",
		paletteID:   i18n.N("Open terminal artifact review"),
		description: i18n.N("Open artifact review in the agent terminal"),
		keys:        []string{"artifact", "review", "tui"},
	},
	{
		action:      agent.TUIActionRewind,
		slashName:   "tui-rewind",
		paletteID:   i18n.N("Open terminal rewind picker"),
		description: i18n.N("Open the agent terminal rewind and checkpoint picker"),
		keys:        []string{"rewind", "fork", "checkpoint", "escape", "tui"},
	},
}

func sessionSupportsQueueSteer(conn connState, nodes []*protocol.Node, s *protocol.SessionInfo) bool {
	if s == nil || isOMPRPCSession(s) || s.GetState() != protocol.StateRunning || s.GetCaps()&protocol.CapQueueSteer == 0 {
		return false
	}
	nodeID := s.GetNodeId()
	if nodeID == "" && conn.Self != nil {
		nodeID = conn.Self.GetId()
	}
	return nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionQueueSteer)
}

// canQueueSteer reports reactively whether session id supports explicit Queue
// vs. Steer composer submission while working.
func (m *model) canQueueSteer(id string) bool {
	s, ok := sessionIn(m.sessions.list(), id)
	if !ok {
		return false
	}
	return sessionSupportsQueueSteer(signal.Get(m.sessions.Conn), signal.Get(m.sessions.Nodes), s)
}

// canQueueSteerPeek is the non-subscribing counterpart of canQueueSteer.
func (m *model) canQueueSteerPeek(id string) bool {
	s, ok := m.session(id)
	if !ok {
		return false
	}
	return sessionSupportsQueueSteer(m.sessions.peekConn(), m.sessions.peekNodes(), s)
}

func sessionSupportsTUIAction(conn connState, nodes []*protocol.Node, s *protocol.SessionInfo, action string) bool {
	if s == nil || s.GetState() != protocol.StateRunning || s.GetHeadless() {
		return false
	}
	status := s.GetStatus()
	if protocol.AtWork(status) || s.GetBusy() || status == protocol.AgentWaiting ||
		s.GetApproval() != nil || s.GetDialog() != nil {
		return false
	}
	if !slices.Contains(s.GetControls().GetTuiActions(), action) {
		return false
	}
	nodeID := s.GetNodeId()
	if nodeID == "" && conn.Self != nil {
		nodeID = conn.Self.GetId()
	}
	return nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionQueueSteer)
}

// canRunTUIActionPeek reports without subscribing whether session id supports
// canonical TUI action.
func (m *model) canRunTUIActionPeek(id, action string) bool {
	s, ok := m.session(id)
	if !ok {
		return false
	}
	return sessionSupportsTUIAction(m.sessions.peekConn(), m.sessions.peekNodes(), s, action)
}

// canRunTUIAction reports reactively whether session id supports canonical TUI action.
func (m *model) canRunTUIAction(id, action string) bool {
	s, ok := sessionIn(m.sessions.list(), id)
	if !ok {
		return false
	}
	return sessionSupportsTUIAction(signal.Get(m.sessions.Conn), signal.Get(m.sessions.Nodes), s, action)
}

func sessionHasOwnSlashCommand(s *protocol.SessionInfo, existing []*protocol.Command, name string) bool {
	if slices.ContainsFunc(existing, func(c *protocol.Command) bool {
		return strings.EqualFold(c.GetName(), name)
	}) {
		return true
	}
	if s != nil {
		if bc, ok := registry.As[agent.BuiltinCommands](s.GetAgent()); ok {
			if slices.ContainsFunc(bc.BuiltinCommands(), func(c agent.Command) bool {
				return strings.EqualFold(c.Name, name)
			}) {
				return true
			}
		}
	}
	return false
}

// matchTUIActionCommand checks whether draft is a bare slash command matching an
// enabled canonical TUI action on session id that does not collide with any of
// the session/agent's own slash commands.
func (m *model) matchTUIActionCommand(id string, state *chatState, draft string) (string, bool) {
	trimmed := strings.TrimSpace(draft)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\n") {
		return "", false
	}
	name := strings.ToLower(trimmed[1:])
	s, _ := m.session(id)
	var existing []*protocol.Command
	if state != nil && state.menu != nil {
		existing = signal.Peek(state.menu.commands)
	}
	if sessionHasOwnSlashCommand(s, existing, name) {
		return "", false
	}
	for _, spec := range canonicalTUIActions {
		if spec.slashName == name && m.canRunTUIActionPeek(id, spec.action) {
			return spec.action, true
		}
	}
	return "", false
}

// runTUIAction dispatches Send.TuiAction through the daemon and switches
// session id to its Terminal view once the action succeeds (surfacing any RPC
// error directly in the active Chat composer note or a toast).
func (m *model) runTUIAction(id, action string) {
	s, ok := m.session(id)
	if !ok || !m.link.isLinked() || !m.canRunTUIActionPeek(id, action) {
		return
	}
	nodeID := m.remoteID(s.GetNodeId())
	post := m.post
	finish := func(err error) {
		if err != nil {
			if m.chatOn(id) {
				m.chatState(id).host.setSendNote(Tf("Could not run terminal action: %s", err.Error()))
			} else {
				m.toast(ui.Toast(T("Could not run terminal action"), err.Error()).Destructive())
			}
			return
		}
		m.chatState(id).host.setSendNote("")
		if m.chatOn(id) && m.canSwitchSessionView(id) {
			m.setChatMode(id, false)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err == nil {
			_, err = c.RunTUIAction(ctx, nodeID, id, action)
		}
		if post != nil {
			post(func() { finish(err) })
		} else {
			finish(err)
		}
	}()
}

func (m *model) tuiActionPaletteCommands(selected string) []command {
	isSess := isSessionTab(selected)
	out := make([]command, 0, len(canonicalTUIActions))
	for _, spec := range canonicalTUIActions {
		act := spec.action
		enabled := isSess && m.canRunTUIActionPeek(selected, act)
		out = append(out, command{
			ID:       spec.paletteID,
			Category: "Session",
			Keys:     spec.keys,
			Disabled: !enabled,
			Run:      func() { m.runTUIAction(selected, act) },
		})
	}
	return out
}

func (m *model) tuiActionMenuItems(id, query string, state *chatState, existing []*protocol.Command) []menuItem {
	s, _ := sessionIn(m.sessions.list(), id)
	var items []menuItem
	for _, spec := range canonicalTUIActions {
		if !m.canRunTUIAction(id, spec.action) {
			continue
		}
		if !strings.HasPrefix(spec.slashName, query) && !strings.Contains(spec.slashName, query) {
			continue
		}
		if sessionHasOwnSlashCommand(s, existing, spec.slashName) {
			continue
		}
		act := spec.action
		slash := "/" + spec.slashName
		items = append(items, menuItem{
			name:        slash,
			description: T(spec.description),
			tag:         commandSource("mako"),
			complete:    slash,
			take: func() {
				m.setComposerDraft(id, "")
				m.runTUIAction(id, act)
			},
		})
	}
	return items
}

package gui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/gui/i18n"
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
		description: i18n.N("Open the agent terminal rewind and checkpoint picker (Esc Esc)"),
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
	return sessionSupportsQueueSteer(m.sessions.Conn.Get(), m.sessions.Nodes.Get(), s)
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
	return sessionSupportsTUIAction(m.sessions.Conn.Get(), m.sessions.Nodes.Get(), s, action)
}

// matchTUIActionCommand checks whether draft is a bare slash command matching an
// enabled canonical TUI action on session id.
func (m *model) matchTUIActionCommand(id, draft string) (string, bool) {
	trimmed := strings.TrimSpace(draft)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, " \t\n") {
		return "", false
	}
	name := strings.ToLower(trimmed[1:])
	for _, spec := range canonicalTUIActions {
		if spec.slashName == name && m.canRunTUIActionPeek(id, spec.action) {
			return spec.action, true
		}
	}
	return "", false
}

// runTUIAction switches session id to its Terminal view (so the user sees the
// opened TUI overlay) and dispatches Send.TuiAction through the daemon.
func (m *model) runTUIAction(id, action string) {
	s, ok := m.session(id)
	if !ok || !m.link.isLinked() || !m.canRunTUIActionPeek(id, action) {
		return
	}
	if m.chatOn(id) && m.canSwitchSessionView(id) {
		m.setChatMode(id, false)
	}
	nodeID := m.remoteID(s.GetNodeId())
	post := m.post
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err == nil {
			_, err = c.RunTUIAction(ctx, nodeID, id, action)
		}
		if err != nil && post != nil {
			post(func() {
				m.chatState(id).host.setSendNote(Tf("Could not run terminal action: %s", err.Error()))
			})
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
	var items []menuItem
	for _, spec := range canonicalTUIActions {
		if !m.canRunTUIAction(id, spec.action) {
			continue
		}
		if !strings.HasPrefix(spec.slashName, query) && !strings.Contains(spec.slashName, query) {
			continue
		}
		if slices.ContainsFunc(existing, func(c *protocol.Command) bool {
			return strings.EqualFold(c.GetName(), spec.slashName)
		}) {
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
				if m.composerDraft(id) == ggui.Peek(state.draft) {
					m.setComposerDraft(id, "")
				}
				m.runTUIAction(id, act)
			},
		})
	}
	return items
}

package gui

import (
	"cmp"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A subagent's conversation: a subagent in Chat, among those running over
// the composer or under the call that started it, opens its own
// conversation in the session's pane, read from its log on the session's
// node, with the way back to the session's over it.

// openAgent shows the conversation of session id's subagent agent in its
// Chat, or the session's own again for "".
func (m *model) openAgent(id, agent string) { signal.Set(m.chatState(id).agent, agent) }

// agentState is the read of session id's subagent agent: the one last
// shown, kept to come back to with its folds as they were left, or a new
// one in its place.
func (m *model) agentState(id, agent string) *chatState {
	state := m.chatState(id)
	if state.sub == nil || state.subID != agent {
		state.sub, state.subID = newChatState(), agent
	}
	return state.sub
}

// loadAgentChat reads the conversation of session id's subagent agent.
func (m *model) loadAgentChat(id, agent string, sub *chatState) {
	m.readChat(id, agent, sub, func() bool { return m.chatState(id).sub == sub })
}

// agentOf is the subagent agent of the session's chat as last read, nil
// once it is not listed.
func agentOf(state *chatState, agent string) *protocol.SubAgent {
	for _, a := range signal.Get(state.result).Chat.GetAgents() {
		if a.GetId() == agent {
			return a
		}
	}
	return nil
}

// agentChatView is the conversation of session id's subagent agent: a bar
// with the way back, what it was asked and how far it has got, over its
// turns, read again every few seconds while it is in view.
func agentChatView(m *model, id string, agent string) ggui.Widget {
	state, sub := m.chatState(id), m.agentState(id, agent)
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		m.loadAgentChat(id, agent, sub)
		unfollow := m.followChat(id, agent, sub, func(then func()) { readThen(sub, then, func() { m.loadAgentChat(id, agent, sub) }) })
		stop := m.every(chatPollInterval, func() {
			// One at rest is read once; one whose read failed, until it lands.
			if a := signal.Untrack(func() *protocol.SubAgent { return agentOf(state, agent) }); (a.GetRunning() || !signal.Peek(sub.result).Loaded || sub.failed > 0) && pollChat(sub) {
				m.loadAgentChat(id, agent, sub)
			}
		})
		return func() { unfollow(); stop() }
	})
	back := ui.ButtonWith(widget.Row(icon("arrow-left").Size(14).Color(skin.Muted), muted(widget.Text(T("Session")).Size(12.5))).Gap(6),
		func(ggui.UI) { m.openAgent(id, "") }).Ghost().Pad(4, 8).Radius(6).Name(T("Back to the session"))
	bar := ggui.Reactive(func() ggui.Widget {
		a := agentOf(state, agent)
		title := cmp.Or(a.GetDescription(), a.GetKind(), T("Subagent"))
		var status ggui.Widget = muted(widget.Text(T("Finished")).Size(11.5).NoWrap())
		if a.GetRunning() {
			status = ui.Spinner().Size(13).PauseWhenUnfocused(true)
		}
		return widget.Box(widget.Row(
			back,
			widget.Expanded(widget.Column(
				ui.OverflowTooltip(widget.Text(title).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
				agentProgress(a),
			).Gap(2).Stretch()),
			activityMenu(m, sub), status,
		).Gap(10).Align(widget.AlignCenter)).Pad(8, 12)
	})
	head := ggui.Reactive(func() ggui.Widget {
		v := signal.Get(sub.result)
		switch {
		case v.Err != "":
			return widget.Text(Tf("%s Trying again…", v.Err)).Size(13).Color(skin.Muted).Selectable()
		case !v.Loaded:
			return muted(widget.Text(T("Loading conversation…")))
		case len(v.Chat.GetMessages()) == 0:
			return muted(widget.Text(T("No messages yet. The conversation updates as the agent saves it.")))
		}
		return widget.EmptyBox()
	})
	feed := agentConversation(m, id, sub, head)
	return widget.Column(
		widget.Box(bar).Fill(skin.Surface1),
		hline(),
		widget.Expanded(feed),
	).Stretch()
}

func agentConversation(m *model, id string, sub *chatState, head ggui.Widget) ggui.Widget {
	logged := ggui.Distinct(ggui.Map(sub.result, func(v chatResult) []chatTurnItem {
		return chatTurns(v.Chat.GetMessages(), nil)
	}), deepEqual)
	turns := withLive(logged, sub, true)
	scroll := &widget.ScrollController{}
	returnToLatest(m, sub, scroll)
	_, feed := chatFeed(m, id, sub, activityFeed(m, sub, turns), head, scroll, nil)
	return feed
}

// agentLink makes w, with a chevron after it, open session id's subagent
// a when tapped; w alone on a node too old to read a subagent's log.
func agentLink(m *model, id string, a *protocol.SubAgent, w ggui.Widget) ggui.Widget {
	if !m.nodeHas(id, protocol.RevisionAgentChat) {
		return w
	}
	row := widget.Row(widget.Expanded(w), icon("chevron-right").Size(12).Color(skin.ExtraMuted)).Gap(6).Align(widget.AlignCenter)
	return ui.Tooltip(widget.Tap(row, func(ggui.UI) { m.openAgent(id, a.GetId()) }).Cursor(ggui.CursorShapePointer), T("Open its conversation"))
}

// nodeHas reports whether the node session id runs on is of revision or
// later: this window's own daemon, or a peer as it says.
func (m *model) nodeHas(id string, revision int64) bool { return m.sessions.nodeHas(id, revision) }

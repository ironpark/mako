package gui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A peer's thread is the side of a session's chat that shows one of the
// agents it had mako spawn: the peer's conversation, its work and the
// messages it was given among it; what it asks, to answer there; what was
// left for it that it is yet to be given; and a composer that leaves the
// user's word in its inbox, and tells the session too where the user asks.

// peerThread is what a session's chat keeps of the thread it shows.
type peerThread struct {
	// peer is the agent whose thread shows, "" for none.
	peer  *ggui.StateValue[string]
	draft *ggui.StateValue[string]
	// share tells the session what the user writes the peer as well.
	share *ggui.StateValue[bool]
	// messages are the peer's, as its node follows them (followMessages).
	messages *ggui.StateValue[[]*protocol.AgentMessage]
	sending  *ggui.StateValue[bool]
	err      *ggui.StateValue[string]
	focus    ggui.FocusRef
}

func newPeerThread() peerThread {
	return peerThread{
		peer:     ggui.State(""),
		draft:    ggui.State(""),
		share:    ggui.State(false),
		messages: ggui.State[[]*protocol.AgentMessage](nil).WithEqual(deepEqual),
		sending:  ggui.State(false),
		err:      ggui.State(""),
	}
}

// openThread shows the thread of peer, an agent session id spawned, at
// the side of id's chat, in place of its side chat.
func (m *model) openThread(id, peer string) {
	state := m.chatState(id)
	signal.Set(state.side.open, false)
	signal.Set(state.thread.err, "")
	signal.Set(state.thread.peer, peer)
}

// mergeMessages is have with got taken in: each by its ID, as it stands
// now, oldest first.
func mergeMessages(have, got []*protocol.AgentMessage) []*protocol.AgentMessage {
	out := slices.Clone(have)
	for _, msg := range got {
		if i := slices.IndexFunc(out, func(h *protocol.AgentMessage) bool { return h.GetId() == msg.GetId() }); i >= 0 {
			out[i] = msg
		} else {
			out = append(out, msg)
		}
	}
	slices.SortStableFunc(out, func(a, b *protocol.AgentMessage) int { return cmpUint(a.GetId(), b.GetId()) })
	return out
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// queuedFor is what of messages was left for peer and is yet to be given
// it: its agent is at a turn, or has not taken them.
func queuedFor(messages []*protocol.AgentMessage, peer string) []*protocol.AgentMessage {
	var out []*protocol.AgentMessage
	for _, msg := range messages {
		if msg.GetToSessionId() == peer && msg.GetState() == "pending" {
			out = append(out, msg)
		}
	}
	return out
}

// followMessages follows peer's messages into into, on the UI goroutine,
// until the function it returns is called; nothing on a node too old.
func (m *model) followMessages(peer string, into *ggui.StateValue[[]*protocol.AgentMessage]) func() {
	signal.Set(into, nil)
	info, ok := m.session(peer)
	post := m.post
	if !ok || post == nil || !m.nodeHas(peer, protocol.RevisionSessionMessages) {
		return func() {}
	}
	req := &protocol.WatchMessages{NodeId: m.remoteID(info.GetNodeId()), SessionId: peer}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for ctx.Err() == nil {
			if c, err := m.link.client(ctx); err == nil {
				_ = c.WatchMessages(ctx, req, func(got *protocol.SessionMessages) {
					post(func() {
						if ctx.Err() == nil {
							signal.Update(into, func(have []*protocol.AgentMessage) []*protocol.AgentMessage {
								return mergeMessages(have, got.GetMessages())
							})
						}
					})
				})
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second): // the stream broke: again
			}
		}
	}()
	return cancel
}

// sendToPeer leaves the draft of session id's thread in its peer's inbox,
// and, where the user asks, tells id it too.
func (m *model) sendToPeer(id string) {
	t := m.chatState(id).thread
	peer, text := signal.Peek(t.peer), strings.TrimSpace(signal.Peek(t.draft))
	if peer == "" || text == "" || signal.Peek(t.sending) {
		return
	}
	share := signal.Peek(t.share)
	signal.Set(t.sending, true)
	signal.Set(t.err, "")
	m.leaveMessage(peer, text, func(err error) {
		signal.Set(t.sending, false)
		if err != nil {
			signal.Set(t.err, err.Error())
			return
		}
		if signal.Peek(t.draft) != "" && strings.TrimSpace(signal.Peek(t.draft)) == text {
			signal.Set(t.draft, "")
		}
		if !share {
			return
		}
		// Told the session in the words its agent reads, as Mako's own
		// headers are: what the user wrote is the user's language.
		name := peer
		if s, ok := m.session(peer); ok {
			name = fmt.Sprintf("%s (%s)", peer, sessionTitle(s, signal.Peek(m.sessions.Titles)[peer]))
		}
		m.leaveMessage(id, fmt.Sprintf("I wrote to %s, an agent you spawned:\n%s", name, text), func(err error) {
			if err != nil {
				signal.Set(t.err, err.Error())
			}
		})
	})
}

// leaveMessage leaves text from the user in session to's inbox, and calls
// done on the UI goroutine.
func (m *model) leaveMessage(to, text string, done func(error)) {
	info, ok := m.session(to)
	if !ok {
		done(fmt.Errorf("%s", T("The session is gone.")))
		return
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.AgentMessage, error) {
		return c.SendAgentMessage(ctx, &protocol.SendAgentMessage{NodeId: m.remoteID(info.GetNodeId()), SessionId: to, Text: text})
	}, func(_ *protocol.AgentMessage, err error) { done(err) })
}

// peerThreadPanel is the thread session id's chat shows at its side;
// nothing while none does.
func peerThreadPanel(m *model, id string, state *chatState) ggui.Widget {
	sq := state.side
	return ggui.Component(func(ggui.Build) ggui.Widget {
		open := ggui.Map(state.thread.peer, func(p string) bool { return p != "" })
		shown := ggui.TweenOf(ggui.Map(open, func(o bool) float64 {
			if o {
				return 1
			}
			return 0
		}), drawerDuration).Easing(ggui.EaseOut)
		var lastPeer string
		body := ggui.View(state.thread.peer, func(peer string) ggui.Widget {
			if peer != "" {
				lastPeer = peer
			}
			if lastPeer == "" {
				return widget.EmptyBox()
			}
			return threadOf(m, id, state, lastPeer)
		})
		return surface.Widget(&sidePanelFrame{
			width: sq.panelWidth,
			minW:  threadPanelWidth,
			open:  open,
			shown: shown,
			child: body,
		})
	})
}

func threadOf(m *model, id string, state *chatState, peer string) ggui.Widget {
	t := state.thread
	sq := state.side
	peerState := m.chatState(peer)
	followConversation(m, peer, peerState)
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if read.Get(t.peer) != peer {
			return nil
		}
		return m.followMessages(peer, t.messages)
	})
	_, turns := conversationTurns(peerState, false)
	_, feed := chatFeed(m, peer, peerState, activityFeed(m, peerState, turns), widget.EmptyBox(), nil, nil)

	closeBtn := ui.Tooltip(ui.ButtonWith(icon("x").Size(13).Color(skin.Muted), func(turn ggui.UI) { turn.Set(t.peer, "") }).
		Ghost().Pad(4).Radius(6).Name(T("Close the thread")), T("Close"))
	header := ggui.Reactive(func() ggui.Widget {
		s, ok := sessionIn(m.sessions.list(), peer)
		if !ok {
			return widget.Box(widget.Row(muted(widget.Text(T("The session is gone.")).Size(12.5)), widget.Spacer(), closeBtn).Align(widget.AlignCenter)).Pad(10, 12)
		}
		title := sessionTitle(s, m.sessions.titles()[peer])
		// The way out first, then what to do with the agent, then what it
		// is: a narrow panel cuts its title and its status short, not them.
		top := widget.Row(
			sessionAvatarTile(m, s, 26, 8, "thread:"+id),
			widget.Expanded(widget.Text(title).Size(13.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
			activityMenu(m, peerState), closeBtn,
		).Gap(8).Align(widget.AlignCenter)
		fact := widget.Row(
			agentGlyph(s.GetAgent(), skin.Muted).Size(12),
			muted(widget.Text(targetLabel(s.GetAgent())).Size(12).NoWrap()),
			widget.Expanded(widget.Text(statusLabel(s)).Size(12).Color(skin.Muted).NoWrap().Ellipsis()),
			ui.ButtonWith(widget.Row(widget.Text(T("Open session")).Size(12).Color(skin.Fg).NoWrap(), icon("external-link").Size(12).Color(skin.Muted)).Gap(5).Align(widget.AlignCenter),
				func(ggui.UI) { m.showTab(peer) }).Ghost().Pad(3, 7).Radius(7).Name(T("Open session")),
			ui.ButtonWith(widget.Text(T("Stop")).Size(12).Color(skin.DotDown).NoWrap(), func(ggui.UI) { m.askKill(peer) }).
				Ghost().Pad(3, 7).Radius(7).Name(T("Stop the agent")),
		).Gap(6).Align(widget.AlignCenter)
		return widget.Box(widget.Column(top, fact).Gap(5).Stretch()).Pad(10, 10, 10, 12)
	})

	// What was left for the peer that it is yet to be given, under its
	// conversation, where the next it is given goes.
	queued := ggui.Reactive(func() ggui.Widget {
		waiting := queuedFor(signal.Get(t.messages), peer)
		if len(waiting) == 0 {
			return widget.EmptyBox()
		}
		titles := m.sessions.titles()
		rows := make([]ggui.Widget, len(waiting))
		for i, msg := range waiting {
			from := T("You")
			if f := msg.GetFromSessionId(); f != "user" {
				from = f
				if s, ok := sessionIn(m.sessions.list(), f); ok {
					from = sessionTitle(s, titles[f])
				}
			}
			head := widget.Row(
				icon("clock").Size(12).Color(skin.Muted),
				widget.Text(from).Size(12).Weight(ggui.WeightMedium).Color(skin.Fg).NoWrap(),
				muted(widget.Text(T("Given once its turn is over")).Size(11.5).NoWrap()),
			).Gap(6).Align(widget.AlignCenter)
			rows[i] = widget.Box(widget.Column(head, widget.Text(msg.GetText()).Size(12.5).Color(skin.Fg).Selectable()).Gap(5).Stretch()).
				Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(8, 11)
		}
		return widget.Box(widget.Column(rows...).Gap(6).Stretch()).Pad(0, 12, 8, 12)
	})

	composer := ggui.Reactive(func() ggui.Widget {
		s, ok := sessionIn(m.sessions.list(), peer)
		if !ok {
			return widget.EmptyBox()
		}
		signal.Get(m.sessions.Conn) // the node's revision, once the daemon says it
		if !m.nodeHas(peer, protocol.RevisionSessionMessages) {
			return widget.Box(muted(widget.Text(T("Update mako on this agent's node to write to it here.")).Size(12))).Pad(10, 12)
		}
		title := sessionTitle(s, m.sessions.titles()[peer])
		field := m.bindKeymapTextField(
			ui.TextField(t.draft).Lines(2).
				Placeholder(Tf("Message %s…", title)).
				Name(T("Message to the agent")),
			nil,
			func(ev ggui.KeyEvent) bool {
				if ev.Kind == ggui.KeyPress && (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter) && !ev.Mods.Shift && !ev.Mods.Alt {
					m.sendToPeer(id)
					return true
				}
				return false
			},
		)
		disabled := ggui.Derived(func(read ggui.Read) bool { return read.Get(t.sending) || strings.TrimSpace(read.Get(t.draft)) == "" })
		mainTitle := id
		if main, ok := sessionIn(m.sessions.list(), id); ok {
			mainTitle = sessionTitle(main, m.sessions.titles()[id])
		}
		box := widget.Box(widget.Column(
			t.focus.Attach(chatText(m, composerField(m, field))),
			widget.Row(
				ui.Checkbox(t.share, Tf("Share with %s", mainTitle)),
				widget.Spacer(),
				roundButton("arrow-up", T("Send"), func() { m.sendToPeer(id) }, disabled),
			).Gap(8).Align(widget.AlignCenter),
		).Gap(6).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(12).Pad(8, 10)
		rows := []ggui.Widget{box}
		if e := signal.Get(t.err); e != "" {
			rows = append(rows, widget.Text(e).Size(11.5).Color(skin.DotDown).Selectable())
		}
		return widget.Box(widget.Column(rows...).Gap(6).Stretch()).Pad(8, 10, 10, 10)
	})

	body := widget.Box(widget.Column(
		header,
		hline(),
		widget.Expanded(feed),
		queued,
		approvalCard(m, peer),
		dialogCard(m, peer),
		hline(),
		composer,
	).Stretch()).Fill(skin.Surface0)

	var from, start float64
	edge := widget.Pointer(widget.Box(vline()).Width(panelEdgeWidth)).
		Cursor(ggui.CursorShapeEWResize).
		OnDown(func(ev ggui.PointerEvent) { from, start = ev.Pos.X, signal.Peek(sq.panelWidth) }).
		OnDrag(func(ev ggui.PointerEvent) {
			signal.Set(sq.panelWidth, min(max(start-(ev.Pos.X-from), minSidePanelWidth), maxSidePanelWidth))
		})
	return widget.Row(edge, widget.Expanded(body)).Stretch()
}

// threadPanelWidth is the narrowest a thread shows at: a conversation's
// rows, and its work, want more room than a side chat's answers.
const threadPanelWidth = 380

// teamQuestions are what the agents session id spawned ask the user, over
// its dock: each agent's approval, question or dialog, under who asks, to
// answer there as in its own session; not the agent's whose thread shows,
// which asks in it.
func teamQuestions(m *model, id string) ggui.Widget {
	thread := m.chatState(id).thread.peer
	asking := ggui.Derived(func(read ggui.Read) []string {
		var ids []string
		shown := read.Get(thread)
		for _, s := range teamOf(m.sessions.list(), id) {
			if s.GetId() != shown && (s.GetApproval() != nil || s.GetDialog() != nil) {
				ids = append(ids, s.GetId())
			}
		}
		return ids
	}).WithEqual(slices.Equal[[]string])
	return ggui.View(asking, func(ids []string) ggui.Widget {
		if len(ids) == 0 {
			return widget.EmptyBox()
		}
		rows := make([]ggui.Widget, len(ids))
		for i, kid := range ids {
			who := ggui.Reactive(func() ggui.Widget {
				s, ok := sessionIn(m.sessions.list(), kid)
				if !ok {
					return widget.EmptyBox()
				}
				head := widget.Row(
					sessionAvatarTile(m, s, 20, 6, "approval:"+id),
					widget.Text(sessionTitle(s, m.sessions.titles()[kid])).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
					icon("arrow-right").Size(12).Color(skin.ExtraMuted),
					muted(widget.Text(T("you")).Size(12.5).NoWrap()),
					widget.Spacer(),
					ui.Button(T("Open its thread"), func(ggui.UI) { m.openThread(id, kid) }).Ghost(),
				).Gap(6).Align(widget.AlignCenter)
				return surface.Widget(&lane{child: widget.Box(head).Pad(0, 4)})
			})
			rows[i] = widget.Column(who, approvalCard(m, kid), dialogCard(m, kid)).Gap(4).Stretch()
		}
		return widget.Column(rows...).Gap(8).Stretch()
	})
}

package gui

import (
	"cmp"
	"context"
	"encoding/json"
	"hash/fnv"
	"image/color"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

// chatLaneWidth is the width the transcript and the composer share.
const chatLaneWidth = 900

type chatResult struct {
	Chat   *protocol.Chat
	Err    string
	Loaded bool
}

// chatPages are messages read from further back than the latest, oldest
// first: from Start in the log up to End, where the latest messages began
// when they were last joined on.
type chatPages struct {
	Messages   []*protocol.ChatMessage
	Start, End int64
	Truncated  bool
}

// chatHistoryContiguous reports whether the loaded older pages and live tail
// window form an unbroken history from byte offset 0 of the current segment
// (with zero unloaded gap between older.End and chat.Start), along with
// whether any loaded page reported truncation.
func chatHistoryContiguous(chat *protocol.Chat, older chatPages) (fullHistory, outerTruncated bool) {
	if chat == nil {
		return false, false
	}
	if older.End > 0 {
		return older.Start == 0 && older.End == chat.GetStart(), older.Truncated || chat.GetTruncated()
	}
	return chat.GetStart() == 0, chat.GetTruncated()
}

type chatState struct {
	result *ggui.StateValue[chatResult]
	draft  *ggui.StateValue[string]
	// attached are the files the draft goes with, by their paths on the
	// session's node, shown over its text and sent after it.
	attached *ggui.StateValue[[]string]
	tools    *ggui.StateValue[map[string]bool] // open tool rows, by message key
	// inTerminal opens the session's terminal in place of the composer, to
	// type into what the agent shows there; nil where Chat has none to open.
	inTerminal func()
	loading    bool
	// whole asks the next read for the whole chat, a patch having missed
	// what was on show.
	whole bool
	// older are the messages read from before the latest, for a reader who
	// scrolled back; paging while a read of them is out.
	older  *ggui.StateValue[chatPages]
	paging bool
	// sent is what the composer sent, oldest first, for ↑ and ↓ to bring
	// back; recall is the one shown, len(sent) for none.
	sent   []string
	recall int
	// menu lists the slash commands a draft begins.
	menu *commandMenu

	modelPicker *modelPickerState
	skillPicker *modelPickerState
	ompPanel    *ggui.StateValue[string]
	ompSteering *ggui.StateValue[bool]
	media       ompRPCMediaState
	// metaPrompts are the meta prompts a draft that begins with two slashes calls.
	metaPrompts *metaPromptMenu
	// agent is the subagent whose conversation the pane shows in place of
	// the session's, "" for none, and sub the read of the one shown last.
	agent *ggui.StateValue[string]
	sub   *chatState
	subID string
	// pending are the messages sent and not yet in the log.
	pending *ggui.StateValue[[]pendingMessage]
	// live is the reply streaming and not yet in the log, as the
	// session's node says while the chat follows it (followChat).
	live   *ggui.StateValue[[]*protocol.LiveBlock]
	follow chatFollow
	// suggestion is the agent CLI's inline ghost text prompt suggestion
	// (e.g. Claude Code's post-turn suggestion), and dismissedSuggestion is
	// one the user explicitly dismissed with Escape.
	suggestion          *ggui.StateValue[string]
	dismissedSuggestion *ggui.StateValue[string]
	// ghostCaret is whether the composer's editor, as last painted, would
	// take ghost text: its caret at the end, nothing selected, no input
	// method composing. The Accept chip follows it, as Tab does.
	ghostCaret *ggui.StateValue[bool]
	// composerFocus focuses the composer's field from code, as the Accept
	// chip does after taking the suggestion.
	composerFocus ggui.FocusRef
	// side holds ephemeral /btw side-question input and answer card state
	// for this session; never persisted or added to the conversation history.
	side *sideQuestionState
	// afterRead runs once a read lands that went out after it was asked
	// for; reread asks for one more read, the one out having gone first.
	afterRead []func()
	reread    bool
	// host is what the chat keeps of its session's host, while it shows
	// (followHost).
	host hostShare
}

func (m *model) chatState(id string) *chatState {
	if state := m.chats[id]; state != nil {
		return state
	}
	state := newChatState()
	m.chats[id] = state
	return state
}

func newChatState() *chatState {
	return &chatState{
		result:              ggui.State(chatResult{}).WithEqual(deepEqual),
		older:               ggui.State(chatPages{}).WithEqual(deepEqual),
		draft:               ggui.State(""),
		attached:            ggui.State[[]string](nil).WithEqual(slices.Equal[[]string]),
		tools:               ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		menu:                newCommandMenu(),
		modelPicker:         newModelPickerState(),
		skillPicker:         newModelPickerState(),
		ompPanel:            ggui.State(""),
		ompSteering:         ggui.State(false),
		metaPrompts:         newMetaPromptMenu(),
		agent:               ggui.State(""),
		live:                ggui.State[[]*protocol.LiveBlock](nil).WithEqual(deepEqual),
		suggestion:          ggui.State(""),
		dismissedSuggestion: ggui.State(""),
		ghostCaret:          ggui.State(true),
		side:                newSideQuestionState(),
		host:                hostShare{others: ggui.State[[]*protocol.HostClient](nil).WithEqual(deepEqual), note: ggui.State("")},
		pending: ggui.State[[]pendingMessage](nil).WithEqual(func(a, b []pendingMessage) bool {
			return slices.Equal(a, b)
		}),
	}
}

// toolOpen follows one tool row's fold, defaulting to open for a failed
// tool so the error is in sight.
func (s *chatState) toolOpen(key string, openByDefault bool) ggui.Binding[bool] {
	return ggui.Bind(func() bool {
		if open, ok := s.tools.Get()[key]; ok {
			return open
		}
		return openByDefault
	}, func(open bool) {
		s.tools.Update(func(v map[string]bool) map[string]bool {
			v = maps.Clone(v)
			v[key] = open
			return v
		})
	})
}

func (m *model) setChatMode(id string, chat bool) {
	if !isSessionTab(id) {
		return
	}
	m.ChatModes.Update(func(v map[string]bool) map[string]bool { v = maps.Clone(v); v[id] = chat; return v })
}

func (m *model) toggleChat() { m.toggleChatOf(m.layout.peekActiveTab()) }

// toggleChatOf switches session id between its terminal and its chat.
func (m *model) toggleChatOf(id string) {
	if !m.canSwitchSessionView(id) {
		return
	}
	m.setChatMode(id, !ggui.Untrack(func() bool { return m.chatOn(id) }))
}

// sessionChatOnly reports whether s runs on a structured headless backend
// (OMP RPC or headless ACP) with no interactive PTY to switch to.
func sessionChatOnly(s *protocol.SessionInfo) bool {
	if s == nil {
		return false
	}
	if s.GetCaps()&protocol.CapOMPRPC != 0 || s.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		return true
	}
	return s.GetHeadless() && (s.GetCaps()&protocol.CapACP != 0 || s.GetAgentProtocol() == agentspec.ProtocolACP)
}

// chatOn keeps headless structured sessions in chat view and non-chat sessions
// in terminal view. Other sessions follow their last selected view or default.
func (m *model) chatOn(id string) bool {
	s, ok := sessionIn(m.Sessions.Get(), id)
	if ok {
		if !sessionChatCapable(m.Nodes.Get(), s) {
			return false
		}
		if sessionChatOnly(s) {
			return true
		}
	}
	if chat, ok := m.ChatModes.Get()[id]; ok {
		return chat
	}
	return isSessionTab(id) && m.openChat.Get()
}

func (m *model) loadChat(id string, state *chatState) {
	if m.chats[id] != state {
		return
	}
	m.readChat(id, "", state, func() bool { return m.chats[id] == state })
}

// readChat reads a session's conversation and upgrades replies from daemons
// older than this front-end to the current structured form.
func readChat(ctx context.Context, c *client.Client, req *protocol.ReadChat) (*protocol.Chat, error) {
	out, err := c.ReadChat(ctx, req)
	if err != nil {
		return nil, err
	}
	if out != nil {
		transcript.Upgrade(out)
	}
	return out, nil
}

// readChat reads into state the conversation of session id, or of its
// subagent agent, unless a read of it is out; a reply that comes once
// current reports the state gone is let go.
func (m *model) readChat(id, agent string, state *chatState, current func() bool) {
	info, ok := m.session(id)
	if state.loading || !ok {
		return
	}
	state.loading = true
	// What is on show is asked after by its digest, so a quiet
	// conversation is not sent again.
	shown := ggui.Peek(state.result)
	req := &protocol.ReadChat{NodeId: m.remoteID(info.GetNodeId()), SessionId: id, Agent: agent, Seen: shown.Chat.GetDigest(), Patch: true}
	if state.whole {
		req.Seen, state.whole = 0, false
	}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Chat, error) {
		return readChat(ctx, c, req)
	}, func(chat *protocol.Chat, err error) {
		if !current() {
			return
		}
		state.loading = false
		defer func() {
			if state.reread {
				state.reread = false
				m.readChat(id, agent, state, current)
				return
			}
			after := state.afterRead
			state.afterRead = nil
			for _, fn := range after {
				fn()
			}
		}()
		if err == nil && chat.GetUnchanged() {
			if shown.Err != "" {
				state.result.Set(chatResult{Chat: shown.Chat, Loaded: true})
			}
			settlePending(state) // one that waited too long goes
			return
		}
		if err == nil {
			var ok bool
			if chat, ok = patched(shown.Chat, chat); !ok {
				// A patch of another chat than the one shown: read it
				// whole now, not at the next poll, which leaves the chat
				// behind its terminal till then.
				state.whole, state.reread = true, true
				return
			}
		}
		next := chatResult{Chat: chat, Loaded: true}
		if err != nil {
			next.Chat = ggui.Peek(state.result).Chat
			next.Err = err.Error()
		}
		state.result.Set(next)
		if err == nil && agent == "" && chat.GetUsage() != nil {
			// The session's usage, as Account usage adds it up, is as
			// fresh as its chat: one place, which its Refresh reads too.
			m.usageState(id).usage.Set(chat.GetUsage())
		}
		settlePending(state)
		// The latest moved on past the older pages: what came between
		// joins them.
		if older := ggui.Peek(state.older); older.End > 0 && chat.GetStart() > older.End {
			m.readOlder(id, state, transcript.Span{After: older.End, Before: chat.GetStart()})
		}
	})
}

// patched is chat, a reply that may patch shown, made whole: the messages
// it keeps of shown's are shown's own, so their rows are not built again.
// It is false for a patch of another chat than shown.
func patched(shown, chat *protocol.Chat) (*protocol.Chat, bool) {
	if chat.GetBase() == 0 {
		return chat, true
	}
	old := shown.GetMessages()
	drop, keep := int(chat.GetDrop()), int(chat.GetKeep())
	if chat.GetBase() != shown.GetDigest() || drop < 0 || keep < 0 || drop+keep > len(old) {
		return nil, false
	}
	chat.Messages = slices.Concat(old[drop:drop+keep], chat.GetMessages())
	chat.Base, chat.Drop, chat.Keep = 0, 0, 0
	return chat, true
}

// loadOlder reads the page before what is loaded, for a reader near the
// top, keeping what is in view in place.
func (m *model) loadOlder(id string, state *chatState) {
	before := ggui.Peek(state.result).Chat.GetStart()
	if older := ggui.Peek(state.older); older.End > 0 {
		before = older.Start
	}
	if before <= 0 || state.paging {
		return
	}
	m.readOlder(id, state, transcript.Span{Before: before})
}

// readOlder reads a span of the log older than the latest, and puts it
// with the older pages: before them, or between them and the latest.
func (m *model) readOlder(id string, state *chatState, span transcript.Span) {
	info, ok := m.session(id)
	if !ok || state.paging {
		return
	}
	state.paging = true
	req := &protocol.ReadChat{NodeId: m.remoteID(info.GetNodeId()), SessionId: id, Before: span.Before, After: span.After}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Chat, error) {
		return readChat(ctx, c, req)
	}, func(chat *protocol.Chat, err error) {
		if m.chats[id] != state {
			return
		}
		state.paging = false
		older := ggui.Peek(state.older)
		switch {
		case err != nil:
		case span.After == 0: // a page before the rest
			if older.End == 0 {
				older.End = span.Before
			}
			older.Messages, older.Start = joinChat(chat.GetMessages(), older.Messages), chat.GetStart()
			older.Truncated = older.Truncated || chat.GetTruncated()
			state.older.Set(older)
		case chat.GetStart() == span.After: // the gap, whole
			older.Messages, older.End = joinChat(older.Messages, chat.GetMessages()), span.Before
			older.Truncated = older.Truncated || chat.GetTruncated()
			state.older.Set(older)
		default: // more came between than one read holds: start over
			state.older.Set(chatPages{})
		}
	})
}

// toLatest goes back to the latest messages alone, at the bottom.
func (m *model) toLatest(state *chatState, scroll *widget.ScrollController) {
	scroll.ScrollTo(scroll.MaxOffset())
	state.older.Set(chatPages{})
}

// joinChat is older then newer, a result newer begins with put on the call
// in older it answers, as one read would have.
// chatMessages are the messages of a chat as read: the older pages read
// for a reader scrolled back, and the latest.
func chatMessages(latest chatResult, older chatPages) []*protocol.ChatMessage {
	if older.End > 0 {
		return joinChat(older.Messages, latest.Chat.GetMessages())
	}
	return latest.Chat.GetMessages()
}

func joinChat(older, newer []*protocol.ChatMessage) []*protocol.ChatMessage {
	out := slices.Clone(older)
	calls := map[string]int{}
	for i, msg := range out {
		if msg.GetRole() == "tool" && !msg.GetOutput() && msg.GetId() != "" {
			calls[msg.GetId()] = i
		}
	}
	for _, msg := range newer {
		if i, ok := calls[msg.GetId()]; ok && msg.GetRole() == "tool" && msg.GetOutput() {
			call := proto.CloneOf(out[i])
			call.Result, call.Error, call.Pending = msg.GetText(), msg.GetError(), false
			out[i] = call
			continue
		}
		out = append(out, msg)
	}
	return out
}

// sessionChatCapable reports whether session s supports a readable Chat
// transcript and usage view, combining per-session capability bits (which stay
// accurate for locally retained direct-SSH sessions even after their host
// upgrades to daemon mode) with the host's current direct-SSH fallback check
// for older daemons.
func sessionChatCapable(nodes []*protocol.Node, s *protocol.SessionInfo) bool {
	if s == nil {
		return false
	}
	if hasCap(s, protocol.CapDirectSSH) || directSSHIn(nodes, s.GetNodeId()) {
		return false
	}
	return hasCap(s, protocol.CapChat)
}

// chatCapable reports whether a session's agent has a native conversation to
// show. A plain shell or direct-SSH session has none, so it keeps its terminal.
func (m *model) chatCapable(id string) bool {
	s, ok := m.session(id)
	return ok && sessionChatCapable(ggui.Peek(m.Nodes), s)
}

func (m *model) canSwitchSessionView(id string) bool {
	s, ok := m.session(id)
	if !ok {
		return false
	}
	if sessionChatOnly(s) {
		return false
	}
	return sessionChatCapable(ggui.Peek(m.Nodes), s)
}

// hasCap reports whether mako follows what c says of s's agent: as the
// session's daemon says, or as a node or this build knows the agent, from
// a daemon older than caps.
func hasCap(s *protocol.SessionInfo, c uint32) bool {
	caps := s.GetCaps()
	if caps == 0 {
		_, _, caps = agentLook(s.GetAgent())
	}
	return caps&c != 0
}

// sessionView switches only presentation. The attachment and terminal parser
// stay alive when chat is shown, so switching back has the current screen.
// The switch between them is in the pane's tab bar; see viewSwitch.
func sessionView(m *model, id string, group int) ggui.Widget {
	isChat := ggui.Derived(func() bool { return m.chatOn(id) })
	content := ggui.Keyed(isChat, func(chat bool) ggui.Widget {
		if chat {
			return chatView(m, id, group)
		}
		focus := m.layout.peekGroupFocused(group)
		term := newTerminalView(m.conns[id], func() prefs { return ggui.Peek(m.Prefs) }, focus).
			OnDrop(func(paths []string, typed func([]string)) { m.handOver(id, paths, typed) }).
			OnPasteImage(func(png []byte, typed func([]string)) { m.pasteImage(id, png, typed) }).
			OnRiskyPaste(m.confirmPaste).
			OnLink(func(target, cwd string) { m.followLink(id, target, cwd) })
		// The session may be shown elsewhere too, in another pane or window:
		// once this view goes, that one takes the terminal's size.
		ggui.OnCleanup(term.Release)
		body := widget.DropZone(term, func(d widget.Dropped[pathDrag]) { term.SetDropOver(false); term.TypePaths([]string{d.Value.Path}) }).OnHover(term.SetDropOver)
		return widget.Column(exitedBar(m, id), authErrorBar(m, id), approvalBar(m, id), widget.Expanded(widget.Stack(body, usageOverlay(m, id, nil, viewChip(m, id, group)), findBar(m, id, terminalFinder(m.conns[id]))).Expand())).Stretch()
	})
	// The image is softened under the terminal alone: chat keeps it sharp.
	blur := ggui.Map(m.Prefs, func(p prefs) bool { return p.TerminalBackgroundBlur })
	soft := ggui.Derived(func() bool { return blur.Get() && !isChat.Get() })
	return backdropped(m, sessionBackdrop, content, soft)
}

// viewSwitch switches a session between its terminal and its chat: a
// pill whose track holds the two glyphs, a light thumb sliding behind the
// one in view. A click anywhere on it switches to the other, which is what
// it is named for. A plain shell has no conversation, so it has none.
func viewSwitch(m *model, id string, group int) ggui.Widget {
	// Read once, so the switch follows the one bool, not what decides it.
	on := ggui.Derived(func() bool { return m.chatOn(id) })
	mode := ggui.Bind(on.Get, func(chat bool) { m.focusGroup(group); m.setChatMode(id, chat) })
	return glyphSwitch(mode, "square-terminal", "messages-square", T("Chat"), T("Terminal"), T("Toggle chat and terminal"))
}

// glyphSwitch is a two-sided switch between the views mode picks, false
// for left's glyph and true for right's: a pill whose track holds the two
// glyphs, a light thumb sliding behind the one in view. A click anywhere
// on it switches to the other, which is what it is named for: toLeft
// while right's is in view, toRight while left's is.
func glyphSwitch(mode ggui.Binding[bool], left, right, toRight, toLeft, tip string) ggui.Widget {
	side := func(glyph string, on bool) ggui.Widget {
		g := ggui.Reactive(func() ggui.Widget {
			// Black on the light thumb in view; the other quiet on the track.
			var c color.Color = skin.ExtraMuted
			if mode.Get() == on {
				c = viewThumbInk()
			}
			return icon(glyph).Size(14).Color(c)
		})
		return widget.Box(widget.Center(g)).Size(viewSideWidth+viewToggleInset, viewTrackHeight)
	}
	toggle := &viewToggle{right: mode, child: widget.Row(side(left, false), side(right, true))}
	button := ui.ButtonWith(toggle, func() { mode.Set(!ggui.Untrack(mode.Get)) }).Variant(viewSideButton).Pad(0).
		Radius(viewTrackHeight / 2).
		BindName(ggui.Map(mode, func(on bool) string { return pick(on, toLeft, toRight) }))
	return ui.Tooltip(button, tip)
}

// viewChip floats the switch over the top-right corner for a session with two views.
func viewChip(m *model, id string, group int) ggui.Widget {
	if !m.canSwitchSessionView(id) {
		return nil
	}
	return raisedChip(viewSwitch(m, id, group)).Radius(viewChipHeight / 2).Pad(viewChipPad)
}

// forkTipChip floats a session-level "Fork conversation" button when the
// session advertises CapForkTip (revision 77).
func forkTipChip(m *model, id string) ggui.Widget {
	shown := ggui.Derived(func() bool {
		s, ok := sessionIn(m.Sessions.Get(), id)
		if !ok {
			return false
		}
		return canForkConversationTipAt(m.Conn.Get(), m.Nodes.Get(), s)
	})
	return ggui.If(shown, func() ggui.Widget {
		btn := ui.ButtonWith(icon("git-branch").Size(14).Color(skin.Muted), func() {
			m.forkConversationTip(id)
		}).Ghost().Pad(4).Radius(viewChipHeight / 2).Name(T("Fork conversation"))
		return raisedChip(ui.Tooltip(btn, T("Fork conversation"))).Radius(viewChipHeight / 2).Pad(viewChipPad)
	})
}

func chatTopRightChips(m *model, id string, group int) ggui.Widget {
	fork := forkTipChip(m, id)
	view := viewChip(m, id, group)
	if view == nil {
		return fork
	}
	return widget.Row(fork, view).Gap(6).Align(widget.AlignCenter)
}

// The view switch's measures: each side, and the track's margin around
// the thumb.
const (
	viewSideWidth   = 26
	viewSideHeight  = 20
	viewToggleInset = 2
	viewChipPad     = 3
	viewTrackHeight = viewSideHeight + 2*viewToggleInset
	viewChipHeight  = viewTrackHeight + 2*viewChipPad
)

// sessionControlsBottom is how far down a session's view the controls
// floating over its top reach: the view switch's chip, the tallest of them.
const sessionControlsBottom = sessionOverlayInsetY + viewChipHeight

// viewSideButton is the view switch as a button: its own drawing alone,
// with no fill of the button's over it.
var viewSideButton = ui.NewVariant("view-switch", func(t *uitheme.Theme) ui.ButtonStyle {
	return ui.ButtonStyle{Label: t.Fg}
})

// viewThumb is the colour of the view switch's thumb, near white in either
// theme, and viewThumbInk the glyph's on it.
func viewThumb() color.Color {
	if pal, ok := uitheme.Use().Get(skin.Key); ok && pal.Dark {
		return pal.Fg
	}
	return skin.SolidBg
}

func viewThumbInk() color.Color {
	if pal, ok := uitheme.Use().Get(skin.Key); ok && pal.Dark {
		return pal.Surface0
	}
	return skin.Fg
}

// viewToggle draws a two-sided switch's track and its thumb, which slides
// to the right side while right holds, under its sides of equal width.
type viewToggle struct {
	right ggui.Readable[bool]
	child ggui.Widget

	track, thumb, border color.Color
	motion               time.Duration
}

var viewThumbSlot = ggui.NewSlot[*ggui.Motion]("view switch thumb")

func (v *viewToggle) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	theme := uitheme.Of(env)
	v.track, v.border = theme.Muted, theme.Border
	v.thumb = ggui.ResolveColor(viewThumb(), env)
	v.motion = env.Motion(theme.MotionFast)
	return v.child.Layout(c, env)
}

func (v *viewToggle) Paint(dst *ggui.Canvas, r ggui.Rect) {
	right := ggui.Untrack(v.right.Get)
	k := dst.Ease(ggui.Anchor{Rect: r}, viewThumbSlot, pick(right, 1.0, 0.0), v.motion)
	dst.FillRoundRect(r, r.Size.H/2, v.track)
	thumb := ggui.Rct(r.Origin.Add(ggui.Pt(viewToggleInset+k*viewSideWidth, viewToggleInset)), ggui.Sz(viewSideWidth, viewSideHeight))
	dst.FillRoundRect(thumb, thumb.Size.H/2, v.thumb)
	dst.StrokeRoundRect(thumb, thumb.Size.H/2, 1, v.border)
	dst.Paint(v.child, r)
}

func chatView(m *model, id string, group int) ggui.Widget {
	state := m.chatState(id)
	ggui.Effect(func() ggui.Cleanup {
		m.loadChat(id, state)
		unfollow := m.followChat(id, "", state, func(then func()) { readThen(state, then, func() { m.loadChat(id, state) }) })
		unhost := m.followHost(id, state)
		// Read every few seconds too, for a node that cannot be followed,
		// and now and then in case a word of it is lost.
		stop := m.every(2*time.Second, func() {
			if ggui.Untrack(func() bool { return m.chatOn(id) }) && pollChat(state) {
				m.loadChat(id, state)
			}
		})
		return func() { unfollow(); unhost(); stop() }
	})

	scroll := &widget.ScrollController{}
	offset := ggui.State(0.0)
	loaded := ggui.Derived(func() []*protocol.ChatMessage {
		return chatMessages(state.result.Get(), state.older.Get())
	})
	logged := ggui.Derived(func() []chatTurnItem {
		v, older := state.result.Get(), state.older.Get()
		fullHistory, outerTruncated := chatHistoryContiguous(v.Chat, older)
		turns := chatTurnsWithSegments(loaded.Get(), agentsByCall(v.Chat.GetAgents()), fullHistory, outerTruncated, v.Chat.GetConversation())
		return append(turns, pendingTurns(state.pending.Get())...)
	}).WithEqual(deepEqual)
	turns := withLive(logged, state)
	// What stands over the conversation: why it cannot be read, that it is
	// on its way, or that more of it is further back.
	head := ggui.Reactive(func() ggui.Widget {
		v, older := state.result.Get(), state.older.Get()
		start := v.Chat.GetStart()
		if older.End > 0 {
			start = older.Start
		}
		var rows []ggui.Widget
		if v.Err != "" {
			rows = append(rows, widget.Text(v.Err).Size(13).Color(skin.Muted).Selectable())
		}
		switch {
		case !v.Loaded:
			rows = append(rows, muted(widget.Text(T("Loading conversation…"))))
		case v.Err != "":
		case !v.Chat.GetSupported():
			rows = append(rows, muted(widget.Text(T("This agent keeps no conversation mako can read. Use Terminal for it."))))
		case v.Chat.GetConversation() == "":
			rows = append(rows, muted(widget.Text(T("Waiting for this agent to save its conversation. It will connect automatically."))))
		case len(loaded.Get()) == 0:
			rows = append(rows, muted(widget.Text(T("No messages yet. The conversation updates as the agent saves it."))))
		}
		if start > 0 {
			// More is further back. A feed too short to scroll reads it at
			// once, once it is laid out and its extent known.
			rows = append(rows, &onPaint{child: widget.Center(ui.Spinner().Size(14)), fn: func(*ggui.Canvas, ggui.Rect) {
				if scroll.MaxOffset() == 0 {
					m.loadOlder(id, state)
				}
			}})
		}
		if len(rows) == 0 {
			return widget.Box()
		}
		return widget.Padding(widget.Column(rows...).Gap(chatGap).Stretch(), 0, 0, chatGap, 0)
	})
	find := &chatFinder{turns: turns, scroll: scroll, marks: map[string]rowMark{}}
	// The conversation starts below the controls floating over the feed's
	// top. The room is the feed's own, above its head: what scrolls up
	// passes under the controls, and the scroll, its bar and the rail keep
	// the whole height.
	scrolling, feed := chatFeed(m, id, state, turns, widget.Padding(head, sessionControlsBottom, 0, 0, 0), find)
	scrolling.Controller(scroll).BindOffset(offset)
	// Scrolling up near the top of what is loaded reads the log from
	// further back. Only up: the feed opens at the top before it shows the
	// latest at the bottom.
	last := 0.0
	ggui.Watch(offset, func(off float64) {
		if off < last && off < olderNear {
			m.loadOlder(id, state)
		}
		last = off
	})
	chatUsage := ggui.Map(state.result, func(v chatResult) *protocol.Usage {
		return v.Chat.GetUsage()
	}).WithEqual(protocol.Same)
	// The composer belongs to Chat alone, as in ovis: Terminal mode's grid
	// is its own input surface, and a file view has no session to type into.
	session := widget.Column(
		widget.Expanded(widget.Stack(feed, newTurnRail(m, find, turns), &afterPaint{fn: find.painted}, hostBadge(m, id), toLatestButton(m, state, scroll, offset),
			usageOverlay(m, id, chatUsage, chatTopRightChips(m, id, group)), findBar(m, id, find.finder())).Expand()),
		exitedCard(m, id), authErrorCard(m, id), approvalCard(m, id), dialogCard(m, id), compactingRow(m, id), planProgress(m, id, state), liveActivityCard(m, id, state), runningAgents(m, id, state), runningTasks(m, id), goalBanner(m, id), chatInput(m, id, state),
	).Stretch()
	withSide := widget.Row(
		widget.Expanded(session),
		sideChatPanel(m, id, state),
	).Stretch()
	// A subagent opened shows its conversation in place of the session's,
	// which is built once and kept, scroll and draft and all, to come back
	// to.
	return crossfade(state.agent, func(agent string) ggui.Widget {
		if agent == "" {
			return withSide
		}
		return agentChatView(m, id, agent)
	})
}

// chatFeed is a conversation's turns of state, under head, in the lane: at
// the latest it stays there as the agent writes on; scrolled back, it
// stays where the reader is. A long conversation has thousands of turns:
// only those near the window are built and laid out, each drawn again only
// when it changes. Older ones coming in above keep what is in view in
// place. find, when there is one, finds in the feed.
//
// It is the feed's scroll, to set up, and the feed to show: the scroll in
// its selection.
func chatFeed(m *model, id string, state *chatState, turns ggui.Readable[[]chatTurnItem], head ggui.Widget, find *chatFinder) (scroll *widget.ScrollWidget, feed ggui.Widget) {
	list := widget.EachKeyed(turns, func(t chatTurnItem) string { return t.Key }, func(row widget.EachItem[chatTurnItem]) ggui.Widget {
		// A read of the conversation brings every message anew: a turn is
		// drawn again only when what it holds changed.
		turn := ggui.Map(row.Value, func(t chatTurnItem) chatTurnItem { return t }).WithEqual(deepEqual)
		w := ggui.View(turn, func(t chatTurnItem) ggui.Widget {
			info, _ := m.session(id)
			return chatTurnRow(m, id, info, state, t)
		})
		if find == nil {
			return w
		}
		return find.mark(row.Initial().Key, w)
	}).Gap(chatGap).Stretch().EstimatedExtent(chatTurnEstimate).Retain(chatRetain)
	content := &lane{child: widget.Box(widget.Column(head, list).Stretch()).Pad(18, 0)}
	scroll = widget.Scroll(content).FollowEnd().Bar(skin.Surface3)
	// A drag selects through the turns in view, from one message into the
	// next, and copies them as they read; a click anywhere in the feed, on
	// a message or the room around and below them, drops the selection.
	area := widget.SelectionArea(scroll)
	if find != nil {
		find.area = area
	}
	return scroll, area
}

// olderNear is how near the top of the feed the reader comes before older
// messages are read, and toLatestFar how far from the bottom before the
// way back to the latest shows.
const (
	olderNear   = 400
	toLatestFar = 240
)

// hostBadge names the node the session runs on, over the feed's top-left
// corner.
func hostBadge(m *model, id string) ggui.Widget {
	name := ggui.Derived(func() string {
		s, ok := sessionIn(m.Sessions.Get(), id)
		if !ok {
			return ""
		}
		return nodeName(m.Nodes.Get(), s.GetNodeId())
	})
	return ggui.View(name, func(n string) ggui.Widget {
		if n == "" {
			return widget.Box()
		}
		return widget.Padding(overlayChip(icon("server").Size(13), muted(widget.Text(n).Size(12).NoWrap())), sessionOverlayInsetY, 0, 0, 14)
	})
}

// toLatestButton floats over the feed's foot while the reader is up the
// conversation, and takes them back down to the latest.
func toLatestButton(m *model, state *chatState, scroll *widget.ScrollController, offset ggui.Readable[float64]) ggui.Widget {
	// A Map, so the button is built as the reader crosses the line, not on
	// every step of the scroll.
	far := ggui.Map(offset, func(o float64) bool { return ggui.Untrack(scroll.MaxOffset)-o >= toLatestFar })
	return ggui.View(far, func(far bool) ggui.Widget {
		if !far {
			return widget.Box()
		}
		btn := ui.ButtonWith(icon("arrow-down").Size(16).Color(skin.Fg), func() { m.toLatest(state, scroll) }).
			Outline().Pad(8).Radius(18).Name(T("Latest"))
		return widget.Padding(widget.Align(widget.Box(btn).Radius(18).Shadow(uitheme.Use().PanelShadow)).At(0.5, 1), 0, 0, 14, 0)
	})
}

// onPaint runs fn once, the first time it is painted: after the layout it
// is part of, which has the scroll's new extent.
type onPaint struct {
	child ggui.Widget
	fn    func(dst *ggui.Canvas, r ggui.Rect)
}

func (o *onPaint) Layout(c ggui.Constraints, env ggui.Env) ggui.Size { return o.child.Layout(c, env) }

func (o *onPaint) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(o.child, r)
	if o.fn != nil {
		o.fn(dst, r)
		o.fn = nil
	}
}

// lane centres its child in the width it is given, at most chatLaneWidth
// wide with laneGutter on each side: the transcript's column, which the
// composer and the cards under the feed share. Unlike Align it takes its
// child's height, as it must under a Scroll and in a Column.
type lane struct {
	child ggui.Widget
	size  ggui.Size
}

// laneGutter is the room on each side of the lane.
const laneGutter = 24

func (l *lane) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := max(min(c.MaxW, chatLaneWidth)-2*laneGutter, 0)
	l.size = l.child.Layout(ggui.Constraints{MinW: w, MaxW: w, MaxH: c.MaxH}, env)
	return c.Constrain(ggui.Sz(c.MaxW, l.size.H))
}

func (l *lane) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(l.child, ggui.Rct(ggui.Pt(r.Origin.X+(r.Size.W-l.size.W)/2, r.Origin.Y), l.size))
}

// toolGroupName names the tool a tool message belongs to so only consecutive
// calls of the same tool merge into one card/run.
func toolGroupName(msg *protocol.ChatMessage) string {
	name, _, _, _, _ := toolParts(msg)
	return name
}

// chatTurns draws the conversation: the user on the right, the agent's prose
// as a page, and each run of consecutive calls to the same tool (or a run of
// low-signal swarm coordination/polling calls) as one quiet card whose rows
// fold. A run of repeated calls folds into one line naming the tool and its
// targets, all but the last run, which is the agent's work in hand (except
// swarm sync runs, which stay folded unless a call failed).
func chatTurns(messages []*protocol.ChatMessage, agents map[string]*protocol.SubAgent) []chatTurnItem {
	var turns []chatTurnItem
	sameToolRun := func(a, b *protocol.ChatMessage) bool {
		if a.GetRole() != "tool" || b.GetRole() != "tool" {
			return false
		}
		if isSwarmSyncTool(a) && isSwarmSyncTool(b) {
			return true
		}
		return toolGroupName(a) == toolGroupName(b)
	}
	lastRun := -1
	for i := range messages {
		if messages[i].GetRole() == "tool" && (i == 0 || !sameToolRun(messages[i-1], messages[i])) {
			lastRun = i
		}
	}
	seen := map[string]int{}
	lastHandoff := -1
	for i, msg := range messages {
		if msg.GetRole() == "handoff" {
			lastHandoff = i
		}
	}
	userIdx := 0
	for i := 0; i < len(messages); {
		start := i
		t := chatTurnItem{Key: chatMessageKey(messages[i]), UserTurnIndex: -1}
		if messages[i].GetRole() == "tool" {
			t.Key = "run:" + t.Key
			t.SwarmSync = isSwarmSyncTool(messages[start])
			t.Folded = start != lastRun || t.SwarmSync
			for i < len(messages) && sameToolRun(messages[start], messages[i]) {
				t.Messages = append(t.Messages, messages[i])
				t.Agents = append(t.Agents, agents[messages[i].GetId()])
				i++
			}
		} else {
			if messages[i].GetRole() == "user" && start > lastHandoff {
				t.UserTurnIndex = userIdx
				userIdx++
			}
			t.Messages = messages[i : i+1]
			i++
		}
		// The same words said twice, with no ID to tell them apart, are
		// two turns.
		if n := seen[t.Key]; n > 0 {
			seen[t.Key]++
			t.Key += "#" + strconv.Itoa(n)
		} else {
			seen[t.Key] = 1
		}
		turns = append(turns, t)
	}
	return turns
}

// handoffSegmentMeta is the segment anchor metadata carried in a handoff
// divider message's Result JSON (produced by daemon/handoff.go).
type handoffSegmentMeta struct {
	Segment        *int   `json:"segment"`
	ConversationID string `json:"conversation_id"`
	Truncated      bool   `json:"truncated"`
}

func parseHandoffSegmentMeta(msg *protocol.ChatMessage) (handoffSegmentMeta, bool) {
	if msg == nil || msg.GetRole() != "handoff" {
		return handoffSegmentMeta{}, false
	}
	raw := strings.TrimSpace(msg.GetResult())
	if raw == "" {
		return handoffSegmentMeta{}, false
	}
	var meta handoffSegmentMeta
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		return handoffSegmentMeta{}, false
	}
	if meta.Segment == nil || *meta.Segment < 0 {
		return handoffSegmentMeta{}, false
	}
	return meta, true
}

// turnBranch carries per-turn segment anchor metadata for BranchSessionFromTurn,
// covering both archived pre-handoff segments and the current live segment.
type turnBranch struct {
	HasSegmentIndex   bool   // true for archived pre-handoff segments; false for current (latest) segment
	SegmentIndex      int    // 0-based archived segment index when HasSegmentIndex is true
	SegmentConvID     string // expected_conversation_id for this segment
	SegmentUserTurn   int    // 0-based user turn ordinal within this segment
	SegmentContiguous bool   // true iff turns 0..SegmentUserTurn are contiguous from start of segment
}

// chatTurnsWithSegments builds chatTurns and annotates each user turn with
// FullHistory (for current-segment rewind) and per-segment Branch metadata
// across handoff dividers (for verified-anchor BranchSessionFromTurn).
func chatTurnsWithSegments(messages []*protocol.ChatMessage, agents map[string]*protocol.SubAgent, fullHistory, outerTruncated bool, currentConvID string) []chatTurnItem {
	turns := chatTurns(messages, agents)
	if fullHistory {
		for i := range turns {
			turns[i].FullHistory = true
		}
	}

	var dividers []int
	for i := range turns {
		if len(turns[i].Messages) == 1 && turns[i].Messages[0].GetRole() == "handoff" {
			dividers = append(dividers, i)
		}
	}

	// Archived pre-handoff runs: each run immediately precedes its divider.
	runStart := 0
	for r, divIdx := range dividers {
		if meta, ok := parseHandoffSegmentMeta(turns[divIdx].Messages[0]); ok {
			contiguous := !meta.Truncated
			if r == 0 && (outerTruncated || !fullHistory) {
				contiguous = false
			}
			segTurn := 0
			for j := runStart; j < divIdx; j++ {
				if len(turns[j].Messages) == 1 && turns[j].Messages[0].GetRole() == "user" {
					turns[j].Branch = &turnBranch{
						HasSegmentIndex:   true,
						SegmentIndex:      *meta.Segment,
						SegmentConvID:     meta.ConversationID,
						SegmentUserTurn:   segTurn,
						SegmentContiguous: contiguous,
					}
					segTurn++
				}
			}
		}
		runStart = divIdx + 1
	}

	// Current (latest) segment after the last handoff divider (or all turns if none).
	curContiguous := fullHistory
	if len(dividers) == 0 && outerTruncated {
		curContiguous = false
	}
	segTurn := 0
	for j := runStart; j < len(turns); j++ {
		if len(turns[j].Messages) == 1 && turns[j].Messages[0].GetRole() == "user" {
			turns[j].Branch = &turnBranch{
				HasSegmentIndex:   false,
				SegmentConvID:     currentConvID,
				SegmentUserTurn:   segTurn,
				SegmentContiguous: curContiguous,
			}
			segTurn++
		}
	}
	return turns
}

// chatTurnItem is one turn of the feed: a message, or a run of tool calls
// with the sub-agent each started, if any.
type chatTurnItem struct {
	Key           string
	Messages      []*protocol.ChatMessage
	Agents        []*protocol.SubAgent
	UserTurnIndex int         // 0-based index among user turns in the current segment; -1 for archived/non-user turns
	FullHistory   bool        // true when offset 0 of the current conversation log is loaded with no pagination gap
	Branch        *turnBranch // non-nil for user turns in a branchable segment (archived or current)
	Folded        bool        // a long run folded to a line
	SwarmSync     bool        // a coalesced run of low-signal swarm coordination calls
	Sending       bool        // a message sent, not yet in the log
	Thinking      bool        // the agent thinks or reports a live activity status
	Status        string      // live activity label (e.g. "Reading file…"), empty for default "Thinking…"
}

// chatGap is the room between the feed's turns, and chatTurnEstimate how
// tall one is taken to be until it is laid out. chatRetain is how many
// turns out of sight stay built: a long conversation scrolled through
// would otherwise keep every turn it ever showed, its text laid out and
// its glyphs, for as long as it is open.
const (
	chatGap          = 14
	chatTurnEstimate = 120
	chatRetain       = 64
)

// chatTurnRow draws a turn: the user's on the right, the agent's prose as
// a page, a run of tools as one quiet card whose rows fold.
func chatTurnRow(m *model, id string, info *protocol.SessionInfo, state *chatState, t chatTurnItem) ggui.Widget {
	if len(t.Messages) == 0 {
		return widget.Box()
	}
	if t.Thinking {
		return thinkingRow(t.Status)
	}
	if t.Sending {
		label := widget.Row(widget.Spacer(), icon("clock").Size(11).Color(skin.ExtraMuted), widget.Text(T("Sent")).Size(11).Color(skin.ExtraMuted)).Gap(4).Align(widget.AlignCenter)
		return widget.Column(widget.Opacity(chatTurn(m, id, info, t.Messages[0], nil), 0.6), label).Gap(4).Stretch()
	}
	if t.Messages[0].GetRole() != "tool" {
		var rewind *turnRewind
		if ggui.Peek(state.agent) == "" && t.Messages[0].GetRole() == "user" && (t.UserTurnIndex >= 0 || t.Branch != nil) {
			rewind = &turnRewind{
				UserTurnIndex: t.UserTurnIndex,
				FullHistory:   t.FullHistory,
				Branch:        t.Branch,
			}
		}
		return chatTurn(m, id, info, t.Messages[0], rewind)
	}
	var tools []ggui.Widget
	for i, msg := range t.Messages {
		tools = append(tools, toolRow(m, id, state, msg, t.Agents[i]))
	}
	var body ggui.Widget = widget.Column(tools...).Gap(2).Stretch()
	if len(tools) >= foldRun {
		body = toolRun(m, id, state, t, body)
	}
	return widget.Box(body).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(6, 8)
}

// foldRun is how many consecutive calls to the same tool fold into one line.
const foldRun = 2

// toolRun is a run of consecutive calls to the same tool (or a coalesced run of
// low-signal swarm coordination/polling tools), folded to a line showing the
// tool's icon, name, count, and target summary.
func toolRun(m *model, id string, state *chatState, t chatTurnItem, body ggui.Widget) ggui.Widget {
	first := t.Messages[0]
	var details []string
	var anyFailed, anyActive bool
	for i, msg := range t.Messages {
		_, detail := toolDisplay(msg)
		if detail != "" && !slices.Contains(details, detail) {
			details = append(details, detail)
		}
		if msg.GetError() {
			anyFailed = true
		}
		if msg.GetPending() || t.Agents[i].GetRunning() {
			anyActive = true
		}
	}
	openByDefault := !t.Folded || anyFailed || anyActive
	if t.SwarmSync {
		openByDefault = anyFailed
	}
	open := state.toolOpen("run:"+chatMessageKey(first), openByDefault)
	mixedSync := t.SwarmSync && !sameRawTool(t.Messages)
	glyphName := toolRowGlyph(first)
	if mixedSync {
		glyphName = "refresh-cw"
	}
	var glyph ggui.Widget = icon(glyphName).Size(14).Color(pick(anyFailed, skin.DotDown, skin.Muted))
	if anyActive {
		still := glyph
		glyph = ggui.Reactive(func() ggui.Widget {
			for i, msg := range t.Messages {
				if toolLive(m, id, msg, t.Agents[i]) {
					return ui.Spinner().Size(14)
				}
			}
			return still
		})
	}
	if mixedSync {
		titleText := Tf("Swarm sync · %d calls", len(t.Messages))
		title := widget.Text(titleText).Size(12.5).Weight(ggui.WeightMedium).NoWrap()
		header := foldHeader(open, glyph, title, swarmSyncSummary(t.Messages), titleText)
		return widget.Column(header, reveal(open, func() ggui.Widget { return body })).Gap(2).Stretch()
	}
	name, _ := toolDisplay(first)
	count := "×" + strconv.Itoa(len(t.Messages))
	title := widget.Row(
		widget.Text(name).Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap(),
		muted(widget.Text(count).Size(12).NoWrap()),
	).Gap(6).Align(widget.AlignCenter)
	header := foldHeader(open, glyph, title, strings.Join(details, ", "), name+" "+count)
	return widget.Column(header, reveal(open, func() ggui.Widget { return body })).Gap(2).Stretch()
}

// foldHeader is the line a fold opens and closes from: a glyph, a title,
// a muted detail, and a chevron that turns as it opens.
func foldHeader(open ggui.Binding[bool], glyph, title ggui.Widget, detail, name string) ggui.Widget {
	return ui.ButtonWith(widget.Row(
		glyph,
		title,
		widget.Expanded(muted(widget.Text(detail).Size(12).NoWrap().Ellipsis())),
		chevron(open, 13, skin.ExtraMuted),
	).Gap(8).Stretch(), func() { open.Set(!ggui.Untrack(open.Get)) }).Ghost().Pad(4, 6).Radius(6).Name(name)
}

func canRewindConversationByCaps(info *protocol.SessionInfo, msg *protocol.ChatMessage, userTurnIndex int, fullHistory bool) bool {
	if info == nil || msg == nil || msg.GetRole() != "user" || userTurnIndex < 0 {
		return false
	}
	caps := info.GetCaps()
	if caps&protocol.CapRewind != 0 {
		if info.GetConversationId() == "" {
			return false
		}
		return (caps&protocol.CapRewindByMessageID != 0 && msg.GetId() != "") || fullHistory
	}
	if caps&protocol.CapRewindFresh != 0 {
		return fullHistory && userTurnIndex == 0
	}
	return false
}

func canRewindConversationLegacy(info *protocol.SessionInfo, msg *protocol.ChatMessage, userTurnIndex int, fullHistory bool) bool {
	if info == nil || msg == nil || msg.GetRole() != "user" || userTurnIndex < 0 {
		return false
	}
	if info.GetConversationId() == "" {
		return false
	}
	if _, ok := registry.As[agent.TranscriptForker](info.GetAgent()); ok {
		return msg.GetId() != "" || fullHistory
	}
	if tr, ok := registry.As[agent.ThreadRewinder](info.GetAgent()); ok && tr.SupportsThreadRewind() {
		return fullHistory
	}
	if info.GetHeadless() && !isOMPRPCSession(info) {
		return fullHistory && userTurnIndex == 0
	}
	return false
}

func canRewindConversationAt(conn connState, nodes []*protocol.Node, info *protocol.SessionInfo, msg *protocol.ChatMessage, userTurnIndex int, fullHistory bool) bool {
	if info == nil || msg == nil || msg.GetRole() != "user" || userTurnIndex < 0 {
		return false
	}
	if nodeSupportsRevision(conn, nodes, info.GetNodeId(), protocol.RevisionProviderParity) {
		return canRewindConversationByCaps(info, msg, userTurnIndex, fullHistory)
	}
	return canRewindConversationLegacy(info, msg, userTurnIndex, fullHistory)
}

func canForkConversationTipAt(conn connState, nodes []*protocol.Node, info *protocol.SessionInfo) bool {
	if info == nil || info.GetState() != protocol.StateRunning || info.GetConversationId() == "" {
		return false
	}
	return nodeSupportsRevision(conn, nodes, info.GetNodeId(), protocol.RevisionProviderParity) &&
		info.GetCaps()&protocol.CapForkTip != 0
}

func (m *model) canForkConversationTip(id string) bool {
	s, ok := m.session(id)
	return ok && canForkConversationTipAt(ggui.Peek(m.Conn), ggui.Peek(m.Nodes), s)
}

// canRewindTurnAt reports whether a user message can be rewound from: its
// conversation, or, when code says the session's code can be, its code.
func canRewindTurnAt(conn connState, nodes []*protocol.Node, info *protocol.SessionInfo, msg *protocol.ChatMessage, userTurnIndex int, fullHistory, code bool) bool {
	if canRewindConversationAt(conn, nodes, info, msg, userTurnIndex, fullHistory) {
		return true
	}
	return code && info != nil && msg.GetRole() == "user" && userTurnIndex >= 0
}

// turnRewind is where a user message the session can be rewound or branched
// from sits in its conversation: its current-segment index for rewind, and
// optional per-segment anchor metadata for BranchSessionFromTurn.
type turnRewind struct {
	UserTurnIndex int
	FullHistory   bool
	Branch        *turnBranch
}

func (t turnRewind) branchUserTurnIndex() int {
	if t.Branch != nil {
		return t.Branch.SegmentUserTurn
	}
	return t.UserTurnIndex
}

// chatTurn is a message of the conversation; rewind is nil for one the
// session cannot be rewound from.
func chatTurn(m *model, id string, info *protocol.SessionInfo, msg *protocol.ChatMessage, rewind *turnRewind) ggui.Widget {
	if msg.GetRole() == "handoff" {
		return handoffDivider(msg)
	}
	if msg.GetRole() == "user" {
		if marks := chatMarks(msg.GetText()); marks != nil {
			return markedTurn(m, id, info, msg, marks)
		}
		host := sessionPageHostFor(m, id, info, "conversation.md")
		bubble := widget.Box(userPromptText(host, msg.GetText())).
			Fill(skin.Surface2).Radius(12).Pad(10, 14).MaxWidth(680)
		actions := copyButton(m, msg.GetText())
		if rewind != nil {
			at := *rewind
			canRewind := ggui.Derived(func() bool {
				liveInfo, ok := sessionIn(m.Sessions.Get(), id)
				if !ok {
					return false
				}
				nodes := m.Nodes.Get()
				code, _ := m.codeRewindIn(nodes, liveInfo)
				return canRewindTurnAt(m.Conn.Get(), nodes, liveInfo, msg, at.UserTurnIndex, at.FullHistory, code)
			})
			canBranch := ggui.Derived(func() bool {
				liveInfo, ok := sessionIn(m.Sessions.Get(), id)
				if !ok {
					return false
				}
				return canBranchTurnAt(m.Conn.Get(), m.Nodes.Get(), liveInfo, msg, at.branchUserTurnIndex())
			})
			actions = widget.Row(
				ggui.If(canBranch, func() ggui.Widget {
					return branchButton(m, id, msg, at)
				}),
				ggui.If(canRewind, func() ggui.Widget {
					return rewindButton(m, id, msg, at)
				}),
				actions,
			).Gap(2).Align(widget.AlignCenter)
		}
		var turn ggui.Widget = widget.Row(widget.Spacer(), &withCopy{content: bubble, button: actions}).Stretch()
		// The images it holds, and those it names by their paths, over it.
		named := imageRefs(msg.GetText(), info.GetProject())
		if len(msg.GetImages())+len(named) > 0 {
			thumbs := widget.Row(widget.Spacer(), widget.Box(chatImages(m, info.GetNodeId(), msg.GetImages(), named)).MaxWidth(680)).Stretch()
			if strings.TrimSpace(msg.GetText()) == "" {
				return thumbs
			}
			turn = widget.Column(thumbs, turn).Gap(6).Stretch()
		}
		return turn
	}
	host := sessionPageHostFor(m, id, info, "conversation.md")
	return &withCopy{content: mdview.Column(host, msg.GetText()), button: copyButton(m, msg.GetText())}
}

type promptSegment struct {
	text string
	link bool
}

var promptURLRe = regexp.MustCompile(`(?i)(?:https?://|file://|mailto:)[^\s<>"` + "`" + `]+`)

// trimPromptURL removes trailing sentence punctuation from a matched URL while
// preserving balanced parentheses (for example Wikipedia links).
func trimPromptURL(raw string) string {
	for len(raw) > 0 {
		switch raw[len(raw)-1] {
		case '.', ',', ';', ':', '!', '?', '>', ']':
			raw = raw[:len(raw)-1]
		case ')':
			if strings.Count(raw, ")") > strings.Count(raw, "(") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		default:
			return raw
		}
	}
	return raw
}

func isValidPromptURL(u string) bool {
	lower := strings.ToLower(u)
	switch {
	case strings.HasPrefix(lower, "mailto:"):
		addr := u[len("mailto:"):]
		if i := strings.IndexByte(addr, '?'); i >= 0 {
			addr = addr[:i]
		}
		at := strings.IndexByte(addr, '@')
		return at > 0 && at < len(addr)-1
	case strings.HasPrefix(lower, "file://"):
		return len(u) > len("file://")
	case strings.HasPrefix(lower, "https://"):
		return len(u) > len("https://")
	case strings.HasPrefix(lower, "http://"):
		return len(u) > len("http://")
	default:
		return false
	}
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// extractPromptSegments splits text into plain and URL segments, preserving
// the exact input bytes when concatenated. Returns nil when text has no links.
func extractPromptSegments(text string) []promptSegment {
	matches := promptURLRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var segs []promptSegment
	pos := 0
	found := false
	for _, m := range matches {
		start, end := m[0], m[1]
		if start > 0 && isASCIIAlnum(text[start-1]) {
			continue
		}
		trimmed := trimPromptURL(text[start:end])
		if !isValidPromptURL(trimmed) {
			continue
		}
		found = true
		if start > pos {
			segs = append(segs, promptSegment{text: text[pos:start]})
		}
		segs = append(segs, promptSegment{text: trimmed, link: true})
		pos = start + len(trimmed)
	}
	if !found {
		return nil
	}
	if pos < len(text) {
		segs = append(segs, promptSegment{text: text[pos:]})
	}
	return segs
}

// userPromptText renders a user chat bubble's text, turning unambiguous URLs
// into clickable links with right-click context menus while keeping plain text
// zero-overhead.
func userPromptText(host pageHost, text string) ggui.Widget {
	segs := extractPromptSegments(text)
	if len(segs) == 0 {
		return widget.Text(text).Size(14).Selectable()
	}
	spans := make([]widget.TextSpan, 0, len(segs))
	for _, seg := range segs {
		if !seg.link {
			spans = append(spans, widget.Span(seg.text))
			continue
		}
		u := seg.text
		spans = append(spans, widget.Span(u).Color(skin.AccentBright).Underline().OnTap(func() {
			if ggui.CurrentMods().Cmd() {
				host.OpenExternal(u)
				return
			}
			host.Open(u)
		}).Name(u))
	}
	rt := widget.RichText(spans...).Size(14).LineHeight(1.4).Selectable()
	return mdview.WithLinkMenu(rt, host)
}

func rewindButton(m *model, id string, msg *protocol.ChatMessage, at turnRewind) ggui.Widget {
	glyph := icon("undo-2").Size(13).Color(skin.Muted)
	return ui.Tooltip(ui.ButtonWith(glyph, func() {
		info, ok := m.session(id)
		if !ok {
			return
		}
		m.askRewindSession(id, info, msg, at)
	}).Ghost().Pad(3).Radius(5).Name(T("Rewind from here")), T("Rewind from here"))
}

// askRewindSession opens the rewind dialog for a user message, which can
// rewind the conversation only as far as at says it is known.
func (m *model) askRewindSession(id string, info *protocol.SessionInfo, msg *protocol.ChatMessage, at turnRewind) {
	canConv := canRewindConversationAt(ggui.Peek(m.Conn), ggui.Peek(m.Nodes), info, msg, at.UserTurnIndex, at.FullHistory)
	m.openRewindDialogAt(id, info, msg, at, canConv)
}

func (m *model) rewindSession(id string, info *protocol.SessionInfo, messageID string, userTurnIndex int, promptText string) {
	m.rewindSessionThen(id, info, messageID, userTurnIndex, promptText, nil, nil)
}

func (m *model) rewindSessionThen(id string, info *protocol.SessionInfo, messageID string, userTurnIndex int, promptText string, after, onErr func()) {
	req := &protocol.RewindSession{
		NodeId:        m.remoteID(info.GetNodeId()),
		SessionId:     id,
		MessageId:     messageID,
		UserTurnIndex: int32(userTurnIndex),
	}
	if nodeSupportsRevision(ggui.Peek(m.Conn), ggui.Peek(m.Nodes), info.GetNodeId(), protocol.RevisionProviderParity) {
		req.ExpectedConversationId = info.GetConversationId()
	}
	fetch(m, 35*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.RewindSession(ctx, req)
	}, func(newInfo *protocol.SessionInfo, err error) {
		if err != nil {
			if onErr != nil {
				onErr()
			}
			m.toaster.Push(ui.Toast(T("Could not rewind conversation"), nodeErr(err)).Destructive())
			return
		}
		if after != nil {
			after()
		}
		m.openRewoundSession(newInfo, promptText)
	})
}

func (m *model) forkConversationTip(id string) {
	info, ok := m.session(id)
	if !ok || !m.canForkConversationTip(id) {
		return
	}
	req := &protocol.RewindSession{
		NodeId:                 m.remoteID(info.GetNodeId()),
		SessionId:              id,
		ForkTip:                true,
		ExpectedConversationId: info.GetConversationId(),
	}
	fetch(m, 35*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.RewindSession(ctx, req)
	}, func(newInfo *protocol.SessionInfo, err error) {
		if err != nil {
			m.toaster.Push(ui.Toast(T("Could not fork conversation"), nodeErr(err)).Destructive())
			return
		}
		m.openRewoundSession(newInfo, "")
	})
}

func (m *model) openRewoundSession(newInfo *protocol.SessionInfo, promptText string) {
	newID := newInfo.GetId()
	if newID == "" {
		return
	}
	m.noteRepoHooks(newInfo)
	m.noteOpenedSession(newInfo)
	if _, exists := m.session(newID); !exists {
		sessions := slices.Clone(ggui.Peek(m.Sessions))
		m.Sessions.Set(append(sessions, newInfo))
	}
	m.setChatMode(newID, true)
	if strings.TrimSpace(promptText) != "" {
		m.chatState(newID).draft.Set(promptText)
	}
	m.selectSession(newID)
}

// withCopy is a message with its copy button over its bottom-right
// corner, inside it and taking no room of its own, while the pointer is
// over the message. Where the pointer is decides it, not hover: selectable
// text over the message takes the hover for itself.
// copyInset is how far the copy button sits in from the message's edges.
const copyInset = 4

type withCopy struct {
	content, button ggui.Widget
	buttonSize      ggui.Size
}

func (w *withCopy) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	size := w.content.Layout(cs, env)
	w.buttonSize = w.button.Layout(ggui.Loose(ggui.Sz(size.W, ggui.Unbounded)), env)
	return size
}

func (w *withCopy) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(w.content, r)
	at := ggui.Rct(ggui.Pt(r.Origin.X+r.Size.W-w.buttonSize.W-copyInset, r.Origin.Y+r.Size.H-w.buttonSize.H-copyInset), w.buttonSize)
	if p, ok := dst.Pointer(); ok && r.Contains(p) {
		dst.Paint(w.button, at)
	}
}

// copyButton copies a message as the agent wrote it, Markdown and all, and
// shows a check for a moment after.
func copyButton(m *model, text string) ggui.Widget {
	copied := ggui.State(false)
	return ggui.View(copied, func(done bool) ggui.Widget {
		glyph := icon(pick(done, "check", "copy")).Size(13).Color(skin.Muted)
		return ui.Tooltip(ui.ButtonWith(glyph, func() {
			ggui.CurrentClipboard().Write(text)
			copied.Set(true)
			time.AfterFunc(1500*time.Millisecond, func() { m.post(func() { copied.Set(false) }) })
		}).Ghost().Pad(3).Radius(5).Name(T("Copy")), T("Copy"))
	})
}

// toolRow is one tool call: a glyph, its name and argument summary, and a
// fold with the arguments and what it printed. A call at work turns a
// spinner in place of its glyph; one that started a subagent says under
// it how far the agent has got.
func toolRow(m *model, id string, state *chatState, msg *protocol.ChatMessage, agent *protocol.SubAgent) ggui.Widget {
	name, detail := toolDisplay(msg)
	failed := msg.GetError()
	open := state.toolOpen(chatMessageKey(msg), failed)
	var glyph ggui.Widget = icon(toolRowGlyph(msg)).Size(14).Color(pick(failed, skin.DotDown, skin.Muted))
	if msg.GetPending() || agent.GetRunning() {
		still := glyph
		glyph = ggui.Reactive(func() ggui.Widget {
			if toolLive(m, id, msg, agent) {
				return ui.Spinner().Size(14)
			}
			return still
		})
	}
	label := name
	if detail != "" {
		label += "  " + detail
	}
	header := foldHeader(open, glyph, widget.Text(name).Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap(), detail, label)
	rows := []ggui.Widget{header}
	if agent != nil {
		rows = append(rows, widget.Padding(agentLink(m, id, agent, agentProgress(agent)), 0, 6, 2, 28))
	}
	rows = append(rows, reveal(open, func() ggui.Widget { return toolBodyFor(m, id, msg) }))
	return widget.Column(rows...).Gap(2).Stretch()
}

// toolLive reports whether a call is at work: a subagent it started still
// running, or no answer yet while its session's agent works. A call left
// unanswered by an agent stopped under it is not.
func toolLive(m *model, id string, msg *protocol.ChatMessage, agent *protocol.SubAgent) bool {
	s, ok := sessionIn(m.Sessions.Get(), id)
	switch {
	case !ok || s.GetState() != protocol.StateRunning:
		return false
	case agent.GetRunning():
		return true
	case !msg.GetPending():
		return false
	}
	switch s.GetStatus() {
	case protocol.AgentIdle, protocol.AgentDone, protocol.AgentError:
		return false
	}
	return true
}

func agentsByCall(agents []*protocol.SubAgent) map[string]*protocol.SubAgent {
	out := make(map[string]*protocol.SubAgent, len(agents))
	for _, a := range agents {
		if a.GetCallId() != "" {
			out[a.GetCallId()] = a
		}
	}
	return out
}

// agentProgress is how far a subagent has got: its sort, the calls it has
// made and its latest.
func agentProgress(a *protocol.SubAgent) ggui.Widget {
	var parts []string
	if a.GetKind() != "" {
		parts = append(parts, a.GetKind())
	}
	parts = append(parts, Tf("%d tool calls", a.GetToolCalls()))
	line := []ggui.Widget{muted(widget.Text(strings.Join(parts, " · ")).Size(11.5).NoWrap())}
	if a.GetTool() != "" {
		line = append(line,
			icon(toolGlyph(a.GetToolKind())).Size(12).Color(skin.ExtraMuted),
			widget.Expanded(widget.Text(strings.TrimSpace(a.GetTool()+"  "+a.GetDetail())).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()))
	}
	return widget.Row(line...).Gap(6).Align(widget.AlignCenter)
}

// compactingRow says, over the composer, that session id's agent is
// compacting its conversation, while it does.
func compactingRow(m *model, id string) ggui.Widget {
	compacting := ggui.Derived(func() bool {
		s, ok := sessionIn(m.Sessions.Get(), id)
		return ok && s.GetState() == protocol.StateRunning && s.GetStatus() == protocol.AgentCompacting
	})
	return reveal(compacting, func() ggui.Widget {
		return &lane{child: widget.Box(widget.Row(
			ui.Spinner().Size(13),
			muted(widget.Text(T("Compacting conversation…")).Size(12.5).NoWrap()),
		).Gap(8).Align(widget.AlignCenter)).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(8, 12)}
	})
}

// runningAgents lists, over the composer, the subagents of session id
// still at work: what each was asked, how many calls it has made, its
// latest, and how long it has run. Nothing shows while none runs, nor once
// the session has ended.
func runningAgents(m *model, id string, state *chatState) ggui.Widget {
	running := ggui.Derived(func() []*protocol.SubAgent {
		if s, ok := sessionIn(m.Sessions.Get(), id); !ok || s.GetState() != protocol.StateRunning {
			return nil
		}
		var out []*protocol.SubAgent
		for _, a := range state.result.Get().Chat.GetAgents() {
			if a.GetRunning() {
				out = append(out, a)
			}
		}
		return out
	}).WithEqual(func(a, b []*protocol.SubAgent) bool { return slices.EqualFunc(a, b, protocol.Same[*protocol.SubAgent]) })
	return ggui.View(running, func(agents []*protocol.SubAgent) ggui.Widget {
		if len(agents) == 0 {
			return widget.Box()
		}
		rows := make([]ggui.Widget, len(agents))
		for i, a := range agents {
			title := cmp.Or(a.GetDescription(), a.GetKind(), T("Subagent"))
			rows[i] = agentLink(m, id, a, widget.Row(
				ui.Spinner().Size(13),
				widget.Text(title).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
				widget.Expanded(agentProgress(a)),
				ggui.View(m.Minute, func(now time.Time) ggui.Widget {
					if a.GetStarted() == 0 {
						return widget.Box()
					}
					return muted(widget.Text(untilText(now.Sub(time.Unix(a.GetStarted(), 0)))).Size(11.5).NoWrap())
				}),
			).Gap(8).Align(widget.AlignCenter))
		}
		return &lane{child: widget.Box(widget.Column(rows...).Gap(6).Stretch()).
			Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(8, 12)}
	})
}

// toolFrame is the frame of a tool's code, output or command.
func toolFrame(w ggui.Widget) *widget.BoxWidget {
	return widget.Box(w).Fill(skin.Surface0).Border(1, skin.Border).Radius(6)
}

func toolLabel(s string) ggui.Widget { return widget.Text(s).Size(11).Color(skin.ExtraMuted) }

func toolBlock(text string, failed bool) ggui.Widget {
	t := widget.Text(strings.TrimRight(text, "\n")).Font(ggui.DefaultMonoFont()).Size(12).
		LineHeight(1.4).Selectable()
	if failed {
		t = t.Color(skin.DotDown)
	}
	return toolFrame(t).Pad(8, 10)
}

// toolParts reads a tool message: a call with its result, or output whose
// call is not in the window.
func toolParts(msg *protocol.ChatMessage) (name, detail, args, result string, failed bool) {
	if msg.GetOutput() {
		return cmp.Or(msg.GetTool(), T("Output")), cmp.Or(msg.GetDetail(), agent.OneLine(msg.GetText(), 120)), "", msg.GetText(), msg.GetError()
	}
	return cmp.Or(msg.GetTool(), T("Tool")), msg.GetDetail(), msg.GetText(), msg.GetResult(), msg.GetError()
}

// chatMessageKey keeps a tool row's fold across refreshes: the log's own ID,
// or a hash of a message without one.
func chatMessageKey(msg *protocol.ChatMessage) string {
	if msg.GetId() != "" {
		return msg.GetId()
	}
	h := fnv.New64a()
	for _, s := range []string{msg.GetRole(), msg.GetTool(), msg.GetText()} {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

// How a session's tab opens, as the settings say.
const (
	openTerminal = "terminal"
	openChat     = "chat"
)

package gui

import (
	"cmp"
	"context"
	"encoding/json"
	"hash/fnv"
	"image/color"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/shaderfx"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/termview"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/guiprefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Only lanes inside a chat follow the preference. Read it during layout
// so a width change keeps the live feed, selection and composer mounted.
var chatWidthKey = ggui.NewEnvKey[ggui.Readable[int]]("chat maximum width")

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
	if chat == nil || chat.GetPartial() {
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
	// archived is whether the chat was put in the archive and has not had a
	// tab since it left it: until then the files attached stay without one.
	archived bool
	// marks are what is drawn on the images attached, and sendingMarks is
	// set while the copies of those being sent are made, or its files are
	// put where a cloud session can read them.
	marks        imageMarks
	sendingMarks bool
	// dropOver is whether files are held over the chat, to be attached.
	dropOver *ggui.StateValue[bool]
	activity *ggui.StateValue[string]          // temporary display level for this conversation
	tools    *ggui.StateValue[map[string]bool] // open tool rows, by message key
	loading  bool
	// whole asks the next read for the whole chat, a patch having missed
	// what was on show.
	whole bool
	// older are the messages read from before the latest, for a reader who
	// scrolled back; paging while a read of them is out. olderGen advances
	// whenever older is cleared so stale in-flight reads cannot repopulate it.
	// followers counts mounted views following this conversation.
	older         *ggui.StateValue[chatPages]
	olderGen      uint64
	paging        bool
	followers     int
	inactiveSince time.Time
	lastUsed      uint64
	// seek is a message found by the sidebar's search, to go to.
	seek *ggui.StateValue[chatSeek]
	// sent is what the composer sent, oldest first, for ↑ and ↓ to bring
	// back; recall is the one shown, len(sent) for none.
	sent   []string
	recall int
	// sends counts the messages the composer sent, for the feed to go to
	// the latest at each.
	sends *ggui.StateValue[int]
	// menu lists the slash commands a draft begins.
	menu *commandMenu

	modelPicker *modelPickerState
	effortOpen  *ggui.StateValue[bool]
	orchOpen    *ggui.StateValue[bool]
	skillPicker *modelPickerState
	ompPanel    *ggui.StateValue[string]
	// sonarOpen shows the session's Sonar; sonarCount is how many
	// processes its team runs, by session, as last counted.
	sonarOpen   *ggui.StateValue[bool]
	sonarCount  *ggui.StateValue[map[string]int]
	sonar       *sonarState
	ompSteering *ggui.StateValue[bool]
	media       ompRPCMediaState
	// metaPrompts are the meta prompts a draft that begins with two slashes calls.
	metaPrompts *metaPromptMenu
	// agent is the subagent whose conversation the pane shows in place of
	// the session's, "" for none, and sub the read of the one shown last.
	agent *ggui.StateValue[string]
	sub   *chatState
	subID string
	// pending are the messages sent and not yet in the log, and sentSeen the
	// log's latest window as of the last of them sent or settled, which
	// what the log gained since is told from (settlePending).
	pending  *ggui.StateValue[[]pendingMessage]
	sentSeen *sentWindow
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
	// thread is the thread of an agent the session spawned, shown at the
	// chat's side in place of its side chat.
	thread peerThread
	// browser is the live in-chat browser panel docked inside this agent's UI.
	browser *sessionBrowserState
	// afterRead runs once a read lands that went out after it was asked
	// for; reread asks for one more read, the one out having gone first.
	afterRead []func()
	reread    bool
	// failed counts the reads that failed since the last that did not, and
	// retryAt is when the next is due (pollChat).
	failed  int
	retryAt time.Time
	// host is what the chat keeps of its session's host, while it shows
	// (followHost).
	host hostShare
}

func (m *model) chatState(id string) *chatState { return m.sessions.ensureChat(id) }

func newChatState() *chatState {
	return &chatState{
		result:              ggui.State(chatResult{}).WithEqual(deepEqual),
		older:               ggui.State(chatPages{}).WithEqual(deepEqual),
		seek:                ggui.State(chatSeek{}),
		sends:               ggui.State(0),
		draft:               ggui.State(""),
		attached:            ggui.State[[]string](nil).WithEqual(slices.Equal[[]string]),
		dropOver:            ggui.State(false),
		activity:            ggui.State(""),
		tools:               ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		menu:                newCommandMenu(),
		modelPicker:         newModelPickerState(),
		effortOpen:          ggui.State(false),
		orchOpen:            ggui.State(false),
		skillPicker:         newModelPickerState(),
		ompPanel:            ggui.State(""),
		sonarOpen:           ggui.State(false),
		sonarCount:          ggui.State[map[string]int](nil),
		sonar:               newSonarState(),
		ompSteering:         ggui.State(false),
		metaPrompts:         newMetaPromptMenu(),
		agent:               ggui.State(""),
		live:                ggui.State[[]*protocol.LiveBlock](nil).WithEqual(deepEqual),
		suggestion:          ggui.State(""),
		dismissedSuggestion: ggui.State(""),
		ghostCaret:          ggui.State(true),
		side:                newSideQuestionState(),
		thread:              newPeerThread(),
		browser:             newSessionBrowserState(),
		host:                hostShare{others: ggui.State[[]*protocol.HostClient](nil).WithEqual(deepEqual), note: ggui.State("")},
		pending: ggui.State[[]pendingMessage](nil).WithEqual(func(a, b []pendingMessage) bool {
			return slices.Equal(a, b)
		}),
	}
}

// toolOpen follows one tool row's fold, defaulting to open for a failed
// tool so the error is in sight.
func (s *chatState) toolOpen(key string, openByDefault bool) ggui.Binding[bool] {
	return ggui.Bind(func(read ggui.Read) bool {
		if open, ok := read.Get(s.tools)[key]; ok {
			return open
		}
		return openByDefault
	}, func(turn ggui.UI, open bool) {
		turn.Update(s.tools, func(v map[string]bool) map[string]bool {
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
	m.sessions.setChatMode(id, chat)
}

func (m *model) toggleChat() { m.toggleChatOf(m.layout.peekActiveTab()) }

// toggleChatOf switches session id between its terminal and its chat.
func (m *model) toggleChatOf(id string) {
	if !m.canSwitchSessionView(id) {
		return
	}
	m.setChatMode(id, !signal.Untrack(func() bool { return m.chatOn(id) }))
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
	s, ok := sessionIn(m.sessions.list(), id)
	if ok {
		if !sessionChatCapable(m.sessions.nodes(), s) {
			return false
		}
		if sessionChatOnly(s) {
			return true
		}
		if asksInTerminal(s) {
			return false
		}
	}
	if chat, ok := m.sessions.chatMode(id); ok {
		return chat
	}
	return isSessionTab(id) && signal.Get(m.openChat)
}

// asksInTerminal reports whether a cloud session, before it starts, waits for
// an answer the chat can't give: whether to trust the folder or upload the
// repository. The terminal shows until it has one.
func asksInTerminal(s *protocol.SessionInfo) bool {
	p := s.GetProgramStatus()
	return isCloudTarget(s.GetAgent()) && p.GetState() == osc7501.StateBlocked && p.GetKind() == osc7501.KindPermission
}

func (m *model) loadChat(id string, state *chatState) {
	if !m.sessions.isCurrentChat(id, state) {
		return
	}
	m.readChat(id, "", state, func() bool { return m.sessions.isCurrentChat(id, state) })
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
	shown := signal.Peek(state.result)
	req := &protocol.ReadChat{NodeId: m.remoteID(info.GetNodeId()), SessionId: id, Agent: agent, Seen: shown.Chat.GetDigest(), Patch: true}
	if state.whole {
		req.Seen, state.whole = 0, false
	}
	// Of another node's conversation not seen yet, the last few messages
	// show while the rest is on its way.
	req.Glance = shown.Chat == nil && req.GetNodeId() != ""
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Chat, error) {
		return readChat(ctx, c, req)
	}, func(chat *protocol.Chat, err error) {
		if !current() {
			return
		}
		state.loading = false
		state.readEnded(err, time.Now())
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
				signal.Set(state.result, chatResult{Chat: shown.Chat, Loaded: true})
			}
			settlePending(state) // one that waited too long goes
			m.joinOlder(id, state)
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
			// What was read stays on show under why no more is: the read
			// is asked again by itself (pollChat).
			next.Chat = signal.Peek(state.result).Chat
			next.Err = nodeErr(err)
		}
		signal.Set(state.result, next)
		if err == nil && agent == "" && chat.GetUsage() != nil {
			// The session's usage, as Account usage adds it up, is as
			// fresh as its chat: one place, which its Refresh reads too.
			signal.Set(m.usageState(id).usage, chat.GetUsage())
		}
		settlePending(state)
		if err == nil {
			state.reread = state.reread || chat.GetPartial()
			m.joinOlder(id, state)
		}
	})
}

// joinOlder reads what came between the older pages and the latest, which
// may move on past them while either is read, so that they meet: after
// each read of either that lands, and of a chat unchanged since, for a
// read of the older that failed or was out meanwhile.
func (m *model) joinOlder(id string, state *chatState) {
	chat := signal.Peek(state.result).Chat
	start := chat.GetStart()
	if older := signal.Peek(state.older); older.End > 0 && start > older.End && !chat.GetPartial() {
		m.readOlder(id, state, transcript.Span{After: older.End, Before: start})
	}
}

// patched is chat, a reply that may patch shown, made whole: the messages
// it keeps of shown's are shown's own, so their rows are not built again.
// It is false for a patch of another chat than shown.
func patched(shown, chat *protocol.Chat) (*protocol.Chat, bool) {
	if chat.GetBase() == 0 {
		return chat, true
	}
	old := shown.GetMessages()
	drop, keep, lead := int(chat.GetDrop()), int(chat.GetKeep()), int(chat.GetLead())
	if chat.GetBase() != shown.GetDigest() || drop < 0 || keep < 0 || drop+keep > len(old) || lead < 0 || lead > len(chat.GetMessages()) {
		return nil, false
	}
	chat.Messages = slices.Concat(chat.GetMessages()[:lead], old[drop:drop+keep], chat.GetMessages()[lead:])
	chat.Base, chat.Drop, chat.Keep, chat.Lead = 0, 0, 0, 0
	return chat, true
}

// loadOlder reads the page before what is loaded, for a reader near the
// top, keeping what is in view in place.
func (m *model) loadOlder(id string, state *chatState) {
	chat := signal.Peek(state.result).Chat
	before := chat.GetStart()
	if older := signal.Peek(state.older); older.End > 0 {
		before = older.Start
	}
	if before <= 0 || state.paging || chat.GetPartial() {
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
	gen := state.olderGen
	req := &protocol.ReadChat{NodeId: m.remoteID(info.GetNodeId()), SessionId: id, Before: span.Before, After: span.After}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Chat, error) {
		return readChat(ctx, c, req)
	}, func(chat *protocol.Chat, err error) {
		if !m.sessions.isCurrentChat(id, state) {
			return
		}
		state.paging = false
		if gen != state.olderGen {
			return
		}
		if err != nil {
			return
		}
		older := signal.Peek(state.older)
		switch {
		case span.After == 0: // a page before the rest
			if older.End == 0 {
				older.End = span.Before
			}
			older.Messages, older.Start = joinChat(chat.GetMessages(), older.Messages), chat.GetStart()
			older.Truncated = older.Truncated || chat.GetTruncated()
			signal.Set(state.older, older)
		case chat.GetStart() == span.After: // the gap, whole
			older.Messages, older.End = joinChat(older.Messages, chat.GetMessages()), span.Before
			older.Truncated = older.Truncated || chat.GetTruncated()
			signal.Set(state.older, older)
		default: // more came between than one read holds: start over
			clearOlderPages(state)
		}
		m.joinOlder(id, state)
	})
}

// clearOlderPages drops cached scrollback history and invalidates any
// in-flight readOlder request.
func clearOlderPages(state *chatState) {
	state.olderGen++
	if cur := signal.Peek(state.older); cur.End > 0 || len(cur.Messages) > 0 || cur.Truncated {
		signal.Set(state.older, chatPages{})
	}
}

// inactiveChatCacheCap and inactiveChatTTL bound how many unmounted chats
// retain their server-fetched transcript (state.result) in memory. User-owned
// draft text, attachments, tool-fold flags and marks are never evicted here.
const (
	inactiveChatCacheCap = 4
	inactiveChatTTL      = 3 * time.Minute
)

var chatUseClock atomic.Uint64

func chatClockNow() time.Time { return time.Now() }

var chatNow = chatClockNow

func clearChatTranscript(state *chatState) {
	if cur := signal.Peek(state.result); cur.Chat != nil || cur.Loaded || cur.Err != "" {
		signal.Set(state.result, chatResult{})
	}
	if len(signal.Peek(state.live)) > 0 {
		signal.Set(state.live, nil)
	}
	state.sentSeen = nil
	state.failed = 0
	state.retryAt = time.Time{}
	state.inactiveSince = time.Time{}
}

// trimInactiveChat releases scrollback history and idle subagent transcripts
// once no mounted view follows the conversation and no search seek is pending.
func (m *model) trimInactiveChat(id string, state *chatState) {
	if state == nil || state.followers > 0 || !m.sessions.isCurrentChat(id, state) {
		return
	}
	if signal.Peek(state.seek) != (chatSeek{}) {
		return
	}
	clearOlderPages(state)
	if signal.Peek(state.agent) == "" {
		state.sub, state.subID = nil, ""
	}
}

// trimInactiveChats sweeps cached scrollback from conversations with no
// mounted view, and evicts stale/excess server transcripts (state.result)
// beyond inactiveChatCacheCap or inactiveChatTTL while keeping user drafts.
func (m *model) trimInactiveChats() {
	now := chatNow()
	type warmEntry struct {
		state *chatState
		used  uint64
	}
	var warm []warmEntry
	for id, state := range m.sessions.chats {
		m.trimInactiveChat(id, state)
		if state == nil || state.followers > 0 || state.loading || !m.sessions.isCurrentChat(id, state) {
			continue
		}
		if signal.Peek(state.seek) != (chatSeek{}) || len(signal.Peek(state.pending)) > 0 {
			continue
		}
		if signal.Peek(state.result).Chat == nil {
			continue
		}
		if state.inactiveSince.IsZero() {
			state.inactiveSince = now
		}
		if now.Sub(state.inactiveSince) >= inactiveChatTTL {
			clearChatTranscript(state)
			continue
		}
		warm = append(warm, warmEntry{state: state, used: state.lastUsed})
	}
	if len(warm) <= inactiveChatCacheCap {
		return
	}
	slices.SortFunc(warm, func(a, b warmEntry) int { return cmp.Compare(a.used, b.used) })
	for _, w := range warm[:len(warm)-inactiveChatCacheCap] {
		clearChatTranscript(w.state)
	}
}

// toLatest goes back to the latest messages alone, at the bottom.
func (m *model) toLatest(state *chatState, scroll *widget.ScrollController) {
	scroll.ScrollTo(scroll.MaxOffset())
	clearOlderPages(state)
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
			call.Result, call.Error, call.ExitCode, call.Pending = msg.GetText(), msg.GetError(), msg.ExitCode, false
			if call.GetAt() > 0 && msg.GetAt() >= call.GetAt() {
				call.Took = msg.GetAt() - call.GetAt()
			}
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
	return ok && sessionChatCapable(m.sessions.peekNodes(), s)
}

func (m *model) canSwitchSessionView(id string) bool {
	s, ok := m.session(id)
	if !ok {
		return false
	}
	if sessionChatOnly(s) {
		return false
	}
	return sessionChatCapable(m.sessions.peekNodes(), s)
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
// The switch between them is in the pane's tab bar; see viewSwitch. focus
// says whether the terminal takes the keyboard as it comes up.
func sessionView(m *model, id string, group int, focus func() bool) ggui.Widget {
	isChat := ggui.Derived(func(read ggui.Read) bool { return m.chatOn(id) })
	state := m.chatState(id)
	cursor := shaderfx.NewCursorTracker()
	content := ggui.Remount(isChat, func(build ggui.Build, chat bool) ggui.Widget {
		if chat {
			cursor.Update(shaderfx.CursorInfo{}, time.Time{})
			return chatView(m, id, group)
		}
		term := newTerminalView(m.sessions.connOf(id), m.termStyle, focus()).
			OnDrop(func(paths []string, typed func([]string)) { m.handOver(id, paths, typed) }).
			OnPasteImage(func(png []byte, typed func([]string)) { m.pasteImage(id, png, typed) }).
			OnRiskyPaste(m.confirmPaste).
			OnOtherSubmit(func() []byte { return m.otherSubmitKeys(id) }).
			OnLink(func(target, cwd string) { m.followLink(id, target, cwd) }).
			OnCursor(func(cs termview.CursorState) {
				cursor.Update(shaderfx.CursorInfo{
					Visible:  cs.Visible,
					Focused:  cs.Focused,
					Rect:     cs.Rect,
					CellSize: cs.CellSize,
					Color:    cs.Color,
				}, ggui.FrameTime())
			})
		// The session may be shown elsewhere too, in another pane or window:
		// once this view goes, that one takes the terminal's size.
		build.OnCleanup(term.Release)
		body := widget.DropZone(panePrimaryFocus(m, surface.Widget(term)), func(d widget.Dropped[pathDrag]) { term.SetDropOver(false); term.TypePaths([]string{d.Value.Path}) }).OnHover(term.SetDropOver)
		return widget.Column(exitedBar(m, id), authErrorBar(m, id), approvalBar(m, id), widget.Expanded(widget.Stack(body, usageOverlay(m, id, nil, terminalTopRightChips(m, id, group, state)), findBar(m, id, terminalFinder(m.sessions.connOf(id)))).Expand())).Stretch()
	})
	// The image is softened under the terminal alone: chat keeps it sharp.
	blur := ggui.Map(m.Prefs, func(p prefs) bool { return p.TerminalBackgroundBlur })
	soft := ggui.Derived(func(read ggui.Read) bool { return read.Get(blur) && !read.Get(isChat) })
	surfaceCfg := ggui.Derived(func(read ggui.Read) guiprefs.SurfaceShaders {
		sh := read.Get(m.Prefs).Shaders
		if read.Get(isChat) {
			return sh.Chat
		}
		return sh.Terminal
	})
	mainPane := m.withSurfaceShaders(surfaceCfg, cursor, backdropped(m, sessionBackdrop, content, soft))
	// Mount the inline session browser beside the Terminal/Chat switcher so
	// switching between Terminal and Chat keeps the live WebView mounted and
	// preserves its size without distortion from terminal shaders.
	return widget.Row(
		widget.Expanded(mainPane),
		sessionBrowserPanel(m, id, state),
	).Stretch()
}

// viewSwitch switches a session between its terminal and its chat: a
// pill whose track holds the two glyphs, a light thumb sliding behind the
// one in view. A click anywhere on it switches to the other, which is what
// it is named for. A plain shell has no conversation, so it has none.
func viewSwitch(m *model, id string, group int) ggui.Widget {
	// Read once, so the switch follows the one bool, not what decides it.
	on := ggui.Derived(func(read ggui.Read) bool { return m.chatOn(id) })
	mode := signal.Bind(signal.Getter(on), func(chat bool) { m.focusGroup(group); m.setChatMode(id, chat) })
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
			if signal.Get(mode) == on {
				c = thumbInk{}
			}
			return icon(glyph).Size(14).Color(c)
		})
		return widget.Box(widget.Center(g)).Size(viewSideWidth+viewToggleInset, viewTrackHeight)
	}
	toggle := &viewToggle{right: mode, child: widget.Row(side(left, false), side(right, true))}
	button := ui.ButtonWith(surface.Widget(toggle), func(turn ggui.UI) { turn.Set(mode, !turn.Peek(mode)) }).Variant(viewSideButton).Pad(0).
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
	shown := ggui.Derived(func(read ggui.Read) bool {
		s, ok := sessionIn(m.sessions.list(), id)
		if !ok {
			return false
		}
		return canForkConversationTipAt(m.sessions.conn(), m.sessions.nodes(), s)
	})
	return ggui.If(shown, func() ggui.Widget {
		btn := ui.ButtonWith(icon("git-branch").Size(14).Color(skin.Muted), func(ggui.UI) {
			m.forkConversationTip(id)
		}).Ghost().Pad(4).Radius(viewChipHeight / 2).Name(T("Fork conversation"))
		return raisedChip(ui.Tooltip(btn, T("Fork conversation"))).Radius(viewChipHeight / 2).Pad(viewChipPad)
	})
}

func chatTopRightChips(m *model, id string, group int) ggui.Widget {
	state := m.chatState(id)
	chips := []ggui.Widget{browserChip(m, id, state), activityMenu(m, state), forkTipChip(m, id)}
	if view := viewChip(m, id, group); view != nil {
		chips = append(chips, view)
	}
	return widget.Row(chips...).Gap(6).Align(widget.AlignCenter)
}

func terminalTopRightChips(m *model, id string, group int, state *chatState) ggui.Widget {
	chips := []ggui.Widget{browserChip(m, id, state)}
	if view := viewChip(m, id, group); view != nil {
		chips = append(chips, view)
	}
	return widget.Row(chips...).Gap(6).Align(widget.AlignCenter)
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

// Keep the selected side light with a dark glyph in both themes.
func viewThumbColors(theme uitheme.Theme) (fill, ink color.Color) {
	if pal, ok := theme.Get(skin.Key); ok && pal.Dark {
		return pal.Fg, pal.Surface0
	}
	return theme.Bg, theme.Fg
}

type thumbInk struct{}

func (thumbInk) RGBA() (uint32, uint32, uint32, uint32) { return skin.Fg.RGBA() }
func (thumbInk) Resolve(env ggui.Env) color.Color {
	_, ink := viewThumbColors(uitheme.Of(env))
	return ink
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
	v.thumb, _ = viewThumbColors(theme)
	v.motion = env.Motion(theme.MotionFast)
	return ggui.MeasureWidget(v.child, c, env)
}

func (v *viewToggle) Paint(dst *ggui.Canvas, r ggui.Rect) {
	right := signal.Peek(v.right)
	k := dst.Ease(ggui.Anchor{Rect: r}, viewThumbSlot, pick(right, 1.0, 0.0), v.motion)
	dst.FillRoundRect(r, r.Size.H/2, v.track)
	thumb := ggui.Rct(r.Origin.Add(ggui.Pt(viewToggleInset+k*viewSideWidth, viewToggleInset)), ggui.Sz(viewSideWidth, viewSideHeight))
	dst.FillRoundRect(thumb, thumb.Size.H/2, v.thumb)
	dst.StrokeRoundRect(thumb, thumb.Size.H/2, 1, v.border)
	dst.Paint(v.child, r)
}

// chatPollInterval is how often a conversation on show is read anyway.
const chatPollInterval = 2 * time.Second

// followConversation reads session id's conversation into state, and
// follows it, for as long as the view being built shows.
func followConversation(m *model, id string, state *chatState) {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		state.followers++
		state.inactiveSince = time.Time{}
		state.lastUsed = chatUseClock.Add(1)
		m.loadChat(id, state)
		unfollow := m.followChat(id, "", state, func(then func()) { readThen(state, then, func() { m.loadChat(id, state) }) })
		unhost := m.followHost(id, state)
		// Read every few seconds too, for a node that cannot be followed,
		// and now and then in case a word of it is lost.
		stop := m.every(chatPollInterval, func() {
			if signal.Untrack(func() bool { return m.chatOn(id) }) && pollChat(state) {
				m.loadChat(id, state)
			}
		})
		return func() {
			unfollow()
			unhost()
			stop()
			state.followers--
			if state.followers == 0 {
				state.inactiveSince = chatNow()
				state.lastUsed = chatUseClock.Add(1)
				run := func() { m.trimInactiveChat(id, state) }
				if m.post != nil {
					m.post(run)
				} else if host, ok := ggui.LookupHost(); ok {
					host.Post(run)
				}
			}
		}
	})
}

// conversationTurns are the messages of the conversation state reads, and
// its turns: what is logged, what was sent and is not yet, and the reply
// on its way; with what the agent thinks as it does when thinking.
func conversationTurns(state *chatState, thinking bool) (loaded ggui.Readable[[]*protocol.ChatMessage], turns ggui.Readable[[]chatTurnItem]) {
	loaded = ggui.Derived(func(read ggui.Read) []*protocol.ChatMessage {
		return chatMessages(read.Get(state.result), read.Get(state.older))
	})
	logged := ggui.Derived(func(read ggui.Read) []chatTurnItem {
		v, older := read.Get(state.result), read.Get(state.older)
		fullHistory, outerTruncated := chatHistoryContiguous(v.Chat, older)
		turns := chatTurnsWithSegments(read.Get(loaded), agentsByCall(v.Chat.GetAgents()), fullHistory, outerTruncated, v.Chat.GetConversation())
		return append(joinCommands(turns), pendingTurns(read.Get(state.pending))...)
	}).WithEqual(deepEqual)
	return loaded, withLive(logged, state, thinking)
}

func chatView(m *model, id string, group int) ggui.Widget {
	state := m.chatState(id)
	followConversation(m, id, state)
	scroll := &widget.ScrollController{}
	offset := ggui.State(0.0)
	loaded, raw := conversationTurns(state, false)
	hit := ggui.State(chatMatch{})
	turns := activityFeed(m, state, ggui.Derived(func(read ggui.Read) []chatTurnItem { return revealToolMatch(read.Get(raw), read.Get(hit)) }))
	// What stands over the conversation: why it cannot be read, that it is
	// on its way, or that more of it is further back.
	head := ggui.Reactive(func() ggui.Widget {
		v, older := signal.Get(state.result), signal.Get(state.older)
		start := v.Chat.GetStart()
		if older.End > 0 {
			start = older.Start
		}
		var rows []ggui.Widget
		if v.Err != "" {
			rows = append(rows, widget.Text(Tf("%s Trying again…", v.Err)).Size(13).Color(skin.Muted).Selectable())
		}
		switch {
		case !v.Loaded:
			rows = append(rows, muted(widget.Text(T("Loading conversation…"))))
		case v.Err != "":
		case !v.Chat.GetSupported():
			rows = append(rows, muted(widget.Text(T("This agent keeps no conversation mako can read. Use Terminal for it."))))
		case v.Chat.GetConversation() == "":
			rows = append(rows, muted(widget.Text(T("Waiting for this agent to save its conversation. It will connect automatically."))))
		case len(signal.Get(loaded)) == 0:
			rows = append(rows, muted(widget.Text(T("No messages yet. The conversation updates as the agent saves it."))))
		}
		if start > 0 || v.Chat.GetPartial() {
			// More is further back. A feed too short to scroll reads it at
			// once, once it is laid out and its extent known.
			rows = append(rows, surface.Widget(&onPaint{child: widget.Center(ui.Spinner().Size(14)), fn: func(*ggui.Canvas, ggui.Rect) {
				if scroll.MaxOffset() == 0 {
					m.loadOlder(id, state)
				}
			}}))
		}
		if len(rows) == 0 {
			return widget.EmptyBox()
		}
		return widget.Padding(widget.Column(rows...).Gap(chatGap).Stretch(), 0, 0, chatGap, 0)
	})
	find := &chatFinder{turns: raw, toolHit: hit, scroll: scroll, marks: map[string]rowMark{}}
	seekDest := ggui.State(seekTarget{})
	// The conversation starts below the controls floating over the feed's
	// top. The room is the feed's own, above its head: what scrolls up
	// passes under the controls, and the scroll, its bar and the rail keep
	// the whole height.
	scrolling, feed := chatFeed(m, id, state, turns, widget.Padding(head, sessionControlsBottom, 0, 0, 0), scroll, find)
	scrolling.BindOffset(offset)
	returnToLatest(m, state, scroll)
	seenSends := signal.Peek(state.sends)
	signal.Watch(state.sends, func(n int) {
		if n == seenSends {
			return
		}
		seenSends = n
		find.pending = nil
		jumpToLatest(state, scroll)
	})
	followSeek(m, id, state, find, seekDest)
	// Scrolling up near the top of what is loaded reads the log from
	// further back. Only up: the feed opens at the top before it shows the
	// latest at the bottom.
	last := 0.0
	signal.Watch(offset, func(off float64) {
		if off < last && off < olderNear {
			m.loadOlder(id, state)
		}
		last = off
	})
	// The composer belongs to Chat alone, as in ovis: Terminal mode's grid
	// is its own input surface, and a file view has no session to type into.
	session := widget.Column(
		widget.Expanded(widget.Stack(feed, surface.Widget(newTurnRail(m, find, turns)), surface.Widget(&afterPaint{fn: find.painted}), hostBadge(m, id), toLatestButton(m, state, scroll, offset),
			widget.Padding(widget.Align(chatTopRightChips(m, id, group)).At(1, 0), sessionOverlayInsetY, 18), findBar(m, id, find.finder())).Expand()),
		exitedCard(m, id), authErrorCard(m, id), approvalCard(m, id), dialogCard(m, id), runningTasks(m, id), goalBanner(m, id), teamQuestions(m, id), sessionDock(m, id, state),
	).Stretch()
	withSide := widget.Row(
		widget.Expanded(session),
		peerThreadPanel(m, id, state),
		sideChatPanel(m, id, state),
	).Stretch()
	// A subagent opened shows its conversation in place of the session's,
	// which is built once and kept, scroll and draft and all, to come back
	// to.
	chat := crossfade(state.agent, func(agent string) ggui.Widget {
		if agent == "" {
			return withSide
		}
		return agentChatView(m, id, agent)
	})
	var width ggui.Readable[int] = ggui.Map(m.Prefs, func(p prefs) int { return p.ChatMaxWidth })
	return surface.Widget(&captureSeekTarget{
		child:  ggui.Provide(chatWidthKey, width, chatDrop(m, id, state, chat)),
		target: seekDest,
	})
}

// Scale text in place so a font change keeps the scroll position, draft
// and focus, and preserves relative sizes in Markdown and tool output.
func chatText(m *model, child ggui.Widget) ggui.Widget {
	size := ggui.Map(m.Prefs, func(p prefs) float64 { return p.ChatFontSize })
	return ggui.WithEnv(func(env ggui.Env) ggui.Env {
		return env.With(ggui.TextScaleKey, env.TextScale()*signal.Get(size)/defaultChatFontSize)
	}, child)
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
func chatFeed(m *model, id string, state *chatState, turns ggui.Readable[[]chatTurnItem], head ggui.Widget, ctrl *widget.ScrollController, find *chatFinder) (scroll *widget.ScrollWidget, feed ggui.Widget) {
	list := widget.VirtualList(turns, func(t chatTurnItem) string { return t.Key }, func(_ ggui.Build, key string, row ggui.Source[chatTurnItem]) ggui.Widget {
		// A read of the conversation brings every message anew: a turn is
		// drawn again only when what it holds changed.
		turn := ggui.Map(row, func(t chatTurnItem) chatTurnItem { return t }).WithEqual(deepEqual)
		// An answer is drawn again only where it goes on: its page, and the
		// syntax of its code, outlive the updates to this keyed turn.
		info, _ := m.session(id)
		host := sessionPageHostFor(m, id, info, "conversation.md")
		host.code = make(codeBlocks)
		answer := mdview.Stream(host, ggui.Map(turn, chatTurnItem.text))
		w := ggui.View(turn, func(t chatTurnItem) ggui.Widget {
			info, _ := m.session(id)
			return chatTurnRow(m, id, info, state, t, answer)
		})
		if find == nil {
			return w
		}
		return find.mark(key, w)
	}).Gap(chatGap).Stretch().EstimatedExtent(chatTurnEstimate).Retain(chatRetain)
	content := &lane{child: widget.Box(widget.Column(head, chatText(m, list)).Stretch()).Pad(18, 0)}
	if ctrl == nil && find != nil {
		ctrl = find.scroll
	}
	if ctrl == nil {
		ctrl = &widget.ScrollController{}
	}
	keeper := &latestKeeper{child: surface.Widget(content), scroll: ctrl, find: find}
	scroll = skin.Scroll(surface.Widget(keeper)).FollowEnd().Controller(ctrl)
	// A drag selects through the turns in view, from one message into the
	// next, and copies them as they read; a click anywhere in the feed, on
	// a message or the room around and below them, drops the selection.
	area := widget.SelectionArea(scroll)
	if find != nil {
		find.area = area
	}
	return scroll, surface.Widget(&feedScrolls{child: lookUpWords(m, area), keeper: keeper})
}

// olderNear is how near the top of the feed the reader comes before older
// messages are read, and toLatestFar how far from the bottom before they
// have left the latest, which is no longer kept in view, and the way back
// to it shows.
const (
	olderNear   = 400
	toLatestFar = 120
)

// hostBadge names the node the session runs on, over the feed's top-left
// corner.
func hostBadge(m *model, id string) ggui.Widget {
	name := ggui.Derived(func(read ggui.Read) string {
		s, ok := sessionIn(m.sessions.list(), id)
		if !ok {
			return ""
		}
		return nodeName(m.sessions.nodes(), s.GetNodeId())
	})
	return ggui.View(name, func(n string) ggui.Widget {
		if n == "" {
			return widget.EmptyBox()
		}
		return widget.Padding(overlayChip(icon("server").Size(13), muted(widget.Text(n).Size(12).NoWrap())), sessionOverlayInsetY, 0, 0, 14)
	})
}

// toLatestButton floats over the feed's foot while the reader is up the
// conversation, and takes them back down to the latest.
func toLatestButton(m *model, state *chatState, scroll *widget.ScrollController, offset ggui.Readable[float64]) ggui.Widget {
	// A Map, so the button is built as the reader crosses the line, not on
	// every step of the scroll.
	far := ggui.Map(offset, func(o float64) bool { return signal.Untrack(scroll.MaxOffset)-o >= toLatestFar })
	return ggui.View(far, func(far bool) ggui.Widget {
		if !far {
			return widget.EmptyBox()
		}
		btn := ui.ButtonWith(icon("arrow-down").Size(16).Color(skin.Fg), func(ggui.UI) { m.toLatest(state, scroll) }).
			Outline().Pad(8).Radius(18).Name(T("Latest"))
		return widget.Padding(widget.Align(widget.Box(btn).Radius(18).Shadow(uitheme.Default().PanelShadow)).At(0.5, 1), 0, 0, 14, 0)
	})
}

// onPaint runs fn once, the first time it is painted: after the layout it
// is part of, which has the scroll's new extent.
type onPaint struct {
	child ggui.Widget
	fn    func(dst *ggui.Canvas, r ggui.Rect)
}

func (o *onPaint) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(o.child, c, env)
}

func (o *onPaint) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(o.child, r)
	if o.fn != nil {
		o.fn(dst, r)
		o.fn = nil
	}
}

// lane centres its child within the width limit with laneGutter on
// each side: the transcript's column, which the
// composer and the cards under the feed share. Unlike Align it takes its
// child's height, as it must under a Scroll and in a Column.
type lane struct {
	child ggui.Widget
	size  ggui.Size
}

// laneGutter is the room on each side of the lane.
const laneGutter = 24

func (l *lane) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	limit := defaultChatMaxWidth
	if width, ok := env.Get(chatWidthKey); ok {
		limit = signal.Get(width)
	}
	w := max(min(c.MaxW, float64(limit))-2*laneGutter, 0)
	l.size = ggui.MeasureWidget(l.child, ggui.Constraints{MinW: w, MaxW: w, MaxH: c.MaxH}, env)
	return c.Constrain(ggui.Sz(c.MaxW, l.size.H))
}

func (l *lane) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(l.child, ggui.Rct(ggui.Pt(r.Origin.X+(r.Size.W-l.size.W)/2, r.Origin.Y), l.size))
}

// chatTurns draws the conversation: the user on the right, the agent's prose
// as a page, and each run of the calls it made between two things it said
// as one work log.
func chatTurns(messages []*protocol.ChatMessage, agents map[string]*protocol.SubAgent) []chatTurnItem {
	var turns []chatTurnItem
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
			for i < len(messages) && messages[i].GetRole() == "tool" {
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

// commandTitleMax is how long a slash command may be, in runes, to be the
// title of its output's row: a longer one is shown as it was typed.
const commandTitleMax = 60

// joinCommands makes one turn of a slash command the user typed and what it
// printed, whose row says the command: "/effort high", and what came of it.
// A command that printed nothing, a skill's say, is a prompt as any other. The
// turns are to be counted before, as the log has them.
func joinCommands(turns []chatTurnItem) []chatTurnItem {
	out := turns[:0:0]
	for _, t := range turns {
		if n := len(out); n > 0 && t.printedBy(out[n-1]) {
			typed := out[n-1].Messages[0]
			t.Command = typed
			t.Messages = slices.Clone(t.Messages)
			t.Messages[0] = proto.CloneOf(t.Messages[0])
			t.Messages[0].Tool = strings.TrimSpace(typed.GetText())
			out[n-1] = t
			continue
		}
		out = append(out, t)
	}
	return out
}

// printedBy reports whether t starts with what the slash command typed in
// the turn before it printed.
func (t chatTurnItem) printedBy(before chatTurnItem) bool {
	if len(t.Messages) == 0 || len(before.Messages) != 1 {
		return false
	}
	typed, printed := before.Messages[0], t.Messages[0]
	text := strings.TrimSpace(typed.GetText())
	name, _, _ := strings.Cut(text, " ")
	return typed.GetRole() == "user" && len(typed.GetImages()) == 0 &&
		strings.HasPrefix(name, "/") && !strings.Contains(text, "\n") && utf8.RuneCountInString(text) <= commandTitleMax &&
		printed.GetKind() == protocol.ToolCommand && printed.GetOutput() && printed.GetTool() == name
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
	Excerpt       string
	Activity      string // presentation only, after live and archived turns have been joined
	Messages      []*protocol.ChatMessage
	Agents        []*protocol.SubAgent
	UserTurnIndex int                   // 0-based index among user turns in the current segment; -1 for archived/non-user turns
	FullHistory   bool                  // true when offset 0 of the current conversation log is loaded with no pagination gap
	Branch        *turnBranch           // non-nil for user turns in a branchable segment (archived or current)
	Command       *protocol.ChatMessage // the slash command typed that Messages[0] is the output of, named there; see joinCommands
	Sending       bool                  // a message sent, not yet in the log
	Thinking      bool                  // the agent thinks or reports a live activity status
	Status        string                // live activity label (e.g. "Reading file…"), empty for default "Thinking…"
}

// text is what the turn's first message says.
func (t chatTurnItem) text() string {
	if len(t.Messages) == 0 {
		return ""
	}
	return t.Messages[0].GetText()
}

// chatGap is the room between the feed's turns, and chatTurnEstimate how
// tall one is taken to be until it is laid out. chatRetain is how many
// turns out of sight stay built: a long conversation scrolled through
// would otherwise keep every turn it ever showed, its text laid out and
// its glyphs, for as long as it is open.
const (
	chatGap          = 14
	chatTurnEstimate = 120
	chatRetain       = 12
)

// chatTurnRow draws a turn: the user's on the right, the agent's prose as
// a page, answer, a run of calls as a work log.
func chatTurnRow(m *model, id string, info *protocol.SessionInfo, state *chatState, t chatTurnItem, answer ggui.Widget) ggui.Widget {
	if len(t.Messages) == 0 {
		return widget.EmptyBox()
	}
	if t.Thinking {
		return thinkingRow(t.Status)
	}
	if t.Sending {
		label := widget.Row(widget.Spacer(), icon("clock").Size(11).Color(skin.ExtraMuted), widget.Text(T("Sent")).Size(11).Color(skin.ExtraMuted)).Gap(4).Align(widget.AlignCenter)
		return widget.Column(widget.Opacity(chatTurn(m, id, info, t.Messages[0], nil, nil), 0.6), label).Gap(4).Stretch()
	}
	if t.Messages[0].GetRole() != "tool" {
		var rewind *turnRewind
		if signal.Peek(state.agent) == "" && t.Messages[0].GetRole() == "user" && (t.UserTurnIndex >= 0 || t.Branch != nil) {
			rewind = &turnRewind{
				UserTurnIndex: t.UserTurnIndex,
				FullHistory:   t.FullHistory,
				Branch:        t.Branch,
			}
		}
		return chatTurn(m, id, info, t.Messages[0], rewind, answer)
	}
	log := activityLog(m, id, state, t)
	if t.Excerpt != "" {
		return widget.Column(widget.Text(t.Excerpt).Size(13).Selectable(), log).Gap(4).Stretch()
	}
	return log
}

// foldHeader is the line a fold opens and closes from: a glyph, a title,
// a muted detail, and a chevron that turns as it opens.
func foldHeader(open ggui.Binding[bool], glyph, title ggui.Widget, detail, name string) ggui.Widget {
	return ui.ButtonWith(widget.Row(
		glyph,
		title,
		widget.Expanded(muted(widget.Text(detail).Size(12).NoWrap().Ellipsis())),
		chevron(open, 13, skin.ExtraMuted),
	).Gap(8).Stretch(), func(turn ggui.UI) { turn.Set(open, !turn.Peek(open)) }).Ghost().Pad(4, 6).Radius(6).Name(name)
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
	return ok && canForkConversationTipAt(m.sessions.peekConn(), m.sessions.peekNodes(), s)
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
// session cannot be rewound from, and answer is the page of one the agent
// wrote.
func chatTurn(m *model, id string, info *protocol.SessionInfo, msg *protocol.ChatMessage, rewind *turnRewind, answer ggui.Widget) ggui.Widget {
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
			canRewind := ggui.Derived(func(read ggui.Read) bool {
				liveInfo, ok := sessionIn(m.sessions.list(), id)
				if !ok {
					return false
				}
				nodes := m.sessions.nodes()
				code, _ := m.codeRewindIn(nodes, liveInfo)
				return canRewindTurnAt(m.sessions.conn(), nodes, liveInfo, msg, at.UserTurnIndex, at.FullHistory, code)
			})
			canBranch := ggui.Derived(func(read ggui.Read) bool {
				liveInfo, ok := sessionIn(m.sessions.list(), id)
				if !ok {
					return false
				}
				return canBranchTurnAt(m.sessions.conn(), m.sessions.nodes(), liveInfo, msg, at.branchUserTurnIndex())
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
		var turn ggui.Widget = widget.Row(widget.Spacer(), messageActions(bubble, actions, widget.AlignEnd)).Stretch()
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
	return messageActions(answer, copyButton(m, msg.GetText()), widget.AlignStart)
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
	return ui.Tooltip(ui.ButtonWith(glyph, func(ggui.UI) {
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
	canConv := canRewindConversationAt(m.sessions.peekConn(), m.sessions.peekNodes(), info, msg, at.UserTurnIndex, at.FullHistory)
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
	if nodeSupportsRevision(m.sessions.peekConn(), m.sessions.peekNodes(), info.GetNodeId(), protocol.RevisionProviderParity) {
		req.ExpectedConversationId = info.GetConversationId()
	}
	o := m.originFrom(id)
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
		m.openRewoundSession(o, newInfo, promptText)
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
	o := m.originFrom(id)
	fetch(m, 35*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.RewindSession(ctx, req)
	}, func(newInfo *protocol.SessionInfo, err error) {
		if err != nil {
			m.toaster.Push(ui.Toast(T("Could not fork conversation"), nodeErr(err)).Destructive())
			return
		}
		m.openRewoundSession(o, newInfo, "")
	})
}

func (m *model) openRewoundSession(o origin, newInfo *protocol.SessionInfo, promptText string) {
	newID := newInfo.GetId()
	if newID == "" {
		return
	}
	m.opened(o, newInfo)
	m.showOpened(o, newInfo)
	m.setChatMode(newID, true)
	if strings.TrimSpace(promptText) != "" {
		signal.Set(m.chatState(newID).draft, promptText)
	}
}

// Reserve the action row even when hidden so hovering never moves the feed.
// PointerIn covers the selectable text, the gap and the buttons themselves.
func messageActions(content, actions ggui.Widget, align widget.CrossAlign) ggui.Widget {
	var hovered bool
	footer := ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(actions, c, env) }, func(dst *ggui.Canvas, r ggui.Rect) {
		if hovered {
			dst.Paint(actions, r)
		}
	})
	turn := widget.Column(content, footer).Gap(4).Align(align)
	return ggui.FromFuncs(turn.Layout, func(dst *ggui.Canvas, r ggui.Rect) {
		hovered = dst.PointerIn(r)
		dst.Paint(turn, r)
	})
}

// copyButton copies a message as the agent wrote it, Markdown and all, and
// shows a check for a moment after.
func copyButton(m *model, text string) ggui.Widget {
	copied := ggui.State(false)
	return ggui.View(copied, func(done bool) ggui.Widget {
		glyph := icon(pick(done, "check", "copy")).Size(13).Color(skin.Muted)
		return ui.Tooltip(ui.ButtonWith(glyph, func(turn ggui.UI) {
			ggui.CurrentClipboard().Write(text)
			turn.Set(copied, true)
			time.AfterFunc(1500*time.Millisecond, func() { m.post(func() { signal.Set(copied, false) }) })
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
	s, ok := sessionIn(m.sessions.list(), id)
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

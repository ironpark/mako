package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// Live replies: an agent that streams its reply to mako as it is written
// (agent.LiveReplies) posts the pieces to the live socket, the session's
// own or a subagent's, each post carrying the session's token. While a
// conversation is followed (WatchChat), one look-out for it watches its
// log, every liveTick while a reply streams and every liveIdle otherwise,
// and hands every follower the same ChatLive: what has streamed and is not
// yet logged, at most once a tick, and word the moment the log grows. A
// block is dropped once the log has it: when the log grows after a later
// block began, or after its step ended.

// liveTick and liveIdle are how often a followed log is looked at, while a
// reply streams and while none has lately; a tick is also as often as the
// followers hear of what streamed.
const (
	liveTick = 100 * time.Millisecond
	liveIdle = time.Second
)

// liveStale is how long a step that ended stays shown when its log does
// not grow, as when its turn was cut short.
const liveStale = 10 * time.Second

// liveArgs bounds what is kept of a tool call's arguments: enough to say
// what it does, not a file it writes.
const liveArgs = 2 << 10

// liveTokenEnv names an optional environment override for a session's live
// token (legacy tests/callers). Live sessions read their token from the 0600
// file in liveTokenDir instead, keeping it out of process environments.
const liveTokenEnv = "MAKO_LIVE_TOKEN"

// liveTokenDir is the folder, beside live.sock, holding each session's live
// token in a 0600 file inside a 0700 directory.
const liveTokenDir = "live-tokens"

// liveTokenFile is the file of session's live token under run.
func liveTokenFile(run, session string) string {
	return filepath.Join(run, liveTokenDir, tokenFileKey(session))
}

// readLiveToken reads session's live token from the file beside socket.
func readLiveToken(socket, session string) string {
	if socket == "" || session == "" {
		return ""
	}
	f, err := os.Open(liveTokenFile(filepath.Dir(socket), session))
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 256))
	return strings.TrimSpace(string(b))
}

// livePost is bridgehost.LivePost: what the mod (or a bridge) sends: pieces
// of a step of the turn of the session's agent, or of its subagent agent,
// named turn:index, the first post of a step with none, and end with the last.
type livePost = bridgehost.LivePost

type livePiece = bridgehost.LivePiece

// liveHub keeps each conversation's reply streaming: a session's, and
// each of its subagents', by liveKey.
type liveHub struct {
	mu    sync.Mutex
	chats map[string]*liveChat
	seen  map[string]bool // the sessions that posted
}

type liveChat struct {
	step             string
	blocks           []*liveBlock
	suggestion       string    // inline ghost text prompt suggestion, "" when none
	nativeSuggestion bool      // true once a native push (/suggestion) arrived for this chat
	posted           time.Time // when the last post came
	ended            time.Time // when the step ended, zero while it streams
	logSize          int64     // the log's size when last looked at
	looked           time.Time
	dirty            bool // a post came since the followers last heard
	subs             map[chan *protocol.ChatLive]struct{}
	stop             context.CancelFunc // the look-out's, while followed
	gen              uint64             // bumped on look-out start/stop to fence stale screen pollers
	screenLive       bool               // true while the active look-out uses a ScreenLive poller
}

type liveBlock struct {
	index      int32
	kind, tool string
	text       strings.Builder
	logSize    int64 // when this block started
	completed  bool  // the bridge has finished streaming this block
}

// liveKey names the conversation of session, or of its subagent agent.
func liveKey(session, agent string) string { return session + "\x00" + agent }

func (h *liveHub) chat(key string) *liveChat {
	if h.chats == nil {
		h.chats, h.seen = map[string]*liveChat{}, map[string]bool{}
	}
	c := h.chats[key]
	if c == nil {
		c = &liveChat{subs: map[chan *protocol.ChatLive]struct{}{}}
		h.chats[key] = c
	}
	return c
}

// take follows a post; first says it is the session's first.
func (h *liveHub) take(p livePost) (first bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chat(liveKey(p.Session, p.Agent))
	first, h.seen[p.Session] = !h.seen[p.Session], true
	h.applyLocked(c, p)
	return first
}

// takeForGen applies p only if the chat exists and its active look-out
// generation still equals gen, fencing out cancelled screen pollers.
func (h *liveHub) takeForGen(gen uint64, p livePost) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chats[liveKey(p.Session, p.Agent)]
	if c == nil || c.gen != gen {
		return false
	}
	h.seen[p.Session] = true
	h.applyLocked(c, p)
	return true
}

func (h *liveHub) applyLocked(c *liveChat, p livePost) {
	if p.Step != c.step {
		if p.CompletedBefore > 0 {
			return // a late completion cannot replace the current step
		}
		c.step, c.blocks, c.ended = p.Step, nil, time.Time{}
		// A step that begins means the agent works again, so what it
		// suggested is stale. A late post of a step already seen keeps a
		// suggestion that came after that step.
		c.suggestion = ""
	}
	for _, piece := range p.Pieces {
		b := c.block(piece.Index, piece.Kind)
		switch piece.Kind {
		case "text":
			b.text.WriteString(piece.Text)
		case "input":
			if room := liveArgs - b.text.Len(); room > 0 {
				b.text.WriteString(piece.Text[:min(room, len(piece.Text))])
			}
		case "tool":
			b.kind, b.tool = "tool", piece.Tool
		case "thinking":
			if piece.Text != "" {
				b.text.Reset()
				b.text.WriteString(piece.Text)
			}
		}
	}
	c.posted, c.dirty = time.Now(), true
	if p.End {
		c.ended = c.posted
	}
	if p.CompletedBefore > 0 {
		// The log may already have grown while the last block was still
		// streaming. Have followers read it and replace the live tail in
		// the same frame, even if there is no further write.
		before := len(c.blocks)
		c.blocks = slices.DeleteFunc(c.blocks, func(b *liveBlock) bool {
			if b.index >= p.CompletedBefore {
				return false
			}
			b.completed = true
			return c.logSize > b.logSize
		})
		if len(c.blocks) < before {
			c.tell(c.live(true))
		}
	}
}

// block is the step's block index, begun as kind if it is new.
func (c *liveChat) block(index int32, kind string) *liveBlock {
	for _, b := range c.blocks {
		if b.index == index {
			return b
		}
	}
	b := &liveBlock{index: index, kind: kind, logSize: c.logSize}
	c.blocks = append(c.blocks, b)
	return b
}

// look notes the log's size: when it grew, the blocks it now holds are
// dropped; a step left ended too long is dropped too. It reports whether
// the log grew, and marks the followers due to hear of any change.
func (c *liveChat) look(size int64) (grew bool) {
	before := len(c.blocks)
	if size > c.logSize {
		grew = true
		// Screen-polled sessions reconcile c.blocks against the updated log
		// inside poll(size) right before look(now); do not slice away their
		// text block when a trailing status block is also present.
		if !c.screenLive && len(c.blocks) > 0 {
			last := len(c.blocks) - 1
			if !c.ended.IsZero() || c.blocks[last].completed {
				c.blocks = nil
			} else {
				c.blocks = c.blocks[last:]
			}
		}
	}
	c.logSize, c.looked = size, time.Now()
	if !c.ended.IsZero() && time.Since(c.ended) > liveStale {
		c.blocks = nil
	}
	c.dirty = c.dirty || len(c.blocks) != before
	return grew
}

// streaming reports whether a reply streams, or did a moment ago.
func (c *liveChat) streaming() bool {
	return len(c.blocks) > 0 || time.Since(c.posted) < liveIdle
}

// setSuggestion sets the session's inline ghost text prompt suggestion as
// the agent's live mod pushed it, "" to clear it. From then on the session's
// suggestions come only this way: the screen-polled fallback stands down.
func (h *liveHub) setSuggestion(session, text string) {
	text = strings.TrimSpace(text)
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chat(liveKey(session, ""))
	c.nativeSuggestion = true
	if c.suggestion == text {
		return
	}
	c.suggestion = text
	c.dirty = true
}

// setSuggestionForGen updates the session's screen-polled ghost text only if
// the chat's look-out generation still matches gen and no native suggestion
// channel is active for it.
func (h *liveHub) setSuggestionForGen(gen uint64, session, text string) {
	text = strings.TrimSpace(text)
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chats[liveKey(session, "")]
	if c == nil || c.gen != gen || c.nativeSuggestion {
		return
	}
	if c.suggestion == text {
		return
	}
	c.suggestion = text
	c.dirty = true
}

// hasNativeSuggestion reports whether session has received a native
// /suggestion push, so screen-polled ghost extraction can skip scanning.
func (h *liveHub) hasNativeSuggestion(session string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chats[liveKey(session, "")]
	return c != nil && c.nativeSuggestion
}

// clearSuggestion clears any active ghost text suggestion for session.
func (h *liveHub) clearSuggestion(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chats[liveKey(session, "")]
	if c == nil || c.suggestion == "" {
		return
	}
	c.suggestion = ""
	c.dirty = true
}

// resetSuggestion forgets session's suggestion and that its live mod pushed
// one, as its process ends: a crash fires no SessionEnd hook, and a process
// started again under the same ID may run without the mod.
func (h *liveHub) resetSuggestion(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chats[liveKey(session, "")]
	if c == nil {
		return
	}
	c.nativeSuggestion = false
	if c.suggestion != "" {
		c.suggestion = ""
		c.dirty = true
	}
}

// live is what the followers hear: any active ghost text suggestion, then
// the blocks as they stand. The suggestion goes first so a front-end that
// reads the last block as the reply's thinking line still finds it there.
func (c *liveChat) live(logged bool) *protocol.ChatLive {
	out := &protocol.ChatLive{Logged: logged}
	if c.suggestion != "" {
		out.Blocks = append(out.Blocks, &protocol.LiveBlock{Index: -1, Kind: protocol.LiveKindSuggestion, Text: c.suggestion})
	}
	for _, b := range c.blocks {
		out.Blocks = append(out.Blocks, &protocol.LiveBlock{Index: b.index, Kind: b.kind, Text: b.text.String(), Tool: b.tool})
	}
	return out
}

// tell hands every follower l, merged into one it has not taken yet.
func (c *liveChat) tell(l *protocol.ChatLive) {
	c.dirty = false
	for ch := range c.subs {
		select {
		case old := <-ch:
			l = &protocol.ChatLive{Logged: l.GetLogged() || old.GetLogged(), Blocks: l.GetBlocks()}
		default:
		}
		ch <- l
	}
}

// notifyChanged tells WatchChat followers of sessionID to re-read chat metadata
// (e.g. after thread/settings/updated or ConfigureAgent updates model, effort,
// or permission mode).
func (h *liveHub) notifyChanged(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	key := liveKey(sessionID, "")
	h.mu.Lock()
	if c := h.chats[key]; c != nil && len(c.subs) > 0 {
		c.tell(c.live(true))
	}
	h.mu.Unlock()
}

// follow is what the conversation key's followers hear, the first at
// once, until stop; size says how large its log is now. The first
// follower starts its look-out, and the last stops it.
func (h *liveHub) follow(key string, size func() int64) (feed <-chan *protocol.ChatLive, stop func()) {
	return h.followWith(key, size, nil)
}

// followWith is follow with an optional per-tick screen poller factory (used
// for agents like agy whose in-flight reply is extracted from the PTY screen
// buffer). When the last follower stops, any screen-polled blocks are cleared
// synchronously and c.gen is bumped so a superseded look-out cannot mutate a
// subsequent look-out's state.
func (h *liveHub) followWith(
	key string,
	size func() int64,
	makePoll func(gen uint64) func(size func() int64) (checked bool, logSize int64),
) (feed <-chan *protocol.ChatLive, stop func()) {
	return h.followPolled(key, size, makePoll != nil, makePoll)
}

func (h *liveHub) followPolled(
	key string,
	size func() int64,
	screenLive bool,
	makePoll func(gen uint64) func(size func() int64) (checked bool, logSize int64),
) (feed <-chan *protocol.ChatLive, stop func()) {
	ch := make(chan *protocol.ChatLive, 1)
	now := size()
	h.mu.Lock()
	c := h.chat(key)
	c.look(now)
	ch <- c.live(false)
	c.subs[ch] = struct{}{}
	if c.stop == nil {
		c.gen++
		gen := c.gen
		var poll func(func() int64) (bool, int64)
		if makePoll != nil {
			c.screenLive = screenLive
			poll = makePoll(gen)
		} else {
			c.screenLive = false
		}
		ctx, cancel := context.WithCancel(context.Background())
		c.stop = cancel
		go h.lookOut(ctx, key, gen, size, poll)
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(c.subs, ch)
		if len(c.subs) == 0 && c.stop != nil {
			c.stop()
			c.stop = nil
			c.gen++
			if c.screenLive {
				c.step, c.blocks, c.ended = "", nil, time.Time{}
				c.dirty = false
				c.screenLive = false
			}
			if !c.nativeSuggestion {
				c.suggestion = ""
			}
		}
	}
}

// lookOut watches the log of the conversation key and tells its followers
// what changed, until ctx ends or its generation is superseded.
func (h *liveHub) lookOut(
	ctx context.Context,
	key string,
	gen uint64,
	size func() int64,
	poll func(size func() int64) (bool, int64),
) {
	tick := time.NewTicker(liveTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var checked bool
		var polledSize int64
		if poll != nil {
			checked, polledSize = poll(size)
		}
		h.mu.Lock()
		c := h.chats[key]
		if c == nil || c.gen != gen {
			h.mu.Unlock()
			return // forgotten or superseded
		}
		due := checked || c.streaming() || time.Since(c.looked) >= liveIdle
		h.mu.Unlock()
		var now int64
		if checked {
			now = polledSize
		} else if due {
			now = size() // not under the lock: it reads the disk
		}
		h.mu.Lock()
		if h.chats[key] != c || c.gen != gen {
			h.mu.Unlock()
			return // forgotten or superseded
		}
		grew := due && c.look(now)
		if grew || c.dirty {
			c.tell(c.live(grew))
		}
		h.mu.Unlock()
	}
}

// blocks are what the conversation key's followers would hear now.
func (h *liveHub) blocks(key string) []*protocol.LiveBlock {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.chats[key]; c != nil {
		return c.live(false).GetBlocks()
	}
	return nil
}

// clear drops any active live blocks for session's main conversation and marks
// followers due so WatchChat clients exit streaming state immediately (for
// example after a force-aborted turn whose log will not grow).
func (h *liveHub) clear(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chats[liveKey(session, "")]
	if c == nil {
		return
	}
	if len(c.blocks) > 0 || c.ended.IsZero() {
		now := time.Now()
		c.blocks = nil
		c.ended = now
		c.posted = now
		c.dirty = true
	}
}

// forget drops a session's replies, its subagents' too, as it closes.
func (h *liveHub) forget(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, c := range h.chats {
		if strings.HasPrefix(key, session+"\x00") {
			if c.stop != nil {
				c.stop()
			}
			delete(h.chats, key)
		}
	}
	delete(h.seen, session)
}

// livePostLimit bounds one post.
const livePostLimit = 1 << 20

func (d *Daemon) bindLiveTokenDir(dir string) error {
	if err := ensureTokenDir(dir, liveTokenDir); err != nil {
		return err
	}
	d.liveRun = dir
	return nil
}

// listenLive serves the live socket in dir until ctx ends, setting
// liveSocket once it listens.
func (d *Daemon) listenLive(ctx context.Context, dir string) {
	ln, path, err := listenUnix(dir, "live.sock")
	if err != nil {
		d.log.Warn("live replies: not listening", "err", err)
		return
	}
	if err := d.bindLiveTokenDir(dir); err != nil {
		d.log.Warn("live replies: no folder for the sessions' tokens", "err", err)
		_ = ln.Close()
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/live", d.serveLive)
	mux.HandleFunc("/suggestion", d.serveLiveSuggestion)
	mux.HandleFunc("/messages/poll", d.serveLiveMessagesPoll)
	mux.HandleFunc("/messages/ack", d.serveLiveMessagesAck)
	mux.HandleFunc("/mako/status", d.serveLiveMakoStatus)
	mux.HandleFunc("/follow-up", d.serveLiveFollowUp)
	mux.HandleFunc("/side/poll", d.whenLiveReady(d.serveLiveSidePoll))
	mux.HandleFunc("/side/answer", d.whenLiveReady(d.serveLiveSideAnswer))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	context.AfterFunc(ctx, func() { _ = srv.Close() })
	d.liveSocket = path
	go func() { _ = srv.Serve(ln) }()
}

// A 404 tells the agent's extension to stop polling for the session.
func (d *Daemon) liveReady(w http.ResponseWriter) bool {
	select {
	case <-d.ready:
		return true
	default:
		http.Error(w, "daemon starting", http.StatusServiceUnavailable)
		return false
	}
}

func (d *Daemon) whenLiveReady(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.liveReady(w) {
			h(w, r)
		}
	}
}

func (d *Daemon) liveSession(w http.ResponseWriter, id string) *session.Session {
	if s, ok := d.sessions.get(id); ok {
		return s
	}
	if !d.liveReady(w) {
		return nil
	}
	// Check both the live registry and sessionstore run/lease state.
	if s, ok := d.sessions.get(id); ok {
		return s
	}
	rp, hasRun := d.storeSessions().RunPersist(id)
	starting := d.storeSessions().HasLease(id)
	if s, ok := d.sessions.get(id); ok {
		return s
	}
	if starting || (hasRun && (rp.Phase == sessionstore.PhaseStarting || rp.Phase == sessionstore.PhaseLive)) {
		http.Error(w, "session recovering", http.StatusServiceUnavailable)
	} else {
		http.Error(w, "no such session", http.StatusNotFound)
	}
	return nil
}

type liveMessagesPollReq struct {
	Session     string `json:"session"`
	Token       string `json:"token"`
	AfterID     uint64 `json:"after_id,omitempty"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

type liveMessagesPollResp struct {
	HasMessages bool   `json:"has_messages"`
	LastID      uint64 `json:"last_id,omitempty"`
	Count       int    `json:"count,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Summary     string `json:"summary,omitempty"`
	ChildStatus string `json:"child_status,omitempty"`
}

type liveMessagesAckReq struct {
	Session    string `json:"session"`
	Token      string `json:"token"`
	AckThrough uint64 `json:"ack_through"`
}

type liveMakoStatusReq struct {
	Session string `json:"session"`
	Token   string `json:"token"`
}

type liveMakoStatusResp struct {
	Summary     string `json:"summary"`
	ChildStatus string `json:"child_status,omitempty"`
}

const (
	liveMsgDefaultWait = 20 * time.Second
	liveMsgMaxWait     = 25 * time.Second
	liveMsgModGrace    = 3 * time.Second
)

func (d *Daemon) serveLiveMessagesPoll(w http.ResponseWriter, r *http.Request) {
	var req liveMessagesPollReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "a messages poll request", http.StatusBadRequest)
		return
	}
	if d.liveSession(w, req.Session) == nil {
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	release := d.projectAgents.addCLIWaiter(req.Session)
	d.projectAgents.markModActive(req.Session, liveMsgModGrace)
	defer func() {
		d.projectAgents.markModActive(req.Session, liveMsgModGrace)
		release()
	}()

	wait := liveMsgDefaultWait
	if req.WaitSeconds > 0 {
		wait = min(time.Duration(req.WaitSeconds)*time.Second, liveMsgMaxWait)
	} else if req.WaitSeconds < 0 {
		wait = 0
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()

	writeJSON := func(resp liveMessagesPollResp) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}

	for {
		inbox, changed := d.projectAgents.messages.pending(req.Session)
		var filtered []agentMessage
		for _, m := range inbox {
			if m.ID > req.AfterID {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) > 0 {
			batch := deliveryOf(filtered)
			summary := fmt.Sprintf("%d Mako messages", len(batch))
			if len(batch) == 1 {
				var mesh []*protocol.SessionInfo
				switch {
				case batch[0].Event:
					summary = "Mako window event"
				case batch[0].Note:
					summary = "Mako note about " + d.agentLabel(batch[0].From, &mesh)
				default:
					summary = "Mako message from " + d.agentLabel(batch[0].From, &mesh)
				}
			}
			writeJSON(liveMessagesPollResp{
				HasMessages: true,
				LastID:      batch[len(batch)-1].ID,
				Count:       len(batch),
				Prompt:      d.agentPrompt(batch),
				Summary:     summary,
				ChildStatus: d.childStatusSummary(req.Session),
			})
			return
		}
		select {
		case <-changed:
		case <-deadline.C:
			writeJSON(liveMessagesPollResp{
				HasMessages: false,
				ChildStatus: d.childStatusSummary(req.Session),
			})
			return
		case <-r.Context().Done():
			return
		case <-d.ctx.Done():
			return
		}
	}
}

func (d *Daemon) childStatusSummary(parentID string) string {
	var childIDs []string
	for _, rec := range d.storeSessions().AllRecords() {
		if rec.Def.ParentID == parentID {
			childIDs = append(childIDs, rec.ID)
		}
	}
	if len(childIDs) == 0 {
		return ""
	}
	var working, waiting int
	for _, id := range childIDs {
		s, ok := d.sessions.get(id)
		if !ok {
			continue
		}
		info := s.Info()
		if info.GetState() != protocol.StateRunning {
			continue
		}
		switch info.GetStatus() {
		case protocol.AgentWaiting, protocol.AgentError:
			waiting++
		case protocol.AgentWorking, protocol.AgentCompacting:
			working++
		}
	}
	var parts []string
	if working == 1 {
		parts = append(parts, "1 subagent working")
	} else if working > 1 {
		parts = append(parts, fmt.Sprintf("%d subagents working", working))
	}
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", waiting))
	}
	return strings.Join(parts, " · ")
}

func (d *Daemon) serveLiveMakoStatus(w http.ResponseWriter, r *http.Request) {
	var req liveMakoStatusReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "a status request", http.StatusBadRequest)
		return
	}
	s := d.liveSession(w, req.Session)
	if s == nil {
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	info := s.Info()
	scope := d.projectScope(info)
	parents := map[string]string{}
	for _, rec := range d.storeSessions().AllRecords() {
		parents[rec.ID] = rec.Def.ParentID
	}

	var b strings.Builder
	inbox, _ := d.projectAgents.messages.pending(req.Session)
	fmt.Fprintf(&b, "Mako session %s (%s) · %d pending message(s)", req.Session, info.GetProject(), len(inbox))
	for _, other := range d.listSessions() {
		if !d.inProject(scope, other) {
			continue
		}
		role := ""
		switch {
		case other.GetId() == req.Session:
			role = " [self]"
		case parents[other.GetId()] == req.Session:
			role = " [child]"
		case parents[req.Session] == other.GetId():
			role = " [parent]"
		}
		target := other.GetAgent()
		if other.GetProfile() != "" {
			target += ":" + other.GetProfile()
		}
		name := ""
		if other.GetName() != "" {
			name = " (" + other.GetName() + ")"
		}
		status := other.GetStatus()
		if status == "" || other.GetState() != protocol.StateRunning {
			status = other.GetState()
		}
		fmt.Fprintf(&b, "\n- %s %s%s%s: %s", other.GetId(), target, name, role, status)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(liveMakoStatusResp{
		Summary:     b.String(),
		ChildStatus: d.childStatusSummary(req.Session),
	})
}

func (d *Daemon) serveLiveMessagesAck(w http.ResponseWriter, r *http.Request) {
	var req liveMessagesAckReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "a messages ack request", http.StatusBadRequest)
		return
	}
	if d.liveSession(w, req.Session) == nil {
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	d.projectAgents.markModActive(req.Session, liveMsgModGrace)
	if req.AckThrough > 0 {
		if err := d.projectAgents.messages.delivered(req.Session, req.AckThrough); err != nil {
			d.log.Warn("live messages: ack not recorded", "session", req.Session, "err", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type liveSuggestionReq struct {
	Session string `json:"session"`
	Token   string `json:"token"`
	Text    string `json:"text"`
}

func (d *Daemon) serveLiveSuggestion(w http.ResponseWriter, r *http.Request) {
	var req liveSuggestionReq
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "a suggestion request", http.StatusBadRequest)
		return
	}
	if d.liveSession(w, req.Session) == nil {
		return
	}
	if !d.liveProven(req.Session, req.Token) {
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	d.live.setSuggestion(req.Session, req.Text)
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) serveLive(w http.ResponseWriter, r *http.Request) {
	var p livePost
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, livePostLimit)).Decode(&p) != nil {
		http.Error(w, "a live post", http.StatusBadRequest)
		return
	}
	if d.liveSession(w, p.Session) == nil {
		return
	}
	if !d.liveProven(p.Session, p.Token) {
		d.log.Warn("live replies: a post for a session not its own", "session", p.Session)
		http.Error(w, "not this session's", http.StatusForbidden)
		return
	}
	if d.live.take(p) {
		d.log.Info("live replies: streaming", "session", p.Session)
	}
	w.WriteHeader(http.StatusNoContent)
}

// liveToken returns session's 256-bit random live token, generating and
// storing one if not yet issued.
func (d *Daemon) liveToken(session string) string {
	return d.liveTokens.getOrCreate(session)
}

func (d *Daemon) liveProven(session, token string) bool {
	return d.liveTokens.match(session, token)
}

func (d *Daemon) giveLiveToken(session string) error {
	if d.liveRun == "" || session == "" {
		return nil
	}
	return writeTokenFile(liveTokenFile(d.liveRun, session), d.liveToken(session))
}

func (d *Daemon) removeLiveToken(session string) {
	d.liveTokens.delete(session)
	if d.liveRun != "" && session != "" {
		_ = os.Remove(liveTokenFile(d.liveRun, session))
	}
}

// withLive has session id's launch of an agent that streams its replies
// load mako's mod, when its version loads mods, with what its posts go to
// and carry.
func (d *Daemon) withLive(ctx context.Context, l *agent.Launch, agentName, id string) {
	entry, ok := agentreg.Lookup(agentName)
	if !ok || d.liveSocket == "" || len(l.Command) == 0 {
		return
	}
	live, ok := entry.Driver.(agent.LiveReplies)
	if !ok {
		return
	}
	run, err := d.runDir()
	if err != nil {
		return
	}
	folder, err := live.LiveMod(run)
	if err != nil {
		d.log.Warn("live replies: no mod", "err", err)
		return
	}
	res := d.probes.ProbeDriver(ctx, entry.Driver, agent.ProbeLiveReplies, agent.ProbeRequest{
		Program: l.Command[0],
		ModDir:  folder,
		Env:     agent.SanitizeEnvMap(l.Env),
	})
	if !res.Status.Supported() {
		if res.Status == agent.SupportedUnknown {
			d.log.Warn("live replies: capability probe inconclusive",
				"agent", agentName,
				"probe", res.ID,
				"status", res.Status.String(),
				"detail", res.Detail,
			)
		}
		return
	}
	if err := d.giveLiveToken(id); err != nil {
		d.log.Warn("live replies: no token for the session", "id", id, "err", err)
		return
	}
	live.WithLive(l, folder)
	l.SetEnv(agent.LiveSocketEnv, d.liveSocket)
}

// liveLog is the log of session s's conversation, or of its subagent
// agent's as the session's conversation names it; "" for none yet.
func (d *Daemon) liveLog(s *session.Session, agent string) string {
	if agent == "" {
		return s.TranscriptPath()
	}
	if cache := d.conversations.chatCache(s); cache != nil {
		return cache.Agent(agent).GetLog()
	}
	return ""
}

// handleWatchChat follows a session's conversation for a front-end, on its
// node, until the front-end hangs up.
func (d *Daemon) handleWatchChat(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) (err error) {
	req, err := protocol.Body[*protocol.WatchChat](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), req.GetSessionId()); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
		return d.relayToPeer(ctx, protocol.TypeWatchChat, req, stream)
	}
	id, subagent := req.GetSessionId(), req.GetAgent()
	s, ok := d.scopedSession(req.GetNodeId(), id)
	if !ok {
		return fmt.Errorf("unknown session %s", id)
	}
	if config.IsSSHNodeID(s.Info().GetNodeId()) {
		h := watchStreamHangup(stream, nil)
		defer func() {
			err = h.finish(ctx, env.GetId(), err)
		}()
		select {
		case err := <-h.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	key := liveKey(id, subagent)
	size := func() int64 {
		fi, err := homefs.Stat(d.liveLog(s, subagent))
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	var makePoll func(uint64) func(func() int64) (bool, int64)
	var isScreenLive bool
	if subagent == "" {
		makePoll, isScreenLive = screenPollerFactory(&d.live, s)
	}
	feed, stop := d.live.followPolled(key, size, isScreenLive, makePoll)
	defer stop()
	h := watchStreamHangup(stream, nil)
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()
	for {
		select {
		case l := <-feed:
			if err := stream.Send(protocol.TypeChatLive, env.GetId(), l); err != nil {
				return err
			}
		case err := <-h.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

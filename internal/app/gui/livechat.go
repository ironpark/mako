package gui

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Following a chat: while it shows, the session's node says the moment its
// log grows, which reads it at once, and what of the agent's reply has
// streamed and is not yet logged, at most once a tick of its, which shows
// after the conversation until the log has it (protocol.WatchChat); a
// subagent's conversation too.

// chatFollow is what a chat keeps of following its conversation, on the UI
// goroutine. The chat's views share it: the first to show follows the
// conversation, and the last to go stops. Once the log grows, what the node says next is held until
// the read of the log lands, so a block leaves the stream as the logged
// one shows.
type chatFollow struct {
	views   int
	stop    func()
	on      bool // the node is followed now
	waiting int  // reads out of a log that grew
	held    []*protocol.LiveBlock
	polled  time.Time // when the chat was last read every few seconds anyway
}

// followChat follows the conversation of session id, or of its subagent
// agent, into state, read again by read, which calls then once the read
// lands, until the function it returns is called, on the UI goroutine:
// views of one chat share the follow, and what it shows goes with the last.
func (m *model) followChat(id, agent string, state *chatState, read func(then func())) func() {
	f := &state.follow
	f.views++
	if f.views == 1 {
		f.stop = m.startChatFollow(id, agent, state, read)
	}
	let := false
	return func() {
		if let {
			return
		}
		let = true
		if f.views--; f.views > 0 {
			return
		}
		f.stop()
		*f = chatFollow{}
		signal.Set(state.live, nil)
		signal.Set(state.suggestion, "")
		signal.Set(state.dismissedSuggestion, "")
	}
}

// chatWatch is the request to follow a conversation of session id, nil
// while it cannot be: the session not listed yet, or its node too old.
func (m *model) chatWatch(id, agent string) *protocol.WatchChat {
	info, ok := m.session(id)
	if !ok || !m.nodeHas(id, protocol.RevisionLiveChat) {
		return nil
	}
	return &protocol.WatchChat{NodeId: m.remoteID(info.GetNodeId()), SessionId: id, Agent: agent}
}

// startChatFollow follows a conversation until the function it returns is
// called: as soon as it can be, and again each time the stream breaks.
func (m *model) startChatFollow(id, agent string, state *chatState, read func(then func())) func() {
	post := m.post // as the goroutine below finds it, read here
	if post == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	live := func(fn func()) {
		post(func() {
			if ctx.Err() == nil {
				fn()
			}
		})
	}
	go func() {
		for ctx.Err() == nil {
			if req, _ := uiValue(ctx, post, func() *protocol.WatchChat { return m.chatWatch(id, agent) }); req != nil {
				if c, err := m.link.client(ctx); err == nil {
					_ = c.WatchChat(ctx, req, func(l *protocol.ChatLive) {
						live(func() { state.follow.on = true; tookLive(state, l, read) })
					})
				}
				live(func() { state.follow.on = false })
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second): // the stream broke, or the chat cannot be followed yet: again
			}
		}
	}()
	return cancel
}

// readThen reads state by read, and calls then once a read lands that went
// out after it was asked for: another read if one is out.
func readThen(state *chatState, then func(), read func()) {
	state.afterRead = append(state.afterRead, then)
	state.reread = state.loading
	read()
}

// pollChat reports whether a chat's read every few seconds is due: always
// while it is not followed, else once in watchedPollInterval. One whose
// last read failed is due when its wait is over (readEnded), followed or
// not: a follow says when the log grows, and a read that failed is of a
// log that may not, which would leave why it failed over a chat long after
// its node answers again.
func pollChat(state *chatState) bool {
	now := time.Now()
	if state.failed > 0 {
		if now.Before(state.retryAt) {
			return false
		}
	} else if state.follow.on && now.Sub(state.follow.polled) < watchedPollInterval {
		return false
	}
	state.follow.polled = now
	return true
}

// chatRetryWait is how long after a chat's read failed, the failed-th in a
// row, its next is due: the poll's own pace at first, then twice as long
// each time, up to watchedPollInterval. A node that is down fails each read
// at once, and each read asked has its daemon dial the node anew.
func chatRetryWait(failed int) time.Duration {
	wait := chatPollInterval
	for range min(failed, 8) - 1 {
		wait *= 2
	}
	return min(wait, watchedPollInterval)
}

// readEnded takes a read of the chat that ended at now, by err.
func (state *chatState) readEnded(err error, now time.Time) {
	if err == nil {
		state.failed, state.retryAt = 0, time.Time{}
		return
	}
	state.failed++
	state.retryAt = now.Add(chatRetryWait(state.failed))
}

// splitLiveBlocks separates reply streaming blocks from any inline ghost text
// suggestion block carried on the same ChatLive frame.
func splitLiveBlocks(blocks []*protocol.LiveBlock) (reply []*protocol.LiveBlock, suggestion string) {
	for _, b := range blocks {
		if b.GetKind() == protocol.LiveKindSuggestion {
			suggestion = strings.TrimSpace(b.GetText())
			continue
		}
		reply = append(reply, b)
	}
	return reply, suggestion
}

// tookLive shows what the node said of the chat: a log that grew is read,
// and the reply streaming waits for the read. Ghost text suggestions update
// immediately so the composer stays responsive without waiting on log reads.
func tookLive(state *chatState, l *protocol.ChatLive, read func(then func())) {
	reply, suggestion := splitLiveBlocks(l.GetBlocks())
	// A dismissal holds only while the agent offers the same suggestion.
	if suggestion != signal.Peek(state.dismissedSuggestion) {
		signal.Set(state.dismissedSuggestion, "")
	}
	signal.Set(state.suggestion, suggestion)
	f := &state.follow
	// A log that grows again while it is read is read again: the read out
	// may have gone before it grew, and its last message would wait for
	// the next poll.
	if l.GetLogged() {
		f.waiting++
		read(func() {
			// A follow begun again since has nothing out.
			if f.waiting > 0 {
				if f.waiting--; f.waiting == 0 {
					signal.Set(state.live, f.held)
				}
			}
		})
	}
	if f.waiting > 0 {
		f.held = reply
		return
	}
	signal.Set(state.live, reply)
}

// withLive is the turns logged, then those of the reply streaming: built
// apart, so a frame of the stream builds only its own. thinking keeps the
// line of what the agent is doing, which a session's dock says instead.
func withLive(logged ggui.Readable[[]chatTurnItem], state *chatState, thinking bool) ggui.Readable[[]chatTurnItem] {
	live := ggui.Derived(func(read ggui.Read) []chatTurnItem {
		turns := liveTurns(read.Get(state.live))
		if !thinking {
			turns = slices.DeleteFunc(turns, func(t chatTurnItem) bool { return t.Thinking })
		}
		return turns
	})
	return ggui.Derived(func(read ggui.Read) []chatTurnItem {
		tail := read.Get(live)
		if len(tail) == 0 {
			return read.Get(logged)
		}
		return append(append([]chatTurnItem(nil), read.Get(logged)...), tail...)
	})
}

// liveTurns are the reply streaming as turns after the conversation's: its
// text as the agent's, the tool calls it began as calls waiting, with what
// their arguments say so far, and while it thinks, a line that says so.
func liveTurns(blocks []*protocol.LiveBlock) []chatTurnItem {
	var msgs []*protocol.ChatMessage
	for _, b := range blocks {
		key := "live:" + strconv.Itoa(int(b.GetIndex()))
		switch {
		case b.GetKind() == "text" && strings.TrimSpace(b.GetText()) != "":
			msgs = append(msgs, &protocol.ChatMessage{Role: "assistant", Text: b.GetText(), Id: key})
		case b.GetKind() == "tool" && b.GetTool() != "":
			msgs = append(msgs, &protocol.ChatMessage{Role: "tool", Tool: b.GetTool(), Detail: argsPreview(b.GetText()), Id: key, Pending: true})
		}
	}
	turns := chatTurns(msgs, nil)
	for i := range turns {
		turns[i].Key = "live:" + turns[i].Key
	}
	if n := len(blocks); n > 0 && blocks[n-1].GetKind() == "thinking" {
		fg, acts := splitLiveStatus(blocks[n-1].GetText())
		if fg != "" || len(acts) == 0 {
			turns = append(turns, chatTurnItem{
				Key:      "live:thinking",
				Messages: []*protocol.ChatMessage{{Role: "assistant"}},
				Thinking: true,
				Status:   fg,
			})
		}
	}
	return turns
}

// liveActivityItem is one structured active Swarm/Agent/Task row extracted from
// live status blocks (such as agy's bottom Swarm, Agent, and background Task rows).
type liveActivityItem struct {
	Kind     string // "swarm", "agent", or "task"
	Title    string
	Detail   string
	Duration string
}

// splitLiveStatus separates foreground spinner status lines (e.g. "Thinking…")
// from structured Swarm(...), Agent(...), and Task(...) live activity rows.
func splitLiveStatus(text string) (status string, activities []liveActivityItem) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	var fg []string
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if item, ok := parseLiveActivityItem(line); ok {
			activities = append(activities, item)
			continue
		}
		fg = append(fg, line)
	}
	return strings.Join(fg, " · "), activities
}

func parseLiveActivityItem(line string) (liveActivityItem, bool) {
	var kind, rest string
	switch {
	case strings.HasPrefix(line, "Swarm("):
		kind, rest = "swarm", line[len("Swarm("):]
	case strings.HasPrefix(line, "Agent("):
		kind, rest = "agent", line[len("Agent("):]
	case strings.HasPrefix(line, "Task("):
		kind, rest = "task", line[len("Task("):]
	default:
		return liveActivityItem{}, false
	}
	depth := 1
	closeIdx := -1
	for i, r := range rest {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return liveActivityItem{}, false
	}
	title := strings.TrimSpace(rest[:closeIdx])
	if title == "" {
		return liveActivityItem{}, false
	}
	if kind == "agent" {
		if trimmed, ok := strings.CutPrefix(title, "worker:"); ok {
			if t := strings.TrimSpace(trimmed); t != "" {
				title = t
			}
		}
	}
	tail := strings.TrimSpace(rest[closeIdx+1:])
	tail = strings.TrimSpace(strings.TrimPrefix(tail, "·"))
	var parts []string
	for part := range strings.SplitSeq(tail, "·") {
		if p := strings.TrimSpace(part); p != "" {
			parts = append(parts, p)
		}
	}
	var duration string
	if len(parts) > 0 && (looksLikeElapsed(parts[len(parts)-1]) || looksLikeClockTime(parts[len(parts)-1])) {
		duration = parts[len(parts)-1]
		parts = parts[:len(parts)-1]
	}
	for i, p := range parts {
		switch strings.ToLower(p) {
		case "working":
			parts[i] = T("Working")
		case "running":
			parts[i] = T("Running")
		}
	}
	return liveActivityItem{
		Kind:     kind,
		Title:    title,
		Detail:   strings.Join(parts, " · "),
		Duration: duration,
	}, true
}

// looksLikeClockTime reports whether s is an HH:MM:SS timestamp such as "06:08:51".
func looksLikeClockTime(s string) bool {
	if len(s) != 8 || s[2] != ':' || s[5] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4, 6, 7} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// looksLikeElapsed reports whether s looks like an agy duration token such as
// "45s", "6m44s", or "27h53m4s".
func looksLikeElapsed(s string) bool {
	if len(s) < 2 || len(s) > 16 {
		return false
	}
	hasDigit, hasUnit := false, false
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			hasDigit = true
		case r == 'd' || r == 'h' || r == 'm' || r == 's':
			hasUnit = true
		default:
			return false
		}
	}
	last := s[len(s)-1]
	return hasDigit && hasUnit && (last == 's' || last == 'm' || last == 'h' || last == 'd')
}

// liveActivityItems extracts active Swarm/Agent rows from live blocks, dropping
// Agent rows already shown as the dock's subagent chips so they never appear twice.
func liveActivityItems(blocks []*protocol.LiveBlock, running []*protocol.SubAgent) []liveActivityItem {
	var all []liveActivityItem
	for _, b := range blocks {
		if b.GetKind() != "thinking" {
			continue
		}
		_, acts := splitLiveStatus(b.GetText())
		all = append(all, acts...)
	}
	if len(all) == 0 {
		return nil
	}
	var runningDescs []string
	for _, a := range running {
		if a.GetRunning() {
			if d := strings.ToLower(strings.TrimSpace(a.GetDescription())); d != "" {
				runningDescs = append(runningDescs, d)
			}
		}
	}
	var out []liveActivityItem
	for _, item := range all {
		if item.Kind == "agent" && len(runningDescs) > 0 {
			t := strings.ToLower(strings.TrimSpace(item.Title))
			if slices.ContainsFunc(runningDescs, func(d string) bool {
				return d == t || strings.Contains(d, t) || strings.Contains(t, d)
			}) {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

var (
	liveStepPrefixRe   = regexp.MustCompile(`^(\d+/\d+)\s+steps\s*·\s*(.+)$`)
	liveElapsedTrailRe = regexp.MustCompile(`^(.+?)\s+((?:\d+h\s*)?(?:\d+m\s*)?\d+s)$`)
)

// liveStatusLabel localizes well-known agent activity statuses (including
// optional "N/M steps · " prefixes and trailing elapsed timers like "1m 56s")
// while passing through any agent-specific status text verbatim.
func liveStatusLabel(status string) string {
	s := strings.TrimSpace(status)
	if s == "" {
		return T("Thinking…")
	}
	var prefix, suffix string
	if m := liveStepPrefixRe.FindStringSubmatch(s); m != nil {
		prefix = Tf("%s steps", m[1]) + " · "
		s = strings.TrimSpace(m[2])
	}
	if m := liveElapsedTrailRe.FindStringSubmatch(s); m != nil {
		suffix = " " + m[2]
		s = strings.TrimSpace(m[1])
	}
	return prefix + localizeCoreLiveStatus(s) + suffix
}

func localizeCoreLiveStatus(status string) string {
	switch strings.TrimSpace(status) {
	case "", "Thinking…", "Thinking...":
		return T("Thinking…")
	case "Generating…", "Generating...":
		return T("Generating…")
	case "Reading file…", "Reading file...":
		return T("Reading file…")
	case "Reading files…", "Reading files...":
		return T("Reading files…")
	case "Editing file…", "Editing file...":
		return T("Editing file…")
	case "Editing files…", "Editing files...":
		return T("Editing files…")
	case "Writing file…", "Writing file...":
		return T("Writing file…")
	case "Running command…", "Running command...":
		return T("Running command…")
	case "Running commands…", "Running commands...":
		return T("Running commands…")
	case "Searching…", "Searching...":
		return T("Searching…")
	case "Searching files…", "Searching files...":
		return T("Searching files…")
	case "Listing directory…", "Listing directory...":
		return T("Listing directory…")
	case "Calling MCP tool…", "Calling MCP tool...":
		return T("Calling MCP tool…")
	case "Managing tasks…", "Managing tasks...":
		return T("Managing tasks…")
	case "Checking tasks…", "Checking tasks...":
		return T("Checking tasks…")
	case "Working…", "Working...":
		return T("Working…")
	case "Loading…", "Loading...":
		return T("Loading…")
	case "Starting…", "Starting...":
		return T("Starting…")
	default:
		return strings.TrimSpace(status)
	}
}

// thinkingRow says what the agent is currently doing as its reply streams.
func thinkingRow(status string) ggui.Widget {
	return widget.Row(ui.Spinner().Size(13).PauseWhenUnfocused(true), muted(widget.Text(liveStatusLabel(status)).Size(12.5))).Gap(8).Align(widget.AlignCenter)
}

// stringField finds the string fields of JSON that may stop short: each
// field's name, and its value so far.
var stringField = regexp.MustCompile(`"(\w+)"\s*:\s*"((?:[^"\\]|\\.)*)`)

// argsPreview is what a tool call's arguments, as far as they have
// streamed, say it does, as its row says once logged (agent.Detail).
func argsPreview(args string) string {
	fields := map[string]any{}
	for _, m := range stringField.FindAllStringSubmatch(args, -1) {
		raw := strings.TrimSuffix(m[2], `\`) // an escape cut in two
		if v, err := strconv.Unquote(`"` + raw + `"`); err == nil {
			fields[m[1]] = v
		} else {
			fields[m[1]] = raw
		}
	}
	return agent.Detail("", fields)
}

// Package transcript reads native agent logs without interpreting terminal
// redraws as conversation. It never writes logs or starts an agent.
package transcript

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

const maxRead = 2 << 20

// maxText caps a message's text and a call's result, each.
const maxText = 32 << 10

var errUnsupported = errors.New("agent has no native conversation")

// Read reads the conversation bound to info's ID. A log the agent has not
// written yet yields the ID without messages.
func Read(ctx context.Context, info *protocol.SessionInfo, env map[string]string) (*protocol.Chat, error) {
	a, ok := logsOf(info.GetAgent())
	out := &protocol.Chat{Supported: ok}
	if !ok || info.GetConversationId() == "" {
		return out, nil
	}
	if !agent.ValidID.MatchString(info.GetConversationId()) {
		return out, errors.New("invalid conversation ID")
	}
	out.Conversation = info.GetConversationId()
	path, err := Locate(ctx, info, env)
	if err != nil || path == "" {
		return out, err
	}
	if _, ok := logProject(path, a, info.GetProject()); !ok {
		return out, nil
	}
	w, err := readWindow(path, a, Span{})
	w.fill(out)
	if err == nil {
		out.Agents = newSubAgents(a).Read(path, out.Messages)
	}
	return out, err
}

// newSubAgents follows the subagents of a conversation of a's, which finds
// none for an agent whose calls start none.
func newSubAgents(a agent.Logs) agent.SubAgentScan {
	if s, ok := a.(agent.SubAgents); ok {
		return s.NewSubAgents()
	}
	return noSubAgents{}
}

type noSubAgents struct{}

func (noSubAgents) Read(string, []*protocol.ChatMessage) []*protocol.SubAgent { return nil }

// logProject reads a log's identity and reports whether it is a usable
// conversation of project.
func logProject(path string, a agent.Logs, project string) (string, bool) {
	id, cwd := metadata(path, a)
	return id, id != "" && agent.ValidID.MatchString(id) && samePath(cwd, project)
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if p, err := filepath.EvalSymlinks(a); err == nil {
		a = p
	}
	if p, err := filepath.EvalSymlinks(b); err == nil {
		b = p
	}
	return pathKey(a, runtime.GOOS) == pathKey(b, runtime.GOOS)
}

// pathKey is path as two names of one folder compare on goos: on Windows,
// whose names ignore case, without the \\?\ a native program's own
// paths may carry, as Codex's may.
func pathKey(path, goos string) string {
	if goos != "windows" {
		return filepath.Clean(path)
	}
	path = strings.TrimPrefix(path, `\\?\`)
	return strings.ToLower(filepath.Clean(path))
}

func metadata(path string, a agent.Logs) (string, string) {
	id, cwd, _ := scanLog(path, a)
	return id, cwd
}

// identities remembers the identity records already read. A log only grows,
// so its identity holds while it is the same file and has not shrunk, and
// the tracker asks about the same logs every few seconds.
var identities struct {
	sync.Mutex
	logs map[string]identity // a log's path to its identity: no log is two agents'
}

type identity struct {
	stat    os.FileInfo
	id, cwd string
	created time.Time
}

// scanLog is a log's identity record: its native ID, working directory and
// creation time.
func scanLog(path string, a agent.Logs) (string, string, time.Time) {
	if err := homefs.CheckConfined(path); err != nil {
		return "", "", time.Time{}
	}
	stat, err := homefs.Stat(path)
	if err != nil {
		return "", "", time.Time{}
	}
	identities.Lock()
	known, ok := identities.logs[path]
	identities.Unlock()
	if ok && os.SameFile(known.stat, stat) && stat.Size() >= known.stat.Size() {
		return known.id, known.cwd, known.created
	}
	id, cwd, created := readIdentity(path, a)
	if id != "" {
		identities.Lock()
		// Bounded: a history scan may pass over every log there is.
		if len(identities.logs) >= 1024 {
			identities.logs = nil
		}
		if identities.logs == nil {
			identities.logs = map[string]identity{}
		}
		identities.logs[path] = identity{stat, id, cwd, created}
		identities.Unlock()
	}
	return id, cwd, created
}

func readIdentity(path string, a agent.Logs) (id, cwd string, created time.Time) {
	if f, ok := a.(agent.Folders); ok {
		return f.Whose(path)
	}
	f, err := homefs.Open(path)
	if err != nil {
		return "", "", time.Time{}
	}
	defer f.Close()
	// The identity is in the log's first records: those that start in its
	// first maxRead bytes are read, each whole, however long.
	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()
	for at := int64(0); at < maxRead; {
		line, err := agent.ReadRecord(reader, &long)
		if n, ok := agent.SkippedRecord(err); ok {
			at += n
			continue
		}
		if len(line) > 0 {
			if id, cwd, created, done := a.Identity(line); done {
				return id, cwd, created
			}
		}
		if err != nil {
			break
		}
		at += int64(len(line))
	}
	return "", "", time.Time{}
}

// Span is the part of a log a read takes its messages from: the records
// from After up to Before, byte offsets at records' starts. Before 0 is the
// log's end and After 0 its beginning, so the zero Span is the latest
// messages. A read keeps the latest of what it finds, as many as a poll can
// send.
type Span struct{ After, Before int64 }

// window is a read of a log's messages: from start, the byte offset of the
// first message's record, or of the read itself when nothing it read was
// left out, so a read up to start finds what comes before.
type window struct {
	messages  []*protocol.ChatMessage
	start     int64
	truncated bool // older messages or long content left out
}

// fill gives chat the window's messages.
func (w window) fill(chat *protocol.Chat) {
	chat.Messages, chat.Start, chat.Truncated = w.messages, w.start, w.truncated
}

func readWindow(path string, a agent.Logs, span Span) (window, error) {
	tools, _ := a.(agent.Tools)
	return readLog(path, a.NewDecoder, tools, span)
}

// readLog reads span of the log at path with decoders from newDec, as
// readWindow does.
func readLog(path string, newDec func() agent.Decoder, tools agent.Tools, span Span) (window, error) {
	r := logRead{newDec: newDec, tools: tools}
	err := r.read(path, span)
	return r.window(), err
}

// logRead is a read of a log under way: the messages it keeps so far and
// where it stopped, so a read of the log grown since goes on from there
// with the same decoder, as one read of it all would, rather than
// decoding the latest maxRead of it again.
type logRead struct {
	newDec func() agent.Decoder // a decoder for a read from a record's start
	dec    agent.Decoder        // the read's
	tools  agent.Tools

	begun     bool
	pos       int64 // where the next record starts
	start     int64 // where the read began, at a record's start
	truncated bool

	messages []*protocol.ChatMessage
	offsets  []int64 // the start of each message's record
	// A tool call's ID to its place in messages, counting the dropped ones,
	// so dropping never has to move the places.
	calls   map[string]int
	dropped int
	// handed is how many of the first messages the last window gave out,
	// which callers share: one of them, or the slice holding them, is
	// changed only as a copy.
	handed int
	shared bool // messages' backing array is a window's
}

// read reads on to span's end, from where the last read stopped or, the
// first time, from as far back as a poll can send.
func (r *logRead) read(path string, span Span) error {
	if err := homefs.CheckConfined(path); err != nil {
		return err
	}
	f, err := homefs.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	end := stat.Size()
	if span.Before > 0 {
		end = min(span.Before, end)
	}
	if r.begun {
		return r.readOn(f, end)
	}
	// A span from inside a record starts at the next.
	after, err := nextStart(f, 0, max(span.After, 0), end)
	if err != nil {
		return err
	}
	// A window whose records show nothing, as an agent's bookkeeping after
	// a long record may not, reaches further back, twice as far each time,
	// until it shows a message or holds all of the span.
	for budget := int64(maxRead); ; budget *= 2 {
		begin, err := windowStart(f, after, end, budget)
		if err != nil {
			return err
		}
		*r = logRead{newDec: r.newDec, dec: r.newDec(), tools: r.tools, begun: true, pos: begin, start: begin, truncated: begin > after}
		if err := r.readOn(f, end); err != nil || len(r.messages) > 0 || begin <= after {
			return err
		}
	}
}

// readOn reads f's records from where the read stopped up to end.
func (r *logRead) readOn(f *os.File, end int64) error {
	if end <= r.pos {
		return nil
	}
	if _, err := f.Seek(r.pos, io.SeekStart); err != nil {
		return err
	}
	reader := agent.BorrowReader(io.LimitReader(f, end-r.pos))
	var long []byte // a record longer than reader's buffer, put together
	defer func() { agent.GiveBack(reader, long) }()
	for {
		line, err := agent.ReadRecord(reader, &long)
		if n, ok := agent.SkippedRecord(err); ok {
			r.pos += n
			r.truncated = true
			continue
		}
		// The writer may be in the middle of a record. Wait for the next poll.
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		at := r.pos
		r.pos += int64(len(line))
		r.add(at, r.dec.Line(line))
	}
}

// windowStart is where a read of the records in [after, end) begins, at
// a record's start: the first within budget of the end of the last
// complete record. When that record alone is longer, the window is it and
// up to budget before it, so a read always has a record to show and a
// read up to where it began always goes further back. A record longer
// than agent.MaxRecord, which no read keeps, counts for none: the window
// is then what comes before it, the read passing over it.
func windowStart(f io.ReaderAt, after, end, budget int64) (int64, error) {
	stop, err := lineStart(f, after, end) // a record still being written counts for none
	if err != nil {
		return 0, err
	}
	for stop > after {
		begin := max(stop-budget, after)
		next, err := nextStart(f, after, begin, stop)
		if err != nil || next < stop {
			return next, err
		}
		// No record starts in [begin, stop): the last reaches back past
		// begin, and nothing before begin-1 ends it.
		last, err := lineStart(f, after, begin-1)
		if err != nil {
			return 0, err
		}
		if stop-last > agent.MaxRecord {
			stop = last
			continue
		}
		return nextStart(f, after, max(last-budget, after), last)
	}
	return after, nil
}

// nextStart is the start of the first record at or past at, which is
// after a record's start, or stop, past at, when none starts before it.
func nextStart(f io.ReaderAt, after, at, stop int64) (int64, error) {
	if at <= after {
		return after, nil
	}
	// A record starts at at when the byte before it ends one.
	reader := agent.BorrowReader(io.NewSectionReader(f, at-1, stop-at+1))
	defer agent.GiveBack(reader, nil)
	n, err := agent.SkipRecord(reader)
	if err == io.EOF {
		return stop, nil
	}
	if err != nil {
		return 0, err
	}
	return at - 1 + n, nil
}

// lineStart is where the line holding the byte before at starts: past the
// last newline in [after, at), or after, a record's start, for none. Read
// backward a piece at a time, however long the line.
func lineStart(f io.ReaderAt, after, at int64) (int64, error) {
	var buf []byte
	for at > after {
		if buf == nil {
			buf = make([]byte, min(64<<10, at-after))
		}
		piece := buf[:min(int64(len(buf)), at-after)]
		if n, err := f.ReadAt(piece, at-int64(len(piece))); n < len(piece) {
			return 0, cmp.Or(err, io.ErrUnexpectedEOF)
		}
		if i := bytes.LastIndexByte(piece, '\n'); i >= 0 {
			return at - int64(len(piece)) + int64(i) + 1, nil
		}
		at -= int64(len(piece))
	}
	return after, nil
}

// add keeps the messages decoded from the record at at.
func (r *logRead) add(at int64, parsed []*protocol.ChatMessage) {
	for _, m := range parsed {
		for _, s := range []*string{&m.Text, &m.Result} {
			if len(*s) > maxText {
				*s = trimUTF8(*s, maxText) + "\n…"
				r.truncated = true
			}
		}
		// A result belongs to the call it answers: one row in the chat
		// rather than a second line of loose output.
		if m.GetRole() == "tool" && m.GetOutput() && m.GetId() != "" {
			if i, ok := r.calls[m.GetId()]; ok && i >= r.dropped {
				call := r.own(i - r.dropped)
				call.Result, call.Error, call.ExitCode, call.Pending = m.GetText(), m.GetError(), m.ExitCode, false
				call.Detail = cmp.Or(call.GetDetail(), m.GetDetail())
				call.Images = append(call.Images, m.GetImages()...)
				if call.GetAt() > 0 && m.GetAt() >= call.GetAt() {
					call.Took = m.GetAt() - call.GetAt()
				}
				if r.tools != nil {
					// What the call's tool gave back, out of what the agent
					// wrapped it in.
					result, exit := r.tools.Output(call.GetKind(), call.GetResult())
					call.Result = result
					if exit >= 0 {
						call.ExitCode = new(int32(exit))
					}
				}
				continue
			}
		}
		if m.GetRole() == "tool" && !m.GetOutput() && m.GetId() != "" {
			if r.calls == nil {
				r.calls = map[string]int{}
			}
			r.calls[m.GetId()] = r.dropped + len(r.messages)
			m.Pending = m.GetResult() == "" // a call read with its result is done
		}
		r.messages = append(r.messages, m)
		r.offsets = append(r.offsets, at)
	}
	if len(parsed) > 0 {
		r.trim()
	}
}

// own is messages[i], to be changed: a copy of it, in a copy of the
// slice, when a window gave them out.
func (r *logRead) own(i int) *protocol.ChatMessage {
	if i >= r.handed {
		return r.messages[i]
	}
	if r.shared {
		r.messages, r.shared = slices.Clone(r.messages), false
	}
	m := proto.CloneOf(r.messages[i])
	r.messages[i] = m
	return m
}

// trim keeps the window small enough to send, dropping the oldest
// messages. The messages of one record go together, so the window starts
// at a record and a read up to there ends at it. The latest record's stay
// however many they are, so a window is never left empty by its own
// record and a read before it always goes back.
//
// The text the messages hold is added up anew each time: a message changes
// once it is kept, as a call does by its result, which may come again.
func (r *logRead) trim() {
	size := 0
	for _, m := range r.messages {
		size += textLen(m)
	}
	for len(r.messages) > 0 && r.offsets[0] != r.offsets[len(r.offsets)-1] && (len(r.messages) > 200 || size > 512<<10) {
		gone := r.offsets[0]
		for len(r.messages) > 0 && r.offsets[0] == gone {
			size -= textLen(r.messages[0])
			r.messages, r.offsets = r.messages[1:], r.offsets[1:]
			r.dropped++
			r.handed = max(r.handed-1, 0)
		}
	}
	// The calls of dropped messages can no longer be answered.
	if len(r.calls) > 2*len(r.messages)+64 {
		maps.DeleteFunc(r.calls, func(_ string, i int) bool { return i < r.dropped })
	}
}

// textLen is the text of m a window is bounded by.
func textLen(m *protocol.ChatMessage) int { return len(m.GetText()) + len(m.GetResult()) }

// window is what the read keeps, for callers to share.
func (r *logRead) window() window {
	r.handed, r.shared = len(r.messages), true
	w := window{messages: r.messages, start: r.start, truncated: r.truncated}
	if r.dropped > 0 {
		w.truncated, w.start = true, r.pos
		if len(r.offsets) > 0 {
			w.start = r.offsets[0]
		}
	}
	return w
}

func trimUTF8(s string, n int) string {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Upgrade structures the tool messages of an older daemon, which sent a call
// as "Name\n<arguments>" and its result as loose text, and names the kinds
// of tool a daemon before drivers left unnamed, so a front-end only ever
// reads one form.
func Upgrade(chat *protocol.Chat) {
	for i, m := range chat.GetMessages() {
		if m.GetRole() != "tool" || m.GetTool() != "" || m.GetOutput() || m.GetResult() != "" {
			continue
		}
		if head, rest, ok := strings.Cut(m.GetText(), "\n"); ok && head != "" && !strings.ContainsAny(head, " \t{}[]\"'") {
			rest = strings.TrimSpace(rest)
			var raw json.RawMessage
			if rest == "" || json.Unmarshal([]byte(rest), &raw) == nil {
				chat.Messages[i] = agent.ToolCall("", head, raw)
				continue
			}
		}
		chat.Messages[i] = &protocol.ChatMessage{Role: "tool", Text: m.GetText(), Output: true}
	}
	// A daemon before drivers sent the tools' arguments and results as its
	// agent wrote them: they are read here as the first driver that knows
	// the tool reads them.
	for _, m := range chat.GetMessages() {
		if m.GetRole() != "tool" || m.GetTool() == "" || m.GetKind() != "" || m.GetOutput() {
			continue
		}
		tools, kind := anyTools(m.GetTool())
		if tools == nil {
			continue
		}
		raw := json.RawMessage(m.GetText())
		if !json.Valid(raw) {
			raw, _ = json.Marshal(m.GetText())
		}
		read := agent.Call(tools, m.GetId(), m.GetTool(), raw)
		m.Kind, m.Text, m.Detail, m.Questions = cmp.Or(read.GetKind(), kind), read.GetText(), read.GetDetail(), read.GetQuestions()
		if m.GetResult() != "" {
			var exit int
			if m.Result, exit = tools.Output(m.GetKind(), m.GetResult()); exit >= 0 {
				m.ExitCode = new(int32(exit))
			}
		}
	}
	for _, a := range chat.GetAgents() {
		if a.GetTool() != "" && a.GetToolKind() == "" {
			_, a.ToolKind = anyTools(a.GetTool())
		}
	}
}

// anyTools is the tools of the first agent that knows the tool name, and
// what the tool does.
func anyTools(name string) (agent.Tools, string) {
	for _, d := range registry.All() {
		if t, ok := d.(agent.Tools); ok {
			if kind, _ := t.Tool(name, nil); kind != "" {
				return t, kind
			}
		}
	}
	return nil, ""
}

// Verify reports whether a bound log is present and carries the session's
// conversation ID, without reading its messages.
func Verify(info *protocol.SessionInfo, path string) error {
	a, ok := logsFor(info.GetAgent(), path)
	return verify(a, ok, info, path)
}

// verify is Verify with the agent's logs looked up, ok false for none.
func verify(a agent.Logs, ok bool, info *protocol.SessionInfo, path string) error {
	if !ok {
		return errUnsupported
	}
	if err := homefs.CheckConfined(path); err != nil {
		return err
	}
	if id, _ := metadata(path, a); id != info.GetConversationId() {
		return fmt.Errorf("conversation log identity does not match session")
	}
	return nil
}

// ReadBound reads span of a daemon-verified path, including rollout names
// that carry a separate file ID. A missing or replaced bound log is an
// error.
func ReadBound(info *protocol.SessionInfo, path string, span Span) (*protocol.Chat, error) {
	a, ok := logsFor(info.GetAgent(), path)
	out := &protocol.Chat{Supported: ok, Conversation: info.GetConversationId()}
	if err := verify(a, ok, info, path); err != nil {
		return out, err
	}
	w, err := readWindow(path, a, span)
	w.fill(out)
	if err == nil {
		var scan usageScan
		out.Usage = scan.read(path, a)
		out.Agents = newSubAgents(a).Read(path, out.Messages)
	}
	return out, err
}

// ReadAgent reads span of the log at path of one of the session's
// subagents, which the session's own read found: its messages alone, read
// as the driver reads a subagent's log.
func ReadAgent(info *protocol.SessionInfo, path string, span Span) (*protocol.Chat, error) {
	a, ok := logsFor(info.GetAgent(), path)
	out := &protocol.Chat{Supported: ok, Conversation: info.GetConversationId()}
	if !ok {
		return out, nil
	}
	newDec := a.NewDecoder
	if sub, ok := a.(agent.SubAgentLogs); ok {
		newDec = sub.NewAgentDecoder
	}
	tools, _ := a.(agent.Tools)
	w, err := readLog(path, newDec, tools, span)
	w.fill(out)
	return out, err
}

// Cache keeps the last read of a bound log, so polling a log that has not
// changed costs one stat.
type Cache struct {
	mu      sync.Mutex
	stat    os.FileInfo
	chat    *protocol.Chat // shared with every caller, which must not change it
	live    *logRead       // the read chat came from, which a poll goes on with
	usage   usageScan
	agents  agent.SubAgentScan // nil until a read
	omp     *ompJournal
	ompLeaf ompLiveLeaf
	// subs are the latest reads of the subagents' logs, by log path.
	subs map[string]subRead
	// readAt is when the cache was last read from (see Forget).
	readAt time.Time
}

// Forget lets go of the conversation read, and its subagents', when
// nobody read it since idle ago, and reports whether it did: a session's
// conversation is followed for as long as it runs, and a front-end reads
// the one it shows. The next read reads the log again. The usage and the
// subagents found are kept, as they are scanned on from where they stopped.
func (c *Cache) Forget(idle time.Duration, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chat == nil || c.live == nil && c.subs == nil && c.omp == nil || now.Sub(c.readAt) < idle {
		return false
	}
	c.stat, c.live, c.subs, c.omp = nil, nil, nil, nil
	// The conversation's ID stays, which the subagents' scan is kept by.
	c.chat = &protocol.Chat{Conversation: c.chat.GetConversation()}
	return true
}

// subRead is a subagent's log as last read.
type subRead struct {
	stat os.FileInfo
	chat *protocol.Chat
}

// Agent is the subagent id of the conversation as last read, nil for one
// it does not list.
func (c *Cache) Agent(id string) *protocol.SubAgent {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.chat.GetAgents() {
		if a.GetId() == id {
			return a
		}
	}
	return nil
}

// ReadAgent is ReadAgent, its latest messages answered from the cache
// while the subagent's log is unchanged. The reply is shared, and must not
// be changed.
func (c *Cache) ReadAgent(info *protocol.SessionInfo, path string, span Span) (*protocol.Chat, error) {
	c.touch()
	if err := homefs.CheckConfined(path); err != nil {
		return nil, err
	}
	if span != (Span{}) {
		return ReadAgent(info, path, span)
	}
	stat, err := homefs.Stat(path)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	r, ok := c.subs[path]
	c.mu.Unlock()
	if ok && os.SameFile(r.stat, stat) && r.stat.Size() == stat.Size() && r.stat.ModTime().Equal(stat.ModTime()) {
		return r.chat, nil
	}
	chat, err := ReadAgent(info, path, span)
	if err == nil {
		c.mu.Lock()
		if c.subs == nil {
			c.subs = map[string]subRead{}
		}
		c.subs[path] = subRead{stat: stat, chat: chat}
		c.mu.Unlock()
	}
	return chat, err
}

// readSpan is ReadBound of an earlier span, read as asked, with the usage
// and the subagents the cache keeps scanning as the log grows: a page read
// would otherwise scan the whole log and every subagent's again.
func (c *Cache) readSpan(info *protocol.SessionInfo, path string, span Span) (*protocol.Chat, error) {
	a, ok := logsFor(info.GetAgent(), path)
	out := &protocol.Chat{Supported: ok, Conversation: info.GetConversationId()}
	if err := verify(a, ok, info, path); err != nil {
		return out, err
	}
	w, err := readWindow(path, a, span)
	w.fill(out)
	if err == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.agents == nil || c.chat.GetConversation() != info.GetConversationId() {
			c.agents = newSubAgents(a) // another conversation's
		}
		out.Usage = c.usage.read(path, a)
		out.Agents = c.agents.Read(path, out.Messages)
	}
	return out, err
}

// ReadBound is ReadBound of the latest messages, answered from the cache
// while the log is the same file, unchanged, and still bound to the same
// conversation. An earlier span does not change, so it is read as asked.
func (c *Cache) ReadBound(info *protocol.SessionInfo, path string, span Span) (*protocol.Chat, error) {
	c.touch()
	if span != (Span{}) {
		return c.readSpan(info, path, span)
	}
	stat, statErr := homefs.Stat(path)
	if statErr == nil {
		statErr = homefs.CheckConfined(path)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := logsFor(info.GetAgent(), path)
	if statErr == nil && c.stat != nil && c.chat.GetConversation() == info.GetConversationId() && os.SameFile(c.stat, stat) &&
		c.stat.Size() == stat.Size() && c.stat.ModTime().Equal(stat.ModTime()) {
		// A subagent works in a log of its own while the session's is
		// quiet: the agents are read again while one is running.
		if slices.ContainsFunc(c.chat.GetAgents(), (*protocol.SubAgent).GetRunning) {
			if agents := c.agents.Read(path, c.chat.GetMessages()); !slices.EqualFunc(agents, c.chat.GetAgents(), protocol.Same) {
				c.chat = withAgents(c.chat, agents)
			}
		}
		return c.chat, nil
	}
	chat := &protocol.Chat{Supported: ok, Conversation: info.GetConversationId()}
	err := verify(a, ok, info, path)
	if err == nil && (c.agents == nil || c.chat.GetConversation() != info.GetConversationId()) {
		c.agents = newSubAgents(a) // another conversation's
	}
	if err == nil {
		// The same log grown: read on from where the last read stopped.
		if c.live == nil || c.stat == nil || statErr != nil || c.chat.GetConversation() != info.GetConversationId() ||
			!os.SameFile(c.stat, stat) || stat.Size() < c.stat.Size() {
			tools, _ := a.(agent.Tools)
			c.live = &logRead{newDec: a.NewDecoder, tools: tools}
		}
		err = c.live.read(path, Span{})
		c.live.window().fill(chat)
	}
	if err == nil {
		chat.Usage = c.usage.read(path, a)
		chat.Agents = c.agents.Read(path, chat.Messages)
	}
	if err == nil && statErr == nil {
		c.stat, c.chat = stat, chat
	} else {
		c.stat, c.live = nil, nil
	}
	return chat, err
}

// touch notes a read, which keeps the cache from Forget.
func (c *Cache) touch() {
	c.mu.Lock()
	c.readAt = time.Now()
	c.mu.Unlock()
}

// withAgents is chat with other agents. chat is shared, so it is copied,
// all but the agents; a field Chat gains is copied here too.
func withAgents(chat *protocol.Chat, agents []*protocol.SubAgent) *protocol.Chat {
	return &protocol.Chat{
		Supported: chat.GetSupported(), Conversation: chat.GetConversation(), Messages: chat.GetMessages(),
		Truncated: chat.GetTruncated(), Start: chat.GetStart(), Usage: chat.GetUsage(), Agents: agents,
	}
}

// ReadUsage is a daemon-verified log's usage alone, read on from where the
// cache's last read of it stopped.
func (c *Cache) ReadUsage(info *protocol.SessionInfo, path string) (*protocol.Usage, error) {
	a, ok := logsFor(info.GetAgent(), path)
	if err := verify(a, ok, info, path); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage.read(path, a), nil
}

// logPaths lists an agent's logs that may be conversation id's, every
// one for id "".
func logPaths(a agent.Logs, env map[string]string, id string) ([]string, error) {
	name := "*.jsonl"
	if id != "" {
		name = "*" + id + name
	}
	return filepath.Glob(logGlob(a, a.Place().Root(env), cmp.Or(id, "*"), name))
}

// logGlob is the glob of conversation id's logs under root: in its folder,
// for an agent that keeps one, else those named name.
func logGlob(a agent.Logs, root, id, name string) string {
	if f, ok := a.(agent.Folders); ok {
		return f.LogPath(root, id)
	}
	return a.Place().Pattern(root, name)
}

// LogOf reports whether path is where agent writes conversation id's log
// under env, whether or not it has written it yet: a path an agent reports
// is trusted no further than that. The root may be named through a link.
func LogOf(name string, env map[string]string, id, path string) bool {
	a, ok := logsOf(name)
	if !ok || !agent.ValidID.MatchString(id) || !filepath.IsAbs(path) {
		return false
	}
	if _, folders := a.(agent.Folders); !folders && a.LogName(id) == "" {
		return false
	}
	path = filepath.Clean(path)
	root := a.Place().Root(env)
	roots := []string{root}
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != root {
		roots = append(roots, resolved)
	}
	if !slices.ContainsFunc(roots, func(root string) bool {
		match, err := filepath.Match(logGlob(a, root, id, a.LogName(id)), path)
		return err == nil && match
	}) {
		return false
	}
	return homefs.CheckConfined(path) == nil
}

// ExpectedLogPath returns the canonical transcript path for conversation id
// under env when the agent's driver keeps conversations at deterministic
// folder paths (agent.Folders), or "" otherwise.
func ExpectedLogPath(name string, env map[string]string, id string) string {
	a, ok := logsOf(name)
	if !ok || !agent.ValidID.MatchString(id) {
		return ""
	}
	folders, ok := a.(agent.Folders)
	if !ok {
		return ""
	}
	root := a.Place().Root(env)
	if root == "" {
		return ""
	}
	p := filepath.Clean(folders.LogPath(root, id))
	if !filepath.IsAbs(p) || homefs.CheckConfined(p) != nil {
		return ""
	}
	return p
}

// Locate finds a known native ID without depending on a rollout filename.
func Locate(ctx context.Context, info *protocol.SessionInfo, env map[string]string) (string, error) {
	a, ok := logsOf(info.GetAgent())
	// The ID goes into the glob, so only a valid one may.
	if !ok || !agent.ValidID.MatchString(info.GetConversationId()) {
		return "", nil
	}
	paths, err := logPaths(a, env, info.GetConversationId())
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		id, _ := metadata(path, a)
		if id == info.GetConversationId() {
			return path, nil
		}
	}
	return "", nil
}

// Recover is a one-time migration for launches saved before native IDs were
// recorded. Only one unclaimed log created during that launch can be adopted;
// ambiguous history is never replaced with a fresh conversation.
func Recover(ctx context.Context, info *protocol.SessionInfo, env map[string]string, claimed map[string]bool) (string, string, error) {
	a, ok := logsOf(info.GetAgent())
	if !ok {
		return "", "", errUnsupported
	}
	paths, err := logPaths(a, env, "")
	if err != nil {
		return "", "", err
	}
	var foundID, foundPath string
	projectLogs := false
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		id, cwd, created := scanLog(path, a)
		if id == "" || !agent.ValidID.MatchString(id) || claimed[id] || !samePath(cwd, info.GetProject()) {
			continue
		}
		projectLogs = true
		if created.IsZero() || created.Before(protocol.TimeOf(info.GetStartedAt()).Add(-2*time.Second)) {
			continue
		}
		if foundID != "" && foundID != id {
			return "", "", fmt.Errorf("cannot identify the original conversation for this older saved session: multiple logs match")
		}
		foundID, foundPath = id, path
	}
	if foundID == "" && projectLogs {
		return "", "", fmt.Errorf("cannot identify the original conversation for this older saved session; no log matches its launch time")
	}
	return foundID, foundPath, nil
}

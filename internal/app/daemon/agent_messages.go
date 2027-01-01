package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
	"github.com/ironpark/mako/pkg/fsutil"
)

const maxAgentMessage = 32 << 10
const maxAgentInbox = 256
const maxAgentHistory = 200 // per project at either end, independently of inbox acknowledgement
const maxTotalAgentHistory = 500
const maxAgentHistoryBytes = 512 << 10
const maxAgentHistoryAge = 7 * 24 * time.Hour
const agentMessagesFlushDebounce = 150 * time.Millisecond
const agentMessageFileVersion = 2

type agentMessageRecord struct {
	Message agentMessage `json:"message"`
	// Project is the project the message was sent in, and ToProject the
	// recipient's when that is another: a lead and its team may be of two.
	Project   string `json:"project,omitempty"`
	ToProject string `json:"to_project,omitempty"`
	State     string `json:"state"`
	LocalOnly bool   `json:"local_only,omitempty"`
	Stamped   bool   `json:"stamped,omitempty"`
	// Unasked says the message was the sender's own word when it was left:
	// an agent's that the recipient had neither started nor written to, so
	// that the user is not waiting on it through the recipient.
	Unasked bool `json:"unasked,omitempty"`
}

// in reports whether either end of the message is in project.
func (r agentMessageRecord) in(project string) bool {
	return r.Project == project || r.ToProject != "" && r.ToProject == project
}

// projectOf is the project of the message's end that session id is.
func (r agentMessageRecord) projectOf(id string) string {
	if r.Message.To == id {
		return cmp.Or(r.ToProject, r.Project)
	}
	return r.Project
}

// messageEnds is the projects of a message's sender and recipient.
type messageEnds struct {
	from, to string
	fromName string // the sender's as the user knows it
	// link is the user's permission a message goes by, nil where it needs none.
	link *messageLink
	hold string // agentMessage.Hold
}

// messageLink is the user's permission a message went to another project by
// (project_links.go): the entry of the workspace for the pair of projects, and
// when that was last taken back as the message was let through. Taken back
// later, it takes with it what no agent has been given yet.
type messageLink struct {
	Key     string   `json:"key"`
	Removed crdt.HLC `json:"removed,omitzero"`
}

type agentMessage struct {
	ID   uint64 `json:"id"`
	From string `json:"from"`
	// FromProject names the sender's project when the recipient is of
	// another, as it was called when the message was sent.
	FromProject string    `json:"from_project,omitempty"`
	To          string    `json:"to"`
	Text        string    `json:"text"`
	Created     time.Time `json:"created_at"`
	// Note is Mako's own word about the agent From, not one it sent.
	Note bool `json:"note,omitempty"`
	// Event is the user's action on a block the agent shows, from the
	// window (From is windowSender): one line of JSON (agentstore.Event).
	Event bool `json:"event,omitempty"`
	// State is the delivery state ("pending", "delivered", "uncertain",
	// "acknowledged", "relayed", "removed") populated on history queries.
	State string `json:"state,omitempty"`
	// ApprovalID is the card a message held for the user's answer waits on.
	ApprovalID string `json:"approval_id,omitempty"`
	// Link and Hold are the store's own, and not given out. Hold names a message
	// that waited for the user's answer, the same each time it is sent: a daemon
	// that ended before it knew the message went sends it again.
	Link *messageLink `json:"link,omitempty"`
	Hold string       `json:"hold,omitempty"`
}

// given is msg as it is given out.
func (msg agentMessage) given() agentMessage {
	msg.Link, msg.Hold = nil, ""
	return msg
}

// windowSender is who an event on an agent's block is from.
const windowSender = "window"

// userSender is who a message the user sent from a front-end is from.
const userSender = "user"

type messageFile struct {
	Version int                       `json:"version,omitempty"`
	Next    uint64                    `json:"next_id"`
	Inboxes map[string][]agentMessage `json:"inboxes"`
	History []agentMessageRecord      `json:"history,omitempty"`
	// Offers are the messages at the head of an inbox that a hook of its
	// agent replied with, and the agent may have.
	Offers map[string]messageOffer `json:"offers,omitempty"`
	// Contacts are the agents each session wrote to, which the history,
	// kept short, forgets.
	Contacts map[string][]string `json:"contacts,omitempty"`
}

// addContact has msg's sender know its recipient, if an agent wrote it. The
// slices are shared with other copies of f, and never written to.
func (f *messageFile) addContact(msg agentMessage) {
	if !msg.fromAgent() || slices.Contains(f.Contacts[msg.From], msg.To) {
		return
	}
	if f.Contacts == nil {
		f.Contacts = map[string][]string{}
	}
	f.Contacts[msg.From] = append(slices.Clip(f.Contacts[msg.From]), msg.To)
}

// fromAgent reports whether msg is an agent's word: not the user's, a
// plugin's or Mako's.
func (msg agentMessage) fromAgent() bool {
	return !msg.Note && !msg.Event && msg.From != userSender && fromPlugin(msg.From) == ""
}

// proto is msg as the wire carries it, in state.
func (msg agentMessage) proto(state string) *protocol.AgentMessage {
	return &protocol.AgentMessage{Id: msg.ID, FromSessionId: msg.From, ToSessionId: msg.To, Text: msg.Text, CreatedAt: protocol.Time(msg.Created), State: state, Note: msg.Note, Event: msg.Event}
}

// agentMessageOf is the message the wire carries as m.
func agentMessageOf(m *protocol.AgentMessage) agentMessage {
	return agentMessage{ID: m.GetId(), From: m.GetFromSessionId(), To: m.GetToSessionId(), Text: m.GetText(), Created: protocol.TimeOf(m.GetCreatedAt())}
}

// checkAgentText says what is wrong with text as a message, nil if nothing.
func checkAgentText(text string) error {
	if strings.TrimSpace(text) == "" || len(text) > maxAgentMessage {
		return fmt.Errorf("text must be non-empty and at most %d bytes", maxAgentMessage)
	}
	return nil
}

// sessionNames are the names peer's session has and had.
func (d *Daemon) sessionNames(peer *agentPeer) []string {
	names := []string{peer.session.Info().GetName()}
	if rec, ok := d.storeSessions().Get(peer.id); ok {
		names = append(append(names, rec.Meta.Name), rec.Meta.FormerNames...)
	}
	return names
}

// openerQuotes are the marks an agent puts round a session's name.
var openerQuotes = [][2]string{{`"`, `"`}, {"“", "”"}, {"'", "'"}, {"‘", "’"}, {"`", "`"}, {"**", "**"}}

// trimSenderOpener is text without an opening such as `From "Fix the parser".`
// that gives one of the sender's own names. Mako heads each message with the
// sender's current name, while an agent may go on writing one it had before a
// rename. Only a quoted name that a period, colon or line break ends is taken
// for an opener: anything else may be part of what the message says.
func trimSenderOpener(text string, names []string) string {
	rest, ok := cutPrefixFold(strings.TrimLeftFunc(text, unicode.IsSpace), "from ")
	if !ok {
		return text
	}
	for _, noun := range []string{"session ", "agent "} {
		if after, ok := cutPrefixFold(rest, noun); ok {
			rest = after
			break
		}
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		for _, q := range openerQuotes {
			after, ok := cutPrefixFold(rest, q[0]+name+q[1])
			if !ok {
				continue
			}
			if body, ok := cutOpenerEnd(after); ok {
				return body
			}
			return text
		}
	}
	return text
}

// cutOpenerEnd is what follows an opener that a period or colon with space
// after it, or a line break, ends. The body is as written, the indentation of
// its first line included; ok is false when the opener goes on, or is all.
func cutOpenerEnd(s string) (body string, ok bool) {
	marked := strings.HasPrefix(s, ".") || strings.HasPrefix(s, ":")
	if marked {
		s = s[1:]
	}
	if strings.TrimSpace(s) == "" {
		return "", false
	}
	line, rest, _ := strings.Cut(s, "\n")
	if strings.TrimSpace(line) != "" {
		body = strings.TrimLeft(line, " \t")
		if !marked || body == line {
			return "", false
		}
		return s[len(line)-len(body):], true
	}
	for {
		line, after, _ := strings.Cut(rest, "\n")
		if strings.TrimSpace(line) != "" {
			return rest, true
		}
		rest = after
	}
}

// cutPrefixFold is strings.CutPrefix, ignoring case.
func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

type cachedAgentHistoryJSON struct {
	rec agentMessageRecord
	raw []byte
	gen uint64
}

// Messages are kept until explicitly acknowledged. Reconnecting a tool
// client or restarting the daemon must not silently consume a message.
type agentMessages struct {
	writeMu sync.Mutex // serializes disk writes; lock order: writeMu -> mu
	// Serialization caches guarded strictly by writeMu.
	encodeBuf         bytes.Buffer
	historyJSON       map[uint64]cachedAgentHistoryJSON
	historyCacheGen   uint64
	historyRawScratch [][]byte

	mu        sync.Mutex
	path      string
	data      messageFile
	changed   chan struct{}
	gen       uint64
	dirty     bool
	async     bool
	flushWake chan struct{}
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
	onErr     func(error)
	// isSSHSession, when set, identifies locally-held direct-SSH sessions so
	// records involving them are stamped LocalOnly at write time.
	isSSHSession func(string) bool
	// started, when set, reports whether session parent started the agent of
	// session id.
	started func(parent, id string) bool
	// linkHolds, when set, reports whether the user's permission a message went
	// by holds still.
	linkHolds func(messageLink) bool
	// handing is, by session, the last of the messages being given to its agent
	// (hand).
	handing map[string]uint64
	// added, if set, is told of each message left, outside the lock: the
	// plugins subscribed to agents' messages hear of it.
	added func(agentMessageRecord)
}

func (m *agentMessages) start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.async {
		m.mu.Unlock()
		return
	}
	m.async = true
	m.flushWake = make(chan struct{}, 1)
	m.stopCh = make(chan struct{})
	m.doneCh = make(chan struct{})
	m.stopOnce = sync.Once{}
	needFlush := m.dirty
	m.mu.Unlock()
	go m.flushLoop(ctx)
	if needFlush {
		m.signalFlush()
	}
}

func (m *agentMessages) close() error {
	m.mu.Lock()
	async := m.async
	m.async = false
	stopCh := m.stopCh
	doneCh := m.doneCh
	m.mu.Unlock()
	if !async {
		return m.flush()
	}
	m.stopOnce.Do(func() { close(stopCh) })
	<-doneCh
	return m.flush()
}

func (m *agentMessages) flushLoop(ctx context.Context) {
	defer close(m.doneCh)
	for {
		select {
		case <-m.flushWake:
		case <-m.stopCh:
			return
		case <-ctx.Done():
			return
		}
		timer := time.NewTimer(agentMessagesFlushDebounce)
		select {
		case <-timer.C:
		case <-m.stopCh:
			timer.Stop()
			return
		case <-ctx.Done():
			timer.Stop()
			return
		}
		if err := m.flush(); err != nil && m.onErr != nil {
			m.onErr(err)
		}
	}
}

func (m *agentMessages) flush() error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.mu.Lock()
	if !m.dirty || m.path == "" {
		m.mu.Unlock()
		return nil
	}
	path := m.path
	snap := m.flushSnapshotLocked()
	targetGen := m.gen
	m.mu.Unlock()

	data, err := m.marshalMessageFileLocked(snap)
	if err != nil {
		return err
	}
	if err := fsutil.Write(path, data); err != nil {
		return err
	}
	m.mu.Lock()
	if m.gen == targetGen {
		m.dirty = false
	}
	m.mu.Unlock()
	return nil
}

// marshalMessageFileLocked encodes snap into m.encodeBuf reusing cached JSON
// for unchanged history records. Caller must hold m.writeMu.
func (m *agentMessages) marshalMessageFileLocked(snap messageFile) ([]byte, error) {
	m.historyCacheGen++
	gen := m.historyCacheGen

	rawHist := m.historyRawScratch[:0]
	defer func() {
		clear(rawHist)
		m.historyRawScratch = rawHist[:0]
	}()
	histBytes := 0
	if len(snap.History) > 0 {
		if m.historyJSON == nil {
			m.historyJSON = make(map[uint64]cachedAgentHistoryJSON, len(snap.History))
		}
		for _, rec := range snap.History {
			var raw []byte
			if rec.Message.ID != 0 {
				if entry, ok := m.historyJSON[rec.Message.ID]; ok && entry.rec == rec {
					raw = entry.raw
					entry.gen = gen
					m.historyJSON[rec.Message.ID] = entry
				}
			}
			if raw == nil {
				var err error
				raw, err = json.Marshal(rec)
				if err != nil {
					return nil, err
				}
				if rec.Message.ID != 0 {
					m.historyJSON[rec.Message.ID] = cachedAgentHistoryJSON{rec: rec, raw: raw, gen: gen}
				}
			}
			rawHist = append(rawHist, raw)
			histBytes += len(raw) + 1
		}
		if len(m.historyJSON) > len(snap.History) {
			for id, entry := range m.historyJSON {
				if entry.gen != gen {
					delete(m.historyJSON, id)
				}
			}
		}
	} else if len(m.historyJSON) > 0 {
		clear(m.historyJSON)
	}

	if m.encodeBuf.Cap() > 4*maxAgentHistoryBytes {
		m.encodeBuf = bytes.Buffer{}
	}
	buf := &m.encodeBuf
	buf.Reset()
	buf.Grow(histBytes + 256)

	var numBuf [24]byte
	buf.WriteByte('{')
	if snap.Version != 0 {
		buf.WriteString(`"version":`)
		buf.Write(strconv.AppendInt(numBuf[:0], int64(snap.Version), 10))
		buf.WriteByte(',')
	}
	buf.WriteString(`"next_id":`)
	buf.Write(strconv.AppendUint(numBuf[:0], snap.Next, 10))
	buf.WriteString(`,"inboxes":`)
	if len(snap.Inboxes) == 0 {
		if snap.Inboxes == nil {
			buf.WriteString("null")
		} else {
			buf.WriteString("{}")
		}
	} else {
		rawInboxes, err := json.Marshal(snap.Inboxes)
		if err != nil {
			return nil, err
		}
		buf.Write(rawInboxes)
	}
	if len(rawHist) > 0 {
		buf.WriteString(`,"history":[`)
		for i, raw := range rawHist {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(raw)
		}
		buf.WriteByte(']')
	}
	if len(snap.Offers) > 0 {
		rawOffers, err := json.Marshal(snap.Offers)
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"offers":`)
		buf.Write(rawOffers)
	}
	if len(snap.Contacts) > 0 {
		rawContacts, err := json.Marshal(snap.Contacts)
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"contacts":`)
		buf.Write(rawContacts)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func (m *agentMessages) notifyChangedLocked() {
	if m.changed != nil {
		close(m.changed)
	}
	m.changed = make(chan struct{})
}

func (m *agentMessages) signalFlush() {
	select {
	case m.flushWake <- struct{}{}:
	default:
	}
}

func (m *agentMessages) mutate(build func() (next messageFile, changed bool, err error)) error {
	m.mu.Lock()
	if m.async {
		next, changed, err := build()
		if err != nil || !changed {
			m.mu.Unlock()
			return err
		}
		m.data = next
		m.gen++
		m.dirty = true
		m.notifyChangedLocked()
		m.mu.Unlock()
		m.signalFlush()
		return nil
	}
	m.mu.Unlock()

	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.mu.Lock()
	next, changed, err := build()
	if err != nil || !changed {
		m.mu.Unlock()
		return err
	}
	path := m.path
	m.mu.Unlock()

	if path != "" {
		data, err := m.marshalMessageFileLocked(next)
		if err != nil {
			return err
		}
		if err := fsutil.Write(path, data); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.data = next
	m.gen++
	m.dirty = false
	m.notifyChangedLocked()
	m.mu.Unlock()
	return nil
}

func (m *agentMessages) load(dir string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.path = filepath.Join(dir, "agent-messages.json")
	m.historyJSON = nil
	m.historyRawScratch = nil
	m.encodeBuf.Reset()
	m.data = messageFile{}
	m.dirty = false
	data, err := os.ReadFile(m.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	loadedFromDisk := err == nil
	if loadedFromDisk {
		if err := json.Unmarshal(data, &m.data); err != nil {
			return err
		}
	}
	pruned := false
	for id, msgs := range m.data.Inboxes {
		if len(msgs) == 0 {
			delete(m.data.Inboxes, id)
			pruned = true
		}
	}
	if len(m.data.History) == 0 && len(m.data.Inboxes) > 0 {
		for _, inbox := range m.data.Inboxes {
			for _, msg := range inbox {
				m.data.History = append(m.data.History, agentMessageRecord{Message: msg, State: "pending"})
			}
		}
		slices.SortFunc(m.data.History, func(a, b agentMessageRecord) int {
			if a.Message.ID < b.Message.ID {
				return -1
			}
			if a.Message.ID > b.Message.ID {
				return 1
			}
			return 0
		})
	}
	if m.data.Contacts == nil { // of a daemon that kept none
		for _, r := range m.data.History {
			m.data.addContact(r.Message)
		}
	}
	if trimmed, didTrim := trimAgentHistoryAt(m.data.History, time.Now().UTC()); didTrim {
		m.data.History = trimmed
		pruned = true
	}
	if loadedFromDisk && pruned {
		m.gen++
		m.dirty = true
	}
	return nil
}

func (m *agentMessages) flushSnapshotLocked() messageFile {
	inboxes := maps.Clone(m.data.Inboxes)
	if inboxes == nil {
		inboxes = map[string][]agentMessage{}
	}
	// m.data.History is copy-on-write (never mutated in place), so sharing the
	// slice header avoids cloning the entire history on every flush.
	return messageFile{
		Version:  m.data.Version,
		Next:     m.data.Next,
		Inboxes:  inboxes,
		History:  m.data.History,
		Offers:   maps.Clone(m.data.Offers),
		Contacts: maps.Clone(m.data.Contacts),
	}
}

func (m *agentMessages) copyLocked() messageFile {
	inboxes := maps.Clone(m.data.Inboxes)
	if inboxes == nil {
		inboxes = map[string][]agentMessage{}
	}
	return messageFile{Version: m.data.Version, Next: m.data.Next, Inboxes: inboxes, History: slices.Clone(m.data.History), Offers: maps.Clone(m.data.Offers), Contacts: maps.Clone(m.data.Contacts)}
}

func trimAgentHistory(history []agentMessageRecord) []agentMessageRecord {
	trimmed, _ := trimAgentHistoryAt(history, time.Now().UTC())
	return trimmed
}

// trimAgentHistoryAt bounds retained history by per-project count, where a
// message between two projects stays while either has room for it, global
// count, settled text byte budget, and settled message age while NEVER
// dropping pending records via age, global count, or byte caps (and never
// touching delivery inboxes).
func trimAgentHistoryAt(history []agentMessageRecord, now time.Time) ([]agentMessageRecord, bool) {
	if len(history) == 0 {
		return history, false
	}
	counts := map[string]int{}
	totalCount := 0
	settledKept := 0
	settledBytes := 0
	kept := make([]agentMessageRecord, 0, min(len(history), maxTotalAgentHistory))
	for _, record := range slices.Backward(history) {
		from, to := record.Project, cmp.Or(record.ToProject, record.Project)
		if counts[from] >= maxAgentHistory && counts[to] >= maxAgentHistory {
			continue
		}
		if record.State != "pending" {
			if !now.IsZero() && !record.Message.Created.IsZero() && now.Sub(record.Message.Created) > maxAgentHistoryAge {
				continue
			}
			if totalCount >= maxTotalAgentHistory {
				continue
			}
			msgBytes := len(record.Message.Text)
			if settledKept > 0 && settledBytes+msgBytes > maxAgentHistoryBytes {
				continue
			}
			settledBytes += msgBytes
			settledKept++
		}
		kept = append(kept, record)
		counts[from]++
		if to != from {
			counts[to]++
		}
		totalCount++
	}
	if len(kept) == len(history) {
		return history, false
	}
	slices.Reverse(kept)
	return kept, true
}

func (m *agentMessages) send(from, to, text, project string) (agentMessage, error) {
	return m.sendBetween(from, to, text, messageEnds{from: project, to: project})
}

// sendBetween is send between agents whose projects may differ.
func (m *agentMessages) sendBetween(from, to, text string, ends messageEnds) (agentMessage, error) {
	msg := agentMessage{From: from, To: to, Text: text}
	if ends.from != ends.to {
		msg.FromProject = headingName(ends.fromName)
	}
	return m.addBetween(msg, ends)
}

// note leaves to a note about the agent from, as a message from it.
func (m *agentMessages) note(from, to, text, project string) (agentMessage, error) {
	return m.noteBetween(from, to, text, messageEnds{from: project, to: project})
}

// noteBetween is note of an agent whose project may be another.
func (m *agentMessages) noteBetween(from, to, text string, ends messageEnds) (agentMessage, error) {
	return m.addBetween(agentMessage{From: from, To: to, Text: text, Note: true}, ends)
}

// event leaves to the user's action on one of its blocks, from the window.
func (m *agentMessages) event(to, text, project string) (agentMessage, error) {
	if len(text) > maxAgentMessage {
		return agentMessage{}, fmt.Errorf("the event is over %d KiB", maxAgentMessage>>10)
	}
	return m.add(agentMessage{From: windowSender, To: to, Text: text, Event: true}, project)
}

// fromUser leaves to text the user sent it from a front-end.
func (m *agentMessages) fromUser(to, text, project string) (agentMessage, error) {
	return m.add(agentMessage{From: userSender, To: to, Text: text}, project)
}

// relayed keeps a copy of msg, which this node passed to the inbox of an
// agent on another, in its history alone: the thread of the agent that
// sent it reads whole on this node too.
func (m *agentMessages) relayed(msg agentMessage, ends messageEnds) error {
	return m.mutate(func() (messageFile, bool, error) {
		if _, sent := m.sentLocked(msg); sent {
			return messageFile{}, false, nil
		}
		next := m.copyLocked()
		next.Version = agentMessageFileVersion
		next.Next++
		msg.ID = next.Next
		if msg.Created.IsZero() {
			msg.Created = time.Now().UTC()
		}
		rec := agentMessageRecord{Message: msg, Project: ends.from, State: "relayed", Stamped: true}
		if ends.to != ends.from {
			rec.ToProject = ends.to
		}
		next.History = trimAgentHistory(append(next.History, rec))
		next.addContact(msg)
		return next, true, nil
	})
}

// thread is session id's thread, the messages it sent and those sent to
// it, that allow, when set, lets through, oldest first; and a channel
// closed when the messages next change.
func (m *agentMessages) thread(id string, allow func(agentMessageRecord) bool) ([]*protocol.AgentMessage, <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	var out []*protocol.AgentMessage
	for _, r := range m.data.History {
		msg := r.Message
		if (msg.From != id && msg.To != id) || (allow != nil && !allow(r)) {
			continue
		}
		out = append(out, msg.proto(r.State))
	}
	return out, m.changed
}

// sentSince reports whether from sent to a message, not a note, after t.
func (m *agentMessages) sentSince(from, to string, t time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.data.History {
		if msg := r.Message; msg.From == from && msg.To == to && !msg.Note && msg.Created.After(t) {
			return true
		}
	}
	return false
}

// received is the message n that was left to session id, false when the
// history no longer has it.
func (m *agentMessages) received(id string, n uint64) (agentMessageRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.data.History {
		if r.Message.ID == n && r.Message.To == id {
			return r, true
		}
	}
	return agentMessageRecord{}, false
}

func (m *agentMessages) add(msg agentMessage, project string) (agentMessage, error) {
	return m.addBetween(msg, messageEnds{from: project, to: project})
}

func (m *agentMessages) addBetween(msg agentMessage, ends messageEnds) (agentMessage, error) {
	msg.Hold = ends.hold
	rec, added, err := m.addLocked(msg, ends)
	if added && m.added != nil {
		m.added(rec)
	}
	return rec.Message.given(), err
}

// sentLocked is the record of msg, held for the user's answer, when it was sent
// before.
func (m *agentMessages) sentLocked(msg agentMessage) (agentMessageRecord, bool) {
	if msg.Hold == "" {
		return agentMessageRecord{}, false
	}
	for _, r := range slices.Backward(m.data.History) {
		if r.Message.Hold == msg.Hold && r.Message.From == msg.From && r.Message.To == msg.To {
			return r, true
		}
	}
	return agentMessageRecord{}, false
}

// addLocked leaves msg in the inbox of its recipient, and reports whether it did:
// one sent before is there already.
func (m *agentMessages) addLocked(msg agentMessage, ends messageEnds) (rec agentMessageRecord, added bool, err error) {
	localOnly := false
	if m.isSSHSession != nil {
		localOnly = m.isSSHSession(msg.From) || m.isSSHSession(msg.To)
	}
	unasked := msg.fromAgent() && (m.started == nil || !m.started(msg.To, msg.From))
	err = m.mutate(func() (messageFile, bool, error) {
		if was, sent := m.sentLocked(msg); sent {
			rec = was
			return messageFile{}, false, nil
		}
		to := msg.To
		if len(m.data.Inboxes[to]) >= maxAgentInbox {
			return messageFile{}, false, errors.New("recipient inbox is full; read_messages with ack_through to acknowledge received messages")
		}
		next := m.copyLocked()
		next.Version = agentMessageFileVersion
		next.Next++
		created := msg
		created.Link = ends.link
		created.ID, created.Created = next.Next, time.Now().UTC()
		rec = agentMessageRecord{
			Message:   created,
			Project:   ends.from,
			State:     "pending",
			LocalOnly: localOnly,
			Stamped:   true,
			Unasked:   unasked && !slices.Contains(next.Contacts[to], msg.From),
		}
		if ends.to != ends.from {
			rec.ToProject = ends.to
		}
		next.addContact(created)
		next.Inboxes[to] = append(append([]agentMessage(nil), next.Inboxes[to]...), created)
		next.History = trimAgentHistory(append(next.History, rec))
		added = true
		return next, true, nil
	})
	if err != nil {
		return agentMessageRecord{}, false, err
	}
	return rec, added, nil
}

func (m *agentMessages) remove(id string) error {
	return m.mutate(func() (messageFile, bool, error) {
		_, exists := m.data.Inboxes[id]
		_, offered := m.data.Offers[id]
		_, contacted := m.data.Contacts[id]
		if !exists && !offered && !contacted {
			return messageFile{}, false, nil
		}
		next := m.copyLocked()
		delete(next.Inboxes, id)
		delete(next.Offers, id)
		delete(next.Contacts, id)
		for i := range next.History {
			if next.History[i].Message.To == id && next.History[i].State == "pending" {
				next.History[i].State = "removed"
			}
		}
		next.History = trimAgentHistory(next.History)
		return next, true, nil
	})
}

// holdsLocked reports whether the permission msg went by, if any, holds still.
func (m *agentMessages) holdsLocked(msg agentMessage) bool {
	return msg.Link == nil || m.linkHolds == nil || m.linkHolds(*msg.Link)
}

// waitingLocked is id's inbox as its agent may be given it: a message whose
// permission was taken back is none of it, withdrawn yet or not.
func (m *agentMessages) waitingLocked(id string) []agentMessage {
	out := make([]agentMessage, 0, len(m.data.Inboxes[id]))
	for _, msg := range m.data.Inboxes[id] {
		if m.holdsLocked(msg) {
			out = append(out, msg.given())
		}
	}
	return out
}

// takeBack withdraws the messages whose permission was taken back, for good
// once it returns. One that is being given to its agent, or that a hook of it
// replied with, may be the agent's already, and stays.
func (m *agentMessages) takeBack() error {
	n := 0
	err := m.mutate(func() (next messageFile, changed bool, err error) {
		for to, inbox := range m.data.Inboxes {
			mayHave := max(m.data.Offers[to].Through, m.handing[to])
			var gone []uint64
			for _, msg := range inbox {
				if msg.ID > mayHave && !m.holdsLocked(msg) {
					gone = append(gone, msg.ID)
				}
			}
			if len(gone) == 0 {
				continue
			}
			if n += len(gone); !changed {
				next, changed = m.copyLocked(), true
			}
			next.withdraw(to, gone)
		}
		return next, changed, nil
	})
	if err != nil || n == 0 {
		return err
	}
	return m.flush()
}

// withdraw takes the messages ids out of the inbox of session to. f is a copy
// (copyLocked).
func (f *messageFile) withdraw(to string, ids []uint64) {
	kept := slices.DeleteFunc(slices.Clone(f.Inboxes[to]), func(msg agentMessage) bool { return slices.Contains(ids, msg.ID) })
	if f.Inboxes[to] = kept; len(kept) == 0 {
		delete(f.Inboxes, to)
	}
	for i := range f.History {
		if r := &f.History[i]; r.Message.To == to && r.State == "pending" && slices.Contains(ids, r.Message.ID) {
			r.State = "withdrawn"
		}
	}
}

// hand begins to give batch, the first of what waits for session id, to its
// agent, and reports whether it is that still: a message taken back since it
// was read is not given. Until handed, takeBack leaves the batch alone. The
// caller holds the delivery of id's peer.
func (m *agentMessages) hand(id string, batch []agentMessage) bool {
	if err := m.takeBack(); err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	inbox := m.data.Inboxes[id]
	if len(batch) == 0 || len(inbox) < len(batch) {
		return false
	}
	for i, msg := range batch {
		if inbox[i].ID != msg.ID || !m.holdsLocked(inbox[i]) {
			return false
		}
	}
	if m.handing == nil {
		m.handing = map[string]uint64{}
	}
	m.handing[id] = batch[len(batch)-1].ID
	return true
}

// handed ends hand.
func (m *agentMessages) handed(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.handing, id)
}

func (m *agentMessages) ackMessages(id string, ack uint64) error {
	return m.mutate(func() (messageFile, bool, error) {
		if ack > m.data.Next {
			return messageFile{}, false, errors.New("ack_through is beyond the latest message")
		}
		inbox, hasInboxKey := m.data.Inboxes[id]
		inboxChanged := hasInboxKey && len(inbox) == 0
		for _, msg := range inbox {
			if msg.ID <= ack {
				inboxChanged = true
				break
			}
		}
		historyChanged := false
		for i := range m.data.History {
			r := &m.data.History[i]
			if r.Message.To == id && r.Message.ID <= ack && r.State == "pending" {
				historyChanged = true
				break
			}
		}
		if !inboxChanged && !historyChanged {
			return messageFile{}, false, nil
		}
		next := m.copyLocked()
		var kept []agentMessage
		for _, msg := range next.Inboxes[id] {
			if msg.ID > ack {
				kept = append(kept, msg)
			}
		}
		if len(kept) == 0 {
			delete(next.Inboxes, id)
		} else {
			next.Inboxes[id] = kept
		}
		for i := range next.History {
			if next.History[i].Message.To == id && next.History[i].Message.ID <= ack && next.History[i].State == "pending" {
				next.History[i].State = "acknowledged"
			}
		}
		next.History = trimAgentHistory(next.History)
		return next, true, nil
	})
}

func (m *agentMessages) read(ctx context.Context, id string, after, ack uint64, limit int, wait time.Duration) ([]agentMessage, error) {
	if ack > 0 {
		if err := m.ackMessages(id, ack); err != nil {
			return nil, err
		}
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		messages := make([]agentMessage, 0)
		for _, msg := range m.waitingLocked(id) {
			if msg.ID > max(after, m.data.Offers[id].Through) {
				messages = append(messages, msg)
				if len(messages) == limit {
					break
				}
			}
		}
		if m.changed == nil {
			m.changed = make(chan struct{})
		}
		changed := m.changed
		m.mu.Unlock()
		if len(messages) > 0 || wait == 0 {
			return messages, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return messages, nil
		}
	}
}

var validMessageStates = map[string]bool{
	"pending":      true,
	"delivered":    true,
	"uncertain":    true,
	"acknowledged": true,
	"relayed":      true,
	"removed":      true,
	"withdrawn":    true,
}

// parseMessageStateFilter parses a comma-separated state filter for
// read_messages / mako-msg read history queries. Empty or "all" returns nil
// (match every state).
func parseMessageStateFilter(raw string) (map[string]bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var out map[string]bool
	matchAll := false
	for part := range strings.SplitSeq(trimmed, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok == "all" {
			matchAll = true
			continue
		}
		if !validMessageStates[tok] {
			return nil, fmt.Errorf("invalid state %q (expected pending, delivered, uncertain, acknowledged, relayed, removed, withdrawn, or all)", tok)
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[tok] = true
	}
	if matchAll {
		return nil, nil
	}
	return out, nil
}

// readHistory returns a read-only, oldest-first slice of id's own history
// records (strictly to == id, or to == id || from == id when includeSent is
// true) with ID > after, filtered by states (empty matches all states) and
// allow (when non-nil, invoked outside m.mu), up to limit items. It never
// acknowledges or mutates inbox state.
func (m *agentMessages) readHistory(id string, after uint64, limit int, includeSent bool, states map[string]bool, allow func(agentMessageRecord) bool) ([]agentMessage, bool) {
	m.mu.Lock()
	candidates := make([]agentMessageRecord, 0)
	for _, rec := range m.data.History {
		msg := rec.Message
		if includeSent {
			if msg.To != id && msg.From != id {
				continue
			}
		} else if msg.To != id {
			continue
		}
		if msg.ID <= after {
			continue
		}
		if len(states) > 0 && !states[rec.State] {
			continue
		}
		if msg.To == id && (rec.State == "withdrawn" || rec.State == "pending" && !m.holdsLocked(msg)) {
			continue // the agent was never given it, and is not now
		}
		candidates = append(candidates, rec)
	}
	m.mu.Unlock()

	messages := make([]agentMessage, 0, min(len(candidates), limit))
	hasMore := false
	for _, rec := range candidates {
		if allow != nil && !allow(rec) {
			continue
		}
		if len(messages) == limit {
			hasMore = true
			break
		}
		msg := rec.Message.given()
		msg.State = rec.State
		messages = append(messages, msg)
	}
	return messages, hasMore
}

// readAgentMessages serves both the MCP read_messages tool and the
// agent-cli.sock `read` op (`mako-msg read`) with identical validation,
// authorization, and project-scoped read-only history filtering.
func (d *Daemon) readAgentMessages(ctx context.Context, peer *agentPeer, in readMessagesArgs) (readMessagesResult, error) {
	caller, err := d.projectCaller(peer)
	if err != nil {
		return readMessagesResult{}, err
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	if in.Limit < 1 || in.Limit > 100 {
		return readMessagesResult{}, errors.New("limit must be 1..100")
	}

	historyMode := in.IncludeHistory || strings.TrimSpace(in.State) != "" || in.IncludeSent
	if historyMode {
		if in.AckThrough > 0 {
			return readMessagesResult{}, errors.New("ack_through cannot be combined with history queries (include_history, state, or include_sent)")
		}
		states, err := parseMessageStateFilter(in.State)
		if err != nil {
			return readMessagesResult{}, err
		}
		callerInfo := caller.Info()
		callerScope := d.projectScope(callerInfo)
		callerProject := cleanPath(callerInfo.GetProject())
		checked := make(map[string]bool)
		allow := func(rec agentMessageRecord) bool {
			// By the caller's own end: the other's may be of another project.
			project := rec.projectOf(peer.id)
			// An earlier build kept the sender's project alone.
			if rec.ToProject == "" && rec.Message.To == peer.id && (d.leadsHere(peer.id, rec.Message.From) || d.leadsHere(rec.Message.From, peer.id)) {
				return true
			}
			if project == "" || project == callerScope || (callerProject != "" && cleanPath(project) == callerProject) {
				return true
			}
			if ok, seen := checked[project]; seen {
				return ok
			}
			ok := d.projectScope(&protocol.SessionInfo{Project: project}) == callerScope
			checked[project] = ok
			return ok
		}
		messages, hasMore := d.projectAgents.messages.readHistory(peer.id, in.AfterID, in.Limit, in.IncludeSent, states, allow)
		next := in.AfterID
		if len(messages) > 0 {
			next = messages[len(messages)-1].ID
		}
		return readMessagesResult{Messages: messages, NextAfterID: next, HasMore: hasMore}, nil
	}

	d.settleOffer(peer)
	messages, err := d.projectAgents.messages.read(ctx, peer.id, in.AfterID, in.AckThrough, in.Limit, 0)
	next := max(in.AfterID, in.AckThrough)
	if len(messages) > 0 {
		next = messages[len(messages)-1].ID
	}
	return readMessagesResult{Messages: messages, NextAfterID: next}, err
}

// monitor reads a snapshot without acknowledging messages or waking inboxes.
func (m *agentMessages) monitor(project string, members map[string]bool, limit int) (map[string]uint32, []*protocol.AgentMessage) {
	return m.monitorFiltered(project, members, limit, nil)
}

// monitorFiltered reads a snapshot applying allow to each history record before
// enforcing limit, so hidden records never evict visible history.
func (m *agentMessages) monitorFiltered(project string, members map[string]bool, limit int, allow func(agentMessageRecord) bool) (map[string]uint32, []*protocol.AgentMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := map[string]uint32{}
	for id := range members {
		pending[id] = uint32(len(m.data.Inboxes[id]))
	}
	var messages []*protocol.AgentMessage
	for _, record := range m.data.History {
		msg := record.Message
		if !record.in(project) && !(record.Project == "" && (members[msg.From] || members[msg.To])) {
			continue
		}
		if allow != nil && !allow(record) {
			continue
		}
		messages = append(messages, msg.proto(record.State))
	}
	if len(messages) > limit {
		messages = messages[len(messages)-limit:]
	}
	return pending, messages
}

// pending is id's inbox, and a channel closed when any inbox next changes.
func (m *agentMessages) pending(id string) ([]agentMessage, <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	return m.waitingLocked(id), m.changed
}

// delivered takes the messages through, typed into id's terminal, out of
// its inbox: the agent has them as a prompt and need not read them.
func (m *agentMessages) delivered(id string, through uint64) error {
	return m.settle(id, through, "delivered")
}

// deliveredUncertain takes messages through out of id's inbox after request
// bytes left on the wire without an acknowledgment, recording them distinctly
// as "uncertain" in history rather than "delivered" so they are neither
// auto-retried nor misreported as confirmed delivered.
func (m *agentMessages) deliveredUncertain(id string, through uint64) error {
	if err := m.settle(id, through, "uncertain"); err != nil {
		return err
	}
	return m.flush()
}

func (m *agentMessages) settle(id string, through uint64, state string) error {
	return m.mutate(func() (messageFile, bool, error) {
		next := m.copyLocked()
		return next, next.settle(id, through, state), nil
	})
}

// settle takes the messages through out of id's inbox, recorded as state, and
// reports whether there were any. f is a copy (copyLocked).
func (f *messageFile) settle(id string, through uint64, state string) bool {
	inbox := f.Inboxes[id]
	var kept []agentMessage
	for _, msg := range inbox {
		if msg.ID > through {
			kept = append(kept, msg)
		}
	}
	if len(kept) == len(inbox) {
		return false
	}
	if len(kept) == 0 {
		delete(f.Inboxes, id)
	} else {
		f.Inboxes[id] = kept
	}
	for i := range f.History {
		if r := &f.History[i]; r.Message.To == id && r.Message.ID <= through && r.State == "pending" {
			r.State = state
		}
	}
	f.History = trimAgentHistory(f.History)
	return true
}

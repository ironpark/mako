package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

func conversationUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// optionalFlags remembers, per program as it is on disk and question,
// what the program's version answered.
var optionalFlags sync.Map

// probed runs program with args, at most for timeout, and reports whether
// it succeeds and accept takes what it printed: asked once for each build
// of the program and question, so an update is asked again.
func probed(ctx context.Context, program string, args []string, question string, timeout time.Duration, accept func(string) bool) bool {
	key := program + "\x00" + strings.Join(args, "\x00") + "\x00" + question
	if path, err := exec.LookPath(program); err == nil {
		if fi, err := os.Stat(path); err == nil {
			key += "\x00" + fi.ModTime().String()
		}
	}
	if value, ok := optionalFlags.Load(key); ok {
		return value.(bool)
	}
	check, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(check, program, args...)
	cmd.Env = agent.SanitizeEnv(os.Environ())
	out, err := safeexec.Output(cmd)
	value := err == nil && accept(string(out))
	optionalFlags.Store(key, value)
	return value
}

// withOptionalFlag adds flag to command when the program's --help lists it.
func withOptionalFlag(ctx context.Context, command []string, flag string) []string {
	if probed(ctx, command[0], []string{"--help"}, flag, 2*time.Second, func(help string) bool { return strings.Contains(help, flag) }) {
		return append(command, flag)
	}
	return command
}

// hasFeature reports whether the agent command runs takes hooks: not every
// version of every agent does.
func hasFeature(ctx context.Context, command []string, driver agent.Driver) bool {
	gate, ok := driver.(agent.HookGate)
	if !ok {
		return true
	}
	args, feature := gate.HookFeature()
	return probed(ctx, command[0], args, feature, 3*time.Second, func(listing string) bool { return featureOn(listing, feature) })
}

// featureOn reads a features listing, a line a feature: its name, its
// stage, and whether it is on.
func featureOn(listing, feature string) bool {
	for line := range strings.Lines(listing) {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == feature {
			return f[len(f)-1] == "true"
		}
	}
	return false
}

// conversations follows the native conversation of every running agent
// session, including while the GUI is closed or in Terminal mode, and
// notices /new and /resume in the agent. One loop serves every session, so
// the processes it lists cost the same however many there are.
type conversations struct {
	mu       sync.Mutex
	sessions map[*session.Session]*conversation
	running  bool
	runID    uint64
	stopped  bool
	wg       sync.WaitGroup
	// binding serializes binding what hooks report and what listings find,
	// so the newest report is also the last bound.
	binding sync.Mutex
}

func (c *conversations) stopAndWait() {
	c.mu.Lock()
	c.stopped = true
	c.mu.Unlock()
	c.wg.Wait()
}

// pendingSwitch holds an unconfirmed conversation candidate (e.g. an agy
// conversation whose transcript step 0 is missing/empty/partial or whose
// statusLine footer has not switched yet) so checkReported or a confirming
// statusLine can promote it and reconcile its deferred turn lifecycle safely.
type pendingSwitch struct {
	seq         int64
	id          string
	path        string
	fromStatus  bool
	startedSeq  int64
	promptedSeq int64
	promptedEv  agent.Event
	statusKind  agent.EventKind
	statusSeq   int64
	usage       *protocol.Usage
}

func (p *pendingSwitch) clone() *pendingSwitch {
	if p == nil {
		return nil
	}
	cp := *p
	if p.usage != nil {
		cp.usage = proto.CloneOf(p.usage)
	}
	return &cp
}

// maxPendingSwitches bounds per-session unconfirmed conversation candidates.
const maxPendingSwitches = 16

// conversation is what the daemon keeps of one session's conversation.
type conversation struct {
	outputs       uint64 // the session's output count when it was last checked
	chat          transcript.Cache
	activity      transcript.Activity
	activityMu    sync.Mutex // keep a snapshot and its application in the same order
	treeRefreshMu sync.Mutex
	sent          sentChats // the latest chats readers were sent, for their next read to patch
	// seq numbers the newest report the agent's own hook made, 0 for none.
	// From the first, its reports follow the conversation, and no process
	// listing does; older reports arrive too late.
	seq    int64
	unseen string // the reported log, until the agent writes it
	// statusConvID is the latest foreground conversation reported by the
	// agent's statusLine (such as agy's TUI footer), guarded by statusSeq so
	// delayed heartbeats cannot roll the pin or usage back.
	statusConvID string
	statusSeq    int64
	// pending holds unconfirmed conversation candidates by conversation ID.
	pending map[string]*pendingSwitch
}

// trackConversation follows s's conversation for as long as it runs.
func (d *Daemon) trackConversation(s *session.Session) {
	if !transcript.SupportedFor(s.Agent(), s.TranscriptPath()) {
		return
	}
	ctx := d.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	c := &d.conversations
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || ctx.Err() != nil {
		return
	}
	if c.sessions == nil {
		c.sessions = map[*session.Session]*conversation{}
	}
	c.sessions[s] = &conversation{}
	if !c.running {
		c.running = true
		c.runID++
		runID := c.runID
		c.wg.Add(1)
		go d.followConversations(ctx, runID)
	}
}

// sentChats is what readers of s's conversation were last sent, or nil
// once it is not followed.
func (c *conversations) sentChats(s *session.Session) *sentChats {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		return &conv.sent
	}
	return nil
}

// chatCache is the cache of s's conversation, or nil once it is not followed.
func (c *conversations) chatCache(s *session.Session) *transcript.Cache {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		return &conv.chat
	}
	return nil
}

// due drops the sessions that ended and returns the ones worth a look: not
// yet bound, or with output since the last look. A conversation changes only
// through the agent, and the agent shows it. A hooked session is only worth
// one while the log it reported is unwritten, and then only that log is: it
// is among unseen. Every session left is among live, whose activity is
// followed regardless. It reports false, and stops the loop, once nothing is
// left to follow.
func (c *conversations) due() (due, unseen, live []*session.Session, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s, conv := range c.sessions {
		select {
		case <-s.Done():
			delete(c.sessions, s)
			continue
		default:
		}
		live = append(live, s)
		if s.IsHeadless() {
			// Headless sessions (such as ACP) bind their conversation ID and
			// Mako-owned JSONL path directly without a PTY process to scan.
			continue
		}
		if conv.seq > 0 {
			if conv.unseen != "" || len(conv.pending) > 0 {
				unseen = append(unseen, s)
			}
			continue
		}
		if len(conv.pending) > 0 {
			unseen = append(unseen, s)
		}
		outputs := s.Outputs()
		if s.TranscriptPath() == "" || outputs != conv.outputs {
			conv.outputs = outputs
			due = append(due, s)
		}
	}
	if len(c.sessions) == 0 {
		c.running = false
		return nil, nil, nil, false
	}
	return due, unseen, live, true
}

// report takes a hook's report of s's conversation, numbered seq, unless a
// newer one came first, and returns the log to bind: "" while unwritten.
func (c *conversations) report(s *session.Session, seq int64, path string, written bool) (bind string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.sessions[s]
	if !ok || seq <= conv.seq {
		return "", false
	}
	conv.seq, conv.unseen = seq, path
	for id, p := range conv.pending {
		if p.seq <= seq {
			delete(conv.pending, id)
		}
	}
	if written {
		conv.unseen, bind = "", path
	}
	return bind, true
}

func (c *conversations) statusWatermark(s *session.Session) (id string, statusSeq, convSeq int64, tracked bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		return conv.statusConvID, conv.statusSeq, conv.seq, true
	}
	return "", 0, 0, false
}

func (c *conversations) statusPin(s *session.Session) (id string, seq int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		return conv.statusConvID, conv.statusSeq
	}
	return "", 0
}

func (c *conversations) commitStatusPin(s *session.Session, id string, seq int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.sessions[s]
	if !ok {
		return
	}
	if seq > conv.statusSeq {
		conv.statusSeq = seq
	}
	if id != "" {
		conv.statusConvID = id
		for pid, p := range conv.pending {
			if pid != id && p.seq <= conv.statusSeq {
				delete(conv.pending, pid)
			}
		}
	}
}

func (c *conversations) deferCandidate(s *session.Session, seq int64, id, path string, ev agent.Event, fromStatus bool, usage *protocol.Usage) bool {
	if id == "" || path == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.sessions[s]
	if !ok || (seq > 0 && seq <= conv.seq) {
		return false
	}
	if conv.pending == nil {
		conv.pending = map[string]*pendingSwitch{}
	}
	cur := conv.pending[id]
	if cur == nil {
		if len(conv.pending) >= maxPendingSwitches {
			var oldestID string
			var oldestSeq int64
			for pid, p := range conv.pending {
				if oldestID == "" || p.seq < oldestSeq {
					oldestID, oldestSeq = pid, p.seq
				}
			}
			if oldestID != "" {
				delete(conv.pending, oldestID)
			}
		}
		cur = &pendingSwitch{id: id, path: path, seq: seq}
		conv.pending[id] = cur
	} else {
		if seq > cur.seq {
			cur.seq = seq
		}
		cur.path = path
	}
	if fromStatus {
		if seq >= cur.statusSeq {
			cur.fromStatus = true
			cur.statusSeq = seq
			cur.statusKind = ev.Kind
			if usage != nil {
				cur.usage = proto.CloneOf(usage)
			}
		}
	} else {
		switch ev.Kind {
		case agent.Started:
			if seq > cur.startedSeq {
				cur.startedSeq = seq
			}
		case agent.Prompted:
			if seq > cur.promptedSeq {
				cur.promptedSeq = seq
				cur.promptedEv = ev
			}
		}
	}
	return true
}

func (c *conversations) pendingList(s *session.Session) []*pendingSwitch {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.sessions[s]
	if !ok || len(conv.pending) == 0 {
		return nil
	}
	out := make([]*pendingSwitch, 0, len(conv.pending))
	for _, p := range conv.pending {
		out = append(out, p.clone())
	}
	slices.SortFunc(out, func(a, b *pendingSwitch) int {
		if n := cmp.Compare(a.seq, b.seq); n != 0 {
			return n
		}
		return cmp.Compare(a.id, b.id)
	})
	return out
}

func (c *conversations) peekPending(s *session.Session, id string) *pendingSwitch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		return conv.pending[id].clone()
	}
	return nil
}

func (c *conversations) takePending(s *session.Session, id string) *pendingSwitch {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.sessions[s]
	if !ok {
		return nil
	}
	p := conv.pending[id]
	if p != nil {
		delete(conv.pending, id)
	}
	return p.clone()
}

func (c *conversations) deletePending(s *session.Session, id string, seq int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conv, ok := c.sessions[s]
	if !ok {
		return
	}
	if p := conv.pending[id]; p != nil && p.seq <= seq {
		delete(conv.pending, id)
	}
}

// claim is what the hook has said of s: whether it follows s at all, and
// the log it reported that the agent has yet to write.
func (c *conversations) claim(s *session.Session) (hooked bool, unseen string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		return conv.seq > 0, conv.unseen
	}
	return false, ""
}

// seen clears s's unwritten log once it is bound.
func (c *conversations) seen(s *session.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conv, ok := c.sessions[s]; ok {
		conv.unseen = ""
	}
}

func (d *Daemon) followConversations(ctx context.Context, runID uint64) {
	defer d.conversations.wg.Done()
	defer func() {
		d.conversations.mu.Lock()
		if d.conversations.runID == runID {
			d.conversations.running = false
		}
		d.conversations.mu.Unlock()
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		due, unseen, live, ok := d.conversations.due()
		if !ok {
			return
		}
		if len(due) > 0 {
			d.checkConversations(ctx, due)
		}
		for _, s := range unseen {
			if ctx.Err() != nil {
				return
			}
			d.checkReported(s)
		}
		for _, s := range live {
			if ctx.Err() != nil {
				return
			}
			d.refreshActivity(s)
		}
		d.conversations.forgetUnread(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// chatIdle is how long a conversation goes unread before the daemon lets
// go of what it read of it, and of what its readers were last sent.
const chatIdle = 5 * time.Minute

// forgetUnread lets go of the conversations no reader read for chatIdle.
func (c *conversations) forgetUnread(now time.Time) {
	c.mu.Lock()
	convs := make([]*conversation, 0, len(c.sessions))
	for _, conv := range c.sessions {
		convs = append(convs, conv)
	}
	c.mu.Unlock()
	for _, conv := range convs {
		if conv.chat.Forget(chatIdle, now) {
			conv.sent.forget()
		}
	}
}

// refreshActivity runs without a chat subscriber, including while the GUI
// is closed. A Stop hook calls it before advertising completion.
func (d *Daemon) refreshActivity(s *session.Session) {
	d.conversations.mu.Lock()
	conv := d.conversations.sessions[s]
	d.conversations.mu.Unlock()
	if conv == nil {
		return
	}
	conv.activityMu.Lock()
	defer conv.activityMu.Unlock()
	path := s.TranscriptPath()
	if path == "" {
		return
	}
	info := s.Info()
	if activity, err := conv.activity.Read(info, path); err == nil {
		s.ReportActivity(info.GetConversationId(), activity.Status, activity.At, activity.Said, activity.Agents)
		authErr := enrichAuthError(info.GetAgent(), d.sessionAuthEnv(s), activity.AuthError)
		s.ReportLogAuthError(info.GetConversationId(), authErr, activity.AuthErrorAt, activity.AuthClearedAt)
		s.ReportTasks(info.GetConversationId(), activity.Tasks)
		if activity.Goal != nil {
			goal := proto.CloneOf(activity.Goal)
			if goal.GetStatus() == protocol.GoalActive {
				saved, _ := d.savedEntry(s.ID())
				if d.acpBridge(s.ID()) == nil {
					if drv, ok := d.nativeSessionDriver(info, saved, d.agents()); ok {
						_, goal.CanEdit = drv.(agent.GoalEditor)
						_, goal.CanClear = drv.(agent.GoalClearer)
					}
				}
			}
			s.ReportGoal(info.GetConversationId(), goal)
		}
		d.loggedCommands.set(s.ID(), info.GetAgent(), activity.Commands)
	}
}

// checkConversations binds each session to the log its process has open for
// writing, all of them from one process listing.
func (d *Daemon) checkConversations(ctx context.Context, sessions []*session.Session) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	pids := make([]int, len(sessions))
	for i, s := range sessions {
		pids[i] = s.PID()
	}
	// Without a listing, every session falls back to its bound log.
	logs, _ := transcript.OpenLogs(ctx, pids)
	for _, s := range sessions {
		info := s.Info()
		id, path, err := transcript.Identify(info.GetAgent(), info.GetProject(), logs[s.PID()])
		if id == "" {
			// No writer found: keep the bound log while it is still the same
			// conversation, and only search the tree when it is not.
			if bound := s.TranscriptPath(); bound != "" && transcript.Verify(info, bound) == nil {
				continue
			}
			if info.GetConversationId() == "" {
				continue
			}
			path, err = transcript.Locate(ctx, info, s.TranscriptEnv())
			id = info.GetConversationId()
		}
		if err == nil && path != "" && (id != info.GetConversationId() || path != s.TranscriptPath()) {
			d.bindPolled(s, id, path)
		}
	}
}

// reportConversation binds a session to the conversation its agent's hook
// reported, in a report numbered seq. The log may not be written yet,
// after a fresh start or /clear: then the ID is bound now, and the log once
// the agent writes it.
func (d *Daemon) reportConversation(s *session.Session, seq int64, ev agent.Event) error {
	return d.reportConversationFrom(s, seq, ev, false)
}

func (d *Daemon) reportConversationFrom(s *session.Session, seq int64, ev agent.Event, fromStatus bool) error {
	info := s.Info()
	id, path := ev.SessionID, ev.Transcript
	if id == "" {
		return nil // nothing to bind yet; the listing finds it
	}
	if path == "" {
		path = transcript.ExpectedLogPath(info.GetAgent(), s.TranscriptEnv(), id)
	}
	if path == "" {
		return nil // nothing to bind yet; the listing finds it
	}
	if !transcript.LogOf(info.GetAgent(), s.TranscriptEnv(), id, path) {
		return fmt.Errorf("%s is not where %s keeps conversation %q", path, info.GetAgent(), id)
	}
	info.ConversationId = id
	written := transcript.Verify(info, path) == nil
	d.conversations.binding.Lock()
	defer d.conversations.binding.Unlock()
	if _, hasSubFilter := agentreg.As[agent.SubAgentHooks](info.GetAgent()); hasSubFilter {
		switch d.classifyConversation(s, id, path) {
		case agent.ConversationSubAgent:
			return nil
		case agent.ConversationUnknown:
			d.conversations.deferCandidate(s, seq, id, path, ev, fromStatus, nil)
			return nil
		}
	}
	if !fromStatus {
		if statusID, _ := d.conversations.statusPin(s); statusID != "" && id != statusID {
			return nil
		}
	}
	bind, ok := d.conversations.report(s, seq, path, written)
	if !ok {
		return nil
	}
	return d.bindConversation(s, id, bind)
}

// bindPolled binds what the listing found, unless the agent's hook took
// over while it ran: what the hook says is newer.
func (d *Daemon) bindPolled(s *session.Session, id, path string) {
	d.conversations.binding.Lock()
	defer d.conversations.binding.Unlock()
	if hooked, _ := d.conversations.claim(s); hooked {
		return
	}
	if err := d.bindConversation(s, id, path); err != nil {
		d.log.Warn("save conversation", "session", s.ID(), "err", err)
	}
}

// checkReported binds the log a hook reported once the agent has written it,
// and re-evaluates deferred conversation candidates once their first record
// or subagent metadata lands on disk.
func (d *Daemon) checkReported(s *session.Session) {
	var toCheckpoint []*pendingSwitch
	d.conversations.binding.Lock()
	for _, p := range d.conversations.pendingList(s) {
		role := d.classifyConversation(s, p.id, p.path)
		switch role {
		case agent.ConversationSubAgent:
			d.conversations.deletePending(s, p.id, p.seq)
			if p.startedSeq > 0 {
				if parentID := s.Info().GetConversationId(); parentID != "" && parentID != p.id {
					s.ReportSubagent(parentID, p.id, true, p.startedSeq)
				}
			}
		case agent.ConversationUnknown:
			// Still missing, empty, or partially written: keep waiting.
		case agent.ConversationForeground:
			statusID, statusSeq := d.conversations.statusPin(s)
			if statusID != "" && p.id != statusID {
				if !p.fromStatus || (p.statusSeq > 0 && p.statusSeq <= statusSeq) {
					if statusSeq >= p.seq {
						d.conversations.deletePending(s, p.id, p.seq)
					}
					continue
				}
			}
			prevConvID := s.Info().GetConversationId()
			d.conversations.deletePending(s, p.id, p.seq)
			if bind, ok := d.conversations.report(s, p.seq, p.path, true); ok {
				if err := d.bindConversation(s, p.id, bind); err != nil {
					d.log.Warn("save conversation", "session", s.ID(), "err", err)
					continue
				}
				if p.fromStatus && p.statusSeq > statusSeq {
					d.conversations.commitStatusPin(s, p.id, p.statusSeq)
				}
				if p.usage != nil {
					s.Report(p.usage)
				}
				d.applyPendingLifecycleLocked(s, prevConvID, p)
				if p.promptedSeq > 0 && !(p.fromStatus && p.statusKind == agent.Idle && p.statusSeq > p.promptedSeq) {
					toCheckpoint = append(toCheckpoint, p)
				}
			}
		}
	}
	info := s.Info()
	_, path := d.conversations.claim(s)
	if path != "" && transcript.Verify(info, path) == nil {
		if err := d.bindConversation(s, info.GetConversationId(), path); err != nil {
			d.log.Warn("save conversation", "session", s.ID(), "err", err)
		} else {
			d.conversations.seen(s)
		}
	}
	d.conversations.binding.Unlock()

	if len(toCheckpoint) > 0 {
		ctx := d.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		for _, p := range toCheckpoint {
			d.checkpointTurn(ctx, s, p.promptedSeq, p.promptedEv)
		}
	}
}

func (d *Daemon) bindConversation(s *session.Session, id, path string) error {
	d.sessionMu.Lock()
	live, ok := d.sessions.get(s.ID())
	if !ok || live != s {
		d.sessionMu.Unlock()
		return nil
	}
	previous, ok := d.saved[s.ID()]
	if !ok {
		d.sessionMu.Unlock()
		return nil
	}
	next := previous
	next.Info = proto.CloneOf(previous.Info)
	next.Info.ConversationId = id
	next.TranscriptPath = path
	d.saved[s.ID()] = next
	if err := d.saveSessionsLocked(); err != nil {
		d.saved[s.ID()] = previous
		d.sessionMu.Unlock()
		return err
	}
	s.SetConversation(id, path)
	d.sessionMu.Unlock()
	d.refreshSessionDynamicCaps(s)
	return nil
}

// chatForSession always reads the attached process's conversation. A client
// cannot silently select unrelated history while typing into this PTY.
func (d *Daemon) chatForSession(ctx context.Context, s *session.Session, span transcript.Span) (*protocol.Chat, error) {
	info := s.Info()
	if config.IsSSHNodeID(info.GetNodeId()) {
		return &protocol.Chat{Supported: false}, nil
	}
	if path := s.TranscriptPath(); path != "" {
		cache := d.conversations.chatCache(s)
		var chat *protocol.Chat
		var err error
		if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
			if cache == nil {
				cache = new(transcript.Cache)
			}
			chat, err = cache.ReadOMPTree(info, path, span)
		} else if cache == nil {
			chat, err = transcript.ReadBound(info, path, span)
		} else {
			chat, err = cache.ReadBound(info, path, span)
		}
		if err != nil && unwrittenOMPRPCTranscript(info, path) {
			err = nil
		}
		return chat, err
	}
	return transcript.Read(ctx, info, s.TranscriptEnv())
}

// chatForSaved reads span of a stopped or asleep saved session's conversation.
func (d *Daemon) chatForSaved(ctx context.Context, info *protocol.SessionInfo, saved savedSession, span transcript.Span) (*protocol.Chat, error) {
	if !transcript.SupportedFor(info.GetAgent(), saved.TranscriptPath) || config.IsSSHNodeID(info.GetNodeId()) {
		return &protocol.Chat{Supported: false}, nil
	}
	if saved.TranscriptPath != "" {
		var chat *protocol.Chat
		var err error
		if saved.isOMPRPC() {
			var cache transcript.Cache
			chat, err = cache.ReadOMPTree(info, saved.TranscriptPath, span)
		} else {
			chat, err = transcript.ReadBound(info, saved.TranscriptPath, span)
		}
		if err != nil && !saved.OMPTranscriptExpected && unwrittenOMPRPCTranscript(info, saved.TranscriptPath) {
			err = nil
		}
		return chat, err
	}
	return transcript.Read(ctx, info, d.savedTranscriptEnv(saved))
}

func unwrittenOMPRPCTranscript(info *protocol.SessionInfo, path string) bool {
	if info.GetAgentProtocol() != agentspec.ProtocolOMPRPC || path == "" {
		return false
	}
	stat, err := homefs.Stat(path)
	return os.IsNotExist(err) || err == nil && stat.Mode().IsRegular() && stat.Size() == 0
}

func (d *Daemon) savedTranscriptEnv(saved savedSession) map[string]string {
	req := saved.Request
	if req == nil {
		return transcript.Env(os.Environ(), nil)
	}
	launch, err := saved.resolveLaunch(req, req.GetEnv(), d.agents())
	if err != nil {
		return transcript.Env(os.Environ(), req.GetEnv())
	}
	switch {
	case saved.Sandbox != "":
		// Its conversation is in its sandbox home.
		if env, _, err := agentspec.SandboxHomeEnv(req.GetAgent()); err == nil && env != nil {
			if launch.Env == nil {
				launch.Env = map[string]string{}
			}
			maps.Copy(launch.Env, env)
		}
	case d.isolateHome():
		_ = agentspec.ApplyIsolatedHome(req.GetAgent(), &launch)
	}
	return transcript.Env(os.Environ(), launch.Env)
}

// usageForSession reads only the tokens of the conversation bound to s,
// without its messages; none before one is bound.
func (d *Daemon) usageForSession(s *session.Session) (*protocol.Usage, error) {
	path := s.TranscriptPath()
	if path == "" {
		return nil, nil
	}
	info := s.Info()
	cache := d.conversations.chatCache(s)
	if cache == nil {
		cache = &transcript.Cache{}
	}
	usage, err := cache.ReadUsage(info, path)
	if err != nil && unwrittenOMPRPCTranscript(info, path) {
		return nil, nil
	}
	return usage, err
}

// claimedLocked is the conversations saved sessions other than id hold.
func (d *Daemon) claimedLocked(id string) map[string]bool {
	claimed := map[string]bool{}
	for other, entry := range d.saved {
		if other != id && entry.Info.GetConversationId() != "" {
			claimed[entry.Info.GetConversationId()] = true
		}
	}
	return claimed
}

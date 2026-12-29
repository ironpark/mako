package gui

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// pollInterval is how often the mesh's nodes and sessions are refreshed.
const pollInterval = 2 * time.Second

// pollWatchGap is the minimum interval between daemon-watch-triggered polls
// so bursts of agent status/output changes coalesce into one trailing poll
// instead of fetching ListSessions back to back.
const pollWatchGap = 300 * time.Millisecond

// pollWatchNoopMaxGap caps the backoff applied when consecutive watch-triggered
// session polls return no normalized change (for example, rapid LastMessage
// updates on working agents whose minute-truncated timestamp did not move).
const pollWatchNoopMaxGap = 2 * time.Second

var deterministicProtoMarshal = proto.MarshalOptions{Deterministic: true}

type cachedProto[T proto.Message] struct {
	wire []byte
	msg  T
	seq  uint64
}

// pollCache keeps worker-side normalized snapshots and serialized wire forms
// so unchanged SessionInfo/Node messages reuse their prior pointers across
// polls (letting signal equality short-circuit by pointer identity without
// protoreflect allocations) and session-only watch polls keep live-node state.
type pollCache struct {
	mu           sync.Mutex
	gen          int
	seq          uint64
	cli          *client.Client
	self         *protocol.Node
	selfWire     []byte
	hasNodes     bool
	lastNodesAt  time.Time
	lastNodes    []*protocol.Node
	nodeWire     map[string]cachedProto[*protocol.Node]
	nodeSeen     map[string]time.Time // reachable node ID -> LastSeen
	hasSessions  bool
	lastSessions []*protocol.SessionInfo
	sessionWire  map[string]cachedProto[*protocol.SessionInfo]
	lastPrinted  map[string]time.Time
	lastLogged   map[string]bool
	scratch      []byte
}

func (c *pollCache) resetLocked(gen int) {
	c.gen = gen
	c.cli = nil
	c.self = nil
	c.selfWire = c.selfWire[:0]
	c.hasNodes = false
	c.lastNodesAt = time.Time{}
	c.lastNodes = nil
	clear(c.nodeWire)
	clear(c.nodeSeen)
	c.hasSessions = false
	c.lastSessions = nil
	clear(c.sessionWire)
	c.lastPrinted = nil
	c.lastLogged = nil
}

func (c *pollCache) canonicalizeSelfLocked(cli *client.Client, fresh *protocol.Node) (*protocol.Node, bool) {
	if fresh != nil {
		fresh.LastSeen = nil
	}
	if fresh == nil {
		changed := c.self != nil
		c.cli = cli
		c.self = nil
		c.selfWire = c.selfWire[:0]
		return nil, changed
	}
	buf, err := deterministicProtoMarshal.MarshalAppend(c.scratch[:0], fresh)
	if err == nil {
		c.scratch = buf
		if c.self != nil && bytes.Equal(c.selfWire, buf) {
			c.cli = cli
			return c.self, false
		}
		c.selfWire = append(c.selfWire[:0], buf...)
	} else {
		c.selfWire = c.selfWire[:0]
	}
	c.cli = cli
	c.self = fresh
	return fresh, true
}

func canonicalizeProtoSlice[T proto.Message](
	list []T,
	idOf func(T) string,
	cache *map[string]cachedProto[T],
	scratch *[]byte,
	seq uint64,
) {
	if len(list) == 0 {
		if *cache != nil {
			clear(*cache)
		}
		return
	}
	if *cache == nil {
		*cache = make(map[string]cachedProto[T], len(list))
	}
	m := *cache
	for i, msg := range list {
		id := idOf(msg)
		if id == "" {
			continue
		}
		buf, err := deterministicProtoMarshal.MarshalAppend((*scratch)[:0], msg)
		if err != nil {
			continue
		}
		*scratch = buf
		if prev, ok := m[id]; ok {
			if prev.seq == seq {
				continue // duplicate ID in same response: do not alias
			}
			if bytes.Equal(prev.wire, buf) {
				list[i] = prev.msg
				prev.seq = seq
				m[id] = prev
				continue
			}
			wire := append(prev.wire[:0], buf...)
			m[id] = cachedProto[T]{wire: wire, msg: msg, seq: seq}
			continue
		}
		wire := make([]byte, len(buf))
		copy(wire, buf)
		m[id] = cachedProto[T]{wire: wire, msg: msg, seq: seq}
	}
	if len(m) > len(list) {
		for id, entry := range m {
			if entry.seq != seq {
				delete(m, id)
			}
		}
	}
}

func samePtrSlice[T comparable](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func liveFromSeen(selfID string, seen map[string]time.Time, now time.Time) map[string]bool {
	live := make(map[string]bool, 1+len(seen))
	live[selfID] = true
	for id, at := range seen {
		if now.Sub(at) <= liveWithin {
			live[id] = true
		}
	}
	return live
}

func sessionPrintedTime(s *protocol.SessionInfo) time.Time {
	t := protocol.TimeOf(s.GetLastMessage())
	if t.IsZero() {
		t = protocol.TimeOf(s.GetLastOutput())
	}
	if t.IsZero() {
		return time.Time{}
	}
	return t.Truncate(time.Minute)
}

func printedMatches(prev map[string]time.Time, sessions []*protocol.SessionInfo) bool {
	if prev == nil {
		return false
	}
	count := 0
	for _, s := range sessions {
		t := sessionPrintedTime(s)
		if t.IsZero() {
			if _, ok := prev[s.GetId()]; ok {
				return false
			}
			continue
		}
		got, ok := prev[s.GetId()]
		if !ok || !got.Equal(t) {
			return false
		}
		count++
	}
	return count == len(prev)
}

func sessionLogged(s *protocol.SessionInfo) bool {
	return s.GetLastMessage() != nil && !s.GetUnlogged()
}

func loggedMatches(prev map[string]bool, sessions []*protocol.SessionInfo) bool {
	if prev == nil {
		return false
	}
	count := 0
	for _, s := range sessions {
		if !sessionLogged(s) {
			if prev[s.GetId()] {
				return false
			}
			continue
		}
		if !prev[s.GetId()] {
			return false
		}
		count++
	}
	return count == len(prev)
}

// connState describes the link to the daemon the GUI talks through.
type connState struct {
	OK   bool
	Err  string
	Self *protocol.Node
}

// daemonLink is what the window shares between the UI goroutine and the
// workers that poll and watch its daemon: which daemon to talk to, the
// client dialed to it, and the flags that pace the poll. Every field of it
// is safe to use from any goroutine; the model's other fields are not, but
// for devicesAt, which only the poll touches.
type daemonLink struct {
	addr string // the -daemon flag; Prefs.Daemon overrides it. Set once.

	mu        sync.Mutex // guards the fields below
	cli       *client.Client
	daemon    string // the external daemon's address from the settings
	embedAddr string // the app's own daemon, while it runs
	gen       int    // counts the swaps, so a dial can tell it was outrun

	// linked says the window knows which daemon to talk to; until then a
	// poll or request waits rather than dialing an address nothing may answer.
	statusMu sync.RWMutex
	linked   bool
	unlinked bool
	wakeCh   chan struct{}
	kick     chan struct{} // polls now rather than at the next tick
	soon     chan struct{} // polls after at least pollWatchGap since the last poll
	// watching is set while the daemon tells the GUI of changes, which
	// then polls seldom.
	watching atomic.Bool
	// approveInApp mirrors the setting for the polling worker.
	approveInApp atomic.Bool
	// endWatch ends the watch stream open, nil for none, so the next asks
	// again whether this window holds approvals, as the setting changed.
	endWatch atomic.Pointer[context.CancelFunc]
	// endClientActionsWatch ends the WatchClientActions stream open, nil for
	// none, so sleep/wake resume reconnects immediately.
	endClientActionsWatch atomic.Pointer[context.CancelFunc]
	// nodesStale, sessionsStale, accessStale, wsStale and devicesStale say
	// the next poll asks for each domain again, as the daemon says it
	// changed; they start set (devices are first asked for as model.devicesAt
	// is zero) so watch-triggered polls fetch only what changed.
	nodesStale    atomic.Bool
	sessionsStale atomic.Bool
	accessStale   atomic.Bool
	wsStale       atomic.Bool
	devicesStale  atomic.Bool
	// pluginsStale, customActionsStale, agentBlocksStale, configStale, and
	// doctorStale say the next poll reloads plugins, custom actions, agent
	// blocks, synced config, or node diagnostics.
	pluginsStale       atomic.Bool
	customActionsStale atomic.Bool
	agentBlocksStale   atomic.Bool
	configStale        atomic.Bool
	doctorStale        atomic.Bool
	// noopStreak counts consecutive watch-triggered session polls whose
	// normalized snapshot matched the previous poll, used to back off
	// LastMessage-only watch bursts up to pollWatchNoopMaxGap.
	noopStreak atomic.Int32
	cache      pollCache
}

func newDaemonLink(addr, daemon string) *daemonLink {
	l := &daemonLink{
		addr:   addr,
		daemon: daemon,
		kick:   make(chan struct{}, 1),
		soon:   make(chan struct{}, 1),
		wakeCh: make(chan struct{}),
	}
	l.stale()
	return l
}

func (l *daemonLink) setLinked(ok bool) {
	l.statusMu.Lock()
	defer l.statusMu.Unlock()
	if l.linked == ok && !l.unlinked {
		return
	}
	l.linked = ok
	l.unlinked = false
	close(l.wakeCh)
	l.wakeCh = make(chan struct{})
}

func (l *daemonLink) setPending() {
	l.statusMu.Lock()
	defer l.statusMu.Unlock()
	if !l.linked && !l.unlinked {
		return
	}
	l.linked = false
	l.unlinked = false
	close(l.wakeCh)
	l.wakeCh = make(chan struct{})
}

func (l *daemonLink) setUnlinked() {
	l.statusMu.Lock()
	defer l.statusMu.Unlock()
	if !l.linked && l.unlinked {
		return
	}
	l.linked = false
	l.unlinked = true
	close(l.wakeCh)
	l.wakeCh = make(chan struct{})
}

func (l *daemonLink) isLinked() bool {
	l.statusMu.RLock()
	defer l.statusMu.RUnlock()
	return l.linked
}

func (l *daemonLink) waitLinked(ctx context.Context) error {
	for {
		l.statusMu.RLock()
		linked := l.linked
		unlinked := l.unlinked
		wake := l.wakeCh
		l.statusMu.RUnlock()

		if linked {
			return nil
		}
		if unlinked {
			return errors.New("daemon is not connected")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

func (l *daemonLink) targetLocked() string {
	switch {
	case l.embedAddr != "":
		return l.embedAddr
	case l.daemon != "":
		return l.daemon
	}
	return l.addr
}

// client returns a connected client, dialing on first use or after a
// failure. It dials without the lock, so the UI goroutine pointing the
// link elsewhere meanwhile does not wait out a dial to an address nothing
// answers; a client dialed to an address the link has since left is
// closed and the new one dialed, and one dialed while another worker's
// was kept gives way to it.
func (l *daemonLink) client(ctx context.Context) (*client.Client, error) {
	if err := l.waitLinked(ctx); err != nil {
		return nil, err
	}
	for {
		l.mu.Lock()
		if c := l.cli; c != nil {
			l.mu.Unlock()
			return c, nil
		}
		addr, gen := l.targetLocked(), l.gen
		l.mu.Unlock()
		dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		c, err := client.Dial(dialCtx, addr)
		cancel()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		switch {
		case l.gen != gen:
			l.mu.Unlock()
			_ = c.Close()
			continue
		case l.cli != nil:
			kept := l.cli
			l.mu.Unlock()
			_ = c.Close()
			return kept, nil
		}
		l.cli = c
		l.mu.Unlock()
		return c, nil
	}
}

// lost closes c, and forgets it if it is still the link's client, so the
// next request dials again, when err says the daemon is out of reach: the
// streams c holds, terminals, tunnels and watches, then go with it. A
// request that failed otherwise, past its deadline on a busy daemon or cut
// off on the way, leaves c and those streams be: each request is a
// connection of its own, and the next asks again.
func (l *daemonLink) lost(c *client.Client, err error) {
	if !client.Unreachable(err) {
		return
	}
	l.mu.Lock()
	dropped := l.cli == c
	if dropped {
		l.cli = nil
	}
	l.mu.Unlock()
	if dropped {
		l.stale()
	}
	_ = c.Close()
}

// hangUp closes the client, so the next request dials again.
func (l *daemonLink) hangUp() { l.swap(func() {}) }

// setDaemon points the link at the external daemon the settings name, ""
// for the -daemon flag's.
func (l *daemonLink) setDaemon(addr string) { l.swap(func() { l.daemon = addr }) }

// setEmbedded points the link at the app's own daemon, "" for none.
func (l *daemonLink) setEmbedded(addr string) { l.swap(func() { l.embedAddr = addr }) }

// swap closes the client, running set under the lock as it lets it go,
// and has the poll ask again for what a new daemon may hold otherwise.
func (l *daemonLink) swap(set func()) {
	l.mu.Lock()
	c := l.cli
	l.cli = nil
	l.gen++
	set()
	l.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	l.stale()
}

// externalAddr returns the external daemon's socket address (Prefs.Daemon if
// set, else the -daemon flag / default socket). Safe to call from any goroutine.
func (l *daemonLink) externalAddr() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.daemon != "" {
		return l.daemon
	}
	return l.addr
}

// generation counts the daemons the link has pointed at, so that an
// answer of one it left can be told.
func (l *daemonLink) generation() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gen
}

// stale asks the next poll for nodes, sessions, Access and the workspace again.
func (l *daemonLink) stale() {
	l.nodesStale.Store(true)
	l.sessionsStale.Store(true)
	l.accessStale.Store(true)
	l.wsStale.Store(true)
	l.pluginsStale.Store(true)
	l.customActionsStale.Store(true)
	l.agentBlocksStale.Store(true)
	l.doctorStale.Store(true)
	l.noopStreak.Store(0)
}

// hasNonSessionStale reports whether any domain other than Sessions is marked
// stale and waiting for a watch-triggered poll.
func (l *daemonLink) hasNonSessionStale() bool {
	return l.nodesStale.Load() ||
		l.accessStale.Load() ||
		l.wsStale.Load() ||
		l.devicesStale.Load() ||
		l.pluginsStale.Load() ||
		l.customActionsStale.Load() ||
		l.agentBlocksStale.Load() ||
		l.configStale.Load() ||
		l.doctorStale.Load()
}

// watchGap returns the minimum spacing before the next watch-triggered poll.
// Real changes and non-session domains use pollWatchGap; consecutive no-op
// session-only watch polls back off exponentially up to pollWatchNoopMaxGap.
func (l *daemonLink) watchGap() time.Duration {
	if l.hasNonSessionStale() {
		return pollWatchGap
	}
	streak := l.noopStreak.Load()
	if streak <= 0 {
		return pollWatchGap
	}
	return min(pollWatchGap<<min(streak, 4), pollWatchNoopMaxGap)
}

// setApproveInApp mirrors the setting, and has the watch stream asked
// again once it changes.
func (l *daemonLink) setApproveInApp(on bool) {
	if l.approveInApp.Swap(on) == on {
		return
	}
	if end := l.endWatch.Load(); end != nil {
		(*end)()
	}
}

// pollNow has the poll run now rather than at its next tick.
func (l *daemonLink) pollNow() {
	l.nodesStale.Store(true)
	l.sessionsStale.Store(true)
	l.noopStreak.Store(0)
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// pollSoon schedules a watch-triggered poll, coalesced so bursts of daemon
// change notifications run at most once per pollWatchGap.
func (l *daemonLink) pollSoon() {
	if l.soon == nil {
		l.pollNow()
		return
	}
	select {
	case l.soon <- struct{}{}:
	default:
	}
}

// The workers ---------------------------------------------------------------

// start begins polling the daemon. post delivers work to the UI goroutine.
func (m *model) start(ctx context.Context, post func(func())) {
	m.post = post
	m.applyDaemonMode()
	m.loadExtensions()
	go runPollLoopAdaptive(ctx, m.link.kick, m.link.soon, func() time.Duration {
		if m.link.watching.Load() {
			return watchedPollInterval
		}
		return pollInterval
	}, pollWatchGap, m.link.watchGap, func(periodic bool) { m.pollWith(ctx, periodic) })
	go m.watch(ctx)
	go m.watchClientActions(ctx)
	go m.watchActionPrompts(ctx)
	go m.watchOpenTargets(ctx)
}

// runPollLoop runs poll immediately, then waits for the next periodic tick,
// an urgent kick (immediate), or a watch-triggered soon signal (leading-edge
// immediate when quiet, trailing-edge coalesced to at least minGap after the
// previous poll finishes).
func runPollLoop(ctx context.Context, kick, soon <-chan struct{}, every func() time.Duration, minGap time.Duration, poll func()) {
	runPollLoopAdaptive(ctx, kick, soon, every, minGap, func() time.Duration { return minGap }, func(bool) { poll() })
}

// runPollLoopAdaptive is runPollLoop with a dynamic watch coalescing gap and a
// periodic flag indicating whether the run came from the periodic fallback
// timer (or the initial run). If a higher-priority signal lowers gap() while
// waiting in a longer no-op backoff, the pending gap timer shrinks immediately.
func runPollLoopAdaptive(ctx context.Context, kick, soon <-chan struct{}, every func() time.Duration, baseGap time.Duration, gap func() time.Duration, poll func(periodic bool)) {
	periodic := true
	for {
		// Drain signals queued prior to starting this poll so they are
		// satisfied by this run; signals arriving during poll remain queued.
		select {
		case <-kick:
		default:
		}
		if soon != nil {
			select {
			case <-soon:
			default:
			}
		}
		poll(periodic)
		periodic = false
		lastDone := time.Now()
		timer := time.NewTimer(every())
		var gapTimer *time.Timer
		var gapCh <-chan time.Time
		var gapTarget time.Time
		soonCh := soon
	waitNext:
		select {
		case <-ctx.Done():
			timer.Stop()
			if gapTimer != nil {
				gapTimer.Stop()
			}
			return
		case <-kick:
			timer.Stop()
			if gapTimer != nil {
				gapTimer.Stop()
			}
		case <-timer.C:
			if gapTimer != nil {
				gapTimer.Stop()
			}
			periodic = true
		case <-gapCh:
			timer.Stop()
		case <-soonCh:
			d := gap()
			if rem := d - time.Since(lastDone); rem > 0 {
				target := lastDone.Add(d)
				if gapTimer == nil {
					gapTimer = time.NewTimer(rem)
					gapCh = gapTimer.C
					gapTarget = target
				} else if target.Before(gapTarget) {
					if !gapTimer.Stop() {
						select {
						case <-gapTimer.C:
						default:
						}
					}
					gapTimer.Reset(rem)
					gapTarget = target
				}
				if d <= baseGap {
					soonCh = nil
				}
				goto waitNext
			}
			timer.Stop()
			if gapTimer != nil {
				gapTimer.Stop()
			}
		}
	}
}

// watchedPollInterval is how often the GUI polls while its daemon tells
// it of changes, as a check on a change it missed.
const watchedPollInterval = 15 * time.Second

// watch follows the daemon's changes, polling as soon as one comes, for as
// long as the daemon offers them; an older daemon does not, and is polled.
func (m *model) watch(ctx context.Context) {
	for ctx.Err() == nil {
		wait := time.Second
		// Nothing is followed until the window knows which daemon it has.
		if m.link.isLinked() {
			if c, err := m.link.client(ctx); err == nil {
				// The stream holds the daemon's approvals for this window
				// for as long as it stays open, rather than for a while
				// after each poll, which a quiet spell between two polls
				// outlasts: an approval asked then went to the terminal.
				// The stream's end is kept before the setting is read: a
				// change after ends the stream, and one before is read.
				wctx, cancel := context.WithCancel(ctx)
				m.link.endWatch.Store(&cancel)
				// The window takes secrets wherever it takes approvals
				// (secretapproval.go).
				approvals := m.link.approveInApp.Load()
				req := &protocol.Watch{Layouts: true, Approvals: approvals, Secrets: approvals}
				// The window shows the layout changes agents ask for.
				err = c.WatchAs(wctx, req, func(ch *protocol.Changed) {
					anyFlag := false
					nonSession := false
					if ch.GetNodes() {
						m.link.nodesStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if ch.GetSessions() {
						m.link.sessionsStale.Store(true)
						anyFlag = true
					}
					if ch.GetAccess() {
						m.link.accessStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if ch.GetWorkspace() {
						m.link.wsStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if ch.GetDevices() {
						m.link.devicesStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if ch.GetPlugins() {
						m.link.pluginsStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if ch.GetAgentBlocks() {
						m.link.agentBlocksStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if ch.GetConfig() {
						m.link.configStale.Store(true)
						anyFlag, nonSession = true, true
					}
					if !anyFlag {
						m.link.nodesStale.Store(true)
						m.link.sessionsStale.Store(true)
						nonSession = true
					}
					if nonSession {
						m.link.noopStreak.Store(0)
					}
					m.link.watching.Store(true)
					m.link.pollSoon()
				})
				m.link.endWatch.Store(nil)
				rewatched := wctx.Err() != nil && ctx.Err() == nil
				cancel()
				switch {
				case protocol.HasCode(err, protocol.CodeUnsupported):
					wait = time.Minute // an older daemon, which may be updated
				case rewatched:
					wait = 0
				default:
					// The stream broke off: watched again in a second,
					// on a client kept but for a daemon gone.
					m.link.lost(c, err)
					if m.link.watching.Swap(false) {
						m.link.pollNow()
					}
				}
			}
		}
		m.link.watching.Store(false)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// reconnect drops the daemon link so the next request dials again, as after
// the external address changed.
func (m *model) reconnect(daemon string) {
	m.leaveWorkspace()
	m.link.setDaemon(daemon)
	m.invalidateInstructions(true)
}

// unlink leaves the window with no daemon, as when the app's own stops.
func (m *model) unlink(reason string) {
	m.leaveWorkspace()
	m.link.setUnlinked()
	m.link.setEmbedded("")
	m.unlinkInstructions()
	m.dropConns()
	m.sessions.clearAttached()
	m.sessions.setConnError(reason)
}

// setLink points the window at the app's own daemon, or with "" back at the
// external one.
func (m *model) setLink(embedAddr string) {
	m.leaveWorkspace()
	m.link.setEmbedded(embedAddr)
	m.link.setLinked(true)
	m.sessions.clearConnError()
	m.sessions.clearRedials()
	m.link.pollNow()
	m.invalidateInstructions(true)
	// Terminals attached through the old link went with it.
	for _, id := range m.layout.peekTabs() {
		m.dropConn(id)
	}
	m.sessions.clearAttached()
	m.attachVisible()
}

// tailDaemonLog reads the local daemon's log tail off the UI goroutine while
// Settings ▸ This computer is showing the log view, posting to the UI only when the
// tailed lines actually change (or need clearing for a non-default socket).
func (m *model) tailDaemonLog() {
	if !m.daemonLog.watched() {
		return
	}
	post := m.post
	if post == nil {
		return
	}
	m.daemonLog.tail(func() []string {
		if !isDefaultDaemonSocket(m.link.externalAddr()) {
			return nil
		}
		logPath, err := daemonctl.LogPath("")
		if err != nil {
			return nil
		}
		logs, _ := daemonctl.TailLog(logPath, 400)
		return logs
	}, func(logs []string) {
		post(func() { signal.Set(m.settings.DaemonLog, logs) })
	})
}

// tailDaemonLogAsync triggers an immediate off-thread log tail when a Settings
// log view mounts.
func (m *model) tailDaemonLogAsync() {
	if m.post == nil || !m.daemonLog.watched() {
		return
	}
	go m.tailDaemonLog()
}

// poll fetches the mesh view on a worker and publishes it on the UI thread.
func (m *model) poll(ctx context.Context) { m.pollWith(ctx, false) }

// pollWith fetches only the stale domains (or nodes and sessions too on a
// periodic safety-net tick / when not watching) and publishes changes to the
// UI goroutine while reusing unchanged proto pointers.
func (m *model) pollWith(ctx context.Context, periodic bool) {
	if m.daemonLog.watched() {
		m.tailDaemonLog()
	}
	if !m.link.isLinked() {
		return // still deciding, or starting, which daemon to talk to
	}
	fail := func(err error) {
		m.post(func() {
			m.recoverLocalDaemon(err, func() { m.sessions.setConnError(err.Error()) })
		})
	}
	gen := m.link.generation()
	c, err := m.link.client(ctx)
	if err != nil {
		docStale := m.link.doctorStale.Swap(false)
		m.post(func() {
			if m.link.generation() != gen {
				return
			}
			if docStale {
				m.refreshDiagnosticsBackground()
			}
			m.recoverLocalDaemon(err, func() { m.sessions.setConnError(err.Error()) })
		})
		return
	}
	watching := m.link.watching.Load()

	m.link.cache.mu.Lock()
	if m.link.cache.gen != gen || (m.link.cache.cli != nil && m.link.cache.cli != c) {
		m.link.cache.resetLocked(gen)
	}
	nowPre := time.Now()
	needNodesRefresh := !m.link.cache.hasNodes || nowPre.Sub(m.link.cache.lastNodesAt) >= watchedPollInterval
	if !needNodesRefresh && len(m.link.cache.nodeSeen) > 0 {
		selfID := m.link.cache.self.GetId()
		for id, seenAt := range m.link.cache.nodeSeen {
			if id != selfID && nowPre.Sub(seenAt) > liveWithin/2 {
				needNodesRefresh = true
				break
			}
		}
	}
	needSessionsInit := !m.link.cache.hasSessions
	m.link.cache.mu.Unlock()

	nodesStale := m.link.nodesStale.Swap(false)
	sessionsStale := m.link.sessionsStale.Swap(false)
	fetchSessions := periodic || sessionsStale || !watching || needSessionsInit
	fetchNodes := periodic || nodesStale || !watching || needNodesRefresh
	wsStale := false
	restorePending := func() {
		if fetchNodes {
			m.link.nodesStale.Store(true)
		}
		if fetchSessions {
			m.link.sessionsStale.Store(true)
		}
		if wsStale {
			m.link.wsStale.Store(true)
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	var nodes []*protocol.Node
	if fetchNodes {
		nodes, err = c.Nodes(reqCtx)
		if err != nil {
			restorePending()
			m.link.lost(c, err)
			fail(err)
			return
		}
	}
	var sessions []*protocol.SessionInfo
	var pollStart time.Time
	if fetchSessions {
		// Approvals wait for this window's answer only while it offers one.
		approvals := m.link.approveInApp.Load()
		pollStart = time.Now()
		sessions, err = c.ListSessions(reqCtx, &protocol.ListSessions{Approvals: approvals, Secrets: approvals})
		if err != nil {
			restorePending()
			m.link.lost(c, err)
			fail(err)
			return
		}
	}
	// Access is asked for when it changed, or on every poll while the
	// daemon is not watched.
	accessStale := m.link.accessStale.Swap(false)
	fetchAccess := accessStale || !watching
	// The workspace too: at first, and when the daemon's changed.
	var ws *protocol.Workspace
	wsStale = m.link.wsStale.Swap(false)
	if wsStale || !watching {
		if ws, err = c.Workspace(reqCtx); err != nil {
			ws = nil // an older daemon
			askAgain(&m.link.wsStale, wsStale, err)
			if client.Unreachable(err) {
				restorePending()
				m.link.lost(c, err)
				fail(err)
				return
			}
		}
	}
	var access *protocol.AccessInfo
	if fetchAccess {
		if access, err = c.Access(reqCtx, &protocol.Access{}); err != nil {
			access = nil // the mesh is off on the daemon
			if askAgain(&m.link.accessStale, accessStale, err) {
				fetchAccess = false // what the window shows stays meanwhile
			}
			if client.Unreachable(err) {
				restorePending()
				m.link.lost(c, err)
				fail(err)
				return
			}
		}
	}
	// The plugins too, as the daemon says they changed; a daemon older
	// than plugins has none.
	var plugins *protocol.Plugins
	if pluginsStale := m.link.pluginsStale.Swap(false); pluginsStale || !watching {
		if plugins, err = c.Plugins(reqCtx); err != nil {
			plugins = nil
			askAgain(&m.link.pluginsStale, pluginsStale, err)
		}
	}
	// And the blocks its agents show.
	var agentBlocks *protocol.AgentBlocks
	if stale := m.link.agentBlocksStale.Swap(false); stale || !watching {
		if agentBlocks, err = c.AgentBlocks(reqCtx); err != nil {
			agentBlocks = nil
			askAgain(&m.link.agentBlocksStale, stale, err)
		}
	}
	configStale := m.link.configStale.Swap(false)
	var customActions *protocol.CustomActions
	if caStale := m.link.customActionsStale.Swap(false); caStale || configStale || !watching {
		if customActions, err = c.ListCustomActions(reqCtx, nil); err != nil {
			customActions = nil
			askAgain(&m.link.customActionsStale, caStale, err)
		}
	}
	docStale := m.link.doctorStale.Swap(false)

	// Client refreshes c.node from the daemon's Welcome frame on every stream,
	// so read c.Node() and canonicalize against selfWire so unchanged metadata
	// reuses the prior pointer while live Name/Agents/Caps changes propagate.
	freshSelf := c.Node()
	m.link.cache.mu.Lock()
	if m.link.cache.gen != gen || (m.link.cache.cli != nil && m.link.cache.cli != c) {
		m.link.cache.resetLocked(gen)
	}
	self, selfChanged := m.link.cache.canonicalizeSelfLocked(c, freshSelf)
	m.link.cache.mu.Unlock()

	now := time.Now()
	devices := m.fetchDevices(reqCtx, c, self)

	if !selfChanged && !fetchNodes && !fetchSessions && !fetchAccess && devices == nil && ws == nil && plugins == nil && agentBlocks == nil && customActions == nil && !configStale && !docStale {
		return
	}

	var nodesChanged bool
	var sessionsChanged bool
	var printedChanged bool
	var printed map[string]time.Time
	var loggedChanged bool
	var logged map[string]bool
	var live map[string]bool

	m.link.cache.mu.Lock()
	if m.link.cache.gen != gen {
		m.link.cache.resetLocked(gen)
		self, _ = m.link.cache.canonicalizeSelfLocked(c, freshSelf)
	}
	if fetchNodes {
		if m.link.cache.nodeSeen == nil {
			m.link.cache.nodeSeen = make(map[string]time.Time, len(nodes))
		} else {
			clear(m.link.cache.nodeSeen)
		}
		// Record reachable nodes' LastSeen before clearing it so session-only
		// polls still compute accurate live-node membership.
		for _, n := range nodes {
			if reachable(n) {
				m.link.cache.nodeSeen[n.GetId()] = protocol.TimeOf(n.GetLastSeen())
			}
			// LastSeen moves on every poll; leaving it out keeps an unchanged
			// mesh from rebuilding the sidebar.
			n.LastSeen = nil
		}
		m.link.cache.seq++
		canonicalizeProtoSlice(nodes, (*protocol.Node).GetId, &m.link.cache.nodeWire, &m.link.cache.scratch, m.link.cache.seq)
		nodesChanged = !m.link.cache.hasNodes || !samePtrSlice(m.link.cache.lastNodes, nodes)
		// Copy pointer slice into cache-owned backing array so the UI goroutine
		// owns nodes exclusively and cannot race with subsequent polls.
		m.link.cache.lastNodes = append(m.link.cache.lastNodes[:0], nodes...)
		m.link.cache.lastNodesAt = now
		m.link.cache.hasNodes = true
	}
	if fetchSessions || ws != nil {
		live = liveFromSeen(self.GetId(), m.link.cache.nodeSeen, now)
	}
	if fetchSessions {
		if printedMatches(m.link.cache.lastPrinted, sessions) {
			printed = m.link.cache.lastPrinted
		} else {
			printedChanged = true
			printed = make(map[string]time.Time, len(sessions))
			for i := range sessions {
				if t := sessionPrintedTime(sessions[i]); !t.IsZero() {
					printed[sessions[i].GetId()] = t
				}
			}
			m.link.cache.lastPrinted = printed
		}
		if loggedMatches(m.link.cache.lastLogged, sessions) {
			logged = m.link.cache.lastLogged
		} else {
			loggedChanged = true
			logged = map[string]bool{}
			for i := range sessions {
				if sessionLogged(sessions[i]) {
					logged[sessions[i].GetId()] = true
				}
			}
			m.link.cache.lastLogged = logged
		}
		for i := range sessions {
			// An agent's time is its conversation's last message: a redraw of
			// its screen says nothing new. Without one, it is the last print.
			sessions[i].LastOutput, sessions[i].LastMessage, sessions[i].Unlogged = nil, nil, false
			// An agent at work spins a glyph at the head of its title, which
			// the daemon then reports changed every second: without it, the
			// sessions read the same, and nothing showing them is rebuilt.
			sessions[i].Title = protocol.BareTitle(sessions[i].GetTitle())
		}
		m.link.cache.seq++
		canonicalizeProtoSlice(sessions, (*protocol.SessionInfo).GetId, &m.link.cache.sessionWire, &m.link.cache.scratch, m.link.cache.seq)
		sessionsChanged = !m.link.cache.hasSessions || !samePtrSlice(m.link.cache.lastSessions, sessions)
		// Copy pointer slice into cache-owned backing array because the UI
		// goroutine may mutate sessions in place (dropKilled, keepOpenedAt,
		// keepMoving).
		m.link.cache.lastSessions = append(m.link.cache.lastSessions[:0], sessions...)
		m.link.cache.hasSessions = true
	}
	m.link.cache.mu.Unlock()

	anyChanged := selfChanged || (fetchNodes && nodesChanged) || (fetchSessions && (sessionsChanged || printedChanged || loggedChanged)) ||
		fetchAccess || devices != nil || ws != nil || plugins != nil || agentBlocks != nil || customActions != nil || configStale || docStale
	if anyChanged {
		m.link.noopStreak.Store(0)
	} else if !periodic && fetchSessions {
		if streak := m.link.noopStreak.Load(); streak < 4 {
			m.link.noopStreak.CompareAndSwap(streak, streak+1)
		}
	}

	m.post(func() {
		if cur := m.sessions.peekConn(); !cur.OK || cur.Err != "" || cur.Self != self {
			wasDisconnected := !cur.OK || cur.Err != ""
			prevSelfID := cur.Self.GetId()
			m.sessions.setConnected(self)
			if wasDisconnected || (prevSelfID != "" && prevSelfID != self.GetId()) {
				m.invalidateInstructions(true)
			}
		}
		if fetchNodes {
			if nodesChanged || !samePtrSlice(m.sessions.peekNodes(), nodes) {
				noteAgents(nodes)
				signal.Set(m.sessions.Nodes, nodes)
			}
		}
		if fetchAccess {
			signal.Set(m.settings.Access, access)
			m.noteRequests(access)
		}
		if devices != nil {
			signal.Set(m.Devices, *devices)
		}
		if fetchSessions {
			// The sidebar keeps the folders it groups, so a folder outlives its
			// last session: killing that session leaves the folder to start
			// another in.
			m.keepProjects(sessions)
			m.joinClones(sessions)
		}
		if fetchNodes {
			m.pushProjects(nodes)
		}
		if fetchSessions {
			// A restarted daemon restores IDs as stopped, and an in-place resume
			// moves an exited session back to running. Discard old terminal links,
			// including hidden tabs, before displaying or re-attaching them.
			if !samePtrSlice(m.sessions.peekList(), sessions) {
				for _, info := range sessions {
					previous, known := m.session(info.GetId())
					if known && previous != info && shouldDropConnOnTransition(previous.GetState(), info.GetState()) {
						m.sessions.detachConn(info.GetId())
						m.sessions.clearRedial(info.GetId())
					}
				}
			}
			pollNow := time.Now()
			sessions = m.dropKilled(sessions, pollNow)
			sessions = m.keepOpenedAt(sessions, pollStart, pollNow, self.GetId())
			sessions = m.keepMoving(sessions, pollStart)
			m.sessions.keepLeads(sessions, pollStart)
			m.noteStatus(sessions)
			m.sessions.noteJobs(sessions, pollNow)
			m.noteWorktreeSetupStatuses(sessions)
			if !maps.Equal(signal.Peek(m.sessions.Logged), logged) {
				signal.Set(m.sessions.Logged, logged)
			}
			if !samePtrSlice(m.sessions.peekList(), sessions) {
				signal.Set(m.sessions.Sessions, sessions)
			}
			m.checkMoves(pollNow)
			m.retainSecretDrafts(sessions)
			m.dropLeftoverTabs(sessions, live, now)
			if !maps.EqualFunc(signal.Peek(m.sessions.Printed), printed, time.Time.Equal) {
				signal.Set(m.sessions.Printed, printed)
			}
			m.sessions.advanceMinute(time.Now())
			m.attachVisible()
			m.sleepIdle(time.Now())
			m.trimInactiveChats()
			m.web.expireStaleProfileCookies()
			m.syncTitles()
		}
		if ws != nil && m.link.generation() == gen {
			m.takeWorkspace(ws) // not of a daemon the window has left
		}
		if m.link.generation() == gen {
			if fetchSessions {
				m.tidyKeptSessions(sessions, live, now)
				m.tidyFoldedTeams(sessions, live, now)
				m.adoptExternalSessions(sessions, live)
			} else if ws != nil && !m.layout.wsAdopted {
				m.adoptExternalSessions(m.sessions.peekList(), live)
			}
		}
		if plugins != nil && m.link.generation() == gen {
			m.setPluginList(plugins)
			if m.settings.showingSection(addonSourcesSection) {
				m.loadRegistries()
			}
		}
		if agentBlocks != nil && m.link.generation() == gen {
			m.setAgentBlocks(agentBlocks.GetBlocks())
		}
		if customActions != nil && m.link.generation() == gen {
			m.setCustomActions(customActions)
		}
		if configStale && m.link.generation() == gen {
			m.reloadSyncedConfig()
		}
		if docStale && m.link.generation() == gen {
			m.refreshDiagnosticsBackground()
		}
	})
}

// askAgain marks stale again, as it was, for a request that failed on the
// way rather than the daemon refusing it, as one it does not know or
// cannot serve: it is asked again at the next poll. It reports whether
// the request failed on the way.
func askAgain(stale *atomic.Bool, was bool, err error) bool {
	if _, ok := errors.AsType[*protocol.CodedError](err); ok {
		return false
	}
	if was {
		stale.Store(true)
	}
	return true
}

// dropConn closes the terminal attached to the tab id, reporting whether
// there was one.
func (m *model) dropConn(id string) bool { return m.sessions.dropConn(id) }

// dropConns closes every terminal attached.
func (m *model) dropConns() { m.sessions.dropAllConns() }

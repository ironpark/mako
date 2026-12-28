package gui

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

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
	// accessStale, wsStale and devicesStale say the next poll asks for
	// Access, the workspace and the devices again, as the daemon says they
	// changed; the first two start set, and the devices are first asked
	// for as model.devicesAt is zero.
	accessStale  atomic.Bool
	wsStale      atomic.Bool
	devicesStale atomic.Bool
	// pluginsStale, customActionsStale, agentBlocksStale, configStale, and
	// doctorStale say the next poll reloads plugins, custom actions, agent
	// blocks, synced config, or node diagnostics.
	pluginsStale       atomic.Bool
	customActionsStale atomic.Bool
	agentBlocksStale   atomic.Bool
	configStale        atomic.Bool
	doctorStale        atomic.Bool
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
	if l.cli == c {
		l.cli = nil
	}
	l.mu.Unlock()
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

// stale asks the next poll for Access and the workspace again.
func (l *daemonLink) stale() {
	l.accessStale.Store(true)
	l.wsStale.Store(true)
	l.pluginsStale.Store(true)
	l.customActionsStale.Store(true)
	l.agentBlocksStale.Store(true)
	l.doctorStale.Store(true)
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
	go runPollLoop(ctx, m.link.kick, m.link.soon, func() time.Duration {
		if m.link.watching.Load() {
			return watchedPollInterval
		}
		return pollInterval
	}, pollWatchGap, func() { m.poll(ctx) })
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
		poll()
		lastDone := time.Now()
		timer := time.NewTimer(every())
		var gapTimer *time.Timer
		var gapCh <-chan time.Time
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
		case <-gapCh:
			timer.Stop()
		case <-soonCh:
			if rem := minGap - time.Since(lastDone); rem > 0 {
				soonCh = nil
				gapTimer = time.NewTimer(rem)
				gapCh = gapTimer.C
				goto waitNext
			}
			timer.Stop()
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
					if ch.GetAccess() {
						m.link.accessStale.Store(true)
					}
					if ch.GetWorkspace() {
						m.link.wsStale.Store(true)
					}
					if ch.GetDevices() {
						m.link.devicesStale.Store(true)
					}
					if ch.GetPlugins() {
						m.link.pluginsStale.Store(true)
					}
					if ch.GetAgentBlocks() {
						m.link.agentBlocksStale.Store(true)
					}
					if ch.GetConfig() {
						m.link.configStale.Store(true)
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
}

// unlink leaves the window with no daemon, as when the app's own stops.
func (m *model) unlink(reason string) {
	m.leaveWorkspace()
	m.link.setUnlinked()
	m.link.setEmbedded("")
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
func (m *model) poll(ctx context.Context) {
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
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	nodes, err := c.Nodes(reqCtx)
	if err != nil {
		m.link.lost(c, err)
		fail(err)
		return
	}
	// Approvals wait for this window's answer only while it offers one.
	approvals := m.link.approveInApp.Load()
	pollStart := time.Now()
	sessions, err := c.ListSessions(reqCtx, &protocol.ListSessions{Approvals: approvals, Secrets: approvals})
	if err != nil {
		m.link.lost(c, err)
		fail(err)
		return
	}
	// Access is asked for when it changed, or on every poll while the
	// daemon is not watched.
	accessStale := m.link.accessStale.Swap(false)
	fetchAccess := accessStale || !m.link.watching.Load()
	// The workspace too: at first, and when the daemon's changed.
	var ws *protocol.Workspace
	if wsStale := m.link.wsStale.Swap(false); wsStale || !m.link.watching.Load() {
		if ws, err = c.Workspace(reqCtx); err != nil {
			ws = nil // an older daemon
			askAgain(&m.link.wsStale, wsStale, err)
		}
	}
	var access *protocol.AccessInfo
	if fetchAccess {
		if access, err = c.Access(reqCtx, &protocol.Access{}); err != nil {
			access = nil // the mesh is off on the daemon
			if askAgain(&m.link.accessStale, accessStale, err) {
				fetchAccess = false // what the window shows stays meanwhile
			}
		}
	}
	// The plugins too, as the daemon says they changed; a daemon older
	// than plugins has none.
	var plugins *protocol.Plugins
	if pluginsStale := m.link.pluginsStale.Swap(false); pluginsStale || !m.link.watching.Load() {
		if plugins, err = c.Plugins(reqCtx); err != nil {
			plugins = nil
			askAgain(&m.link.pluginsStale, pluginsStale, err)
		}
	}
	// And the blocks its agents show.
	var agentBlocks *protocol.AgentBlocks
	if stale := m.link.agentBlocksStale.Swap(false); stale || !m.link.watching.Load() {
		if agentBlocks, err = c.AgentBlocks(reqCtx); err != nil {
			agentBlocks = nil
			askAgain(&m.link.agentBlocksStale, stale, err)
		}
	}
	configStale := m.link.configStale.Swap(false)
	var customActions *protocol.CustomActions
	if caStale := m.link.customActionsStale.Swap(false); caStale || configStale || !m.link.watching.Load() {
		if customActions, err = c.ListCustomActions(reqCtx, nil); err != nil {
			customActions = nil
			askAgain(&m.link.customActionsStale, caStale, err)
		}
	}
	docStale := m.link.doctorStale.Swap(false)
	self := c.Node()
	now := time.Now()
	live := liveNodes(self, nodes, now)
	// LastSeen moves on every poll; leaving it out keeps an unchanged mesh
	// from rebuilding the sidebar.
	for i := range nodes {
		nodes[i].LastSeen = nil
	}
	self.LastSeen = nil
	devices := m.fetchDevices(reqCtx, c, self)
	printed, logged := make(map[string]time.Time, len(sessions)), map[string]bool{}
	for i := range sessions {
		// An agent's time is its conversation's last message: a redraw of
		// its screen says nothing new. Without one, it is the last print.
		t := protocol.TimeOf(sessions[i].GetLastMessage())
		if t.IsZero() {
			t = protocol.TimeOf(sessions[i].GetLastOutput())
		}
		if !t.IsZero() {
			printed[sessions[i].GetId()] = t.Truncate(time.Minute)
		}
		if sessions[i].GetLastMessage() != nil && !sessions[i].GetUnlogged() {
			logged[sessions[i].GetId()] = true
		}
		sessions[i].LastOutput, sessions[i].LastMessage, sessions[i].Unlogged = nil, nil, false
		// An agent at work spins a glyph at the head of its title, which
		// the daemon then reports changed every second: without it, the
		// sessions read the same, and nothing showing them is rebuilt.
		sessions[i].Title = protocol.BareTitle(sessions[i].GetTitle())
	}
	m.post(func() {
		m.sessions.setConnected(self)
		noteAgents(nodes)
		signal.Set(m.sessions.Nodes, nodes)
		if fetchAccess {
			signal.Set(m.settings.Access, access)
			m.noteRequests(access)
		}
		if devices != nil {
			signal.Set(m.Devices, *devices)
		}
		// The sidebar keeps the folders it groups, so a folder outlives its
		// last session: killing that session leaves the folder to start
		// another in.
		m.keepProjects(sessions)
		m.joinClones(sessions)
		m.pushProjects(nodes)
		// A restarted daemon restores IDs as stopped, and an in-place resume
		// moves an exited session back to running. Discard old terminal links,
		// including hidden tabs, before displaying or re-attaching them.
		for _, info := range sessions {
			previous, known := m.session(info.GetId())
			if known && shouldDropConnOnTransition(previous.GetState(), info.GetState()) {
				m.sessions.detachConn(info.GetId())
				m.sessions.clearRedial(info.GetId())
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
		signal.Set(m.sessions.Logged, logged)
		signal.Set(m.sessions.Sessions, sessions)
		m.checkMoves(pollNow)
		m.retainSecretDrafts(sessions)
		m.dropLeftoverTabs(sessions, live, now)
		signal.Set(m.sessions.Printed, printed)
		m.sessions.advanceMinute(time.Now())
		m.attachVisible()
		m.sleepIdle(time.Now())
		m.trimInactiveChats()
		m.web.expireStaleProfileCookies()
		m.syncTitles()
		if ws != nil && m.link.generation() == gen {
			m.takeWorkspace(ws) // not of a daemon the window has left
		}
		if m.link.generation() == gen {
			m.tidyKeptSessions(sessions, live, now)
			m.tidyFoldedTeams(sessions, live, now)
			m.adoptExternalSessions(sessions, live)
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

package gui

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// sessionViewState owns the UI-goroutine-only mesh connection, node/session
// list, terminal attachment, unread/notification, launch-tab, per-session chat
// and usage overlay, hook dedup, and project-agent view state.
//
// Thread ownership: every field and method on sessionViewState MUST be accessed
// on the UI goroutine only. Workers hand results back via model.post / fetch /
// ggui.Async. Cross-goroutine state (daemonLink, windowRegistry, daemonLog,
// devicesAt, notifyFailed) stays completely separate from this struct.
type sessionViewState struct {
	// Mesh connection, nodes, sessions, and launchable agent targets.
	Conn     *ggui.StateValue[connState]
	Nodes    *ggui.StateValue[[]*protocol.Node]
	Sessions *ggui.StateValue[[]*protocol.SessionInfo]
	byID     *ggui.DerivedValue[map[string]*protocol.SessionInfo]   // Sessions by ID; see follow
	byParent *ggui.DerivedValue[map[string][]*protocol.SessionInfo] // Sessions by the ID of the one that started them; see goWith
	Agents   *ggui.StateValue[[]string]                             // what this node can launch, as agent:profile targets

	// Attachment, in-place resume, titles, unread attention, notices, and times.
	Attached *ggui.StateValue[[]string]        // tabs whose terminal is connected
	Resuming *ggui.StateValue[map[string]bool] // sessions with a ResumeSession RPC in flight
	Titles   *ggui.StateValue[map[string]string]
	// Unread are the sessions that finished or asked out of view; see attention.go.
	Unread *ggui.StateValue[map[string]bool]
	// seeing is the attention, by session, the window last told a daemon the
	// user saw, so it tells each once.
	seeing map[string]uint64
	// toastedNotices tracks the latest session Notice (by session start time
	// and seq) already surfaced as a toast in this window.
	toastedNotices map[string]toastedNotice
	// Logged are the sessions whose agent has all it was told in its log, so
	// that it finds that again, started anew.
	Logged *ggui.StateValue[map[string]bool]
	// Printed is when each session last said something, to the minute, kept
	// apart from Sessions so a busy program does not redraw every list of them;
	// Minute moves on each minute, so the times shown age.
	Printed *ggui.StateValue[map[string]time.Time]
	Minute  *ggui.StateValue[time.Time]
	// FoldedTeams are the agents whose teams the sidebar has folded; see sidebarteams.go.
	FoldedTeams *ggui.StateValue[map[string]bool]
	// foldedLeads are where those agents work, to tell the ones gone for good; see tidyFoldedTeams.
	foldedLeads map[string]foldedLead
	// jobClocks time the jobs the agents told of, by session; see rowprogress.go.
	jobClocks map[string]jobClock

	// Per-session chat views, image cache, and usage overlays.
	ChatModes  *ggui.StateValue[map[string]bool] // true shows chat; terminal stays attached
	chats      map[string]*chatState
	chatImages *imageCache
	usages     map[string]*usageState // for the usage overlay
	// UsagesRev counts the entries put in usages, which is no signal: a view
	// listing them reads it to see the ones added since it was built.
	UsagesRev *ggui.StateValue[int]

	// Session worktree/repo hook notification deduplication.
	hooksNoted      map[string]time.Time // command files told of as skipped/failed, when; see worktreehooks.go
	repoHooksNoted  map[string]time.Time // repositories' hooks files answered for, by node and file, when; see repohooks.go
	repoHooksAsking map[string]bool      // repositories' hooks files currently being asked about

	// Project agents panel view and per-node project scope push tracking.
	ProjectAgents         *ggui.StateValue[projectAgentsView]
	projectAgentsGen      uint64
	projectAgentsBusy     bool
	projectAgentsBusyRoot fileRoot
	projectsSent          map[string][]*protocol.ProjectScope // by node, the projects its daemon was last told

	// New-session launch tabs and last launched agent.
	launches  map[string]*launchState
	launchSeq int
	// RowOrder is the sidebar's agents and new sessions as the user last
	// arranged them together, nil with no new session placed; see launchrows.go.
	RowOrder  *ggui.StateValue[[]string]
	lastAgent string

	// Moves are the sessions' moves to other folders, by session; see
	// movesession.go.
	Moves *ggui.StateValue[map[string]*folderMove]

	// Terminal connections, recent open/kill reconciliation, subagent parent
	// memory, dial/redial tracking, and idle sleep state.
	conns              map[string]*termConn
	killed             map[string]time.Time        // sessions killed here, kept out of stale polls until killedLinger
	Folds              *ggui.StateValue[[]rowFold] // rows on their way out of the sidebar or back in; see rowfold.go
	killing            map[string]*killing         // kills on their way to the daemon, by session
	closed             []*closedSession            // sessions killed here, the latest last, to bring back; see undoclose.go
	departed           []string                    // ordered IDs no longer in Sessions, oldest departure first; see agentorder.go
	namings            map[string]*naming          // renames on their way to the daemon; see rename.go
	undoKey            heldKey                     // the presses of the shortcut that brings them back
	offeringKey        bool                        // a text box is having its go at that shortcut
	opened             map[string]openedSession    // sessions just opened here, kept across stale polls until openedLinger
	subagentParents    map[string]subagentParent   // remembered parent link & node metadata for spawned subagents
	subagentParentsVer *ggui.StateValue[uint64]    // bumps when subagentParents mutates so memoized whereabouts refreshes
	teamTurns          map[string][]func()         // the changes that wait for the answer about each agent whose team the user is changing
	leads              map[string]ledSince         // who leads the agents the user moved between teams, until a poll begun since tells
	keptMissing        map[string]time.Time        // since when a session a space keeps, or the parent of one, is not listed; see tidyKeptSessions
	dialing            map[string]bool
	redials            map[string]redial // see redialDue
	sleeps             sleeps            // see sleepIdle
}

func newSessionViewState(cfg *config.Config) *sessionViewState {
	var targets []string
	if cfg != nil {
		targets = agentspec.Targets(cfg.Agents)
	}
	sessions := ggui.State([]*protocol.SessionInfo(nil)).WithEqual(protocol.Equal)
	return &sessionViewState{
		Moves:    ggui.State(map[string]*folderMove{}).WithEqual(func(a, b map[string]*folderMove) bool { return false }),
		Conn:     ggui.State(connState{}).WithEqual(deepEqual),
		Nodes:    ggui.State([]*protocol.Node(nil)).WithEqual(protocol.Equal),
		Sessions: sessions,
		byID: ggui.Map(sessions, func(list []*protocol.SessionInfo) map[string]*protocol.SessionInfo {
			known := make(map[string]*protocol.SessionInfo, len(list))
			for _, info := range list {
				known[info.GetId()] = info
			}
			return known
		}).WithEqual(maps.Equal),
		byParent: ggui.Map(sessions, func(list []*protocol.SessionInfo) map[string][]*protocol.SessionInfo {
			started := map[string][]*protocol.SessionInfo{}
			for _, info := range list {
				if parent := info.GetParentSessionId(); parent != "" {
					started[parent] = append(started[parent], info)
				}
			}
			return started
		}).WithEqual(func(a, b map[string][]*protocol.SessionInfo) bool { return maps.EqualFunc(a, b, slices.Equal) }),
		killing:            map[string]*killing{},
		Folds:              ggui.State([]rowFold(nil)).WithEqual(func(a, b []rowFold) bool { return false }),
		Agents:             ggui.State(targets).WithEqual(slices.Equal),
		Attached:           ggui.State([]string(nil)).WithEqual(slices.Equal),
		Resuming:           ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Titles:             ggui.State(map[string]string{}).WithEqual(maps.Equal),
		Unread:             ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		seeing:             map[string]uint64{},
		toastedNotices:     map[string]toastedNotice{},
		Logged:             ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Printed:            ggui.State(map[string]time.Time{}).WithEqual(func(a, b map[string]time.Time) bool { return maps.EqualFunc(a, b, time.Time.Equal) }),
		Minute:             ggui.State(time.Now().Truncate(time.Minute)),
		FoldedTeams:        ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		foldedLeads:        map[string]foldedLead{},
		ChatModes:          ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		chats:              map[string]*chatState{},
		keptMissing:        map[string]time.Time{},
		chatImages:         newImageCache(),
		usages:             map[string]*usageState{},
		UsagesRev:          ggui.State(0),
		hooksNoted:         map[string]time.Time{},
		repoHooksNoted:     map[string]time.Time{},
		repoHooksAsking:    map[string]bool{},
		ProjectAgents:      ggui.State(projectAgentsView{}).WithEqual(deepEqual),
		projectsSent:       map[string][]*protocol.ProjectScope{},
		launches:           map[string]*launchState{},
		RowOrder:           ggui.State([]string(nil)).WithEqual(slices.Equal),
		conns:              map[string]*termConn{},
		killed:             map[string]time.Time{},
		opened:             map[string]openedSession{},
		namings:            map[string]*naming{},
		subagentParents:    map[string]subagentParent{},
		subagentParentsVer: ggui.State(uint64(0)),
		leads:              map[string]ledSince{},
		teamTurns:          map[string][]func(){},
		dialing:            map[string]bool{},
		redials:            map[string]redial{},
	}
}

// Connection & mesh nodes ----------------------------------------------------

// conn returns the daemon connection state reactively.
func (s *sessionViewState) conn() connState { return signal.Get(s.Conn) }

// peekConn returns the daemon connection state without subscribing.
func (s *sessionViewState) peekConn() connState { return signal.Peek(s.Conn) }

// selfID returns the connected daemon's node ID without subscribing.
func (s *sessionViewState) selfID() string { return signal.Peek(s.Conn).Self.GetId() }

// onThisMachine reports whether node runs on the local daemon's machine.
func (s *sessionViewState) onThisMachine(node string) bool {
	return node == "" || node == s.selfID()
}

// remoteID returns "" for the local daemon's own node, else node.
func (s *sessionViewState) remoteID(node string) string {
	if node == s.selfID() {
		return ""
	}
	return node
}

// setConnError records a disconnected state with reason.
func (s *sessionViewState) setConnError(reason string) {
	signal.Set(s.Conn, connState{Err: reason})
}

// noteConnError records an error while preserving existing OK/Self state.
func (s *sessionViewState) noteConnError(reason string) {
	c := signal.Peek(s.Conn)
	signal.Set(s.Conn, connState{OK: c.OK, Self: c.Self, Err: reason})
}

// resetConn clears Conn back to its zero state.
func (s *sessionViewState) resetConn() { signal.Set(s.Conn, connState{}) }

// clearConnError clears any transient connection error while keeping OK/Self.
func (s *sessionViewState) clearConnError() {
	c := signal.Peek(s.Conn)
	if c.Err != "" {
		signal.Set(s.Conn, connState{OK: c.OK, Self: c.Self})
	}
}

// setConnected records a healthy daemon connection for self.
func (s *sessionViewState) setConnected(self *protocol.Node) {
	signal.Set(s.Conn, connState{OK: true, Self: self})
}

// nodes returns the known mesh nodes reactively.
func (s *sessionViewState) nodes() []*protocol.Node { return signal.Get(s.Nodes) }

// peekNodes returns the known mesh nodes without subscribing.
func (s *sessionViewState) peekNodes() []*protocol.Node { return signal.Peek(s.Nodes) }

// nodeInfo returns node's record: this daemon's own for this machine, else as
// the mesh lists it; ok is false for one not listed.
func (s *sessionViewState) nodeInfo(node string) (*protocol.Node, bool) {
	if s.onThisMachine(node) {
		return signal.Peek(s.Conn).Self, true
	}
	return nodeIn(signal.Peek(s.Nodes), node)
}

// nodeAtOrSelf returns the local node when nodeID is empty or matches self,
// otherwise the matching mesh peer node (or nil if unknown).
func (s *sessionViewState) nodeAtOrSelf(nodeID string) *protocol.Node {
	self := signal.Peek(s.Conn).Self
	if nodeID == "" || nodeID == self.GetId() {
		return self
	}
	for _, n := range signal.Peek(s.Nodes) {
		if n.GetId() == nodeID {
			return n
		}
	}
	return nil
}

// nodeHas reports whether the node running session id advertises at least
// revision.
func (s *sessionViewState) nodeHas(id string, revision int64) bool {
	info, ok := s.find(id)
	if !ok {
		return false
	}
	if self := signal.Peek(s.Conn).Self; self.GetId() == info.GetNodeId() {
		return self.GetRevision() >= revision
	}
	for _, n := range signal.Peek(s.Nodes) {
		if n.GetId() == info.GetNodeId() {
			return n.GetRevision() >= revision
		}
	}
	return false
}

// Sessions & launchable agents -----------------------------------------------

// list returns the known sessions reactively.
func (s *sessionViewState) list() []*protocol.SessionInfo { return signal.Get(s.Sessions) }

// peekList returns the known sessions without subscribing.
func (s *sessionViewState) peekList() []*protocol.SessionInfo { return signal.Peek(s.Sessions) }

// find returns the session with id without subscribing.
func (s *sessionViewState) find(id string) (*protocol.SessionInfo, bool) {
	for _, info := range signal.Peek(s.Sessions) {
		if info.GetId() == id {
			return info, true
		}
	}
	return &protocol.SessionInfo{}, false
}

// follow is session id as the listing has it, nil while it has none, for a
// view of one session among many: it changes with that session alone.
func (s *sessionViewState) follow(id string) ggui.Readable[*protocol.SessionInfo] {
	return ggui.Map(s.byID, func(known map[string]*protocol.SessionInfo) *protocol.SessionInfo { return known[id] }).
		WithEqual(protocol.Same[*protocol.SessionInfo])
}

// isLive reports whether session id is known and has not exited.
func (s *sessionViewState) isLive(id string) bool {
	info, ok := s.find(id)
	return ok && info.GetState() != protocol.StateExited
}

// appendIfMissing appends info to Sessions if no session with its ID exists yet.
func (s *sessionViewState) appendIfMissing(info *protocol.SessionInfo) {
	if info == nil || info.GetId() == "" {
		return
	}
	if _, exists := s.find(info.GetId()); exists {
		return
	}
	next := slices.Clone(signal.Peek(s.Sessions))
	signal.Set(s.Sessions, append(next, info))
}

// upsert replaces the existing session matching info's ID, or appends it.
func (s *sessionViewState) upsert(info *protocol.SessionInfo) {
	id := info.GetId()
	if id == "" {
		return
	}
	sessions := slices.Clone(signal.Peek(s.Sessions))
	for i, cur := range sessions {
		if cur.GetId() == id {
			sessions[i] = info
			signal.Set(s.Sessions, sessions)
			return
		}
	}
	signal.Set(s.Sessions, append(sessions, info))
}

// removeSession deletes session id from Sessions.
func (s *sessionViewState) removeSession(id string) {
	signal.Set(s.Sessions, slices.DeleteFunc(slices.Clone(signal.Peek(s.Sessions)), func(info *protocol.SessionInfo) bool {
		return info.GetId() == id
	}))
}

// editSession updates the listed session id on a cloned SessionInfo copy.
func (s *sessionViewState) editSession(id string, edit func(*protocol.SessionInfo)) {
	sessions := slices.Clone(signal.Peek(s.Sessions))
	for i, info := range sessions {
		if info.GetId() == id {
			sessions[i] = proto.CloneOf(info)
			edit(sessions[i])
		}
	}
	signal.Set(s.Sessions, sessions)
}

// agents returns the launchable agent targets reactively.
func (s *sessionViewState) agents() []string { return signal.Get(s.Agents) }

// peekAgents returns the launchable agent targets without subscribing.
func (s *sessionViewState) peekAgents() []string { return signal.Peek(s.Agents) }

// setAgents updates the launchable agent targets.
func (s *sessionViewState) setAgents(targets []string) { signal.Set(s.Agents, targets) }

// Terminal connections, attachment, dialing, redials & resume ----------------

// connOf returns the attached terminal connection for id, or nil.
func (s *sessionViewState) connOf(id string) *termConn { return s.conns[id] }

// setConn registers conn as the attached terminal for id.
func (s *sessionViewState) setConn(id string, conn *termConn) {
	if s.conns == nil {
		s.conns = map[string]*termConn{}
	}
	s.conns[id] = conn
}

// dropConn closes and removes the terminal attached to id, reporting whether
// one was present.
func (s *sessionViewState) dropConn(id string) bool {
	conn := s.conns[id]
	if conn == nil {
		return false
	}
	conn.Close()
	delete(s.conns, id)
	return true
}

// dropAllConns closes and removes every attached terminal.
func (s *sessionViewState) dropAllConns() {
	for id := range s.conns {
		s.dropConn(id)
	}
}

// detachConn closes id's terminal connection and removes id from Attached if a
// connection was dropped, reporting whether one was present.
func (s *sessionViewState) detachConn(id string) bool {
	if !s.dropConn(id) {
		return false
	}
	s.unmarkAttached(id)
	return true
}

// busy reports whether session id's program is currently busy: preferring its
// live terminal report when attached, else the daemon's polled busy state.
func (s *sessionViewState) busy(id string) bool {
	if conn := s.conns[id]; conn != nil {
		if busy, known := conn.BusyState(); known {
			return busy
		}
	}
	info, ok := s.find(id)
	return ok && info.GetBusy() && info.GetState() != protocol.StateExited
}

// attached returns the attached session tab IDs reactively.
func (s *sessionViewState) attached() []string { return signal.Get(s.Attached) }

// peekAttached returns the attached session tab IDs without subscribing.
func (s *sessionViewState) peekAttached() []string { return signal.Peek(s.Attached) }

// markAttached adds id to Attached.
func (s *sessionViewState) markAttached(id string) {
	signal.Set(s.Attached, append(slices.Clone(signal.Peek(s.Attached)), id))
}

// unmarkAttached removes id from Attached.
func (s *sessionViewState) unmarkAttached(id string) {
	signal.Set(s.Attached, slices.DeleteFunc(slices.Clone(signal.Peek(s.Attached)), func(tab string) bool { return tab == id }))
}

// restoreAttachedAt places id back into Attached at prevIdx when valid, or
// appends it, without duplicating id.
func (s *sessionViewState) restoreAttachedAt(id string, prevIdx int) {
	cur := slices.DeleteFunc(slices.Clone(signal.Peek(s.Attached)), func(tab string) bool { return tab == id })
	if prevIdx >= 0 && prevIdx <= len(cur) {
		cur = slices.Insert(cur, prevIdx, id)
	} else {
		cur = append(cur, id)
	}
	signal.Set(s.Attached, cur)
}

// clearAttached resets Attached to nil.
func (s *sessionViewState) clearAttached() { signal.Set(s.Attached, nil) }

// isDialing reports whether a terminal dial for id is in flight.
func (s *sessionViewState) isDialing(id string) bool { return s.dialing[id] }

// setDialing marks or clears an in-flight terminal dial for id.
func (s *sessionViewState) setDialing(id string, active bool) {
	if active {
		if s.dialing == nil {
			s.dialing = map[string]bool{}
		}
		s.dialing[id] = true
		return
	}
	delete(s.dialing, id)
}

// redialDue reports whether tab id may be dialed again at now, recording the
// doubled backoff delay if so.
func (s *sessionViewState) redialDue(id string, now time.Time) bool {
	if s.redials == nil {
		s.redials = map[string]redial{}
	}
	r := s.redials[id]
	if now.Before(r.next) {
		return false
	}
	r.delay = min(max(2*r.delay, redialMin), redialMax)
	r.next = now.Add(r.delay)
	s.redials[id] = r
	return true
}

// heldUp resets id's redial backoff once its connection has held for redialMax
// past the last redial window.
func (s *sessionViewState) heldUp(id string, now time.Time) {
	if r, ok := s.redials[id]; ok && now.Sub(r.next) >= redialMax {
		delete(s.redials, id)
	}
}

// clearRedial clears backoff state for id.
func (s *sessionViewState) clearRedial(id string) { delete(s.redials, id) }

// clearRedials clears backoff state for every tab.
func (s *sessionViewState) clearRedials() { clear(s.redials) }

// canResumeSession reports whether info is exited and both the local daemon and
// info's host daemon advertise RevisionResumeSession.
func (s *sessionViewState) canResumeSession(info *protocol.SessionInfo) bool {
	return info != nil && info.GetState() == protocol.StateExited &&
		nodeSupportsRevision(signal.Peek(s.Conn), signal.Peek(s.Nodes), info.GetNodeId(), protocol.RevisionResumeSession)
}

// isResuming reports whether session id has a ResumeSession RPC in flight (reactive).
func (s *sessionViewState) isResuming(id string) bool { return signal.Get(s.Resuming)[id] }

// peekResuming reports whether session id has a ResumeSession RPC in flight (non-reactive).
func (s *sessionViewState) peekResuming(id string) bool { return signal.Peek(s.Resuming)[id] }

// setResuming marks or clears an in-flight ResumeSession RPC for id.
func (s *sessionViewState) setResuming(id string, active bool) {
	signal.Update(s.Resuming, func(v map[string]bool) map[string]bool {
		v = maps.Clone(v)
		if v == nil {
			v = map[string]bool{}
		}
		if active {
			v[id] = true
		} else {
			delete(v, id)
		}
		return v
	})
}

// Titles, unread attention, notices, printed & minute ------------------------

// titles returns the published session title map reactively.
func (s *sessionViewState) titles() map[string]string { return signal.Get(s.Titles) }

// peekTitles returns the published session title map without subscribing.
func (s *sessionViewState) peekTitles() map[string]string { return signal.Peek(s.Titles) }

// titleOf returns id's cached/live title without subscribing.
func (s *sessionViewState) titleOf(id string) string { return signal.Peek(s.Titles)[id] }

// syncTitles merges polled session titles and live attached terminal titles
// through cache and publishes the result to Titles.
func (s *sessionViewState) syncTitles(cache *titleCache, now time.Time) {
	sessions := signal.Peek(s.Sessions)
	if cache != nil && s.titlesUnchanged(cache, sessions, now) {
		if now.Sub(cache.written) >= titleWrites {
			cache.flush(now)
		}
		return
	}
	titles := make(map[string]string, len(sessions))
	ids := make([]string, len(sessions))
	for i, info := range sessions {
		ids[i] = info.GetId()
		if title := protocol.BareTitle(info.GetTitle()); title != "" {
			titles[info.GetId()] = title
		}
	}
	live := make(map[string]bool, len(s.conns))
	for id, conn := range s.conns {
		if title, known := conn.WindowTitle(); known {
			title = protocol.BareTitle(title)
			live[id] = true
			// Even an empty live title overrides an older polling result.
			if title == "" {
				delete(titles, id)
			} else {
				titles[id] = title
			}
		}
	}
	signal.Set(s.Titles, cache.merge(titles, live, ids, now))
}

// titlesUnchanged reports whether syncTitles would leave both s.Titles and
// cache.known unchanged, avoiding map/slice allocations on steady-state polls.
func (s *sessionViewState) titlesUnchanged(cache *titleCache, sessions []*protocol.SessionInfo, now time.Time) bool {
	cur := signal.Peek(s.Titles)
	nonEmpty := 0
	for _, info := range sessions {
		id := info.GetId()
		if conn := s.conns[id]; conn != nil {
			if liveTitle, known := conn.WindowTitle(); known {
				title := protocol.BareTitle(liveTitle)
				if title == "" {
					if _, ok := cache.known[id]; ok {
						return false
					}
					if _, has := cur[id]; has {
						return false
					}
					continue
				}
				if k, ok := cache.known[id]; !ok || k.Title != title || now.Sub(k.At) > titleRestamp {
					return false
				}
				if got, has := cur[id]; !has || got != title {
					return false
				}
				nonEmpty++
				continue
			}
		}
		if title := protocol.BareTitle(info.GetTitle()); title != "" {
			if k, ok := cache.known[id]; !ok || k.Title != title || now.Sub(k.At) > titleRestamp {
				return false
			}
			if got, has := cur[id]; !has || got != title {
				return false
			}
			nonEmpty++
			continue
		}
		if k, ok := cache.known[id]; ok {
			if got, has := cur[id]; !has || got != k.Title {
				return false
			}
			nonEmpty++
			continue
		}
		if _, has := cur[id]; has {
			return false
		}
	}
	for id, conn := range s.conns {
		if _, inSess := sessionIn(sessions, id); inSess {
			continue
		}
		liveTitle, known := conn.WindowTitle()
		if !known {
			continue
		}
		title := protocol.BareTitle(liveTitle)
		if title == "" {
			if _, has := cur[id]; has {
				return false
			}
			continue
		}
		if k, ok := cache.known[id]; !ok || k.Title != title || now.Sub(k.At) > titleRestamp {
			return false
		}
		if got, has := cur[id]; !has || got != title {
			return false
		}
		nonEmpty++
	}
	return nonEmpty == len(cur)
}

// unread returns the unread session map reactively.
func (s *sessionViewState) unread() map[string]bool { return signal.Get(s.Unread) }

// isUnread reports whether session id is marked unread (reactive).
func (s *sessionViewState) isUnread(id string) bool { return signal.Get(s.Unread)[id] }

// peekUnread returns the unread session map without subscribing.
func (s *sessionViewState) peekUnread() map[string]bool { return signal.Peek(s.Unread) }

// setUnread publishes a replacement unread session map.
func (s *sessionViewState) setUnread(v map[string]bool) { signal.Set(s.Unread, v) }

// clearUnread removes id from Unread if present.
func (s *sessionViewState) clearUnread(id string) {
	unread := signal.Peek(s.Unread)
	if !unread[id] {
		return
	}
	next := maps.Clone(unread)
	delete(next, id)
	signal.Set(s.Unread, next)
}

// shouldToastNotice records (startedAt, seq) for session id and reports whether
// this notice has not yet been surfaced as a toast.
func (s *sessionViewState) shouldToastNotice(id string, startedAt time.Time, seq uint64) bool {
	if s.toastedNotices == nil {
		s.toastedNotices = map[string]toastedNotice{}
	}
	if prev, ok := s.toastedNotices[id]; ok && prev.startedAt.Equal(startedAt) && prev.seq >= seq {
		return false
	}
	s.toastedNotices[id] = toastedNotice{startedAt: startedAt, seq: seq}
	return true
}

// pruneToastedNotices drops notice dedup entries for sessions no longer present
// or already exited.
func (s *sessionViewState) pruneToastedNotices(next []*protocol.SessionInfo) {
	for id := range s.toastedNotices {
		if info, ok := sessionIn(next, id); !ok || info.GetState() == protocol.StateExited {
			delete(s.toastedNotices, id)
		}
	}
}

// beginSeeing records that SeeSession(seq) is being sent for id, returning
// false if seq (or newer) was already reported.
func (s *sessionViewState) beginSeeing(id string, seq uint64) bool {
	if s.seeing[id] >= seq {
		return false
	}
	if s.seeing == nil {
		s.seeing = map[string]uint64{}
	}
	s.seeing[id] = seq
	return true
}

// cancelSeeing clears id's in-flight seeing record when the RPC failed and no
// newer seq superseded it.
func (s *sessionViewState) cancelSeeing(id string, seq uint64) {
	if s.seeing[id] == seq {
		delete(s.seeing, id)
	}
}

// printed returns the last-message/print minute map reactively.
func (s *sessionViewState) printed() map[string]time.Time { return signal.Get(s.Printed) }

// minute returns the current minute clock reactively.
func (s *sessionViewState) minute() time.Time { return signal.Get(s.Minute) }

// peekMinute returns the current minute clock without subscribing.
func (s *sessionViewState) peekMinute() time.Time { return signal.Peek(s.Minute) }

// advanceMinute updates Minute when now truncated to the minute has moved.
func (s *sessionViewState) advanceMinute(now time.Time) {
	t := now.Truncate(time.Minute)
	if !t.Equal(signal.Peek(s.Minute)) {
		signal.Set(s.Minute, t)
	}
}

// Session lifecycle (opened, killed, subagents, idle sleep) ------------------

// noteOpened records a newly opened session so older in-flight polls cannot
// drop it before it appears in ListSessions.
func (s *sessionViewState) noteOpened(info *protocol.SessionInfo, now time.Time) {
	if info == nil || info.GetId() == "" {
		return
	}
	id := info.GetId()
	if s.opened == nil {
		s.opened = map[string]openedSession{}
	}
	s.opened[id] = openedSession{info: info, at: now}
	delete(s.killed, id)
}

// clearOpened forgets any pending opened-session linger record for id.
func (s *sessionViewState) clearOpened(id string) { delete(s.opened, id) }

// keepOpenedAt preserves recently opened sessions against an older in-flight
// poll. For sessions on the local daemon (selfID), a poll that started after
// entry.at is authoritative and immediately drops missing entries so
// fast-exiting local sessions are never resurrected for openedLinger. Remote
// sessions (or polls with zero pollStart) keep the openedLinger grace window.
// Extras are appended in deterministic (openedAt, id) order.
func (s *sessionViewState) keepOpenedAt(sessions []*protocol.SessionInfo, pollStart, now time.Time, selfID string) []*protocol.SessionInfo {
	if len(s.opened) == 0 {
		return sessions
	}
	listed := make(map[string]bool, len(sessions))
	for _, info := range sessions {
		listed[info.GetId()] = true
	}
	type openedExtra struct {
		id    string
		entry openedSession
	}
	var extras []openedExtra
	for id, entry := range s.opened {
		if listed[id] || now.Sub(entry.at) > openedLinger {
			delete(s.opened, id)
			continue
		}
		if _, killed := s.killed[id]; killed {
			delete(s.opened, id)
			continue
		}
		if !pollStart.IsZero() && selfID != "" && entry.info.GetNodeId() == selfID && !pollStart.Before(entry.at) {
			delete(s.opened, id)
			continue
		}
		extras = append(extras, openedExtra{id: id, entry: entry})
	}
	if len(extras) == 0 {
		return sessions
	}
	slices.SortFunc(extras, func(a, b openedExtra) int {
		if c := a.entry.at.Compare(b.entry.at); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	out := slices.Grow(sessions, len(extras))
	for _, e := range extras {
		out = append(out, e.entry.info)
	}
	return out
}

// markKilled records id as killed at now and removes it from Sessions.
func (s *sessionViewState) markKilled(id string, now time.Time) {
	if s.killed == nil {
		s.killed = map[string]time.Time{}
	}
	s.killed[id] = now
	s.removeSession(id)
}

// dropKilled removes sessions recently killed here from a polled snapshot and
// forgets each once the daemon omits it or killedLinger has elapsed.
func (s *sessionViewState) dropKilled(sessions []*protocol.SessionInfo, now time.Time) []*protocol.SessionInfo {
	if len(s.killed) == 0 {
		return sessions
	}
	listed := make(map[string]bool, len(sessions))
	for _, info := range sessions {
		listed[info.GetId()] = true
	}
	for id, at := range s.killed {
		if !listed[id] || now.Sub(at) > killedLinger {
			delete(s.killed, id)
		}
	}
	return slices.DeleteFunc(sessions, func(info *protocol.SessionInfo) bool {
		_, gone := s.killed[info.GetId()]
		return gone
	})
}

// subagentParentID returns the remembered parent session ID for id, or "".
func (s *sessionViewState) subagentParentID(id string) string {
	return s.subagentParents[id].parentID
}

// subagentMeta returns the remembered parent/node metadata for subagent id.
func (s *sessionViewState) subagentMeta(id string) (subagentParent, bool) {
	meta, ok := s.subagentParents[id]
	return meta, ok
}

func (s *sessionViewState) bumpSubagentParents() {
	if s.subagentParentsVer != nil {
		signal.Set(s.subagentParentsVer, signal.Peek(s.subagentParentsVer)+1)
	}
}

// noteSubagentParent remembers parent and node metadata for a single subagent,
// and none for a session listed without a parent.
func (s *sessionViewState) noteSubagentParent(info *protocol.SessionInfo) {
	if info == nil || info.GetId() == "" {
		return
	}
	if info.GetParentSessionId() == "" {
		if _, ok := s.subagentParents[info.GetId()]; ok { // the user took it out of its team
			delete(s.subagentParents, info.GetId())
			s.bumpSubagentParents()
		}
		return
	}
	next := subagentParent{
		parentID:     info.GetParentSessionId(),
		parentNodeID: cmp.Or(info.GetParentNodeId(), info.GetNodeId()),
		nodeID:       info.GetNodeId(),
	}
	if prev, ok := s.subagentParents[info.GetId()]; ok && prev == next {
		return
	}
	if s.subagentParents == nil {
		s.subagentParents = map[string]subagentParent{}
	}
	s.subagentParents[info.GetId()] = next
	s.bumpSubagentParents()
}

// rememberedParents are the parents remembered of subagents, those not
// listed any more too.
func (s *sessionViewState) rememberedParents() shared.SessionParents {
	out := make(shared.SessionParents, len(s.subagentParents))
	for id, p := range s.subagentParents {
		out[shared.SessionKey(p.nodeID, id)] = shared.SessionKey(p.parentNodeID, p.parentID)
	}
	return out
}

// noteSubagentParents remembers parent-child links for every subagent in sessions.
func (s *sessionViewState) noteSubagentParents(sessions []*protocol.SessionInfo) {
	if s.subagentParents == nil {
		s.subagentParents = map[string]subagentParent{}
	}
	for _, info := range sessions {
		s.noteSubagentParent(info)
	}
}

// pruneSubagentParents keeps every remembered parent entry reachable along
// subagentParents chains from any session currently present or in open
// non-gone tabs, preserving multi-hop chains like lead -> mid -> leaf.
func (s *sessionViewState) pruneSubagentParents(sessions []*protocol.SessionInfo, tabs []string, gone map[string]bool) {
	if len(s.subagentParents) == 0 {
		return
	}
	keep := map[string]bool{}
	markChain := func(id string) {
		for cur := id; cur != "" && !keep[cur]; {
			keep[cur] = true
			meta, ok := s.subagentParents[cur]
			if !ok {
				break
			}
			cur = meta.parentID
		}
	}
	for _, info := range sessions {
		if id := info.GetId(); id != "" {
			markChain(id)
		}
	}
	for _, id := range tabs {
		if !gone[id] {
			markChain(id)
		}
	}
	before := len(s.subagentParents)
	maps.DeleteFunc(s.subagentParents, func(id string, _ subagentParent) bool {
		return !keep[id]
	})
	if len(s.subagentParents) != before {
		s.bumpSubagentParents()
	}
}

// tabHosts resolves each tab in tabs to its host tab using remembered subagent
// parent links.
func (s *sessionViewState) tabHosts(x sessionIndex, tabs []string) map[string]string {
	return x.tabHostsWithParents(tabs, s.subagentParents)
}

// clearTransientLifecycle drops daemon-specific opened, closed and
// subagent-parent caches when switching daemons/workspaces.
func (s *sessionViewState) clearTransientLifecycle() {
	clear(s.opened)
	clear(s.namings)
	s.closed = nil
	clear(s.killing)
	s.departed = nil
	s.undoKey = heldKey{}
	signal.Set(s.Folds, nil)
	signal.Set(s.Moves, map[string]*folderMove{})
	if order := signal.Peek(s.RowOrder); len(order) > 0 {
		pruned := slices.DeleteFunc(slices.Clone(order), func(id string) bool {
			return isLaunchTab(id) && s.launches[id] == nil
		})
		if !slices.ContainsFunc(pruned, isLaunchTab) {
			pruned = nil
		}
		signal.Set(s.RowOrder, pruned)
	}
	if len(s.subagentParents) > 0 {
		clear(s.subagentParents)
		s.bumpSubagentParents()
	}
	clear(s.leads)
	clear(s.teamTurns)
	clear(s.keptMissing)
}

// readyForSleepCheck reports whether sleepCheck has elapsed since the last
// idle-sleep sweep, advancing the sweep clock and initializing maps if so.
func (s *sessionViewState) readyForSleepCheck(now time.Time) bool {
	if now.Sub(s.sleeps.checked) < sleepCheck {
		return false
	}
	s.sleeps.checked = now
	if s.sleeps.asking == nil {
		s.sleeps.asking, s.sleeps.retry = map[string]bool{}, map[string]time.Time{}
	}
	return true
}

// canSleepAsk reports whether id is neither currently being put to sleep nor in
// its post-refusal retry backoff at now.
func (s *sessionViewState) canSleepAsk(id string, now time.Time) bool {
	return !s.sleeps.asking[id] && !now.Before(s.sleeps.retry[id])
}

// beginSleepAsk marks an in-flight SleepSession RPC for id.
func (s *sessionViewState) beginSleepAsk(id string) {
	if s.sleeps.asking == nil {
		s.sleeps.asking = map[string]bool{}
	}
	s.sleeps.asking[id] = true
}

// finishSleepAsk completes an in-flight SleepSession RPC, setting retry backoff
// on error.
func (s *sessionViewState) finishSleepAsk(id string, err error, now time.Time) {
	delete(s.sleeps.asking, id)
	if err != nil {
		if s.sleeps.retry == nil {
			s.sleeps.retry = map[string]time.Time{}
		}
		s.sleeps.retry[id] = now.Add(sleepRetry)
	}
}

// New-session launch tabs ----------------------------------------------------

// launchOf returns the launchState for tab id, creating one if absent.
func (s *sessionViewState) launchOf(id string) *launchState {
	if s.launches == nil {
		s.launches = map[string]*launchState{}
	}
	l := s.launches[id]
	if l == nil {
		l = &launchState{
			Form: ggui.State(newSession{}), Err: ggui.State(""), Starting: ggui.State(false), Placed: ggui.State(false), dropOver: ggui.State(false),
			Models: newLaunchModelState(), Skills: newLaunchSkillState(), Prompts: newMetaPromptMenu(),
		}
		l.Prompts.holds = l.Starting
		s.launches[id] = l
	}
	return l
}

// peekLaunch returns the launchState for tab id without creating one.
func (s *sessionViewState) peekLaunch(id string) *launchState { return s.launches[id] }

// nextLaunch allocates a fresh launch tab ID and initializes its form to f.
func (s *sessionViewState) nextLaunch(f newSession) (string, *launchState) {
	s.launchSeq++
	id := launchPrefix + strconv.Itoa(s.launchSeq)
	l := s.launchOf(id)
	signal.Set(l.Form, f)
	return id, l
}

// launchIDs are the tabs of the new sessions, in the order they were opened.
func (s *sessionViewState) launchIDs() []string {
	seq := func(id string) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(id, launchPrefix))
		return n
	}
	return slices.SortedFunc(maps.Keys(s.launches), func(a, b string) int { return cmp.Compare(seq(a), seq(b)) })
}

// deleteLaunch removes launch state for tab id, with what it still runs.
func (s *sessionViewState) deleteLaunch(id string) {
	if l := s.launches[id]; l != nil {
		l.Prompts.cancel()
		delete(s.launches, id)
	}
}

// noteLastAgent remembers agent as the last launched agent if it is not a shell.
func (s *sessionViewState) noteLastAgent(agent string) {
	if !isShellTarget(agent) && !isCloudTarget(agent) {
		s.lastAgent = agent
	}
}

// clearLastAgent resets the remembered last launched agent.
func (s *sessionViewState) clearLastAgent() { s.lastAgent = "" }

// lastLaunchedAgent returns the last non-shell agent launched, or "".
func (s *sessionViewState) lastLaunchedAgent() string { return s.lastAgent }

// Per-session chat, chat modes, image cache & usage overlays -----------------

// chatOf returns the existing chatState for session id, or nil.
func (s *sessionViewState) chatOf(id string) *chatState { return s.chats[id] }

// ensureChat returns the chatState for session id, creating one if absent.
func (s *sessionViewState) ensureChat(id string) *chatState {
	if state := s.chats[id]; state != nil {
		return state
	}
	if s.chats == nil {
		s.chats = map[string]*chatState{}
	}
	state := newChatState()
	s.chats[id] = state
	return state
}

// attachedFiles are the files every draft goes with, those of a session on
// another node by their paths there.
func (s *sessionViewState) attachedFiles() []string {
	var out []string
	for _, chat := range s.chats {
		out = append(out, signal.Peek(chat.attached)...)
	}
	for _, l := range s.launches {
		out = append(out, signal.Peek(l.Form).Attached...)
	}
	return out
}

// isCurrentChat reports whether state is still the active chatState for id.
func (s *sessionViewState) isCurrentChat(id string, state *chatState) bool {
	return s.chats[id] == state
}

// deleteChat removes session id's chatState entry.
func (s *sessionViewState) deleteChat(id string) { delete(s.chats, id) }

// forEachChat calls fn for each active chatState.
func (s *sessionViewState) forEachChat(fn func(*chatState)) {
	for _, state := range s.chats {
		fn(state)
	}
}

// waitChatSideHistories flushes/waits for every chat's side-question history
// writer during shutdown.
func (s *sessionViewState) waitChatSideHistories() {
	for _, chat := range s.chats {
		if chat.side.history != nil {
			chat.side.history.writer.wait()
		}
	}
}

// chatMode reports session id's explicit chat-mode override reactively.
func (s *sessionViewState) chatMode(id string) (bool, bool) {
	chat, ok := signal.Get(s.ChatModes)[id]
	return chat, ok
}

// setChatMode records an explicit chat-vs-terminal preference for session id.
func (s *sessionViewState) setChatMode(id string, chat bool) {
	signal.Update(s.ChatModes, func(v map[string]bool) map[string]bool {
		v = maps.Clone(v)
		if v == nil {
			v = map[string]bool{}
		}
		v[id] = chat
		return v
	})
}

// cachedImage returns the cached image state for key, starting read the first
// time, and again for one that could not be read (see retryDue).
func (s *sessionViewState) cachedImage(key string, read func(done func(decodedImage, error))) *ggui.StateValue[mdview.Image] {
	c := s.chatImages
	img, ok := c.get(key)
	if !ok {
		img = c.add(key)
	} else if e := c.keys[key]; e.retryDue(c.now()) {
		e.reading = true
	} else {
		return img
	}
	read(func(d decodedImage, err error) { c.done(key, img, d, err) })
	return img
}

// showThumb makes d the thumbnail of the image at path on node, read again
// since, where it shows.
func (s *sessionViewState) showThumb(node, path string, d decodedImage) {
	key := chatImageKey(node, path)
	if img, ok := s.chatImages.get(key); ok {
		s.chatImages.set(key, img, asMDImage(d, nil))
	}
}

// usageOf returns the existing usageState for session id, or nil.
func (s *sessionViewState) usageOf(id string) *usageState { return s.usages[id] }

// ensureUsage returns the usageState for session id, creating one and bumping
// UsagesRev if absent.
func (s *sessionViewState) ensureUsage(id string) *usageState {
	if state := s.usages[id]; state != nil {
		return state
	}
	if s.usages == nil {
		s.usages = map[string]*usageState{}
	}
	state := &usageState{usage: ggui.State(&protocol.Usage{}).WithEqual(protocol.Same)}
	s.usages[id] = state
	signal.Update(s.UsagesRev, func(n int) int { return n + 1 })
	return state
}

// isCurrentUsage reports whether state is still the active usageState for id.
func (s *sessionViewState) isCurrentUsage(id string, state *usageState) bool {
	return s.usages[id] == state
}

// usagesRev reads UsagesRev reactively so aggregate views track newly created
// usageState entries.
func (s *sessionViewState) usagesRev() int { return signal.Get(s.UsagesRev) }

// Hooks, project agents & node project scope pushes --------------------------

// claimHookNotice reports whether key is outside its cooldown window at now,
// recording now if so.
func (s *sessionViewState) claimHookNotice(key string, now time.Time, cooldown time.Duration) bool {
	if at, ok := s.hooksNoted[key]; ok && now.Sub(at) < cooldown {
		return false
	}
	if s.hooksNoted == nil {
		s.hooksNoted = map[string]time.Time{}
	}
	s.hooksNoted[key] = now
	return true
}

// claimHookOnce reports whether key has never been noted, recording now if so.
func (s *sessionViewState) claimHookOnce(key string, now time.Time) bool {
	if _, seen := s.hooksNoted[key]; seen {
		return false
	}
	if s.hooksNoted == nil {
		s.hooksNoted = map[string]time.Time{}
	}
	s.hooksNoted[key] = now
	return true
}

// beginRepoHookCheck reports whether key may issue a RepoTrust check at now
// (not within cooldown and not already asking), marking it in-flight if so.
func (s *sessionViewState) beginRepoHookCheck(key string, now time.Time, cooldown time.Duration) bool {
	if at, ok := s.repoHooksNoted[key]; ok && now.Sub(at) < cooldown {
		return false
	}
	if s.repoHooksAsking[key] {
		return false
	}
	if s.repoHooksAsking == nil {
		s.repoHooksAsking = map[string]bool{}
	}
	s.repoHooksAsking[key] = true
	return true
}

// finishRepoHookCheck clears key's in-flight flag and, on success, records the
// cooldown timestamp.
func (s *sessionViewState) finishRepoHookCheck(key string, err error, now time.Time) {
	delete(s.repoHooksAsking, key)
	if err != nil {
		return
	}
	if s.repoHooksNoted == nil {
		s.repoHooksNoted = map[string]time.Time{}
	}
	s.repoHooksNoted[key] = now
}

// projectAgents returns the project-agents panel view reactively.
func (s *sessionViewState) projectAgents() projectAgentsView { return signal.Get(s.ProjectAgents) }

// isProjectAgentsBusy reports whether a ProjectAgents load for root is already
// active or showing its loading state.
func (s *sessionViewState) isProjectAgentsBusy(root fileRoot) bool {
	v := signal.Peek(s.ProjectAgents)
	return (s.projectAgentsBusy && s.projectAgentsBusyRoot == root) || (v.Root == root && v.Loading)
}

// failProjectAgents cancels any in-flight ProjectAgents fetch and publishes an
// immediate loaded error state for root when it differs from the current view.
func (s *sessionViewState) failProjectAgents(root fileRoot, wantErr string) {
	v := signal.Peek(s.ProjectAgents)
	needsUpdate := !v.Loaded || v.Root != root || v.Loading || v.Err != wantErr
	if s.projectAgentsBusy || needsUpdate {
		s.projectAgentsGen++
		s.projectAgentsBusy = false
		s.projectAgentsBusyRoot = fileRoot{}
	}
	if needsUpdate {
		signal.Set(s.ProjectAgents, projectAgentsView{Root: root, Err: wantErr, Loaded: true})
	}
}

// beginProjectAgents advances the request generation, marks root as busy, sets
// the loading state when appropriate, and returns the generation token.
func (s *sessionViewState) beginProjectAgents(root fileRoot) uint64 {
	v := signal.Peek(s.ProjectAgents)
	s.projectAgentsGen++
	gen := s.projectAgentsGen
	s.projectAgentsBusy = true
	s.projectAgentsBusyRoot = root
	if v.Root != root || !v.Loaded {
		signal.Set(s.ProjectAgents, projectAgentsView{Root: root, Loading: true})
	}
	return gen
}

// finishProjectAgents applies the ProjectAgents RPC reply if gen is still
// current and the view still targets root.
func (s *sessionViewState) finishProjectAgents(gen uint64, root fileRoot, data *protocol.ProjectAgents, err error, now time.Time) {
	if gen != s.projectAgentsGen {
		return
	}
	s.projectAgentsBusy = false
	s.projectAgentsBusyRoot = fileRoot{}
	cur := signal.Peek(s.ProjectAgents)
	if cur.Root != root && cur.Root != (fileRoot{}) {
		return
	}
	if err != nil {
		next := projectAgentsView{
			Root:    root,
			Data:    cur.Data,
			Updated: cur.Updated,
			Loading: false,
			Loaded:  true,
			Err:     err.Error(),
		}
		if !cur.Loaded || cur.Loading || cur.Root != root || cur.Err != next.Err {
			signal.Set(s.ProjectAgents, next)
		}
		return
	}
	if cur.Root == root && cur.Loaded && !cur.Loading && cur.Err == "" && protocol.Same(cur.Data, data) {
		return
	}
	signal.Set(s.ProjectAgents, projectAgentsView{
		Root:    root,
		Data:    data,
		Loaded:  true,
		Loading: false,
		Err:     "",
		Updated: now,
	})
}

// claimProjectsPush reports whether scopes differ from what node was last sent,
// recording scopes as sent when so.
func (s *sessionViewState) claimProjectsPush(node string, scopes []*protocol.ProjectScope) bool {
	if sent, ok := s.projectsSent[node]; ok && slices.EqualFunc(sent, scopes, func(a, b *protocol.ProjectScope) bool { return proto.Equal(a, b) }) {
		return false
	}
	if s.projectsSent == nil {
		s.projectsSent = map[string][]*protocol.ProjectScope{}
	}
	s.projectsSent[node] = scopes
	return true
}

// clearProjectsPush clears node's last-sent project scopes so the next poll retries.
func (s *sessionViewState) clearProjectsPush(node string) { delete(s.projectsSent, node) }

// Unified tab teardown -------------------------------------------------------

// forgetTabs releases every per-tab terminal, chat (closing side panels),
// launch form, usage overlay, redial timer, chat-mode override, and attachment
// entry matching gone, but a chat archived with files not sent yet.
func (s *sessionViewState) forgetTabs(gone func(id string) bool) {
	for id := range s.conns {
		if gone(id) {
			s.dropConn(id)
		}
	}
	maps.DeleteFunc(s.chats, func(id string, st *chatState) bool {
		if !gone(id) {
			return false
		}
		if _, ok := s.find(id); ok && st != nil && st.archived && len(signal.Peek(st.attached)) > 0 {
			return false
		}
		if st != nil && st.side != nil {
			st.side.close()
		}
		return true
	})
	for id := range s.launches {
		if gone(id) {
			s.deleteLaunch(id)
		}
	}
	maps.DeleteFunc(s.usages, func(id string, _ *usageState) bool { return gone(id) })
	maps.DeleteFunc(s.redials, func(id string, _ redial) bool { return gone(id) })
	for id := range signal.Peek(s.ChatModes) {
		if gone(id) {
			modes := maps.Clone(signal.Peek(s.ChatModes))
			maps.DeleteFunc(modes, func(id string, _ bool) bool { return gone(id) })
			signal.Set(s.ChatModes, modes)
			break
		}
	}
	if attached := signal.Peek(s.Attached); slices.ContainsFunc(attached, gone) {
		signal.Set(s.Attached, slices.DeleteFunc(slices.Clone(attached), gone))
	}
}

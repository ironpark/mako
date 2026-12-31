package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

// The session host: for each session its front-ends subscribe to, the
// daemon running it keeps what they share of it, its info, conversation,
// streaming reply, draft, prompt queue and the front-ends themselves, and
// numbers each change, so that a front-end that comes back is sent what
// it missed, and one that takes over from another starts where it was
// left. A front-end follows it with subscribe_session and changes it with
// session_action, on any node: the owning node's daemon is the host.

const (
	// hostRing and hostRingBytes bound the events a host keeps to replay.
	hostRing      = 2048
	hostRingBytes = 4 << 20
	// hostLinger is how long a host outlives its last subscriber, for one
	// that comes back to be replayed what it missed.
	hostLinger = 10 * time.Minute
	// hostTick is how often a host looks at its session for what no
	// change of its tells, and at its queue.
	hostTick = time.Second
	// hostRemembered is how many actions of each front-end a host knows
	// it took, to take each once.
	hostRemembered = 256
	// hostForget is how long a host remembers a front-end, its actions and
	// where its requests come from, after its last stream ended and its
	// last action.
	hostForget = hostLinger
	// hostQueueMax bounds a session's prompt queue, hostDraftMax its draft
	// and hostPromptMax a prompt's text, hostKeysMax the keys that submit
	// it, and hostClientMax and hostNameMax a front-end's ID and, in
	// characters, its name.
	hostQueueMax  = 32
	hostDraftMax  = 64 << 10
	hostPromptMax = 64 << 10
	hostKeysMax   = 64
	hostClientMax = 128
	hostNameMax   = 64
	// hostDeliverTries is how many times a queued prompt is typed and
	// fails before the queue gives it up, for the prompts after it.
	hostDeliverTries = 5
	// hostSaveDelay gathers drafts written in a burst into one save.
	hostSaveDelay = time.Second
)

// hostApprovalGrace is how long a session's approvals still wait for an
// answer in a window after a subscriber that showed them left without
// returning: a front-end handing the session to another.
var hostApprovalGrace = 2 * time.Minute

// errHostClosed is an action or a subscription of a session that closed,
// or of a daemon stopping.
var errHostClosed = errors.New("the session closed")

// hostHub holds the session hosts of this daemon, the sequence their
// events are numbered from, and the sessions' drafts, which outlast the
// daemon.
type hostHub struct {
	// seq is the seq of the last event numbered: the run's number in its
	// high half, the events numbered this run in its low.
	seq atomic.Uint64

	// saving is held while host.json is written, and taken before mu, which
	// is not held then: events and drafts do not wait for the disk.
	saving sync.Mutex

	mu     sync.Mutex
	hosts  map[string]*sessionHost
	drafts map[string]*protocol.HostDraft
	// closed are the sessions closed, which no host is started for: true
	// while they are, false once reopened, when only the instances closed
	// before are refused. stopped, once the daemon stops, none is started.
	closed  map[string]bool
	stopped bool
	path    string                     // host.json, "" before load
	save    *time.Timer                // a save due
	write   func(string, []byte) error // fsutil.Write, unless a test's
}

// hostEpochShift is where a seq's high half, its run's number, starts.
const hostEpochShift = 32

// hostFile is host.json.
type hostFile struct {
	Epoch  uint64               `json:"epoch"`
	Drafts map[string]hostDraft `json:"drafts,omitempty"`
}

type hostDraft struct {
	Text     string    `json:"text"`
	ClientID string    `json:"client_id,omitempty"`
	At       time.Time `json:"at"`
}

// load reads the drafts saved in dir and starts a new run of seqs, one
// past the last saved, so a front-end's seq of an earlier run is never
// taken for one of this.
func (hub *hostHub) load(dir string, keep func(id string) bool) error {
	path := filepath.Join(dir, "host.json")
	var f hostFile
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	// keep takes the sessions' lock, which is taken before the hub's.
	drafts := map[string]*protocol.HostDraft{}
	for id, dr := range f.Drafts {
		if keep(id) && dr.Text != "" {
			drafts[id] = &protocol.HostDraft{Text: dr.Text, ClientId: dr.ClientID, At: timestamppb.New(dr.At)}
		}
	}
	hub.saving.Lock()
	defer hub.saving.Unlock()
	hub.seq.Store((f.Epoch + 1) << hostEpochShift)
	hub.mu.Lock()
	hub.path = path
	hub.drafts = drafts
	out := hub.fileLocked()
	hub.mu.Unlock()
	return hub.writeFile(path, out)
}

// fileLocked is host.json as it is to be written now.
func (hub *hostHub) fileLocked() hostFile {
	f := hostFile{Epoch: hub.seq.Load() >> hostEpochShift, Drafts: make(map[string]hostDraft, len(hub.drafts))}
	for id, dr := range hub.drafts {
		f.Drafts[id] = hostDraft{Text: dr.GetText(), ClientID: dr.GetClientId(), At: dr.GetAt().AsTime()}
	}
	return f
}

// writeFile writes f as host.json at path. The caller holds saving since
// before it took f, so that an older f is never written over a newer.
func (hub *hostHub) writeFile(path string, f hostFile) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	write := hub.write
	if write == nil {
		write = fsutil.Write
	}
	return write(path, data)
}

// setDraft keeps the draft of h's session, saved soon: while h is its
// session's host, so that a host stopped as its session closes, whose
// last action is still under way, does not bring the draft back.
func (hub *hostHub) setDraft(h *sessionHost, dr *protocol.HostDraft, log func(error)) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.hosts[h.id] != h {
		return
	}
	if hub.drafts == nil {
		hub.drafts = map[string]*protocol.HostDraft{}
	}
	if dr.GetText() == "" {
		delete(hub.drafts, h.id)
	} else {
		hub.drafts[h.id] = dr
	}
	hub.saveSoonLocked(log)
}

// activeSubscriberStreams returns the total number of non-observer client
// subscription streams currently connected across all session hosts.
func (hub *hostHub) activeSubscriberStreams() int {
	hub.mu.Lock()
	hosts := make([]*sessionHost, 0, len(hub.hosts))
	for _, h := range hub.hosts {
		if h != nil {
			hosts = append(hosts, h)
		}
	}
	hub.mu.Unlock()

	total := 0
	for _, h := range hosts {
		h.mu.Lock()
		for _, c := range h.clients {
			if c != nil && c.streams > 0 {
				total += c.streams
			}
		}
		h.mu.Unlock()
	}
	return total
}

// seedSessionDraft pre-populates the shared composer draft of sessionID (for
// example on a newly branched session) so every Desktop and Android client
// subscribing to sessionID receives text ready to edit and send. It never
// overwrites a draft that a user or subscriber has already written.
func (d *Daemon) seedSessionDraft(sessionID, text string) {
	if sessionID == "" || strings.TrimSpace(text) == "" {
		return
	}
	if len(text) > hostDraftMax {
		n := hostDraftMax
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n]
	}
	hub := &d.hosts
	hub.mu.Lock()
	if hub.stopped || hub.closed[sessionID] {
		hub.mu.Unlock()
		return
	}
	h := hub.hosts[sessionID]
	if h == nil {
		if hub.drafts == nil {
			hub.drafts = map[string]*protocol.HostDraft{}
		}
		if hub.drafts[sessionID].GetText() == "" {
			hub.drafts[sessionID] = &protocol.HostDraft{
				Text: text,
				At:   timestamppb.Now(),
			}
			hub.saveSoonLocked(func(err error) { d.log.Warn("session host: drafts not saved", "err", err) })
		}
		hub.mu.Unlock()
		return
	}
	hub.mu.Unlock()
	h.seedInitialDraft(&protocol.HostOrigin{ClientId: "branch"}, text)
}

// unseedSessionDraft removes a pre-seeded draft for sessionID if no host was
// ever started for it (for example when a branched session fails to launch).
func (d *Daemon) unseedSessionDraft(sessionID string) {
	if sessionID == "" {
		return
	}
	hub := &d.hosts
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.hosts[sessionID] != nil {
		return
	}
	if _, ok := hub.drafts[sessionID]; ok {
		delete(hub.drafts, sessionID)
		hub.saveSoonLocked(func(err error) { d.log.Warn("session host: drafts not saved", "err", err) })
	}
}

// saveSoonLocked has host.json written in a moment, with what changes of
// it meanwhile.
func (hub *hostHub) saveSoonLocked(log func(error)) {
	if hub.path == "" || hub.save != nil {
		return
	}
	hub.save = time.AfterFunc(hostSaveDelay, func() {
		if err := hub.flush(); err != nil {
			log(err)
		}
	})
}

// flush writes a save that is due now, once one under way is through.
func (hub *hostHub) flush() error {
	hub.saving.Lock()
	defer hub.saving.Unlock()
	hub.mu.Lock()
	if hub.save == nil {
		hub.mu.Unlock()
		return nil
	}
	hub.save.Stop()
	hub.save = nil // what changes from here on is due another
	path, f := hub.path, hub.fileLocked()
	hub.mu.Unlock()
	return hub.writeFile(path, f)
}

// next numbers an event. Seqs grow across all of this daemon's hosts.
func (hub *hostHub) next() uint64 { return hub.seq.Add(1) }

// epoch is the first seq of this run.
func (hub *hostHub) epoch() uint64 { return hub.seq.Load() >> hostEpochShift << hostEpochShift }

// host is session s's host, started for it if it has none, and what lets
// it go: a host held so does not stop as its last subscriber's linger
// ends, and lingers once let go. It waits, as long as ctx lets it, for a
// host just started to have its state.
func (d *Daemon) host(ctx context.Context, s *session.Session) (*sessionHost, func(), error) {
	hub := &d.hosts
	for {
		hub.mu.Lock()
		if hub.refusesLocked(s) {
			hub.mu.Unlock()
			return nil, nil, errHostClosed
		}
		h := hub.hosts[s.ID()]
		if h == nil {
			h = d.newHostLocked(s)
			hub.mu.Unlock()
			go h.start(s)
		} else {
			hub.mu.Unlock()
		}
		select {
		case <-h.ready:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		h.mu.Lock()
		if !h.shut {
			h.holds++
			h.mu.Unlock()
			var once sync.Once
			return h, func() { once.Do(h.let) }, nil
		}
		// It stopped as it was found, its linger over: another takes its
		// place, unless its session closed.
		h.mu.Unlock()
	}
}

// newHostLocked makes session s's host, which start starts.
func (d *Daemon) newHostLocked(s *session.Session) *sessionHost {
	hub := &d.hosts
	if hub.hosts == nil {
		hub.hosts = map[string]*sessionHost{}
	}
	// The host outlives the request that started it: the daemon's run
	// bounds it.
	base := d.ctx
	if base == nil {
		base = context.Background() // a daemon not run, as in a test
	}
	alive, stop := context.WithCancel(base)
	seq := hub.seq.Load()
	h := &sessionHost{
		d: d, id: s.ID(), s: s, alive: alive, stop: stop,
		state:    &protocol.HostState{Seq: seq, Draft: hub.drafts[s.ID()], Queue: &protocol.HostQueue{}, Clients: &protocol.HostClients{}},
		floor:    seq,
		subs:     map[*hostSub]struct{}{},
		clients:  map[string]*hostClient{},
		known:    map[string]*hostKnown{},
		returned: map[string][]chan struct{}{},
		ready:    make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	hub.hosts[s.ID()] = h
	return h
}

// start reads the host's session for its first state, and follows it.
func (h *sessionHost) start(s *session.Session) {
	h.refreshInfo(s)
	h.refreshChat(h.alive, s)
	h.mu.Lock()
	h.lingerLocked()
	h.mu.Unlock()
	close(h.ready)
	h.run(h.alive)
}

// let lets the host go, as a request that held it ends.
func (h *sessionHost) let() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holds--
	h.lingerLocked()
}

// refusesLocked reports whether no host is to be started for s.
func (hub *hostHub) refusesLocked(s *session.Session) bool {
	closed, before := hub.closed[s.ID()]
	return hub.stopped || closed || before && s.CloseRequested()
}

// reopen has hosts started again for session id, brought back after its close.
func (hub *hostHub) reopen(id string) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed[id] {
		hub.closed[id] = false
	}
}

// forgetHost stops session id's host, as the session closes, drops its
// draft, and starts it no other unless the session is reopened.
func (d *Daemon) forgetHost(id string) {
	hub := &d.hosts
	hub.mu.Lock()
	h := hub.hosts[id]
	delete(hub.hosts, id)
	if hub.closed == nil {
		hub.closed = map[string]bool{}
	}
	hub.closed[id] = true
	if _, ok := hub.drafts[id]; ok {
		delete(hub.drafts, id)
		hub.saveSoonLocked(func(err error) { d.log.Warn("session host: drafts not saved", "err", err) })
	}
	hub.mu.Unlock()
	// Not waiting for it to be ready, or for an action under way: the
	// session's close holds what they may wait on. Each looks again once
	// it has the host's lock.
	if h != nil {
		h.mu.Lock()
		h.shutLocked()
		h.mu.Unlock()
	}
	d.approvals.forgetSession(id)
	d.endSessionSecrets(id)
	d.secretAsks.forget(id)
}

// stopHosts stops every host as the daemon stops, and starts no other.
func (d *Daemon) stopHosts() {
	hub := &d.hosts
	hub.mu.Lock()
	hub.stopped = true
	hosts := slices.Collect(maps.Values(hub.hosts))
	clear(hub.hosts)
	hub.mu.Unlock()
	for _, h := range hosts {
		h.mu.Lock()
		h.shutLocked()
		h.mu.Unlock()
	}
}

// sessionHost is one session's host.
type sessionHost struct {
	d     *Daemon
	id    string
	alive context.Context // the host's own, ended by stop

	actMu sync.Mutex // one action, or queued prompt typed, at a time

	mu          sync.Mutex
	s           *session.Session    // the session as it runs now
	state       *protocol.HostState // its fields are replaced, never changed in place
	infoKey     []byte              // what of state.Info an event is sent for
	ring        []*protocol.HostEvent
	ringBytes   int
	floor       uint64 // every event after it is in ring, but those made moot
	subs        map[*hostSub]struct{}
	clients     map[string]*hostClient
	known       map[string]*hostKnown // by client
	returned    map[string][]chan struct{}
	queue       []hostQueued
	queuedN     uint64
	delivered   time.Time // when a queued prompt was last typed
	failed      int       // the times the first queued prompt failed to be typed
	holds       int       // the requests holding the host (Daemon.host)
	linger      *time.Timer
	stop        context.CancelFunc
	ready       chan struct{} // closed once the host has its state
	stopped     chan struct{} // closed when it stops
	shut        bool
	draftEdited bool // true once any draft mutation has been emitted on this host
}

type hostSub struct {
	client string
	// observer follows without being among the clients
	// (SubscribeSession.observer).
	observer  bool
	approvals bool
	cursor    uint64        // the seq of the last event it was sent
	wake      chan struct{} // there is more for it
}

type hostClient struct {
	name      string
	since     time.Time
	streams   int
	approvals int
}

// hostKnown is what a host knows of a front-end: whether its requests come
// from this daemon's socket or the mesh, which binds its client_id to it,
// how many active streams it has, when it was last heard of, and the
// results of its actions, to take each once.
type hostKnown struct {
	local   bool // its requests come from this daemon's socket, not the mesh
	streams int  // active subscriptions, including observers
	last    time.Time
	results map[uint64]*protocol.SessionActionResult
	errors  map[uint64]error
	order   []uint64
}

type hostQueued struct {
	item *protocol.HostQueued
	keys []byte
}

func (h *sessionHost) session() *session.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s
}

// emitLocked numbers ev, keeps it and wakes the subscribers: the state is
// already as ev leaves it.
func (h *sessionHost) emitLocked(origin *protocol.HostOrigin, ev *protocol.HostEvent) uint64 {
	ev.Seq = h.d.hosts.next()
	ev.Origin = origin
	h.state.Seq = ev.Seq
	h.dropMootLocked(ev)
	h.ring = append(h.ring, ev)
	h.ringBytes += proto.Size(ev)
	for len(h.ring) > 1 && (len(h.ring) > hostRing || h.ringBytes > hostRingBytes) {
		h.floor = h.ring[0].GetSeq()
		h.ringBytes -= proto.Size(h.ring[0])
		h.ring[0] = nil
		h.ring = h.ring[1:]
	}
	for sub := range h.subs {
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
	return ev.Seq
}

// snapshot is a copy of the state, as stateLocked makes it.
func (h *sessionHost) snapshot() *protocol.HostState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stateLocked()
}

// stateLocked is a copy of the state to send: its fields are shared, as
// they are never changed in place.
func (h *sessionHost) stateLocked() *protocol.HostState {
	st := h.state
	return &protocol.HostState{Seq: st.Seq, Info: st.Info, Chat: st.Chat, Live: st.Live, Draft: st.Draft, Queue: st.Queue, Clients: st.Clients}
}

// dropMootLocked takes out of the ring the event that ev, about to be kept,
// makes moot: of info, the streaming reply, the draft, the queue and the
// clients, each event carries the whole, so the last is enough. The ring
// holds one of each at most, and a reply that streams, each event of it
// longer than the one before, does not fill it.
func (h *sessionHost) dropMootLocked(ev *protocol.HostEvent) {
	kind := wholeKind(ev)
	if kind == "" {
		return
	}
	for i, old := range slices.Backward(h.ring) {
		if wholeKind(old) == kind {
			h.ringBytes -= proto.Size(old)
			h.ring = slices.Delete(h.ring, i, i+1)
			return
		}
	}
}

// afterLocked is the events after seq that none after them made moot
// (dropMootLocked).
func (h *sessionHost) afterLocked(seq uint64) []*protocol.HostEvent {
	i := sort.Search(len(h.ring), func(i int) bool { return h.ring[i].GetSeq() > seq })
	return slices.Clone(h.ring[i:])
}

// wholeKind names the kind of an event that carries its part of the
// state whole, "" for one that does not.
func wholeKind(ev *protocol.HostEvent) string {
	switch ev.GetBody().(type) {
	case *protocol.HostEvent_Info:
		return "info"
	case *protocol.HostEvent_Live:
		return "live"
	case *protocol.HostEvent_Draft:
		return "draft"
	case *protocol.HostEvent_Queue:
		return "queue"
	case *protocol.HostEvent_Clients:
		return "clients"
	}
	return ""
}

// subscribe adds a subscriber for req, of a front-end whose requests come
// from origin, and says what it is sent first: what it missed after req's
// last_seen_seq, if the host has all of it, else the host's state.
func (h *sessionHost) subscribe(req *protocol.SubscribeSession, origin string) (*hostSub, *protocol.HostSubscribed, error) {
	return h.subscribeWith(req, origin, nil)
}

func (h *sessionHost) subscribeWith(req *protocol.SubscribeSession, origin string, onSubscribe func(*hostSub)) (*hostSub, *protocol.HostSubscribed, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return nil, nil, errHostClosed
	}
	k, err := h.knowLocked(req.GetClientId(), origin)
	if err != nil {
		return nil, nil, err
	}
	observer := req.GetObserver()
	sub := &hostSub{
		client:    req.GetClientId(),
		observer:  observer,
		approvals: req.GetApprovals() && !observer,
		cursor:    h.state.GetSeq(),
		wake:      make(chan struct{}, 1),
	}
	if onSubscribe != nil {
		onSubscribe(sub)
	}
	h.clearReturnedLocked(sub.client)
	first := &protocol.HostSubscribed{Epoch: h.d.hosts.epoch()}
	if last := req.GetLastSeenSeq(); last != 0 && last >= h.floor && last <= h.state.GetSeq() {
		first.Replay = h.afterLocked(last)
	} else {
		first.State = h.stateLocked()
	}
	h.subs[sub] = struct{}{}
	k.streams++
	if h.linger != nil {
		h.linger.Stop()
		h.linger = nil
	}
	if sub.observer {
		return sub, first, nil
	}
	name := clientName(req.GetClientName())
	c := h.clients[sub.client]
	if c == nil {
		c = &hostClient{name: name, since: time.Now()}
		h.clients[sub.client] = c
	}
	c.streams++
	if sub.approvals {
		c.approvals++
	}
	if name != "" {
		c.name = name
	}
	h.clientsChangedLocked()
	return sub, first, nil
}

// checkClient refuses a client_id no host takes: none, too long, or one
// that would show as something else.
func checkClient(id string) error {
	switch {
	case id == "":
		return errors.New("a session action or subscription names its front-end (client_id)")
	case len(id) > hostClientMax:
		return fmt.Errorf("a client_id is at most %d bytes", hostClientMax)
	case strings.ContainsFunc(id, protocol.Spoofing):
		return errors.New("a client_id is printable")
	}
	return nil
}

// clientName is a front-end's name as others are shown it: on one line,
// printable, and at most hostNameMax characters.
func clientName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	name = protocol.Printable(name)
	if r := []rune(name); len(r) > hostNameMax {
		name = string(r[:hostNameMax-1]) + "…"
	}
	return name
}

// knowLocked is what the host knows of front-end client, whose request
// came from origin: "" for this daemon's socket, else the peer that passed
// it on. The first request of a client_id binds it to this daemon's socket
// or to the mesh, until the host forgets the front-end: one from the other
// with the same client_id is another's, refused, so no peer acts as a
// window on this machine, nor a window here as a front-end elsewhere.
//
// It is not bound to the peer that passed it on. That peer is only the
// last hop: a front-end on another node reaches this one directly or
// through a third, as the mesh's routes change while it follows a session,
// and no hop before the last is known for sure. A front-end that came
// another way is still the one whose actions the host took once each.
func (h *sessionHost) knowLocked(client, origin string) (*hostKnown, error) {
	local := origin == ""
	k := h.known[client]
	if k == nil {
		k = &hostKnown{
			local:   local,
			results: map[uint64]*protocol.SessionActionResult{},
			errors:  map[uint64]error{},
		}
		h.known[client] = k
	} else if k.local != local {
		return nil, fmt.Errorf("client_id %q is another front-end's", client)
	}
	k.last = time.Now()
	return k, nil
}

// forgetLocked forgets the front-ends with no stream that were last heard
// of before hostForget ago.
func (h *sessionHost) forgetLocked(now time.Time) {
	for id, k := range h.known {
		if k.streams == 0 && now.Sub(k.last) > hostForget {
			delete(h.known, id)
		}
	}
}

// unsubscribe takes sub away.
func (h *sessionHost) unsubscribe(sub *hostSub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[sub]; !ok {
		return
	}
	delete(h.subs, sub)
	if c := h.clients[sub.client]; c != nil && !sub.observer {
		c.streams--
		if sub.approvals {
			c.approvals--
		}
		if c.streams <= 0 {
			delete(h.clients, sub.client)
		}
	}
	if k := h.known[sub.client]; k != nil {
		k.streams--
		k.last = time.Now()
	}
	if !h.shut {
		h.clientsChangedLocked()
		h.lingerLocked()
	}
}

// handOff releases sub's hold on the session's approvals, waiting
// hostApprovalGrace only while its front-end has no other active stream
// and has not returned.
func (h *sessionHost) handOff(sub *hostSub, release func()) {
	if release == nil {
		return
	}
	h.mu.Lock()
	grace := hostApprovalGrace
	if h.shut || h.otherStreamLocked(sub) || grace <= 0 {
		h.mu.Unlock()
		release()
		return
	}
	ch := make(chan struct{})
	if h.returned == nil {
		h.returned = map[string][]chan struct{}{}
	}
	h.returned[sub.client] = append(h.returned[sub.client], ch)
	h.mu.Unlock()
	go func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			h.removeReturned(sub.client, ch)
		case <-ch:
		case <-h.stopped:
		}
		release()
	}()
}

// otherStreamLocked reports whether sub's front-end has another active
// subscription besides sub.
func (h *sessionHost) otherStreamLocked(sub *hostSub) bool {
	k := h.known[sub.client]
	if k == nil {
		return false
	}
	if _, active := h.subs[sub]; active {
		return k.streams > 1
	}
	return k.streams > 0
}

func (h *sessionHost) clearReturnedLocked(client string) {
	for _, ch := range h.returned[client] {
		close(ch)
	}
	delete(h.returned, client)
}

func (h *sessionHost) removeReturned(client string, ch chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	chs := h.returned[client]
	i := slices.Index(chs, ch)
	if i < 0 {
		return
	}
	chs = slices.Delete(chs, i, i+1)
	if len(chs) == 0 {
		delete(h.returned, client)
	} else {
		h.returned[client] = chs
	}
}

// clientsChangedLocked sends who is subscribed, if it changed.
func (h *sessionHost) clientsChangedLocked() {
	out := &protocol.HostClients{}
	for id, c := range h.clients {
		out.Clients = append(out.Clients, &protocol.HostClient{Id: id, Name: c.name, Since: timestamppb.New(c.since), Approvals: c.approvals > 0})
	}
	slices.SortFunc(out.Clients, func(a, b *protocol.HostClient) int {
		if c := a.GetSince().AsTime().Compare(b.GetSince().AsTime()); c != 0 {
			return c
		}
		return compareStrings(a.GetId(), b.GetId())
	})
	if proto.Equal(out, h.state.GetClients()) {
		return
	}
	h.state.Clients = out
	h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Clients{Clients: out}})
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// lingerLocked stops the host hostLinger after its last subscriber left
// and the last request holding it let it go, unless one comes back, or
// its queue still waits.
func (h *sessionHost) lingerLocked() {
	if len(h.subs) > 0 || h.holds > 0 || h.linger != nil || h.shut {
		return
	}
	h.linger = time.AfterFunc(hostLinger, h.lingered)
}

// lingered stops the host as its linger ends, unless a subscriber came
// back, a request holds it, or its queue waits.
func (h *sessionHost) lingered() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.linger = nil
	if len(h.subs) > 0 || h.holds > 0 || h.shut {
		return
	}
	if len(h.queue) > 0 {
		h.lingerLocked()
		return
	}
	hub := &h.d.hosts
	hub.mu.Lock()
	if hub.hosts[h.id] == h {
		delete(hub.hosts, h.id)
	}
	hub.mu.Unlock()
	h.shutLocked()
}

// shutLocked stops the host: its subscribers are told the session is no
// longer hosted, and start over with a new host if it still runs.
func (h *sessionHost) shutLocked() {
	if h.shut {
		return
	}
	h.shut = true
	if h.linger != nil {
		h.linger.Stop()
		h.linger = nil
	}
	clear(h.returned)
	if h.stop != nil {
		h.stop()
	}
	close(h.stopped)
}

// pending is what sub is sent next: the events after its cursor, or the
// state again when it fell so far behind that the host no longer has
// them.
func (h *sessionHost) pending(sub *hostSub) ([]*protocol.HostEvent, *protocol.HostSubscribed) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub.cursor < h.floor {
		sub.cursor = h.state.GetSeq()
		return nil, &protocol.HostSubscribed{State: h.stateLocked(), Epoch: h.d.hosts.epoch()}
	}
	events := h.afterLocked(sub.cursor)
	sub.cursor = h.state.GetSeq()
	return events, nil
}

// run follows the host's session, and the one that takes its place when
// it sleeps and wakes, until ctx ends.
func (h *sessionHost) run(ctx context.Context) {
	tick := time.NewTicker(hostTick)
	defer tick.Stop()
	for {
		s := h.session()
		h.follow(ctx, s)
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if next, ok := h.d.sessions.get(h.id); ok && next != s {
				h.mu.Lock()
				h.s = next
				h.mu.Unlock()
				break
			}
		}
	}
}

// follow sends what changes of s until it ends or ctx does.
func (h *sessionHost) follow(ctx context.Context, s *session.Session) {
	// changed is taken before each read of s and renewed only once it fired:
	// a change while the loop serves another case then still wakes it,
	// rather than waiting for the next tick.
	changed := s.Changed()
	h.refreshInfo(s)
	size := func() int64 {
		fi, err := os.Stat(s.TranscriptPath())
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	makePoll, screen := screenPollerFactory(&h.d.live, s)
	feed, stop := h.d.live.followPolled(liveKey(h.id, ""), size, screen, makePoll)
	defer stop()
	// The log is read once it is followed: the feed tells only of what it
	// grows by from then on, so what came between would not be seen.
	h.refreshChat(ctx, s)
	tick := time.NewTicker(hostTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Done():
			if ctx.Err() == nil {
				h.refreshChat(ctx, s)
			}
			h.refreshInfo(s)
			return
		case <-changed:
			changed = s.Changed()
			h.refreshOnChange(ctx, s)
		case l, ok := <-feed:
			if !ok {
				feed = nil // s ended, and is forgotten: s.Done is next
				continue
			}
			if l.GetLogged() {
				h.refreshChat(ctx, s)
			}
			h.setLive(l)
		case <-tick.C:
			h.refreshOnChange(ctx, s)
			h.deliver(ctx, s)
			h.mu.Lock()
			h.forgetLocked(time.Now())
			h.mu.Unlock()
		}
	}
}

// refreshOnChange refreshes chat before emitting HostEvent_Info whenever a
// turn ended or the conversation switched, so subscribers see final replies
// and tool results before the idle/done status transition.
func (h *sessionHost) refreshOnChange(ctx context.Context, s *session.Session) {
	if h.infoNeedsChat(s) {
		h.refreshChat(ctx, s)
	}
	if h.refreshInfo(s) {
		h.refreshChat(ctx, s)
	}
}

func (h *sessionHost) infoNeedsChat(s *session.Session) bool {
	info := s.Info()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return false
	}
	prev := h.state.GetInfo()
	if prev == nil {
		return true
	}
	if prev.GetConversationId() != info.GetConversationId() || prev.GetTurns() != info.GetTurns() {
		return true
	}
	prevWork := protocol.AtWork(prev.GetStatus()) || prev.GetStatus() == protocol.AgentWaiting || prev.GetApproval() != nil
	curWork := protocol.AtWork(info.GetStatus()) || info.GetStatus() == protocol.AgentWaiting || info.GetApproval() != nil
	return prevWork && !curWork
}

// refreshInfo sends s's info if it changed, and reports whether its
// conversation may have: it is another, or a turn ended.
func (h *sessionHost) refreshInfo(s *session.Session) (chat bool) {
	info := s.Info()
	if entry, ok := h.d.savedRecord(h.id); ok {
		entry.Def.Lead(info)
	}
	h.d.withHead(info)
	// The last output moves with every byte: it is sent with the rest,
	// not for itself.
	last := info.LastOutput
	info.LastOutput = nil
	key, _ := proto.MarshalOptions{Deterministic: true}.Marshal(info)
	info.LastOutput = last
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut || bytes.Equal(key, h.infoKey) {
		return false
	}
	prev := h.state.GetInfo()
	chat = prev == nil || prev.GetConversationId() != info.GetConversationId() || prev.GetTurns() != info.GetTurns()
	h.infoKey = key
	h.state.Info = info
	h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Info{Info: info}})
	return chat
}

// refreshChat reads s's conversation and sends what changed of it.
func (h *sessionHost) refreshChat(ctx context.Context, s *session.Session) {
	chat, err := h.d.chatForSession(ctx, s, transcript.Span{})
	if err != nil {
		h.d.log.Debug("session host: conversation not read", "session", h.id, "err", err)
		return
	}
	chat = h.d.withPriorSegments(ctx, h.id, chat, transcript.Span{})
	// The conversation is the cache's, shared: a shallow copy carries the
	// usage reported over the session's own.
	reply := shallow(chat)
	s.SyncTranscriptUsage(chat.GetUsage())
	reply.Usage = withReported(chat.GetUsage(), s.Reported())
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return
	}
	p := chatPatch(h.state.GetChat(), reply)
	if p == nil {
		return
	}
	h.state.Chat = reply
	h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Chat{Chat: p}})
}

// chatPatch is what makes cur of old, nil when they are the same.
func chatPatch(old, cur *protocol.Chat) *protocol.HostChatPatch {
	p := &protocol.HostChatPatch{
		Conversation: cur.GetConversation(), Truncated: cur.GetTruncated(), Start: cur.GetStart(),
		Usage: cur.GetUsage(), Agents: cur.GetAgents(), Supported: cur.GetSupported(),
	}
	msgs := cur.GetMessages()
	if old == nil || old.GetConversation() != cur.GetConversation() {
		p.Whole, p.Messages = true, msgs
		return p
	}
	prev := old.GetMessages()
	drop, keep := 0, 0
	if len(msgs) > 0 {
		if drop = slices.IndexFunc(prev, func(m *protocol.ChatMessage) bool { return sameMessage(m, msgs[0]) }); drop < 0 {
			p.Whole, p.Messages = true, msgs
			return p
		}
		for drop+keep < len(prev) && keep < len(msgs) && sameMessage(prev[drop+keep], msgs[keep]) {
			keep++
		}
	}
	if drop == 0 && keep == len(prev) && keep == len(msgs) &&
		old.GetTruncated() == cur.GetTruncated() && old.GetStart() == cur.GetStart() && old.GetSupported() == cur.GetSupported() &&
		proto.Equal(old.GetUsage(), cur.GetUsage()) && slices.EqualFunc(old.GetAgents(), cur.GetAgents(), func(a, b *protocol.SubAgent) bool { return proto.Equal(a, b) }) {
		return nil
	}
	p.Drop, p.Keep, p.Messages = int32(drop), int32(keep), msgs[keep:]
	return p
}

// setLive sends what streams of the reply, if it changed.
func (h *sessionHost) setLive(l *protocol.ChatLive) {
	live := &protocol.ChatLive{Blocks: l.GetBlocks()}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut || proto.Equal(live, h.state.GetLive()) {
		return
	}
	if h.state.GetLive() == nil && len(live.GetBlocks()) == 0 {
		h.state.Live = live
		return
	}
	h.state.Live = live
	h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Live{Live: live}})
}

// deliver types the first queued prompt once the agent has settled at its
// prompt, as an agent's messages are. One that fails hostDeliverTries
// times is given up, for the prompts after it.
func (h *sessionHost) deliver(ctx context.Context, s *session.Session) {
	h.mu.Lock()
	if len(h.queue) == 0 || h.shut {
		h.mu.Unlock()
		return
	}
	first, delivered := h.queue[0], h.delivered
	h.mu.Unlock()
	if !h.deliverable(s, delivered, time.Now()) {
		return
	}
	// An action typing meanwhile goes first: the next tick tries again.
	if !h.actMu.TryLock() {
		return
	}
	defer h.actMu.Unlock()
	h.mu.Lock()
	if h.shut || len(h.queue) == 0 || h.queue[0].item != first.item {
		h.mu.Unlock()
		return // cancelled meanwhile, or the session closed
	}
	h.mu.Unlock()
	err := h.d.sendToSession(ctx, s, first.item.GetText(), first.keys)
	var noticeTitle, noticeBody string
	h.mu.Lock()
	if h.shut || len(h.queue) == 0 || h.queue[0].item != first.item {
		h.mu.Unlock()
		return
	}
	if err != nil {
		if errors.Is(err, ErrDeliveryUncertain) {
			// Delivery left on the wire without an ack: settle the queued item
			// immediately without retrying so the prompt is never submitted twice,
			// and publish a terminal notice so front-ends do not see it vanish silently.
			h.d.log.Warn("session host: queued prompt delivery uncertain; settling without retry", "session", h.id, "queued", first.item.GetId(), "err", err)
			h.delivered = time.Now()
			h.failed = 0
			h.queue = h.queue[1:]
			h.queueChangedLocked(nil)
			noticeTitle = "Queued prompt delivery uncertain"
			noticeBody = fmt.Sprintf("Queued prompt %s was sent but acknowledgment was lost; check the conversation before resending (%s)", first.item.GetId(), err.Error())
			h.mu.Unlock()
			s.PostNotice(noticeTitle, noticeBody)
			return
		}
		h.failed++
		h.d.log.Warn("session host: queued prompt not typed", "session", h.id, "tries", h.failed, "err", err)
		if h.failed < hostDeliverTries {
			h.mu.Unlock()
			return
		}
		h.d.log.Warn("session host: queued prompt given up", "session", h.id, "queued", first.item.GetId())
		h.queue = h.queue[1:]
		h.failed = 0
		h.queueChangedLocked(nil)
		noticeTitle = "Queued prompt failed"
		noticeBody = fmt.Sprintf("Queued prompt %s could not be delivered after %d attempts (%s)", first.item.GetId(), hostDeliverTries, err.Error())
		h.mu.Unlock()
		s.PostNotice(noticeTitle, noticeBody)
		return
	}
	h.delivered = time.Now()
	h.failed = 0
	h.queue = h.queue[1:]
	h.queueChangedLocked(first.item.GetOrigin())
	h.emitLocked(first.item.GetOrigin(), &protocol.HostEvent{Body: &protocol.HostEvent_Prompt{Prompt: &protocol.HostPrompt{Text: first.item.GetText(), QueuedId: first.item.GetId()}}})
	h.mu.Unlock()
}

// deliverable reports whether the agent of s is ready for the first queued
// prompt: settled at its prompt, and not typed into since then. A session
// that nobody typed into yet, of an agent that does not say when it is at
// its prompt (one with no hooks or prompt detection), gets its first
// prompt once it is ready as a new session is for its initial prompt.
func (h *sessionHost) deliverable(s *session.Session, delivered, now time.Time) bool {
	at, since := s.AtPrompt()
	if !at {
		return s.LastInput().IsZero() && h.d.initialPromptReady(s, now)
	}
	return now.Sub(since) >= deliverySettle && now.Sub(s.LastInput()) >= deliveryQuiet &&
		(since.After(delivered) || now.Sub(delivered) >= deliveryRetry)
}

func (h *sessionHost) queueChangedLocked(origin *protocol.HostOrigin) uint64 {
	q := &protocol.HostQueue{}
	for _, item := range h.queue {
		q.Items = append(q.Items, item.item)
	}
	h.state.Queue = q
	return h.emitLocked(origin, &protocol.HostEvent{Body: &protocol.HostEvent_Queue{Queue: q}})
}

// act takes a front-end's action, once for each of its client_seq. origin
// is where the request came from, which client_id is bound to.
func (h *sessionHost) act(ctx context.Context, r *protocol.SessionAction, fromPeer bool, origin string) (*protocol.SessionActionResult, error) {
	client, seq := r.GetClientId(), r.GetClientSeq()
	if err := checkClient(client); err != nil {
		return nil, err
	}
	h.actMu.Lock()
	defer h.actMu.Unlock()
	h.mu.Lock()
	if h.shut {
		h.mu.Unlock()
		return nil, errHostClosed
	}
	k, err := h.knowLocked(client, origin)
	var took *protocol.SessionActionResult
	var settledErr error
	if err == nil && seq != 0 {
		took = k.results[seq]
		settledErr = k.errors[seq]
	}
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if took != nil {
		out := proto.CloneOf(took)
		out.Duplicate = true
		return out, nil
	}
	if settledErr != nil {
		return nil, settledErr
	}
	by := &protocol.HostOrigin{ClientId: client, ClientSeq: seq}
	var res *protocol.SessionActionResult
	switch a := r.GetAction().(type) {
	case *protocol.SessionAction_SetDraft:
		res, err = h.setDraft(by, a.SetDraft.GetText())
	case *protocol.SessionAction_SendPrompt:
		res, err = h.sendPrompt(ctx, by, a.SendPrompt)
	case *protocol.SessionAction_CancelQueued:
		res, err = h.cancelQueued(by, a.CancelQueued.GetId())
	case *protocol.SessionAction_AnswerApproval:
		res, err = h.answerApproval(ctx, by, a.AnswerApproval, fromPeer)
	default:
		err = errors.New("a session action names what to do")
	}
	if err != nil {
		if seq != 0 && errors.Is(err, ErrDeliveryUncertain) {
			h.mu.Lock()
			h.rememberErrorLocked(k, seq, err)
			h.mu.Unlock()
		}
		return nil, err
	}
	if seq != 0 {
		h.mu.Lock()
		h.rememberLocked(k, seq, res)
		h.mu.Unlock()
	}
	return res, nil
}

func (h *sessionHost) rememberLocked(k *hostKnown, seq uint64, res *protocol.SessionActionResult) {
	k.results[seq] = res
	delete(k.errors, seq)
	k.order = append(k.order, seq)
	k.last = time.Now()
	for len(k.order) > hostRemembered {
		old := k.order[0]
		delete(k.results, old)
		delete(k.errors, old)
		k.order = k.order[1:]
	}
}

func (h *sessionHost) rememberErrorLocked(k *hostKnown, seq uint64, err error) {
	if k.errors == nil {
		k.errors = map[uint64]error{}
	}
	k.errors[seq] = err
	delete(k.results, seq)
	k.order = append(k.order, seq)
	k.last = time.Now()
	for len(k.order) > hostRemembered {
		old := k.order[0]
		delete(k.results, old)
		delete(k.errors, old)
		k.order = k.order[1:]
	}
}

func (h *sessionHost) setDraft(origin *protocol.HostOrigin, text string) (*protocol.SessionActionResult, error) {
	if len(text) > hostDraftMax {
		return nil, fmt.Errorf("a draft is at most %d bytes", hostDraftMax)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return nil, errHostClosed
	}
	if h.state.GetDraft().GetText() == text {
		return &protocol.SessionActionResult{}, nil
	}
	return &protocol.SessionActionResult{Seq: h.draftLocked(origin, text)}, nil
}

// seedInitialDraft sets the initial draft on a live host only if no draft is
// present and no draft edit has ever been emitted on this host.
func (h *sessionHost) seedInitialDraft(origin *protocol.HostOrigin, text string) {
	if len(text) > hostDraftMax {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut || h.draftEdited || h.state.GetDraft().GetText() != "" {
		return
	}
	h.draftLocked(origin, text)
}

func (h *sessionHost) draftLocked(origin *protocol.HostOrigin, text string) uint64 {
	dr := &protocol.HostDraft{Text: text, ClientId: origin.GetClientId(), At: timestamppb.Now()}
	h.draftEdited = true
	h.state.Draft = dr
	h.d.hosts.setDraft(h, dr, func(err error) { h.d.log.Warn("session host: drafts not saved", "err", err) })
	return h.emitLocked(origin, &protocol.HostEvent{Body: &protocol.HostEvent_Draft{Draft: dr}})
}

// clearDraftLocked empties the draft origin's front-end wrote last, or an
// adopted draft matching the prompt text just sent.
func (h *sessionHost) clearDraftLocked(origin *protocol.HostOrigin, sent string) uint64 {
	dr := h.state.GetDraft()
	if dr.GetText() == "" {
		return 0
	}
	if dr.GetClientId() != origin.GetClientId() && dr.GetText() != sent {
		return 0
	}
	return h.draftLocked(origin, "")
}

func (h *sessionHost) sendPrompt(ctx context.Context, origin *protocol.HostOrigin, p *protocol.HostSendPrompt) (*protocol.SessionActionResult, error) {
	text, keys := p.GetText(), p.GetKeys()
	switch {
	case len(text) > hostPromptMax:
		return nil, fmt.Errorf("a prompt is at most %d bytes", hostPromptMax)
	case len(keys) > hostKeysMax:
		return nil, fmt.Errorf("a prompt's keys are at most %d bytes", hostKeysMax)
	case text == "" && len(keys) == 0:
		return nil, errors.New("a prompt has text or keys")
	}
	mode := submitModeFromProto(p.GetSubmitMode())
	// Text with no keys is submitted as the composer submits it when using the
	// default submit mode (or when queued in the offline host prompt queue).
	if text != "" && len(keys) == 0 && (p.GetSubmitMode() == protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED || p.GetQueue()) {
		keys = []byte{'\r'}
	}
	if p.GetQueue() {
		return h.queuePrompt(origin, text, keys, p.GetClearDraft())
	}
	h.mu.Lock()
	shut, s := h.shut, h.s
	h.mu.Unlock()
	if shut {
		return nil, errHostClosed
	}
	if err := h.d.sendToSessionWithMode(ctx, s, text, keys, mode); err != nil {
		if errors.Is(err, ErrDeliveryUncertain) && p.GetClearDraft() {
			h.mu.Lock()
			if !h.shut {
				h.clearDraftLocked(origin, text)
			}
			h.mu.Unlock()
		}
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return &protocol.SessionActionResult{}, nil // typed as the session closed: no one is told
	}
	res := &protocol.SessionActionResult{Seq: h.emitLocked(origin, &protocol.HostEvent{Body: &protocol.HostEvent_Prompt{Prompt: &protocol.HostPrompt{Text: text}}})}
	if p.GetClearDraft() {
		if seq := h.clearDraftLocked(origin, text); seq != 0 {
			res.Seq = seq
		}
	}
	return res, nil
}

// queuePrompt puts a prompt in the queue, to be typed once the agent is
// at its prompt.
func (h *sessionHost) queuePrompt(origin *protocol.HostOrigin, text string, keys []byte, clearDraft bool) (*protocol.SessionActionResult, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("a queued prompt has text")
	}
	// Refused now, as typing it would be: a prompt that fails each time
	// would hold up the queue behind it.
	if strings.Contains(text, "\x1b[201~") {
		return nil, errors.New("a prompt may not end a paste (ESC [201~)")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return nil, errHostClosed
	}
	if len(h.queue) >= hostQueueMax {
		return nil, fmt.Errorf("the queue holds %d prompts at most", hostQueueMax)
	}
	h.queuedN++
	item := &protocol.HostQueued{Id: "q" + strconv.FormatUint(h.queuedN, 10), Text: text, Origin: origin, At: timestamppb.Now()}
	h.queue = append(h.queue, hostQueued{item: item, keys: keys})
	res := &protocol.SessionActionResult{Queued: true, QueuedId: item.Id, Seq: h.queueChangedLocked(origin)}
	if clearDraft {
		if seq := h.clearDraftLocked(origin, text); seq != 0 {
			res.Seq = seq
		}
	}
	return res, nil
}

func (h *sessionHost) cancelQueued(origin *protocol.HostOrigin, id string) (*protocol.SessionActionResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return nil, errHostClosed
	}
	i := slices.IndexFunc(h.queue, func(q hostQueued) bool { return q.item.GetId() == id })
	if i < 0 {
		return nil, fmt.Errorf("no queued prompt %q: it went to the agent, or was cancelled", id)
	}
	if i == 0 {
		h.failed = 0
	}
	h.queue = slices.Delete(h.queue, i, i+1)
	return &protocol.SessionActionResult{Seq: h.queueChangedLocked(origin)}, nil
}

// answerApproval answers an approval of the host's session: one of
// another's is refused, as answer_approval refuses it for that session.
func (h *sessionHost) answerApproval(ctx context.Context, origin *protocol.HostOrigin, r *protocol.AnswerApproval, fromPeer bool) (*protocol.SessionActionResult, error) {
	if sid, ok := h.d.approvalSession(r.GetApprovalId()); !ok || sid != h.id {
		return nil, errors.New("the approval was answered or withdrawn, or is not this session's")
	}
	s := h.session()
	if err := h.d.answerApproval(ctx, s, r, fromPeer); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return &protocol.SessionActionResult{}, nil
	}
	return &protocol.SessionActionResult{Seq: h.emitLocked(origin, &protocol.HostEvent{Body: &protocol.HostEvent_ApprovalAnswered{
		ApprovalAnswered: &protocol.HostApprovalAnswered{ApprovalId: r.GetApprovalId(), Decision: r.GetDecision()},
	}})}, nil
}

// tellApprovalAnswered tells the host of session id, if it has one, that
// a front-end answered r outside a session action, as a window's
// AnswerApproval does: its subscribers, an AHP client's mirror among
// them, learn the decision as they do one answered through the host
// (answerApproval). No host is started for it.
func (d *Daemon) tellApprovalAnswered(id string, r *protocol.AnswerApproval) {
	hub := &d.hosts
	hub.mu.Lock()
	h := hub.hosts[id]
	hub.mu.Unlock()
	if h == nil {
		return
	}
	select {
	case <-h.ready:
	default:
		return // its first state, read after this, has the answer
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shut {
		return
	}
	h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_ApprovalAnswered{
		ApprovalAnswered: &protocol.HostApprovalAnswered{ApprovalId: r.GetApprovalId(), Decision: r.GetDecision()},
	}})
}

// handleSubscribeSession feeds a front-end one session's host until it
// hangs up, the session closes, or the daemon stops.
func (d *Daemon) handleSubscribeSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) (err error) {
	req, err := protocol.Body[*protocol.SubscribeSession](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), req.GetSessionId()); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) {
		if isLocalOnlyAHP(ctx) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
		if !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
			wireReq := req
			if isExternalFrontEnd(ctx) && !req.GetExternal() {
				wireReq = proto.CloneOf(req)
				wireReq.External = true
			}
			return d.relayToPeer(ctx, protocol.TypeSubscribeSession, wireReq, stream)
		}
	}
	if err := checkClient(req.GetClientId()); err != nil {
		return err
	}
	s, ok := d.scopedSession(req.GetNodeId(), req.GetSessionId())
	if !ok {
		return fmt.Errorf("unknown session %s", req.GetSessionId())
	}
	if isLocalOnlyAHP(ctx) && !d.local(s.Info().GetNodeId()) {
		return fmt.Errorf("ahp scope is local; remote node %q is not allowed", s.Info().GetNodeId())
	}
	h, let, err := d.host(ctx, s)
	if err != nil {
		return err
	}
	// Its subscriber holds the host from here on.
	var release func()
	sub, first, err := h.subscribeWith(req, peerOf(ctx), func(sub *hostSub) {
		if !sub.approvals {
			return
		}
		switch {
		case isExternalFrontEnd(ctx) || req.GetExternal():
			release = d.approvals.holdSessionExternal(s.ID(), 0)
		case req.GetSecrets():
			release = d.approvals.holdSessionSecrets(s.ID(), 0)
		default:
			release = d.approvals.holdSession(s.ID(), 0)
		}
	})
	let()
	if err != nil {
		return err
	}
	defer h.unsubscribe(sub)
	if release != nil {
		defer h.handOff(sub, release)
	}
	if req.GetPackStream() {
		stream.PackStream()
	}
	hang := watchStreamHangup(stream, nil)
	defer func() {
		err = hang.finish(ctx, env.GetId(), err)
	}()
	subscribed := func(sent *protocol.HostSubscribed) error {
		if req.GetNoChat() {
			sent = withoutChat(sent)
		}
		return stream.Send(protocol.TypeHostSubscribed, env.GetId(), sent)
	}
	if req.GetGlance() && !req.GetNoChat() {
		if part := glanceState(first); part != nil {
			if err := subscribed(part); err != nil {
				return err
			}
		}
	}
	if err := subscribed(first); err != nil {
		return err
	}
	for {
		select {
		case <-sub.wake:
			events, again := h.pending(sub)
			if again != nil {
				if err := subscribed(again); err != nil {
					return err
				}
			}
			for _, ev := range events {
				if req.GetNoChat() && ofChat(ev) {
					continue
				}
				if err := stream.Send(protocol.TypeHostEvent, env.GetId(), ev); err != nil {
					return err
				}
			}
		case <-h.stopped:
			return errors.New("the session is no longer hosted: subscribe again")
		case err := <-hang.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// glanceState is first with a glance at its conversation, nil when that
// is short enough to come whole. Its state is of seq 0: a front-end that
// loses the stream before the whole comes has nothing to have replayed.
func glanceState(first *protocol.HostSubscribed) *protocol.HostSubscribed {
	part := glance(first.GetState().GetChat())
	if part == nil {
		return nil
	}
	st := shallow(first.GetState())
	st.Seq, st.Chat = 0, part
	return &protocol.HostSubscribed{State: st, Epoch: first.GetEpoch()}
}

// withoutChat is sent without the conversation, nor what streams of it.
func withoutChat(sent *protocol.HostSubscribed) *protocol.HostSubscribed {
	out := &protocol.HostSubscribed{Epoch: sent.GetEpoch()}
	if sent.GetState() != nil {
		out.State = shallow(sent.GetState())
		out.State.Chat, out.State.Live = nil, nil
	}
	for _, ev := range sent.GetReplay() {
		if !ofChat(ev) {
			out.Replay = append(out.Replay, ev)
		}
	}
	return out
}

// ofChat reports whether ev is of the conversation or what streams of it.
func ofChat(ev *protocol.HostEvent) bool { return ev.GetChat() != nil || ev.GetLive() != nil }

// handleSessionAction takes a front-end's action on a session's host. What
// the host refuses is said so (protocol.CodeNotTaken), for the front-end to
// tell it from a failure on the way, after which it sends the action again.
func (d *Daemon) handleSessionAction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if isLocalOnlyAHP(ctx) {
		if req, err := protocol.Body[*protocol.SessionAction](env); err == nil && !d.local(req.GetNodeId()) {
			return &protocol.CodedError{Code: protocol.CodeNotTaken, Message: fmt.Sprintf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())}
		}
	}
	if req, err := protocol.Body[*protocol.SessionAction](env); err == nil {
		markExternalAnswer(ctx, req.GetAnswerApproval())
		if req.GetSendPrompt().GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED &&
			!d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
			if err := d.denyPeerRequest(ctx, req); err != nil {
				return err
			}
			if node, nerr := d.node(req.GetNodeId()); nerr == nil && node != nil && node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionQueueSteer {
				name := node.GetName()
				if name == "" {
					name = node.GetId()
				}
				return &protocol.CodedError{
					Code: protocol.CodeUnsupported,
					Message: fmt.Sprintf("node %s runs protocol revision %d (need >= %d for queue/steer submit mode); upgrade and restart makod on that node",
						name, node.GetRevision(), protocol.RevisionQueueSteer),
				}
			}
		}
	}
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionActionResult, func(r *protocol.SessionAction) (*protocol.SessionActionResult, error) {
		res, err := d.sessionAction(ctx, r, fromPeer)
		if err != nil {
			if coded, ok := errors.AsType[*protocol.CodedError](err); ok {
				return nil, coded
			}
			if errors.Is(err, errDeliveryTransient) {
				return nil, err
			}
			return nil, &protocol.CodedError{Code: protocol.CodeNotTaken, Message: err.Error()}
		}
		return res, nil
	})
}

func (d *Daemon) sessionAction(ctx context.Context, r *protocol.SessionAction, fromPeer bool) (*protocol.SessionActionResult, error) {
	s, ok := d.sessions.get(r.GetSessionId())
	if !ok {
		return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
	}
	if isLocalOnlyAHP(ctx) && !d.local(s.Info().GetNodeId()) {
		return nil, fmt.Errorf("ahp scope is local; remote node %q is not allowed", s.Info().GetNodeId())
	}
	h, let, err := d.host(ctx, s)
	if err != nil {
		return nil, err
	}
	defer let()
	return h.act(ctx, r, fromPeer, peerOf(ctx))
}

package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	openEventSeenTTL    = 2 * time.Minute
	maxSeenOpenEvents   = 512
	openPeerReadyWait   = 3 * time.Second
	openPushForwardWait = 3 * time.Second
)

type openTargetSub struct {
	id        uint64
	sessionID string
	fromPeer  bool
	ch        chan *protocol.OpenTargetEvent
	seen      map[string]time.Time
}

type peerOpenWatchKey struct {
	nodeID    string
	sessionID string
}

type peerOpenWatch struct {
	cancel context.CancelFunc
	ready  chan struct{}
}

type openTargetHub struct {
	mu        sync.Mutex
	closed    bool
	nextID    uint64
	subs      map[uint64]*openTargetSub
	seenRelay map[string]time.Time

	bridgeMu     sync.Mutex
	bridgeClosed bool
	bridgeCancel context.CancelFunc
	peers        map[peerOpenWatchKey]*peerOpenWatch
	wg           sync.WaitGroup
}

func newOpenEventID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func pruneSeenMap(m map[string]time.Time, now time.Time) {
	if len(m) == 0 {
		return
	}
	for k, at := range m {
		if now.Sub(at) > openEventSeenTTL {
			delete(m, k)
		}
	}
	if len(m) > maxSeenOpenEvents {
		clear(m)
	}
}

func (h *openTargetHub) subscribe(sessionID string, fromPeer bool) *openTargetSub {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[uint64]*openTargetSub{}
	}
	h.nextID++
	sub := &openTargetSub{
		id:        h.nextID,
		sessionID: sessionID,
		fromPeer:  fromPeer,
		ch:        make(chan *protocol.OpenTargetEvent, 32),
		seen:      map[string]time.Time{},
	}
	if !h.closed {
		h.subs[sub.id] = sub
	}
	return sub
}

func (h *openTargetHub) unsubscribe(id uint64) {
	h.mu.Lock()
	delete(h.subs, id)
	h.mu.Unlock()
}

// wantedLocalFilters returns the set of session filters needed by active local
// (!fromPeer) subscribers. A single "" entry indicates at least one wildcard
// local subscriber is active.
func (h *openTargetHub) wantedLocalFilters() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.subs) == 0 {
		return nil
	}
	var filters []string
	seen := map[string]bool{}
	for _, sub := range h.subs {
		if sub.fromPeer {
			continue
		}
		if sub.sessionID == "" {
			return []string{""}
		}
		if !seen[sub.sessionID] {
			seen[sub.sessionID] = true
			filters = append(filters, sub.sessionID)
		}
	}
	return filters
}

// markRelayed records eventID as handled on this daemon, returning false if it
// was already seen within openEventSeenTTL.
func (h *openTargetHub) markRelayed(eventID string) bool {
	if eventID == "" {
		return true
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seenRelay == nil {
		h.seenRelay = map[string]time.Time{}
	}
	pruneSeenMap(h.seenRelay, now)
	if _, exists := h.seenRelay[eventID]; exists {
		return false
	}
	h.seenRelay[eventID] = now
	return true
}

// publish delivers ev to matching subscribers (restricting to local !fromPeer
// subscribers when localOnly is true) and returns how many subscribers
// accepted or had already accepted this event.
func (h *openTargetHub) publish(ev *protocol.OpenTargetEvent, localOnly bool) int {
	if ev == nil {
		return 0
	}
	now := time.Now()
	eventID := ev.GetEventId()
	sid := ev.GetSessionId()

	h.mu.Lock()
	defer h.mu.Unlock()
	matched := 0
	for _, sub := range h.subs {
		if localOnly && sub.fromPeer {
			continue
		}
		if sub.sessionID != "" && sub.sessionID != sid {
			continue
		}
		pruneSeenMap(sub.seen, now)
		if eventID != "" {
			if _, dup := sub.seen[eventID]; dup {
				matched++
				continue
			}
			sub.seen[eventID] = now
		}
		select {
		case sub.ch <- proto.CloneOf(ev):
			matched++
		default:
			// Drop oldest queued event on a slow subscriber to make room.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- proto.CloneOf(ev):
				matched++
			default:
			}
		}
	}
	return matched
}

func (h *openTargetHub) closeAndWait() {
	h.mu.Lock()
	h.closed = true
	clear(h.subs)
	h.mu.Unlock()

	h.bridgeMu.Lock()
	h.bridgeClosed = true
	if h.bridgeCancel != nil {
		h.bridgeCancel()
		h.bridgeCancel = nil
	}
	for k, w := range h.peers {
		w.cancel()
		delete(h.peers, k)
	}
	h.bridgeMu.Unlock()

	h.wg.Wait()
}

func (d *Daemon) reachableOpenWatchTargets() []string {
	seen := map[string]bool{}
	var out []string
	for id := range d.routing() {
		if id != "" && !d.local(id) && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if d.ssh != nil {
		for _, n := range d.ssh.nodes() {
			id := n.GetId()
			if id != "" && d.ssh.isDaemonTunnel(id) && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

func (d *Daemon) reconcilePeerOpenWatches(waitCtx context.Context, waitReady bool) {
	baseCtx := d.ctx
	if baseCtx == nil || baseCtx.Err() != nil {
		return
	}
	filters := d.openTargets.wantedLocalFilters()

	d.openTargets.bridgeMu.Lock()
	if d.openTargets.bridgeClosed || len(filters) == 0 {
		if d.openTargets.bridgeCancel != nil {
			d.openTargets.bridgeCancel()
			d.openTargets.bridgeCancel = nil
		}
		for k, w := range d.openTargets.peers {
			w.cancel()
			delete(d.openTargets.peers, k)
		}
		d.openTargets.bridgeMu.Unlock()
		return
	}

	if d.openTargets.bridgeCancel == nil {
		bctx, bcancel := context.WithCancel(baseCtx)
		d.openTargets.bridgeCancel = bcancel
		d.openTargets.wg.Add(1)
		go d.runPeerOpenWatchReconciler(bctx)
	}

	if d.openTargets.peers == nil {
		d.openTargets.peers = map[peerOpenWatchKey]*peerOpenWatch{}
	}
	targets := d.reachableOpenWatchTargets()
	want := make(map[peerOpenWatchKey]bool, len(targets)*len(filters))
	for _, nodeID := range targets {
		for _, sid := range filters {
			want[peerOpenWatchKey{nodeID: nodeID, sessionID: sid}] = true
		}
	}
	for k, w := range d.openTargets.peers {
		if !want[k] {
			w.cancel()
			delete(d.openTargets.peers, k)
		}
	}
	var readyChans []<-chan struct{}
	for k := range want {
		w, exists := d.openTargets.peers[k]
		if !exists {
			wctx, wcancel := context.WithCancel(baseCtx)
			ready := make(chan struct{})
			w = &peerOpenWatch{cancel: wcancel, ready: ready}
			d.openTargets.peers[k] = w
			d.openTargets.wg.Add(1)
			go d.runPeerOpenWatchWorker(wctx, k, ready)
		}
		if waitReady {
			readyChans = append(readyChans, w.ready)
		}
	}
	d.openTargets.bridgeMu.Unlock()

	if !waitReady || len(readyChans) == 0 {
		return
	}
	if waitCtx == nil {
		waitCtx = baseCtx
	}
	wctx, cancel := context.WithTimeout(waitCtx, openPeerReadyWait)
	defer cancel()
	for _, ch := range readyChans {
		select {
		case <-ch:
		case <-wctx.Done():
			return
		}
	}
}

func (d *Daemon) runPeerOpenWatchReconciler(ctx context.Context) {
	defer d.openTargets.wg.Done()
	feed, stop := d.changes.watch()
	defer stop()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ch := <-feed:
			if ch.GetNodes() {
				d.reconcilePeerOpenWatches(ctx, false)
			}
		case <-tick.C:
			d.reconcilePeerOpenWatches(ctx, false)
		}
	}
}

func (d *Daemon) runPeerOpenWatchWorker(ctx context.Context, key peerOpenWatchKey, ready chan struct{}) {
	defer d.openTargets.wg.Done()
	var readyOnce sync.Once
	markReady := func() { readyOnce.Do(func() { close(ready) }) }
	defer markReady()

	for ctx.Err() == nil {
		wait := time.Second
		err := d.watchSinglePeerOpenTargets(ctx, key, markReady)
		if ctx.Err() != nil {
			return
		}
		if protocol.HasCode(err, protocol.CodeUnsupported) {
			wait = 30 * time.Second
		}
		markReady()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (d *Daemon) watchSinglePeerOpenTargets(ctx context.Context, key peerOpenWatchKey, markReady func()) error {
	node, err := d.node(key.nodeID)
	if err != nil {
		return err
	}
	openCtx, openCancel := context.WithTimeout(ctx, 10*time.Second)
	peer, err := d.peerStream(openCtx, node)
	openCancel()
	if err != nil {
		return err
	}
	defer peer.Hangup()
	stop := context.AfterFunc(ctx, func() { _ = peer.Hangup() })
	defer stop()

	isTunnel := d.ssh != nil && d.ssh.isDaemonTunnel(key.nodeID)
	wireNodeID := key.nodeID
	if isTunnel {
		wireNodeID = ""
	}
	req := &protocol.WatchOpenTargets{
		NodeId:    wireNodeID,
		SessionId: key.sessionID,
		LocalOnly: true,
	}
	if err := peer.Send(protocol.TypeWatchOpenTargets, "", req); err != nil {
		return err
	}
	for {
		env, err := peer.Recv()
		if err != nil {
			return err
		}
		ev, err := transport.Reply[*protocol.OpenTargetEvent](env)
		if err != nil {
			return err
		}
		if ev.GetReady() {
			markReady()
			continue
		}
		// The watch asked for that daemon's own events only, so it is
		// their origin whatever they say.
		cp := proto.CloneOf(ev)
		cp.OriginNodeId = key.nodeID
		if isTunnel && cp.GetOriginNodeName() == "" {
			cp.OriginNodeName = node.GetName()
		}
		d.openTargets.markRelayed(cp.GetEventId())
		d.openTargets.publish(cp, true)
	}
}

func (d *Daemon) handleOpenTarget(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, err := protocol.Body[*protocol.OpenTarget](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) && req.GetHops() == 0 {
		reqCtx, stop := requestContext(ctx, stream, env)
		defer stop()
		reply, err := forward[*protocol.OpenTargetResult](reqCtx, d, protocol.TypeOpenTarget, req)
		stop()
		if err != nil {
			return err
		}
		return stream.Send(protocol.TypeOpenTargetResult, env.GetId(), reply)
	}

	kind := strings.ToLower(strings.TrimSpace(req.GetKind()))
	switch kind {
	case protocol.OpenKindURL, protocol.OpenKindFile:
	default:
		return fmt.Errorf("unsupported open target kind %q (want %q or %q)", req.GetKind(), protocol.OpenKindURL, protocol.OpenKindFile)
	}
	target := strings.TrimSpace(req.GetTarget())
	if target == "" {
		return errors.New("open target is empty")
	}

	eventID := strings.TrimSpace(req.GetEventId())
	if eventID == "" {
		eventID = newOpenEventID()
	}
	originNodeID := cmp.Or(strings.TrimSpace(req.GetOriginNodeId()), d.config().NodeID)
	if isFromPeer(ctx) && originNodeID == d.config().NodeID {
		return errors.New("open target: a peer cannot name this node as the origin")
	}
	originNodeName := cmp.Or(strings.TrimSpace(req.GetOriginNodeName()), d.config().Name)

	if !d.openTargets.markRelayed(eventID) {
		return stream.Send(protocol.TypeOpenTargetResult, env.GetId(), &protocol.OpenTargetResult{
			Delivered:   false,
			Subscribers: 0,
			EventId:     eventID,
		})
	}

	ev := &protocol.OpenTargetEvent{
		EventId:        eventID,
		SessionId:      strings.TrimSpace(req.GetSessionId()),
		OriginNodeId:   originNodeID,
		OriginNodeName: originNodeName,
		Kind:           kind,
		Target:         target,
		NoTunnel:       req.GetNoTunnel(),
	}

	localOnlySSH := !d.peerVisibleNode(originNodeID) || (ev.GetSessionId() != "" && d.isLocalSSHSession(ev.GetSessionId()))
	peerPush := fromPeer || req.GetHops() > 0 || localOnlySSH
	total := d.openTargets.publish(ev, peerPush)

	// Push fallback when no local or pull-stream subscriber matched yet (for
	// example, reverse one-way trust where a watching peer lets this node in).
	// Never push local-only SSH events to mesh peers.
	if total == 0 && !localOnlySSH && req.GetHops() < maxHops {
		nextHops := req.GetHops() + 1
		for peerNodeID := range d.routing() {
			if peerNodeID == "" || d.local(peerNodeID) || peerNodeID == originNodeID {
				continue
			}
			fctx, cancel := context.WithTimeout(ctx, openPushForwardWait)
			res, ferr := forward[*protocol.OpenTargetResult](fctx, d, protocol.TypeOpenTarget, &protocol.OpenTarget{
				NodeId:         peerNodeID,
				SessionId:      ev.GetSessionId(),
				OriginNodeId:   originNodeID,
				OriginNodeName: originNodeName,
				Kind:           kind,
				Target:         target,
				NoTunnel:       ev.GetNoTunnel(),
				EventId:        eventID,
				Hops:           nextHops,
			})
			cancel()
			if ferr == nil && res != nil && res.GetDelivered() {
				total += max(int(res.GetSubscribers()), 1)
			}
		}
	}

	return stream.Send(protocol.TypeOpenTargetResult, env.GetId(), &protocol.OpenTargetResult{
		Delivered:   total > 0,
		Subscribers: int32(total),
		EventId:     eventID,
	})
}

func (d *Daemon) handleWatchOpenTargets(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) (err error) {
	req, err := protocol.Body[*protocol.WatchOpenTargets](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) {
		if isLocalOnlyAHP(ctx) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
		return d.relayWatchOpenTargets(ctx, req, stream, env.GetId())
	}

	isPeerSub := fromPeer || req.GetLocalOnly()
	sub := d.openTargets.subscribe(strings.TrimSpace(req.GetSessionId()), isPeerSub)
	defer func() {
		d.openTargets.unsubscribe(sub.id)
		if !isPeerSub {
			d.reconcilePeerOpenWatches(d.ctx, false)
		}
	}()

	if !isPeerSub {
		d.reconcilePeerOpenWatches(ctx, true)
	}

	if err := stream.Send(protocol.TypeOpenTargetEvent, env.GetId(), &protocol.OpenTargetEvent{Ready: true}); err != nil {
		return err
	}
	h := watchStreamHangup(stream, nil)
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()
	for {
		select {
		case ev := <-sub.ch:
			if err := stream.Send(protocol.TypeOpenTargetEvent, env.GetId(), ev); err != nil {
				return err
			}
		case err := <-h.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// remoteOpenOrigin is the origin of an open event that came from the node
// from. A front-end opens what originates on its own machine as it is, without
// fetching or checking it, so another node is never believed when it names
// this one.
func (d *Daemon) remoteOpenOrigin(claimed, from string) string {
	claimed = strings.TrimSpace(claimed)
	if claimed == "" || claimed == d.config().NodeID {
		return from
	}
	return claimed
}

func (d *Daemon) relayWatchOpenTargets(ctx context.Context, req *protocol.WatchOpenTargets, clientStream *transport.Stream, reqID string) (err error) {
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	node, err := d.node(req.GetNodeId())
	if err != nil {
		return err
	}
	openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
	peer, err := d.peerStream(openCtx, node)
	openCancel()
	if err != nil {
		return err
	}
	defer peer.Hangup()

	isTunnel := d.ssh != nil && d.ssh.isDaemonTunnel(node.GetId())
	wireReq := proto.CloneOf(req)
	if isTunnel {
		wireReq.NodeId = ""
	}
	if err := peer.Send(protocol.TypeWatchOpenTargets, reqID, wireReq); err != nil {
		return err
	}

	h := watchStreamHangup(clientStream, func() { _ = peer.Hangup() })
	defer func() {
		err = h.finish(ctx, reqID, err)
	}()
	stop := context.AfterFunc(ctx, func() { _ = peer.Hangup() })
	defer stop()

	for {
		env, rerr := peer.Recv()
		if rerr != nil {
			select {
			case cerr := <-h.gone:
				return cerr
			default:
			}
			return rerr
		}
		ev, rerr := transport.Reply[*protocol.OpenTargetEvent](env)
		if rerr != nil {
			return rerr
		}
		if !ev.GetReady() {
			if isTunnel {
				ev = proto.CloneOf(ev)
				ev.OriginNodeId = node.GetId()
				if ev.GetOriginNodeName() == "" {
					ev.OriginNodeName = node.GetName()
				}
			} else if origin := d.remoteOpenOrigin(ev.GetOriginNodeId(), node.GetId()); origin != ev.GetOriginNodeId() {
				ev = proto.CloneOf(ev)
				ev.OriginNodeId = origin
			}
		}
		if serr := clientStream.Send(protocol.TypeOpenTargetEvent, reqID, ev); serr != nil {
			return serr
		}
	}
}

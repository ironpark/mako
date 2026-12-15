package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	openEventSeenTTL    = 2 * time.Minute
	maxSeenOpenEvents   = 512
	openPeerReadyWait   = 3 * time.Second
	openPushForwardWait = 2 * time.Second
)

type openTargetSub struct {
	id        uint64
	sessionID string
	fromPeer  bool // stream came from a remote IVNP peer
	localOnly bool // watch only this daemon's own events (do not open peer pull bridges or deliver remote origins)
	ahpLocal  bool // local-only AHP subscriber (never receives remote or SSH host origins)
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

func (h *openTargetHub) subscribe(sessionID string, fromPeer, localOnly, ahpLocal bool) *openTargetSub {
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
		localOnly: localOnly,
		ahpLocal:  ahpLocal,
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
// (!fromPeer && !localOnly) subscribers. A single "" entry indicates at least
// one wildcard local subscriber wants cross-node open events.
func (h *openTargetHub) wantedLocalFilters() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.subs) == 0 {
		return nil
	}
	var filters []string
	seen := map[string]bool{}
	for _, sub := range h.subs {
		if sub.fromPeer || sub.localOnly {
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
	slices.Sort(filters)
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

func openSubPriority(sub *openTargetSub, sid string) int {
	sessionMatch := sid != "" && sub.sessionID == sid
	switch {
	case !sub.fromPeer && sessionMatch:
		return 4
	case sub.fromPeer && sessionMatch:
		return 3
	case !sub.fromPeer && sub.sessionID == "":
		return 2
	case sub.fromPeer && sub.sessionID == "":
		return 1
	default:
		return 0
	}
}

// publish routes ev to a single highest-priority matching subscriber (preferring
// session-specific watchers over wildcard watchers, local front-ends over remote
// pull-watchers, and the most recently subscribed active consumer within a tier)
// so running mako-gui alongside mako attach / mako open --listen never opens
// duplicate tabs or collides on OAuth loopback ports.
func (h *openTargetHub) publish(ev *protocol.OpenTargetEvent, isLocalOrigin, peerVisibleOrigin, excludePeers bool) int {
	if ev == nil {
		return 0
	}
	now := time.Now()
	eventID := ev.GetEventId()
	sid := ev.GetSessionId()

	h.mu.Lock()
	defer h.mu.Unlock()

	var (
		best     *openTargetSub
		bestPrio int
	)
	for _, sub := range h.subs {
		if excludePeers && sub.fromPeer {
			continue
		}
		if sub.localOnly && !isLocalOrigin {
			continue
		}
		if sub.ahpLocal && (!isLocalOrigin || !peerVisibleOrigin) {
			continue
		}
		if sub.sessionID != "" && sub.sessionID != sid {
			continue
		}
		pruneSeenMap(sub.seen, now)
		if eventID != "" {
			if _, dup := sub.seen[eventID]; dup {
				return 1
			}
		}
		prio := openSubPriority(sub, sid)
		if best == nil || prio > bestPrio || (prio == bestPrio && sub.id > best.id) {
			best = sub
			bestPrio = prio
		}
	}
	if best == nil {
		return 0
	}
	if eventID != "" {
		best.seen[eventID] = now
	}
	clone := proto.CloneOf(ev)
	select {
	case best.ch <- clone:
		return 1
	default:
		// Drop oldest queued event on a slow subscriber to make room.
		select {
		case <-best.ch:
		default:
		}
		select {
		case best.ch <- clone:
			return 1
		default:
			return 0
		}
	}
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

func (d *Daemon) publishOpenEvent(ev *protocol.OpenTargetEvent, excludePeers bool) int {
	if ev == nil {
		return 0
	}
	origin := strings.TrimSpace(ev.GetOriginNodeId())
	isLocalOrigin := origin == "" || d.local(origin) || (d.ssh != nil && d.ssh.isDirect(origin))
	peerVisible := d.peerVisibleNode(origin) && (ev.GetSessionId() == "" || !d.isLocalSSHSession(ev.GetSessionId()))
	return d.openTargets.publish(ev, isLocalOrigin, peerVisible, excludePeers || !peerVisible)
}

func (d *Daemon) reachableOpenWatchTargets() []string {
	seen := map[string]bool{}
	var out []string
	canWatchNode := func(id string) bool {
		n, err := d.node(id)
		if err != nil {
			return false
		}
		// Allow rev == 0 before initial NodeState arrives; watchSinglePeerOpenTargets
		// verifies Welcome.Node.Revision before sending WatchOpenTargets.
		return n.GetRevision() == 0 || n.GetRevision() >= protocol.RevisionOpenAndAtomicCopy
	}
	for id := range d.routing() {
		if id != "" && !d.local(id) && !seen[id] && canWatchNode(id) {
			seen[id] = true
			out = append(out, id)
		}
	}
	if d.ssh != nil {
		for _, n := range d.ssh.nodes() {
			id := n.GetId()
			if id != "" && d.ssh.isDaemonTunnel(id) && !seen[id] && (n.GetRevision() == 0 || n.GetRevision() >= protocol.RevisionOpenAndAtomicCopy) {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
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

func isOpenWatchUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	if protocol.HasCode(err, protocol.CodeUnsupported) {
		return true
	}
	// Pre-Revision 85 daemons reject unknown peer message types at the allowlist
	// gate before dispatch's default CodeUnsupported branch.
	return strings.Contains(err.Error(), "only allowed on the local daemon socket")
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
		if isOpenWatchUnsupportedErr(err) {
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
	if node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionOpenAndAtomicCopy {
		return &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "remote open targets require an updated daemon on the target node",
		}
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
	if isTunnel || d.routing()[key.nodeID].via == "" {
		wNode, werr := peer.Welcomed()
		if werr != nil {
			return werr
		}
		if wNode != nil && wNode.GetRevision() < protocol.RevisionOpenAndAtomicCopy {
			return &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "remote open targets require an updated daemon on the target node",
			}
		}
	}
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
		// The watch asked for that daemon's own events only, so key.nodeID is
		// unconditionally their origin whatever the remote frame claims.
		cp := proto.CloneOf(ev)
		cp.OriginNodeId = key.nodeID
		if cp.GetOriginNodeName() == "" {
			cp.OriginNodeName = node.GetName()
		}
		d.openTargets.markRelayed(cp.GetEventId())
		d.publishOpenEvent(cp, true)
	}
}

// validatePeerOpenOrigin verifies that a peer-originated OpenTarget carries an
// authentic, non-local, peer-visible OriginNodeId bound to the authenticated
// IVNP peer stream (or a verified multi-hop route through that peer).
func (d *Daemon) validatePeerOpenOrigin(ctx context.Context, rawOrigin string, hops uint32) (string, error) {
	origin := strings.TrimSpace(rawOrigin)
	if origin == "" {
		return "", errors.New("open target: peer request missing origin node")
	}
	if d.local(origin) {
		return "", errors.New("open target: a peer cannot name this node as the origin")
	}
	if !d.peerVisibleNode(origin) {
		return "", errPeerSSHHostDenied
	}
	senderNodeID := d.nodeOfPeer(peerOf(ctx))
	if senderNodeID == "" {
		return "", errors.New("open target: unauthenticated peer origin")
	}
	if origin == senderNodeID {
		return origin, nil
	}
	// Direct (0-hop) peer pushes must always originate from the authenticated sender itself.
	if hops == 0 {
		return "", fmt.Errorf("open target: peer %s cannot claim origin %s", senderNodeID, origin)
	}
	// Never allow a peer to spoof a node that this daemon reaches directly or via another peer.
	if r, ok := d.routing()[origin]; ok {
		if r.via != senderNodeID {
			return "", fmt.Errorf("open target: peer %s is not the route for origin %s", senderNodeID, origin)
		}
		return origin, nil
	}
	if _, directKnown := d.peers.get(origin); directKnown {
		return "", fmt.Errorf("open target: peer %s cannot claim known peer %s", senderNodeID, origin)
	}
	return origin, nil
}

func (d *Daemon) resolveOriginNodeName(originNodeID, fallback string) string {
	if trimmed := strings.TrimSpace(fallback); trimmed != "" {
		return trimmed
	}
	if originNodeID == "" || d.local(originNodeID) {
		return d.config().Name
	}
	if n, err := d.node(originNodeID); err == nil && n.GetName() != "" {
		return n.GetName()
	}
	return ""
}

func (d *Daemon) deliverOpenTarget(ctx context.Context, ev *protocol.OpenTargetEvent, fromPeer bool, hops uint32, allowPeerPush bool) int {
	originNodeID := ev.GetOriginNodeId()
	localOnlySSH := !d.peerVisibleNode(originNodeID) || (ev.GetSessionId() != "" && d.isLocalSSHSession(ev.GetSessionId()))
	excludePeers := fromPeer || hops > 0 || localOnlySSH || !allowPeerPush
	total := d.publishOpenEvent(ev, excludePeers)

	// Push fallback when no local or pull-stream subscriber matched yet (for
	// example, reverse one-way trust where a watching peer lets this node in).
	// Route to at most ONE accepting peer (preferring fewest hops) within a
	// single shared timeout budget so $BROWSER callers never block N*timeout
	// or pop up targets on every device simultaneously.
	if total == 0 && allowPeerPush && !localOnlySSH && hops < maxHops {
		type pushCandidate struct {
			nodeID string
			hops   uint32
		}
		var cands []pushCandidate
		for peerNodeID, r := range d.routing() {
			if peerNodeID == "" || d.local(peerNodeID) || peerNodeID == originNodeID {
				continue
			}
			if n, err := d.node(peerNodeID); err != nil || (n.GetRevision() > 0 && n.GetRevision() < protocol.RevisionOpenAndAtomicCopy) {
				continue
			}
			cands = append(cands, pushCandidate{nodeID: peerNodeID, hops: r.hops})
		}
		slices.SortFunc(cands, func(a, b pushCandidate) int {
			return cmp.Or(cmp.Compare(a.hops, b.hops), strings.Compare(a.nodeID, b.nodeID))
		})
		if len(cands) > 0 {
			pushCtx, cancel := context.WithTimeout(ctx, openPushForwardWait)
			defer cancel()
			nextHops := hops + 1
			for _, cand := range cands {
				if pushCtx.Err() != nil {
					break
				}
				res, ferr := forward[*protocol.OpenTargetResult](pushCtx, d, protocol.TypeOpenTarget, &protocol.OpenTarget{
					NodeId:         cand.nodeID,
					SessionId:      ev.GetSessionId(),
					OriginNodeId:   originNodeID,
					OriginNodeName: ev.GetOriginNodeName(),
					Kind:           ev.GetKind(),
					Target:         ev.GetTarget(),
					NoTunnel:       ev.GetNoTunnel(),
					EventId:        ev.GetEventId(),
					Hops:           nextHops,
				})
				if ferr == nil && res != nil && res.GetDelivered() {
					total = max(int(res.GetSubscribers()), 1)
					break
				}
			}
		}
	}
	return total
}

func (d *Daemon) handleOpenTarget(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, err := protocol.Body[*protocol.OpenTarget](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	ahpLocal := isLocalOnlyAHP(ctx)
	if ahpLocal {
		if !d.local(req.GetNodeId()) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
		if orig := strings.TrimSpace(req.GetOriginNodeId()); orig != "" && (!d.local(orig) || !d.peerVisibleNode(orig)) {
			return fmt.Errorf("ahp scope is local; remote origin %q is not allowed", orig)
		}
	}

	peerCall := fromPeer || isFromPeer(ctx)
	if !d.local(req.GetNodeId()) {
		if hopsOf(ctx) >= maxHops || req.GetHops() >= maxHops {
			return fmt.Errorf("request exceeded maximum mesh hops (%d)", maxHops)
		}
		fwdReq := proto.CloneOf(req)
		if peerCall {
			origin, oerr := d.validatePeerOpenOrigin(ctx, req.GetOriginNodeId(), req.GetHops())
			if oerr != nil {
				return oerr
			}
			fwdReq.OriginNodeId = origin
			if fwdReq.Hops == 0 && hopsOf(ctx) > 0 {
				fwdReq.Hops = hopsOf(ctx)
			}
		} else if strings.TrimSpace(fwdReq.GetOriginNodeId()) == "" {
			fwdReq.OriginNodeId = d.config().NodeID
			if strings.TrimSpace(fwdReq.GetOriginNodeName()) == "" {
				fwdReq.OriginNodeName = d.config().Name
			}
		}
		reqCtx, stop := requestContext(ctx, stream, env)
		defer stop()
		reply, err := forward[*protocol.OpenTargetResult](reqCtx, d, protocol.TypeOpenTarget, fwdReq)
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

	var originNodeID string
	if peerCall {
		originNodeID, err = d.validatePeerOpenOrigin(ctx, req.GetOriginNodeId(), req.GetHops())
		if err != nil {
			return err
		}
	} else {
		originNodeID = cmp.Or(strings.TrimSpace(req.GetOriginNodeId()), d.config().NodeID)
	}
	originNodeName := d.resolveOriginNodeName(originNodeID, req.GetOriginNodeName())

	eventID := strings.TrimSpace(req.GetEventId())
	if eventID == "" {
		eventID = newOpenEventID()
	}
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

	total := d.deliverOpenTarget(ctx, ev, peerCall, req.GetHops(), !ahpLocal)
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
	ahpLocal := isLocalOnlyAHP(ctx)
	if ahpLocal && !d.local(req.GetNodeId()) {
		return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
	}
	if !d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) {
		return d.relayWatchOpenTargets(ctx, req, stream, env.GetId())
	}

	peerCall := fromPeer || isFromPeer(ctx)
	localOnly := peerCall || req.GetLocalOnly() || ahpLocal
	sub := d.openTargets.subscribe(strings.TrimSpace(req.GetSessionId()), peerCall, localOnly, ahpLocal)
	defer func() {
		d.openTargets.unsubscribe(sub.id)
		if !peerCall && !localOnly {
			d.reconcilePeerOpenWatches(d.ctx, false)
		}
	}()

	if !peerCall && !localOnly {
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
// this one or a local-only SSH host.
func (d *Daemon) remoteOpenOrigin(claimed, from string) string {
	claimed = strings.TrimSpace(claimed)
	if claimed == "" || d.local(claimed) || !d.peerVisibleNode(claimed) {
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
	if node.GetRevision() < protocol.RevisionOpenAndAtomicCopy {
		return &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "remote open targets require an updated daemon on the target node",
		}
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
			if isTunnel || req.GetLocalOnly() {
				ev = proto.CloneOf(ev)
				ev.OriginNodeId = node.GetId()
				if ev.GetOriginNodeName() == "" {
					ev.OriginNodeName = node.GetName()
				}
			} else {
				origin := d.remoteOpenOrigin(ev.GetOriginNodeId(), node.GetId())
				if origin != node.GetId() {
					if r, ok := d.routing()[origin]; ok && r.via != node.GetId() {
						origin = node.GetId()
					} else if _, direct := d.peers.get(origin); direct {
						origin = node.GetId()
					}
				}
				if origin != ev.GetOriginNodeId() {
					ev = proto.CloneOf(ev)
					ev.OriginNodeId = origin
				}
			}
		}
		if serr := clientStream.Send(protocol.TypeOpenTargetEvent, reqID, ev); serr != nil {
			return serr
		}
	}
}

func (d *Daemon) serveHookOpen(ctx context.Context, conn net.Conn, s *session.Session, raw json.RawMessage) {
	writeReply := func(reply hookReply) {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(conn).Encode(reply)
	}
	var in agentcli.AgentOpenInput
	if err := json.Unmarshal(raw, &in); err != nil {
		writeReply(hookReply{Decision: protocol.DecisionDeny, Message: "invalid open request"})
		return
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	switch kind {
	case protocol.OpenKindURL, protocol.OpenKindFile:
	default:
		writeReply(hookReply{Decision: protocol.DecisionDeny, Message: fmt.Sprintf("unsupported open kind %q", in.Kind)})
		return
	}
	target := strings.TrimSpace(in.Target)
	if target == "" {
		writeReply(hookReply{Decision: protocol.DecisionDeny, Message: "empty open target"})
		return
	}
	boxed := d.sandboxed(s.ID())
	if boxed && kind == protocol.OpenKindFile {
		cleanTarget := filepath.Clean(target)
		if real, err := filepath.EvalSymlinks(cleanTarget); err == nil {
			cleanTarget = real
		}
		proj := strings.TrimSpace(s.Info().GetProject())
		var roots []string
		if proj != "" {
			roots = append(roots, proj)
			roots = append(roots, d.projectDirs(proj)...)
		}
		if wt := strings.TrimSpace(s.Info().GetWorktree().GetPath()); wt != "" {
			roots = append(roots, wt)
		}
		allowed := false
		for _, root := range roots {
			r := filepath.Clean(root)
			if realRoot, err := filepath.EvalSymlinks(r); err == nil {
				r = realRoot
			}
			if pathscope.Within(cleanTarget, r) {
				allowed = true
				break
			}
		}
		if !allowed {
			writeReply(hookReply{Decision: protocol.DecisionDeny, Message: "a sandboxed session cannot open files outside its workspace"})
			return
		}
	}

	ev := &protocol.OpenTargetEvent{
		EventId:        newOpenEventID(),
		SessionId:      s.ID(),
		OriginNodeId:   d.config().NodeID,
		OriginNodeName: d.config().Name,
		Kind:           kind,
		Target:         target,
		NoTunnel:       in.NoTunnel,
	}
	d.openTargets.markRelayed(ev.GetEventId())
	total := d.deliverOpenTarget(ctx, ev, false, 0, true)
	if total > 0 {
		writeReply(hookReply{Decision: protocol.DecisionAllow})
		return
	}
	if boxed {
		writeReply(hookReply{Decision: protocol.DecisionDeny, Message: "no connected Mako client is watching this sandboxed session"})
		return
	}
	writeReply(hookReply{})
}

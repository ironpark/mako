package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

var wsSimNodes = []sim.NodeID{"na", "nb", "nc", "nd"}

const (
	wsSimTickStep   = 100 * time.Millisecond
	wsSimMinorSkew  = -int64(5 * time.Second / time.Millisecond)
	wsSimDriftedID  = sim.NodeID("nc")
	wsSimUnanchorID = sim.NodeID("nb")
)

type wsGossipKind uint8

const (
	wsGossipFull wsGossipKind = iota
	wsGossipDelta
	wsGossipDiffDelta
)

type wsGossipMsg struct {
	Kind  wsGossipKind
	State *protocol.WorkspaceState
}

func cloneWsGossipMsg(m wsGossipMsg) wsGossipMsg {
	if m.State != nil {
		m.State = proto.CloneOf(m.State)
	}
	return m
}

type wsSimSendReq struct {
	kind  wsGossipKind
	state *protocol.WorkspaceState // nil means send current full state
}

type wsSimNode struct {
	id                sim.NodeID
	initiallyAnchored bool
	gossipInterval    time.Duration
	peers             []sim.NodeID
	cluster           *wsSimCluster

	mu sync.Mutex // Short lock only; never held across channel ops or sleeps.

	// Durable state (persisted across Crash/Restart):
	state     *protocol.WorkspaceState
	nodeClock *sim.NodeClock

	// Runtime state (reconstructed from durable state on Restart):
	clock *crdt.Clock

	// Incarnation lifecycle:
	ep      *sim.Endpoint[wsGossipMsg]
	inbox   chan sim.Envelope[wsGossipMsg]
	sendReq chan wsSimSendReq
	stop    chan struct{}
	done    chan struct{}
}

type wsSimCluster struct {
	net     *sim.Network[wsGossipMsg]
	clk     *sim.Clock
	nodes   map[sim.NodeID]*wsSimNode
	nodeIDs []sim.NodeID

	obsMu                  sync.Mutex
	safetyErr              string
	sawUnanchoredAnchored  bool
	sawDriftedHealed       bool
	sawDiffDeltaGossip     bool
	sawDeltaGossip         bool
	sawPartition           bool
	sawClockReDrifted      bool
	sawDuplicateDelivered  bool
	sawPeerMerge           bool
	sawQuarantinedDuringOp bool
}

func newWsSimCluster() *wsSimCluster {
	c := &wsSimCluster{
		nodes:   make(map[sim.NodeID]*wsSimNode, len(wsSimNodes)),
		nodeIDs: slices.Clone(wsSimNodes),
	}
	c.net = sim.New(sim.Config[wsGossipMsg]{
		Nodes: c.nodeIDs,
		Clone: cloneWsGossipMsg,
		Deliver: func(env sim.Envelope[wsGossipMsg]) {
			n := c.nodes[env.To]
			n.mu.Lock()
			inbox := n.inbox
			n.mu.Unlock()
			if inbox != nil {
				inbox <- env
			}
		},
		OnCrash: func(id sim.NodeID) {
			c.nodes[id].crash()
		},
		OnRestart: func(id sim.NodeID) {
			c.nodes[id].start()
		},
	})

	c.clk = sim.NewClock(sim.ClockConfig{
		Nodes: c.nodeIDs,
		InitialOffsets: map[sim.NodeID]time.Duration{
			wsSimDriftedID: time.Duration(homunAheadDrift) * time.Millisecond,
			"nd":           time.Duration(wsSimMinorSkew) * time.Millisecond,
		},
		InitialRates: map[sim.NodeID]float64{
			"na": 1.0,
			"nb": 1.0,
			"nc": 1.05,
			"nd": 0.95,
		},
	})

	// Staggered anti-entropy intervals avoid intra-node timer ties.
	intervals := []time.Duration{
		120 * time.Millisecond,
		137 * time.Millisecond,
		154 * time.Millisecond,
		171 * time.Millisecond,
	}
	for i, id := range c.nodeIDs {
		peers := make([]sim.NodeID, 0, len(c.nodeIDs)-1)
		for _, other := range c.nodeIDs {
			if other != id {
				peers = append(peers, other)
			}
		}
		initiallyAnchored := id != wsSimUnanchorID
		c.nodes[id] = &wsSimNode{
			id:                id,
			initiallyAnchored: initiallyAnchored,
			gossipInterval:    intervals[i],
			peers:             peers,
			cluster:           c,
			state:             &protocol.WorkspaceState{},
			nodeClock:         c.clk.Node(id),
		}
	}

	for _, id := range c.nodeIDs {
		c.nodes[id].start()
	}
	c.net.Settle()
	return c
}

func (c *wsSimCluster) close() {
	for _, id := range c.nodeIDs {
		c.nodes[id].crash()
	}
	if c.clk != nil {
		c.clk.Close()
	}
}

func (c *wsSimCluster) recordSafetyErr(msg string) {
	c.obsMu.Lock()
	if c.safetyErr == "" {
		c.safetyErr = msg
	}
	c.obsMu.Unlock()
}

func (n *wsSimNode) physNowLocked() int64 {
	return n.nodeClock.Now().UnixMilli()
}

func (n *wsSimNode) start() {
	n.mu.Lock()
	if n.stop != nil {
		n.mu.Unlock()
		return
	}
	// Reconstruct clock from persisted durable state on boot/restart.
	anchored := n.initiallyAnchored || Anchored(n.state, string(n.id))
	clk := crdt.NewClock(string(n.id), anchored)
	Observe(n.state, clk, n.physNowLocked())

	ep := n.cluster.net.Endpoint(n.id)
	inbox := make(chan sim.Envelope[wsGossipMsg], 128)
	sendReq := make(chan wsSimSendReq, 32)
	stop := make(chan struct{})
	done := make(chan struct{})
	n.clock = clk
	n.ep = ep
	n.inbox = inbox
	n.sendReq = sendReq
	n.stop = stop
	n.done = done
	n.mu.Unlock()

	go n.loop(ep, inbox, sendReq, stop, done)
}

func (n *wsSimNode) crash() {
	n.mu.Lock()
	stop := n.stop
	done := n.done
	n.stop = nil
	n.done = nil
	n.inbox = nil
	n.sendReq = nil
	n.ep = nil
	n.clock = nil
	n.mu.Unlock()

	if stop != nil {
		close(stop)
		<-done
	}
}

func (n *wsSimNode) enqueueSend(req wsSimSendReq) {
	n.mu.Lock()
	ch := n.sendReq
	n.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- req:
	default:
	}
}

func (n *wsSimNode) loop(
	ep *sim.Endpoint[wsGossipMsg],
	inbox chan sim.Envelope[wsGossipMsg],
	sendReq chan wsSimSendReq,
	stop chan struct{},
	done chan struct{},
) {
	defer close(done)
	ticker := time.NewTicker(n.gossipInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case env := <-inbox:
			n.handleGossip(env)
		case req := <-sendReq:
			n.sendToPeers(ep, req)
		case <-ticker.C:
			n.sendToPeers(ep, wsSimSendReq{kind: wsGossipFull})
		}
	}
}

func (n *wsSimNode) sendToPeers(ep *sim.Endpoint[wsGossipMsg], req wsSimSendReq) {
	var payload *protocol.WorkspaceState
	if req.state != nil {
		payload = proto.CloneOf(req.state)
	} else {
		n.mu.Lock()
		if Empty(n.state) {
			n.mu.Unlock()
			return
		}
		payload = proto.CloneOf(n.state)
		n.mu.Unlock()
	}
	msg := wsGossipMsg{Kind: req.kind, State: payload}
	for _, peer := range n.peers {
		ep.Send(peer, msg)
	}
}

func (n *wsSimNode) handleGossip(env sim.Envelope[wsGossipMsg]) {
	incoming := env.Payload.State
	if incoming == nil {
		return
	}
	snap := proto.CloneOf(incoming)

	n.mu.Lock()
	physNow := n.physNowLocked()
	wasAnchored := n.clock.Anchored()

	Merge(n.state, incoming, n.clock, physNow)

	// Invariant 1: Merge must never mutate the incoming message.
	if !proto.Equal(incoming, snap) {
		n.mu.Unlock()
		n.cluster.recordSafetyErr(fmt.Sprintf("node %s Merge mutated incoming gossip from %s", n.id, env.From))
		return
	}

	// Invariant 2: Merge must be idempotent on immediate re-application at the same physNow.
	if Merge(n.state, incoming, n.clock, physNow) {
		n.mu.Unlock()
		n.cluster.recordSafetyErr(fmt.Sprintf("node %s Merge was not idempotent on gossip from %s", n.id, env.From))
		return
	}

	// Anchor initially unanchored replica once peer stamps are merged (matches daemon behavior).
	newlyAnchored := false
	if !wasAnchored && Anchored(n.state, string(n.id)) {
		n.clock.Anchor()
		newlyAnchored = true
	}

	// Check whether any stamp in incoming was quarantined at physNow.
	var quarantined bool
	for h := range stamps(incoming) {
		if crdt.Quarantined(hlc(h), physNow) {
			quarantined = true
			break
		}
	}
	n.mu.Unlock()

	n.cluster.obsMu.Lock()
	n.cluster.sawPeerMerge = true
	if env.Copy > 0 {
		n.cluster.sawDuplicateDelivered = true
	}
	if newlyAnchored {
		n.cluster.sawUnanchoredAnchored = true
	}
	if quarantined {
		n.cluster.sawQuarantinedDuringOp = true
	}
	n.cluster.obsMu.Unlock()
}

func (c *wsSimCluster) applyDeltaEdit(id sim.NodeID, delta *protocol.WorkspaceState, sendFull bool) string {
	if c.net.IsCrashed(id) {
		return "crashed"
	}
	n := c.nodes[id]
	n.mu.Lock()
	if n.clock == nil {
		n.mu.Unlock()
		return "crashed"
	}
	physNow := n.physNowLocked()
	Stamp(delta, n.clock, physNow)
	snap := proto.CloneOf(delta)

	Merge(n.state, delta, n.clock, physNow)
	if !proto.Equal(delta, snap) {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s local Merge mutated stamped delta", id))
		return "mutated"
	}
	if Merge(n.state, delta, n.clock, physNow) {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s local Merge not idempotent on delta", id))
		return "non-idempotent"
	}
	n.mu.Unlock()

	if sendFull {
		n.enqueueSend(wsSimSendReq{kind: wsGossipFull})
	} else {
		n.enqueueSend(wsSimSendReq{kind: wsGossipDelta, state: snap})
		c.obsMu.Lock()
		c.sawDeltaGossip = true
		c.obsMu.Unlock()
	}
	c.net.Settle()
	return "ok"
}

type wsViewEditOp struct {
	Node         sim.NodeID
	Kind         int
	SpaceID      string
	SpaceName    string
	ProjectID    string
	CustomName   string
	PinSessionID string
	PinAdd       bool
	ToggleNoAll  bool
	DefaultSpace string
}

func (c *wsSimCluster) applyViewDiffEdit(op wsViewEditOp) string {
	if c.net.IsCrashed(op.Node) {
		return "crashed"
	}
	n := c.nodes[op.Node]
	n.mu.Lock()
	if n.clock == nil {
		n.mu.Unlock()
		return "crashed"
	}
	prevView := View(n.state)
	var doc document
	if err := json.Unmarshal(prevView, &doc); err != nil {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s View produced invalid JSON: %v", op.Node, err))
		return "bad-view"
	}

	switch op.Kind {
	case 0: // Create or rename a space in the document and optionally rotate space order.
		found := false
		for i := range doc.Spaces {
			if doc.Spaces[i].ID == op.SpaceID {
				doc.Spaces[i].Name = op.SpaceName
				found = true
				break
			}
		}
		if !found {
			doc.Spaces = append(doc.Spaces, docSpace{
				ID:   op.SpaceID,
				Name: op.SpaceName,
			})
		} else if len(doc.Spaces) >= 2 {
			// Rotate order to exercise Diff + crdt.Rerank.
			first := doc.Spaces[0]
			copy(doc.Spaces, doc.Spaces[1:])
			doc.Spaces[len(doc.Spaces)-1] = first
		}
	case 1: // Pin or unpin a session.
		idx := slices.Index(doc.Pinned, op.PinSessionID)
		if op.PinAdd && idx < 0 {
			doc.Pinned = append(doc.Pinned, op.PinSessionID)
		} else if !op.PinAdd && idx >= 0 {
			doc.Pinned = slices.Delete(doc.Pinned, idx, idx+1)
		}
	case 2: // Update custom project name.
		if doc.Names == nil {
			doc.Names = map[string]string{}
		}
		if op.CustomName == "" {
			delete(doc.Names, op.ProjectID)
		} else {
			doc.Names[op.ProjectID] = op.CustomName
		}
	default: // Toggle NoAll and DefaultSpace.
		if op.ToggleNoAll {
			doc.NoAll = !doc.NoAll
		}
		doc.Default = op.DefaultSpace
	}

	nextView, err := json.Marshal(doc)
	if err != nil {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s marshal mutated doc: %v", op.Node, err))
		return "marshal-err"
	}
	delta, err := Diff(n.state, prevView, nextView)
	if err != nil {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s Diff failed: %v", op.Node, err))
		return "diff-err"
	}
	if Empty(delta) {
		n.mu.Unlock()
		return "noop"
	}

	physNow := n.physNowLocked()
	Stamp(delta, n.clock, physNow)
	snap := proto.CloneOf(delta)
	Merge(n.state, delta, n.clock, physNow)
	if !proto.Equal(delta, snap) {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s local Merge mutated Diff delta", op.Node))
		return "mutated"
	}
	if Merge(n.state, delta, n.clock, physNow) {
		n.mu.Unlock()
		c.recordSafetyErr(fmt.Sprintf("node %s local Merge not idempotent on Diff delta", op.Node))
		return "non-idempotent"
	}
	n.mu.Unlock()

	n.enqueueSend(wsSimSendReq{kind: wsGossipDiffDelta, state: snap})
	c.obsMu.Lock()
	c.sawDiffDeltaGossip = true
	c.obsMu.Unlock()
	c.net.Settle()
	return "diff-sent"
}

func (c *wsSimCluster) healDriftedNode() bool {
	if c.net.IsCrashed(wsSimDriftedID) {
		return false
	}
	n := c.nodes[wsSimDriftedID]
	n.mu.Lock()
	if n.clock == nil {
		n.mu.Unlock()
		return false
	}
	c.clk.ResetNode(wsSimDriftedID)
	physNow := n.physNowLocked()
	healed := Heal(n.state, n.clock, physNow)
	if healed && Heal(n.state, n.clock, physNow) {
		n.mu.Unlock()
		c.recordSafetyErr("workspace.Heal was not idempotent on drifted node")
		return false
	}
	n.mu.Unlock()

	if healed {
		c.obsMu.Lock()
		c.sawDriftedHealed = true
		c.obsMu.Unlock()
	}
	n.enqueueSend(wsSimSendReq{kind: wsGossipFull})
	c.net.Settle()
	return healed
}

func (c *wsSimCluster) driftNodeAhead() bool {
	if c.net.IsCrashed(wsSimDriftedID) {
		return false
	}
	c.clk.JumpWall(wsSimDriftedID, time.Duration(homunAheadDrift)*time.Millisecond)
	c.obsMu.Lock()
	c.sawClockReDrifted = true
	c.obsMu.Unlock()
	return true
}

func (c *wsSimCluster) checkStepInvariants() error {
	c.obsMu.Lock()
	errMsg := c.safetyErr
	c.obsMu.Unlock()
	if errMsg != "" {
		return fmt.Errorf("%s\n%s", errMsg, c.net.FormatTrace())
	}

	for _, id := range c.nodeIDs {
		n := c.nodes[id]
		n.mu.Lock()
		view := View(n.state)
		n.mu.Unlock()
		var doc document
		if err := json.Unmarshal(view, &doc); err != nil {
			return fmt.Errorf("node %s View invalid JSON: %v\n%s", id, err, c.net.FormatTrace())
		}
	}
	return nil
}

func (c *wsSimCluster) deliverAllDue() {
	for range 128 {
		delivered, more := c.net.DeliverDue(64)
		if !more || delivered == 0 {
			return
		}
	}
}

func (c *wsSimCluster) healAndConverge() error {
	// 1. Heal network cuts and propagation delays.
	c.net.HealAll()
	c.net.ClearDelays()

	// 2. Restart any crashed nodes from their durable state.
	for _, id := range c.nodeIDs {
		if c.net.IsCrashed(id) {
			c.net.Restart(id)
		}
	}

	// 3. Reset all simulated node clocks back to wall time and heal any drifted stamps.
	c.clk.ResetAll()
	var catchUp time.Duration
	for _, id := range c.nodeIDs {
		n := c.nodes[id]
		n.mu.Lock()
		physNow := n.physNowLocked()
		healed := Heal(n.state, n.clock, physNow)
		if healed && Heal(n.state, n.clock, physNow) {
			n.mu.Unlock()
			return fmt.Errorf("workspace.Heal was not idempotent on node %s", id)
		}
		// A fast peer may already hold a future stamp from another node.
		// Heal only rewrites the author's copy. Other replicas can accept
		// the retained copy once it enters the normal clock-drift window.
		for stamp := range stamps(n.state) {
			h := hlc(stamp)
			if !crdt.Quarantined(h, physNow) {
				continue
			}
			if h.NodeID == string(id) {
				n.mu.Unlock()
				return fmt.Errorf("node %s kept its own quarantined stamp after Heal", id)
			}
			catchUp = max(catchUp, time.Duration(h.WallTime-physNow)*time.Millisecond-crdt.MaxClockDrift)
		}
		n.mu.Unlock()
		if healed && id == wsSimDriftedID {
			c.obsMu.Lock()
			c.sawDriftedHealed = true
			c.obsMu.Unlock()
		}
	}

	// 4. Drain any pre-heal in-flight messages and run multiple full-state anti-entropy rounds.
	if catchUp > 0 {
		c.net.Advance(catchUp)
		c.deliverAllDue()
	}
	for range 4 {
		for _, id := range c.nodeIDs {
			c.nodes[id].enqueueSend(wsSimSendReq{kind: wsGossipFull})
		}
		c.net.Settle()
		c.deliverAllDue()
		c.net.Advance(200 * time.Millisecond)
		c.deliverAllDue()
	}

	if err := c.checkStepInvariants(); err != nil {
		return fmt.Errorf("safety violation during convergence: %w", err)
	}

	// 5. Verify exact Strong Eventual Consistency across all 4 replicas.
	snaps := make([]*protocol.WorkspaceState, len(c.nodeIDs))
	for i, id := range c.nodeIDs {
		n := c.nodes[id]
		n.mu.Lock()
		snaps[i] = proto.CloneOf(n.state)
		n.mu.Unlock()
	}

	ref := snaps[0]
	refDigest := Digest(ref)
	refView := View(ref)
	for i := 1; i < len(snaps); i++ {
		if !proto.Equal(snaps[i], ref) {
			return fmt.Errorf("replica %s diverged from %s after HealAll + clock heal + gossip\n  %s view=%s\n  %s view=%s\n%s",
				c.nodeIDs[i], c.nodeIDs[0], c.nodeIDs[0], refView, c.nodeIDs[i], View(snaps[i]), c.net.FormatTrace())
		}
		if !bytes.Equal(Digest(snaps[i]), refDigest) {
			return fmt.Errorf("replica %s digest mismatch with %s\n%s", c.nodeIDs[i], c.nodeIDs[0], c.net.FormatTrace())
		}
		if !bytes.Equal(View(snaps[i]), refView) {
			return fmt.Errorf("replica %s view mismatch with %s\n%s", c.nodeIDs[i], c.nodeIDs[0], c.net.FormatTrace())
		}
	}

	// 6. Verify no quarantined stamps remain in the converged state.
	physNow := time.Now().UnixMilli()
	atNow := &protocol.WorkspaceState{}
	atMax := &protocol.WorkspaceState{}
	Merge(atNow, ref, nil, physNow)
	Merge(atMax, ref, nil, math.MaxInt64)
	if !proto.Equal(atNow, atMax) {
		return fmt.Errorf("converged state still contains quarantined stamps at physNow=%d\n%s",
			physNow, c.net.FormatTrace())
	}

	// 7. Verify Compact after retention preserves visible View and is idempotent.
	compacted := proto.CloneOf(ref)
	compactPhys := physNow + homunRetentionMs + 1000
	Compact(compacted, compactPhys)
	if afterView := View(compacted); !bytes.Equal(refView, afterView) {
		return fmt.Errorf("Compact altered visible View:\n  before=%s\n  after=%s", refView, afterView)
	}
	if Compact(compacted, compactPhys) {
		return fmt.Errorf("second Compact at same physNow was not idempotent")
	}

	return nil
}

func TestWorkspaceGossipAfterTwoFastClocksReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newWsSimCluster()
		defer c.close()
		// Only nc, which is already ahead, can accept na's original write.
		c.clk.JumpWall("na", crdt.MaxClockDrift+4*time.Second)
		if got := c.applyViewDiffEdit(wsViewEditOp{Node: "na", SpaceID: "sp1", SpaceName: "Work"}); got != "diff-sent" {
			t.Fatal(got)
		}
		c.deliverAllDue()
		if err := c.healAndConverge(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWorkspaceGossipDeterministicSimHomun(t *testing.T) {
	deltaGen := genWorkspaceDelta()
	nodeGen := gen.OneOf(wsSimNodes...)

	type wsDeltaEditArg struct {
		Node     sim.NodeID
		Delta    *protocol.WorkspaceState
		SendFull bool
	}
	cloneDeltaEditArg := func(a wsDeltaEditArg) wsDeltaEditArg {
		if a.Delta != nil {
			a.Delta = proto.CloneOf(a.Delta)
		}
		return a
	}
	deltaEditGen := homun.Custom(func(s *homun.Source) wsDeltaEditArg {
		return wsDeltaEditArg{
			Node:     s.Draw(nodeGen),
			Delta:    s.Draw(deltaGen),
			SendFull: s.Draw(gen.Bool()),
		}
	})

	viewEditGen := homun.Custom(func(s *homun.Source) wsViewEditOp {
		return wsViewEditOp{
			Node:         s.Draw(nodeGen),
			Kind:         s.Draw(gen.IntRange(0, 3)),
			SpaceID:      s.Draw(gen.OneOf("sp1", "sp2", "sp3")),
			SpaceName:    s.Draw(gen.OneOf("Work", "Home", "Lab", "Focus")),
			ProjectID:    s.Draw(gen.OneOf("p1", "p2", "p3")),
			CustomName:   s.Draw(gen.OneOf("", "Alpha", "Beta")),
			PinSessionID: s.Draw(gen.OneOf("s1", "s2", "s3")),
			PinAdd:       s.Draw(gen.Bool()),
			ToggleNoAll:  s.Draw(gen.Bool()),
			DefaultSpace: s.Draw(gen.OneOf("", "sp1", "sp2")),
		}
	})

	partitionSplits := [][2][]sim.NodeID{
		{{"na", "nb"}, {"nc", "nd"}},
		{{"na", "nc"}, {"nb", "nd"}},
		{{"na", "nd"}, {"nb", "nc"}},
	}

	faultCfg := sim.DefaultFaultConfig(wsSimNodes, wsSimTickStep)
	faultCfg.DeliverDueWeight = 4
	faultCfg.DeliverBatch = 4
	faultCfg.DropLinkWeight = 2
	faultCfg.DuplicateLinkWeight = 4
	faultCfg.MaxCrashed = 2
	faultCfg.CrashNodeWeight = 2
	faultCfg.RestartNodeWeight = 2

	customActions := []stateful.ActionSpec[*wsSimCluster, struct{}]{
		stateful.StaticRule("ws:LocalDeltaEdit", 10, deltaEditGen,
			func(c *wsSimCluster, a wsDeltaEditArg) string {
				return c.applyDeltaEdit(a.Node, a.Delta, a.SendFull)
			},
			func(_ *struct{}, _ wsDeltaEditArg, _ string) error { return nil },
			stateful.RuleOpts[struct{}, wsDeltaEditArg]{CloneArgs: cloneDeltaEditArg},
		),
		stateful.StaticRule("ws:LocalViewDiffEdit", 7, viewEditGen,
			func(c *wsSimCluster, op wsViewEditOp) string {
				return c.applyViewDiffEdit(op)
			},
			func(_ *struct{}, _ wsViewEditOp, _ string) error { return nil },
		),
		stateful.StaticRule("ws:TriggerFullGossip", 3, nodeGen,
			func(c *wsSimCluster, id sim.NodeID) string {
				if c.net.IsCrashed(id) {
					return "crashed"
				}
				c.nodes[id].enqueueSend(wsSimSendReq{kind: wsGossipFull})
				c.net.Settle()
				return "ok"
			},
			func(_ *struct{}, _ sim.NodeID, _ string) error { return nil },
		),
		stateful.StaticRule("ws:HealDriftedClock", 2, gen.Const(struct{}{}),
			func(c *wsSimCluster, _ struct{}) bool {
				return c.healDriftedNode()
			},
			func(_ *struct{}, _ struct{}, _ bool) error { return nil },
		),
		stateful.StaticRule("ws:DriftClockAhead", 1, gen.Const(struct{}{}),
			func(c *wsSimCluster, _ struct{}) bool {
				return c.driftNodeAhead()
			},
			func(_ *struct{}, _ struct{}, _ bool) error { return nil },
		),
		stateful.StaticRule("ws:Partition", 2, gen.IntRange(0, len(partitionSplits)-1),
			func(c *wsSimCluster, idx int) string {
				sp := partitionSplits[idx]
				c.net.Partition(sp[0], sp[1])
				c.obsMu.Lock()
				c.sawPartition = true
				c.obsMu.Unlock()
				return fmt.Sprintf("%s|%s", joinWsNodes(sp[0]), joinWsNodes(sp[1]))
			},
			func(_ *struct{}, _ int, _ string) error { return nil },
		),
	}

	// Healthy peers (na, nb, nd) experience realistic NTP skew/drift within MaxClockDrift
	// via sim.ClockActions while wsSimDriftedID (nc) tests severe >MaxClockDrift (+2h) drift & heal.
	healthyClockNodes := []sim.NodeID{"na", "nb", "nd"}
	clockCfg := sim.DefaultClockFaultConfig(healthyClockNodes, 8*time.Second)
	clockCfg.ResetAllWeight = 1
	clockCfg.ResetNodeWeight = 1
	clockCfg.SetRateWeight = 2
	clockCfg.JumpWallWeight = 2
	clockCfg.JumpMonoWeight = 1

	actions := append(
		sim.Actions[*wsSimCluster, struct{}, wsGossipMsg](
			func(c *wsSimCluster) *sim.Network[wsGossipMsg] { return c.net },
			faultCfg,
		),
		sim.ClockActions[*wsSimCluster, struct{}](
			func(c *wsSimCluster) *sim.Clock { return c.clk },
			clockCfg,
		)...,
	)
	actions = append(actions, customActions...)

	cfg := stateful.Config[*wsSimCluster, struct{}]{
		MaxSteps: 45,
		NewSUT:   newWsSimCluster,
		CloseSUT: func(c *wsSimCluster) {
			c.close()
		},
		NewModel: func() struct{} { return struct{}{} },
		CheckInvariant: func(c *wsSimCluster, _ struct{}) error {
			return c.checkStepInvariants()
		},
		AfterStep: func(t *homun.T, c *wsSimCluster, _ struct{}) {
			c.net.AttachTrace(t, "Workspace Gossip DST")
		},
		Final: func(t *homun.T, c *wsSimCluster, _ struct{}) {
			if err := c.healAndConverge(); err != nil {
				t.Fatalf("workspace gossip convergence failed: %v", err)
			}

			st := c.net.Stats()
			cst := c.clk.Stats()
			c.obsMu.Lock()
			sawUnanchored := c.sawUnanchoredAnchored
			sawDriftedHealed := c.sawDriftedHealed
			sawDiffDelta := c.sawDiffDeltaGossip
			sawDelta := c.sawDeltaGossip
			sawPart := c.sawPartition
			sawDupDelivered := c.sawDuplicateDelivered
			sawQuarantined := c.sawQuarantinedDuringOp
			c.obsMu.Unlock()

			t.Cover("ws:unanchored_became_anchored", 30.0, sawUnanchored)
			t.Cover("ws:drifted_clock_healed", 15.0, sawDriftedHealed)
			t.Cover("ws:diff_delta_gossip", 20.0, sawDiffDelta)
			t.Cover("ws:delta_gossip", 25.0, sawDelta)
			t.Cover("ws:network_fault", 45.0, st.Cuts > 0 || st.Dropped > 0 || st.Duplicated > 0 || st.Crashes > 0 || sawPart)
			t.Cover("ws:clock_fault", 25.0, cst.WallJumps > 0 || cst.RateChanges > 0)
			t.Cover("ws:crash_restart", 20.0, st.Crashes > 0)
			t.Cover("ws:duplicate_envelope", 8.0, st.Duplicated > 0 || sawDupDelivered)
			t.Cover("ws:quarantined_drifted_stamp", 10.0, sawQuarantined)
		},
		Actions: actions,
	}

	prop := stateful.Property(cfg)

	homun.Check(t, func(t *homun.T) {
		homun.SyncTest(t, prop)
	}, homun.WithChecks(80), homun.WithSwarm(), homun.WithPropID("workspace_sim_dst"))
}

func joinWsNodes(ids []sim.NodeID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return strings.Join(parts, ",")
}

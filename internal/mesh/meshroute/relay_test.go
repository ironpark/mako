package meshroute

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// simNode is a daemon as far as routing goes: whom it lets in and is let in
// by, and what each last told it.
type simNode struct {
	id       string
	sessions []*protocol.SessionInfo
	reports  map[string]PeerReport
	held     Held
}

// simMesh is nodes that let one another in along links, both ways.
type simMesh struct {
	nodes map[string]*simNode
	links map[[2]string]bool
	whole bool // relays all, as before parts
	now   time.Time
	sent  int // sessions sent, relayed ones counted each time
}

func pair(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

func newSimMesh(n int, whole bool) *simMesh {
	m := &simMesh{nodes: map[string]*simNode{}, links: map[[2]string]bool{}, whole: whole, now: time.Unix(0, 0)}
	for i := range n {
		id := fmt.Sprintf("n%02d", i)
		m.nodes[id] = &simNode{id: id, reports: map[string]PeerReport{}, sessions: []*protocol.SessionInfo{{Id: "s-" + id, NodeId: id}}}
	}
	return m
}

func (m *simMesh) ids() []string { return slices.Sorted(maps.Keys(m.nodes)) }

func (m *simMesh) routes(n *simNode) map[string]Route {
	var trusted []string
	for _, id := range m.ids() {
		if m.links[pair(n.id, id)] {
			trusted = append(trusted, id)
		}
	}
	return new(Router).Routes(n.id, trusted, n.reports)
}

func (m *simMesh) cut(a, b string) {
	delete(m.links, pair(a, b))
	delete(m.nodes[a].reports, b)
	delete(m.nodes[b].reports, a)
}

// reads is the IDs of the sessions n lists.
func (m *simMesh) reads(n *simNode) []string {
	var ids []string
	for _, s := range n.held.Sessions(m.routes(n), n.reports, m.now, 20*time.Second) {
		ids = append(ids, s.GetId())
	}
	slices.Sort(ids)
	return ids
}

// tell has the node id send its state to each peer, as the daemon does.
func (m *simMesh) tell(id string) {
	n := m.nodes[id]
	routes := m.routes(n)
	relay := NewRelay(routes, n.held.Sessions(routes, n.reports, m.now, 20*time.Second), n.reports)
	for _, to := range m.ids() {
		if !m.links[pair(id, to)] {
			continue
		}
		part := relay.To(to)
		if m.whole {
			part = relay.All()
		}
		var peers []*protocol.Node
		for _, node := range slices.Sorted(maps.Keys(routes)) {
			r := routes[node]
			peers = append(peers, &protocol.Node{Id: node, Hops: r.Hops, Via: r.Via, SessionsLeftOut: part.LeftOut(node)})
		}
		m.sent += len(n.sessions) + len(part.Sessions)
		said := Report(&protocol.NodeState{Sessions: append(slices.Clip(n.sessions), part.Sessions...), Peers: peers}, to)
		said.At = m.now
		m.nodes[to].reports[id] = said
	}
}

func (m *simMesh) round(order []string) {
	m.now = m.now.Add(time.Second)
	for _, id := range order {
		m.tell(id)
	}
}

// However the nodes are linked and in whatever order they speak, each lists
// the sessions it would were all relayed to all; and while a link goes and
// the ways change, it lists every node's that it still has a way to and
// listed before.
func checkParts(t *testing.T, seed uint64, n int, density float64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 1))
	parts, whole := newSimMesh(n, false), newSimMesh(n, true)
	ids := parts.ids()
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			if rng.Float64() < density {
				parts.links[pair(a, b)], whole.links[pair(a, b)] = true, true
			}
		}
	}
	shuffled := func() []string {
		order := slices.Clone(ids)
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		return order
	}
	settle := func(when string) {
		t.Helper()
		for range 2 * MaxHops {
			order := shuffled()
			parts.round(order)
			whole.round(order)
		}
		for _, id := range ids {
			got, want := parts.reads(parts.nodes[id]), whole.reads(whole.nodes[id])
			if !slices.Equal(got, want) {
				t.Fatalf("seed %d, %s: %s lists %v, want %v", seed, when, id, got, want)
			}
		}
	}
	settle("linked")
	for range 3 {
		links := slices.SortedFunc(maps.Keys(parts.links), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
		if len(links) == 0 {
			break
		}
		cut := links[rng.IntN(len(links))]
		listed := map[string][]string{}
		for _, id := range ids {
			listed[id] = parts.reads(parts.nodes[id])
		}
		parts.cut(cut[0], cut[1])
		whole.cut(cut[0], cut[1])
		for range 4 {
			for _, id := range shuffled() {
				for _, reader := range ids {
					r := parts.nodes[reader]
					routes, got := parts.routes(r), parts.reads(r)
					for _, s := range listed[reader] {
						if _, reached := routes[s[2:]]; reached && !slices.Contains(got, s) {
							t.Fatalf("seed %d: %s reaches %s through %q and lost its session once %v went", seed, reader, s[2:], routes[s[2:]].Via, cut)
						}
					}
				}
				parts.tell(id)
				whole.tell(id)
			}
			parts.now = parts.now.Add(time.Second)
			whole.now = whole.now.Add(time.Second)
		}
		settle(fmt.Sprintf("without %v", cut))
	}
	if parts.sent > whole.sent {
		t.Fatalf("seed %d: %d sessions sent in parts, %d whole", seed, parts.sent, whole.sent)
	}
}

func TestPartsListWhatTheWholeDoes(t *testing.T) {
	for seed := range uint64(300) {
		checkParts(t, seed, 2+int(seed%7), []float64{0.25, 0.5, 1}[seed%3])
	}
}

func FuzzPartsListWhatTheWholeDoes(f *testing.F) {
	f.Add(uint64(1), uint8(5), uint8(128))
	f.Fuzz(func(t *testing.T, seed uint64, n, density uint8) {
		checkParts(t, seed, 2+int(n%8), float64(density)/255)
	})
}

// Where every node is linked to every other, none relays a thing.
func TestNothingIsRelayedAmongNodesAllLinked(t *testing.T) {
	const n = 15
	m := newSimMesh(n, false)
	ids := m.ids()
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			m.links[pair(a, b)] = true
		}
	}
	for range 3 {
		m.round(ids)
	}
	m.sent = 0
	m.round(ids)
	if want := n * (n - 1); m.sent != want {
		t.Fatalf("%d sessions sent in a round, want each node's own to each other: %d", m.sent, want)
	}
}

// Sessions left out are kept only so long, and those a peer says are gone not
// at all.
func TestSessionsLeftOutAreKeptForAWhile(t *testing.T) {
	const keep = 20 * time.Second
	now := time.Unix(100, 0)
	direct := map[string]Route{"far": {Hops: 1}}
	own := map[string]PeerReport{"far": {At: now, Sessions: []*protocol.SessionInfo{{Id: "s", NodeId: "far"}}}}
	through := map[string]Route{"near": {Hops: 1}, "far": {Hops: 2, Via: "near"}}
	left := map[string]PeerReport{"near": {Hops: map[string]uint32{"far": 1}, LeftOut: map[string]bool{"far": true}}}
	none := map[string]PeerReport{"near": {Hops: map[string]uint32{"far": 1}}}
	for _, c := range []struct {
		name    string
		reports map[string]PeerReport
		after   time.Duration
		want    int
	}{
		{"left out", left, time.Second, 1},
		{"left out for as long as they are kept", left, keep, 1},
		{"left out for longer", left, keep + time.Second, 0},
		{"gone", none, time.Second, 0},
		{"nothing said yet", nil, time.Second, 1},
	} {
		var h Held
		h.Sessions(direct, own, now, keep)
		if got := h.Sessions(through, c.reports, now.Add(c.after), keep); len(got) != c.want {
			t.Errorf("%s: %v, want %d", c.name, got, c.want)
		}
	}
}

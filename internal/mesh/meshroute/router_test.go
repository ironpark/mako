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

// routedMesh is daemons that send one another their states as watchState does:
// on a tick a second, or a moment after a peer told of another route; to all
// when what they tell changed or was last told a while ago, and to one that
// waits for a number.
type routedMesh struct {
	now    time.Time
	rng    *rand.Rand
	ids    []string
	nodes  map[string]*routedDaemon
	letsIn map[[2]string]bool // {a, b}: a lets b in, so b reaches a
	old    map[string]bool    // daemons that know of no numbers
	flying []routedState
	sent   int
}

type routedDaemon struct {
	router  Router
	reports map[string]PeerReport
	routes  map[string]Route
	told    Told
	parts   map[string]Part
	sent    time.Time
	wake    time.Time
	gone    bool
}

type routedState struct {
	at       time.Time
	from, to string
	st       *protocol.NodeState
	letsIn   bool // the sender lets the receiver in
}

const (
	simStep = 50 * time.Millisecond
	simTick = time.Second
)

func newRoutedMesh(rng *rand.Rand, n int) *routedMesh {
	m := &routedMesh{now: time.Unix(1_000_000, 0), rng: rng, nodes: map[string]*routedDaemon{}, letsIn: map[[2]string]bool{}, old: map[string]bool{}}
	for i := range n {
		id := fmt.Sprintf("n%02d", i)
		m.ids = append(m.ids, id)
		m.nodes[id] = &routedDaemon{reports: map[string]PeerReport{}, parts: map[string]Part{}, wake: m.now.Add(time.Duration(rng.IntN(20)) * simStep)}
	}
	return m
}

func (m *routedMesh) link(a, b string) {
	m.letsIn[[2]string{a, b}], m.letsIn[[2]string{b, a}] = true, true
}
func (m *routedMesh) unlink(a, b string) { m.letIn(a, b, false); m.letIn(b, a, false) }

// letIn says whether a lets b in; b, no longer let in, forgets what a said.
func (m *routedMesh) letIn(a, b string, in bool) {
	m.poke(m.nodes[b])
	if in {
		m.letsIn[[2]string{a, b}] = true
		return
	}
	delete(m.letsIn, [2]string{a, b})
	delete(m.nodes[b].reports, a)
}

// leave takes id off the mesh, which its peers notice at once.
func (m *routedMesh) leave(id string) {
	m.nodes[id].gone = true
	for _, o := range m.ids {
		m.unlink(id, o)
	}
}

func (m *routedMesh) step() {
	m.now = m.now.Add(simStep)
	flying := m.flying
	m.flying = nil
	for _, s := range flying {
		if s.at.After(m.now) {
			m.flying = append(m.flying, s)
			continue
		}
		d := m.nodes[s.to]
		poke := false
		if m.letsIn[[2]string{s.from, s.to}] && s.letsIn {
			said, had := Report(s.st, s.to), d.reports[s.from]
			poke = !maps.Equal(said.Hops, had.Hops) || !maps.Equal(said.Seqs, had.Seqs)
			d.reports[s.from] = said
		}
		if m.letsIn[[2]string{s.to, s.from}] && !m.old[s.to] && d.router.Ask(s.from, s.st.GetRoutesWanted(), m.now) {
			poke = true
		}
		if poke {
			m.poke(d)
		}
	}
	for _, id := range m.ids {
		if d := m.nodes[id]; !d.gone && !d.wake.After(m.now) {
			m.run(id, d)
			d.wake = m.now.Add(simTick)
		}
	}
}

// poke has d look at its routes in a moment.
func (m *routedMesh) poke(d *routedDaemon) {
	if soon := m.now.Add(100 * time.Millisecond); d.wake.After(soon) {
		d.wake = soon
	}
}

func (m *routedMesh) run(id string, d *routedDaemon) {
	var trusted []string
	for _, o := range m.ids {
		if m.letsIn[[2]string{o, id}] {
			trusted = append(trusted, o)
		}
	}
	if m.old[id] {
		// One of before knows of no numbers, and tells none.
		reports := map[string]PeerReport{}
		for peer, r := range d.reports {
			reports[peer] = PeerReport{Hops: r.Hops}
		}
		d.router = Router{}
		defer func() { d.router = Router{} }()
		m.send(id, d, trusted, reports)
		return
	}
	m.send(id, d, trusted, d.reports)
}

func (m *routedMesh) send(id string, d *routedDaemon, trusted []string, reports map[string]PeerReport) {
	last := d.told.Routes
	d.routes, d.told = d.router.Tell(id, trusted, reports, m.now)
	all := !maps.Equal(last, d.told.Routes) || m.now.Sub(d.sent) >= 5*time.Second
	if all {
		d.sent = m.now
	}
	for _, o := range m.ids {
		lets, let := m.letsIn[[2]string{id, o}], m.letsIn[[2]string{o, id}]
		if !lets && !let {
			delete(d.parts, o)
			continue
		}
		part := d.told.To(o, Part{})
		if had, ok := d.parts[o]; ok && !all && !part.Asks(had) {
			continue
		}
		d.parts[o] = part
		st := &protocol.NodeState{Node: &protocol.Node{Id: id}}
		if lets {
			if !m.old[id] {
				d.told.Self(st.Node)
			}
			for _, n := range m.ids {
				if n != id {
					p := &protocol.Node{Id: n}
					d.told.Peer(p)
					st.Peers = append(st.Peers, p)
				}
			}
		}
		if let && !m.old[id] {
			st.RoutesWanted, _ = part.Wanted()
		}
		m.sent++
		m.flying = append(m.flying, routedState{at: m.now.Add(time.Duration(1+m.rng.IntN(3)) * simStep), from: id, to: o, st: st, letsIn: lets})
	}
}

// hops is how far each node is from id by who lets whom in.
func (m *routedMesh) hops(id string) map[string]uint32 {
	out, next := map[string]uint32{}, []string{id}
	for h := uint32(1); h <= MaxHops && len(next) > 0; h++ {
		var found []string
		for _, at := range next {
			for _, o := range m.ids {
				if o != id && out[o] == 0 && m.letsIn[[2]string{o, at}] {
					out[o] = h
					found = append(found, o)
				}
			}
		}
		next = found
	}
	return out
}

// wrong says what is amiss in how a daemon reaches the others: only, unless
// nearest, whether it reaches those it can and no others.
func (m *routedMesh) wrong(nearest bool) string {
	for _, id := range m.ids {
		d := m.nodes[id]
		if d.gone {
			continue
		}
		want, got := m.hops(id), map[string]uint32{}
		for o, r := range d.routes {
			got[o] = r.Hops
			if !nearest {
				got[o] = want[o]
			}
		}
		if !maps.Equal(got, want) {
			return fmt.Sprintf("%s reaches %v, want %v", id, got, want)
		}
	}
	return ""
}

// loop is a round that the routes told of a node lead in, "" for none.
func (m *routedMesh) loop() string {
	for _, to := range m.ids {
		for _, id := range m.ids {
			at, seen := id, []string{}
			for !m.nodes[at].gone {
				if slices.Contains(seen, at) {
					return fmt.Sprintf("the way to %s goes round: %v", to, append(seen, at))
				}
				seen = append(seen, at)
				r := m.nodes[at].told.Routes[to]
				if r.Via == "" {
					break
				}
				at = r.Via
			}
		}
	}
	return ""
}

// settle runs the mesh for d, and is how long something was wrong in it.
func (m *routedMesh) settle(t *testing.T, d time.Duration) (wrong time.Duration) {
	t.Helper()
	for start := m.now; m.now.Sub(start) < d; {
		m.step()
		if l := m.loop(); l != "" && len(m.old) == 0 {
			t.Fatal(l)
		}
		if m.wrong(false) != "" {
			wrong = m.now.Sub(start)
		}
	}
	return wrong
}

func (m *routedMesh) linkAll() {
	for i, a := range m.ids {
		for _, b := range m.ids[:i] {
			m.link(a, b)
		}
	}
}

// A node that went is gone from all others as soon as they noticed, however
// many they are, and is told of about once from each to each; and one whose
// link was cut is reached another way at once.
func TestRouteToANodeThatWent(t *testing.T) {
	for _, n := range []int{3, 4, 8, 15} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			for seed := range uint64(20) {
				m := newRoutedMesh(rand.New(rand.NewPCG(seed, 1)), n)
				m.linkAll()
				m.settle(t, 12*time.Second)
				m.sent = 0
				m.leave(m.ids[seed%uint64(n)])
				took := m.settle(t, 2500*time.Millisecond)
				// What is sent every 5 s is in it too.
				if most := 2 * (n - 1) * (n - 1); took > 500*time.Millisecond || m.sent > most {
					t.Fatalf("seed %d: it was reached for %v after, and %d states were sent, want at most %d", seed, took, m.sent, most)
				}

				m.settle(t, 10*time.Second)
				a, b := m.ids[(seed+1)%uint64(n)], m.ids[(seed+2)%uint64(n)]
				m.unlink(a, b)
				took = m.settle(t, 10*time.Second)
				if w := m.wrong(true); w != "" || n > 3 && took > 0 {
					t.Fatalf("seed %d: with a link cut a node was not reached for %v; %s", seed, took, w)
				}
			}
		})
	}
}

// changes changes who lets whom in, a change for each of data, and checks that
// no way ever goes round, and that all daemons find the nearest in the end.
func changes(t *testing.T, seed uint64, data []byte) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 2))
	m := newRoutedMesh(rng, 3+rng.IntN(5))
	for i, a := range m.ids {
		m.link(a, m.ids[(i+1)%len(m.ids)])
	}
	m.settle(t, 5*time.Second)
	for i, c := range data {
		a, b := m.ids[int(c>>2)%len(m.ids)], m.ids[int(c>>5)%len(m.ids)]
		if a == b || m.nodes[a].gone || m.nodes[b].gone {
			continue
		}
		switch c & 3 {
		case 0:
			m.link(a, b)
		case 1:
			m.unlink(a, b)
		case 2:
			m.letIn(a, b, !m.letsIn[[2]string{a, b}])
		case 3:
			if i%4 == 0 {
				m.leave(a)
			}
		}
		m.settle(t, time.Duration(c)*10*time.Millisecond)
	}
	m.settle(t, 70*time.Second)
	if w := m.wrong(true); w != "" {
		t.Fatalf("seed %d, %v: %s", seed, data, w)
	}
}

func TestRoutesNeverGoRound(t *testing.T) {
	t.Parallel()
	for seed := range uint64(150) {
		rng := rand.New(rand.NewPCG(seed, 3))
		data := make([]byte, 1+rng.IntN(12))
		for i := range data {
			data[i] = byte(rng.IntN(256))
		}
		changes(t, seed, data)
	}
}

func FuzzRoutesNeverGoRound(f *testing.F) {
	f.Add(uint64(1), []byte{1, 40, 77, 131})
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		if len(data) > 16 {
			t.Skip()
		}
		changes(t, seed, data)
	})
}

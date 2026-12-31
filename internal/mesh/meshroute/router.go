package meshroute

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Router decides how a daemon reaches the nodes of the mesh by what its peers
// say, and what it tells them of it in turn.
//
// Hops alone do not say whether what a peer tells is still so. When a node
// went, each of three others linked in a ring took its way to it from the
// next, a hop longer each time, until MaxHops. So each node numbers what is
// said of it, and a route goes with the number: as the Babel routing protocol
// does (RFC 8966), a daemon trusts a route with a higher number than it ever
// told, or the same and fewer hops, for such a one cannot come from what it
// told itself. Following routes that daemons told, then, the number and hops
// only ever get better, and none leads round.
//
// A route it does not trust may still be good: a node whose link was cut is
// often a hop away by another. The daemon uses it, tells no one, and asks for
// a higher number, which goes along the route to the node itself. While it is
// told by its peer it lasts, and no longer, so one to a node that went is
// gone as soon as each of its peers has noticed.
//
// The zero Router is ready to use.
type Router struct {
	mu    sync.Mutex
	seq   uint64              // the daemon's own number
	told  map[string]distance // the best ever told of each node
	asked map[string]asked    // what each peer last asked for
}

// distance is how near a node was told to be. A higher number is better than
// fewer hops.
type distance struct {
	seq  uint64
	hops uint32
	at   time.Time
}

type asked struct {
	seqs map[string]uint64 // by node ID
	at   time.Time
}

const (
	// toldKept is how long what was told of a node counts once it is no
	// longer told, by when no peer has it from here.
	toldKept = time.Minute
	// askedKept is how long a peer's asking counts: it asks in each state.
	askedKept = 20 * time.Second
)

// way is a route, and what it is worth.
type way struct {
	Route
	seq    uint64
	unsure bool // may be what this daemon told, come round
	silent bool // to a peer that has said nothing yet, not even its number
}

func (w way) better(o way) bool {
	if w.unsure != o.unsure {
		return o.unsure
	}
	return w.Hops < o.Hops
}

// Routes is how the daemon local reaches each node it can, by node ID: the
// peers in trusted directly, and the nodes they report reaching through the
// fewest hops, up to MaxHops, those that are sure before the others. Of
// equals it is the one by the first peer ID.
func (r *Router) Routes(local string, trusted []string, reports map[string]PeerReport) map[string]Route {
	r.mu.Lock()
	defer r.mu.Unlock()
	return routesOf(r.ways(local, trusted, reports))
}

func routesOf(ways map[string]way) map[string]Route {
	out := make(map[string]Route, len(ways))
	for id, w := range ways {
		out[id] = w.Route
	}
	return out
}

func (r *Router) ways(local string, trusted []string, reports map[string]PeerReport) map[string]way {
	out := map[string]way{}
	for _, node := range trusted {
		if node != "" && node != local {
			said, ok := reports[node]
			out[node] = way{Route: Route{Hops: 1}, seq: said.Seqs[node], silent: !ok}
		}
	}
	for _, peer := range slices.Sorted(maps.Keys(reports)) {
		if out[peer].Route != (Route{Hops: 1}) {
			continue // a peer that no longer lets this daemon in
		}
		said := reports[peer]
		for id, h := range said.Hops {
			if h == 0 || h >= MaxHops || id == "" || id == local {
				continue
			}
			w := way{Route: Route{Hops: h + 1, Via: peer}, seq: said.Seqs[id]}
			w.unsure = !r.sure(id, w.seq, h)
			if o, ok := out[id]; !ok || w.better(o) {
				out[id] = w
			}
		}
	}
	return out
}

// sure reports whether a peer that reaches node in hops, by the number seq,
// cannot do so by what this daemon told. One without a number is by a daemon
// that knows of none, and is taken as it is.
func (r *Router) sure(node string, seq uint64, hops uint32) bool {
	t, ok := r.told[node]
	return seq == 0 || !ok || seq > t.seq || seq == t.seq && hops < t.hops
}

// Ask takes in the numbers peer asks for in its state, and reports whether
// any is new.
func (r *Router) Ask(peer string, wanted []*protocol.RouteWanted, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.asked[peer].seqs
	if len(wanted) == 0 {
		delete(r.asked, peer)
		return false
	}
	seqs := make(map[string]uint64, len(wanted))
	for _, w := range wanted {
		seqs[w.GetNodeId()] = w.GetSeq()
	}
	if r.asked == nil {
		r.asked = map[string]asked{}
	}
	r.asked[peer] = asked{seqs: seqs, at: now}
	return adds(seqs, last)
}

// adds reports whether seqs has any that last has not.
func adds(seqs, last map[string]uint64) bool {
	for id, seq := range seqs {
		if last[id] != seq {
			return true
		}
	}
	return false
}

// Told is what a daemon tells its peers of how it reaches the nodes of the
// mesh.
type Told struct {
	Routes  map[string]Route // without those not sure, or to a peer yet to say anything
	seq     uint64
	seqs    map[string]uint64            // of Routes
	asks    map[string]map[string]uint64 // by the peer asked
	answers map[string]map[string]uint64 // by the peer that asked
}

// Tell is Routes and what is told of them, which is to be told: it is what
// later routes are held against.
func (r *Router) Tell(local string, trusted []string, reports map[string]PeerReport, now time.Time) (map[string]Route, Told) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seq == 0 {
		r.seq = uint64(now.UnixMilli()) // above any it had when it last ran
	}
	maps.DeleteFunc(r.asked, func(_ string, a asked) bool { return now.Sub(a.at) > askedKept })
	wanted := map[string]uint64{}
	for _, a := range r.asked {
		for id, seq := range a.seqs {
			wanted[id] = max(wanted[id], seq)
		}
	}
	r.seq = max(r.seq, wanted[local])

	ways := r.ways(local, trusted, reports)
	t := Told{Routes: make(map[string]Route, len(ways)), seq: r.seq, seqs: map[string]uint64{}, asks: map[string]map[string]uint64{}, answers: map[string]map[string]uint64{}}
	for id, w := range ways {
		want := wanted[id]
		if w.unsure {
			want = max(want, r.told[id].seq+1)
		} else if !w.silent {
			t.Routes[id], t.seqs[id] = w.Route, w.seq
			r.tell(id, w, now)
		}
		if want > w.seq && w.seq > 0 {
			next := w.Via
			if next == "" {
				next = id
			}
			put(t.asks, next, id, want)
		}
	}
	maps.DeleteFunc(r.told, func(_ string, d distance) bool { return now.Sub(d.at) > toldKept })
	for peer, a := range r.asked {
		for id, seq := range a.seqs {
			if id == local || t.seqs[id] >= seq {
				put(t.answers, peer, id, seq)
			}
		}
	}
	return routesOf(ways), t
}

func (r *Router) tell(id string, w way, now time.Time) {
	if w.seq == 0 {
		return
	}
	if r.told == nil {
		r.told = map[string]distance{}
	}
	d := r.told[id]
	if w.seq > d.seq || w.seq == d.seq && w.Hops < d.hops {
		d.seq, d.hops = w.seq, w.Hops
	}
	d.at = now
	r.told[id] = d
}

func put(m map[string]map[string]uint64, peer, id string, seq uint64) {
	if m[peer] == nil {
		m[peer] = map[string]uint64{}
	}
	m[peer][id] = seq
}

// Self writes on n, the daemon's own record, its number.
func (t Told) Self(n *protocol.Node) { n.RouteSeq = t.seq }

// Peer writes on n, a node the daemon tells of, how it reaches it.
func (t Told) Peer(n *protocol.Node) {
	r := t.Routes[n.GetId()]
	n.Hops, n.Via, n.RouteSeq = r.Hops, r.Via, t.seqs[n.GetId()]
}

// To is part with what is asked of peer, and what it is answered.
func (t Told) To(peer string, part Part) Part {
	part.asks, part.answers = t.asks[peer], t.answers[peer]
	return part
}

// Asks reports whether part asks its peer for a number, or answers it with
// one, that last did not: it is waited for.
func (p Part) Asks(last Part) bool {
	return adds(p.asks, last.asks) || adds(p.answers, last.answers)
}

// Wanted is the numbers part asks its peer for, and a key that is the same
// for the same.
func (p Part) Wanted() (wanted []*protocol.RouteWanted, key string) {
	var b strings.Builder
	for _, id := range slices.Sorted(maps.Keys(p.asks)) {
		wanted = append(wanted, &protocol.RouteWanted{NodeId: id, Seq: p.asks[id]})
		b.WriteString(id + " " + strconv.FormatUint(p.asks[id], 10) + "\n")
	}
	return wanted, b.String()
}

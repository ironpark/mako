package blockview

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// asyncGraph is a force graph big enough to be laid out on a worker: a
// binary tree of n nodes.
func asyncGraph(id string, n int) *protocol.UiNode {
	g := &protocol.UiNode{Id: id, Kind: "graph", GraphLayout: graphLayoutForce, MaxHeight: 400}
	for i := range n {
		g.GraphNodes = append(g.GraphNodes, &protocol.UiGraphNode{Id: fmt.Sprint("n", i), Label: fmt.Sprint("N", i)})
		if i > 0 {
			g.GraphEdges = append(g.GraphEdges, &protocol.UiGraphEdge{From: fmt.Sprint("n", (i-1)/2), To: fmt.Sprint("n", i)})
		}
	}
	return g
}

// heldJob is one background layout held by a layoutGate.
type heldJob struct {
	ctx     context.Context
	release chan struct{}
}

// layoutGate holds every background layout until the test releases it.
type layoutGate struct {
	started chan heldJob // one per job, as it starts
	mu      sync.Mutex
	all     []heldJob
}

// holdGraphLayouts swaps in a worker that waits on the returned gate.
func holdGraphLayouts(t *testing.T) *layoutGate {
	t.Helper()
	g := &layoutGate{started: make(chan heldJob, 64)}
	prev := graphLayoutWorker
	graphLayoutWorker = func(ctx context.Context, nodes []*protocol.UiGraphNode, edges []*protocol.UiGraphEdge, mode string, isCards bool) ([]float64, []float64) {
		job := heldJob{ctx: ctx, release: make(chan struct{})}
		g.mu.Lock()
		g.all = append(g.all, job)
		g.mu.Unlock()
		g.started <- job
		<-job.release
		// Ignore ctx here: whether a superseded result lands must not
		// depend on the worker noticing its cancellation.
		return rawGraphLayout(context.Background(), nodes, edges, mode, isCards)
	}
	t.Cleanup(func() {
		graphLayoutWorker = prev
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, job := range g.all { // let any job still held end
			select {
			case <-job.release:
			default:
				close(job.release)
			}
		}
	})
	return g
}

func (g *layoutGate) nextJob(t *testing.T) heldJob {
	t.Helper()
	select {
	case job := <-g.started:
		return job
	case <-time.After(5 * time.Second):
		t.Fatal("no background layout started")
		return heldJob{}
	}
}

func (j heldJob) finish() { close(j.release) }

func graphProbe(t *testing.T, form *blockForm, graph func() *protocol.UiNode, rev *ggui.StateValue[int]) *ggui.Probe {
	t.Helper()
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			_ = signal.Get(rev)
			form.redraw()
			v := &treeView{block: "plugin:test/async", form: form}
			return v.node(graph(), false)
		})
	}, ggui.Sz(640, 480))
	t.Cleanup(p.Close)
	return p
}

func assertLayoutMatches(t *testing.T, got graphLayout, want graphLayout) {
	t.Helper()
	if len(got.pos) != len(want.pos) {
		t.Fatalf("layout has %d nodes, want %d", len(got.pos), len(want.pos))
	}
	for id, w := range want.pos {
		g, ok := got.pos[id]
		if !ok || math.Hypot(g.X-w.X, g.Y-w.Y) > 1e-9 {
			t.Fatalf("node %s at %v, want %v", id, g, w)
		}
	}
}

// The first frame of a large force graph shows a full interim layout while
// the force layout runs on a worker; the worker's result then becomes the
// layout, the same one a synchronous layout computes.
func TestPluginGraphForceLayoutRunsOnWorker(t *testing.T) {
	gate := holdGraphLayouts(t)
	graph := asyncGraph("/g", 3*asyncForceLayoutMinNodes)
	form := newBlockForm()
	rev := ggui.State(0)
	p := graphProbe(t, form, func() *protocol.UiNode { return graph }, rev)

	p.Frame() // completes although the worker is held: layout is off this goroutine
	job := gate.nextJob(t)
	st := form.graphState("/g")
	if !st.layoutPending() {
		t.Fatal("force layout of a large graph did not go to a worker")
	}
	if len(st.layout.pos) != len(graph.GetGraphNodes()) {
		t.Fatalf("interim layout placed %d of %d nodes", len(st.layout.pos), len(graph.GetGraphNodes()))
	}
	seen := map[ggui.Point]string{}
	for id, pt := range st.layout.pos {
		if other, dup := seen[pt]; dup {
			t.Fatalf("interim layout stacks %s on %s at %v", id, other, pt)
		}
		seen[pt] = id
	}

	job.finish()
	if !p.WaitFor(func() bool { return !st.layoutPending() }, 5*time.Second) {
		t.Fatal("background layout never landed")
	}
	assertLayoutMatches(t, st.layout, computeGraphLayoutWithMode(graph.GetGraphNodes(), graph.GetGraphEdges(), graphLayoutForce, nil, false))
	if st.camBounds.spanW != st.layout.spanW || st.camBounds.spanH != st.layout.spanH {
		t.Fatalf("camera bounds %v×%v did not follow the landed layout %v×%v", st.camBounds.spanW, st.camBounds.spanH, st.layout.spanW, st.layout.spanH)
	}
}

// A topology change while a layout computes supersedes it: the stale result
// never lands, nodes already placed keep their places in the interim, and
// only the latest layout is committed.
func TestPluginGraphForceLayoutSupersededByTopologyChange(t *testing.T) {
	gate := holdGraphLayouts(t)
	n := 2 * asyncForceLayoutMinNodes
	cur := asyncGraph("/g", n)
	form := newBlockForm()
	rev := ggui.State(0)
	p := graphProbe(t, form, func() *protocol.UiNode { return cur }, rev)

	p.Frame()
	first := gate.nextJob(t)
	st := form.graphState("/g")
	interim := st.layout

	cur = asyncGraph("/g", n+5)
	signal.Update(rev, func(x int) int { return x + 1 })
	p.Frame()
	second := gate.nextJob(t)
	if first.ctx.Err() == nil {
		t.Fatal("superseded layout was not cancelled")
	}
	for id, pt := range interim.pos {
		if got := st.layout.pos[id]; got != pt {
			t.Fatalf("known node %s moved from %v to %v in the interim", id, pt, got)
		}
	}
	if len(st.layout.pos) != n+5 {
		t.Fatalf("interim layout placed %d of %d nodes", len(st.layout.pos), n+5)
	}

	// Let the stale job finish: its result must be dropped.
	first.finish()
	for range 10 {
		p.Frame()
		time.Sleep(time.Millisecond)
	}
	if !st.layoutPending() || len(st.layout.pos) != n+5 {
		t.Fatalf("stale layout landed: pending=%v nodes=%d", st.layoutPending(), len(st.layout.pos))
	}

	second.finish()
	if !p.WaitFor(func() bool { return !st.layoutPending() }, 5*time.Second) {
		t.Fatal("latest layout never landed")
	}
	assertLayoutMatches(t, st.layout, computeGraphLayoutWithMode(cur.GetGraphNodes(), cur.GetGraphEdges(), graphLayoutForce, nil, false))
}

// Closing a form cancels its graphs' layouts in flight: nothing lands after,
// and the state lays out again when drawn anew.
func TestPluginGraphFormCloseCancelsForceLayout(t *testing.T) {
	gate := holdGraphLayouts(t)
	graph := asyncGraph("/g", 2*asyncForceLayoutMinNodes)
	form := newBlockForm()
	rev := ggui.State(0)
	p := graphProbe(t, form, func() *protocol.UiNode { return graph }, rev)

	p.Frame()
	job := gate.nextJob(t)
	st := form.graphState("/g")
	interim := st.layout

	form.Close()
	if job.ctx.Err() == nil || st.layoutPending() {
		t.Fatalf("Close left the layout running: ctxErr=%v pending=%v", job.ctx.Err(), st.layoutPending())
	}
	job.finish()
	for range 10 {
		p.Frame()
		time.Sleep(time.Millisecond)
	}
	assertLayoutMatches(t, st.layout, interim)

	// Closing is not terminal: the same graph drawn again lays out anew.
	signal.Update(rev, func(x int) int { return x + 1 })
	p.Frame()
	gate.nextJob(t).finish()
	if !p.WaitFor(func() bool { return !st.layoutPending() }, 5*time.Second) {
		t.Fatal("layout after Close never landed")
	}
	assertLayoutMatches(t, st.layout, computeGraphLayoutWithMode(graph.GetGraphNodes(), graph.GetGraphEdges(), graphLayoutForce, nil, false))
}

// A layout landing under a drag keeps the camera still and the dragged
// node where the pointer holds it.
func TestPluginGraphForceLayoutLandingMidDragKeepsCameraAndPin(t *testing.T) {
	gate := holdGraphLayouts(t)
	graph := asyncGraph("/g", 2*asyncForceLayoutMinNodes)
	form := newBlockForm()
	rev := ggui.State(0)
	p := graphProbe(t, form, func() *protocol.UiNode { return graph }, rev)

	p.Frame()
	job := gate.nextJob(t)
	st := form.graphState("/g")
	cam := st.camBounds
	held := ggui.Pt(123, -45)
	st.draggingID = "n3"
	st.pinnedPos["n3"] = held
	st.layout.pos["n3"] = held

	job.finish()
	if !p.WaitFor(func() bool { return !st.layoutPending() }, 5*time.Second) {
		t.Fatal("background layout never landed")
	}
	if st.camBounds.spanW != cam.spanW || st.camBounds.centerX != cam.centerX || st.camBounds.centerY != cam.centerY {
		t.Fatalf("camera bounds moved under a drag: %+v -> %+v", cam, st.camBounds)
	}
	if got := st.layout.pos["n3"]; got != held {
		t.Fatalf("dragged node moved to %v, want %v", got, held)
	}
}

// Rapid topology changes with real workers settle on the last topology's
// layout, with no data race between the workers and the UI goroutine.
func TestPluginGraphForceLayoutRapidTopologyChanges(t *testing.T) {
	cur := asyncGraph("/g", asyncForceLayoutMinNodes)
	form := newBlockForm()
	rev := ggui.State(0)
	p := graphProbe(t, form, func() *protocol.UiNode { return cur }, rev)
	for i := range 20 {
		cur = asyncGraph("/g", asyncForceLayoutMinNodes+i)
		signal.Update(rev, func(x int) int { return x + 1 })
		p.Frame()
	}
	st := form.graphState("/g")
	if !p.WaitFor(func() bool { return !st.layoutPending() }, 10*time.Second) {
		t.Fatal("layouts never settled")
	}
	assertLayoutMatches(t, st.layout, computeGraphLayoutWithMode(cur.GetGraphNodes(), cur.GetGraphEdges(), graphLayoutForce, nil, false))
}

// Small graphs and the cheap layouts stay synchronous: their first frame is
// final, with no interim layout to flash.
func TestPluginGraphSmallOrNonForceLayoutIsImmediate(t *testing.T) {
	gate := holdGraphLayouts(t)
	small := asyncGraph("/small", asyncForceLayoutMinNodes-1)
	hier := asyncGraph("/hier", 3*asyncForceLayoutMinNodes)
	hier.GraphLayout = graphLayoutHierarchy
	form := newBlockForm()
	for _, g := range []*protocol.UiNode{small, hier} {
		p := graphProbe(t, form, func() *protocol.UiNode { return g }, ggui.State(0))
		p.Frame()
		st := form.graphState(g.GetId())
		if st.layoutPending() {
			t.Fatalf("%s went to a worker", g.GetId())
		}
		assertLayoutMatches(t, st.layout, computeGraphLayoutWithMode(g.GetGraphNodes(), g.GetGraphEdges(), g.GetGraphLayout(), nil, false))
	}
	select {
	case <-gate.started:
		t.Fatal("a synchronous layout started a worker")
	default:
	}
}

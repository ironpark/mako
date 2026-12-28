package gui

import (
	"errors"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// stopRig is a window whose daemon answers each stop of a turn with stopped's
// next, and each move with answers' next: nil for done.
type stopRig struct {
	m       *model
	p       *ggui.Probe
	stops   chan string
	stopped chan error
	asked   chan *protocol.SwitchSessionAgent
	answers chan error
	now     time.Time
}

func newStopRig(t *testing.T, sessions ...*protocol.SessionInfo) *stopRig {
	t.Helper()
	useEnglish(t)
	r := &stopRig{stops: make(chan string, 16), stopped: make(chan error, 16), asked: make(chan *protocol.SwitchSessionAgent, 16), answers: make(chan error, 16), now: time.Now().Add(time.Hour)}
	reply := func(s *transport.Stream, id string, err error, ok func()) {
		if err == nil {
			ok()
			return
		}
		e := &protocol.Error{Message: err.Error()}
		if protocol.HasCode(err, protocol.CodeBusy) {
			e.Code = protocol.CodeBusy
		}
		_ = s.Send(protocol.TypeError, id, e)
	}
	r.m, _ = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		switch env.Type() {
		case protocol.TypeSend, protocol.TypeOMPAction:
			go func() {
				r.stops <- string(env.Type())
				reply(s, env.GetId(), <-r.stopped, func() { _ = s.Send(protocol.TypeSessionInfo, env.GetId(), idleIn("bee", "/w/from")) })
			}()
		case protocol.TypeSwitchSessionAgent:
			req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
			go func() {
				r.asked <- req
				reply(s, env.GetId(), <-r.answers, func() {
					_ = s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{Session: idleIn(req.GetSessionId(), req.GetProject())})
				})
			}()
		default:
			return false
		}
		return true
	})
	signal.Set(r.m.sessions.Sessions, sessions)
	r.p = newShortcutsProbe(t, r.m)
	r.m.post = r.p.Post
	t.Cleanup(func() { r.m.post = nil })
	probeUntil(t, r.p, "the daemon", r.m.link.isLinked)
	return r
}

func (r *stopRig) status(st protocol.AgentStatus) {
	r.m.editSession("bee", func(s *protocol.SessionInfo) { s.Status = st })
}

func (r *stopRig) check() { r.now = r.now.Add(2 * time.Minute); r.m.checkMoves(r.now); r.p.Frame() }

func (r *stopRig) settle() {
	for range 40 {
		r.p.Frame()
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *stopRig) request(t *testing.T) *protocol.SwitchSessionAgent {
	t.Helper()
	probeUntil(t, r.p, "a request", func() bool { return len(r.asked) > 0 })
	return <-r.asked
}

func folder(path string) sessionGroup {
	return sessionGroup{Key: dirKey("local", path), NodeID: "local", Project: path}
}

func workingBee() *protocol.SessionInfo {
	bee := idleIn("bee", "/w/from")
	bee.Status = protocol.AgentWorking
	return bee
}

// A menu left open offers Move now for the move it was opened on: once that is
// gone, or another has taken its place, it stops nothing.
func TestMoveNowInAnOpenMenu(t *testing.T) {
	for name, since := range map[string]func(m *model){
		"cancelled": func(m *model) { m.cancelMove("bee") },
		"replaced":  func(m *model) { m.moveSession("bee", folder("/w/other")) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t, workingBee())
			r.stopped <- nil
			r.m.moveSession("bee", folder("/w/dest"))
			menu := ggui.ProbeBuilder(func() ggui.Widget { return sessionMenu(r.m, widget.Text("bee"), "bee", "bee", false) }, ggui.Sz(500, 600))
			defer menu.Close()
			menu.Frame()
			menu.ClickButton(ggui.Pt(10, 10), ggui.MouseButtonRight)
			for range 3 {
				menu.Frame()
			}
			item, ok := menu.Semantics().Find(ggui.RoleMenuItem, "Move now")
			if !ok {
				t.Fatalf("no Move now:\n%s", menu.Semantics())
			}
			since(r.m)
			menu.Click(item.Rect.Center())
			menu.Frame()
			r.settle()
			if len(r.stops) != 0 {
				t.Fatal("stopped the turn")
			}
		})
	}
}

// An agent whose turn Move now did not stop is not told that it did.
func TestMoveNowThatDidNotStop(t *testing.T) {
	for _, tt := range []struct {
		name         string
		redrop, ends bool
		omp          bool
	}{
		{name: "dropped elsewhere meanwhile", redrop: true},
		{name: "done by itself meanwhile", ends: true},
		{name: "OMP", omp: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bee := workingBee()
			if tt.omp {
				bee.Agent, bee.Caps = "omp", protocol.CapOMPRPC
			}
			r := newStopRig(t, bee)
			if tt.omp {
				r.m.sessions.setConnected(&protocol.Node{Id: "local", Source: "self", Revision: protocol.Revision})
				if !r.m.ompRPCControls("bee") {
					t.Fatal("not controlled over RPC")
				}
			}
			r.m.moveSession("bee", folder("/w/dest"))
			r.m.moveNow(r.m.moveOf("bee"))
			probeUntil(t, r.p, "the stop", func() bool { return len(r.stops) == 1 })
			if tt.redrop {
				r.m.moveSession("bee", folder("/w/other"))
			}
			if tt.ends {
				r.status(protocol.AgentIdle)
				r.check()
			}
			r.stopped <- errors.New("not connected")
			r.settle()
			r.status(protocol.AgentIdle)
			r.check()
			r.check()
			if req := r.request(t); req.GetNote() != "" {
				t.Fatalf("never stopped, it is told %q", req.GetNote())
			}
		})
	}
}

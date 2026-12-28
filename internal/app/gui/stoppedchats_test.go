package gui

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// polledDaemon is a daemon whose sessions a window polls, with the chats that
// leads closed on it.
type polledDaemon struct {
	mu       sync.Mutex
	sessions []*protocol.SessionInfo
	stopped  []*protocol.StoppedChat
	reopened []string
}

func (d *polledDaemon) edit(change func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change()
}

func newPolledRig(t *testing.T, sessions ...*protocol.SessionInfo) (*teamRig, *polledDaemon) {
	t.Helper()
	useEnglish(t)
	d := &polledDaemon{sessions: sessions}
	r := &teamRig{}
	r.model, _ = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		switch env.Type() {
		case protocol.TypeListNodes:
			return s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: []*protocol.Node{
				{Id: "local", Name: "local", Source: "self", Revision: protocol.Revision, StoppedChats: uint32(len(d.stopped))},
			}}) == nil
		case protocol.TypeListSess:
			return s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: d.sessions}) == nil
		case protocol.TypeTakeStoppedChats:
			chats := d.stopped
			d.stopped = nil
			return s.Send(protocol.TypeStoppedChats, env.GetId(), &protocol.StoppedChats{Chats: chats}) == nil
		case protocol.TypeResumeSession:
			if !env.GetResumeSession().GetReopen() {
				return false
			}
			back := idleIn(env.GetResumeSession().GetSessionId(), "/w/a")
			d.reopened, d.sessions = append(d.reopened, back.GetId()), append(d.sessions, back)
			return s.Send(protocol.TypeSessionInfo, env.GetId(), back) == nil
		case protocol.TypeHello:
			return false
		}
		return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unknown", Code: protocol.CodeUnsupported}) == nil
	})
	r.setAgentView(func(p *prefs) {
		p.AgentSort, p.AgentCompact, p.AgentGroup, p.AgentOrder = agentSortManual, true, agentGroupNone, sessionIDs(sessions)
	})
	r.shows(t)
	return r, d
}

// A chat that its lead closed is told of once, by which lead, and the notice
// reopens it.
func TestAChatALeadClosedIsToldOfOnce(t *testing.T) {
	r, d := newPolledRig(t, idleIn("ant", "/w/a"))
	d.edit(func() {
		d.stopped = []*protocol.StoppedChat{{
			Session: &protocol.SessionInfo{Id: "bee", NodeId: "local", Agent: "claude", Title: "Fix the build", Project: "/w/a", State: protocol.StateStopped},
			Lead:    &protocol.SessionInfo{Id: "gone", NodeId: "local", Agent: "claude", Name: "Boss"},
		}}
	})
	const notice = "Boss closed the chat Fix the build"
	shown := func() int { return strings.Count(r.p.Semantics().String(), notice) }
	r.poll(t.Context())
	r.until(t, "the notice", func() bool { return shown() > 0 })
	once := shown()
	r.poll(t.Context())
	r.p.Frame()
	if n := shown(); n != once {
		t.Fatalf("told again: in %d places, and %d before", n, once)
	}
	r.p.Tap("Reopen")
	r.until(t, "bee back", func() bool { _, ok := r.session("bee"); return ok })
	d.edit(func() {
		if !slices.Equal(d.reopened, []string{"bee"}) {
			t.Errorf("reopened %v", d.reopened)
		}
	})
}

// A lead that changed elsewhere, as in another window, shows at the next poll:
// in the teams, their order, and the space an agent is kept in with its lead.
func TestAPollFollowsALeadChangedElsewhere(t *testing.T) {
	r, d := newPolledRig(t, inFolder("ant", "bee", "cat")...)
	polls := func(when string, rows []string, lead string, space int) {
		t.Helper()
		r.poll(t.Context())
		r.until(t, when, func() bool { _, ok := r.session("cat"); return ok && r.teams()["cat"] == lead })
		r.want(t, when, rows...)
		cat, _ := r.session("cat")
		if got := r.whereabouts().of(cat); got != space || cat.GetJoined() != (lead != "") {
			t.Fatalf("%s: cat is in space %d, joined %v, want space %d", when, got, cat.GetJoined(), space)
		}
	}
	leads := func(lead string) {
		d.edit(func() {
			cat := proto.CloneOf(d.sessions[2])
			cat.ParentSessionId, cat.Joined = lead, lead != ""
			d.sessions = append(slices.Clone(d.sessions[:2]), cat)
		})
	}
	signal.Set(r.Spaces, spaceList{Spaces: []space{{ID: "first"}, {ID: "kept", Sessions: []string{shared.SessionKey("local", "ant")}}}})
	r.setSpace(allSpace)
	polls("in no team", []string{"ant", "bee", "cat"}, "", 1)
	leads("ant")
	polls("joined", []string{"ant", "cat", "bee"}, "ant", 2)
	leads("bee")
	polls("in another", []string{"ant", "bee", "cat"}, "bee", 1)
	leads("ant")
	polls("back", []string{"ant", "cat", "bee"}, "ant", 2)
	leads("")
	polls("left", []string{"ant", "bee", "cat"}, "", 1)
}

package daemon

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// linkedDaemon is a daemon whose workspace is kept, with two agents of one
// project and one of another.
func linkedDaemon(t *testing.T) (d *Daemon, a, a2, b *session.Session) {
	t.Helper()
	d, a = projectMCPDaemon(t)
	dir := t.TempDir()
	if _, err := d.workspace.load(dir, d.config().NodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.links.load(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.links.closeAndWait)
	return d, a, openClaude(t, d, a.Info().GetProject()), openClaude(t, d, t.TempDir())
}

// writeTo sends text and returns the state it is in.
func writeTo(t *testing.T, d *Daemon, from, to *session.Session, text string) agentMessage {
	t.Helper()
	msg, err := d.sendAgentMessage(t.Context(), d.projectAgents.peer(from.ID()), to.ID(), text)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func answerCard(t *testing.T, d *Daemon, s *session.Session, decision, option, message string) {
	t.Helper()
	card := s.Info().GetApproval()
	if kind := card.GetKind(); kind != protocol.ToolProjectMessage && kind != protocol.ToolProjectStart {
		t.Fatalf("%s shows %v", s.ID(), card)
	}
	err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{SessionId: s.ID(), ApprovalId: card.GetId(), Decision: decision, Option: option, Message: message}, true)
	if err != nil {
		t.Fatal(err)
	}
	d.links.work.Wait()
	if s.Info().GetApproval() != nil {
		t.Fatal("the card stays once answered")
	}
}

// inbox is what waits for s, its notes apart.
func inbox(d *Daemon, s *session.Session) (texts, notes []string) {
	msgs, _ := d.projectAgents.messages.pending(s.ID())
	for _, m := range msgs {
		if m.Note {
			notes = append(notes, m.Text)
		} else {
			texts = append(texts, m.Text)
		}
	}
	return texts, notes
}

// A session is asked of once for a project, whatever it sends there meanwhile;
// allowed, all of it goes, and the other project answers without asking.
func TestAMessageToAnotherProjectWaitsForTheUser(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	first := writeTo(t, d, a, b, "one")
	seen := a.Info().GetApproval()
	if first.State != messageHeld || first.ApprovalID != seen.GetId() || first.ID != 0 {
		t.Fatalf("held as %+v", first)
	}
	if got := a.Info().GetStatus(); got == protocol.AgentWaiting {
		t.Error("the agent counts as waiting on a card it goes on beside")
	}
	writeTo(t, d, a, b, "two")
	if texts, _ := inbox(d, b); len(texts) > 0 {
		t.Fatalf("delivered before the user allowed it: %q", texts)
	}
	// The user answers what they saw, or nothing.
	if err := d.answerApproval(t.Context(), a, &protocol.AnswerApproval{SessionId: a.ID(), ApprovalId: seen.GetId(), Decision: protocol.DecisionAllow}, false); err == nil {
		t.Fatal("an answer to the card as it was let a later message through")
	}
	var in linkCardInput
	if err := json.Unmarshal([]byte(a.Info().GetApproval().GetInput()), &in); err != nil || len(in.Messages) != 2 {
		t.Fatalf("the card says %+v, %v", in, err)
	}
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	if texts, _ := inbox(d, b); !slices.Equal(texts, []string{"one", "two"}) {
		t.Fatalf("delivered %q", texts)
	}
	if _, notes := inbox(d, a); len(notes) != 1 || !strings.Contains(notes[0], "were sent") {
		t.Errorf("the sender is told %q", notes)
	}
	for _, m := range []agentMessage{writeTo(t, d, a, b, "three"), writeTo(t, d, b, a, "answer")} {
		if m.State == messageHeld {
			t.Errorf("%s asks again", m.From)
		}
	}
	// The session was allowed, not its project.
	if m := writeTo(t, d, a2, b, "me too"); m.State != messageHeld {
		t.Error("another session goes by the answer for the first")
	}
	// To write to is all it may.
	peer := d.projectAgents.peer(a.ID())
	if d.reachable(d.projectScope(a.Info()), a.ID(), b.Info()) || d.readable(d.projectScope(a.Info()), a.ID(), b.Info()) {
		t.Error("the agent watches or reads one of another project")
	}
	if _, err := d.stopProjectAgent(t.Context(), peer, b.ID()); err == nil {
		t.Error("the agent stops one of another project")
	}
}

func TestADeclinedMessageIsNotSent(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	card := a.Info().GetApproval().GetId()
	for _, r := range []*protocol.AnswerApproval{
		{Decision: protocol.DecisionAllow, External: true},
		{Decision: protocol.DecisionTerminal},
		{Decision: protocol.DecisionAllow, Option: "forever"},
	} {
		r.SessionId, r.ApprovalId = a.ID(), card
		if err := d.answerApproval(t.Context(), a, r, false); err == nil || a.Info().GetApproval().GetId() != card {
			t.Fatalf("answered by %v", r)
		}
	}
	answerCard(t, d, a, protocol.DecisionDeny, "", "ask me first")
	if texts, _ := inbox(d, b); len(texts) > 0 {
		t.Fatalf("delivered %q", texts)
	}
	if _, notes := inbox(d, a); len(notes) != 1 || !strings.Contains(notes[0], "ask me first") {
		t.Errorf("the sender is told %q", notes)
	}
	if m := writeTo(t, d, a, b, "again"); m.State != messageHeld {
		t.Error("a declined session is not asked of again")
	}
}

// Allowing the projects settles what every session of the two asks, and taking
// the pair back ends what any session was allowed and what no agent has yet.
func TestTheUserAllowsAndTakesBackAPair(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	writeTo(t, d, a, b, "from a")
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	writeTo(t, d, a2, b, "from a2")
	writeTo(t, d, b, a2, "from b")
	answerCard(t, d, a2, protocol.DecisionAllow, linkAllowAlways, "")
	if b.Info().GetApproval() != nil {
		t.Error("the other project is still asked of")
	}
	if texts, _ := inbox(d, b); !slices.Equal(texts, []string{"from a", "from a2"}) {
		t.Fatalf("delivered %q", texts)
	}
	st := d.workspace.get(false).GetState()
	pairs := workspace.MessageLinks(st)
	if len(pairs) != 1 {
		t.Fatalf("pairs %q", pairs)
	}
	key := workspace.MessageLink(pairs[0][0], pairs[0][1])
	other := workspace.MessageLink("x", "y")
	edit := &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
		key: {RemovedAt: &protocol.HLC{Logical: 1}}, other: {AddedAt: &protocol.HLC{Logical: 1}},
	}}
	onlyUnlinks(edit)
	if _, err := d.workspace.edit(edit); err != nil {
		t.Fatal(err)
	}
	d.workspaceChanged()
	if st := d.workspace.get(false).GetState(); len(workspace.MessageLinks(st)) > 0 {
		t.Fatalf("a front-end's edit leaves %q", workspace.MessageLinks(st))
	}
	if texts, _ := inbox(d, b); len(texts) > 0 {
		t.Errorf("still delivers %q", texts)
	}
	for _, from := range []*session.Session{a, a2} {
		if m := writeTo(t, d, from, b, "more"); m.State != messageHeld {
			t.Errorf("%s still writes there", from.ID())
		}
	}
	// Allowed again, it holds again.
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	if m := writeTo(t, d, a, b, "more"); m.State == messageHeld {
		t.Error("an answer after the pair was taken back does not hold")
	}
}

// What is asked is asked again once the session runs, under this daemon or the
// next, until the user answers or the session is deleted.
func TestARequestStandsAsLongAsItsSession(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	writeTo(t, d, a2, b, "two")
	a2.ClearDetachedApproval(a2.Info().GetApproval().GetId()) // as its program ends
	nextDaemon(t, d)
	d.resumeLinks()
	if a2.Info().GetApproval() != nil || len(d.links.get().Asks) != 1 {
		t.Fatalf("with its session away, %+v is asked", d.links.get().Asks)
	}
	d.showLinkAsks(a2)
	d.showLinkAsks(a2)
	answerCard(t, d, a2, protocol.DecisionAllow, "", "")
	if texts, _ := inbox(d, b); !slices.Equal(texts, []string{"one", "two"}) {
		t.Fatalf("delivered %q", texts)
	}
	d.links.forget(a.ID())
	d.links.forget(a2.ID())
	if held := d.links.get(); len(held.Grants)+len(held.Asks) > 0 {
		t.Errorf("deleted sessions leave %+v", held)
	}
}

// nextDaemon has d go by what it has on disk.
func nextDaemon(t *testing.T, d *Daemon) {
	t.Helper()
	var kept agentLinks
	if _, err := kept.load(filepath.Dir(d.links.path)); err != nil {
		t.Fatal(err)
	}
	d.links.mu.Lock()
	d.links.data, d.links.settled = kept.data, nil
	d.links.mu.Unlock()
}

// What the user allowed is sent though the daemon ends amid it, and no more of
// it than is left.
func TestAllowedMessagesOutliveTheDaemon(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	writeTo(t, d, a, b, "two")
	d.links.closeAndWait() // it sends no more
	card := a.Info().GetApproval()
	if err := d.answerApproval(t.Context(), a, &protocol.AnswerApproval{SessionId: a.ID(), ApprovalId: card.GetId(), Decision: protocol.DecisionAllow}, true); err != nil {
		t.Fatal(err)
	}
	if texts, _ := inbox(d, b); len(texts) > 0 {
		t.Fatalf("sent %q by a daemon that ends", texts)
	}
	nextDaemon(t, d)
	d.links.closing = false
	d.resumeLinks()
	d.links.work.Wait()
	if texts, _ := inbox(d, b); !slices.Equal(texts, []string{"one", "two"}) {
		t.Errorf("the next daemon sent %q", texts)
	}
	if asks := d.links.get().Asks; len(asks) > 0 {
		t.Errorf("%+v is left once sent", asks)
	}
}

// A card is answered on the session it is of.
func TestACardIsAnsweredOnItsSession(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	card := a.Info().GetApproval()
	if err := d.answerLinkAsk(a2, &protocol.AnswerApproval{ApprovalId: card.GetId(), Decision: protocol.DecisionAllow}); err == nil {
		t.Error("another session's answer was taken")
	}
	if a.Info().GetApproval().GetId() != card.GetId() {
		t.Error("the card is gone")
	}
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
}

// Messages sent at once, while the user answers, are each sent or asked of, and
// the card on the session is one that can be answered.
func TestRequestsAndCardsAgree(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	peer := d.projectAgents.peer(a.ID())
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if i%4 == 3 {
				id := a.Info().GetApproval().GetId()
				_ = d.answerApproval(t.Context(), a, &protocol.AnswerApproval{SessionId: a.ID(), ApprovalId: id, Decision: protocol.DecisionDeny}, true)
				return
			}
			if _, err := d.sendAgentMessage(t.Context(), peer, b.ID(), "hello"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	asks, card := d.links.get().Asks, a.Info().GetApproval()
	if len(asks) > 1 || (len(asks) == 1) != (card != nil) || card != nil && asks[0].ID != card.GetId() {
		t.Fatalf("the session shows %v of %+v", card, asks)
	}
}

// The user reads all that goes.
func TestTheCardHasTheMessagesWhole(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	long := strings.Repeat("long ", maxAgentMessage/5)
	writeTo(t, d, a, b, long)
	var in linkCardInput
	if err := json.Unmarshal([]byte(a.Info().GetApproval().GetInput()), &in); err != nil || in.Messages[0].Text != strings.TrimSpace(long) && in.Messages[0].Text != long {
		t.Fatalf("the card has %d bytes of %d, %v", len(in.Messages[0].Text), len(long), err)
	}
	peer := d.projectAgents.peer(a.ID())
	writeTo(t, d, a, b, long)
	if _, err := d.sendAgentMessage(t.Context(), peer, b.ID(), long); !errors.Is(err, errLinkAsksFull) {
		t.Errorf("past %d bytes: %v", maxHeldBytes, err)
	}
}

// Whichever way a message is read, one whose permission was taken back is not
// given, however soon; and one already being given is not withdrawn.
func TestATakenBackMessageIsNotGiven(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowAlways, "")
	messages, peer := &d.projectAgents.messages, d.projectAgents.peer(b.ID())
	peer.delivery.mu.Lock() // as what gives an agent its messages does
	defer peer.delivery.mu.Unlock()
	batch, _ := messages.pending(b.ID())
	if len(batch) != 1 || !messages.hand(b.ID(), batch) {
		t.Fatalf("%+v is not given", batch)
	}
	takeBack := func(settle bool) {
		t.Helper()
		key := workspace.MessageLink(d.linkKey(d.projectScope(a.Info())), d.linkKey(d.projectScope(b.Info())))
		if _, err := d.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{key: {RemovedAt: &protocol.HLC{Logical: 1}}}}); err != nil {
			t.Fatal(err)
		}
		if settle {
			d.workspaceChanged()
		}
	}
	takeBack(true)
	if err := messages.delivered(b.ID(), batch[0].ID); err != nil {
		t.Fatal(err)
	}
	messages.handed(b.ID())
	history := func() []agentMessage {
		t.Helper()
		got, err := d.readAgentMessages(t.Context(), peer, readMessagesArgs{IncludeHistory: true})
		if err != nil {
			t.Fatal(err)
		}
		return got.Messages
	}
	if got := history(); len(got) != 1 || got[0].State != "delivered" || got[0].Link != nil {
		t.Fatalf("one given amid is kept as %+v", got)
	}

	writeTo(t, d, a, b, "two")
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	batch, _ = messages.pending(b.ID())
	takeBack(false) // and nothing has gone by it yet
	if waiting, _ := messages.pending(b.ID()); len(waiting) > 0 || messages.hand(b.ID(), batch) {
		t.Errorf("%+v is given still", waiting)
	}
	if got, err := d.readAgentMessages(t.Context(), peer, readMessagesArgs{}); err != nil || len(got.Messages) > 0 {
		t.Errorf("read_messages has %+v, %v", got.Messages, err)
	}
	if got := history(); len(got) != 1 {
		t.Errorf("the history has %+v", got)
	}
	sent, err := d.readAgentMessages(t.Context(), d.projectAgents.peer(a.ID()), readMessagesArgs{IncludeSent: true, State: "withdrawn"})
	if err != nil || len(sent.Messages) != 1 || sent.Messages[0].Text != "two" {
		t.Errorf("the sender finds %+v, %v", sent.Messages, err)
	}
}

// Closing a session takes nothing back: what it was allowed to send arrives.
func TestAClosedSessionsMessagesArrive(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	d.links.forget(a.ID())
	d.settleLinks()
	if texts, _ := inbox(d, b); !slices.Equal(texts, []string{"one"}) {
		t.Errorf("%q is left", texts)
	}
}

// A front-end takes back pairs, and writes nothing else.
func TestOnlyPairsAreTakenBack(t *testing.T) {
	at := &protocol.HLC{Logical: 1}
	good := workspace.MessageLink("b", "a")
	edit := &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
		good: {RemovedAt: at, AddedAt: at}, "message\x00b\x00a": {RemovedAt: at}, "junk": {RemovedAt: at}, "message\x00a": {RemovedAt: at},
		"message\x00a\x00b\x00c": {RemovedAt: at}, workspace.MessageLink("c", "d"): {AddedAt: at},
	}}
	onlyUnlinks(edit)
	if len(edit.AgentLinks) != 1 || edit.AgentLinks[good].GetAddedAt() != nil || edit.AgentLinks[good].GetRemovedAt() == nil {
		t.Errorf("leaves %v", edit.AgentLinks)
	}
}

// All an agent is told of another project's is who takes messages there: a
// name made up of what the agent works on would tell of that.
func TestOtherProjectsTellLittle(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	if err := d.storeSessions().SetTitles(b.ID(), func(m *sessionstore.Meta) bool {
		m.Name, m.AutoNamed = "Fix the secret thing", true
		return true
	}); !err {
		t.Fatal("not named")
	}
	peer := d.projectAgents.peer(a.ID())
	list := func() []otherProject {
		t.Helper()
		out, err := d.listProjectAgents(peer, listAgentsArgs{OtherProjects: true})
		if err != nil {
			t.Fatal(err)
		}
		return out.Others
	}
	others := list()
	if len(others) != 1 || others[0].Allowed || len(others[0].Agents) != 1 {
		t.Fatalf("other projects: %+v", others)
	}
	raw, _ := json.Marshal(others[0].Agents[0])
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	if keys := slices.Sorted(maps.Keys(fields)); !slices.Equal(keys, []string{"agent", "id", "messaging"}) {
		t.Errorf("tells %s", raw)
	}
	if strings.Contains(string(raw), a2.ID()) {
		t.Error("lists its own project among the others")
	}
	if out, _ := d.listProjectAgents(peer, listAgentsArgs{}); out.Others != nil {
		t.Error("lists other projects unasked")
	}
}

// A sandboxed agent is told of no other project, and asks for none.
func TestASandboxedAgentAsksForNoOtherProject(t *testing.T) {
	d := meshDaemon(t, "node")
	here, there := t.TempDir(), t.TempDir()
	for _, rec := range []sessionstore.Record{
		{ID: "boxed", Def: sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace, Request: &protocol.OpenSession{Project: here}}},
		{ID: "boxed2", Def: sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace, Request: &protocol.OpenSession{Project: there}}},
		{ID: "free", Def: sessionstore.Definition{Agent: "claude", Request: &protocol.OpenSession{Project: there}}},
	} {
		seedTestRecord(t, d, rec)
	}
	peer := &agentPeer{id: "boxed"}
	if _, err := d.sendAgentMessage(t.Context(), peer, "free", "hello"); err == nil {
		t.Error("a sandboxed agent writes to one outside")
	}
	// Nor to one in a sandbox as tight, of a project it is not told of.
	if info, ok := d.storeSessions().Info("boxed2", nil); !ok {
		t.Fatal("not kept")
	} else if _, err := d.askToMessage(peer, info, "hello"); !errors.Is(err, errSandboxReach) {
		t.Errorf("asks for another sandbox: %v", err)
	}
	if len(d.links.get().Asks) > 0 {
		t.Error("the user is asked for what the sandbox refuses")
	}
	if got := d.otherProjects(peer, "x"); got != nil {
		t.Errorf("told of %+v", got)
	}
}

// FuzzLinkPermissions holds the permissions two nodes that share a workspace
// keep to what the user last said of each pair and session: neither the order
// the nodes hear of it in, nor a grant for one session, lets another through.
func FuzzLinkPermissions(f *testing.F) {
	f.Add([]byte{0, 1, 12, 3, 24, 5})
	f.Add([]byte{1, 0, 4, 3, 2, 13, 3, 25})
	f.Add([]byte{128, 0, 130, 129, 2, 133, 144, 194})
	f.Add([]byte{48, 13, 50}) // taken back on a node whose clock no other has set
	f.Fuzz(func(t *testing.T, ops []byte) {
		sessions, projects := []string{"s0", "s1"}, []string{"p0", "p1", "p2"}
		nodes := [2]*Daemon{}
		for i := range nodes {
			nodes[i] = &Daemon{}
			nodes[i].log = slog.New(slog.DiscardHandler)
			if _, err := nodes[i].workspace.load(t.TempDir(), string(rune('a'+i))); err != nil {
				t.Fatal(err)
			}
		}
		// The model: pairs allowed for good, and grants by node. A pair to
		// message is the same either way, one to start agents is not.
		type pair struct {
			start bool
			a, b  string
		}
		type grant struct {
			session string
			start   bool
			a, b    string
		}
		pairOf := func(start bool, a, b string) pair {
			if start {
				return pair{start, a, b}
			}
			return pair{start, min(a, b), max(a, b)}
		}
		always := map[pair]bool{}
		granted := [2]map[grant]bool{{}, {}}
		share := func() {
			for i := range nodes {
				if _, err := nodes[1-i].workspace.merge(nodes[i].workspace.shared()); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, op := range ops[:min(len(ops), 24)] {
			at := int(op/4) % 2
			d, s, start := nodes[at], sessions[int(op/8)%2], op >= 128
			from := int(op/16) % 3
			a, b := projects[from], projects[(from+1+int(op/64)%2)%3]
			ask := linkAsk{Session: s, Project: a, Other: b}
			session := ""
			if start {
				ask.Start, session = &heldStart{}, linkAllowSession
			}
			switch op % 4 {
			case 0:
				if err := allowAsked(d, ask, linkAllowAlways); err != nil {
					t.Fatal(err)
				}
				always[pairOf(start, a, b)] = true
			case 1:
				if err := allowAsked(d, ask, session); err != nil {
					t.Fatal(err)
				}
				granted[at][grant{s, start, a, b}] = true
			case 2:
				edit := &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
					ask.key(): {RemovedAt: &protocol.HLC{Logical: 1}},
				}}
				if _, err := d.workspace.edit(edit); err != nil {
					t.Fatal(err)
				}
				delete(always, pairOf(start, a, b))
				for i := range granted {
					maps.DeleteFunc(granted[i], func(g grant, _ bool) bool {
						return pairOf(g.start, g.a, g.b) == pairOf(start, a, b)
					})
				}
			case 3:
				d.settleLinks()
			}
			share()
			for i, d := range nodes {
				for _, s := range sessions {
					for _, a := range projects {
						for _, b := range projects {
							if a == b {
								continue
							}
							want := always[pairOf(false, a, b)] || granted[i][grant{s, false, a, b}]
							if got := d.linked(s, a, "other", b); got != want {
								t.Fatalf("after %v node %d lets %s of %s write to %s: %v, want %v", ops, i, s, a, b, got, want)
							}
							if got := d.linked("other", b, s, a); got != want {
								t.Fatalf("after %v node %d lets %s answer %s of %s: %v, want %v", ops, i, b, s, a, got, want)
							}
							want = always[pairOf(true, a, b)] || granted[i][grant{s, true, a, b}]
							if got := d.mayStart(s, a, b); got != want {
								t.Fatalf("after %v node %d lets %s of %s start agents in %s: %v, want %v", ops, i, s, a, b, got, want)
							}
						}
					}
				}
			}
		}
	})
}

// allowAsked answers ask by option, as the user does on its card, and drops
// what it held.
func allowAsked(d *Daemon, ask linkAsk, option string) error {
	ask.ID = approvalID()
	if err := d.links.change(func(f *linksFile) error {
		f.Asks = append(f.Asks, ask)
		return nil
	}); err != nil {
		return err
	}
	if _, err := d.settleLinkAsk(cardOf(ask.Session), ask.ID, true, option); err != nil {
		return err
	}
	_, err := d.links.update(ask.ID, func(*linkAsk) bool { return false })
	return err
}

// cardOf is a session by its ID alone.
type cardOf string

func (c cardOf) ID() string                 { return string(c) }
func (cardOf) ClearDetachedApproval(string) {}

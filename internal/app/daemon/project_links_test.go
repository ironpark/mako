package daemon

import (
	"encoding/json"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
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
	if card.GetKind() != protocol.ToolProjectMessage {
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

// What is asked is asked again by the daemon after, and what was allowed holds.
func TestLinkAsksOutliveTheDaemon(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	writeTo(t, d, a, b, "one")
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
	writeTo(t, d, a2, b, "two")
	a2.ClearDetachedApproval(a2.Info().GetApproval().GetId())
	var kept agentLinks
	if _, err := kept.load(filepath.Dir(d.links.path)); err != nil {
		t.Fatal(err)
	}
	d.links.mu.Lock()
	d.links.data = kept.data
	d.links.mu.Unlock()
	d.restoreLinkAsks()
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
		{ID: "free", Def: sessionstore.Definition{Agent: "claude", Request: &protocol.OpenSession{Project: there}}},
	} {
		seedTestRecord(t, d, rec)
	}
	peer := &agentPeer{id: "boxed"}
	if _, err := d.sendAgentMessage(t.Context(), peer, "free", "hello"); err == nil {
		t.Error("a sandboxed agent writes to one outside")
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
		// The model: pairs allowed for good, and grants by node.
		always := map[[2]string]bool{}
		granted := [2]map[[3]string]bool{{}, {}}
		share := func() {
			for i := range nodes {
				if _, err := nodes[1-i].workspace.merge(nodes[i].workspace.shared()); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, op := range ops[:min(len(ops), 24)] {
			at := int(op/4) % 2
			d, s := nodes[at], sessions[int(op/8)%2]
			from := int(op/16) % 3
			a, b := projects[from], projects[(from+1+int(op/64)%2)%3]
			pair := [2]string{min(a, b), max(a, b)}
			ask := linkAsk{Session: s, Project: a, Other: b}
			switch op % 4 {
			case 0:
				if err := d.allowLink(ask, true); err != nil {
					t.Fatal(err)
				}
				always[pair] = true
			case 1:
				if err := d.allowLink(ask, false); err != nil {
					t.Fatal(err)
				}
				granted[at][[3]string{s, a, b}] = true
			case 2:
				edit := &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
					workspace.MessageLink(a, b): {RemovedAt: &protocol.HLC{Logical: 1}},
				}}
				if _, err := d.workspace.edit(edit); err != nil {
					t.Fatal(err)
				}
				delete(always, pair)
				for i := range granted {
					maps.DeleteFunc(granted[i], func(g [3]string, _ bool) bool {
						return [2]string{min(g[1], g[2]), max(g[1], g[2])} == pair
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
							want := always[[2]string{min(a, b), max(a, b)}] || granted[i][[3]string{s, a, b}]
							if got := d.linked(s, a, "other", b); got != want {
								t.Fatalf("after %v node %d lets %s of %s write to %s: %v, want %v", ops, i, s, a, b, got, want)
							}
							if got := d.linked("other", b, s, a); got != want {
								t.Fatalf("after %v node %d lets %s answer %s of %s: %v, want %v", ops, i, b, s, a, got, want)
							}
						}
					}
				}
			}
		}
	})
}

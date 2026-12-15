package gui

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSessionViewStateConnAndNodes(t *testing.T) {
	s := newSessionViewState(nil)
	self := &protocol.Node{Id: "local", Name: "Mac", Revision: 30}
	peer := &protocol.Node{Id: "remote", Name: "Linux", Revision: 25}

	s.setConnected(self)
	signal.Set(s.Nodes, []*protocol.Node{self, peer})

	if !s.onThisMachine("") || !s.onThisMachine("local") || s.onThisMachine("remote") {
		t.Fatalf("unexpected onThisMachine results for local/remote")
	}
	if got := s.remoteID("local"); got != "" {
		t.Fatalf("remoteID(local) = %q, want empty", got)
	}
	if got := s.remoteID("remote"); got != "remote" {
		t.Fatalf("remoteID(remote) = %q, want remote", got)
	}
	if n, ok := s.nodeInfo("remote"); !ok || n.GetName() != "Linux" {
		t.Fatalf("nodeInfo(remote) = %v, %v", n, ok)
	}
	if n := s.nodeAtOrSelf(""); n.GetId() != "local" {
		t.Fatalf("nodeAtOrSelf(\"\") = %q, want local", n.GetId())
	}
	if n := s.nodeAtOrSelf("missing"); n != nil {
		t.Fatalf("nodeAtOrSelf(missing) = %v, want nil", n)
	}

	s.noteConnError("temporary")
	if c := s.peekConn(); !c.OK || c.Self.GetId() != "local" || c.Err != "temporary" {
		t.Fatalf("noteConnError broke state: %+v", c)
	}
	s.clearConnError()
	if c := s.peekConn(); !c.OK || c.Self.GetId() != "local" || c.Err != "" {
		t.Fatalf("clearConnError did not clear Err: %+v", c)
	}
	s.setConnError("down")
	if c := s.peekConn(); c.OK || c.Err != "down" {
		t.Fatalf("setConnError = %+v", c)
	}
	s.resetConn()
	if c := s.peekConn(); c.OK || c.Err != "" || c.Self != nil {
		t.Fatalf("resetConn = %+v", c)
	}
}

func TestSessionViewStateSessionMutationsAndNodeHas(t *testing.T) {
	s := newSessionViewState(nil)
	self := &protocol.Node{Id: "n1", Revision: 30}
	peer := &protocol.Node{Id: "n2", Revision: 10}
	s.setConnected(self)
	signal.Set(s.Nodes, []*protocol.Node{self, peer})

	orig := &protocol.SessionInfo{Id: "s1", NodeId: "n1", Title: "first", State: protocol.StateRunning}
	s.appendIfMissing(orig)
	s.appendIfMissing(&protocol.SessionInfo{Id: "s1", NodeId: "n1", Title: "dup"})
	if len(s.peekList()) != 1 || s.peekList()[0].GetTitle() != "first" {
		t.Fatalf("appendIfMissing overwrote or duplicated: %+v", s.peekList())
	}
	if !s.isLive("s1") || !s.nodeHas("s1", 30) || s.nodeHas("s1", 31) {
		t.Fatalf("unexpected isLive/nodeHas for s1")
	}

	s.editSession("s1", func(info *protocol.SessionInfo) { info.Title = "edited" })
	if orig.GetTitle() != "first" {
		t.Fatalf("editSession mutated caller's original proto: %q", orig.GetTitle())
	}
	if got, ok := s.find("s1"); !ok || got.GetTitle() != "edited" {
		t.Fatalf("find(s1) after edit = %+v, %v", got, ok)
	}

	s.upsert(&protocol.SessionInfo{Id: "s2", NodeId: "n2", State: protocol.StateExited})
	if s.isLive("s2") || !s.nodeHas("s2", 10) || s.nodeHas("s2", 11) {
		t.Fatalf("unexpected isLive/nodeHas for exited s2")
	}
	s.upsert(&protocol.SessionInfo{Id: "s2", NodeId: "n2", State: protocol.StateRunning})
	if !s.isLive("s2") {
		t.Fatalf("upsert did not update s2 state")
	}
	s.removeSession("s1")
	if _, ok := s.find("s1"); ok {
		t.Fatalf("removeSession did not remove s1")
	}
}

func TestSessionViewStateRedialsAndAttachedOrder(t *testing.T) {
	s := newSessionViewState(nil)
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	if !s.redialDue("a", t0) {
		t.Fatal("first redial must be due immediately")
	}
	if s.redialDue("a", t0.Add(redialMin/2)) {
		t.Fatal("second redial before backoff elapsed must wait")
	}
	now := t0
	var delays []time.Duration
	for range 8 {
		now = s.redials["a"].next
		if !s.redialDue("a", now) {
			t.Fatal("redial at exact next deadline must be due")
		}
		delays = append(delays, s.redials["a"].delay)
	}
	if delays[0] != 2*redialMin || delays[len(delays)-1] != redialMax {
		t.Fatalf("unexpected backoff sequence: %v", delays)
	}
	s.heldUp("a", s.redials["a"].next.Add(redialMax-time.Second))
	if _, ok := s.redials["a"]; !ok {
		t.Fatal("heldUp cleared backoff before redialMax")
	}
	s.heldUp("a", s.redials["a"].next.Add(redialMax))
	if _, ok := s.redials["a"]; ok {
		t.Fatal("heldUp did not clear backoff at redialMax")
	}

	signal.Set(s.Attached, []string{"s0", "s1", "s2"})
	s.unmarkAttached("s1")
	s.restoreAttachedAt("s1", 1)
	if got := s.peekAttached(); !slices.Equal(got, []string{"s0", "s1", "s2"}) {
		t.Fatalf("restoreAttachedAt = %v, want [s0 s1 s2]", got)
	}
	s.restoreAttachedAt("s3", 99)
	if got := s.peekAttached(); !slices.Equal(got, []string{"s0", "s1", "s2", "s3"}) {
		t.Fatalf("restoreAttachedAt out-of-range = %v", got)
	}
}

func TestSessionViewStateOpenedKilledAndSubagentChains(t *testing.T) {
	s := newSessionViewState(nil)
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	localInfo := &protocol.SessionInfo{Id: "local-new", NodeId: "self"}
	remoteInfo := &protocol.SessionInfo{Id: "remote-new", NodeId: "peer"}
	s.noteOpened(localInfo, t0)
	s.noteOpened(remoteInfo, t0.Add(time.Second))

	// Stale poll started before open keeps both in deterministic (at, id) order.
	got := s.keepOpenedAt(nil, t0.Add(-time.Second), t0.Add(2*time.Second), "self")
	if len(got) != 2 || got[0].GetId() != "local-new" || got[1].GetId() != "remote-new" {
		t.Fatalf("stale poll keepOpenedAt = %+v", got)
	}

	// Authoritative local poll drops missing local session while keeping remote within linger.
	got = s.keepOpenedAt(nil, t0.Add(time.Millisecond), t0.Add(3*time.Second), "self")
	if len(got) != 1 || got[0].GetId() != "remote-new" {
		t.Fatalf("authoritative local poll keepOpenedAt = %+v", got)
	}

	// Killed session stays hidden across stale poll until killedLinger expires.
	signal.Set(s.Sessions, []*protocol.SessionInfo{{Id: "k1"}})
	s.markKilled("k1", t0)
	if len(s.peekList()) != 0 {
		t.Fatalf("markKilled did not remove k1 from Sessions")
	}
	if kept := s.dropKilled([]*protocol.SessionInfo{{Id: "k1"}}, t0.Add(time.Second)); len(kept) != 0 {
		t.Fatalf("dropKilled did not hide k1 within linger: %+v", kept)
	}
	if kept := s.dropKilled([]*protocol.SessionInfo{{Id: "k1"}}, t0.Add(killedLinger+time.Second)); len(kept) != 1 {
		t.Fatalf("dropKilled did not expire k1 after linger: %+v", kept)
	}

	// Multi-hop subagent parent chain lead -> mid -> leaf stays intact while leaf tab is open.
	s.noteSubagentParents([]*protocol.SessionInfo{
		{Id: "mid", NodeId: "peer", ParentSessionId: "lead"},
		{Id: "leaf", NodeId: "peer", ParentSessionId: "mid"},
		{Id: "orphan", NodeId: "peer", ParentSessionId: "other"},
	})
	s.pruneSubagentParents(nil, []string{"lead", "leaf"}, nil)
	if s.subagentParentID("leaf") != "mid" || s.subagentParentID("mid") != "lead" {
		t.Fatalf("multi-hop chain lost intermediate parent: %+v", s.subagentParents)
	}
	if s.subagentParentID("orphan") != "" {
		t.Fatalf("unreachable orphan parent was not pruned: %+v", s.subagentParents)
	}
}

func TestSessionViewStateNoticesSeeingHooksAndProjectAgents(t *testing.T) {
	s := newSessionViewState(nil)
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	if !s.shouldToastNotice("s1", t0, 1) {
		t.Fatal("first notice should toast")
	}
	if s.shouldToastNotice("s1", t0, 1) {
		t.Fatal("duplicate notice seq should not toast")
	}
	if !s.shouldToastNotice("s1", t0.Add(time.Minute), 1) {
		t.Fatal("restarted session should toast seq 1 again")
	}
	s.pruneToastedNotices([]*protocol.SessionInfo{{Id: "s1", State: protocol.StateExited}})
	if len(s.toastedNotices) != 0 {
		t.Fatalf("exited session notice was not pruned: %+v", s.toastedNotices)
	}

	if !s.beginSeeing("s1", 3) || s.beginSeeing("s1", 3) || s.beginSeeing("s1", 2) {
		t.Fatal("beginSeeing dedup failed")
	}
	s.cancelSeeing("s1", 2) // stale seq must not clear 3
	if s.beginSeeing("s1", 3) {
		t.Fatal("stale cancelSeeing cleared newer seq")
	}
	s.cancelSeeing("s1", 3)
	if !s.beginSeeing("s1", 3) {
		t.Fatal("matching cancelSeeing did not clear seq")
	}

	if !s.beginRepoHookCheck("k", t0, time.Minute) {
		t.Fatal("first repo hook check should proceed")
	}
	if s.beginRepoHookCheck("k", t0.Add(time.Second), time.Minute) {
		t.Fatal("in-flight repo hook check should be deduplicated")
	}
	s.finishRepoHookCheck("k", errors.New("offline"), t0.Add(2*time.Second))
	if !s.beginRepoHookCheck("k", t0.Add(3*time.Second), time.Minute) {
		t.Fatal("failed repo hook check should allow immediate retry")
	}
	s.finishRepoHookCheck("k", nil, t0.Add(4*time.Second))
	if s.beginRepoHookCheck("k", t0.Add(30*time.Second), time.Minute) {
		t.Fatal("succeeded repo hook check should respect cooldown")
	}

	rootA := fileRoot{Node: "n1", Path: "/repo/a"}
	gen1 := s.beginProjectAgents(rootA)
	if !s.isProjectAgentsBusy(rootA) {
		t.Fatal("rootA should be busy after beginProjectAgents")
	}
	s.failProjectAgents(rootA, "too old")
	// Stale RPC reply for gen1 must be ignored after failProjectAgents bumped gen.
	s.finishProjectAgents(gen1, rootA, &protocol.ProjectAgents{}, nil, t0)
	if v := signal.Peek(s.ProjectAgents); v.Err != "too old" || !v.Loaded {
		t.Fatalf("stale finishProjectAgents overwrote error state: %+v", v)
	}
}

func TestSessionViewStateForgetTabs(t *testing.T) {
	s := newSessionViewState(nil)
	id, _ := s.nextLaunch(newSession{Agent: "claude"})
	s.ensureChat("s1")
	s.ensureUsage("s1")
	s.setChatMode("s1", true)
	s.markAttached("s1")
	s.markAttached("s2")
	s.redialDue("s1", time.Now())

	s.forgetTabs(func(tab string) bool { return tab == "s1" || tab == id })

	if s.peekLaunch(id) != nil {
		t.Fatal("forgetTabs did not drop launch state")
	}
	if s.chatOf("s1") != nil || s.usageOf("s1") != nil {
		t.Fatal("forgetTabs did not drop chat/usage state")
	}
	if _, ok := s.redials["s1"]; ok {
		t.Fatal("forgetTabs did not drop redial state")
	}
	if _, ok := signal.Peek(s.ChatModes)["s1"]; ok {
		t.Fatal("forgetTabs did not drop ChatModes entry")
	}
	if got := s.peekAttached(); !slices.Equal(got, []string{"s2"}) {
		t.Fatalf("forgetTabs Attached = %v, want [s2]", got)
	}
}

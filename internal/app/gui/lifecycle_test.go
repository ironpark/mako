package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestKeepOpenedAtDropsFastExitingLocalSession(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	existing := &protocol.SessionInfo{Id: "s1", NodeId: "n1", Agent: "claude", State: protocol.StateRunning}
	localNew := &protocol.SessionInfo{Id: "s-local", NodeId: "n1", Agent: "codex", State: protocol.StateRunning}
	remoteNew := &protocol.SessionInfo{Id: "s-remote", NodeId: "n2", Agent: "codex", State: protocol.StateRunning}

	openedAt := time.Unix(5000, 0)
	m.noteOpenedSession(localNew)
	m.noteOpenedSession(remoteNew)
	m.sessions.opened["s-local"] = openedSession{info: localNew, at: openedAt}
	m.sessions.opened["s-remote"] = openedSession{info: remoteNew, at: openedAt}

	// Poll that started BEFORE openedAt must preserve both local and remote sessions.
	got := m.keepOpenedAt([]*protocol.SessionInfo{existing}, openedAt.Add(-time.Second), openedAt.Add(time.Second), "n1")
	if _, ok := sessionIn(got, "s-local"); !ok {
		t.Fatalf("stale poll started before openedAt dropped s-local: %v", got)
	}
	if _, ok := sessionIn(got, "s-remote"); !ok {
		t.Fatalf("stale poll started before openedAt dropped s-remote: %v", got)
	}

	// Poll that started AFTER openedAt and omits s-local must immediately drop s-local
	// (so fast-exiting local sessions are never resurrected), while keeping s-remote
	// within openedLinger.
	got = m.keepOpenedAt([]*protocol.SessionInfo{existing}, openedAt.Add(time.Millisecond), openedAt.Add(2*time.Second), "n1")
	if _, ok := sessionIn(got, "s-local"); ok {
		t.Fatalf("authoritative local poll resurrected fast-exiting s-local: %v", got)
	}
	if _, tracked := m.sessions.opened["s-local"]; tracked {
		t.Fatal("s-local should be deleted from m.opened after authoritative local poll omitted it")
	}
	if _, ok := sessionIn(got, "s-remote"); !ok {
		t.Fatalf("remote session s-remote dropped before openedLinger: %v", got)
	}

	// Once openedLinger elapses, remote session is also dropped.
	got = m.keepOpenedAt([]*protocol.SessionInfo{existing}, openedAt.Add(openedLinger+time.Second), openedAt.Add(openedLinger+2*time.Second), "n1")
	if _, ok := sessionIn(got, "s-remote"); ok {
		t.Fatalf("remote session s-remote lingered past openedLinger: %v", got)
	}
	if len(m.sessions.opened) != 0 {
		t.Fatalf("m.opened not empty after linger elapsed: %+v", m.sessions.opened)
	}
}

func TestKeepOpenedAtDeterministicOrder(t *testing.T) {
	base := time.Unix(6000, 0)
	existing := &protocol.SessionInfo{Id: "s0", NodeId: "n1", Agent: "claude", State: protocol.StateRunning}
	entries := []struct {
		id string
		at time.Time
	}{
		{id: "z", at: base.Add(2 * time.Second)},
		{id: "b", at: base.Add(1 * time.Second)},
		{id: "a", at: base.Add(1 * time.Second)},
		{id: "m", at: base},
	}
	want := []string{"s0", "m", "a", "b", "z"}

	for range 20 {
		m := newModel(&config.Config{NodeID: "n1"}, "")
		for _, e := range entries {
			info := &protocol.SessionInfo{Id: e.id, NodeId: "n1", Agent: "codex", State: protocol.StateRunning}
			m.sessions.opened[e.id] = openedSession{info: info, at: e.at}
		}
		got := m.keepOpenedAt([]*protocol.SessionInfo{existing}, base.Add(-time.Second), base.Add(3*time.Second), "n1")
		ids := make([]string, len(got))
		for i, s := range got {
			ids[i] = s.GetId()
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("keepOpenedAt order = %v, want %v", ids, want)
		}
	}
}

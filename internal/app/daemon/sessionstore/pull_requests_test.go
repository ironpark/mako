package sessionstore

import (
	"slices"
	"testing"
)

func TestPullRequestsSurviveReload(t *testing.T) {
	s, dir := newTempStore(t, "node-1")
	s.Update(func(records map[string]*Record) bool {
		records["s"] = &Record{ID: "s", Def: Definition{NodeID: "node-1", Agent: "agent-a"}}
		return true
	})
	want := []PullRequest{{URL: "https://github.com/o/r/pull/1", ForgeState: "merged"}, {URL: "https://github.com/o/r/pull/2"}}
	if _, _, err := s.CommitMeta("s", func(m *Meta) bool {
		m.PullRequests, m.CanClose, m.StepsLeft = slices.Clone(want), true, true
		return true
	}); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.Get("s")
	rec.Clone().Meta.PullRequests[0].ForgeState = "changed"
	if !slices.Equal(rec.Meta.PullRequests, want) {
		t.Fatalf("changing a clone changed the record: %+v", rec.Meta.PullRequests)
	}

	reloaded := New("node-1", testLogger())
	if _, err := reloaded.Load(dir, "node-1"); err != nil {
		t.Fatal(err)
	}
	if rec, ok := reloaded.Get("s"); !ok || !slices.Equal(rec.Meta.PullRequests, want) || !rec.Meta.CanClose || !rec.Meta.StepsLeft {
		t.Fatalf("after a restart: %v, %+v", ok, rec)
	}
}

// However a session comes to another conversation, a running one or not, the
// work told of before is not that of the new one.
func TestWorkStaysWithItsConversation(t *testing.T) {
	commit := func(s *Store, does func(tx *Tx, lease *Lease) error) error {
		lease, err := s.AcquireLease(t.Context(), "s", LeaseSwitch)
		if err != nil {
			return err
		}
		defer lease.Release()
		return s.Commit(func(tx *Tx) error { return does(tx, lease) })
	}
	starts := func(s *Store, conversation string) error {
		return commit(s, func(tx *Tx, lease *Lease) error {
			run, err := tx.BeginRun(lease, Definition{Agent: "a"}, Place{}, ExecState{})
			if err != nil {
				return err
			}
			_, err = tx.CommitRun(lease, run, CommitRunOpts{Conv: Conversation{ConversationID: conversation}})
			return err
		})
	}
	for name, c := range map[string]struct {
		does func(s *Store) error
		kept bool
	}{
		"moved with its conversation": {func(s *Store) error {
			return commit(s, func(tx *Tx, lease *Lease) error {
				_, err := tx.Move(lease, MoveOpts{Place: Place{Project: "/p"}, Conv: &Conversation{ConversationID: "first"}})
				return err
			})
		}, true},
		"moved without it": {func(s *Store) error {
			return commit(s, func(tx *Tx, lease *Lease) error {
				_, err := tx.Move(lease, MoveOpts{Place: Place{Project: "/p"}, Conv: &Conversation{}})
				return err
			})
		}, false},
		"another agent, its conversation not known": {func(s *Store) error {
			s.Update(func(records map[string]*Record) bool {
				records["s"].Conv, records["s"].Def.Agent = Conversation{}, "a"
				return true
			})
			return commit(s, func(tx *Tx, lease *Lease) error {
				_, err := tx.CommitSwitch(lease, SwitchOpts{Def: Definition{Agent: "b"}})
				return err
			})
		}, false},
		"another agent": {func(s *Store) error {
			return commit(s, func(tx *Tx, lease *Lease) error {
				_, err := tx.CommitSwitch(lease, SwitchOpts{Def: Definition{Agent: "b"}})
				return err
			})
		}, false},
		"resumed":        {func(s *Store) error { return starts(s, "first") }, true},
		"started afresh": {func(s *Store) error { return starts(s, "second") }, false},
	} {
		s, _ := newTempStore(t, "node-1")
		s.Update(func(records map[string]*Record) bool {
			records["s"] = &Record{ID: "s", Conv: Conversation{ConversationID: "first"}, Meta: Meta{CanClose: true, StepsLeft: true, PullRequests: []PullRequest{
				{URL: "merged", ForgeState: "merged"}, {URL: "open", ForgeState: "open"},
			}}}
			return true
		})
		if err := c.does(s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rec, _ := s.Get("s")
		m := rec.Meta
		kept := m.CanClose && m.StepsLeft && len(m.PullRequests) == 2 && !m.PullRequests[1].Earlier
		left := !m.CanClose && !m.StepsLeft && slices.Equal(m.PullRequests, []PullRequest{{URL: "open", ForgeState: "open", Earlier: true}})
		if kept != c.kept || left == c.kept {
			t.Errorf("%s: %+v, want kept %v", name, m, c.kept)
		}
	}
}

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

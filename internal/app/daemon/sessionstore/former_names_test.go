package sessionstore

import (
	"fmt"
	"slices"
	"testing"
)

func TestFormerNamesSurviveReload(t *testing.T) {
	s, dir := newTempStore(t, "node-1")
	s.Update(func(records map[string]*Record) bool {
		records["s"] = &Record{ID: "s", Def: Definition{NodeID: "node-1", Agent: "agent-a"}}
		return true
	})
	auto := func(name string) {
		t.Helper()
		if _, _, err := s.CommitMeta("s", func(m *Meta) bool { m.Name, m.AutoNamed = name, true; return true }); err != nil {
			t.Fatal(err)
		}
	}
	auto("first")
	auto("second")
	before, _ := s.Get("s")
	for _, name := range []string{"third", "third", "first"} {
		if _, err := s.SetName("s", name); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"first"}; !slices.Equal(before.Meta.FormerNames, want) {
		t.Fatalf("an earlier copy changed to %q, want %q", before.Meta.FormerNames, want)
	}

	reloaded := New("node-1", testLogger())
	if _, err := reloaded.Load(dir, "node-1"); err != nil {
		t.Fatal(err)
	}
	rec, ok := reloaded.Get("s")
	if !ok {
		t.Fatal("the session was not saved")
	}
	// The name it has again is no longer a former one.
	if want := []string{"second", "third"}; rec.Meta.Name != "first" || !slices.Equal(rec.Meta.FormerNames, want) {
		t.Fatalf("name %q, former %q, want %q", rec.Meta.Name, rec.Meta.FormerNames, want)
	}

	for i := range 2 * maxFormerNames {
		if _, err := s.SetName("s", fmt.Sprint("name ", i)); err != nil {
			t.Fatal(err)
		}
	}
	rec, _ = s.Get("s")
	if n := len(rec.Meta.FormerNames); n != maxFormerNames || rec.Meta.FormerNames[n-1] != fmt.Sprint("name ", 2*maxFormerNames-2) {
		t.Fatalf("kept %d former names: %q", n, rec.Meta.FormerNames)
	}
}

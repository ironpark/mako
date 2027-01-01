package workspace

import (
	"math"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// A pair allowed on one node and taken back on another is taken back on both,
// whichever order they hear of it in, and allowed again by a later answer.
func TestMessageLinksAreOfThePair(t *testing.T) {
	t.Parallel()
	if MessageLink("repo:b", "project:a") != MessageLink("project:a", "repo:b") {
		t.Fatal("the pair depends on who asked")
	}
	at := func(wall int64) *protocol.HLC { return pbHLC(crdt.HLC{WallTime: wall, NodeID: "n"}) }
	link := func(e *protocol.ElementMeta) *protocol.WorkspaceState {
		return &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{MessageLink("a", "b"): e}}
	}
	allowed, removed, again := link(&protocol.ElementMeta{AddedAt: at(1)}), link(&protocol.ElementMeta{RemovedAt: at(2)}), link(&protocol.ElementMeta{AddedAt: at(3)})
	merged := func(states ...*protocol.WorkspaceState) *protocol.WorkspaceState {
		out := &protocol.WorkspaceState{}
		for _, st := range states {
			Merge(out, st, nil, math.MaxInt64)
		}
		return out
	}
	if st := merged(allowed); !MayMessage(st, "b", "a") || MayMessage(st, "a", "c") {
		t.Fatalf("allowed pairs: %v", MessageLinks(st))
	}
	for _, st := range []*protocol.WorkspaceState{merged(allowed, removed), merged(removed, allowed)} {
		if MayMessage(st, "a", "b") || len(MessageLinks(st)) > 0 {
			t.Fatal("a pair taken back is still allowed")
		}
	}
	st := merged(again, removed, allowed)
	// What a later build keeps here is no pair of this one's.
	st.AgentLinks["start\x00a\x00b"] = &protocol.ElementMeta{AddedAt: at(1)}
	st.AgentLinks["message\x00b\x00a"] = &protocol.ElementMeta{AddedAt: at(1)}
	if got := MessageLinks(st); !slices.Equal(got, [][2]string{{"a", "b"}}) {
		t.Fatalf("pairs = %q", got)
	}
}

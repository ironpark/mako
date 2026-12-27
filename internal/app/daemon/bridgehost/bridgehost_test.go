package bridgehost

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestRuntimeConfigAndZeroHooks(t *testing.T) {
	var rt RuntimeConfig
	fallback := t.Context()
	if got := rt.LifetimeOr(fallback); got != fallback {
		t.Fatal("LifetimeOr did not return fallback for nil Lifetime")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt.Lifetime = ctx
	if got := rt.LifetimeOr(fallback); got != ctx {
		t.Fatal("LifetimeOr did not return configured Lifetime")
	}
	if rt.Logger() == nil {
		t.Fatal("Logger returned nil")
	}
	if rt.EffectiveConfinement() == nil {
		t.Fatal("EffectiveConfinement returned nil")
	}

	// Zero Hooks must be safely callable without panicking.
	var h Hooks
	if h.TakeLive(LivePost{Session: "s1"}) {
		t.Fatal("zero Hooks.TakeLive returned true")
	}
	h.NotifyLiveChanged("s1")
	h.ClearLive("s1")
	h.AbortApprovals("s1")
	h.AbortSecretAsks("s1")
	h.EndSessionSecrets("s1")
	if err := h.BindConversation(nil, "c1", "/tmp/c1"); err != nil {
		t.Fatalf("zero Hooks.BindConversation: %v", err)
	}
	h.RefreshActivity(nil)
	h.TurnDone(nil)
	h.RefreshDynamicCaps(nil)
}

func TestToProtoModelsAndNewUUID(t *testing.T) {
	eff := []string{"low", "high"}
	got := ToProtoModels([]agent.ModelInfo{{ID: "m1", Name: "Model 1", Efforts: eff, Overflow: true}})
	if len(got) != 1 || got[0].GetId() != "m1" || got[0].GetName() != "Model 1" || !got[0].GetOverflow() || len(got[0].GetEfforts()) != 2 {
		t.Fatalf("ToProtoModels = %+v", got)
	}
	eff[0] = "mutated"
	if got[0].GetEfforts()[0] != "low" {
		t.Fatal("ToProtoModels aliased input Efforts slice")
	}

	u1, u2 := NewUUID(), NewUUID()
	if u1 == u2 || len(u1) != 36 || strings.Count(u1, "-") != 4 {
		t.Fatalf("NewUUID produced invalid/duplicate UUIDs: %q vs %q", u1, u2)
	}
}

func FuzzLastNonEmptyLine(f *testing.F) {
	for _, s := range []string{"", " \n\t\n", "one\ntwo", "one\n  two \r\n\n \n", "one\n" + strings.Repeat("가", 100) + "\n", "a\n\u0085\u2028\xff\n\u00a0"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		want := ""
		for _, line := range slices.Backward(strings.Split(s, "\n")) {
			if want = strings.TrimSpace(line); want != "" {
				break
			}
		}
		if len(want) > 240 {
			want = TruncateUTF8(want, 240) + "…"
		}
		if got := LastNonEmptyLine(s); got != want {
			t.Fatalf("LastNonEmptyLine(%q) = %q, want %q", s, got, want)
		}
	})
}

// BenchmarkLastNonEmptyLine is the live line of a thought that grows by a few
// words at a time.
func BenchmarkLastNonEmptyLine(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var thought strings.Builder
		for i := range 8000 {
			thought.WriteString("some words ")
			if i%6 == 5 {
				thought.WriteByte('\n')
			}
			LastNonEmptyLine(thought.String())
		}
	}
}

package claude

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

func TestEventsOfTurnsAndCompactions(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want agent.EventKind
		ok   bool
	}{
		{`{"hook_event_name":"Interrupt","session_id":"c","source":"user","reason":"stop"}`, agent.Interrupted, true},
		{`{"hook_event_name":"Interrupt","session_id":"c","reason":"permission_denied"}`, agent.Interrupted, true},
		{`{"hook_event_name":"Interrupt","session_id":"c","agent_id":"a"}`, 0, false},
		{`{"hook_event_name":"PostToolUseFailure","session_id":"c","tool_name":"Bash"}`, agent.ToolDone, true},
		{`{"hook_event_name":"PostToolUseFailure","session_id":"c","tool_name":"Bash","is_interrupt":true}`, 0, false},
		{`{"hook_event_name":"PostToolUseFailure","session_id":"c","tool_name":"Bash","agent_id":"a"}`, 0, false},
		{`{"hook_event_name":"SessionStart","session_id":"c","source":"startup"}`, agent.Started, true},
		{`{"hook_event_name":"SessionStart","session_id":"c","source":"clear"}`, agent.Started, true},
		{`{"hook_event_name":"SessionStart","session_id":"c","source":"compact"}`, 0, false},
		{`{"hook_event_name":"PostCompact","session_id":"c","trigger":"auto"}`, agent.ToolDone, true},
		{`{"hook_event_name":"PostCompact","session_id":"c","trigger":"manual"}`, agent.Idle, true},
	} {
		ev, ok := New().Event([]byte(tc.in))
		if ok != tc.ok || ok && (ev.Kind != tc.want || ev.SessionID != "c") {
			t.Errorf("Event(%s) = %+v, %v", tc.in, ev, ok)
		}
	}
}

// Whatever a subagent's hook says, it says nothing of the main turn.
func FuzzEventOfASubagent(f *testing.F) {
	for _, e := range slices.Concat(hookEvents, interruptEvents) {
		f.Add(e.Name, "auto", "compact", true)
	}
	f.Fuzz(func(t *testing.T, name, trigger, source string, interrupt bool) {
		in, _ := json.Marshal(map[string]any{
			"hook_event_name": name, "session_id": "c", "agent_id": "a",
			"trigger": trigger, "source": source, "is_interrupt": interrupt,
		})
		if ev, ok := New().Event(in); ok && ev.Kind != agent.ChildStarted && ev.Kind != agent.ChildStopped {
			t.Fatalf("Event(%s) = %+v", in, ev)
		}
	})
}

// The interrupt hook goes in beside the others and only on a version that
// knows it: an older one holds each start on a dialog about it.
func TestInterruptHook(t *testing.T) {
	a := New()
	l := &agent.Launch{Command: []string{"claude"}}
	if !a.WithHooks(l, "makod hook", "", "") || !a.WithInterruptHook(l, "makod hook") {
		t.Fatal("hooks not attached")
	}
	i := slices.Index(l.Command, "--settings")
	var doc struct {
		Hooks map[string][]json.RawMessage `json:"hooks"`
	}
	if i < 0 || json.Unmarshal([]byte(l.Command[i+1]), &doc) != nil {
		t.Fatalf("settings in %q", l.Command)
	}
	for _, e := range slices.Concat(hookEvents, interruptEvents) {
		if len(doc.Hooks[e.Name]) != 1 {
			t.Errorf("%s is hooked %d times", e.Name, len(doc.Hooks[e.Name]))
		}
	}

	for version, want := range map[string]agent.ProbeStatus{
		"2.1.334 (Claude Code)": agent.SupportedFalse,
		"2.1.335 (Claude Code)": agent.SupportedTrue,
		"2.1.358 (Claude Code)": agent.SupportedTrue,
		"dev":                   agent.SupportedUnknown,
	} {
		cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(context.Context, string, []string, time.Duration, map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stdout: version}
		}))
		if res := cache.ProbeDriver(t.Context(), a, agent.ProbeInterruptHook, agent.ProbeRequest{Program: "claude"}); res.Status != want {
			t.Errorf("%s: %v, want %v", version, res.Status, want)
		}
	}
}

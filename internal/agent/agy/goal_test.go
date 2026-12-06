package agy

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestAgyGoalInterfacesSetterOnly(t *testing.T) {
	var drv agent.Driver = New()
	gs, ok := drv.(agent.GoalSetter)
	if !ok {
		t.Fatal("agy must implement agent.GoalSetter")
	}
	if _, ok := drv.(agent.GoalEditor); ok {
		t.Fatal("agy must NOT implement agent.GoalEditor")
	}
	if _, ok := drv.(agent.GoalClearer); ok {
		t.Fatal("agy must NOT implement agent.GoalClearer")
	}
	if _, ok := drv.(agent.GoalCommands); ok {
		t.Fatal("agy must NOT implement agent.GoalCommands")
	}
	if got := gs.GoalCommandName(); got != "/goal" {
		t.Fatalf("GoalCommandName() = %q, want /goal", got)
	}
	if got := gs.GoalSetCommand("  migrate\nauth\ttokens\x1b[201~ "); got != "/goal migrate auth tokens" {
		t.Fatalf("GoalSetCommand() = %q, want %q", got, "/goal migrate auth tokens")
	}
	if got := gs.GoalSetCommand("  \n\t "); got != "" {
		t.Fatalf("GoalSetCommand(blank) = %q, want empty", got)
	}
}

func readFixtureLines(t *testing.T, name string) [][]byte {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "goal", name))
	if err != nil {
		t.Fatalf("open fixture %s: %v", name, err)
	}
	defer f.Close()
	var lines [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		if len(line) > 0 {
			lines = append(lines, line)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan fixture %s: %v", name, err)
	}
	return lines
}

func TestParseGoalEventFixtures(t *testing.T) {
	a := New()

	// 1. Complete lifecycle: start -> progress (ignored) -> GENERIC (ignored) -> replace -> complete.
	lines := readFixtureLines(t, "lifecycle_complete_1.5.25.jsonl")
	var events []agent.GoalEvent
	for _, line := range lines {
		if ev, ok := a.GoalEvent(line); ok {
			events = append(events, ev)
		}
	}
	if len(events) != 3 {
		t.Fatalf("lifecycle_complete events = %d (%+v), want 3", len(events), events)
	}
	if events[0].Source != "agy" || events[0].Met || events[0].Condition != "Migrate auth tokens to Ed25519" {
		t.Fatalf("event[0] = %+v", events[0])
	}
	if events[1].Source != "agy" || events[1].Met || events[1].Condition != "Migrate auth tokens to Ed25519 and add rotation tests" {
		t.Fatalf("event[1] = %+v", events[1])
	}
	if events[0].Revision == events[1].Revision {
		t.Fatalf("expected distinct revisions for start and replacement: %q", events[0].Revision)
	}
	if !events[2].Met || events[2].Sentinel || events[2].Condition != "" {
		t.Fatalf("event[2] = %+v, want Met=true Sentinel=false Condition=\"\"", events[2])
	}

	// 2. Cancel lifecycle.
	cancelLines := readFixtureLines(t, "lifecycle_cancel_1.5.25.jsonl")
	var cancelEvents []agent.GoalEvent
	for _, line := range cancelLines {
		if ev, ok := a.GoalEvent(line); ok {
			cancelEvents = append(cancelEvents, ev)
		}
	}
	if len(cancelEvents) != 2 {
		t.Fatalf("lifecycle_cancel events = %d (%+v), want 2", len(cancelEvents), cancelEvents)
	}
	if cancelEvents[0].Met || cancelEvents[0].Condition != "Refactor billing pipeline overnight" {
		t.Fatalf("cancelEvents[0] = %+v", cancelEvents[0])
	}
	if !cancelEvents[1].Met || !cancelEvents[1].Sentinel {
		t.Fatalf("cancelEvents[1] = %+v, want Met=true Sentinel=true", cancelEvents[1])
	}

	// 3. False positives fixture: lines 1..7 must produce ZERO events; line 8 is a valid MODEL DONE
	//    terminal marker that goalTracker ignores when no goal is active.
	fpLines := readFixtureLines(t, "false_positives_1.5.25.jsonl")
	for i, line := range fpLines[:len(fpLines)-1] {
		if ev, ok := a.GoalEvent(line); ok {
			t.Errorf("false_positives line %d unexpectedly matched: %+v", i+1, ev)
		}
	}
	if ev, ok := a.GoalEvent(fpLines[len(fpLines)-1]); !ok || !ev.Met || ev.Sentinel {
		t.Fatalf("expected final stray marker line to parse as terminal event (filtered by goalTracker), got (%+v, %v)", ev, ok)
	}
}

func TestParseGoalEventEdgeCases(t *testing.T) {
	// Duplicate or missing step_index still produces deterministic, distinct revisions.
	recA := `{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n/goal First\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n/goal is a [Slash Command]:\n</ADDITIONAL_METADATA>"}`
	recB := `{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n/goal Second\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n/goal is a [Slash Command]:\n</ADDITIONAL_METADATA>"}`
	recNoIdx := `{"source":"","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nThird task\n/goal\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n/goal is a [Slash Command]:\n</ADDITIONAL_METADATA>"}`

	evA1, okA1 := ParseGoalEvent([]byte(recA))
	evA2, okA2 := ParseGoalEvent([]byte(recA))
	evB, okB := ParseGoalEvent([]byte(recB))
	evNo, okNo := ParseGoalEvent([]byte(recNoIdx))
	if !okA1 || !okA2 || !okB || !okNo {
		t.Fatalf("expected all valid records to parse: %v %v %v %v", okA1, okA2, okB, okNo)
	}
	if evA1.Revision != evA2.Revision {
		t.Fatalf("revision not deterministic: %q != %q", evA1.Revision, evA2.Revision)
	}
	if evA1.Revision == evB.Revision {
		t.Fatalf("duplicate step_index collided revision: %q", evA1.Revision)
	}
	if !strings.HasPrefix(evNo.Revision, "agy:_:") || evNo.Condition != "Third task" {
		t.Fatalf("missing step_index event = %+v", evNo)
	}

	// Inline code splicing must NEVER fuse into <!-- GOAL_COMPLETE -->.
	splice := `{"step_index":9,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"<!-- ` + "`x`" + `GOAL_COMPLETE -->"}`
	if ev, ok := ParseGoalEvent([]byte(splice)); ok {
		t.Fatalf("inline code splice falsely matched: %+v", ev)
	}

	// Bare /goal with empty objective is rejected.
	bare := `{"step_index":10,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n/goal   \n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n/goal is a [Slash Command]:\n</ADDITIONAL_METADATA>"}`
	if ev, ok := ParseGoalEvent([]byte(bare)); ok {
		t.Fatalf("bare /goal falsely matched: %+v", ev)
	}

	// 4-backtick fence wrapping a 3-backtick block containing marker stays fenced.
	nestedFence := `{"step_index":11,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"` + "````markdown\\n```\\n<!-- GOAL_COMPLETE -->\\n```\\n````" + `"}`
	if ev, ok := ParseGoalEvent([]byte(nestedFence)); ok {
		t.Fatalf("nested fence falsely matched: %+v", ev)
	}

	// Marker AFTER closing fence matches cleanly.
	afterFence := `{"step_index":12,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"` + "```\\ncode\\n```\\nDone! <!-- GOAL_COMPLETE -->" + `"}`
	if ev, ok := ParseGoalEvent([]byte(afterFence)); !ok || !ev.Met || ev.Sentinel {
		t.Fatalf("marker after fence = (%+v, %v), want Met=true Sentinel=false", ev, ok)
	}
}

func FuzzParseGoalEvent(f *testing.F) {
	for _, name := range []string{"lifecycle_complete_1.5.25.jsonl", "lifecycle_cancel_1.5.25.jsonl", "false_positives_1.5.25.jsonl"} {
		if raw, err := os.ReadFile(filepath.Join("testdata", "goal", name)); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if line != "" {
					f.Add([]byte(line))
				}
			}
		}
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		ev, ok := ParseGoalEvent(line)
		if !ok {
			return
		}
		if ev.Source != "agy" || ev.Revision == "" {
			t.Fatalf("invalid parsed event: %+v", ev)
		}
		if !ev.Met && strings.TrimSpace(ev.Condition) == "" {
			t.Fatalf("active event with empty condition: %+v", ev)
		}
	})
}

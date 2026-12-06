package transcript

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestActivityTracksClaudeGoalStatusIncrementally(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.jsonl")
	info := &protocol.SessionInfo{Agent: "claude", ConversationId: "c"}

	head := `{"type":"user","sessionId":"c","cwd":"/p","message":{"role":"user","content":"go"}}` + "\n"
	active := `{"type":"attachment","isSidechain":false,"uuid":"u-1","sessionId":"c","timestamp":"2026-06-19T14:38:48.095Z","attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":"finish migration"}}` + "\n"
	otherSess := `{"type":"attachment","isSidechain":false,"uuid":"u-other","sessionId":"other","timestamp":"2026-06-19T14:38:49.095Z","attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":"hijack"}}` + "\n"
	dupRev := `{"type":"attachment","isSidechain":false,"uuid":"u-1","sessionId":"c","timestamp":"2026-06-19T14:38:50.095Z","attachment":{"type":"goal_status","met":true,"sentinel":true,"condition":"finish migration"}}` + "\n"
	cleared := `{"type":"attachment","isSidechain":false,"uuid":"u-2","sessionId":"c","timestamp":"2026-06-19T14:39:45.988Z","attachment":{"type":"goal_status","met":true,"sentinel":true,"condition":"finish migration"}}` + "\n"

	writeLog(t, path, head+active+otherSess+dupRev)
	var activity Activity
	got, err := activity.Read(info, path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Goal == nil || got.Goal.GetStatus() != protocol.GoalActive || got.Goal.GetText() != "finish migration" || got.Goal.GetSourceRevision() != "u-1" {
		t.Fatalf("unexpected initial goal: %v", got.Goal)
	}

	// Appending a cleared sentinel updates goal state incrementally.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(cleared)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}

	got, err = activity.Read(info, path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Goal == nil || got.Goal.GetStatus() != protocol.GoalInactive || got.Goal.GetReason() != protocol.GoalReasonCleared || got.Goal.GetSourceRevision() != "u-2" {
		t.Fatalf("unexpected cleared goal: %v", got.Goal)
	}
}

func TestActivityTracksAgyGoalFoldingAndRejectsFalsePositives(t *testing.T) {
	// Helper to create a valid agy folder-based transcript path under HOME.
	makeAgyLog := func(t *testing.T, convID string) (string, *protocol.SessionInfo) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		logPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			t.Fatal(err)
		}
		return logPath, &protocol.SessionInfo{Agent: "agy", ConversationId: convID}
	}

	readFixture := func(t *testing.T, name string) []string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "agy", "testdata", "goal", name))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, line := range splitNonEmptyLines(string(raw)) {
			out = append(out, line)
		}
		return out
	}

	// 1. False positives (including stray <!-- GOAL_COMPLETE --> with no active goal)
	//    must produce nil Goal (never a phantom inactive goal).
	t.Run("false_positives", func(t *testing.T) {
		logPath, info := makeAgyLog(t, "11111111-1111-1111-1111-111111111111")
		raw, err := os.ReadFile(filepath.Join("..", "agy", "testdata", "goal", "false_positives_1.5.25.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		writeLog(t, logPath, string(raw))
		var act Activity
		got, err := act.Read(info, logPath)
		if err != nil {
			t.Fatal(err)
		}
		if got.Goal != nil {
			t.Fatalf("expected nil Goal for false positives fixture, got %+v", got.Goal)
		}
	})

	// 2. Incremental start -> progress -> replacement -> complete -> replay idempotency.
	t.Run("complete_lifecycle", func(t *testing.T) {
		logPath, info := makeAgyLog(t, "22222222-2222-2222-2222-222222222222")
		lines := readFixture(t, "lifecycle_complete_1.5.25.jsonl")
		writeLog(t, logPath, lines[0]+"\n"+lines[1]+"\n"+lines[2]+"\n")

		var act Activity
		got, err := act.Read(info, logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Goal.Active() || got.Goal.GetSource() != "agy" || got.Goal.GetText() != "Migrate auth tokens to Ed25519" || got.Goal.GetSourceSessionId() != info.GetConversationId() {
			t.Fatalf("initial agy goal = %+v", got.Goal)
		}

		// Append replacement /goal.
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(lines[3] + "\n")
		_ = f.Close()

		got, err = act.Read(info, logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Goal.Active() || got.Goal.GetText() != "Migrate auth tokens to Ed25519 and add rotation tests" {
			t.Fatalf("replaced agy goal = %+v", got.Goal)
		}

		// Append completion marker.
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(lines[4] + "\n")
		_ = f.Close()

		got, err = act.Read(info, logPath)
		if err != nil {
			t.Fatal(err)
		}
		if got.Goal == nil || got.Goal.GetStatus() != protocol.GoalInactive || got.Goal.GetReason() != protocol.GoalReasonCompleted || got.Goal.GetText() != "" {
			t.Fatalf("completed agy goal = %+v", got.Goal)
		}

		// Full replay from scratch produces the exact same GoalStatus.
		var fresh Activity
		replayed, err := fresh.Read(info, logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !protocol.SameGoal(got.Goal, replayed.Goal) {
			t.Fatalf("replay mismatch: incremental=%+v replayed=%+v", got.Goal, replayed.Goal)
		}
	})

	// 3. Cancel lifecycle folds active goal to inactive/cleared.
	t.Run("cancel_lifecycle", func(t *testing.T) {
		logPath, info := makeAgyLog(t, "33333333-3333-3333-3333-333333333333")
		raw, err := os.ReadFile(filepath.Join("..", "agy", "testdata", "goal", "lifecycle_cancel_1.5.25.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		writeLog(t, logPath, string(raw))
		var act Activity
		got, err := act.Read(info, logPath)
		if err != nil {
			t.Fatal(err)
		}
		if got.Goal == nil || got.Goal.GetStatus() != protocol.GoalInactive || got.Goal.GetReason() != protocol.GoalReasonCleared || got.Goal.GetText() != "" {
			t.Fatalf("cancelled agy goal = %+v", got.Goal)
		}
	})
}

func splitNonEmptyLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '\n' {
			line := s[start:i]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if line != "" {
				out = append(out, line)
			}
			start = i + 1
		}
	}
	return out
}

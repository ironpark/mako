package transcript

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestWritablePathsAndDescendants(t *testing.T) {
	t.Parallel()
	got := writablePaths("p12\nf3\nar\nn/read.jsonl\nf4\naw\nn/write.jsonl\np13\nf5\nau\nn/update.jsonl\nf6\na \nn/not-a-writer.jsonl\n")
	if !maps.EqualFunc(got, map[int][]string{12: {"/write.jsonl"}, 13: {"/update.jsonl"}}, slices.Equal) {
		t.Fatalf("paths=%v", got)
	}
	tree := descendants([]int{10, 20}, "1 0\n10 1\n11 10\n12 11\n20 1\n21 20\n30 1\n")
	if !maps.Equal(tree, map[int]int{10: 10, 11: 10, 12: 10, 20: 20, 21: 20}) {
		t.Fatalf("tree=%v", tree)
	}
}

func TestRecoverOldSessionRequiresOneUnclaimedConversation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := time.Now().UTC()
	info := &protocol.SessionInfo{Agent: "codex", Project: "/project", StartedAt: timestamppb.New(now)}
	env := map[string]string{"CODEX_HOME": root}
	add := func(id string, created time.Time) {
		line, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/project", "timestamp": created}})
		writeLog(t, filepath.Join(root, "sessions", "2026", "10", "26", "rollout-"+id+".jsonl"), string(line)+"\n")
	}
	add("older", now.Add(-time.Hour))
	if _, _, err := Recover(t.Context(), info, env, nil); err == nil {
		t.Fatal("old unrelated history silently starts a new conversation")
	}
	add("first", now.Add(time.Second))
	id, _, err := Recover(t.Context(), info, env, nil)
	if err != nil || id != "first" {
		t.Fatalf("migration: %q %v", id, err)
	}
	add("second", now.Add(time.Second))
	if _, _, err := Recover(t.Context(), info, env, nil); err == nil {
		t.Fatal("guessed among concurrent sessions")
	}
	id, _, err = Recover(t.Context(), info, env, map[string]bool{"second": true})
	if err != nil || id != "first" {
		t.Fatalf("claimed: %q %v", id, err)
	}
}

func TestIdentifyAgyFromOpenConversationDB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	root := filepath.Join(home, ".gemini", "antigravity-cli")
	project := filepath.Join(home, "work", "app")
	const mainID = "c0fe7be9-ac27-4977-be08-7dc2e9ca64a8"
	const subagentID = "35cb044b-3e44-4169-92a1-69bb30142eb8"

	histLine, _ := json.Marshal(map[string]string{
		"workspace":      project,
		"conversationId": mainID,
	})
	writeLog(t, filepath.Join(root, "history.jsonl"), string(histLine)+"\n")

	mainLog := filepath.Join(root, "brain", mainID, ".system_generated", "logs", "transcript_full.jsonl")
	subLog := filepath.Join(root, "brain", subagentID, ".system_generated", "logs", "transcript_full.jsonl")
	stepLine := `{"step_index":0,"type":"USER_INPUT","content":"hi","created_at":"2026-11-29T00:00:00Z"}` + "\n"
	writeLog(t, mainLog, stepLine)
	writeLog(t, subLog, stepLine)

	mainDB := filepath.Join(root, "conversations", mainID+".db")
	subDB := filepath.Join(root, "conversations", subagentID+".db")
	writeLog(t, mainDB, "sqlite")
	writeLog(t, subDB, "sqlite")

	// Even when agy has closed transcript_full.jsonl and holds both the main
	// conversation DB and a subagent DB open, Identify resolves the main
	// conversation of project cleanly.
	id, gotPath, err := Identify("agy", project, []string{subDB, mainDB})
	if err != nil || id != mainID || gotPath != mainLog {
		t.Fatalf("Identify(open .db) = (%q, %q, %v), want (%q, %q, nil)", id, gotPath, err, mainID, mainLog)
	}

	// Having both the .db and .jsonl open at the same instant for the same
	// conversation must deduplicate rather than fail with multiple conversations.
	id, gotPath, err = Identify("agy", project, []string{mainDB, mainLog})
	if err != nil || id != mainID || gotPath != mainLog {
		t.Fatalf("Identify(.db + .jsonl) = (%q, %q, %v)", id, gotPath, err)
	}
}

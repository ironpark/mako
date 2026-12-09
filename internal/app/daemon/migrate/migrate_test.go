package migrate

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeHost struct {
	running map[string]int
	saved   map[string]SessionRecord
	saveErr error
	saves   int
}

func (f *fakeHost) WithHomeLock(_ []string, _ bool, fn func(SessionStore) error) error {
	prev := maps.Clone(f.saved)
	store := &fakeStore{host: f}
	if err := fn(store); err != nil {
		f.saved = prev
		return err
	}
	return nil
}

type fakeStore struct{ host *fakeHost }

func (s *fakeStore) RunningCount(agent string) int { return s.host.running[agent] }

func (s *fakeStore) SavedSessions(agent string) []SessionRecord {
	var out []SessionRecord
	for _, rec := range s.host.saved {
		if rec.Agent == agent {
			out = append(out, rec)
		}
	}
	return out
}

func (s *fakeStore) SetTranscriptPath(id, path string) {
	if rec, ok := s.host.saved[id]; ok {
		rec.TranscriptPath = path
		s.host.saved[id] = rec
	}
}

func (s *fakeStore) Save() error {
	s.host.saves++
	return s.host.saveErr
}

func TestInspectSingleAndGlobal(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("USERPROFILE", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	claudeDir := filepath.Join(realHome, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	host := &fakeHost{
		running: map[string]int{"claude": 1},
		saved: map[string]SessionRecord{
			"s1": {ID: "s1", Agent: "claude"},
			"s2": {ID: "s2", Agent: "codex"},
		},
	}

	unsupported, err := Inspect(host, "unknown-agent", true)
	if err != nil {
		t.Fatal(err)
	}
	if unsupported.GetSupported() {
		t.Fatalf("expected unknown-agent to be unsupported: %+v", unsupported)
	}

	single, err := Inspect(host, "claude", true)
	if err != nil {
		t.Fatal(err)
	}
	if !single.GetSupported() || single.GetRunningSessions() != 1 || single.GetSavedSessions() != 1 || !single.GetHasConfig() {
		t.Fatalf("unexpected single inspect: %+v", single)
	}

	global, err := Inspect(host, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if !global.GetSupported() || global.GetRunningSessions() != 1 || global.GetSavedSessions() != 2 || !global.GetHasConfig() {
		t.Fatalf("unexpected global inspect: %+v", global)
	}
}

func TestRunRejectsRunningSessionsAndUnsupportedAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MAKO_HOME", t.TempDir())

	host := &fakeHost{running: map[string]int{"claude": 2}}
	if _, err := Run(host, Options{Agent: "not-an-agent", Isolate: true}); err == nil {
		t.Fatal("expected error for unsupported agent")
	}
	if _, err := Run(host, Options{Agent: "claude", Isolate: true}); err == nil || !strings.Contains(err.Error(), "2 running claude") {
		t.Fatalf("unexpected error for running single agent: %v", err)
	}
	if _, err := Run(host, Options{Isolate: true}); err == nil || !strings.Contains(err.Error(), "2 running agent") {
		t.Fatalf("unexpected error for running global migration: %v", err)
	}
}

func TestRunSingleAgentMigratesAndRollsBackOnSaveError(t *testing.T) {
	realHome := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", realHome)
	t.Setenv("USERPROFILE", realHome)
	t.Setenv("MAKO_HOME", makoHome)

	claudeProj := filepath.Join(realHome, ".claude", "projects", "-p")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(claudeProj, "conv-1.jsonl")
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".claude", "settings.json"), []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	host := &fakeHost{
		saved: map[string]SessionRecord{
			"s1": {ID: "s1", Agent: "claude", ConversationID: "conv-1", TranscriptPath: transcript},
		},
		saveErr: errors.New("disk full"),
	}
	if _, err := Run(host, Options{Agent: "claude", Isolate: true, CopyConfig: true, MoveSessions: true}); err == nil {
		t.Fatal("expected failure when Save fails")
	}
	// Rollback restored both filesystem and session map.
	if _, err := os.Stat(transcript); err != nil {
		t.Fatalf("transcript not restored: %v", err)
	}
	if host.saved["s1"].TranscriptPath != transcript {
		t.Fatalf("saved transcript path = %q, want %q", host.saved["s1"].TranscriptPath, transcript)
	}
	isoSettings := filepath.Join(makoHome, "home", "claude", "settings.json")
	if _, err := os.Stat(isoSettings); !os.IsNotExist(err) {
		t.Fatalf("copied settings.json not removed on rollback: %v", err)
	}

	// Succeeds once Save error clears.
	host.saveErr = nil
	res, err := Run(host, Options{Agent: "claude", Isolate: true, CopyConfig: true, MoveSessions: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetCopiedConfig() || res.GetMovedSessions() != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	wantMoved := filepath.Join(makoHome, "home", "claude", "projects", "-p", "conv-1.jsonl")
	if host.saved["s1"].TranscriptPath != wantMoved {
		t.Fatalf("updated path = %q, want %q", host.saved["s1"].TranscriptPath, wantMoved)
	}
}

func TestWithinDirAndLocateTranscriptUnder(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "projects", "p", "c1.jsonl")
	if err := os.MkdirAll(filepath.Dir(child), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(child, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !withinDir(root, child) {
		t.Fatalf("expected %s within %s", child, root)
	}
	if withinDir(root, filepath.Join(filepath.Dir(root), "other")) {
		t.Fatal("expected sibling path outside root")
	}
	if got := locateTranscriptUnder("claude", root, "c1"); got != child {
		t.Fatalf("locateTranscriptUnder = %q, want %q", got, child)
	}
}

func TestMigrateAgyHistorySplitAndRollback(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "history.jsonl")
	dst := filepath.Join(dir, "dst", "history.jsonl")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := `{"conversationId":"keep-1"}` + "\n" + `{"conversationId":"move-1"}` + "\n"
	if err := os.WriteFile(src, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	j := &journal{}
	if err := migrateAgyHistory(j, src, dst, map[string]bool{"move-1": true}); err != nil {
		t.Fatal(err)
	}
	srcAfter, _ := os.ReadFile(src)
	dstAfter, _ := os.ReadFile(dst)
	if strings.Contains(string(srcAfter), "move-1") || !strings.Contains(string(srcAfter), "keep-1") {
		t.Fatalf("unexpected src after split: %s", srcAfter)
	}
	if !strings.Contains(string(dstAfter), "move-1") || strings.Contains(string(dstAfter), "keep-1") {
		t.Fatalf("unexpected dst after split: %s", dstAfter)
	}

	if err := j.rollback(); err != nil {
		t.Fatal(err)
	}
	srcRestored, _ := os.ReadFile(src)
	if string(srcRestored) != orig {
		t.Fatalf("src after rollback = %q, want %q", srcRestored, orig)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("dst should be removed on rollback: %v", err)
	}
}

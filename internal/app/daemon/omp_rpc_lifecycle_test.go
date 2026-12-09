package daemon

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
)

func reloadSavedRecord(t *testing.T, dir, id string) *sessionstore.Record {
	t.Helper()
	reloaded := New(&config.Config{NodeID: "test-node"}, slog.New(slog.DiscardHandler))
	if err := reloaded.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	entry, ok := reloaded.savedRecord(id)
	if !ok {
		t.Fatalf("saved session %q missing on disk", id)
	}
	return entry
}

func writeValidOMPTranscript(t *testing.T, path, convID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","id":"` + convID + `"}` + "\n"
	if err := os.WriteFile(path, []byte(header), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOMPAdmitPromptChecksStateWithoutSettingTranscriptExpected(t *testing.T) {
	d, b, _, _ := newTestOMPRPCBridge(t, "sess-admit", "conv-admit", "")
	sessionsPath := d.storeSessions().Path()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(sessionsPath, past, past); err != nil {
		t.Fatal(err)
	}

	if err := d.admitOMPRPCPrompt(b); err != nil {
		t.Fatalf("admitOMPRPCPrompt(active) = %v; want nil", err)
	}
	expected := mustTestRecord(t, d, b.session.ID()).Conv.OMPTranscriptExpected
	if expected {
		t.Fatal("admitOMPRPCPrompt unexpectedly set OMPTranscriptExpected = true")
	}
	stat, err := os.Stat(sessionsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !stat.ModTime().Equal(past) {
		t.Fatalf("admitOMPRPCPrompt rewrote sessions.v2.json (mtime %v -> %v)", past, stat.ModTime())
	}

	// Stale bridge must be rejected.
	stale := &ompRPCBridge{session: b.session}
	if err := d.admitOMPRPCPrompt(stale); err == nil {
		t.Fatal("admitOMPRPCPrompt accepted a stale bridge")
	}

	// Stopping and closing phases must be rejected.
	for _, phase := range []sessionstore.RunPhase{sessionstore.PhaseStopping, sessionstore.PhaseClosing} {
		rp, _ := d.storeSessions().RunPersist(b.session.ID())
		rp.Phase = phase
		d.storeSessions().ReattachRun(b.session.ID(), rp, b.session)
		if err := d.admitOMPRPCPrompt(b); err == nil {
			t.Fatalf("admitOMPRPCPrompt accepted phase %q", phase)
		}
	}
}

func TestOMPFailedPromptWithoutTranscriptAllowsResume(t *testing.T) {
	d, b, serverOutW, _ := newTestOMPRPCBridge(t, "sess-fail-prompt", "conv-fail-prompt", "")
	go b.readFrames()

	// Admit a prompt, then fail it before any transcript file is written and exit.
	if err := d.admitOMPRPCPrompt(b); err != nil {
		t.Fatal(err)
	}
	sendOMPFrame(t, serverOutW, omprpc.PromptResultEvent{
		Status: omprpc.PromptStatusError,
		Error:  &omprpc.PromptError{Message: "upstream failure"},
	})
	if err := serverOutW.Close(); err != nil {
		t.Fatal(err)
	}
	<-b.readDone
	d.removeOMPRPCBridge(b.session.ID(), b)

	saved := mustTestRecord(t, d, b.session.ID())
	if saved.Conv.OMPTranscriptExpected {
		t.Fatal("OMPTranscriptExpected became true after failed prompt with no transcript file")
	}
	if onDisk := reloadSavedRecord(t, d.dir, b.session.ID()); onDisk.Conv.OMPTranscriptExpected {
		t.Fatal("persisted OMPTranscriptExpected became true with no transcript file")
	}

	// Resuming/reopening must still succeed as a named startup of an unwritten conversation.
	launch := agentspec.Launch{Command: []string{"omp", "--mode", "rpc"}}
	target, err := prepareOMPRPCLaunch(&launch, saved, true, false)
	if err != nil {
		t.Fatalf("prepareOMPRPCLaunch refused resume after failed unwritten prompt: %v", err)
	}
	if target.id != "conv-fail-prompt" || target.file != "" {
		t.Fatalf("resume target = %+v; want id=%q file=%q", target, "conv-fail-prompt", "")
	}
	if !slices.Contains(launch.Command, "--session-id") || !slices.Contains(launch.Command, "conv-fail-prompt") {
		t.Fatalf("launch command = %v; expected --session-id conv-fail-prompt", launch.Command)
	}
}

func TestOMPNoteTranscriptEvidenceAndRefusesDeletedResume(t *testing.T) {
	transcriptDir := t.TempDir()
	transcriptPath := filepath.Join(transcriptDir, "conv-evidence.jsonl")
	d, b, _, _ := newTestOMPRPCBridge(t, "sess-evidence", "conv-evidence", transcriptPath)

	// 1. Missing file does not mark expected.
	d.noteOMPRPCTranscript(b)
	if mustTestRecord(t, d, b.session.ID()).Conv.OMPTranscriptExpected {
		t.Fatal("missing transcript file marked OMPTranscriptExpected = true")
	}

	// 2. Directory at transcript path (non-regular) does not mark expected.
	if err := os.Mkdir(transcriptPath, 0o700); err != nil {
		t.Fatal(err)
	}
	d.noteOMPRPCTranscript(b)
	if mustTestRecord(t, d, b.session.ID()).Conv.OMPTranscriptExpected {
		t.Fatal("directory at transcript path marked OMPTranscriptExpected = true")
	}
	if err := os.Remove(transcriptPath); err != nil {
		t.Fatal(err)
	}

	// 3. Empty (0-byte) regular file does not mark expected.
	if err := os.WriteFile(transcriptPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.noteOMPRPCTranscript(b)
	if mustTestRecord(t, d, b.session.ID()).Conv.OMPTranscriptExpected {
		t.Fatal("empty transcript file marked OMPTranscriptExpected = true")
	}

	// 4. Non-empty regular file marks expected and persists once.
	writeValidOMPTranscript(t, transcriptPath, "conv-evidence")
	d.noteOMPRPCTranscript(b)
	saved := mustTestRecord(t, d, b.session.ID())
	if !saved.Conv.OMPTranscriptExpected {
		t.Fatal("non-empty regular transcript file did not set OMPTranscriptExpected = true")
	}
	if onDisk := reloadSavedRecord(t, d.dir, b.session.ID()); !onDisk.Conv.OMPTranscriptExpected {
		t.Fatal("OMPTranscriptExpected was not persisted to sessions.v2.json")
	}

	// Calling noteOMPRPCTranscript again must be a no-op without rewriting disk.
	sessionsPath := d.storeSessions().Path()
	past := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(sessionsPath, past, past); err != nil {
		t.Fatal(err)
	}
	d.noteOMPRPCTranscript(b)
	stat, err := os.Stat(sessionsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !stat.ModTime().Equal(past) {
		t.Fatalf("second noteOMPRPCTranscript rewrote sessions.v2.json (mtime %v -> %v)", past, stat.ModTime())
	}

	// While the transcript file exists, resume succeeds with --resume <file>.
	launch := agentspec.Launch{Command: []string{"omp", "--mode", "rpc"}}
	target, err := prepareOMPRPCLaunch(&launch, saved, true, false)
	if err != nil {
		t.Fatalf("prepareOMPRPCLaunch with existing transcript failed: %v", err)
	}
	if target.id != "conv-evidence" || target.file != transcriptPath {
		t.Fatalf("resume target = %+v; want id=%q file=%q", target, "conv-evidence", transcriptPath)
	}

	// Once the file is deleted, resume must be refused because OMPTranscriptExpected is true.
	if err := os.Remove(transcriptPath); err != nil {
		t.Fatal(err)
	}
	launchAfterDelete := agentspec.Launch{Command: []string{"omp", "--mode", "rpc"}}
	if _, err := prepareOMPRPCLaunch(&launchAfterDelete, saved, true, false); err == nil {
		t.Fatal("prepareOMPRPCLaunch allowed resume after expected transcript file was deleted")
	}
}

func TestOMPReadFramesNotesTranscriptOnMessageEndAgentEndAndExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		emit func(t *testing.T, b *ompRPCBridge, serverOutW io.WriteCloser)
	}{
		{
			name: "message_end",
			emit: func(t *testing.T, _ *ompRPCBridge, serverOutW io.WriteCloser) {
				sendOMPFrame(t, serverOutW, omprpc.MessageEndEvent{
					Message: omprpc.AgentMessage{
						Value: omprpc.UserMessage{
							Content:   omprpc.MessageContent{String: new("hello")},
							Timestamp: 1,
						},
					},
				})
			},
		},
		{
			name: "agent_end",
			emit: func(t *testing.T, _ *ompRPCBridge, serverOutW io.WriteCloser) {
				sendOMPFrame(t, serverOutW, omprpc.AgentEndEvent{
					Messages:   []omprpc.AgentMessage{},
					Yielded:    new(false),
					IsTerminal: new(false),
				})
			},
		},
		{
			name: "exit",
			emit: func(t *testing.T, b *ompRPCBridge, serverOutW io.WriteCloser) {
				if err := serverOutW.Close(); err != nil {
					t.Fatal(err)
				}
				<-b.readDone
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			convID := "conv-" + tc.name
			transcriptPath := filepath.Join(t.TempDir(), convID+".jsonl")
			d, b, serverOutW, _ := newTestOMPRPCBridge(t, "sess-"+tc.name, convID, transcriptPath)
			go b.readFrames()
			t.Cleanup(func() {
				_ = serverOutW.Close()
				<-b.readDone
			})

			writeValidOMPTranscript(t, transcriptPath, convID)
			tc.emit(t, b, serverOutW)

			waitForWithin(t, 2*time.Second, "OMPTranscriptExpected marked true", func() bool {
				rec, ok := d.savedRecord(b.session.ID())
				return ok && rec.Conv.OMPTranscriptExpected
			})

			saved := mustTestRecord(t, d, b.session.ID())
			if err := os.Remove(transcriptPath); err != nil {
				t.Fatal(err)
			}
			launch := agentspec.Launch{Command: []string{"omp", "--mode", "rpc"}}
			if _, err := prepareOMPRPCLaunch(&launch, saved, true, false); err == nil {
				t.Fatal("prepareOMPRPCLaunch allowed resume after observed transcript file was deleted")
			}
		})
	}
}

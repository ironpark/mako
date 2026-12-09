package codexbridge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCodexStartupCoordinatorSerializesSameHome(t *testing.T) {
	var coord StartupCoordinator
	homeA := filepath.Join(t.TempDir(), "codex-a")
	homeB := filepath.Join(t.TempDir(), "codex-b")

	// 1. First holder acquires homeA.
	rel1, err := coord.Acquire(t.Context(), homeA)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}

	// 2. Different homeB acquires immediately without waiting for homeA.
	relB, err := coord.Acquire(t.Context(), homeB)
	if err != nil {
		t.Fatalf("acquire homeB: %v", err)
	}
	relB()

	// 3. Cancelled waiter B on homeA must NOT let waiter C pass active holder 1.
	ctxB, cancelB := context.WithCancel(t.Context())
	errB := make(chan error, 1)
	go func() {
		_, err := coord.Acquire(ctxB, homeA)
		errB <- err
	}()
	time.Sleep(15 * time.Millisecond)

	var enteredC atomic.Bool
	doneC := make(chan struct{})
	go func() {
		relC, err := coord.Acquire(t.Context(), homeA)
		if err != nil {
			t.Errorf("acquire C: %v", err)
			return
		}
		enteredC.Store(true)
		relC()
		close(doneC)
	}()
	time.Sleep(15 * time.Millisecond)

	cancelB()
	if err := <-errB; err == nil {
		t.Fatal("expected cancelled waiter B to return error")
	}
	time.Sleep(20 * time.Millisecond)
	if enteredC.Load() {
		t.Fatal("waiter C entered homeA before holder 1 released!")
	}

	rel1()
	select {
	case <-doneC:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter C did not acquire after holder 1 released")
	}
}

func TestBuildCodexRemoteTUICommandRestartOmitsInitialPrompt(t *testing.T) {
	split := appserver.SplitRemoteLaunch([]string{
		"codex", "--model", "gpt-6.2-sol", "--dangerously-bypass-approvals-and-sandbox", "--", "-initial-task",
	})
	tr := &codexAppServerTransport{
		extraTUIArgs: []string{"--remote-auth-token-env", "MAKO_CODEX_WS_TOKEN"},
		extraTUIEnv:  map[string]string{"MAKO_CODEX_WS_TOKEN": "tok-123"},
	}

	resumedCmd, env := buildCodexRemoteTUICommand(split, tr, "ws://127.0.0.1:4321", "th-1", false)
	joined := strings.Join(resumedCmd, " ")
	if strings.Contains(joined, "-initial-task") {
		t.Fatalf("restart resumed command leaked initial prompt: %q", resumedCmd)
	}
	if !strings.Contains(joined, "--remote ws://127.0.0.1:4321") || !strings.Contains(joined, "resume --model gpt-6.2-sol th-1") {
		t.Fatalf("unexpected resumed command: %q", resumedCmd)
	}
	if env["MAKO_CODEX_WS_TOKEN"] != "tok-123" {
		t.Fatalf("extraTUIEnv = %v", env)
	}

	freshCmd, _ := buildCodexRemoteTUICommand(split, tr, "ws://127.0.0.1:4321", "", false)
	freshJoined := strings.Join(freshCmd, " ")
	if strings.Contains(freshJoined, "-initial-task") || strings.Contains(freshJoined, " resume ") {
		t.Fatalf("fresh restart command unexpected: %q", freshCmd)
	}
	if !strings.Contains(freshJoined, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("fresh restart command missing NewTUIArgs: %q", freshCmd)
	}
}

func TestManagerRegistryAndRunIfCurrent(t *testing.T) {
	m := NewManager(ManagerConfig{})
	b1 := NewBridge(t.Context(), "s1", nil, nil, nil, nil)
	b2 := NewBridge(t.Context(), "s1", nil, nil, nil, nil)

	m.Register("s1", b1)
	if m.Get("s1") != b1 {
		t.Fatal("Get(s1) != b1")
	}
	if ids := m.SessionIDs(); len(ids) != 1 || ids[0] != "s1" {
		t.Fatalf("SessionIDs = %v, want [s1]", ids)
	}
	ran := false
	if m.RunIfCurrent("s1", b2, func() { ran = true }) || ran {
		t.Fatal("RunIfCurrent matched non-current bridge")
	}
	if !m.RunIfCurrent("s1", b1, func() { ran = true }) || !ran {
		t.Fatal("RunIfCurrent failed for current bridge")
	}
	if m.Remove("s1", b2) {
		t.Fatal("Remove removed non-matching bridge")
	}
	if !m.Remove("s1", b1) || m.Get("s1") != nil {
		t.Fatal("Remove failed for matching bridge")
	}
	m.Register("s1", b2)
	m.CloseAll()
	if len(m.SessionIDs()) != 0 {
		t.Fatalf("SessionIDs after CloseAll = %v, want empty", m.SessionIDs())
	}
}

// TestForceRestartCodexBridgeReleasesOldTaskEpochWhenClosedMidRestart verifies
// that ForceRestart does not leak its previous task-bridge epoch if the bridge
// closes (or advances epoch) between clearing b.taskEpoch and rebinding on the
// session — covering both the nil-session fallback and the non-nil session
// `!rebound` (`b.closed` and `b.epoch != targetEpoch`) paths.
func TestForceRestartCodexBridgeReleasesOldTaskEpochWhenClosedMidRestart(t *testing.T) {
	t.Run("nil_session_releases_oldSess_epoch", func(t *testing.T) {
		srv := startMockCodexWSServer(t, func(json.RawMessage, string, json.RawMessage, func(any)) {})
		client, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		s, err := session.Start(session.Spec{
			ID:      "codex-restart-epoch-release-nil",
			NodeID:  "test-node",
			Agent:   "codex",
			Project: t.TempDir(),
			Command: testSleepCommand(),
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		m := NewManager(ManagerConfig{StaticRuntime: bridgehost.RuntimeConfig{Lifetime: t.Context()}})

		s.SetConversation("th-epoch", "")
		b := NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
		b.session = s
		oldEpoch := s.BindTaskBridge()
		b.mu.Lock()
		b.taskEpoch = oldEpoch
		b.mu.Unlock()

		// Report a bridge task under oldEpoch; log fallback must stay suppressed
		// while oldEpoch is bound.
		s.ReportBridgeTasks("th-epoch", oldEpoch, []*protocol.BackgroundTask{{Id: "bridge-1", Status: "running"}})
		s.ReportTasks("th-epoch", []*protocol.BackgroundTask{{Id: "log-1", Status: "running"}})
		if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bridge-1" {
			t.Fatalf("tasks while bridge epoch bound = %+v, want [bridge-1]", got)
		}

		// Passing nil session exercises the oldSess != nil && oldTaskEpoch != 0 release path.
		b.SetRestartServer(func(context.Context, string, RestartOverrides) (*RestartOutcome, error) {
			b.Close()
			return nil, context.Canceled
		})
		_, _ = m.ForceRestart(nil, b)

		// Old task epoch must be released so log task polling regains authority.
		s.ReportTasks("th-epoch", []*protocol.BackgroundTask{{Id: "log-after-release", Status: "running"}})
		if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-after-release" {
			t.Fatalf("tasks after oldTaskEpoch release = %+v, want [log-after-release]", got)
		}
	})

	cases := []struct {
		name   string
		mutate func(b *Bridge)
	}{
		{
			name:   "not_rebound_when_bridge_closed_before_rebind",
			mutate: func(b *Bridge) { b.Close() },
		},
		{
			name: "not_rebound_when_epoch_advanced_before_rebind",
			mutate: func(b *Bridge) {
				b.mu.Lock()
				b.epoch++
				b.mu.Unlock()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startMockCodexWSServer(t, func(json.RawMessage, string, json.RawMessage, func(any)) {})
			client, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			s, err := session.StartHeadless(session.Spec{
				ID:      "codex-not-rebound-" + tc.name,
				NodeID:  "test-node",
				Agent:   "codex",
				Project: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.ExitHeadless(0)

			liveSink := &blockingLiveSink{release: make(chan struct{})}
			m := NewManager(ManagerConfig{
				Hooks:         bridgehost.Hooks{Live: liveSink},
				StaticRuntime: bridgehost.RuntimeConfig{Lifetime: t.Context()},
			})

			s.SetConversation("th-not-rebound", "")
			b := NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
			defer b.Close()
			b.session = s
			oldEpoch := s.BindTaskBridge()
			b.mu.Lock()
			b.taskEpoch = oldEpoch
			b.ensureInitLocked()
			swapped := b.swapped
			b.mu.Unlock()
			b.SetRestartServer(func(context.Context, string, RestartOverrides) (*RestartOutcome, error) {
				return nil, context.Canceled
			})

			s.ReportBridgeTasks("th-not-rebound", oldEpoch, []*protocol.BackgroundTask{{Id: "bridge-1", Status: "running"}})
			s.ReportTasks("th-not-rebound", []*protocol.BackgroundTask{{Id: "log-1", Status: "running"}})
			if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bridge-1" {
				t.Fatalf("tasks while bridge epoch bound = %+v, want [bridge-1]", got)
			}

			// Block ClearLive until release is closed so ForceRestart(s, b) captures
			// oldTaskEpoch, clears b.taskEpoch = 0, signals b.swapped, and pauses
			// right before the !rebound check.
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = m.ForceRestart(s, b)
			}()

			select {
			case <-swapped:
			case <-time.After(3 * time.Second):
				close(liveSink.release)
				t.Fatal("ForceRestart did not reach swap barrier")
			}

			tc.mutate(b)

			s.ReportTasks("th-not-rebound", []*protocol.BackgroundTask{{Id: "log-still-blocked", Status: "running"}})
			if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bridge-1" {
				close(liveSink.release)
				t.Fatalf("oldTaskEpoch was unexpectedly released before !rebound branch: %+v", got)
			}

			close(liveSink.release)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("ForceRestart did not finish")
			}

			s.ReportTasks("th-not-rebound", []*protocol.BackgroundTask{{Id: "log-after-not-rebound", Status: "running"}})
			if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-after-not-rebound" {
				t.Fatalf("tasks after !rebound release = %+v, want [log-after-not-rebound]", got)
			}
		})
	}
}

package session

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestStartHeadlessLifecycle(t *testing.T) {
	t.Parallel()
	var closed atomic.Int32
	s, err := StartHeadless(Spec{
		ID:      "acp-headless-1",
		NodeID:  "node-1",
		Agent:   "copilot",
		Project: t.TempDir(),
		Caps:    protocol.CapChat | protocol.CapHooks,
		OnClose: func() error {
			closed.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !s.IsHeadless() {
		t.Fatal("expected headless session")
	}
	info := s.Info()
	if !info.GetHeadless() {
		t.Fatal("session info did not publish headless mode")
	}
	if info.GetState() != protocol.StateRunning || info.GetStatus() != protocol.AgentIdle {
		t.Fatalf("unexpected initial info: state=%q status=%q", info.GetState(), info.GetStatus())
	}
	if info.GetCaps()&protocol.CapChat == 0 || info.GetCaps()&protocol.CapHooks == 0 {
		t.Fatalf("missing explicit caps: %d", info.GetCaps())
	}

	s.SetDynamicModels([]string{"gpt-5", "claude-sonnet"})
	s.SetDynamicModes([]string{"default", "plan"})
	s.SetDynamicEfforts([]string{"low", "high"})
	ctrls := s.Info().GetControls()
	if len(ctrls.GetModels()) != 2 || len(ctrls.GetModes()) != 2 || len(ctrls.GetEfforts()) != 2 {
		t.Fatalf("unexpected dynamic controls: %+v", ctrls)
	}

	s.FeedVirtual([]byte("ACP connected (v2)\r\n"))
	snap, err := s.Snapshot(false)
	if err != nil || !strings.Contains(snap.GetText(), "ACP connected (v2)") {
		t.Fatalf("snapshot = %q, %v", snap.GetText(), err)
	}
	if err := s.Resize(100, 30); err != nil {
		t.Fatalf("Resize failed: %v", err)
	}
	if _, err := s.Write([]byte("x")); err == nil {
		t.Fatal("expected Write to fail on headless session")
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if closed.Load() != 1 {
		t.Fatalf("OnClose called %d times, want 1", closed.Load())
	}
	<-s.Done()
	if s.Info().GetState() != protocol.StateExited {
		t.Fatalf("state after Close = %q, want exited", s.Info().GetState())
	}
	// Snapshot after exit still returns captured final screen.
	finalSnap, err := s.Snapshot(false)
	if err != nil || !strings.Contains(finalSnap.GetText(), "ACP connected (v2)") {
		t.Fatalf("final snapshot = %q, %v", finalSnap.GetText(), err)
	}
	// Second Close is safe and idempotent.
	if err := s.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if closed.Load() != 1 {
		t.Fatalf("OnClose called %d times on double Close, want 1", closed.Load())
	}
}

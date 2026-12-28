package session

import (
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSetDynamicCapsWakesChangedAndOnChangeAtomically(t *testing.T) {
	t.Parallel()
	var onChangeCount atomic.Int32
	s, err := StartHeadless(Spec{
		ID:       "dyn-1",
		NodeID:   "n1",
		Agent:    "acp-agent",
		Caps:     protocol.CapChat | protocol.CapACP | protocol.CapForkTip, // dynamic bit in Spec.Caps must be ignored
		OnChange: func() { onChangeCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	onChangeCount.Store(0) // ignore initial StartHeadless publish notification

	// Spec.Caps must not leak bits 8..11 into SessionInfo.Caps.
	if got := s.Info().GetCaps(); got&DynamicSessionCapMask != 0 {
		t.Fatalf("initial dynamic caps = %#x, want 0", got&DynamicSessionCapMask)
	}

	ch1 := s.Changed()
	// Non-dynamic bits passed to SetDynamicCaps must be masked out.
	s.SetDynamicCaps(protocol.CapRewindFresh | protocol.CapForkTip | protocol.CapLaunchFastFlag)

	select {
	case <-ch1:
	default:
		t.Fatal("SetDynamicCaps did not wake Session.Changed()")
	}
	if onChangeCount.Load() != 1 {
		t.Fatalf("OnChange calls = %d, want 1", onChangeCount.Load())
	}
	if got := s.Info().GetCaps(); got&DynamicSessionCapMask != (protocol.CapRewindFresh | protocol.CapForkTip) {
		t.Fatalf("dynamic caps = %#x, want CapRewindFresh|CapForkTip", got&DynamicSessionCapMask)
	}
	if got := s.Info().GetCaps(); got&protocol.CapLaunchFastFlag != 0 {
		t.Fatalf("non-dynamic bit leaked into SessionInfo.Caps: %#x", got)
	}

	// No-op update must not wake Changed() or OnChange().
	chNoop := s.Changed()
	s.SetDynamicCaps(protocol.CapRewindFresh | protocol.CapForkTip)
	select {
	case <-chNoop:
		t.Fatal("no-op SetDynamicCaps unexpectedly woke Changed()")
	default:
	}
	if onChangeCount.Load() != 1 {
		t.Fatalf("OnChange calls after no-op = %d, want 1", onChangeCount.Load())
	}

	// Clearing CapForkTip wakes both Changed() and OnChange().
	ch2 := s.Changed()
	s.SetDynamicCaps(protocol.CapRewindFresh)
	select {
	case <-ch2:
	default:
		t.Fatal("clearing CapForkTip did not wake Changed()")
	}
	if onChangeCount.Load() != 2 {
		t.Fatalf("OnChange calls after clear = %d, want 2", onChangeCount.Load())
	}
	if got := s.Info().GetCaps(); got&DynamicSessionCapMask != protocol.CapRewindFresh {
		t.Fatalf("dynamic caps after clear = %#x, want CapRewindFresh", got&DynamicSessionCapMask)
	}
}

func TestSetDynamicCapsMaskedForRemoteSessions(t *testing.T) {
	t.Parallel()
	var onChangeCount atomic.Int32
	s, err := StartHeadless(Spec{
		ID:       "dyn-remote",
		NodeID:   "ssh:box",
		Agent:    "claude",
		Remote:   true,
		OnChange: func() { onChangeCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	onChangeCount.Store(0) // ignore initial StartHeadless publish notification

	ch := s.Changed()
	s.SetDynamicCaps(protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh | protocol.CapForkTip)
	select {
	case <-ch:
		t.Fatal("remote session SetDynamicCaps should be masked to 0 and not fire Changed()")
	default:
	}
	if onChangeCount.Load() != 0 {
		t.Fatalf("OnChange calls for remote session = %d, want 0", onChangeCount.Load())
	}
	info := s.Info()
	if info.GetCaps()&DynamicSessionCapMask != 0 {
		t.Fatalf("remote session dynamic caps = %#x, want 0", info.GetCaps()&DynamicSessionCapMask)
	}
	if info.GetCaps()&protocol.CapDirectSSH == 0 {
		t.Fatalf("remote session missing CapDirectSSH: %#x", info.GetCaps())
	}
}

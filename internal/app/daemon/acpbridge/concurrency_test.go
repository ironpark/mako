package acpbridge

import (
	"fmt"
	"sync"
	"testing"

	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestBridgeCollapsedLockDomainsConcurrentRace exercises the unified leaf state
// lock (mu), wire/checkpoint lock (applyMu), and transcript lock (transcriptMu)
// across concurrent session updates, checkpoint captures, permission grants,
// control reads, transcript path reads, and manager registry operations under
// -race to prove deadlock-freedom and race-freedom.
func TestBridgeCollapsedLockDomainsConcurrentRace(t *testing.T) {
	mgr := newTestManager(t, ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: t.TempDir(),
			RunDir:    func() (string, error) { return t.TempDir(), nil },
		},
	})
	b := mgr.NewBridge(BridgeOptions{
		SessionID:    "race-sess",
		AgentName:    "test-agent",
		Project:      t.TempDir(),
		ProtoVersion: "v2",
		ACPSessionID: "acp-race-1",
	})
	b.agent = &router.Agent{
		V2Init: &acp2.InitializeResponse{
			ProtocolVersion: acp2.ProtocolVersion,
			Info:            acp2.Implementation{Name: "race", Version: "1.0"},
			Capabilities: &acp2.AgentCapabilities{
				Session: &acp2.SessionCapabilities{
					Fork: &acp2.SessionForkCapabilities{},
				},
			},
		},
	}
	b.mu.Lock()
	b.supportsRes = true
	b.supportsFork = true
	b.mu.Unlock()

	mgr.Set("race-sess", b)
	defer mgr.CloseAll()

	var wg sync.WaitGroup
	const workers = 6
	const iters = 80

	// 1. Streaming text, thought, tool, terminal, config, and command updates.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			_ = b.HandleSessionUpdate(t.Context(), acpproto.SessionUpdate{
				SessionID: "acp-race-1",
				Version:   acpproto.Version2,
				Body: acpproto.AgentMessageChunk{
					MessageID: "m1",
					Text:      fmt.Sprintf("chunk-%d ", i),
				},
			})
			_ = b.HandleSessionUpdate(t.Context(), acpproto.SessionUpdate{
				SessionID: "acp-race-1",
				Version:   acpproto.Version2,
				Body: acpproto.ToolCallUpdate{
					ID:     fmt.Sprintf("tool-%d", i%8),
					Name:   "bash",
					Kind:   "execute",
					Status: "in_progress",
				},
			})
			_ = b.HandleSessionUpdate(t.Context(), acpproto.SessionUpdate{
				SessionID: "acp-race-1",
				Version:   acpproto.Version2,
				Body: acpproto.TerminalOutputChunk{
					TerminalID: fmt.Sprintf("term-%d", i%4),
					Data:       []byte("out\n"),
				},
			})
			_ = b.HandleSessionUpdate(t.Context(), acpproto.SessionUpdate{
				SessionID: "acp-race-1",
				Version:   acpproto.Version2,
				Body: acpproto.CurrentModeUpdate{
					ModeID: "code",
				},
			})
		}
	}()

	// 2. Concurrent checkpoint captures & restores into isolated bridges.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			p, err := b.buildACPCheckpoint(uint64(i + 1))
			if err != nil {
				t.Errorf("buildACPCheckpoint(%d): %v", i, err)
				return
			}
			dst := &Bridge{}
			if err := dst.restoreACPCheckpoint(p); err != nil {
				t.Errorf("restoreACPCheckpoint(%d): %v", i, err)
				return
			}
		}
	}()

	// 3. Concurrent permission grant record/consume & read-only mode queries.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iters {
			target := fmt.Sprintf("/tmp/file-%d.txt", i%5)
			b.recordPermGrantKey(protocol.ToolWrite, target)
			_ = b.PermGrantCount()
			_ = b.consumePermGrant(protocol.ToolWrite, target)
			_ = b.IsReadOnlyMode()
		}
	}()

	// 4. Concurrent capability, control, command, and manager registry readers.
	for range workers - 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				_ = b.CanFork()
				_ = b.CanResume()
				_, _ = b.SelectedModelEffort()
				_ = b.AvailableCommands()
				_ = b.CancelGen()
				_ = b.QueuedV1Prompts()
				_ = b.TranscriptPath()
				_ = mgr.SessionResumable("race-sess")
				_ = mgr.SessionIDs()
			}
		}()
	}

	wg.Wait()
}

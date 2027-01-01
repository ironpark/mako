package daemon

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestLaneForTypeSeparatesBulkFromControl(t *testing.T) {
	t.Parallel()
	for _, typ := range []protocol.Type{
		protocol.TypeAttach,
		protocol.TypeTunnel,
		protocol.TypeForwardDial,
		protocol.TypeRemoteForwardListen,
		protocol.TypeRemoteForwardAccept,
		protocol.TypeForwardSSHAgent,
		protocol.TypeDeviceConn,
		protocol.TypeDeviceListen,
		protocol.TypeDeviceAccept,
		protocol.TypeReadFile,
		protocol.TypeWriteFile,
		protocol.TypeStageFile,
	} {
		if got := laneForType(typ); got != p2p.LaneBulk {
			t.Errorf("laneForType(%v) = %v, want LaneBulk", typ, got)
		}
	}
	for _, typ := range []protocol.Type{
		protocol.TypeReadChat,
		protocol.TypeAnswerApproval,
		protocol.TypeWatchChat,
		protocol.TypeSubscribeSession,
		protocol.TypeWatchMessages,
		protocol.TypeWatchFiles,
		protocol.TypeWatchBlock,
		protocol.TypeOpenSession,
		protocol.TypeRelayAgentMessage,
		protocol.TypeListDir,
	} {
		if got := laneForType(typ); got != p2p.LaneControl {
			t.Errorf("laneForType(%v) = %v, want LaneControl", typ, got)
		}
	}
}

// TestManyConcurrentRemoteAttachesDoNotHitIVNPStreamCap verifies that a client
// daemon can hold 40 simultaneous attached terminal streams (exceeding IVNP's
// maxInboundStreamsPerPeer=32) to one remote node while control RPCs continue
// completing promptly over LaneControl.
func TestManyConcurrentRemoteAttachesDoNotHitIVNPStreamCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("loudSession uses POSIX sh")
	}
	laptop := meshDaemon(t, "laptop")
	server := meshDaemon(t, "server", p2pAddr(laptop))
	letIn(t, server, laptop)
	letIn(t, laptop, server)
	loudSession(t, server)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	cli := dialDaemon(t, laptop)
	waitFor(t, "the server's loud session on laptop", func() bool { return lists(ctx, cli, "loud") })

	const attaches = 40
	atts := make([]*client.Attachment, attaches)
	var wg sync.WaitGroup
	errs := make(chan error, attaches)

	for i := range attaches {
		wg.Go(func() {
			att, err := cli.AttachStream(ctx, &protocol.Attach{
				SessionId: "loud",
				NodeId:    server.config().NodeID,
				Replay:    true,
			})
			if err != nil {
				errs <- err
				return
			}
			atts[i] = att
			// Read until we observe at least one live output chunk (past snapshot).
			for {
				ev, err := att.Recv()
				if err != nil {
					errs <- err
					return
				}
				if ev.Kind == protocol.EventOutput && len(ev.Data) > 0 {
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	defer func() {
		for _, att := range atts {
			if att != nil {
				_ = att.Close()
			}
		}
	}()
	for err := range errs {
		t.Fatalf("concurrent remote attach failed: %v", err)
	}

	// While all 40 remote bulk attaches remain open and streaming, run control
	// RPCs against the same remote node to confirm LaneControl stays unblocked.
	for i := range 10 {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := cli.ListDir(rctx, &protocol.ListDir{NodeId: server.config().NodeID, Path: server.dir})
		rcancel()
		if err != nil {
			t.Fatalf("control RPC %d failed while 40 attaches open: %v", i, err)
		}
	}
}

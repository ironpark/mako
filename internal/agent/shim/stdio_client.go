package shim

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/shimwire"
)

// StdioEvent is an ordered ACP frame. Seq is the RPC_RECV sequence or the
// REPLAY_DONE high-water mark. Line excludes the NDJSON delimiter.
type StdioEvent struct {
	Type       shimwire.FrameType
	Seq        uint64
	Line       []byte
	Checkpoint *shimwire.ACPCheckpointPayload
	Orphan     *shimwire.OrphanRPCResultPayload
	Exited     *shimwire.ExitedPayload
	Err        error
}

// StdioClient owns the event reader of an authenticated stdio connection.
type StdioClient struct {
	*Client
	events chan StdioEvent
	stop   chan struct{}
	once   sync.Once
}

// SpawnStdio starts a stdio shim and authenticates its first controller.
func SpawnStdio(ctx context.Context, binPath, runDir string, cfg shimwire.BootConfig) (*StdioClient, shimwire.Metadata, error) {
	cfg.Mode = shimwire.ModeStdio
	return wrapStdio(Spawn(ctx, binPath, runDir, cfg))
}

// DialStdio authenticates a new controller using the persisted shim metadata.
func DialStdio(ctx context.Context, metaPath string) (*StdioClient, shimwire.Metadata, error) {
	return wrapStdio(Dial(ctx, metaPath))
}

func wrapStdio(c *Client, meta shimwire.Metadata, err error) (*StdioClient, shimwire.Metadata, error) {
	if err != nil {
		return nil, meta, err
	}
	sc, err := NewStdioClient(c)
	if err != nil {
		_ = c.Detach()
	}
	return sc, meta, err
}

// NewStdioClient takes over c's Events stream. Call before Attach.
func NewStdioClient(c *Client) (*StdioClient, error) {
	if c == nil || c.Hello().Mode != shimwire.ModeStdio {
		return nil, errors.New("shim: expected stdio connection")
	}
	s := &StdioClient{Client: c, events: make(chan StdioEvent), stop: make(chan struct{})}
	go s.readEvents()
	return s, nil
}

func (s *StdioClient) readEvents() {
	defer close(s.events)
	for e := range s.Client.Events() {
		ev := StdioEvent{Type: e.Type, Err: e.Err, Exited: e.Exited, Seq: e.ReplayDoneSeq}
		switch e.Type {
		case shimwire.FrameRPCRecv:
			ev.Seq, ev.Line, ev.Err = shimwire.DecodeRPCRecv(e.Data)
		case shimwire.FrameACPCheckpointData:
			ev.Checkpoint = new(shimwire.ACPCheckpointPayload)
			ev.Err = json.Unmarshal(e.Data, ev.Checkpoint)
		case shimwire.FrameOrphanRPCResult:
			ev.Orphan = new(shimwire.OrphanRPCResultPayload)
			ev.Err = json.Unmarshal(e.Data, ev.Orphan)
		}
		select {
		case s.events <- ev:
		case <-s.stop:
			// The underlying Client reader may already be blocked on Events.
			// Drain until socket closure so Detach/Close/Reap always complete.
			for range s.Client.Events() {
			}
			return
		}
	}
}

// Events returns checkpoint, replay, live RPC, orphan, and exit events in wire order.
func (s *StdioClient) Events() <-chan StdioEvent { return s.events }

// SendRPC writes a single JSON-RPC message to the child.
func (c *Client) SendRPC(line []byte) error {
	p, err := shimwire.EncodeRPCSend(line)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return shimwire.WriteFrame(c.conn, shimwire.FrameRPCSend, 0, p)
}

// SendAck acknowledges receipt through seq and releases host buffer space.
func (c *Client) SendAck(seq uint64) error {
	return c.writeJSON(shimwire.FrameAckRecv, shimwire.AckRecvPayload{Seq: seq})
}

// SendACPCheckpoint saves the controller's latest in-memory recovery state.
func (c *Client) SendACPCheckpoint(p shimwire.ACPCheckpointPayload) error {
	return c.writeJSON(shimwire.FrameACPCheckpoint, p)
}

func (s *StdioClient) stopEvents()                     { s.once.Do(func() { close(s.stop) }) }
func (s *StdioClient) Detach() error                   { s.stopEvents(); return s.Client.Detach() }
func (s *StdioClient) Close(grace time.Duration) error { s.stopEvents(); return s.Client.Close(grace) }
func (s *StdioClient) Reap() error                     { s.stopEvents(); return s.Client.Reap() }

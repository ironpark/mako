package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/corewire"
)

// StdioEvent is an ordered ACP frame. Seq is the RPC_RECV sequence or the
// REPLAY_DONE high-water mark. Line excludes the NDJSON delimiter.
type StdioEvent struct {
	Type       corewire.FrameType
	Seq        uint64
	Line       []byte
	Checkpoint *corewire.ACPCheckpointPayload
	Orphan     *corewire.OrphanRPCResultPayload
	Exited     *corewire.ExitedPayload
	Err        error
}

// StdioClient owns the event reader of an authenticated stdio connection.
type StdioClient struct {
	*Client
	events chan StdioEvent
	stop   chan struct{}
	once   sync.Once
}

// SpawnStdio starts a stdio core and authenticates its first controller.
func SpawnStdio(ctx context.Context, binPath, runDir string, cfg corewire.BootConfig) (*StdioClient, corewire.Metadata, error) {
	cfg.Mode = corewire.ModeStdio
	return wrapStdio(Spawn(ctx, binPath, runDir, cfg))
}

// DialStdio authenticates a new controller using the persisted core metadata.
func DialStdio(ctx context.Context, metaPath string) (*StdioClient, corewire.Metadata, error) {
	return wrapStdio(Dial(ctx, metaPath))
}

func wrapStdio(c *Client, meta corewire.Metadata, err error) (*StdioClient, corewire.Metadata, error) {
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
	if c == nil || c.Hello().Mode != corewire.ModeStdio {
		return nil, errors.New("core: expected stdio connection")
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
		case corewire.FrameRPCRecv:
			ev.Seq, ev.Line, ev.Err = corewire.DecodeRPCRecv(e.Data)
		case corewire.FrameACPCheckpointData:
			ev.Checkpoint = new(corewire.ACPCheckpointPayload)
			ev.Err = json.Unmarshal(e.Data, ev.Checkpoint)
		case corewire.FrameOrphanRPCResult:
			ev.Orphan = new(corewire.OrphanRPCResultPayload)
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

// SendRPC writes a single JSON-RPC message to the child. One longer than the
// core takes is refused with corewire.ErrRPCTooLong before any of it is sent.
func (c *Client) SendRPC(line []byte) error {
	p, err := corewire.EncodeRPCSend(line)
	if err != nil {
		return err
	}
	if !c.hello.LongMessages && len(p) > corewire.MaxFramePayload {
		return fmt.Errorf("%w: %d bytes exceeds the %d this session's mako-core takes; restart the session to lift it",
			corewire.ErrRPCTooLong, len(p), corewire.MaxFramePayload)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return corewire.WriteMessage(c.conn, corewire.FrameRPCSend, p)
}

// SendAck acknowledges receipt through seq and releases host buffer space.
func (c *Client) SendAck(seq uint64) error {
	return c.writeJSON(corewire.FrameAckRecv, corewire.AckRecvPayload{Seq: seq})
}

// SendACPCheckpoint saves the controller's latest in-memory recovery state.
func (c *Client) SendACPCheckpoint(p corewire.ACPCheckpointPayload) error {
	return c.writeJSON(corewire.FrameACPCheckpoint, p)
}

func (s *StdioClient) stopEvents()                     { s.once.Do(func() { close(s.stop) }) }
func (s *StdioClient) Detach() error                   { s.stopEvents(); return s.Client.Detach() }
func (s *StdioClient) Close(grace time.Duration) error { s.stopEvents(); return s.Client.Close(grace) }
func (s *StdioClient) Reap() error                     { s.stopEvents(); return s.Client.Reap() }

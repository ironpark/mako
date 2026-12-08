package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/corewire"
)

const (
	maxWriteChunk   = 64 << 10
	writeAckTimeout = 5 * time.Second
)

var (
	// ErrWriteNotSent reports that a core Write failed before any bytes were
	// transmitted to mako-core (for example, the controller socket was already
	// closed), so reconnecting and retrying the write is safe.
	ErrWriteNotSent = errors.New("core: write not sent (disconnected)")

	// ErrWriteUnconfirmed reports that FrameWrite was sent on the wire but the
	// controller socket closed before mako-core confirmed PTY delivery.
	ErrWriteUnconfirmed = errors.New("core: write unconfirmed (disconnected before ack)")
)

// Event represents a frame or terminal error delivered from a connected core.
type Event struct {
	Type          corewire.FrameType
	SeqEnd        uint64
	Data          []byte
	CheckpointHdr corewire.CheckpointHeader
	ReplayDoneSeq uint64
	Idle          bool
	Exited        *corewire.ExitedPayload
	Err           error
}

// Client is an authenticated controller connection to a running mako-session core.
type Client struct {
	conn  net.Conn
	hello corewire.HelloPayload

	writeMu    sync.Mutex
	writeSeq   atomic.Uint64
	ackMu      sync.Mutex
	pendingAck map[uint64]chan corewire.WriteAckPayload
	detachOnce sync.Once
	events     chan Event
	closing    chan struct{}
	done       chan struct{}
}

// Spawn launches a detached mako-session core process in runDir using binPath,
// sends BootConfig once over an anonymous pipe, waits for ReadyResult, and
// returns an authenticated Client together with the persisted Metadata.
func Spawn(ctx context.Context, binPath, runDir string, cfg corewire.BootConfig) (*Client, corewire.Metadata, error) {
	if binPath == "" {
		return nil, corewire.Metadata{}, errors.New("core: empty binPath")
	}
	if runDir == "" {
		return nil, corewire.Metadata{}, errors.New("core: empty runDir")
	}
	if _, err := corewire.FileKey(cfg.SessionID, cfg.RunID); err != nil {
		return nil, corewire.Metadata{}, err
	}
	if cfg.Mode == "" {
		return nil, corewire.Metadata{}, errors.New("core: empty BootConfig mode")
	}

	metaPath, err := corewire.MetadataPath(runDir, cfg.SessionID, cfg.RunID)
	if err != nil {
		return nil, corewire.Metadata{}, err
	}
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o700); err != nil {
		return nil, corewire.Metadata{}, err
	}
	if _, err := makoenv.EnsureCoreSocketDir(runDir); err != nil {
		return nil, corewire.Metadata{}, err
	}
	if cfg.SockPath == "" {
		cfg.SockPath, err = corewire.SocketAddr(runDir, cfg.SessionID, cfg.RunID)
		if err != nil {
			return nil, corewire.Metadata{}, err
		}
	}
	if cfg.Token == "" {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, corewire.Metadata{}, err
		}
		cfg.Token = hex.EncodeToString(raw[:])
	}

	cfgR, cfgW, err := createInheritablePipe(true, false)
	if err != nil {
		return nil, corewire.Metadata{}, err
	}
	readyR, readyW, err := createInheritablePipe(false, true)
	if err != nil {
		_ = cfgR.Close()
		_ = cfgW.Close()
		return nil, corewire.Metadata{}, err
	}

	cmd, err := startDetachedCore(binPath, []string{"--mode", string(cfg.Mode), "--meta", metaPath}, cfgR, readyW)
	_ = cfgR.Close()
	_ = readyW.Close()
	if err != nil {
		_ = cfgW.Close()
		_ = readyR.Close()
		return nil, corewire.Metadata{}, fmt.Errorf("core: start mako-core: %w", err)
	}

	// Stream BootConfig asynchronously so payloads > pipe buffer never deadlock.
	writeErrCh := make(chan error, 1)
	go func() {
		err := json.NewEncoder(cfgW).Encode(cfg)
		cerr := cfgW.Close()
		if err == nil {
			err = cerr
		}
		writeErrCh <- err
	}()

	readyRes, readyErr := readReadyResult(ctx, readyR)
	_ = readyR.Close()
	if readyErr != nil {
		// Kill core and close write end BEFORE draining writeErrCh so a large
		// BootConfig blocked on a full OS pipe never deadlocks cancellation.
		_ = cfgW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		<-writeErrCh
		return nil, corewire.Metadata{}, readyErr
	}
	if readyRes.Error != "" {
		// Prefer the core's explicit boot error over any EPIPE from cfgW.
		_ = cfgW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		<-writeErrCh
		return nil, corewire.Metadata{}, fmt.Errorf("core: host boot failed: %s", readyRes.Error)
	}
	if werr := <-writeErrCh; werr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		return nil, corewire.Metadata{}, werr
	}

	// Reap the core child asynchronously if it exits while this process lives.
	go func() { _ = cmd.Wait() }()

	cleanupSpawned := func() {
		_ = cmd.Process.Kill()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		_ = os.Remove(metaPath)
		if runtime.GOOS != "windows" && cfg.SockPath != "" {
			_ = os.Remove(cfg.SockPath)
		}
	}

	meta, err := readMetadataFile(metaPath)
	if err != nil {
		cleanupSpawned()
		return nil, corewire.Metadata{}, err
	}

	client, err := DialAddr(ctx, cfg.SockPath, cfg.Token, cfg.SessionID, cfg.RunID)
	if err != nil {
		cleanupSpawned()
		return nil, corewire.Metadata{}, err
	}
	return client, meta, nil
}

func readReadyResult(ctx context.Context, r *os.File) (corewire.ReadyResult, error) {
	type res struct {
		ready corewire.ReadyResult
		err   error
	}
	ch := make(chan res, 1)
	go func() {
		var out corewire.ReadyResult
		err := json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&out)
		ch <- res{ready: out, err: err}
	}()

	select {
	case <-ctx.Done():
		_ = r.Close()
		return corewire.ReadyResult{}, ctx.Err()
	case out := <-ch:
		return out.ready, out.err
	}
}

func readMetadataFile(metaPath string) (corewire.Metadata, error) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return corewire.Metadata{}, err
	}
	var meta corewire.Metadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return corewire.Metadata{}, err
	}
	return meta, nil
}

// Dial connects to and authenticates with the core described by metaPath.
func Dial(ctx context.Context, metaPath string) (*Client, corewire.Metadata, error) {
	meta, err := readMetadataFile(metaPath)
	if err != nil {
		return nil, corewire.Metadata{}, err
	}
	key, err := corewire.FileKey(meta.SessionID, meta.RunID)
	if err != nil {
		return nil, corewire.Metadata{}, err
	}
	if key+".json" != filepath.Base(metaPath) {
		return nil, corewire.Metadata{}, fmt.Errorf("core: metadata filename %q does not match key %q", filepath.Base(metaPath), key)
	}
	runDir := filepath.Dir(filepath.Dir(filepath.Clean(metaPath)))
	addr, err := corewire.SocketAddr(runDir, meta.SessionID, meta.RunID)
	if err != nil {
		return nil, corewire.Metadata{}, err
	}
	c, err := DialAddr(ctx, addr, meta.Token, meta.SessionID, meta.RunID)
	if err != nil {
		return nil, corewire.Metadata{}, err
	}
	return c, meta, nil
}

// DialAddr connects to and authenticates with the core listening at addr.
func DialAddr(ctx context.Context, addr, token, sessionID, runID string) (*Client, error) {
	conn, hello, err := corewire.DialAndAuth(ctx, addr, token, sessionID, runID)
	if err != nil {
		return nil, err
	}
	c := &Client{
		conn:       conn,
		hello:      hello,
		pendingAck: make(map[uint64]chan corewire.WriteAckPayload),
		events:     make(chan Event, 64),
		closing:    make(chan struct{}),
		done:       make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// readLoop delivers frames until the core closes its side of the socket.
// Once Detach starts, events are no longer delivered but frames keep being
// read and discarded: done must mean the core has drained this client's
// frames and hung up, not merely that nobody is consuming Events any more.
func (c *Client) readLoop() {
	defer close(c.done)
	defer close(c.events)
	detaching := false
	for {
		f, err := corewire.ReadFrame(c.conn)
		if err != nil {
			if !detaching && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) &&
				!errors.Is(err, syscall.EPIPE) {
				select {
				case c.events <- Event{Err: err}:
				case <-c.closing:
				}
			}
			return
		}
		ev := Event{Type: f.Type}
		switch f.Type {
		case corewire.FrameOutput:
			seq, data, err := corewire.DecodeSeqDataPayload(f.Payload)
			if err != nil {
				ev.Err = err
			} else {
				ev.SeqEnd = seq
				ev.Data = data
			}
		case corewire.FrameCheckpointData:
			hdr, vt, err := corewire.DecodeCheckpointPayload(f.Payload)
			if err != nil {
				ev.Err = err
			} else {
				ev.CheckpointHdr = hdr
				ev.Data = vt
			}
		case corewire.FrameReplayDone:
			var p corewire.ReplayDonePayload
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				ev.Err = err
			} else {
				ev.ReplayDoneSeq = p.HeadSeq
			}
		case corewire.FrameIdleChanged:
			var p corewire.IdleChangedPayload
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				ev.Err = err
			} else {
				ev.Idle = p.Idle
			}
		case corewire.FrameExited:
			var p corewire.ExitedPayload
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				ev.Err = err
			} else {
				ev.Exited = &p
			}
		case corewire.FrameWriteAck:
			var ack corewire.WriteAckPayload
			if err := json.Unmarshal(f.Payload, &ack); err == nil {
				c.ackMu.Lock()
				ch := c.pendingAck[ack.ID]
				delete(c.pendingAck, ack.ID)
				c.ackMu.Unlock()
				if ch != nil {
					ch <- ack
				}
			}
			continue
		default:
			ev.Data = f.Payload
		}
		if detaching {
			continue
		}
		select {
		case c.events <- ev:
		case <-c.closing:
			detaching = true
		}
	}
}

// Hello returns the HelloPayload received upon authentication.
func (c *Client) Hello() corewire.HelloPayload { return c.hello }

// Events returns the ordered channel of frames/events from the core.
func (c *Client) Events() <-chan Event { return c.events }

// Done closes when the underlying controller connection finishes reading.
func (c *Client) Done() <-chan struct{} { return c.done }

// Attach requests replay from fromSeq (optionally preceded by the stored
// checkpoint) followed by live streaming.
func (c *Client) Attach(fromSeq uint64, includeCheckpoint bool) error {
	return c.writeJSON(corewire.FrameAttach, corewire.AttachPayload{
		FromSeq:           fromSeq,
		IncludeCheckpoint: includeCheckpoint,
	})
}

// Write sends raw input bytes to the child PTY. Acquires writeMu per chunk
// so control frames (Signal/Close/SendCheckpoint) can interleave cleanly.
// When the core advertises WriteAck, each chunk waits for confirmation that
// mako-core wrote the bytes to the child PTY (or returns the host error).
func (c *Client) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	select {
	case <-c.done:
		return 0, ErrWriteNotSent
	default:
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), maxWriteChunk)
		chunk := p[:n]
		if !c.hello.WriteAck {
			c.writeMu.Lock()
			err := corewire.WriteFrame(c.conn, corewire.FrameWrite, 0, chunk)
			c.writeMu.Unlock()
			if err != nil {
				if written == 0 {
					return 0, fmt.Errorf("%w: %w", ErrWriteNotSent, err)
				}
				return written, err
			}
			written += n
			p = p[n:]
			continue
		}

		id := c.writeSeq.Add(1)
		ackCh := make(chan corewire.WriteAckPayload, 1)
		c.ackMu.Lock()
		c.pendingAck[id] = ackCh
		c.ackMu.Unlock()

		payload := corewire.EncodeSeqDataPayload(id, chunk)
		c.writeMu.Lock()
		select {
		case <-c.done:
			c.writeMu.Unlock()
			c.ackMu.Lock()
			delete(c.pendingAck, id)
			c.ackMu.Unlock()
			if written == 0 {
				return 0, ErrWriteNotSent
			}
			return written, ErrWriteUnconfirmed
		default:
		}
		err := corewire.WriteFrame(c.conn, corewire.FrameWrite, corewire.FlagWriteAck, payload)
		c.writeMu.Unlock()
		if err != nil {
			c.ackMu.Lock()
			delete(c.pendingAck, id)
			c.ackMu.Unlock()
			if written == 0 {
				return 0, fmt.Errorf("%w: %w", ErrWriteNotSent, err)
			}
			return written, err
		}

		timer := time.NewTimer(writeAckTimeout)
		select {
		case ack := <-ackCh:
			timer.Stop()
			written += ack.Written
			if ack.Err != "" {
				return written, fmt.Errorf("core: pty write: %s", ack.Err)
			}
		case <-c.done:
			timer.Stop()
			c.ackMu.Lock()
			delete(c.pendingAck, id)
			c.ackMu.Unlock()
			// Drain an ack that may have raced with readLoop shutdown.
			select {
			case ack := <-ackCh:
				written += ack.Written
				if ack.Err != "" {
					return written, fmt.Errorf("core: pty write: %s", ack.Err)
				}
			default:
				return written, ErrWriteUnconfirmed
			}
		case <-timer.C:
			c.ackMu.Lock()
			delete(c.pendingAck, id)
			c.ackMu.Unlock()
			return written, errors.New("core: pty write ack timeout")
		}
		p = p[n:]
	}
	return written, nil
}

// Resize updates the child terminal dimensions and invalidates stale checkpoints.
func (c *Client) Resize(cols, rows, cellW, cellH uint16) error {
	return c.writeJSON(corewire.FrameResize, corewire.ResizePayload{
		Cols:  cols,
		Rows:  rows,
		CellW: cellW,
		CellH: cellH,
	})
}

// Signal forwards an OS signal to the child process.
func (c *Client) Signal(sig int) error {
	return c.writeJSON(corewire.FrameSignal, corewire.SignalPayload{Sig: sig})
}

// SendCheckpoint uploads a RAM-only VT active-screen checkpoint (<= 512 KiB).
func (c *Client) SendCheckpoint(hdr corewire.CheckpointHeader, vt []byte) error {
	payload, err := corewire.EncodeCheckpointPayload(hdr, vt)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return corewire.WriteFrame(c.conn, corewire.FrameCheckpoint, 0, payload)
}

// UpdateMeta atomically updates Codex/ACP/CleanupPaths metadata on the core.
func (c *Client) UpdateMeta(upd corewire.UpdateMetaPayload) error {
	return c.writeJSON(corewire.FrameUpdateMeta, upd)
}

// Close requests destructive shutdown of the child and its descendants (with
// grace duration) and waits for the core to close cleanly.
func (c *Client) Close(grace time.Duration) error {
	if err := c.writeJSON(corewire.FrameClose, corewire.ClosePayload{GraceMS: grace.Milliseconds()}); err != nil {
		_ = c.Detach()
		return err
	}
	wait := max(grace+5*time.Second, 5*time.Second)
	select {
	case <-c.done:
		return nil
	case <-time.After(wait):
		return c.Detach()
	}
}

// Reap acknowledges a lingered exited core, triggering immediate cleanup/exit.
func (c *Client) Reap() error {
	c.writeMu.Lock()
	err := corewire.WriteFrame(c.conn, corewire.FrameReap, 0, []byte("{}"))
	c.writeMu.Unlock()
	if err != nil {
		_ = c.Detach()
		return err
	}
	select {
	case <-c.done:
		return nil
	case <-time.After(5 * time.Second):
		return c.Detach()
	}
}

// Detach closes the controller socket without terminating the core or child.
// Half-closing the write side first ensures all frames already written by this
// client (such as FrameUpdateMeta or FrameCheckpoint) are read and flushed by
// mako-core before closing the socket, avoiding Linux AF_UNIX ECONNRESET drops
// when unread server output sits in the client receive buffer.
func (c *Client) Detach() error {
	var err error
	c.detachOnce.Do(func() {
		close(c.closing)
		if cw, ok := c.conn.(interface{ CloseWrite() error }); ok {
			c.writeMu.Lock()
			cwErr := cw.CloseWrite()
			c.writeMu.Unlock()
			if cwErr == nil {
				select {
				case <-c.done:
					err = c.conn.Close()
					return
				case <-time.After(time.Second):
				}
			}
		}
		err = c.conn.Close()
	})
	<-c.done
	return err
}

func (c *Client) writeJSON(typ corewire.FrameType, v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return corewire.WriteJSONFrame(c.conn, typ, v)
}

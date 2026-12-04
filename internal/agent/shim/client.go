package shim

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
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

const maxWriteChunk = 64 << 10

// Event represents a frame or terminal error delivered from a connected shim.
type Event struct {
	Type          shimwire.FrameType
	SeqEnd        uint64
	Data          []byte
	CheckpointHdr shimwire.CheckpointHeader
	ReplayDoneSeq uint64
	Idle          bool
	Exited        *shimwire.ExitedPayload
	Err           error
}

// Client is an authenticated controller connection to a running mako-core shim.
type Client struct {
	conn  net.Conn
	hello shimwire.HelloPayload

	writeMu    sync.Mutex
	detachOnce sync.Once
	events     chan Event
	closing    chan struct{}
	done       chan struct{}
}

// Spawn launches a detached mako-core shim process in runDir using binPath,
// sends BootConfig once over an anonymous pipe, waits for ReadyResult, and
// returns an authenticated Client together with the persisted Metadata.
func Spawn(ctx context.Context, binPath, runDir string, cfg shimwire.BootConfig) (*Client, shimwire.Metadata, error) {
	if binPath == "" {
		return nil, shimwire.Metadata{}, errors.New("shim: empty binPath")
	}
	if runDir == "" {
		return nil, shimwire.Metadata{}, errors.New("shim: empty runDir")
	}
	if _, err := shimwire.FileKey(cfg.SessionID, cfg.RunID); err != nil {
		return nil, shimwire.Metadata{}, err
	}
	if cfg.Mode == "" {
		return nil, shimwire.Metadata{}, errors.New("shim: empty BootConfig mode")
	}

	metaPath, err := shimwire.MetadataPath(runDir, cfg.SessionID, cfg.RunID)
	if err != nil {
		return nil, shimwire.Metadata{}, err
	}
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o700); err != nil {
		return nil, shimwire.Metadata{}, err
	}
	if _, err := makoenv.EnsureShimSocketDir(runDir); err != nil {
		return nil, shimwire.Metadata{}, err
	}
	if cfg.SockPath == "" {
		cfg.SockPath, err = shimwire.SocketAddr(runDir, cfg.SessionID, cfg.RunID)
		if err != nil {
			return nil, shimwire.Metadata{}, err
		}
	}
	if cfg.Token == "" {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, shimwire.Metadata{}, err
		}
		cfg.Token = hex.EncodeToString(raw[:])
	}

	cfgR, cfgW, err := createInheritablePipe(true, false)
	if err != nil {
		return nil, shimwire.Metadata{}, err
	}
	readyR, readyW, err := createInheritablePipe(false, true)
	if err != nil {
		_ = cfgR.Close()
		_ = cfgW.Close()
		return nil, shimwire.Metadata{}, err
	}

	cmd, err := startDetachedShim(binPath, []string{"--mode", string(cfg.Mode), "--meta", metaPath}, cfgR, readyW)
	_ = cfgR.Close()
	_ = readyW.Close()
	if err != nil {
		_ = cfgW.Close()
		_ = readyR.Close()
		return nil, shimwire.Metadata{}, fmt.Errorf("shim: start mako-core: %w", err)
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
		// Kill shim and close write end BEFORE draining writeErrCh so a large
		// BootConfig blocked on a full OS pipe never deadlocks cancellation.
		_ = cfgW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		<-writeErrCh
		return nil, shimwire.Metadata{}, readyErr
	}
	if readyRes.Error != "" {
		// Prefer the shim's explicit boot error over any EPIPE from cfgW.
		_ = cfgW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		<-writeErrCh
		return nil, shimwire.Metadata{}, fmt.Errorf("shim: host boot failed: %s", readyRes.Error)
	}
	if werr := <-writeErrCh; werr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if cfg.Scope != "" {
			_ = procscope.SweepSync(cfg.Scope, cmd.Process.Pid, 500*time.Millisecond)
		}
		return nil, shimwire.Metadata{}, werr
	}

	// Reap the shim child asynchronously if it exits while this process lives.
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
		return nil, shimwire.Metadata{}, err
	}

	client, err := DialAddr(ctx, cfg.SockPath, cfg.Token, cfg.SessionID, cfg.RunID)
	if err != nil {
		cleanupSpawned()
		return nil, shimwire.Metadata{}, err
	}
	return client, meta, nil
}

func readReadyResult(ctx context.Context, r *os.File) (shimwire.ReadyResult, error) {
	type res struct {
		ready shimwire.ReadyResult
		err   error
	}
	ch := make(chan res, 1)
	go func() {
		var out shimwire.ReadyResult
		err := json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&out)
		ch <- res{ready: out, err: err}
	}()

	select {
	case <-ctx.Done():
		_ = r.Close()
		return shimwire.ReadyResult{}, ctx.Err()
	case out := <-ch:
		return out.ready, out.err
	}
}

func readMetadataFile(metaPath string) (shimwire.Metadata, error) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return shimwire.Metadata{}, err
	}
	var meta shimwire.Metadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return shimwire.Metadata{}, err
	}
	return meta, nil
}

// Dial connects to and authenticates with the shim described by metaPath.
func Dial(ctx context.Context, metaPath string) (*Client, shimwire.Metadata, error) {
	meta, err := readMetadataFile(metaPath)
	if err != nil {
		return nil, shimwire.Metadata{}, err
	}
	key, err := shimwire.FileKey(meta.SessionID, meta.RunID)
	if err != nil {
		return nil, shimwire.Metadata{}, err
	}
	if key+".json" != filepath.Base(metaPath) {
		return nil, shimwire.Metadata{}, fmt.Errorf("shim: metadata filename %q does not match key %q", filepath.Base(metaPath), key)
	}
	runDir := filepath.Dir(filepath.Dir(filepath.Clean(metaPath)))
	addr, err := shimwire.SocketAddr(runDir, meta.SessionID, meta.RunID)
	if err != nil {
		return nil, shimwire.Metadata{}, err
	}
	c, err := DialAddr(ctx, addr, meta.Token, meta.SessionID, meta.RunID)
	if err != nil {
		return nil, shimwire.Metadata{}, err
	}
	return c, meta, nil
}

// DialAddr connects to and authenticates with the shim listening at addr.
func DialAddr(ctx context.Context, addr, token, sessionID, runID string) (*Client, error) {
	conn, hello, err := shimwire.DialAndAuth(ctx, addr, token, sessionID, runID)
	if err != nil {
		return nil, err
	}
	c := &Client{
		conn:    conn,
		hello:   hello,
		events:  make(chan Event, 64),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	defer close(c.done)
	defer close(c.events)
	for {
		f, err := shimwire.ReadFrame(c.conn)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) &&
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
		case shimwire.FrameOutput:
			seq, data, err := shimwire.DecodeSeqDataPayload(f.Payload)
			if err != nil {
				ev.Err = err
			} else {
				ev.SeqEnd = seq
				ev.Data = data
			}
		case shimwire.FrameCheckpointData:
			hdr, vt, err := shimwire.DecodeCheckpointPayload(f.Payload)
			if err != nil {
				ev.Err = err
			} else {
				ev.CheckpointHdr = hdr
				ev.Data = vt
			}
		case shimwire.FrameReplayDone:
			var p shimwire.ReplayDonePayload
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				ev.Err = err
			} else {
				ev.ReplayDoneSeq = p.HeadSeq
			}
		case shimwire.FrameIdleChanged:
			var p shimwire.IdleChangedPayload
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				ev.Err = err
			} else {
				ev.Idle = p.Idle
			}
		case shimwire.FrameExited:
			var p shimwire.ExitedPayload
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				ev.Err = err
			} else {
				ev.Exited = &p
			}
		default:
			ev.Data = f.Payload
		}
		select {
		case c.events <- ev:
		case <-c.closing:
			return
		}
	}
}

// Hello returns the HelloPayload received upon authentication.
func (c *Client) Hello() shimwire.HelloPayload { return c.hello }

// Events returns the ordered channel of frames/events from the shim.
func (c *Client) Events() <-chan Event { return c.events }

// Done closes when the underlying controller connection finishes reading.
func (c *Client) Done() <-chan struct{} { return c.done }

// Attach requests replay from fromSeq (optionally preceded by the stored
// checkpoint) followed by live streaming.
func (c *Client) Attach(fromSeq uint64, includeCheckpoint bool) error {
	return c.writeJSON(shimwire.FrameAttach, shimwire.AttachPayload{
		FromSeq:           fromSeq,
		IncludeCheckpoint: includeCheckpoint,
	})
}

// Write sends raw input bytes to the child PTY. Acquires writeMu per chunk
// so control frames (Signal/Close/SendCheckpoint) can interleave cleanly.
func (c *Client) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), maxWriteChunk)
		c.writeMu.Lock()
		err := shimwire.WriteFrame(c.conn, shimwire.FrameWrite, 0, p[:n])
		c.writeMu.Unlock()
		if err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Resize updates the child terminal dimensions and invalidates stale checkpoints.
func (c *Client) Resize(cols, rows, cellW, cellH uint16) error {
	return c.writeJSON(shimwire.FrameResize, shimwire.ResizePayload{
		Cols:  cols,
		Rows:  rows,
		CellW: cellW,
		CellH: cellH,
	})
}

// Signal forwards an OS signal to the child process.
func (c *Client) Signal(sig int) error {
	return c.writeJSON(shimwire.FrameSignal, shimwire.SignalPayload{Sig: sig})
}

// SendCheckpoint uploads a RAM-only VT active-screen checkpoint (<= 512 KiB).
func (c *Client) SendCheckpoint(hdr shimwire.CheckpointHeader, vt []byte) error {
	payload, err := shimwire.EncodeCheckpointPayload(hdr, vt)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return shimwire.WriteFrame(c.conn, shimwire.FrameCheckpoint, 0, payload)
}

// UpdateMeta atomically updates Codex/ACP/CleanupPaths metadata on the shim.
func (c *Client) UpdateMeta(upd shimwire.UpdateMetaPayload) error {
	return c.writeJSON(shimwire.FrameUpdateMeta, upd)
}

// Close requests destructive shutdown of the child and its descendants (with
// grace duration) and waits for the shim to close cleanly.
func (c *Client) Close(grace time.Duration) error {
	if err := c.writeJSON(shimwire.FrameClose, shimwire.ClosePayload{GraceMS: grace.Milliseconds()}); err != nil {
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

// Reap acknowledges a lingered exited shim, triggering immediate cleanup/exit.
func (c *Client) Reap() error {
	c.writeMu.Lock()
	err := shimwire.WriteFrame(c.conn, shimwire.FrameReap, 0, []byte("{}"))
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

// Detach closes the controller socket without terminating the shim or child.
func (c *Client) Detach() error {
	var err error
	c.detachOnce.Do(func() {
		close(c.closing)
		err = c.conn.Close()
	})
	<-c.done
	return err
}

func (c *Client) writeJSON(typ shimwire.FrameType, v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return shimwire.WriteJSONFrame(c.conn, typ, v)
}

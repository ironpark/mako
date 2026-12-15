package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/corewire"
)

var (
	_ proc    = (*coreProc)(nil)
	_ seqProc = (*coreProc)(nil)
)

type coreReconnectInfo struct {
	addr      string
	token     string
	sessionID string
	runID     string
}

type coreProc struct {
	stateMu  sync.Mutex
	client   *core.Client
	hello    corewire.HelloPayload
	detached bool
	closed   bool
	exited   bool
	lostConn bool
	stopCh   chan struct{}
	stopOnce sync.Once

	reconnMu sync.Mutex
	reconn   coreReconnectInfo

	seq    atomic.Uint64
	isIdle atomic.Bool

	readMu        sync.Mutex
	pending       []byte
	pendingSeqEnd uint64
	lastReadSeq   atomic.Uint64

	waitOnce sync.Once
	waitCh   chan struct{}
	exitCode atomic.Int64

	closeOnce sync.Once
	closeErr  error
}

func newCoreProc(client *core.Client) *coreProc {
	return newCoreProcWithReconnect(client, coreReconnectInfo{})
}

func newCoreProcWithReconnect(client *core.Client, reconn coreReconnectInfo) *coreProc {
	hello := client.Hello()
	p := &coreProc{
		client: client,
		hello:  hello,
		stopCh: make(chan struct{}),
		reconn: reconn,
		waitCh: make(chan struct{}),
	}
	p.isIdle.Store(hello.Idle)
	p.exitCode.Store(-1)
	return p
}

func (p *coreProc) signalStop() {
	p.stopOnce.Do(func() { close(p.stopCh) })
}

func (p *coreProc) curClient() *core.Client {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.client
}

func (p *coreProc) curHello() corewire.HelloPayload {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.hello
}

func (p *coreProc) snapshotState() (c *core.Client, h corewire.HelloPayload, detached, closed, exited bool) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.client, p.hello, p.detached, p.closed, p.exited
}

// tryReconnectFrom attempts to re-establish the controller socket to a
// still-running core (e.g. after a slow-consumer disconnect). Concurrent
// callers from Read and Write serialize on reconnMu; if another caller has
// already replaced failed with a fresh client, that client is returned directly.
// Returns (newClient, nil) on success, (nil, nil) if teardown already began,
// or (nil, err) if dialing failed.
func (p *coreProc) tryReconnectFrom(failed *core.Client) (*core.Client, error) {
	if p.reconn.addr == "" || p.reconn.token == "" {
		return nil, errors.New("core: missing reconnect metadata")
	}
	p.reconnMu.Lock()
	defer p.reconnMu.Unlock()

	p.stateMu.Lock()
	if p.detached || p.closed || p.exited || p.hello.Exited {
		p.stateMu.Unlock()
		return nil, nil
	}
	if failed != nil && p.client != nil && p.client != failed {
		cur := p.client
		p.stateMu.Unlock()
		return cur, nil
	}
	p.stateMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		select {
		case <-p.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	nc, err := core.DialAddr(ctx, p.reconn.addr, p.reconn.token, p.reconn.sessionID, p.reconn.runID)
	if err != nil {
		return nil, err
	}
	if err := nc.Attach(p.outputSeq(), false); err != nil {
		_ = nc.Detach()
		return nil, err
	}

	p.stateMu.Lock()
	if p.detached {
		p.stateMu.Unlock()
		_ = nc.Detach()
		return nil, nil
	}
	if p.closed {
		h := nc.Hello()
		p.stateMu.Unlock()
		if h.Exited {
			_ = nc.Reap()
		} else {
			_ = nc.Close(2 * time.Second)
		}
		return nil, nil
	}
	old := p.client
	p.client = nc
	p.hello = nc.Hello()
	p.stateMu.Unlock()
	if old != nil {
		_ = old.Detach()
	}
	return nc, nil
}

func (p *coreProc) finishWait(code int64) {
	p.waitOnce.Do(func() {
		p.exitCode.Store(code)
		close(p.waitCh)
	})
}

func (p *coreProc) updateSeq(seq uint64) {
	for {
		cur := p.seq.Load()
		if seq <= cur || p.seq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func (p *coreProc) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	p.readMu.Lock()
	defer p.readMu.Unlock()

	if len(p.pending) > 0 {
		n := copy(b, p.pending)
		p.pending = p.pending[n:]
		rem := uint64(len(p.pending))
		if p.pendingSeqEnd >= rem {
			s := p.pendingSeqEnd - rem
			p.lastReadSeq.Store(s)
			p.updateSeq(s)
		}
		if len(p.pending) == 0 {
			p.pending = nil
		}
		return n, nil
	}

	handleDrop := func(failed *core.Client, readErr error) (bool, error) {
		_, h, detached, closed, exited := p.snapshotState()
		if !detached && !closed && !exited && !h.Exited {
			nc, rerr := p.tryReconnectFrom(failed)
			if nc != nil {
				return true, nil
			}
			_, h, detached, closed, exited = p.snapshotState()
			if !detached && !closed && !exited && !h.Exited && rerr != nil && !corewire.IsMissingEndpoint(rerr) && p.reconn.addr != "" {
				// Reconnect failed transiently without confirming the core endpoint
				// is gone; preserve live intent rather than wiping it on exit -1.
				p.stateMu.Lock()
				p.lostConn = true
				p.stateMu.Unlock()
			}
		}
		fallback := int64(-1)
		if h.Exited {
			fallback = h.ExitCode
		}
		p.finishWait(fallback)
		if detached || closed {
			return false, net.ErrClosed
		}
		if readErr != nil {
			return false, readErr
		}
		return false, io.EOF
	}

	for {
		c := p.curClient()
		ev, ok := <-c.Events()
		if !ok {
			if retry, err := handleDrop(c, nil); retry {
				continue
			} else {
				return 0, err
			}
		}
		if ev.Err != nil {
			if retry, err := handleDrop(c, ev.Err); retry {
				continue
			} else {
				return 0, err
			}
		}
		switch ev.Type {
		case corewire.FrameOutput:
			if len(ev.Data) == 0 {
				p.updateSeq(ev.SeqEnd)
				continue
			}
			n := copy(b, ev.Data)
			if n < len(ev.Data) {
				p.pending = append([]byte(nil), ev.Data[n:]...)
				p.pendingSeqEnd = ev.SeqEnd
				rem := uint64(len(p.pending))
				if ev.SeqEnd >= rem {
					s := ev.SeqEnd - rem
					p.lastReadSeq.Store(s)
					p.updateSeq(s)
				}
			} else {
				p.pendingSeqEnd = ev.SeqEnd
				p.lastReadSeq.Store(ev.SeqEnd)
				p.updateSeq(ev.SeqEnd)
			}
			return n, nil
		case corewire.FrameReplayDone:
			p.updateSeq(ev.ReplayDoneSeq)
		case corewire.FrameIdleChanged:
			p.isIdle.Store(ev.Idle)
		case corewire.FrameExited:
			p.stateMu.Lock()
			p.exited = true
			p.stateMu.Unlock()
			code := int64(-1)
			if ev.Exited != nil {
				code = ev.Exited.ExitCode
			}
			p.finishWait(code)
			return 0, io.EOF
		}
	}
}

func (p *coreProc) Write(b []byte) (int, error) {
	c := p.curClient()
	n, err := c.Write(b)
	if err == nil {
		return n, nil
	}
	// If the controller socket was already down before any bytes went on the
	// wire, re-establish the connection and retry once so transient disconnects
	// (e.g. slow-consumer resync) do not drop user input.
	if n == 0 && errors.Is(err, core.ErrWriteNotSent) {
		if nc, rerr := p.tryReconnectFrom(c); rerr == nil && nc != nil {
			return nc.Write(b)
		}
	}
	return n, err
}

func (p *coreProc) Close() error {
	p.closeOnce.Do(func() {
		p.stateMu.Lock()
		p.closed = true
		detached := p.detached
		c := p.client
		h := p.hello
		exited := p.exited
		p.stateMu.Unlock()
		p.signalStop()

		if detached {
			p.finishWait(-1)
			return
		}
		var err error
		select {
		case <-c.Done():
		default:
			if h.Exited {
				err = c.Reap()
			} else {
				err = c.Close(2 * time.Second)
			}
			if err != nil && isExpectedCloseErr(err, exited || h.Exited, c.Done()) {
				err = nil
			}
		}
		fallback := int64(-1)
		if h.Exited {
			fallback = h.ExitCode
		}
		p.finishWait(fallback)
		p.closeErr = err
	})
	return p.closeErr
}

func isExpectedCloseErr(err error, exited bool, done <-chan struct{}) bool {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if !exited {
		select {
		case <-done:
			exited = true
		default:
		}
	}
	if exited && (errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
		return true
	}
	return false
}

func (p *coreProc) detach() error {
	p.stateMu.Lock()
	p.detached = true
	c := p.client
	p.stateMu.Unlock()
	p.signalStop()
	err := c.Detach()
	p.finishWait(-1)
	return err
}

func (p *coreProc) resize(cols, rows, cellW, cellH uint16) error {
	return p.curClient().Resize(cols, rows, cellW, cellH)
}

func (p *coreProc) pid() int { return p.curHello().AgentPID }

func (p *coreProc) kill() {
	sig := 9
	if runtime.GOOS != "windows" {
		sig = int(syscall.SIGKILL)
	}
	_ = p.curClient().Signal(sig)
}

func (p *coreProc) wait() int64 {
	<-p.waitCh
	return p.exitCode.Load()
}

func (p *coreProc) idle() bool              { return p.isIdle.Load() }
func (p *coreProc) endOutput(time.Duration) {}
func (p *coreProc) sweepsInternally() bool  { return true }
func (p *coreProc) outputSeq() uint64       { return p.seq.Load() }
func (p *coreProc) readSeq() uint64         { return p.lastReadSeq.Load() }
func (p *coreProc) transportLost() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.lostConn
}

func (p *coreProc) sendCheckpoint(seq uint64, cols, rows, cellW, cellH uint16, title string, vt []byte) error {
	return p.curClient().SendCheckpoint(corewire.CheckpointHeader{
		Seq:   seq,
		Cols:  cols,
		Rows:  rows,
		CellW: cellW,
		CellH: cellH,
		Title: title,
	}, vt)
}

type coreSpawner struct {
	binPath   string
	runDir    string
	role      string
	buildHash string
	onMeta    func(corewire.Metadata)
}

// NewCoreSpawner returns a Spawner that launches PTY agents inside a detached
// mako-session core host in runDir using binPath.
func NewCoreSpawner(binPath, runDir string, role string, onMeta func(corewire.Metadata)) Spawner {
	if role == "" {
		role = "pty"
	}
	return &coreSpawner{
		binPath:   binPath,
		runDir:    runDir,
		role:      role,
		buildHash: inferBuildHash(binPath),
		onMeta:    onMeta,
	}
}

func inferBuildHash(binPath string) string {
	base := filepath.Base(binPath)
	base = strings.TrimSuffix(base, ".exe")
	if hash, ok := strings.CutPrefix(base, "mako-core-"); ok && len(hash) == 12 {
		return hash
	}
	f, err := os.Open(binPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func (s *coreSpawner) Spawn(ctx context.Context, req SpawnRequest) (proc, error) {
	runID := req.RunID
	if runID == "" {
		var tok [8]byte
		if _, err := rand.Read(tok[:]); err != nil {
			return nil, err
		}
		runID = hex.EncodeToString(tok[:])
	}
	cols, rows := req.Cols, req.Rows
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	sockAddr, err := corewire.SocketAddr(s.runDir, req.SessionID, runID)
	if err != nil {
		return nil, err
	}
	cfg := corewire.BootConfig{
		SessionID:           req.SessionID,
		RunID:               runID,
		Role:                s.role,
		Mode:                corewire.ModePTY,
		BuildHash:           s.buildHash,
		SockPath:            sockAddr,
		Argv:                req.Command,
		Dir:                 req.Dir,
		Env:                 req.Env,
		Scope:               req.Scope,
		Cols:                cols,
		Rows:                rows,
		TranscriptEnv:       transcript.Env(req.Env, nil),
		UsageAccount:        req.UsageAccount,
		SSHAgentSock:        req.SSHAgentSock,
		SSHAgentFallback:    req.SSHAgentFallback,
		MaxDetachedLogBytes: req.MaxDetachedLogBytes,
	}
	client, meta, err := core.Spawn(ctx, s.binPath, s.runDir, cfg)
	if err != nil {
		return nil, err
	}
	if err := client.Attach(0, false); err != nil {
		_ = client.Close(500 * time.Millisecond)
		return nil, fmt.Errorf("session: initial core attach: %w", err)
	}
	if s.onMeta != nil {
		s.onMeta(meta)
	}
	return newCoreProcWithReconnect(client, coreReconnectInfo{
		addr:      sockAddr,
		token:     meta.Token,
		sessionID: meta.SessionID,
		runID:     meta.RunID,
	}), nil
}

// AttachCoreClient connects a Session to an already-authenticated *core.Client,
// performing 3-case silent replay and handling lingered exited cores.
func AttachCoreClient(spec Spec, client *core.Client) (*Session, error) {
	return AttachCoreClientWithSpec(AttachSpec{Spec: spec}, client)
}

// AttachCoreClientWithSpec connects a Session to an already-authenticated
// *core.Client with restored metadata, performing 3-case silent replay and
// reaping lingered exited cores cleanly.
func AttachCoreClientWithSpec(cfg AttachSpec, client *core.Client) (*Session, error) {
	if client == nil {
		return nil, errors.New("session: nil core client")
	}
	hello := client.Hello()
	cols, rows := hello.Cols, hello.Rows
	if cols == 0 {
		cols = cfg.Spec.Cols
		if cols == 0 {
			cols = 80
		}
	}
	if rows == 0 {
		rows = cfg.Spec.Rows
		if rows == 0 {
			rows = 24
		}
	}

	var fromSeq uint64
	var includeCP bool
	if hello.RingStartSeq > 0 && hello.HasCheckpoint &&
		hello.CheckpointSeq >= hello.RingStartSeq &&
		hello.CheckpointCols == cols && hello.CheckpointRows == rows {
		fromSeq = hello.CheckpointSeq
		includeCP = true
	} else if hello.RingStartSeq > 0 {
		fromSeq = hello.RingStartSeq
	}

	if err := client.Attach(fromSeq, includeCP); err != nil {
		return nil, fmt.Errorf("session: core attach: %w", err)
	}

	p := newCoreProcWithReconnect(client, coreReconnectInfo{
		addr:      cfg.CoreAddr,
		token:     cfg.CoreToken,
		sessionID: cfg.Spec.ID,
		runID:     cfg.Spec.RunID,
	})

	var (
		cpHdr  *corewire.CheckpointHeader
		cpVT   []byte
		chunks [][]byte
	)
replayLoop:
	for {
		ev, ok := <-client.Events()
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		if ev.Err != nil {
			return nil, ev.Err
		}
		switch ev.Type {
		case corewire.FrameCheckpointData:
			hdr := ev.CheckpointHdr
			cpHdr = &hdr
			cpVT = ev.Data
		case corewire.FrameOutput:
			p.updateSeq(ev.SeqEnd)
			if len(ev.Data) > 0 {
				chunks = append(chunks, ev.Data)
			}
		case corewire.FrameIdleChanged:
			p.isIdle.Store(ev.Idle)
		case corewire.FrameReplayDone:
			p.updateSeq(ev.ReplayDoneSeq)
			break replayLoop
		case corewire.FrameExited:
			p.stateMu.Lock()
			p.exited = true
			p.stateMu.Unlock()
			code := int64(-1)
			if ev.Exited != nil {
				code = ev.Exited.ExitCode
			}
			p.finishWait(code)
			break replayLoop
		}
	}

	replayFrames := make(chan []byte, len(chunks))
	for _, c := range chunks {
		replayFrames <- c
	}
	close(replayFrames)
	doneReplay := make(chan error, 1)
	doneReplay <- nil
	close(doneReplay)

	s, err := AttachCoreWithSpec(cfg, p, hello, cpHdr, cpVT, replayFrames, doneReplay)
	if err != nil {
		return nil, err
	}
	if hello.Exited {
		<-s.Done()
	}
	return s, nil
}

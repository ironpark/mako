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

	"github.com/ironpark/mako/internal/agent/shim"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

var (
	_ proc    = (*shimProc)(nil)
	_ seqProc = (*shimProc)(nil)
)

type shimReconnectInfo struct {
	addr      string
	token     string
	sessionID string
	runID     string
}

type shimProc struct {
	clientMu sync.RWMutex
	client   *shim.Client
	hello    shimwire.HelloPayload
	reconn   shimReconnectInfo

	seq    atomic.Uint64
	isIdle atomic.Bool

	readMu        sync.Mutex
	pending       []byte
	pendingSeqEnd uint64
	lastReadSeq   atomic.Uint64

	detached atomic.Bool
	closed   atomic.Bool
	exited   atomic.Bool
	lostConn atomic.Bool

	waitOnce sync.Once
	waitCh   chan struct{}
	exitCode atomic.Int64

	closeOnce sync.Once
	closeErr  error
}

func newShimProc(client *shim.Client) *shimProc {
	return newShimProcWithReconnect(client, shimReconnectInfo{})
}

func newShimProcWithReconnect(client *shim.Client, reconn shimReconnectInfo) *shimProc {
	hello := client.Hello()
	p := &shimProc{
		client: client,
		hello:  hello,
		reconn: reconn,
		waitCh: make(chan struct{}),
	}
	p.isIdle.Store(hello.Idle)
	p.exitCode.Store(-1)
	return p
}

func (p *shimProc) curClient() *shim.Client {
	p.clientMu.RLock()
	defer p.clientMu.RUnlock()
	return p.client
}

func (p *shimProc) tryReconnect() (*shim.Client, bool) {
	if p.reconn.addr == "" || p.reconn.token == "" || p.detached.Load() || p.closed.Load() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	nc, err := shim.DialAddr(ctx, p.reconn.addr, p.reconn.token, p.reconn.sessionID, p.reconn.runID)
	if err != nil {
		return nil, false
	}
	if err := nc.Attach(p.outputSeq(), false); err != nil {
		_ = nc.Detach()
		return nil, false
	}
	p.clientMu.Lock()
	old := p.client
	p.client = nc
	p.hello = nc.Hello()
	p.clientMu.Unlock()
	if old != nil {
		_ = old.Detach()
	}
	return nc, true
}

func (p *shimProc) finishWait(code int64) {
	p.waitOnce.Do(func() {
		p.exitCode.Store(code)
		close(p.waitCh)
	})
}

func (p *shimProc) updateSeq(seq uint64) {
	for {
		cur := p.seq.Load()
		if seq <= cur || p.seq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func (p *shimProc) Read(b []byte) (int, error) {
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

	for {
		c := p.curClient()
		ev, ok := <-c.Events()
		if !ok {
			if !p.detached.Load() && !p.closed.Load() && !p.exited.Load() && !p.hello.Exited {
				if _, reconnected := p.tryReconnect(); reconnected {
					continue
				}
				// Could not confirm FrameExited; if the shim socket still exists,
				// mark transportLost so daemon preserves live intent for recovery.
				if p.reconn.addr != "" {
					if _, statErr := os.Stat(p.reconn.addr); statErr == nil {
						p.lostConn.Store(true)
					}
				}
			}
			fallback := int64(-1)
			if p.hello.Exited {
				fallback = p.hello.ExitCode
			}
			p.finishWait(fallback)
			if p.detached.Load() || p.closed.Load() {
				return 0, net.ErrClosed
			}
			return 0, io.EOF
		}
		if ev.Err != nil {
			fallback := int64(-1)
			if p.hello.Exited {
				fallback = p.hello.ExitCode
			}
			p.finishWait(fallback)
			return 0, ev.Err
		}
		switch ev.Type {
		case shimwire.FrameOutput:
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
		case shimwire.FrameReplayDone:
			p.updateSeq(ev.ReplayDoneSeq)
		case shimwire.FrameIdleChanged:
			p.isIdle.Store(ev.Idle)
		case shimwire.FrameExited:
			p.exited.Store(true)
			code := int64(-1)
			if ev.Exited != nil {
				code = ev.Exited.ExitCode
			}
			p.finishWait(code)
			return 0, io.EOF
		}
	}
}

func (p *shimProc) Write(b []byte) (int, error) {
	return p.curClient().Write(b)
}

func (p *shimProc) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		if p.detached.Load() {
			p.finishWait(-1)
			return
		}
		c := p.curClient()
		var err error
		select {
		case <-c.Done():
		default:
			if p.hello.Exited {
				err = c.Reap()
			} else {
				err = c.Close(2 * time.Second)
			}
			if err != nil && isExpectedCloseErr(err, p.exited.Load() || p.hello.Exited, c.Done()) {
				err = nil
			}
		}
		fallback := int64(-1)
		if p.hello.Exited {
			fallback = p.hello.ExitCode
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

func (p *shimProc) detach() error {
	p.detached.Store(true)
	err := p.curClient().Detach()
	p.finishWait(-1)
	return err
}

func (p *shimProc) resize(cols, rows, cellW, cellH uint16) error {
	return p.curClient().Resize(cols, rows, cellW, cellH)
}

func (p *shimProc) pid() int { return p.hello.AgentPID }

func (p *shimProc) kill() {
	sig := 9
	if runtime.GOOS != "windows" {
		sig = int(syscall.SIGKILL)
	}
	_ = p.curClient().Signal(sig)
}

func (p *shimProc) wait() int64 {
	<-p.waitCh
	return p.exitCode.Load()
}

func (p *shimProc) idle() bool              { return p.isIdle.Load() }
func (p *shimProc) endOutput(time.Duration) {}
func (p *shimProc) sweepsInternally() bool  { return true }
func (p *shimProc) outputSeq() uint64       { return p.seq.Load() }
func (p *shimProc) readSeq() uint64         { return p.lastReadSeq.Load() }
func (p *shimProc) commitSeq(seq uint64)    { p.updateSeq(seq) }
func (p *shimProc) transportLost() bool     { return p.lostConn.Load() }

func (p *shimProc) sendCheckpoint(seq uint64, cols, rows, cellW, cellH uint16, title string, vt []byte) error {
	return p.curClient().SendCheckpoint(shimwire.CheckpointHeader{
		Seq:   seq,
		Cols:  cols,
		Rows:  rows,
		CellW: cellW,
		CellH: cellH,
		Title: title,
	}, vt)
}

type shimSpawner struct {
	binPath   string
	runDir    string
	role      string
	buildHash string
	onMeta    func(shimwire.Metadata)
}

// NewShimSpawner returns a Spawner that launches PTY agents inside a detached
// mako-core shim host in runDir using binPath.
func NewShimSpawner(binPath, runDir string, role string, onMeta func(shimwire.Metadata)) Spawner {
	if role == "" {
		role = "pty"
	}
	return &shimSpawner{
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

func (s *shimSpawner) Spawn(ctx context.Context, req SpawnRequest) (proc, error) {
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
	cfg := shimwire.BootConfig{
		SessionID:     req.SessionID,
		RunID:         runID,
		Role:          s.role,
		Mode:          shimwire.ModePTY,
		BuildHash:     s.buildHash,
		Argv:          req.Command,
		Dir:           req.Dir,
		Env:           req.Env,
		Scope:         req.Scope,
		Cols:          cols,
		Rows:          rows,
		TranscriptEnv: transcript.Env(req.Env, nil),
	}
	client, meta, err := shim.Spawn(ctx, s.binPath, s.runDir, cfg)
	if err != nil {
		return nil, err
	}
	if err := client.Attach(0, false); err != nil {
		_ = client.Close(500 * time.Millisecond)
		return nil, fmt.Errorf("session: initial shim attach: %w", err)
	}
	if s.onMeta != nil {
		s.onMeta(meta)
	}
	return newShimProcWithReconnect(client, shimReconnectInfo{
		addr:      cfg.SockPath,
		token:     cfg.Token,
		sessionID: cfg.SessionID,
		runID:     runID,
	}), nil
}

// AttachShimClient connects a Session to an already-authenticated *shim.Client,
// performing 3-case silent replay and handling lingered exited shims.
func AttachShimClient(spec Spec, client *shim.Client) (*Session, error) {
	return AttachShimClientWithSpec(AttachSpec{Spec: spec}, client)
}

// AttachShimClientWithSpec connects a Session to an already-authenticated
// *shim.Client with restored metadata, performing 3-case silent replay and
// reaping lingered exited shims cleanly.
func AttachShimClientWithSpec(cfg AttachSpec, client *shim.Client) (*Session, error) {
	if client == nil {
		return nil, errors.New("session: nil shim client")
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
		return nil, fmt.Errorf("session: shim attach: %w", err)
	}

	p := newShimProcWithReconnect(client, shimReconnectInfo{
		addr:      cfg.ShimAddr,
		token:     cfg.ShimToken,
		sessionID: cfg.Spec.ID,
		runID:     cfg.Spec.RunID,
	})

	var (
		cpHdr  *shimwire.CheckpointHeader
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
		case shimwire.FrameCheckpointData:
			hdr := ev.CheckpointHdr
			cpHdr = &hdr
			cpVT = ev.Data
		case shimwire.FrameOutput:
			p.updateSeq(ev.SeqEnd)
			if len(ev.Data) > 0 {
				chunks = append(chunks, ev.Data)
			}
		case shimwire.FrameIdleChanged:
			p.isIdle.Store(ev.Idle)
		case shimwire.FrameReplayDone:
			p.updateSeq(ev.ReplayDoneSeq)
			break replayLoop
		case shimwire.FrameExited:
			p.exited.Store(true)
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

	s, err := AttachShimWithSpec(cfg, p, hello, cpHdr, cpVT, replayFrames, doneReplay)
	if err != nil {
		return nil, err
	}
	if hello.Exited {
		<-s.Done()
	}
	return s, nil
}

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

type shimProc struct {
	client *shim.Client
	hello  shimwire.HelloPayload

	seq    atomic.Uint64
	isIdle atomic.Bool

	readMu  sync.Mutex
	pending []byte

	detached atomic.Bool
	closed   atomic.Bool
	exited   atomic.Bool

	waitOnce sync.Once
	waitCh   chan struct{}
	exitCode atomic.Int64

	closeOnce sync.Once
	closeErr  error
}

func newShimProc(client *shim.Client) *shimProc {
	hello := client.Hello()
	p := &shimProc{
		client: client,
		hello:  hello,
		waitCh: make(chan struct{}),
	}
	p.seq.Store(hello.HeadSeq)
	p.isIdle.Store(hello.Idle)
	p.exitCode.Store(-1)
	return p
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
		if len(p.pending) == 0 {
			p.pending = nil
		}
		return n, nil
	}

	for {
		ev, ok := <-p.client.Events()
		if !ok {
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
			p.updateSeq(ev.SeqEnd)
			if len(ev.Data) == 0 {
				continue
			}
			n := copy(b, ev.Data)
			if n < len(ev.Data) {
				p.pending = append([]byte(nil), ev.Data[n:]...)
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
	return p.client.Write(b)
}

func (p *shimProc) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		if p.detached.Load() {
			p.finishWait(-1)
			return
		}
		var err error
		select {
		case <-p.client.Done():
		default:
			if p.hello.Exited {
				err = p.client.Reap()
			} else {
				err = p.client.Close(2 * time.Second)
			}
			if err != nil && isExpectedCloseErr(err, p.exited.Load() || p.hello.Exited, p.client.Done()) {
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
	err := p.client.Detach()
	p.finishWait(-1)
	return err
}

func (p *shimProc) resize(cols, rows, cellW, cellH uint16) error {
	return p.client.Resize(cols, rows, cellW, cellH)
}

func (p *shimProc) pid() int { return p.hello.AgentPID }

func (p *shimProc) kill() {
	sig := 9
	if runtime.GOOS != "windows" {
		sig = int(syscall.SIGKILL)
	}
	_ = p.client.Signal(sig)
}

func (p *shimProc) wait() int64 {
	<-p.waitCh
	return p.exitCode.Load()
}

func (p *shimProc) idle() bool              { return p.isIdle.Load() }
func (p *shimProc) endOutput(time.Duration) {}
func (p *shimProc) sweepsInternally() bool  { return true }
func (p *shimProc) outputSeq() uint64       { return p.seq.Load() }

func (p *shimProc) sendCheckpoint(seq uint64, cols, rows, cellW, cellH uint16, title string, vt []byte) error {
	return p.client.SendCheckpoint(shimwire.CheckpointHeader{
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
	return newShimProc(client), nil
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

	p := newShimProc(client)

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

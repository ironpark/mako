package shim

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

const (
	envCfgFD               = "MAKO_SHIM_CFG_FD"
	envReadyFD             = "MAKO_SHIM_READY_FD"
	defaultCfgFD   uintptr = 3
	defaultReadyFD uintptr = 4

	outputDrainGrace   = time.Second
	attachedExitGrace  = 2 * time.Second
	defaultLingerTTL   = time.Hour
	idlePollInterval   = 100 * time.Millisecond
	maxOutQueueBytes   = 16 << 20
	maxInputQueueBytes = 4 << 20
	inputBackpressure  = 200 * time.Millisecond
	replayChunkBytes   = 1 << 20
	liveReadChunkBytes = 32 << 10
)

type childProcess interface {
	PID() int
	StartedNS() int64
	ReadOutput(b []byte) (int, error)
	WriteInput(b []byte) (int, error)
	Resize(cols, rows, cellW, cellH uint16) error
	Signal(sig int) error
	Idle() bool
	EndOutput(grace time.Duration)
	WaitExit() int64
	SweepAndClose(grace time.Duration, scope string) error
}

type shutdownKind uint8

const (
	shutdownClose shutdownKind = iota + 1
	shutdownReap
)

type shutdownReq struct {
	kind  shutdownKind
	grace time.Duration
}

// RunHost runs the mako-core shim host for the given mode and metadata path.
// It reads BootConfig once from the inherited config pipe, launches the child,
// writes Metadata atomically, signals ReadyResult over the ready pipe, and
// serves the single-controller control socket until closed or reaped.
func RunHost(modeStr, metaPath string) error {
	mode := shimwire.Mode(modeStr)
	switch mode {
	case shimwire.ModePTY, shimwire.ModeExec, shimwire.ModeStdio:
	default:
		return fmt.Errorf("shim: unknown mode %q", modeStr)
	}
	if metaPath == "" {
		return errors.New("shim: empty metadata path")
	}

	readyFile, err := openInheritedPipe(envReadyFD, defaultReadyFD, "shim-ready")
	if err != nil {
		return err
	}
	writeReadyAndClose := func(res shimwire.ReadyResult) {
		if readyFile == nil {
			return
		}
		_ = json.NewEncoder(readyFile).Encode(res)
		_ = readyFile.Close()
		readyFile = nil
	}
	failBoot := func(err error) error {
		writeReadyAndClose(shimwire.ReadyResult{
			ShimPID: os.Getpid(),
			Error:   err.Error(),
		})
		return err
	}

	cfg, err := readBootConfigFromPipe()
	if err != nil {
		return failBoot(err)
	}
	if cfg.Mode != mode {
		return failBoot(fmt.Errorf("shim: boot config mode %q does not match --mode %q", cfg.Mode, mode))
	}
	if len(cfg.Argv) == 0 {
		return failBoot(errors.New("shim: empty boot config argv"))
	}
	if _, err := shimwire.FileKey(cfg.SessionID, cfg.RunID); err != nil {
		return failBoot(err)
	}

	runDir := filepath.Dir(filepath.Dir(filepath.Clean(metaPath)))
	if runtime.GOOS != "windows" {
		if _, err := makoenv.EnsureShimSocketDir(runDir); err != nil {
			return failBoot(err)
		}
	}
	sockAddr := cfg.SockPath
	if sockAddr == "" {
		sockAddr, err = shimwire.SocketAddr(runDir, cfg.SessionID, cfg.RunID)
		if err != nil {
			return failBoot(err)
		}
	}

	ln, err := shimwire.Listen(sockAddr)
	if err != nil {
		return failBoot(err)
	}

	var (
		child childProcess
		ring  *Ring
	)
	switch mode {
	case shimwire.ModePTY:
		child, err = startPTYChild(cfg)
		ring = NewRing(DefaultRingSize)
	case shimwire.ModeExec:
		child, err = startExecChild(cfg)
		ring = NewRing(ExecRingSize)
	case shimwire.ModeStdio:
		child, err = startStdioChild(cfg)
		ring = NewRing(ExecRingSize)
	}
	if err != nil {
		_ = ln.Close()
		return failBoot(err)
	}

	shimStartedNS := time.Now().UnixNano()
	cols, rows := cfg.Cols, cfg.Rows
	if mode == shimwire.ModePTY {
		if cols == 0 {
			cols = 80
		}
		if rows == 0 {
			rows = 24
		}
	}

	meta := shimwire.Metadata{
		ProtoVersion:   shimwire.ProtoVersion,
		ShimBuild:      cfg.BuildHash,
		SessionID:      cfg.SessionID,
		RunID:          cfg.RunID,
		Role:           cfg.Role,
		Mode:           mode,
		ShimPID:        os.Getpid(),
		ShimStartedNS:  shimStartedNS,
		AgentPID:       child.PID(),
		AgentStartedNS: child.StartedNS(),
		Token:          cfg.Token,
		Scope:          cfg.Scope,
		Cols:           cols,
		Rows:           rows,
		TranscriptEnv:  cfg.TranscriptEnv,
		CleanupPaths:   cfg.CleanupPaths,
		Codex:          cfg.Codex,
		ACP:            cfg.ACP,
	}
	if err := shimwire.WriteMetadataAtomic(metaPath, meta); err != nil {
		_ = child.SweepAndClose(500*time.Millisecond, cfg.Scope)
		_ = ln.Close()
		return failBoot(err)
	}

	writeReadyAndClose(shimwire.ReadyResult{
		ShimPID:        os.Getpid(),
		ShimStartedNS:  shimStartedNS,
		AgentPID:       child.PID(),
		AgentStartedNS: child.StartedNS(),
		SockPath:       sockAddr,
	})

	h := &shimHost{
		cfg:          cfg,
		metaPath:     metaPath,
		sockAddr:     sockAddr,
		ln:           ln,
		child:        child,
		ring:         ring,
		meta:         meta,
		cols:         cols,
		rows:         rows,
		pumpDone:     make(chan struct{}),
		shutdownCh:   make(chan shutdownReq, 4),
		stopCh:       make(chan struct{}),
		stopIdleCh:   make(chan struct{}),
		inputSpaceCh: make(chan struct{}, 1),
		inputDoneCh:  make(chan struct{}),
	}
	h.inputCond = sync.NewCond(&h.inputMu)
	switch mode {
	case shimwire.ModeStdio:
		return newStdioHost(h).serve()
	}
	return h.serve()
}

func readBootConfigFromPipe() (shimwire.BootConfig, error) {
	cfgFile, err := openInheritedPipe(envCfgFD, defaultCfgFD, "shim-cfg")
	if err != nil {
		return shimwire.BootConfig{}, err
	}
	defer cfgFile.Close()

	var cfg shimwire.BootConfig
	if err := json.NewDecoder(io.LimitReader(cfgFile, 4<<20)).Decode(&cfg); err != nil {
		return shimwire.BootConfig{}, fmt.Errorf("shim: decode BootConfig: %w", err)
	}
	return cfg, nil
}

type shimHost struct {
	cfg      shimwire.BootConfig
	metaPath string
	sockAddr string
	ln       net.Listener
	child    childProcess

	mu            sync.Mutex
	ring          *Ring
	meta          shimwire.Metadata
	controlGen    uint64
	ctrl          *ctrlConn
	cols          uint16
	rows          uint16
	cellW         uint16
	cellH         uint16
	idle          bool
	hasCheckpoint bool
	checkpointHdr shimwire.CheckpointHeader
	checkpointVT  []byte
	exited        bool
	exitCode      int64
	exitedAt      time.Time
	closing       bool

	pumpDone   chan struct{}
	shutdownCh chan shutdownReq
	stopCh     chan struct{}
	stopIdleCh chan struct{}

	metaMu      sync.Mutex
	metaRemoved bool

	inputMu      sync.Mutex
	inputCond    *sync.Cond
	inputQueue   [][]byte
	inputBytes   int
	inputClosed  bool
	inputSpaceCh chan struct{}
	inputDoneCh  chan struct{}
}

func (h *shimHost) serve() error {
	go h.pumpOutput()
	if h.cfg.Mode == shimwire.ModePTY {
		go h.pumpInput()
		go h.pollIdle()
	}
	go h.acceptLoop()
	go h.watchChildExit()

	req := <-h.shutdownCh
	close(h.stopCh)

	h.inputMu.Lock()
	if !h.inputClosed {
		h.inputClosed = true
		close(h.inputDoneCh)
	}
	h.inputQueue = nil
	h.inputBytes = 0
	if h.inputCond != nil {
		h.inputCond.Broadcast()
	}
	h.inputMu.Unlock()

	h.mu.Lock()
	h.closing = true
	ctrl := h.ctrl
	h.ctrl = nil
	h.mu.Unlock()

	var sweepErr error
	if req.kind == shutdownClose {
		sweepErr = h.child.SweepAndClose(req.grace, h.cfg.Scope)
	}
	select {
	case <-h.pumpDone:
	case <-time.After(time.Second):
	}

	h.removeMetaSafe()
	_ = h.ln.Close()
	if runtime.GOOS != "windows" {
		_ = os.Remove(h.sockAddr)
	}
	if ctrl != nil {
		ctrl.drainAndClose(250 * time.Millisecond)
	}
	return sweepErr
}

func (h *shimHost) pumpOutput() {
	defer close(h.pumpDone)
	buf := make([]byte, liveReadChunkBytes)
	for {
		n, err := h.child.ReadOutput(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			h.mu.Lock()
			seqEnd := h.ring.Append(chunk)
			ctrl := h.ctrl
			if ctrl != nil && ctrl.attached {
				payload := shimwire.EncodeSeqDataPayload(seqEnd, chunk)
				if !ctrl.enqueue(shimwire.FrameOutput, payload) {
					h.ctrl = nil
				}
			}
			h.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (h *shimHost) pollIdle() {
	ticker := time.NewTicker(idlePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopIdleCh:
			return
		case <-ticker.C:
			cur := h.child.Idle()
			h.mu.Lock()
			if cur != h.idle {
				h.idle = cur
				if h.ctrl != nil && h.ctrl.attached {
					if b, err := json.Marshal(shimwire.IdleChangedPayload{Idle: cur}); err == nil {
						if !h.ctrl.enqueue(shimwire.FrameIdleChanged, b) {
							h.ctrl = nil
						}
					}
				}
			}
			h.mu.Unlock()
		}
	}
}

func (h *shimHost) watchChildExit() {
	code := h.child.WaitExit()
	close(h.stopIdleCh)
	h.child.EndOutput(outputDrainGrace)
	<-h.pumpDone
	// Reap any lingering descendant processes on natural root exit while
	// keeping the ring buffer and exit metadata alive during linger.
	if h.cfg.Scope != "" || h.child.PID() > 0 {
		_ = procscope.SweepSync(h.cfg.Scope, h.child.PID(), time.Second)
	}

	now := time.Now().UTC()

	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return
	}
	h.exited = true
	h.exitCode = code
	h.exitedAt = now
	h.meta.Exited = true
	h.meta.ExitCode = code
	h.meta.ExitedAt = &now
	ctrl := h.ctrl
	attached := ctrl != nil && ctrl.attached
	if attached {
		if b, err := json.Marshal(shimwire.ExitedPayload{ExitCode: code, ExitedAt: now}); err == nil {
			if !ctrl.enqueue(shimwire.FrameExited, b) {
				h.ctrl = nil
				attached = false
			}
		}
	}
	h.mu.Unlock()

	if !attached {
		_ = h.flushMeta()
		timer := time.NewTimer(defaultLingerTTL)
		defer timer.Stop()
		select {
		case <-timer.C:
			h.triggerShutdown(shutdownReap, 0)
		case <-h.stopCh:
		}
		return
	}

	// An attached controller received FrameExited; allow a brief window for it
	// to drain FrameExited, send FrameReap / FrameClose, or disconnect cleanly.
	timer := time.NewTimer(attachedExitGrace)
	defer timer.Stop()
	select {
	case <-ctrl.done:
		h.triggerShutdown(shutdownReap, 0)
	case <-timer.C:
		h.triggerShutdown(shutdownReap, 0)
	case <-h.stopCh:
	}
}

func (h *shimHost) acceptLoop() {
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			return
		}
		go h.handleConn(conn)
	}
}

func (h *shimHost) handleConn(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := shimwire.VerifyPeerUID(conn); err != nil {
		_ = conn.Close()
		return
	}
	frame, err := shimwire.ReadFrame(conn)
	if err != nil || frame.Type != shimwire.FrameAuth {
		_ = conn.Close()
		return
	}
	var auth shimwire.AuthPayload
	if err := json.Unmarshal(frame.Payload, &auth); err != nil {
		_ = conn.Close()
		return
	}
	if auth.ProtoVersion != shimwire.ProtoVersion ||
		subtle.ConstantTimeCompare([]byte(auth.Token), []byte(h.cfg.Token)) != 1 ||
		auth.SessionID != h.cfg.SessionID ||
		auth.RunID != h.cfg.RunID {
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})

	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		_ = conn.Close()
		return
	}
	h.controlGen++
	gen := h.controlGen
	prev := h.ctrl
	ctrl := newCtrlConn(gen, conn)
	h.ctrl = ctrl
	hello := h.helloLocked(gen)
	helloBytes, err := json.Marshal(hello)
	if err != nil {
		h.ctrl = prev
		h.mu.Unlock()
		_ = conn.Close()
		return
	}
	ctrl.enqueue(shimwire.FrameHello, helloBytes)
	h.mu.Unlock()

	if prev != nil {
		prev.close()
	}

	go ctrl.writeLoop()

	for {
		f, err := shimwire.ReadFrame(conn)
		if err != nil {
			break
		}
		switch f.Type {
		case shimwire.FrameAttach:
			h.handleAttach(ctrl, f.Payload)
		case shimwire.FrameWrite:
			if h.cfg.Mode == shimwire.ModePTY {
				h.enqueueInput(ctrl, f.Payload)
			}
		case shimwire.FrameResize:
			h.handleResize(f.Payload)
		case shimwire.FrameCheckpoint:
			h.handleCheckpoint(f.Payload)
		case shimwire.FrameSignal:
			h.handleSignal(f.Payload)
		case shimwire.FrameUpdateMeta:
			h.handleUpdateMeta(f.Payload)
		case shimwire.FrameReap:
			h.triggerShutdown(shutdownReap, 0)
			return
		case shimwire.FrameClose:
			var cp shimwire.ClosePayload
			_ = json.Unmarshal(f.Payload, &cp)
			h.triggerShutdown(shutdownClose, time.Duration(cp.GraceMS)*time.Millisecond)
			return
		}
	}

	h.mu.Lock()
	if h.ctrl == ctrl {
		h.ctrl = nil
	}
	h.mu.Unlock()
	ctrl.close()
}

func (h *shimHost) enqueueInput(ctrl *ctrlConn, p []byte) {
	if len(p) == 0 {
		return
	}
	// Split frames larger than maxInputQueueBytes so valid writes up to
	// MaxFramePayload fit, and bound any backpressure wait so a wedged child
	// can never block handleConn from reading FrameSignal / FrameClose / FrameReap.
	for len(p) > 0 {
		chunkSize := min(len(p), maxInputQueueBytes)
		data := make([]byte, chunkSize)
		copy(data, p[:chunkSize])
		p = p[chunkSize:]

		var deadline *time.Timer
		for {
			h.inputMu.Lock()
			if h.inputClosed {
				h.inputMu.Unlock()
				if deadline != nil {
					deadline.Stop()
				}
				return
			}
			if h.inputBytes+len(data) <= maxInputQueueBytes {
				h.inputQueue = append(h.inputQueue, data)
				h.inputBytes += len(data)
				h.inputCond.Signal()
				h.inputMu.Unlock()
				if deadline != nil {
					deadline.Stop()
				}
				break
			}
			h.inputMu.Unlock()

			if deadline == nil {
				deadline = time.NewTimer(inputBackpressure)
			}
			select {
			case <-h.inputSpaceCh:
			case <-h.inputDoneCh:
				deadline.Stop()
				return
			case <-h.stopCh:
				deadline.Stop()
				return
			case <-ctrl.done:
				deadline.Stop()
				return
			case <-deadline.C:
				// Child stdin is wedged; drop overflow so control frames stay responsive.
				return
			}
		}
	}
}

func (h *shimHost) pumpInput() {
	for {
		h.inputMu.Lock()
		for len(h.inputQueue) == 0 && !h.inputClosed {
			h.inputCond.Wait()
		}
		if h.inputClosed {
			h.inputMu.Unlock()
			return
		}
		data := h.inputQueue[0]
		h.inputQueue[0] = nil
		h.inputQueue = h.inputQueue[1:]
		h.inputBytes -= len(data)
		h.inputMu.Unlock()
		select {
		case h.inputSpaceCh <- struct{}{}:
		default:
		}

		for len(data) > 0 {
			n, err := h.child.WriteInput(data)
			if err != nil {
				h.inputMu.Lock()
				if !h.inputClosed {
					h.inputClosed = true
					close(h.inputDoneCh)
				}
				h.inputQueue = nil
				h.inputBytes = 0
				h.inputCond.Broadcast()
				h.inputMu.Unlock()
				return
			}
			data = data[n:]
		}
	}
}

func (h *shimHost) helloLocked(gen uint64) shimwire.HelloPayload {
	return shimwire.HelloPayload{
		ProtoVersion:    shimwire.ProtoVersion,
		ControlGen:      gen,
		Mode:            h.cfg.Mode,
		AgentPID:        h.child.PID(),
		Cols:            h.cols,
		Rows:            h.rows,
		CellW:           h.cellW,
		CellH:           h.cellH,
		Idle:            h.idle,
		Exited:          h.exited,
		ExitCode:        h.exitCode,
		RingStartSeq:    h.ring.StartSeq(),
		HeadSeq:         h.ring.HeadSeq(),
		HasCheckpoint:   h.hasCheckpoint,
		CheckpointSeq:   h.checkpointHdr.Seq,
		CheckpointCols:  h.checkpointHdr.Cols,
		CheckpointRows:  h.checkpointHdr.Rows,
		CheckpointTitle: h.checkpointHdr.Title,
		TrackedModes:    h.ring.TrackedModes(),
	}
}

func (h *shimHost) handleAttach(ctrl *ctrlConn, payload []byte) {
	var req shimwire.AttachPayload
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &req); err != nil {
			return
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctrl != ctrl || h.closing {
		return
	}

	useCP := req.IncludeCheckpoint && h.hasCheckpoint
	if useCP {
		cpPayload, err := shimwire.EncodeCheckpointPayload(h.checkpointHdr, h.checkpointVT)
		if err == nil {
			if !ctrl.enqueue(shimwire.FrameCheckpointData, cpPayload) {
				h.ctrl = nil
				return
			}
		}
	}

	fromSeq := req.FromSeq
	ringStart := h.ring.StartSeq()
	if ringStart > 0 && !(useCP && fromSeq == h.checkpointHdr.Seq && fromSeq >= ringStart) && fromSeq <= ringStart {
		fromSeq = h.ring.SafeBoundaryFrom(ringStart)
	}

	replayBytes, actualStart := h.ring.SliceFrom(fromSeq)
	for off := 0; off < len(replayBytes); off += replayChunkBytes {
		end := min(off+replayChunkBytes, len(replayBytes))
		chunk := replayBytes[off:end]
		seqEnd := actualStart + uint64(end)
		if !ctrl.enqueue(shimwire.FrameOutput, shimwire.EncodeSeqDataPayload(seqEnd, chunk)) {
			h.ctrl = nil
			return
		}
	}

	doneBytes, _ := json.Marshal(shimwire.ReplayDonePayload{HeadSeq: h.ring.HeadSeq()})
	if !ctrl.enqueue(shimwire.FrameReplayDone, doneBytes) {
		h.ctrl = nil
		return
	}
	ctrl.attached = true

	if h.exited {
		if b, err := json.Marshal(shimwire.ExitedPayload{ExitCode: h.exitCode, ExitedAt: h.exitedAt}); err == nil {
			if !ctrl.enqueue(shimwire.FrameExited, b) {
				h.ctrl = nil
			}
		}
	}
}

func (h *shimHost) handleResize(payload []byte) {
	var p shimwire.ResizePayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	if err := h.child.Resize(p.Cols, p.Rows, p.CellW, p.CellH); err != nil {
		return
	}
	h.mu.Lock()
	h.cols = p.Cols
	h.rows = p.Rows
	h.cellW = p.CellW
	h.cellH = p.CellH
	// Invalidate any checkpoint created for the previous terminal geometry.
	h.hasCheckpoint = false
	h.checkpointHdr = shimwire.CheckpointHeader{}
	h.checkpointVT = nil
	h.mu.Unlock()
}

func (h *shimHost) handleCheckpoint(payload []byte) {
	hdr, vt, err := shimwire.DecodeCheckpointPayload(payload)
	if err != nil || len(vt) > shimwire.MaxCheckpointVTBytes {
		return
	}
	vtCopy := make([]byte, len(vt))
	copy(vtCopy, vt)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cols > 0 && h.rows > 0 && (hdr.Cols != h.cols || hdr.Rows != h.rows) {
		return
	}
	h.hasCheckpoint = true
	h.checkpointHdr = hdr
	h.checkpointVT = vtCopy
}

func (h *shimHost) handleSignal(payload []byte) {
	var p shimwire.SignalPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	_ = h.child.Signal(p.Sig)
}

func (h *shimHost) handleUpdateMeta(payload []byte) {
	var p shimwire.UpdateMetaPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	h.mu.Lock()
	if p.Codex != nil {
		h.meta.Codex = p.Codex
	}
	if p.ACP != nil {
		h.meta.ACP = p.ACP
	}
	if p.CleanupPaths != nil {
		h.meta.CleanupPaths = p.CleanupPaths
	}
	h.mu.Unlock()
	_ = h.flushMeta()
}

// flushMeta snapshots the latest h.meta under metaMu -> mu lock ordering so
// concurrent metadata updates and exit writes can never persist out of order,
// and never recreates metadata after teardown removal.
func (h *shimHost) flushMeta() error {
	h.metaMu.Lock()
	defer h.metaMu.Unlock()
	if h.metaRemoved {
		return nil
	}
	h.mu.Lock()
	metaCopy := h.meta
	h.mu.Unlock()
	return shimwire.WriteMetadataAtomic(h.metaPath, metaCopy)
}

func (h *shimHost) removeMetaSafe() {
	h.metaMu.Lock()
	h.metaRemoved = true
	_ = os.Remove(h.metaPath)
	h.metaMu.Unlock()
}

func (h *shimHost) triggerShutdown(kind shutdownKind, grace time.Duration) {
	select {
	case h.shutdownCh <- shutdownReq{kind: kind, grace: grace}:
	default:
	}
}

type ctrlConn struct {
	gen      uint64
	conn     net.Conn
	attached bool
	done     chan struct{}
	writeEnd chan struct{}

	outMu       sync.Mutex
	outCond     *sync.Cond
	outQ        []shimwire.Frame
	queuedBytes int
	draining    bool
	closed      bool
}

func newCtrlConn(gen uint64, conn net.Conn) *ctrlConn {
	c := &ctrlConn{
		gen:      gen,
		conn:     conn,
		done:     make(chan struct{}),
		writeEnd: make(chan struct{}),
	}
	c.outCond = sync.NewCond(&c.outMu)
	return c
}

func (c *ctrlConn) enqueue(typ shimwire.FrameType, payload []byte) bool {
	c.outMu.Lock()
	if c.closed || c.draining {
		c.outMu.Unlock()
		return false
	}
	if c.queuedBytes+len(payload) > maxOutQueueBytes {
		c.closed = true
		c.outCond.Broadcast()
		c.outMu.Unlock()
		close(c.done)
		_ = c.conn.Close()
		return false
	}
	c.outQ = append(c.outQ, shimwire.Frame{Type: typ, Payload: payload})
	c.queuedBytes += len(payload)
	c.outCond.Signal()
	c.outMu.Unlock()
	return true
}

func (c *ctrlConn) writeLoop() {
	defer close(c.writeEnd)
	for {
		c.outMu.Lock()
		for len(c.outQ) == 0 && !c.closed && !c.draining {
			c.outCond.Wait()
		}
		if c.closed || (len(c.outQ) == 0 && c.draining) {
			c.outMu.Unlock()
			return
		}
		batch := c.outQ
		c.outQ = nil
		c.queuedBytes = 0
		c.outMu.Unlock()

		for _, f := range batch {
			if err := shimwire.WriteFrame(c.conn, f.Type, f.Flags, f.Payload); err != nil {
				c.close()
				return
			}
		}
	}
}

func (c *ctrlConn) drainAndClose(timeout time.Duration) {
	c.outMu.Lock()
	if !c.closed {
		c.draining = true
		c.outCond.Broadcast()
	}
	c.outMu.Unlock()
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		select {
		case <-c.writeEnd:
		case <-timer.C:
		}
		timer.Stop()
	}
	c.close()
}

func (c *ctrlConn) close() {
	c.outMu.Lock()
	already := c.closed
	c.closed = true
	c.outCond.Broadcast()
	c.outMu.Unlock()
	if !already {
		close(c.done)
		_ = c.conn.Close()
	}
}

func buildChildEnv(cfg shimwire.BootConfig) []string {
	src := cfg.Env
	if src == nil {
		src = os.Environ()
	}
	scopePrefix := procscope.ScopeEnv + "="
	cfgPrefix := envCfgFD + "="
	readyPrefix := envReadyFD + "="
	out := make([]string, 0, len(src)+1)
	for _, kv := range src {
		if strings.HasPrefix(kv, scopePrefix) || strings.HasPrefix(kv, cfgPrefix) || strings.HasPrefix(kv, readyPrefix) {
			continue
		}
		out = append(out, kv)
	}
	if cfg.Scope != "" {
		out = append(out, scopePrefix+cfg.Scope)
	}
	return out
}

func withShimPipeEnv(base []string, cfgFD, readyFD string) []string {
	cfgPrefix := envCfgFD + "="
	readyPrefix := envReadyFD + "="
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		if strings.HasPrefix(kv, cfgPrefix) || strings.HasPrefix(kv, readyPrefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, cfgPrefix+cfgFD, readyPrefix+readyFD)
}

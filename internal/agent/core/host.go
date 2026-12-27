package core

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
)

const (
	envCfgFD               = "MAKO_CORE_CFG_FD"
	envReadyFD             = "MAKO_CORE_READY_FD"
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

// RunHost runs the mako-session core host for the given mode and metadata path.
// It reads BootConfig once from the inherited config pipe, launches the child,
// writes Metadata atomically, signals ReadyResult over the ready pipe, and
// serves the single-controller control socket until closed or reaped.
func RunHost(modeStr, metaPath string) error {
	mode := corewire.Mode(modeStr)
	switch mode {
	case corewire.ModePTY, corewire.ModeExec, corewire.ModeStdio:
	default:
		return fmt.Errorf("core: unknown mode %q", modeStr)
	}
	if metaPath == "" {
		return errors.New("core: empty metadata path")
	}

	readyFile, err := openInheritedPipe(envReadyFD, defaultReadyFD, "core-ready")
	if err != nil {
		return err
	}
	writeReadyAndClose := func(res corewire.ReadyResult) {
		if readyFile == nil {
			return
		}
		_ = json.NewEncoder(readyFile).Encode(res)
		_ = readyFile.Close()
		readyFile = nil
	}
	failBoot := func(err error) error {
		writeReadyAndClose(corewire.ReadyResult{
			CorePID: os.Getpid(),
			Error:   err.Error(),
		})
		return err
	}

	cfg, err := readBootConfigFromPipe()
	if err != nil {
		return failBoot(err)
	}
	if cfg.Mode != mode {
		return failBoot(fmt.Errorf("core: boot config mode %q does not match --mode %q", cfg.Mode, mode))
	}
	if len(cfg.Argv) == 0 {
		return failBoot(errors.New("core: empty boot config argv"))
	}
	if _, err := corewire.FileKey(cfg.SessionID, cfg.RunID); err != nil {
		return failBoot(err)
	}

	runDir := filepath.Dir(filepath.Dir(filepath.Clean(metaPath)))
	if runtime.GOOS != "windows" {
		if _, err := makoenv.EnsureCoreSocketDir(runDir); err != nil {
			return failBoot(err)
		}
	}
	sockAddr := cfg.SockPath
	if sockAddr == "" {
		sockAddr, err = corewire.SocketAddr(runDir, cfg.SessionID, cfg.RunID)
		if err != nil {
			return failBoot(err)
		}
	}

	ln, err := corewire.Listen(sockAddr)
	if err != nil {
		return failBoot(err)
	}

	var (
		child childProcess
		ring  *Ring
	)
	switch mode {
	case corewire.ModePTY:
		child, err = startPTYChild(cfg)
		ring = NewRing(ClampRingSize(cfg.MaxDetachedLogBytes, DefaultRingSize))
	case corewire.ModeExec:
		child, err = startExecChild(cfg)
		ring = NewRing(min(ExecRingSize, ClampRingSize(cfg.MaxDetachedLogBytes, ExecRingSize)))
	case corewire.ModeStdio:
		child, err = startStdioChild(cfg)
		ring = NewRing(min(ExecRingSize, ClampRingSize(cfg.MaxDetachedLogBytes, ExecRingSize)))
	}
	if err != nil {
		_ = ln.Close()
		return failBoot(err)
	}

	coreStartedNS := time.Now().UnixNano()
	cols, rows := cfg.Cols, cfg.Rows
	if mode == corewire.ModePTY {
		if cols == 0 {
			cols = 80
		}
		if rows == 0 {
			rows = 24
		}
	}

	meta := corewire.Metadata{
		ProtoVersion:     corewire.ProtoVersion,
		CoreBuild:        cfg.BuildHash,
		CoreVersion:      config.Version,
		SessionID:        cfg.SessionID,
		RunID:            cfg.RunID,
		Role:             cfg.Role,
		Mode:             mode,
		CorePID:          os.Getpid(),
		CoreStartedNS:    coreStartedNS,
		AgentPID:         child.PID(),
		AgentStartedNS:   child.StartedNS(),
		Token:            cfg.Token,
		Scope:            cfg.Scope,
		Cols:             cols,
		Rows:             rows,
		TranscriptEnv:    cfg.TranscriptEnv,
		UsageAccount:     cfg.UsageAccount,
		SSHAgentSock:     cfg.SSHAgentSock,
		SSHAgentFallback: cfg.SSHAgentFallback,
		CleanupPaths:     cfg.CleanupPaths,
		Codex:            cfg.Codex,
		ACP:              cfg.ACP,
	}
	if err := corewire.WriteMetadataAtomic(metaPath, meta); err != nil {
		_ = child.SweepAndClose(500*time.Millisecond, cfg.Scope)
		_ = ln.Close()
		return failBoot(err)
	}

	writeReadyAndClose(corewire.ReadyResult{
		CorePID:        os.Getpid(),
		CoreStartedNS:  coreStartedNS,
		AgentPID:       child.PID(),
		AgentStartedNS: child.StartedNS(),
		SockPath:       sockAddr,
	})

	h := &coreHost{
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
	case corewire.ModeStdio:
		return newStdioHost(h).serve()
	}
	return h.serve()
}

func readBootConfigFromPipe() (corewire.BootConfig, error) {
	cfgFile, err := openInheritedPipe(envCfgFD, defaultCfgFD, "core-cfg")
	if err != nil {
		return corewire.BootConfig{}, err
	}
	defer cfgFile.Close()

	var cfg corewire.BootConfig
	if err := json.NewDecoder(io.LimitReader(cfgFile, 4<<20)).Decode(&cfg); err != nil {
		return corewire.BootConfig{}, fmt.Errorf("core: decode BootConfig: %w", err)
	}
	return cfg, nil
}

type writeAckTarget struct {
	ctrl *ctrlConn
	id   uint64
	once sync.Once
}

func (a *writeAckTarget) send(written int, errStr string) {
	if a == nil || a.ctrl == nil {
		return
	}
	a.once.Do(func() {
		if b, err := json.Marshal(corewire.WriteAckPayload{
			ID:      a.id,
			Written: written,
			Err:     errStr,
		}); err == nil {
			a.ctrl.enqueuePriority(corewire.FrameWriteAck, b)
		}
	})
}

type inputItem struct {
	data    []byte
	ack     *writeAckTarget
	ackBase int
	ackEnd  bool
}

type coreHost struct {
	cfg      corewire.BootConfig
	metaPath string
	sockAddr string
	ln       net.Listener
	child    childProcess

	mu            sync.Mutex
	ring          *Ring
	meta          corewire.Metadata
	controlGen    uint64
	ctrl          *ctrlConn
	cols          uint16
	rows          uint16
	cellW         uint16
	cellH         uint16
	idle          bool
	hasCheckpoint bool
	checkpointHdr corewire.CheckpointHeader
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
	inputQueue   []inputItem
	inputBytes   int
	inputClosed  bool
	inputSpaceCh chan struct{}
	inputDoneCh  chan struct{}
}

func (h *coreHost) serve() error {
	go h.pumpOutput()
	if h.cfg.Mode == corewire.ModePTY {
		go h.pumpInput()
		go h.pollIdle()
	}
	go accept.Loop(context.Background(), h.ln, slog.Default(), func(conn net.Conn) { go h.handleConn(conn) })
	go h.watchChildExit()

	req := <-h.shutdownCh
	close(h.stopCh)

	h.inputMu.Lock()
	if !h.inputClosed {
		h.inputClosed = true
		close(h.inputDoneCh)
	}
	droppedInput := h.inputQueue
	h.inputQueue = nil
	h.inputBytes = 0
	if h.inputCond != nil {
		h.inputCond.Broadcast()
	}
	h.inputMu.Unlock()
	for _, item := range droppedInput {
		item.ack.send(item.ackBase, "input closed")
	}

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

func (h *coreHost) pumpOutput() {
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
				payload := corewire.EncodeSeqDataPayload(seqEnd, chunk)
				if !ctrl.enqueue(corewire.FrameOutput, payload) {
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

func (h *coreHost) pollIdle() {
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
					if b, err := json.Marshal(corewire.IdleChangedPayload{Idle: cur}); err == nil {
						if !h.ctrl.enqueue(corewire.FrameIdleChanged, b) {
							h.ctrl = nil
						}
					}
				}
			}
			h.mu.Unlock()
		}
	}
}

func (h *coreHost) watchChildExit() {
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
		if b, err := json.Marshal(corewire.ExitedPayload{ExitCode: code, ExitedAt: now}); err == nil {
			if !ctrl.enqueue(corewire.FrameExited, b) {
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

func (h *coreHost) handleConn(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := corewire.VerifyPeerUID(conn); err != nil {
		_ = conn.Close()
		return
	}
	frame, err := corewire.ReadFrame(conn)
	if err != nil || frame.Type != corewire.FrameAuth {
		_ = conn.Close()
		return
	}
	var auth corewire.AuthPayload
	if err := json.Unmarshal(frame.Payload, &auth); err != nil {
		_ = conn.Close()
		return
	}
	if auth.ProtoVersion != corewire.ProtoVersion ||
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
	ctrl.enqueue(corewire.FrameHello, helloBytes)
	h.mu.Unlock()

	if prev != nil {
		prev.close()
	}

	go ctrl.writeLoop()

	for {
		f, err := corewire.ReadFrame(conn)
		if err != nil {
			break
		}
		switch f.Type {
		case corewire.FrameAttach:
			h.handleAttach(ctrl, f.Payload)
		case corewire.FrameWrite:
			if h.cfg.Mode == corewire.ModePTY {
				if f.Flags&corewire.FlagWriteAck != 0 {
					id, data, err := corewire.DecodeSeqDataPayload(f.Payload)
					if err != nil {
						break
					}
					h.enqueueInput(ctrl, data, &writeAckTarget{ctrl: ctrl, id: id})
				} else {
					h.enqueueInput(ctrl, f.Payload, nil)
				}
			}
		case corewire.FrameResize:
			h.handleResize(f.Payload)
		case corewire.FrameCheckpoint:
			h.handleCheckpoint(f.Payload)
		case corewire.FrameSignal:
			h.handleSignal(f.Payload)
		case corewire.FrameUpdateMeta:
			h.handleUpdateMeta(f.Payload)
		case corewire.FrameReap:
			h.triggerShutdown(shutdownReap, 0)
			return
		case corewire.FrameClose:
			var cp corewire.ClosePayload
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

func (h *coreHost) enqueueInput(ctrl *ctrlConn, p []byte, ack *writeAckTarget) {
	if len(p) == 0 {
		ack.send(0, "")
		return
	}
	// Split frames larger than maxInputQueueBytes so valid writes up to
	// MaxFramePayload fit, and bound any backpressure wait so a wedged child
	// can never block handleConn from reading FrameSignal / FrameClose / FrameReap.
	base := 0
	for len(p) > 0 {
		chunkSize := min(len(p), maxInputQueueBytes)
		data := make([]byte, chunkSize)
		copy(data, p[:chunkSize])
		p = p[chunkSize:]
		isFinal := len(p) == 0

		var deadline *time.Timer
		for {
			h.inputMu.Lock()
			if h.inputClosed {
				h.inputMu.Unlock()
				if deadline != nil {
					deadline.Stop()
				}
				ack.send(base, "input closed")
				return
			}
			if h.inputBytes+len(data) <= maxInputQueueBytes {
				h.inputQueue = append(h.inputQueue, inputItem{
					data:    data,
					ack:     ack,
					ackBase: base,
					ackEnd:  isFinal,
				})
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
				ack.send(base, "input closed")
				return
			case <-h.stopCh:
				deadline.Stop()
				ack.send(base, "input closed")
				return
			case <-ctrl.done:
				deadline.Stop()
				return
			case <-deadline.C:
				// Child stdin is wedged; drop overflow so control frames stay responsive,
				// and explicitly report failure to the waiting controller.
				ack.send(base, "input backpressure timeout")
				return
			}
		}
		base += chunkSize
	}
}

func (h *coreHost) pumpInput() {
	for {
		h.inputMu.Lock()
		for len(h.inputQueue) == 0 && !h.inputClosed {
			h.inputCond.Wait()
		}
		if h.inputClosed {
			h.inputMu.Unlock()
			return
		}
		item := h.inputQueue[0]
		h.inputQueue[0] = inputItem{}
		h.inputQueue = h.inputQueue[1:]
		h.inputBytes -= len(item.data)
		h.inputMu.Unlock()
		select {
		case h.inputSpaceCh <- struct{}{}:
		default:
		}

		data := item.data
		written := 0
		for len(data) > 0 {
			n, err := h.child.WriteInput(data)
			written += n
			if err != nil {
				item.ack.send(item.ackBase+written, err.Error())
				h.inputMu.Lock()
				if !h.inputClosed {
					h.inputClosed = true
					close(h.inputDoneCh)
				}
				rem := h.inputQueue
				h.inputQueue = nil
				h.inputBytes = 0
				h.inputCond.Broadcast()
				h.inputMu.Unlock()
				for _, q := range rem {
					q.ack.send(q.ackBase, err.Error())
				}
				return
			}
			data = data[n:]
		}
		if item.ackEnd {
			item.ack.send(item.ackBase+written, "")
		}
	}
}

func (h *coreHost) helloLocked(gen uint64) corewire.HelloPayload {
	return corewire.HelloPayload{
		ProtoVersion:    corewire.ProtoVersion,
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
		WriteAck:        h.cfg.Mode == corewire.ModePTY,
	}
}

func (h *coreHost) handleAttach(ctrl *ctrlConn, payload []byte) {
	var req corewire.AttachPayload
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
		cpPayload, err := corewire.EncodeCheckpointPayload(h.checkpointHdr, h.checkpointVT)
		if err == nil {
			if !ctrl.enqueue(corewire.FrameCheckpointData, cpPayload) {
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
		if !ctrl.enqueue(corewire.FrameOutput, corewire.EncodeSeqDataPayload(seqEnd, chunk)) {
			h.ctrl = nil
			return
		}
	}

	doneBytes, _ := json.Marshal(corewire.ReplayDonePayload{HeadSeq: h.ring.HeadSeq()})
	if !ctrl.enqueue(corewire.FrameReplayDone, doneBytes) {
		h.ctrl = nil
		return
	}
	ctrl.attached = true

	if h.exited {
		if b, err := json.Marshal(corewire.ExitedPayload{ExitCode: h.exitCode, ExitedAt: h.exitedAt}); err == nil {
			if !ctrl.enqueue(corewire.FrameExited, b) {
				h.ctrl = nil
			}
		}
	}
}

func (h *coreHost) handleResize(payload []byte) {
	var p corewire.ResizePayload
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
	h.checkpointHdr = corewire.CheckpointHeader{}
	h.checkpointVT = nil
	h.mu.Unlock()
}

func (h *coreHost) handleCheckpoint(payload []byte) {
	hdr, vt, err := corewire.DecodeCheckpointPayload(payload)
	if err != nil || len(vt) > corewire.MaxCheckpointVTBytes {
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

func (h *coreHost) handleSignal(payload []byte) {
	var p corewire.SignalPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return
	}
	_ = h.child.Signal(p.Sig)
}

func (h *coreHost) handleUpdateMeta(payload []byte) {
	var p corewire.UpdateMetaPayload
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
func (h *coreHost) flushMeta() error {
	h.metaMu.Lock()
	defer h.metaMu.Unlock()
	if h.metaRemoved {
		return nil
	}
	h.mu.Lock()
	metaCopy := h.meta
	h.mu.Unlock()
	return corewire.WriteMetadataAtomic(h.metaPath, metaCopy)
}

func (h *coreHost) removeMetaSafe() {
	h.metaMu.Lock()
	h.metaRemoved = true
	_ = os.Remove(h.metaPath)
	h.metaMu.Unlock()
}

func (h *coreHost) triggerShutdown(kind shutdownKind, grace time.Duration) {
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
	prioQ       []corewire.Frame
	outQ        []corewire.Frame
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

func (c *ctrlConn) enqueue(typ corewire.FrameType, payload []byte) bool {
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
	c.outQ = append(c.outQ, corewire.Frame{Type: typ, Payload: payload})
	c.queuedBytes += len(payload)
	c.outCond.Signal()
	c.outMu.Unlock()
	return true
}

func (c *ctrlConn) enqueuePriority(typ corewire.FrameType, payload []byte) bool {
	c.outMu.Lock()
	if c.closed || c.draining {
		c.outMu.Unlock()
		return false
	}
	c.prioQ = append(c.prioQ, corewire.Frame{Type: typ, Payload: payload})
	c.outCond.Signal()
	c.outMu.Unlock()
	return true
}

func (c *ctrlConn) writeLoop() {
	defer close(c.writeEnd)
	for {
		c.outMu.Lock()
		for len(c.prioQ) == 0 && len(c.outQ) == 0 && !c.closed && !c.draining {
			c.outCond.Wait()
		}
		if c.closed || (len(c.prioQ) == 0 && len(c.outQ) == 0 && c.draining) {
			c.outMu.Unlock()
			return
		}
		prio := c.prioQ
		c.prioQ = nil
		batch := c.outQ
		c.outQ = nil
		c.queuedBytes = 0
		c.outMu.Unlock()

		for _, f := range prio {
			if err := corewire.WriteFrame(c.conn, f.Type, f.Flags, f.Payload); err != nil {
				c.close()
				return
			}
		}
		for _, f := range batch {
			if err := corewire.WriteFrame(c.conn, f.Type, f.Flags, f.Payload); err != nil {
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

func buildChildEnv(cfg corewire.BootConfig) []string {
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

func withCorePipeEnv(base []string, cfgFD, readyFD string) []string {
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

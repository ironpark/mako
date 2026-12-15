package core

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/corewire"
)

type stdioChild struct {
	childProcess  // exec mode owns the process group/job and stderr pipe
	stdin, stdout *os.File
}

func startStdioChild(cfg corewire.BootConfig) (childProcess, error) {
	inR, inW, err := createInheritablePipe(true, false)
	if err != nil {
		return nil, err
	}
	defer inR.Close()
	outR, outW, err := createInheritablePipe(false, true)
	if err != nil {
		inW.Close()
		return nil, err
	}
	defer outW.Close()
	child, err := startPipedExecChild(cfg, inR, outW)
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, err
	}
	return &stdioChild{child, inW, outR}, nil
}

func (c *stdioChild) SweepAndClose(grace time.Duration, scope string) error {
	err := c.childProcess.SweepAndClose(grace, scope)
	c.stdin.Close()
	c.stdout.Close()
	return err
}

type rpcEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func rpcID(raw json.RawMessage) string {
	id := string(bytes.TrimSpace(raw))
	if id == "null" {
		return ""
	}
	return id
}

// Preserve extension fields, numbers and the original ID token.
func setRPCID(line []byte, id json.RawMessage) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(line, &obj); err != nil {
		return nil, err
	}
	obj["id"] = id
	return encodeRPC(obj)
}

func encodeRPC(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

type daemonRequest struct {
	gen     uint64
	localID json.RawMessage
	method  string
}

type agentRequest struct {
	seq, deliveredGen uint64
	rawID             json.RawMessage
	method            string
	line              []byte
}

type stdioController struct {
	conn               net.Conn
	gen                uint64
	attached           bool
	disconnected       bool
	cursor, replayHead uint64
	checkpoint         []byte
	replaying          bool
	exitSent           bool
	// A takeover closes the socket and joins its writer before examining
	// deliveredGen. A reverse request is delivered only after a successful write.
	writerDone chan struct{}
}

// after is the last RPC_RECV sequence observed before this result. A live
// orphaned session/prompt must not finish a turn ahead of its final text.
type queuedOrphan struct {
	after   uint64
	payload []byte
}

type stdioHost struct {
	*coreHost
	pipes         *stdioChild
	cond          *sync.Cond
	claimMu       sync.Mutex
	controller    *stdioController
	checkpoint    []byte
	checkpointSeq uint64
	head, wireID  uint64
	recv          recvQueue
	orphans       []queuedOrphan
	orphanBytes   int
	afterOrphan   bool
	daemonReq     map[uint64]*daemonRequest
	agentReq      map[string]*agentRequest
	retries       []*agentRequest
	// Pipe writes must never block the socket reader that processes ACK_RECV.
	input      [][]byte
	inputBytes int

	stop       chan struct{}
	cleaned    chan struct{}
	rootExited chan struct{}
}

func newStdioHost(base *coreHost) *stdioHost {
	h := &stdioHost{
		coreHost:   base,
		pipes:      base.child.(*stdioChild),
		daemonReq:  make(map[uint64]*daemonRequest),
		agentReq:   make(map[string]*agentRequest),
		stop:       make(chan struct{}),
		cleaned:    make(chan struct{}),
		rootExited: make(chan struct{}),
	}
	h.cond = sync.NewCond(&h.mu)
	return h
}

func (h *stdioHost) serve() error {
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := h.child.ReadOutput(buf)
			if n > 0 {
				h.ring.Append(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go h.pumpInput()
	go h.pumpRPC()
	go h.watchExit()
	go func() {
		for {
			conn, err := h.ln.Accept()
			if err != nil {
				return
			}
			go h.connection(conn)
		}
	}()
	req := <-h.shutdownCh
	h.mu.Lock()
	h.closing = true
	ctrl := h.controller
	close(h.stop)
	h.cond.Broadcast()
	h.mu.Unlock()
	h.ln.Close()
	err := h.child.SweepAndClose(req.grace, h.cfg.Scope)
	<-h.pumpDone
	h.removeMetaSafe()
	if runtime.GOOS != "windows" {
		os.Remove(h.sockAddr)
	}
	close(h.cleaned)
	if ctrl != nil {
		ctrl.conn.Close()
	}
	return err
}

func (h *stdioHost) watchExit() {
	code := h.child.WaitExit()
	close(h.rootExited)
	timer := time.AfterFunc(defaultLingerTTL, func() { h.triggerShutdown(shutdownReap, 0) })
	defer timer.Stop()
	// A descendant can inherit stdout after the group leader exits.
	_ = h.pipes.stdout.SetReadDeadline(time.Now().Add(outputDrainGrace))
	<-h.pumpDone
	// Reap lingering child processes (e.g. MCP servers/tools) on natural exit
	// while retaining buffered RPC history and exit metadata during linger.
	if h.cfg.Scope != "" || h.child.PID() > 0 {
		_ = procscope.SweepSync(h.cfg.Scope, h.child.PID(), time.Second)
	}
	writeMeta := false
	h.mu.Lock()
	if !h.closing {
		now := time.Now().UTC()
		h.exited = true
		h.exitCode = code
		h.exitedAt = now
		h.meta.Exited = true
		h.meta.ExitCode = code
		h.meta.ExitedAt = &now
		writeMeta = true
		h.cond.Broadcast()
	}
	h.mu.Unlock()
	if writeMeta {
		_ = h.flushMeta()
	}
	<-h.stop
}

// Reset the drain deadline after flow control waits. Buffered pipe bytes must
// still be readable if the controller attaches long after the child exited.
func (h *stdioHost) Read(p []byte) (int, error) {
	select {
	case <-h.rootExited:
		_ = h.pipes.stdout.SetReadDeadline(time.Now().Add(outputDrainGrace))
	default:
	}
	return h.pipes.stdout.Read(p)
}

func (h *stdioHost) queueLimit() int {
	if h.coreHost == nil || h.cfg.MaxDetachedLogBytes <= 0 {
		return acpQueueLimit
	}
	return max(ClampRingSize(h.cfg.MaxDetachedLogBytes, acpQueueLimit), 64<<10)
}

func (h *stdioHost) coalesceThreshold() int {
	if h.coreHost == nil || h.cfg.MaxDetachedLogBytes <= 0 {
		return acpCoalesceThreshold
	}
	return max(h.queueLimit()/2, 32<<10)
}

func (h *stdioHost) pumpRPC() {
	defer close(h.pumpDone)
	r := bufio.NewReaderSize(h, 64<<10)
	limit := h.queueLimit()
	for {
		h.mu.Lock()
		for h.used() >= limit && !h.closing {
			if h.offline() {
				h.recv.compact()
				if h.used() < limit {
					break
				}
			}
			h.cond.Wait()
		}
		stopped := h.closing
		h.mu.Unlock()
		if stopped {
			break
		}
		line, err := readBoundedLine(r, acpLineLimit+2)
		if errors.Is(err, errLineTooLong) {
			// Skip oversized non-protocol stdout lines instead of killing the agent.
			continue
		}
		if len(line) > 0 {
			if rerr := h.receive(line); rerr != nil {
				if !errors.Is(rerr, net.ErrClosed) {
					h.triggerShutdown(shutdownClose, 0)
				}
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, os.ErrClosed) {
				break
			}
			h.triggerShutdown(shutdownClose, 0)
			return
		}
	}
}

var errLineTooLong = errors.New("core: line exceeds limit")

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	tooLong := false
	for {
		frag, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if !tooLong {
				if len(out)+len(frag) > limit {
					tooLong = true
					out = nil
				} else {
					out = append(out, frag...)
				}
			}
			continue
		}
		if !tooLong && len(frag) > 0 {
			if len(out)+len(frag) > limit {
				tooLong = true
				out = nil
			} else {
				out = append(out, frag...)
			}
		}
		if tooLong {
			return nil, errLineTooLong
		}
		out = bytes.TrimSuffix(out, []byte{'\n'})
		out = bytes.TrimSuffix(out, []byte{'\r'})
		if err != nil {
			return out, err
		}
		return out, nil
	}
}

func (h *stdioHost) used() int { return h.recv.bytes + h.orphanBytes }

func (h *stdioHost) offline() bool {
	return h.controller == nil || h.controller.disconnected || !h.controller.attached
}

func (h *stdioHost) receive(line []byte) error {
	var env rpcEnvelope
	obj := bytes.TrimSpace(line)
	// Match acp-go StdioTransport resilience: skip blank lines and non-JSON debug
	// output on stdout without terminating the live agent process tree.
	if len(obj) == 0 || len(line) > acpLineLimit || bytes.IndexByte(line, '\r') >= 0 || obj[0] != '{' || !utf8.Valid(line) || json.Unmarshal(line, &env) != nil {
		return nil
	}
	id := rpcID(env.ID)
	line = bytes.Clone(line)
	h.mu.Lock()
	defer h.mu.Unlock()
	var req *daemonRequest
	if env.Method == "" && id != "" {
		wire, err := strconv.ParseUint(id, 10, 64)
		if err == nil {
			req = h.daemonReq[wire]
			delete(h.daemonReq, wire)
		}
		// A duplicate or unknown response has no local recipient. In
		// particular its wire ID must never resolve a daemon-local request.
		if req == nil {
			return nil
		}
	}
	var orphan []byte
	if req != nil {
		var err error
		line, err = setRPCID(line, req.localID)
		if err != nil {
			return err
		}
		orphan, err = encodeRPC(corewire.OrphanRPCResultPayload{Method: req.method, Result: env.Result, Error: env.Error})
		if err != nil {
			return err
		}
	}
	for !h.closing {
		stale := req != nil && (h.controller == nil || h.controller.disconnected || req.gen != h.controlGen)
		size := len(line) + 8
		if stale {
			size = len(orphan)
		}
		if size > corewire.MaxFramePayload {
			return errors.New("core: translated response exceeds frame limit")
		}
		limit := h.queueLimit()
		if h.used()+size > limit && h.offline() {
			h.recv.compact()
		}
		if h.used() == 0 || h.used()+size <= limit {
			if stale {
				h.orphans = append(h.orphans, queuedOrphan{after: h.head, payload: orphan})
				h.orphanBytes += size
				h.afterOrphan = true
			} else {
				h.head++
				r := recvRecord{first: h.head, seq: h.head, line: line, reply: req, boundary: h.afterOrphan}
				h.afterOrphan = false
				if env.Method != "" && id != "" {
					r.reverse = id
					h.agentReq[id] = &agentRequest{seq: h.head, rawID: env.ID, method: env.Method, line: line}
				}
				h.recv.append(r)
				if h.offline() && h.used() >= h.coalesceThreshold() && h.recv.bytes >= h.recv.nextScan {
					h.recv.compact()
				}
			}
			h.cond.Broadcast()
			return nil
		}
		h.cond.Wait()
	}
	return net.ErrClosed
}

func (h *stdioHost) queueInput(line []byte) error {
	if h.inputBytes+len(line) > acpQueueLimit {
		return errors.New("core: stdio input queue full")
	}
	h.input = append(h.input, line)
	h.inputBytes += len(line)

	h.cond.Broadcast()
	return nil
}

// queueSyntheticInput enqueues small core-generated recovery errors (e.g.
// -32000 for interrupted host tools) without letting a full user queue drop them.
func (h *stdioHost) queueSyntheticInput(line []byte) {
	h.input = append(h.input, line)
	h.inputBytes += len(line)
	h.cond.Broadcast()
}

func (h *stdioHost) pumpInput() {
	for {
		h.mu.Lock()
		for len(h.input) == 0 && !h.closing {
			h.cond.Wait()
		}
		if h.closing {
			h.mu.Unlock()
			return
		}
		line := h.input[0]
		h.input[0] = nil
		h.input = h.input[1:]
		h.inputBytes -= len(line)

		h.mu.Unlock()
		if _, err := h.pipes.stdin.Write(append(line, '\n')); err != nil {
			return
		}
	}
}

// sendRPC runs under mu and never performs child I/O.
func (h *stdioHost) sendRPC(c *stdioController, p []byte) error {
	line, err := corewire.DecodeRPCSend(p)
	if err != nil {
		return err
	}
	var env rpcEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return err
	}
	id := rpcID(env.ID)
	var nextWireID uint64
	if env.Method != "" && id != "" {
		nextWireID = h.wireID + 1
		line, err = setRPCID(line, json.RawMessage(strconv.FormatUint(nextWireID, 10)))
		if err != nil {
			return err
		}
	}
	// Check queue capacity BEFORE committing daemonReq / agentReq mutations
	// so a rejected enqueue never drops pending reverse requests or leaks wire IDs.
	if err := h.queueInput(line); err != nil {
		return err
	}
	if nextWireID != 0 {
		h.wireID = nextWireID
		h.daemonReq[nextWireID] = &daemonRequest{gen: c.gen, localID: env.ID, method: env.Method}
	} else if env.Method == "" && id != "" {
		delete(h.agentReq, id)
	}
	return nil
}

func (h *stdioHost) connection(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if corewire.VerifyPeerUID(conn) != nil {
		return
	}
	f, err := corewire.ReadFrame(conn)
	var auth corewire.AuthPayload
	if err != nil || f.Type != corewire.FrameAuth || json.Unmarshal(f.Payload, &auth) != nil ||
		auth.ProtoVersion != corewire.ProtoVersion || auth.SessionID != h.cfg.SessionID || auth.RunID != h.cfg.RunID ||
		subtle.ConstantTimeCompare([]byte(auth.Token), []byte(h.cfg.Token)) != 1 {
		return
	}

	h.claimMu.Lock()
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		h.claimMu.Unlock()
		return
	}
	prev := h.controller
	h.controller = nil
	h.cond.Broadcast()
	h.mu.Unlock()
	if prev != nil {
		prev.conn.Close()
		<-prev.writerDone
	}
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		h.claimMu.Unlock()
		return
	}
	h.controlGen++
	c := &stdioController{conn: conn, gen: h.controlGen, writerDone: make(chan struct{})}
	h.controller = c
	hello := corewire.HelloPayload{
		ProtoVersion:  corewire.ProtoVersion,
		Mode:          corewire.ModeStdio,
		ControlGen:    c.gen,
		AgentPID:      h.child.PID(),
		HeadSeq:       h.head,
		HasCheckpoint: h.checkpoint != nil,
		CheckpointSeq: h.checkpointSeq,
		Exited:        h.exited,
		ExitCode:      h.exitCode,
	}
	if len(h.recv.records) > 0 {
		hello.RingStartSeq = h.recv.records[0].first
	}
	h.mu.Unlock()
	h.claimMu.Unlock()
	defer func() {
		conn.Close()
		h.mu.Lock()
		c.disconnected = true
		for i := range h.recv.records {
			h.recv.records[i].sent = false
		}
		h.recv.compacted = 0
		h.recv.nextScan = 0
		h.cond.Broadcast()
		h.mu.Unlock()
		<-c.writerDone
		h.mu.Lock()
		if h.controller == c {
			h.controller = nil
		}
		h.mu.Unlock()
	}()
	go func() {
		defer close(c.writerDone)
		if corewire.WriteJSONFrame(conn, corewire.FrameHello, hello) == nil {
			conn.SetDeadline(time.Time{})
			h.writeController(c)
		}
		// Closing the socket wakes the reader on a failed delivery.
		if !h.isClosing() {
			conn.Close()
		}
	}()
	for {
		f, err := corewire.ReadFrame(conn)
		if err != nil {
			return
		}
		h.mu.Lock()
		if h.controller != c || h.closing {
			h.mu.Unlock()
			return
		}
		err = h.handle(c, f)
		h.mu.Unlock()
		if errors.Is(err, errStdioShutdown) {
			<-h.cleaned
			return
		}
		if err != nil {
			return
		}
	}
}

var errStdioShutdown = errors.New("stdio shutdown")

func (h *stdioHost) isClosing() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.closing }

func (h *stdioHost) handle(c *stdioController, f corewire.Frame) error {
	switch f.Type {
	case corewire.FrameAttach:
		var p corewire.AttachPayload
		if err := json.Unmarshal(f.Payload, &p); err != nil {
			return err
		}
		if !c.attached {
			h.attach(c, p)
		}
	case corewire.FrameClose, corewire.FrameReap:
		var p corewire.ClosePayload
		if len(f.Payload) > 0 {
			if err := json.Unmarshal(f.Payload, &p); err != nil {
				return err
			}
		}
		h.closing = true
		h.cond.Broadcast()
		h.triggerShutdown(shutdownClose, time.Duration(p.GraceMS)*time.Millisecond)
		return errStdioShutdown
	case corewire.FrameSignal:
		h.handleSignal(f.Payload)
	case corewire.FrameUpdateMeta:
		var p corewire.UpdateMetaPayload
		if err := json.Unmarshal(f.Payload, &p); err != nil {
			return err
		}
		if p.ACP != nil {
			h.meta.ACP = p.ACP
		}
		if p.CleanupPaths != nil {
			h.meta.CleanupPaths = p.CleanupPaths
		}
		h.mu.Unlock()
		err := h.flushMeta()
		h.mu.Lock()
		return err
	case corewire.FrameRPCSend:
		if c.attached {
			return h.sendRPC(c, f.Payload)
		}
	case corewire.FrameAckRecv:
		var p corewire.AckRecvPayload
		if err := json.Unmarshal(f.Payload, &p); err != nil {
			return err
		}
		if c.attached && p.Seq <= c.cursor {
			thresh := h.coalesceThreshold()
			if h.checkpoint == nil {
				h.recv.ack(p.Seq, thresh)
			} else if prune := min(p.Seq, h.checkpointSeq); prune > 0 {
				h.recv.ack(prune, thresh)
			}
			h.cond.Broadcast()
		}
	case corewire.FrameACPCheckpoint:
		var p corewire.ACPCheckpointPayload
		if err := json.Unmarshal(f.Payload, &p); err != nil {
			return err
		}
		if c.attached && p.Seq >= h.checkpointSeq && p.Seq <= c.cursor {
			h.checkpointSeq = p.Seq
			h.checkpoint = f.Payload
			h.recv.ack(h.checkpointSeq, h.coalesceThreshold())
			h.cond.Broadcast()
		}
	}
	return nil
}

// attach runs after the previous socket writer has stopped. It resolves each
// reverse call exactly once, even if its RPC_RECV has already been ACKed.
func (h *stdioHost) attach(c *stdioController, p corewire.AttachPayload) {
	c.cursor = min(p.FromSeq, h.head)
	if h.checkpoint != nil {
		c.checkpoint = h.checkpoint
		c.cursor = max(c.cursor, h.checkpointSeq)
	}
	h.recv.ack(c.cursor, h.coalesceThreshold())
	h.retries = nil
	for key, r := range h.agentReq {
		if r.deliveredGen != 0 && r.deliveredGen != c.gen && r.method != "session/request_permission" && r.method != "fs/read_text_file" {
			line := append([]byte(`{"jsonrpc":"2.0","id":`), r.rawID...)
			line = append(line, `,"error":{"code":-32000,"message":"daemon restarted during host tool execution"}}`...)
			h.queueSyntheticInput(line)
			delete(h.agentReq, key)
			continue
		}
		i := h.indexAfter(r.seq - 1)
		if i == len(h.recv.records) || h.recv.records[i].seq != r.seq {
			h.retries = append(h.retries, r)
		}
	}
	sort.Slice(h.retries, func(i, j int) bool { return h.retries[i].seq < h.retries[j].seq })
	// Remove resolved reverse requests, even when the old daemon replied
	// before it got a chance to acknowledge their delivery, and allow
	// remaining uncheckpointed records to coalesce while offline.
	kept := h.recv.records[:0]
	for _, r := range h.recv.records {
		if r.line == nil {
			continue
		}
		if r.reverse != "" {
			pending := h.agentReq[r.reverse]
			if pending == nil || pending.seq != r.seq {
				h.recv.bytes -= r.size()
				continue
			}
		}
		r.sent = false
		kept = append(kept, r)
	}
	clear(h.recv.records[len(kept):])
	h.recv.records = kept
	h.recv.compacted = 0
	h.fillRetries()
	c.replayHead = h.head
	c.replaying = true
	c.attached = true
	h.cond.Broadcast()
}

func (h *stdioHost) fillRetries() {
	limit := h.queueLimit()
	for len(h.retries) > 0 {
		r := h.retries[0]
		if h.used()+8+len(r.line) > limit {
			return
		}
		h.retries[0] = nil
		h.retries = h.retries[1:]
		if h.agentReq[rpcID(r.rawID)] != r {
			continue
		}
		h.head++
		r.seq = h.head
		h.recv.append(recvRecord{first: r.seq, seq: r.seq, line: r.line, reverse: rpcID(r.rawID)})
	}
}

func (h *stdioHost) indexAfter(seq uint64) int {
	return sort.Search(len(h.recv.records), func(i int) bool { return h.recv.records[i].seq > seq })
}

type stdioDelivery struct {
	typ          corewire.FrameType
	payload      []byte
	reverse      *agentRequest
	staleSeq     uint64
	queuedOrphan bool
}

func (h *stdioHost) next(c *stdioController) (stdioDelivery, error) {
	var d stdioDelivery
	for !h.closing && h.controller == c && !c.disconnected {
		if !c.attached {
			h.cond.Wait()
			continue
		}
		if c.checkpoint != nil {
			d.typ, d.payload = corewire.FrameACPCheckpointData, c.checkpoint
			c.checkpoint = nil
			return d, nil
		}
		h.fillRetries()
		i := h.indexAfter(c.cursor)
		if c.replaying && (i == len(h.recv.records) || h.recv.records[i].seq > c.replayHead) {
			c.replaying = false
			d.typ = corewire.FrameReplayDone
			d.payload, _ = json.Marshal(corewire.ReplayDonePayload{HeadSeq: c.replayHead})
			return d, nil
		}
		if !c.replaying && len(h.orphans) > 0 && (i == len(h.recv.records) || h.recv.records[i].seq > h.orphans[0].after) {
			d.typ, d.payload, d.queuedOrphan = corewire.FrameOrphanRPCResult, h.orphans[0].payload, true
			return d, nil
		}
		if i < len(h.recv.records) {
			r := &h.recv.records[i]
			c.cursor = r.seq
			if r.line == nil {
				continue
			}
			if r.reply != nil && r.reply.gen != c.gen {
				var env rpcEnvelope
				if err := json.Unmarshal(r.line, &env); err != nil {
					return d, err
				}
				d.typ, d.staleSeq = corewire.FrameOrphanRPCResult, r.seq
				p, err := encodeRPC(corewire.OrphanRPCResultPayload{Method: r.reply.method, Result: env.Result, Error: env.Error})
				d.payload = p
				return d, err
			}
			if r.reverse != "" {
				d.reverse = h.agentReq[r.reverse]
				if d.reverse == nil || d.reverse.seq != r.seq {
					continue
				}
			}
			r.sent = true
			d.typ = corewire.FrameRPCRecv
			d.payload = corewire.EncodeSeqDataPayload(r.seq, r.line)
			return d, nil
		}
		if h.exited && !c.exitSent && len(h.retries) == 0 {
			d.typ = corewire.FrameExited
			d.payload, _ = json.Marshal(corewire.ExitedPayload{ExitCode: h.exitCode, ExitedAt: h.exitedAt})
			c.exitSent = true
			return d, nil
		}
		h.cond.Wait()
	}
	return d, net.ErrClosed
}

func (h *stdioHost) writeController(c *stdioController) {
	for {
		h.mu.Lock()
		d, err := h.next(c)
		h.mu.Unlock()
		if err != nil || corewire.WriteFrame(c.conn, d.typ, 0, d.payload) != nil {
			return
		}
		h.mu.Lock()
		if d.reverse != nil {
			d.reverse.deliveredGen = c.gen
		}
		if d.queuedOrphan {
			h.orphanBytes -= len(h.orphans[0].payload)
			h.orphans[0] = queuedOrphan{}
			h.orphans = h.orphans[1:]
			h.cond.Broadcast()
		}
		if d.staleSeq != 0 {
			i := h.indexAfter(d.staleSeq - 1)
			if i < len(h.recv.records) && h.recv.records[i].seq == d.staleSeq {
				r := &h.recv.records[i]
				h.recv.bytes -= r.size()
				r.line = nil
				r.reply = nil
				h.cond.Broadcast()
			}
		}
		h.mu.Unlock()
	}
}

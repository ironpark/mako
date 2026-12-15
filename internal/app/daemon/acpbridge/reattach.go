package acpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// OpenReattachTranscript binds s and exec onto a reattaching Bridge and opens
// its daemon-owned JSONL transcript writer.
func (b *Bridge) OpenReattachTranscript(s *session.Session, exec *sessionstore.Exec) error {
	b.mu.Lock()
	b.exec = exec
	b.sess = s
	b.mu.Unlock()
	writer, err := acp.OpenWriter(b.transcriptPath, b.conversationID, b.acpSessionID.Load(), b.project, b.agentName, b.protoVersion)
	if err != nil {
		return err
	}
	b.publishTranscriptWriter(writer)
	return nil
}

// AbortReattach unwinds a failed reattach attempt without killing an attached
// remote or core-hosted agent process.
func (b *Bridge) AbortReattach() {
	b.EndCurrentExec(sessionstore.ErrExecEnded)
	if b.transport != nil {
		_ = b.Detach()
		return
	}
	b.Cancel()
	if w := b.logWriter.Swap(nil); w != nil {
		_ = w.Close()
	}
}

// StartLoops launches the bridge's background process watcher, periodic stdio
// checkpoint loop (when stdio-backed), and ACP v1 turn queue. Must be called
// once after Start or Reattach succeeds.
func (b *Bridge) StartLoops() {
	b.watchStarted.Store(true)
	go b.watchProcess()
	if b.stdio != nil {
		go b.runCheckpoints()
	}
	if b.protoVersion == "v1" {
		go b.runV1TurnQueue()
	}
}

// AttachExec attaches to a live --mode exec core client and listens for
// advertised endpoint output / process exit frames.
func (b *Bridge) AttachExec(ctx context.Context, client *core.Client) error {
	b.execCore = client
	return b.attachExec(ctx, client)
}

// RestoreStdio reattaches to a stdio mako-core client, loads and validates its
// negotiated checkpoint (and any spilled state), seeds replay deduplication,
// and reconnects the versioned ACP SDK handle without sending initialize or
// session/load.
func (b *Bridge) RestoreStdio(ctx context.Context, c *core.Client) error {
	h := c.Hello()
	if !h.HasCheckpoint {
		return errors.New("ACP core has no negotiated checkpoint")
	}
	sc, err := core.NewStdioClient(c)
	if err != nil {
		return err
	}
	b.stdio = sc
	if err = sc.Attach(h.CheckpointSeq, true); err != nil {
		_ = sc.Detach()
		return err
	}
	var event core.StdioEvent
	select {
	case <-ctx.Done():
		_ = sc.Detach()
		return ctx.Err()
	case event = <-sc.Events():
	}
	p := event.Checkpoint
	if event.Err != nil || p == nil || p.Seq != h.CheckpointSeq || (b.acpSessionID.Load() != "" && p.AgentSessID != b.acpSessionID.Load()) || (b.protoVersion != "" && p.ProtocolVer != b.protoVersion) {
		_ = sc.Detach()
		return fmt.Errorf("invalid ACP checkpoint at %d: %v", h.CheckpointSeq, event.Err)
	}
	var ref struct{ Spilled bool }
	if err = json.Unmarshal(p.OpenTurnState, &ref); err == nil && ref.Spilled {
		path, err := b.spillPath()
		if err != nil {
			_ = sc.Detach()
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			_ = sc.Detach()
			return err
		}
		var disk corewire.ACPCheckpointPayload
		if err = json.Unmarshal(raw, &disk); err != nil || disk.Seq < p.Seq || disk.Seq > h.HeadSeq || disk.AgentSessID != p.AgentSessID || disk.ProtocolVer != p.ProtocolVer {
			_ = sc.Detach()
			return errors.New("invalid ACP spill checkpoint")
		}
		p = &disk
	}
	if err = b.restoreACPCheckpoint(*p); err != nil {
		_ = sc.Detach()
		return err
	}
	if b.coreMeta.AgentSessionID == "" {
		b.coreMeta.AgentSessionID, b.coreMeta.ProtocolVersion = b.acpSessionID.Load(), b.protoVersion
		if err := b.publishACPMetadata(ctx); err != nil {
			_ = sc.Detach()
			return err
		}
	}
	var log struct {
		TranscriptOffset int64
		Status           string
		PromptActive     *bool
	}
	if err = json.Unmarshal(p.OpenTurnState, &log); err != nil {
		_ = sc.Detach()
		return err
	}
	f, err := os.Open(b.transcriptPath)
	if err != nil {
		_ = sc.Detach()
		return err
	}
	defer f.Close()
	if _, err = f.Seek(log.TranscriptOffset, io.SeekStart); err != nil {
		_ = sc.Detach()
		return err
	}
	dec := json.NewDecoder(f)
	var replayed []acp.Record
	for {
		var rec acp.Record
		err = dec.Decode(&rec)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = sc.Detach()
			return err
		}
		replayed = append(replayed, rec)
	}
	b.transcriptMu.Lock()
	b.replayRecords = append(b.replayRecords, replayed...)
	b.transcriptMu.Unlock()

	if log.Status == protocol.AgentWaiting {
		log.Status = protocol.AgentWorking
	}
	promptActive := log.PromptActive == nil || *log.PromptActive
	if b.protoVersion == "v1" && protocol.AtWork(log.Status) {
		if promptActive {
			b.restoredTurn = make(chan struct{})
		} else {
			// Checkpoint predated actual Prompt dispatch (or reply was already
			// consumed); avoid stranding the v1 turn queue in restoredTurn.
			log.Status = protocol.AgentIdle
		}
	}
	if log.Status != "" {
		if s := b.session(); s != nil {
			s.ReportStatus(log.Status, b.nextSeq())
		}
	}
	b.mu.RLock()
	curStep := b.curStep
	curText := b.curText.String()
	curThought := b.curThought.String()
	textIdx := b.textIdx
	thoughtIdx := b.thoughtIdx
	b.mu.RUnlock()
	if curStep != "" && (curText != "" || curThought != "") {
		b.hooks().TakeLive(bridgehost.LivePost{Session: b.sessionID, Step: curStep, Pieces: []bridgehost.LivePiece{
			{Kind: "text", Index: textIdx, Text: curText},
			{Kind: "thinking", Index: thoughtIdx, Text: bridgehost.LastNonEmptyLine(curThought)},
		}})
	}
	// Keep the reader behind the restored state until both versioned handles
	// are installed. No initialize or session/load goes to this child.
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	b.applied = p.Seq
	b.transport = b.stdioTransport(sc)
	if b.protoVersion == "v1" {
		conn := acp1.ConnectAgent(b.ctx, b.transport, b.newV1Client)
		b.agent.V1, b.agent.Connection = conn, conn
		b.v1Sess = conn.Session(acp1.SessionID(b.acpSessionID.Load()))
	} else {
		conn := acp2.ConnectAgent(b.ctx, b.transport, b.newV2Client)
		b.agent.V2, b.agent.Connection = conn, conn
	}
	retainACPInitRaw(b.agent, p.InitRaw)
	b.checkpointReady.Store(true)
	return nil
}

// RestoreEndpoint reconnects to a live ACP HTTP/WS/Unix endpoint after daemon
// restart, attempting connection-ID stream resumption before falling back to a
// fresh initialize + session/resume handshake.
func (b *Bridge) RestoreEndpoint(ctx context.Context, initRaw json.RawMessage) error {
	dial := func() (detachableTransport, error) {
		if b.execCore != nil {
			return dialACPEndpointWithClient(ctx, b.coreMeta, newACPLoopbackHTTPClient())
		}
		return dialACPEndpoint(ctx, b.coreMeta)
	}
	if b.protoVersion == "v2" && b.coreMeta.ConnectionID != "" && len(initRaw) > 0 {
		t, err := dial()
		if err != nil {
			return err
		}
		if httpTransport, ok := t.(*acpHTTPTransport); ok {
			// The SDK opens its SSE stream from the first initialize response.
			// Supply the saved response locally, then use the real session
			// resume RPC to verify the server still holds this connection.
			httpTransport.rt.base = newACPResumeHTTP(httpTransport.rt.base, initRaw, b.coreMeta.ConnectionID, b.acpSessionID.Load())
			if err := b.connectEndpoint(ctx, t); err == nil {
				return nil
			}
			_ = t.Detach()
			if b.agent != nil && b.agent.Connection != nil {
				_ = b.agent.Close()
			}
			b.agent = nil
			if ctx.Err() != nil {
				return ctx.Err()
			}
		} else {
			_ = t.Detach()
		}
	}

	t, err := dial()
	if err != nil {
		return err
	}
	return b.connectEndpoint(ctx, t)
}

func (b *Bridge) connectEndpoint(ctx context.Context, t detachableTransport) error {
	b.transport = t
	init := &acpInitializingTransport{detachableTransport: t}
	conn := router.NewClient()
	if b.protoVersion == "v1" {
		allowFS := b.launch.ACP != nil && b.launch.ACP.AllowFS
		allowTerm := b.launch.ACP != nil && b.launch.ACP.AllowTerminal
		conn.WithV1(b.newV1Client, b.buildV1InitRequest(allowFS, allowTerm))
	} else {
		conn.WithV2(b.newV2Client, b.buildV2InitRequest())
	}
	stop := context.AfterFunc(ctx, func() { _ = t.Detach() })
	defer stop()
	ra, err := conn.Connect(b.ctx, func(context.Context) (acpgo.Transport, error) { return init, nil })
	if err != nil {
		return err
	}
	b.agent = ra
	if err = init.retainInitializeResult(ra); err != nil {
		return err
	}
	if method := acpAuthMethod(b.launch.ACP); method != "" {
		if err = b.authenticate(ctx, method); err != nil {
			return err
		}
	}
	servers := b.resolveExternalServers(ctx, b.launch.ContextServers)
	if err = b.openOrResumeSession(ctx, servers, b.acpSessionID.Load(), true); err != nil {
		return err
	}
	if http, ok := t.(*acpHTTPTransport); ok {
		b.coreMeta.ConnectionID = http.ConnectionID()
	}
	return b.publishACPMetadata(ctx)
}

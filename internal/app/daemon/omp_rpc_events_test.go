package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func newTestOMPRPCBridge(t *testing.T, sessionID, convID, transcriptPath string) (*Daemon, *ompRPCBridge, *io.PipeWriter, *io.PipeReader) {
	t.Helper()
	dir := t.TempDir()
	project := t.TempDir()
	d := New(&config.Config{NodeID: "test-node"}, slog.New(slog.DiscardHandler))
	d.dir = dir
	d.ctx = t.Context()
	if err := d.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	if transcriptPath == "" {
		transcriptPath = filepath.Join(t.TempDir(), convID+".jsonl")
	}
	s, err := session.StartHeadless(session.Spec{
		ID:            sessionID,
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Project:       project,
		Caps:          ompRPCCaps,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.SetConversation(convID, transcriptPath)

	serverOutR, serverOutW := io.Pipe()
	serverInR, serverInW := io.Pipe()

	readyErr := make(chan error, 1)
	go func() {
		raw, err := json.Marshal(omprpc.ReadyEvent{})
		if err != nil {
			readyErr <- err
			return
		}
		_, err = serverOutW.Write(append(raw, '\n'))
		readyErr <- err
	}()
	client, err := omprpc.NewClient(t.Context(), serverOutR, serverInW)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-readyErr; err != nil {
		t.Fatal(err)
	}

	lifetime, cancel := context.WithCancel(t.Context())
	b := &ompRPCBridge{
		d:           d,
		session:     s,
		client:      client,
		sessionID:   convID,
		sessionFile: transcriptPath,
		ctx:         lifetime,
		cancel:      cancel,
		initialized: make(chan struct{}),
		readDone:    make(chan struct{}),
		workDone:    make(chan struct{}),
		refresh:     make(chan struct{}, 1),
		uiRequests:  make(map[string]context.CancelFunc),
	}
	b.commands = omprpc.Commands{Transport: b}
	close(b.initialized)
	close(b.workDone)

	info := s.Info()
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID: sessionID,
		Def: sessionstore.Definition{
			NodeID:   info.GetNodeId(),
			Agent:    info.GetAgent(),
			Protocol: info.GetAgentProtocol(),
			Headless: info.GetHeadless(),
		},
		Place: sessionstore.Place{Project: info.GetProject()},
		Conv: sessionstore.Conversation{
			ConversationID: convID,
			TranscriptPath: transcriptPath,
		},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, s)
	b.run = run

	d.auxMu.Lock()
	if d.ompRPCBridges == nil {
		d.ompRPCBridges = make(map[string]*ompRPCBridge)
	}
	d.ompRPCBridges[sessionID] = b
	d.auxMu.Unlock()
	d.sessions.add(s)

	t.Cleanup(func() {
		cancel()
		_ = serverOutW.Close()
		_ = serverInR.Close()
		_ = client.Close()
		b.uiWG.Wait()
		_ = s.Close()
	})
	return d, b, serverOutW, serverInR
}

func sendOMPFrame(t *testing.T, w io.Writer, frame any) {
	t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestOMPAgentEndsTurn(t *testing.T) {
	bPtr := func(v bool) *bool { return &v }
	for _, tc := range []struct {
		name       string
		yielded    *bool
		isTerminal *bool
		want       bool
	}{
		{name: "yielded nil, isTerminal nil", yielded: nil, isTerminal: nil, want: true},
		{name: "yielded nil, isTerminal false", yielded: nil, isTerminal: bPtr(false), want: false},
		{name: "yielded nil, isTerminal true", yielded: nil, isTerminal: bPtr(true), want: true},
		{name: "yielded false, isTerminal nil", yielded: bPtr(false), isTerminal: nil, want: false},
		{name: "yielded false, isTerminal false", yielded: bPtr(false), isTerminal: bPtr(false), want: false},
		{name: "yielded false, isTerminal true", yielded: bPtr(false), isTerminal: bPtr(true), want: true},
		{name: "yielded true, isTerminal nil", yielded: bPtr(true), isTerminal: nil, want: true},
		{name: "yielded true, isTerminal false", yielded: bPtr(true), isTerminal: bPtr(false), want: true},
		{name: "yielded true, isTerminal true", yielded: bPtr(true), isTerminal: bPtr(true), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := omprpc.AgentEndEvent{Yielded: tc.yielded, IsTerminal: tc.isTerminal}
			if got := ompAgentEndsTurn(ev); got != tc.want {
				t.Fatalf("ompAgentEndsTurn(%+v) = %t; want %t", ev, got, tc.want)
			}
		})
	}
}

func TestOMPReadFramesAgentEndTurnCompletion(t *testing.T) {
	_, b, serverOutW, _ := newTestOMPRPCBridge(t, "sess-turn", "conv-turn", "")
	go b.readFrames()
	t.Cleanup(func() {
		_ = serverOutW.Close()
		<-b.readDone
	})

	sendOMPFrame(t, serverOutW, omprpc.AgentStartEvent{})
	waitForWithin(t, 2*time.Second, "session enters working state", func() bool {
		return b.session.Info().GetStatus() == string(protocol.AgentWorking)
	})

	// Non-terminal, non-yielded agent_end must keep the turn running.
	sendOMPFrame(t, serverOutW, omprpc.AgentEndEvent{
		Messages:   []omprpc.AgentMessage{},
		Yielded:    new(false),
		IsTerminal: new(false),
	})
	// Follow with a synchronous-order notice so we know the previous frame was processed.
	sendOMPFrame(t, serverOutW, omprpc.SetTitleUiRequest{Title: "mid-turn"})
	waitForWithin(t, 2*time.Second, "post-agent_end frame processed", func() bool {
		return b.session.AutoTitle() == "mid-turn"
	})
	if got := b.session.Info().GetStatus(); got != string(protocol.AgentWorking) {
		t.Fatalf("status after non-terminal agent_end = %q; want %q", got, protocol.AgentWorking)
	}

	// yielded=false with isTerminal=true must end the turn.
	sendOMPFrame(t, serverOutW, omprpc.AgentEndEvent{
		Messages:   []omprpc.AgentMessage{},
		Yielded:    new(false),
		IsTerminal: new(true),
	})
	waitForWithin(t, 2*time.Second, "session transitions to done on terminal agent_end", func() bool {
		return b.session.Info().GetStatus() == string(protocol.AgentDone)
	})
}

func TestOMPRunDialogIgnoresDuplicateID(t *testing.T) {
	_, b, _, serverInR := newTestOMPRPCBridge(t, "sess-dup-dialog", "conv-dup-dialog", "")
	lines := make(chan string, 4)
	go func() {
		scanner := bufio.NewScanner(serverInR)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()

	const dialogID = "dup-1"
	b.runDialog(dialogID, nil, &protocol.Approval{Tool: "first-tool", Detail: "original"}, func(*protocol.AnswerApproval) omprpc.RpcInboundVariant {
		return omprpc.ConfirmUiResponse{ID: dialogID, Confirmed: true}
	})
	waitForWithin(t, 2*time.Second, "original dialog active", func() bool {
		return b.session.Info().GetApproval() != nil
	})
	originalApproval := b.session.Info().GetApproval()
	if originalApproval.GetTool() != "first-tool" {
		t.Fatalf("active approval tool = %q; want %q", originalApproval.GetTool(), "first-tool")
	}

	// Duplicate dialog with the same ID must be ignored without overwriting or
	// deleting the active entry, and without sending a cancel response.
	duplicateResponded := false
	b.runDialog(dialogID, nil, &protocol.Approval{Tool: "duplicate-tool", Detail: "second"}, func(*protocol.AnswerApproval) omprpc.RpcInboundVariant {
		duplicateResponded = true
		return omprpc.ConfirmUiResponse{ID: dialogID, Confirmed: false}
	})

	b.uiMu.Lock()
	_, stillRegistered := b.uiRequests[dialogID]
	b.uiMu.Unlock()
	if !stillRegistered {
		t.Fatal("duplicate dialog deleted active uiRequests entry")
	}
	if cur := b.session.Info().GetApproval(); cur == nil || cur.GetId() != originalApproval.GetId() || cur.GetTool() != "first-tool" {
		t.Fatalf("duplicate dialog altered active approval: got %v, want %v", cur, originalApproval)
	}
	select {
	case msg := <-lines:
		t.Fatalf("duplicate dialog unexpectedly wrote wire frame: %s", msg)
	default:
	}

	// Canceling via CancelUiRequest must still cancel the original dialog,
	// proving its cancel func was not overwritten by the duplicate.
	b.handleExtensionUI(omprpc.ExtensionUiRequest{Value: omprpc.CancelUiRequest{TargetID: dialogID}})

	select {
	case msg := <-lines:
		var got omprpc.CancelUiResponse
		if err := json.Unmarshal([]byte(msg), &got); err != nil {
			t.Fatalf("unmarshal cancel response %q: %v", msg, err)
		}
		if got.ID != dialogID {
			t.Fatalf("cancel response ID = %q; want %q", got.ID, dialogID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for original dialog cancel response")
	}

	b.uiWG.Wait()
	b.uiMu.Lock()
	_, existsAfterFinish := b.uiRequests[dialogID]
	b.uiMu.Unlock()
	if existsAfterFinish {
		t.Fatal("uiRequests entry leaked after original dialog finished")
	}
	if duplicateResponded {
		t.Fatal("duplicate dialog response callback should never run")
	}
}

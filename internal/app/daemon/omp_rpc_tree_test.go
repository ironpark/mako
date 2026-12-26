package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type fakeOMPRPCState struct {
	mu                  sync.Mutex
	sessionID           string
	sessionFile         string
	isSettled           bool
	isCompacting        bool
	hasPendingAsyncWork bool
	stateErr            string
	leafID              string
	treeErr             string
	getTreeCalls        int
}

func (f *fakeOMPRPCState) set(fn func(*fakeOMPRPCState)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func newFakeOMPRPCBridge(t *testing.T, d *Daemon, s *session.Session, st *fakeOMPRPCState) *ompRPCBridge {
	t.Helper()
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()

	go func() {
		defer serverOut.Close()
		_, _ = io.WriteString(serverOut, `{"type":"ready","protocolVersion":1}`+"\n")
		reader := bufio.NewReader(serverIn)
		for {
			line, err := reader.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 {
				var req struct {
					ID   string `json:"id"`
					Type string `json:"type"`
				}
				if json.Unmarshal(line, &req) == nil && req.ID != "" {
					var resp string
					st.mu.Lock()
					switch req.Type {
					case "get_state":
						if st.stateErr != "" {
							resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":false,"error":%q}`, req.ID, req.Type, st.stateErr)
						} else {
							data, _ := json.Marshal(map[string]any{
								"sessionId":           st.sessionID,
								"sessionFile":         st.sessionFile,
								"isSettled":           st.isSettled,
								"isCompacting":        st.isCompacting,
								"hasPendingAsyncWork": st.hasPendingAsyncWork,
							})
							resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":true,"data":%s}`, req.ID, req.Type, data)
						}
					case "get_tree":
						st.getTreeCalls++
						if st.treeErr != "" {
							resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":false,"error":%q}`, req.ID, req.Type, st.treeErr)
						} else {
							data, _ := json.Marshal(map[string]any{
								"tree":   []any{},
								"leafId": st.leafID,
							})
							resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":true,"data":%s}`, req.ID, req.Type, data)
						}
					default:
						resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":true,"data":{}}`, req.ID, req.Type)
					}
					st.mu.Unlock()
					_, _ = io.WriteString(serverOut, resp+"\n")
				}
			}
			if err != nil {
				break
			}
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := omprpc.NewClient(ctx, clientIn, clientOut)
	if err != nil {
		t.Fatalf("omprpc.NewClient: %v", err)
	}
	go func() {
		for range client.Frames() {
		}
	}()

	lifetime, cancelLife := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	workDone := make(chan struct{})
	close(readDone)
	close(workDone)

	st.mu.Lock()
	sid, sfile := st.sessionID, st.sessionFile
	st.mu.Unlock()

	b := &ompRPCBridge{
		d:           d,
		session:     s,
		client:      client,
		sessionID:   sid,
		sessionFile: sfile,
		ctx:         lifetime,
		cancel:      cancelLife,
		readDone:    readDone,
		workDone:    workDone,
	}
	b.commands = omprpc.Commands{Transport: b}
	t.Cleanup(func() {
		_ = b.Close()
		_ = serverIn.Close()
	})
	return b
}

func writeBranchingOMPTranscript(t *testing.T, dir, convID string) string {
	t.Helper()
	path := filepath.Join(dir, convID+".jsonl")
	lines := strings.Join([]string{
		fmt.Sprintf(`{"type":"session","id":%q}`, convID),
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"root branch question"}}`,
		`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"navigated branch answer"}]}}`,
		`{"type":"message","id":"c","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"disk active branch answer"}]}}`,
		`{"type":"message","id":"d","parentId":"b","activeLeafId":"c","message":{"role":"user","content":"off branch detour"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func registerFakeLiveOMPRPCSession(t *testing.T, d *Daemon, id, project, convID, transcriptPath string, st *fakeOMPRPCState) (*session.Session, *ompRPCBridge) {
	t.Helper()
	var bridge *ompRPCBridge
	s, err := session.StartHeadless(session.Spec{
		ID:            id,
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Project:       project,
		NodeID:        d.config().NodeID,
		OnClose: func() error {
			if bridge != nil {
				return bridge.Close()
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.SetConversation(convID, transcriptPath)
	s.SetStatus(protocol.AgentIdle)
	bridge = newFakeOMPRPCBridge(t, d, s, st)

	info := s.Info()
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID: id,
		Def: sessionstore.Definition{
			Request:  &protocol.OpenSession{Agent: "omp", Project: project},
			NodeID:   info.GetNodeId(),
			Agent:    info.GetAgent(),
			Protocol: info.GetAgentProtocol(),
			Headless: info.GetHeadless(),
		},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			ConversationID:        convID,
			TranscriptPath:        transcriptPath,
			OMPTranscriptExpected: true,
		},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, s)
	bridge.run = run

	d.sessions.add(s)
	d.auxMu.Lock()
	if d.ompRPCBridges == nil {
		d.ompRPCBridges = make(map[string]*ompRPCBridge)
	}
	d.ompRPCBridges[id] = bridge
	d.auxMu.Unlock()
	t.Cleanup(func() {
		d.removeOMPRPCBridge(id, bridge)
		_ = s.Close()
	})
	return s, bridge
}

func TestOMPRPCUnsettledReasonAndBridge(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     omprpc.SessionState
		wantEmpty bool
		wantSub   string
	}{
		{name: "settled", state: omprpc.SessionState{IsSettled: true}, wantEmpty: true},
		{name: "compacting", state: omprpc.SessionState{IsSettled: true, IsCompacting: true}, wantSub: "compacting"},
		{name: "pending async work", state: omprpc.SessionState{IsSettled: true, HasPendingAsyncWork: true}, wantSub: "background"},
		{name: "not settled", state: omprpc.SessionState{IsSettled: false}, wantSub: "unfinished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ompRPCUnsettledReason(tc.state)
			if tc.wantEmpty && got != "" {
				t.Fatalf("ompRPCUnsettledReason = %q, want empty", got)
			}
			if !tc.wantEmpty && !strings.Contains(got, tc.wantSub) {
				t.Fatalf("ompRPCUnsettledReason = %q, want substring %q", got, tc.wantSub)
			}
		})
	}

	// Nil bridge fails closed.
	var nilBridge *ompRPCBridge
	if _, err := nilBridge.unsettled(t.Context()); err == nil {
		t.Fatal("nil bridge unsettled succeeded; expected fail-closed error")
	}

	d := New(&config.Config{NodeID: "node-unsettled"}, nil)
	transcriptPath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-unsettled")
	st := &fakeOMPRPCState{
		sessionID:   "conv-unsettled",
		sessionFile: transcriptPath,
		isSettled:   true,
	}
	s, b := registerFakeLiveOMPRPCSession(t, d, "sess-unsettled", t.TempDir(), "conv-unsettled", transcriptPath, st)

	if why, err := b.unsettled(t.Context()); err != nil || why != "" {
		t.Fatalf("settled bridge = (%q, %v), want empty", why, err)
	}

	st.set(func(f *fakeOMPRPCState) { f.isCompacting = true })
	if why, err := b.unsettled(t.Context()); err != nil || !strings.Contains(why, "compacting") {
		t.Fatalf("compacting bridge = (%q, %v), want compacting reason", why, err)
	}

	st.set(func(f *fakeOMPRPCState) { f.isCompacting = false; f.hasPendingAsyncWork = true })
	if why, err := b.unsettled(t.Context()); err != nil || !strings.Contains(why, "background") {
		t.Fatalf("pending async bridge = (%q, %v), want background reason", why, err)
	}

	// Verify ompTreeForkSource reuses unsettled reason checks.
	if _, _, err := b.ompTreeForkSource(t.Context()); err == nil || !strings.Contains(err.Error(), "wait for OMP") {
		t.Fatalf("ompTreeForkSource with pending async work = %v, want wait error", err)
	}
	st.set(func(f *fakeOMPRPCState) { f.hasPendingAsyncWork = false; f.isSettled = true; f.leafID = "b" })
	tree, _, err := b.ompTreeForkSource(t.Context())
	if err != nil || tree.Leaf != "b" {
		t.Fatalf("ompTreeForkSource settled = (%+v, %v), want leaf b", tree, err)
	}

	// get_state RPC error fails closed.
	st.set(func(f *fakeOMPRPCState) { f.stateErr = "rpc boom" })
	if _, err := b.unsettled(t.Context()); err == nil || !strings.Contains(err.Error(), "rpc boom") {
		t.Fatalf("get_state error = %v, want rpc boom", err)
	}

	// Conversation mismatch fails closed.
	st.set(func(f *fakeOMPRPCState) { f.stateErr = ""; f.sessionID = "other-conv" })
	if _, err := b.unsettled(t.Context()); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("mismatched sessionID = %v, want changed error", err)
	}

	// Closing bridge fails closed.
	b.closing.Store(true)
	if _, err := b.unsettled(t.Context()); err == nil {
		t.Fatal("closing bridge unsettled succeeded; expected fail-closed error")
	}
	_ = s
}

func TestSleepSessionBlocksUnsettledOMPRPC(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := New(&config.Config{NodeID: "node-sleep"}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	transcriptPath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-sleep")
	st := &fakeOMPRPCState{
		sessionID:    "conv-sleep",
		sessionFile:  transcriptPath,
		isSettled:    true,
		isCompacting: true,
	}
	s, b := registerFakeLiveOMPRPCSession(t, d, "sess-sleep", project, "conv-sleep", transcriptPath, st)

	// 1. Compacting blocks sleep.
	if _, err := d.sleepSession(s.ID()); err == nil || !strings.Contains(err.Error(), "compacting") {
		t.Fatalf("sleepSession while compacting = %v, want compacting error", err)
	}
	if _, live := d.sessions.get(s.ID()); !live {
		t.Fatal("compacting session was stopped during sleepSession")
	}

	// 2. Pending async work blocks sleep.
	st.set(func(f *fakeOMPRPCState) { f.isCompacting = false; f.hasPendingAsyncWork = true })
	if _, err := d.sleepSession(s.ID()); err == nil || !strings.Contains(err.Error(), "background") {
		t.Fatalf("sleepSession with pending async work = %v, want background error", err)
	}

	// 3. Unsettled blocks sleep.
	st.set(func(f *fakeOMPRPCState) { f.hasPendingAsyncWork = false; f.isSettled = false })
	if _, err := d.sleepSession(s.ID()); err == nil || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("sleepSession while unsettled = %v, want unfinished error", err)
	}

	// 4. get_state failure fails closed.
	st.set(func(f *fakeOMPRPCState) { f.isSettled = true; f.stateErr = "timeout" })
	if _, err := d.sleepSession(s.ID()); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("sleepSession on get_state error = %v, want timeout error", err)
	}

	// 5. Missing bridge fails closed.
	d.removeOMPRPCBridge(s.ID(), b)
	if _, err := d.sleepSession(s.ID()); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("sleepSession with missing bridge = %v, want unavailable error", err)
	}

	// 6. Settled bridge allows sleep.
	d.auxMu.Lock()
	d.ompRPCBridges[s.ID()] = b
	d.auxMu.Unlock()
	st.set(func(f *fakeOMPRPCState) { f.stateErr = ""; f.isSettled = true })
	info, err := d.sleepSession(s.ID())
	if err != nil {
		t.Fatalf("sleepSession when settled: %v", err)
	}
	if info.GetState() != protocol.StateStopped {
		t.Fatalf("slept state = %q, want %q", info.GetState(), protocol.StateStopped)
	}
}

func TestHandoffOMPRPCActiveBranchAndUnsettled(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	claudeCmd, claudeRoot := fakeAgent(t, "claude")
	cfg := &config.Config{
		NodeID: "node-omp-handoff",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Command: []string{claudeCmd},
				Env: map[string]string{
					"MAKO_FAKE_AGENT":   "claude",
					"MAKO_FAKE_ROOT":    claudeRoot,
					"CLAUDE_CONFIG_DIR": claudeRoot,
				},
			},
		},
	}
	d := New(cfg, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	project := t.TempDir()
	transcriptPath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-omp-ho")
	st := &fakeOMPRPCState{
		sessionID:           "conv-omp-ho",
		sessionFile:         transcriptPath,
		isSettled:           true,
		hasPendingAsyncWork: true,
		leafID:              "b",
	}
	s, b := registerFakeLiveOMPRPCSession(t, d, "sess-omp-ho", project, "conv-omp-ho", transcriptPath, st)

	// 1. Unsettled OMP RPC session fails closed before stopping.
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude"}); !protocol.HasCode(err, protocol.CodeBusy) || !strings.Contains(err.Error(), "background") {
		t.Fatalf("switchSessionAgent with pending async work = %v, want a busy error for background work", err)
	}
	if _, live := d.sessions.get(s.ID()); !live {
		t.Fatal("unsettled OMP RPC session was stopped during switchSessionAgent")
	}

	// 2. Missing bridge fails closed.
	d.removeOMPRPCBridge(s.ID(), b)
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude"}); err == nil || protocol.HasCode(err, protocol.CodeBusy) || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("switchSessionAgent with missing bridge = %v, want unavailable error, not busy", err)
	}
	d.auxMu.Lock()
	d.ompRPCBridges[s.ID()] = b
	d.auxMu.Unlock()

	// 3. Settled OMP RPC session queries get_tree (leaf "b"), switches, and archives OMPLeaf="b".
	st.set(func(f *fakeOMPRPCState) { f.hasPendingAsyncWork = false; f.isSettled = true; f.leafID = "b" })
	res, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude"})
	if err != nil {
		t.Fatalf("switchSessionAgent settled: %v", err)
	}
	if res.GetHandoff().GetTotalTurns() != 1 {
		t.Fatalf("handoff TotalTurns = %d, want 1 (active branch only)", res.GetHandoff().GetTotalTurns())
	}
	saved, ok := d.savedRecord(s.ID())
	if !ok || len(saved.Conv.Segments) != 1 {
		t.Fatalf("saved segments = %+v, want 1", saved)
	}
	seg := saved.Conv.Segments[0]
	if seg.AgentProtocol != agentspec.ProtocolOMPRPC || seg.OMPLeaf != "b" || !seg.OMPLeafKnown {
		t.Fatalf("archived OMP segment = %+v, want protocol=omp-rpc leaf=b known=true", seg)
	}

	// 4. readSegmentMessages reads ONLY branch "b" (not disk active "c" or off-branch "d").
	msgs, _ := d.readSegmentMessages(t.Context(), project, seg, saved.Def.Sandbox)
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.GetText())
	}
	want := []string{"root branch question", "navigated branch answer"}
	if !slices.Equal(texts, want) {
		t.Fatalf("readSegmentMessages = %q, want %q", texts, want)
	}
}

func TestPromoteOMPRPCActiveBranchAndUnsettled(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("MAKO_HOME", t.TempDir())
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "README.md"},
		{"commit", "-q", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	d := New(&config.Config{NodeID: "node-omp-promote"}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	transcriptPath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-omp-prom")
	st := &fakeOMPRPCState{
		sessionID:    "conv-omp-prom",
		sessionFile:  transcriptPath,
		isSettled:    true,
		isCompacting: true,
		leafID:       "b",
	}
	s, b := registerFakeLiveOMPRPCSession(t, d, "sess-omp-prom", repo, "conv-omp-prom", transcriptPath, st)

	// 1. Compacting OMP RPC session blocks promotion before touching git.
	if _, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: s.ID(), Branch: "wt-compacting"}); err == nil || !strings.Contains(err.Error(), "compacting") {
		t.Fatalf("promoteSessionToWorktree while compacting = %v, want compacting error", err)
	}

	// 2. Missing bridge fails closed.
	d.removeOMPRPCBridge(s.ID(), b)
	if _, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: s.ID(), Branch: "wt-nobridge"}); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("promoteSessionToWorktree with missing bridge = %v, want unavailable error", err)
	}

	// 3. Stopped OMP RPC session promotes with active-branch-only handoff (disk active leaf "c").
	d.sessions.remove(s.ID())
	if run, ok := d.storeSessions().Run(s.ID()); ok {
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.EndRun(s.ID(), run, nil, sessionstore.EndRunOpts{})
		}); err != nil {
			t.Fatal(err)
		}
	}

	res, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: s.ID(), Branch: "wt-omp-branch"})
	if err != nil {
		t.Fatalf("promoteSessionToWorktree stopped OMP RPC: %v", err)
	}
	if res.GetMode() != protocol.PromoteModeStopped {
		t.Fatalf("promote mode = %q, want %q", res.GetMode(), protocol.PromoteModeStopped)
	}
	saved, ok := d.savedRecord(s.ID())
	if !ok || len(saved.Conv.Segments) != 1 {
		t.Fatalf("promoted segments = %+v, want 1", saved)
	}
	if saved.Conv.Segments[0].AgentProtocol != agentspec.ProtocolOMPRPC {
		t.Fatalf("segment AgentProtocol = %q, want %q", saved.Conv.Segments[0].AgentProtocol, agentspec.ProtocolOMPRPC)
	}
	if !strings.Contains(saved.Outbox.PendingHandoff, "disk active branch answer") {
		t.Fatalf("PendingHandoff missing active branch reply: %s", saved.Outbox.PendingHandoff)
	}
	if strings.Contains(saved.Outbox.PendingHandoff, "navigated branch answer") || strings.Contains(saved.Outbox.PendingHandoff, "off branch detour") {
		t.Fatalf("PendingHandoff leaked off-branch messages: %s", saved.Outbox.PendingHandoff)
	}
}

func TestReadAgentOMPRPCActiveBranchOnly(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := New(&config.Config{NodeID: "node-omp-read"}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	project := t.TempDir()
	caller, err := session.StartHeadless(session.Spec{
		ID:      "caller-sess",
		Agent:   "claude",
		Project: project,
		NodeID:  d.config().NodeID,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.sessions.add(caller)
	callerInfo := caller.Info()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    caller.ID(),
		Def:   sessionstore.Definition{NodeID: callerInfo.GetNodeId(), Agent: callerInfo.GetAgent(), Headless: callerInfo.GetHeadless()},
		Place: sessionstore.Place{Project: callerInfo.GetProject()},
	})
	unreg := d.projectAgents.registerPeer(t.Context(), caller.ID(), "", "", "test-token")
	t.Cleanup(unreg)
	peer := d.projectAgents.activate(caller)

	transcriptPath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-omp-read")
	st := &fakeOMPRPCState{
		sessionID:   "conv-omp-read",
		sessionFile: transcriptPath,
		isSettled:   true,
		leafID:      "b",
	}
	target, _ := registerFakeLiveOMPRPCSession(t, d, "target-omp", project, "conv-omp-read", transcriptPath, st)

	// 1. Live OMP RPC session navigated to leaf "b": read_agent sees only branch "b".
	got, err := d.readProjectAgent(t.Context(), peer, readAgentArgs{SessionID: target.ID()})
	if err != nil {
		t.Fatalf("readProjectAgent live leaf b: %v", err)
	}
	if len(got.Turns) != 1 || got.Turns[0].Message != "root branch question" ||
		len(got.Turns[0].Parts) != 1 || got.Turns[0].Parts[0].Text != "navigated branch answer" {
		t.Fatalf("live leaf b turns = %+v", got.Turns)
	}

	// 2. Live OMP RPC session navigated to empty root (""): read_agent returns 0 turns (not disk leaf).
	st.set(func(f *fakeOMPRPCState) { f.leafID = "" })
	got, err = d.readProjectAgent(t.Context(), peer, readAgentArgs{SessionID: target.ID()})
	if err != nil {
		t.Fatalf("readProjectAgent live empty root: %v", err)
	}
	if len(got.Turns) != 0 || got.ChatUnavailable != "" {
		t.Fatalf("live empty root = turns:%+v unavailable:%q, want empty", got.Turns, got.ChatUnavailable)
	}

	// 3. Stopped OMP RPC session reads disk active branch ("c") only.
	stoppedPath := writeBranchingOMPTranscript(t, t.TempDir(), "conv-omp-stopped")
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "stopped-omp",
		Def:   sessionstore.Definition{NodeID: d.config().NodeID, Agent: "omp", Protocol: agentspec.ProtocolOMPRPC, Headless: true},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: "conv-omp-stopped", TranscriptPath: stoppedPath},
	})
	got, err = d.readProjectAgent(t.Context(), peer, readAgentArgs{SessionID: "stopped-omp"})
	if err != nil {
		t.Fatalf("readProjectAgent stopped OMP RPC: %v", err)
	}
	if len(got.Turns) != 1 || got.Turns[0].Message != "root branch question" ||
		len(got.Turns[0].Parts) != 1 || got.Turns[0].Parts[0].Text != "disk active branch answer" {
		t.Fatalf("stopped OMP RPC turns = %+v", got.Turns)
	}

	// 4. Archived OMP RPC segment with OMPLeaf="b" returns only branch "b" when inspected by turn range.
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "archived-omp",
		Def:   sessionstore.Definition{NodeID: d.config().NodeID, Agent: "claude"},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			Segments: []sessionstore.TranscriptSegment{{
				Agent:          "omp",
				AgentProtocol:  agentspec.ProtocolOMPRPC,
				Project:        project,
				ConversationID: "conv-omp-stopped",
				TranscriptPath: stoppedPath,
				OMPLeaf:        "b",
				OMPLeafKnown:   true,
				SandboxKnown:   true,
			}},
		},
	})
	one := 1
	got, err = d.readProjectAgent(t.Context(), peer, readAgentArgs{SessionID: "archived-omp", FromTurn: &one, ToTurn: &one})
	if err != nil {
		t.Fatalf("readProjectAgent archived OMP segment: %v", err)
	}
	if len(got.Turns) != 1 || len(got.Turns[0].Parts) != 1 || got.Turns[0].Parts[0].Text != "navigated branch answer" {
		t.Fatalf("archived OMP segment turns = %+v, want navigated branch answer", got.Turns)
	}
}

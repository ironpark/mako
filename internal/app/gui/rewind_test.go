package gui

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func userMsgs(texts ...string) []*protocol.ChatMessage {
	var out []*protocol.ChatMessage
	for _, t := range texts {
		out = append(out, &protocol.ChatMessage{Role: "user", Text: t}, &protocol.ChatMessage{Role: "assistant", Text: "ok"})
	}
	return out
}

func turnCP(key, prompt string) gitops.CheckpointEntry {
	return gitops.CheckpointEntry{Key: key, Kind: gitops.CheckpointTurn, Commit: key + "c", Prompt: gitops.PromptKey(prompt)}
}

// A message's checkpoint is the one its words were captured with, counted
// back past the later messages with the same words; never another turn's.
func TestTurnCheckpointIsTheMessagesOwn(t *testing.T) {
	msgs := userMsgs("fix it", "test it", "fix it", "ship it")
	// Newest first; "test it" was never captured, and a restore sits
	// among them.
	list := []gitops.CheckpointEntry{
		turnCP("k4", "ship it"),
		{Key: "r1", Kind: gitops.CheckpointPreRestore, Commit: "r1c"},
		turnCP("k3", "fix it"),
		turnCP("k1", "fix it"),
	}
	for i, want := range []string{"k1", "", "k3", "k4"} {
		tp, ok := userTurnPrompt(msgs, nil, i)
		if !ok {
			t.Fatalf("turn %d not found", i)
		}
		if got := turnCheckpoint(list, tp); got != want {
			t.Fatalf("turn %d (%q): checkpoint %q, want %q", i, msgs[2*i].GetText(), got, want)
		}
	}
	// A message sent and not logged yet is later than every logged one.
	tp, _ := userTurnPrompt(msgs, []string{"ship it"}, 3)
	list = append([]gitops.CheckpointEntry{turnCP("k5", "ship it")}, list...)
	if got := turnCheckpoint(list, tp); got != "k4" {
		t.Fatalf("with a message pending: %q", got)
	}
	if _, ok := userTurnPrompt(msgs, nil, 4); ok {
		t.Fatal("a turn past the messages")
	}
}

func rewindModel(t *testing.T) (*model, *protocol.SessionInfo) {
	t.Helper()
	m := newModel(config.Default(), "")
	info := &protocol.SessionInfo{Id: "s1", Agent: "claude", ConversationId: "c1", NodeId: "self", Project: "/repo", Branch: "main"}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{info})
	signal.Set(m.chatState("s1").result, chatResult{Chat: &protocol.Chat{Messages: userMsgs("one", "two")}, Loaded: true})
	return m, info
}

func listing(t *testing.T, list ...gitops.CheckpointEntry) *protocol.GitResult {
	t.Helper()
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.GitResult{Output: string(raw)}
}

// A listing for an earlier opening of the dialog does not land in a later
// one, and one that fails says why.
func TestRewindDialogTakesItsOwnListing(t *testing.T) {
	m, info := rewindModel(t)
	st := m.overlays.Rewind
	msgs := signal.Peek(m.chatState("s1").result).Chat.GetMessages()

	m.openRewindDialog("s1", info, msgs[0], 0, true)
	first := st.gen
	m.openRewindDialog("s1", info, msgs[2], 1, true)
	m.rewindListed(first, listing(t, turnCP("k1", "one")), nil)
	if !signal.Peek(st.Loading) || len(signal.Peek(st.Checkpoints)) != 0 {
		t.Fatal("an earlier opening's listing landed")
	}
	m.rewindListed(st.gen, listing(t, turnCP("k2", "two"), turnCP("k1", "one")), nil)
	if got := signal.Peek(st.Selected); got != "k2" || signal.Peek(st.Own) != "k2" || signal.Peek(st.Loading) {
		t.Fatalf("selected %q own %q", got, signal.Peek(st.Own))
	}

	m.openRewindDialog("s1", info, msgs[0], 0, true)
	m.closeRewindDialog()
	m.rewindListed(st.gen-1, listing(t, turnCP("k1", "one")), nil)
	if len(signal.Peek(st.Checkpoints)) != 0 {
		t.Fatal("a closed dialog's listing landed")
	}

	m.openRewindDialog("s1", info, msgs[0], 0, true)
	m.rewindListed(st.gen, nil, errors.New("disk on fire"))
	if signal.Peek(st.Err) == "" || signal.Peek(st.Loading) {
		t.Fatalf("a failed listing: err %q", signal.Peek(st.Err))
	}
}

// On an SSH host without makod, the code is not rewound, and the dialog
// says why; a session that cannot rewind its conversation there has no
// rewind at all.
func TestRewindOfCodeNeedsMakodOverSSH(t *testing.T) {
	m, info := rewindModel(t)
	if code, why := m.codeRewind(info); !code || why != "" {
		t.Fatalf("local code rewind: %v %q", code, why)
	}
	ssh := &protocol.SessionInfo{Id: "s2", Agent: "opencode", NodeId: "ssh:box", Project: "/srv/repo", Branch: "main"}
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "ssh:box", Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDirect}}})
	code, why := m.codeRewind(ssh)
	if code || why == "" {
		t.Fatalf("direct SSH code rewind: %v %q", code, why)
	}
	msg := &protocol.ChatMessage{Role: "user", Text: "x"}
	if canRewindTurnAt(signal.Peek(m.sessions.Conn), signal.Peek(m.sessions.Nodes), ssh, msg, 0, true, code) {
		t.Fatal("rewind offered with nothing to rewind")
	}
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "ssh:box", Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon}}})
	if code, _ := m.codeRewind(ssh); !code {
		t.Fatal("makod over SSH rewinds code")
	}
	m.openRewindDialog("s2", ssh, msg, 0, false)
	if !m.overlays.Rewind.Code || !signal.Peek(m.overlays.Rewind.Loading) {
		t.Fatal("the dialog does not list a makod host's checkpoints")
	}
}

// The conversation is rewound only as far as the loaded chat knows it: a
// Codex message of a partial history counts its turn from where the
// loading starts, so only its code is offered.
func TestRewindPassesTheHistoryItKnows(t *testing.T) {
	m, _ := rewindModel(t)
	codex := &protocol.SessionInfo{Id: "s1", Agent: "codex", ConversationId: "th", NodeId: "self", Project: "/repo", Branch: "main"}
	msg := &protocol.ChatMessage{Role: "user", Text: "two"}
	m.askRewindSession("s1", codex, msg, turnRewind{UserTurnIndex: 1, FullHistory: false})
	if m.overlays.Rewind.CanConv {
		t.Fatal("a partial Codex history rewinds its conversation")
	}
	m.askRewindSession("s1", codex, msg, turnRewind{UserTurnIndex: 1, FullHistory: true})
	if !m.overlays.Rewind.CanConv {
		t.Fatal("a whole Codex history does not rewind its conversation")
	}
}

func TestCodeRewindRequiresNewerPeerRevision(t *testing.T) {
	m, _ := rewindModel(t)
	remote := &protocol.SessionInfo{Id: "s2", Agent: "claude", NodeId: "peer-old", Project: "/srv/repo", Branch: "main"}
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "peer-old", Revision: protocol.RevisionCodeCheckpoints - 1}})
	if code, why := m.codeRewind(remote); code || why == "" {
		t.Fatalf("old peer codeRewind = %v, %q; want gated with upgrade note", code, why)
	}
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "peer-old", Revision: protocol.RevisionCodeCheckpoints}})
	if code, why := m.codeRewind(remote); !code || why != "" {
		t.Fatalf("updated peer codeRewind = %v, %q; want allowed", code, why)
	}
}

func TestRewindCapabilitiesParityAndTipFork(t *testing.T) {
	conn77 := connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionProviderParity}}
	nodes := []*protocol.Node{
		{Id: "self", Revision: protocol.RevisionProviderParity},
		{Id: "peer-old", Revision: protocol.RevisionProviderParity - 1},
	}
	msgWithID := &protocol.ChatMessage{Role: "user", Id: "m1", Text: "first"}
	msgNoID := &protocol.ChatMessage{Role: "user", Text: "first"}

	// Rev 77 ACP session with CapRewindFresh|CapForkTip: only turn 0 with fullHistory is rewindable.
	acpInfo := &protocol.SessionInfo{
		Id: "s-acp", NodeId: "self", Agent: "omp", Headless: true, State: protocol.StateRunning,
		ConversationId: "conv-1", Caps: protocol.CapChat | protocol.CapACP | protocol.CapRewindFresh | protocol.CapForkTip,
	}
	if !canRewindConversationAt(conn77, nodes, acpInfo, msgNoID, 0, true) {
		t.Fatal("ACP turn 0 with fullHistory should be rewindable via CapRewindFresh")
	}
	if canRewindConversationAt(conn77, nodes, acpInfo, msgNoID, 1, true) {
		t.Fatal("ACP turn 1 must not be rewindable via CapRewindFresh")
	}
	if canRewindConversationAt(conn77, nodes, acpInfo, msgNoID, 0, false) {
		t.Fatal("ACP turn 0 without fullHistory must not be rewindable")
	}
	if !canForkConversationTipAt(conn77, nodes, acpInfo) {
		t.Fatal("running ACP session with CapForkTip should allow session-level Fork conversation")
	}
	acpStopped := &protocol.SessionInfo{
		Id: "s-acp", NodeId: "self", Agent: "omp", Headless: true, State: protocol.StateStopped,
		ConversationId: "conv-1", Caps: protocol.CapChat | protocol.CapACP | protocol.CapRewindFresh | protocol.CapForkTip,
	}
	if canForkConversationTipAt(conn77, nodes, acpStopped) {
		t.Fatal("stopped session must not allow Fork conversation")
	}

	// Rev 77 PTY agy (no rewind caps) -> conversation rewind is false, code-only still allowed.
	agyInfo := &protocol.SessionInfo{
		Id: "s-agy", NodeId: "self", Agent: "agy", State: protocol.StateRunning,
		ConversationId: "conv-agy", Caps: protocol.CapChat,
	}
	if canRewindConversationAt(conn77, nodes, agyInfo, msgWithID, 0, true) {
		t.Fatal("agy without dynamic rewind caps must not offer conversation rewind")
	}
	if !canRewindTurnAt(conn77, nodes, agyInfo, msgWithID, 0, true, true) {
		t.Fatal("agy with code checkpoints should still allow code-only rewind")
	}

	// Rev 77 Claude with CapRewind|CapRewindByMessageID|CapRewindFresh.
	claude77 := &protocol.SessionInfo{
		Id: "s-c", NodeId: "self", Agent: "claude", ConversationId: "conv-c",
		Caps: protocol.CapChat | protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh,
	}
	if !canRewindConversationAt(conn77, nodes, claude77, msgWithID, 2, false) {
		t.Fatal("CapRewindByMessageID should allow partial history when msg.Id is set")
	}
	if canRewindConversationAt(conn77, nodes, claude77, msgNoID, 2, false) {
		t.Fatal("partial history without msg.Id must not be rewindable")
	}

	// Rev < 77 peer falls back to driver capability interfaces (zero dynamic caps on wire).
	codexOld := &protocol.SessionInfo{Id: "s-old", NodeId: "peer-old", Agent: "codex", ConversationId: "th-1", Caps: protocol.CapChat}
	if !canRewindConversationAt(conn77, nodes, codexOld, msgNoID, 1, true) {
		t.Fatal("rev < 77 codex with fullHistory should remain rewindable via legacy fallback")
	}
	if canRewindConversationAt(conn77, nodes, codexOld, msgNoID, 1, false) {
		t.Fatal("rev < 77 codex without fullHistory must not be rewindable")
	}
}

func TestCombinedRewindConversationFailsBeforeCodeRestore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake daemon test runs on unix")
	}
	// Verify that on combined "Rewind conversation & code", startCombinedRewind
	// reserves Restoring, runs RewindSession first, releases Restoring on failure
	// without calling GitOpRestoreCheckpoint, and runs GitOpRestoreCheckpoint when
	// RewindSession succeeds. Also verify partial-history sends UserTurnIndex = -1.
	tmpDir, err := os.MkdirTemp("", "mk-rw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	sock := filepath.Join(tmpDir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		mu         sync.Mutex
		calls      []string
		rewindReqs []*protocol.RewindSession
		failRewind = true
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s := transport.NewStream(c)
				for {
					env, err := s.Recv()
					if err != nil {
						return
					}
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "self", Revision: protocol.RevisionProviderParity},
						})
					case protocol.TypeRewindSession:
						req, _ := protocol.Body[*protocol.RewindSession](env)
						mu.Lock()
						calls = append(calls, "rewind")
						rewindReqs = append(rewindReqs, proto.CloneOf(req))
						shouldFail := failRewind
						mu.Unlock()
						if shouldFail {
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{
								Code:    protocol.CodeNotTaken,
								Message: "conversation changed",
							})
						} else {
							_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
								Id: "s-forked", NodeId: "self", Agent: "claude", ConversationId: "conv-2",
							})
						}
					case protocol.TypeGitRun:
						mu.Lock()
						calls = append(calls, "git_run")
						mu.Unlock()
						_ = s.Send(protocol.TypeGitResult, env.GetId(), &protocol.GitResult{Output: `{"commit":"abc1234"}`})
					default:
						_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected"})
					}
				}
			}(c)
		}
	}()

	m, _ := rewindModel(t)
	signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionProviderParity}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "self", Revision: protocol.RevisionProviderParity}})
	m.link = newDaemonLink(sock, "")
	m.link.setLinked(true)
	m.toaster = newToaster()

	info := &protocol.SessionInfo{
		Id: "s1", NodeId: "self", Agent: "claude", ConversationId: "conv-1", Project: "/repo", Branch: "main",
		Caps: protocol.CapChat | protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh,
	}
	cp := gitops.CheckpointEntry{Key: "cp1", Kind: gitops.CheckpointTurn, Commit: "deadbeef"}

	// Posted callbacks run one at a time on the test goroutine, as they do on
	// the window's. A successful rewind also opens the forked session, whose
	// own requests post callbacks in any order with the code restore's.
	posts := make(chan func(), 16)
	m.post = func(fn func()) { posts <- fn }
	runPost := func(what string) {
		t.Helper()
		select {
		case fn := <-posts:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}

	// 1. RewindSession fails -> Restoring reserved then released, GitRun NEVER called.
	m.startCombinedRewind("s1", info, "m1", -1, "retry me", cp)
	if !signal.Peek(m.overlays.Rewind.Restoring) {
		t.Fatal("startCombinedRewind did not reserve Restoring immediately")
	}
	runPost("failed combined rewind callback")
	if signal.Peek(m.overlays.Rewind.Restoring) {
		t.Fatal("Restoring was not released after RewindSession failed")
	}

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	gotReqs := append([]*protocol.RewindSession(nil), rewindReqs...)
	failRewind = false
	mu.Unlock()
	if len(gotCalls) != 1 || gotCalls[0] != "rewind" {
		t.Fatalf("RPC call sequence = %v, want [rewind] only (no git_run restore when rewind fails)", gotCalls)
	}
	if len(gotReqs) != 1 || gotReqs[0].GetUserTurnIndex() != -1 || gotReqs[0].GetMessageId() != "m1" || gotReqs[0].GetExpectedConversationId() != "conv-1" {
		t.Fatalf("unexpected RewindSession request: %+v", gotReqs[0])
	}

	// 2. RewindSession succeeds -> GitRun restore executes next and releases Restoring.
	m.startCombinedRewind("s1", info, "m1", 1, "retry me", cp)
	for signal.Peek(m.overlays.Rewind.Restoring) {
		runPost("combined rewind to release Restoring")
	}
	mu.Lock()
	gotCalls = append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 3 || gotCalls[1] != "rewind" || gotCalls[2] != "git_run" {
		t.Fatalf("RPC call sequence after success = %v, want [rewind rewind git_run]", gotCalls)
	}
}

func TestPartialHistoryRewindTurnIndexGatedByParityRevision(t *testing.T) {
	// Unit-level matrix for rewindConversationTurnIndex.
	if got := rewindConversationTurnIndex(2, false, "m1", true); got != -1 {
		t.Fatalf("rev >= 77 partial history with messageID = %d, want -1", got)
	}
	if got := rewindConversationTurnIndex(2, false, "m1", false); got != 2 {
		t.Fatalf("rev < 77 partial history with messageID = %d, want 2", got)
	}
	if got := rewindConversationTurnIndex(2, true, "m1", true); got != 2 {
		t.Fatalf("full history with messageID = %d, want 2", got)
	}
	if got := rewindConversationTurnIndex(2, false, "", true); got != 2 {
		t.Fatalf("partial history without messageID = %d, want 2", got)
	}

	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake daemon test runs on unix")
	}
	tmpDir, err := os.MkdirTemp("", "mk-rw-rev-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	sock := filepath.Join(tmpDir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reqCh := make(chan *protocol.RewindSession, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s := transport.NewStream(c)
				for {
					env, err := s.Recv()
					if err != nil {
						return
					}
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "self", Revision: protocol.RevisionProviderParity},
						})
					case protocol.TypeRewindSession:
						req, _ := protocol.Body[*protocol.RewindSession](env)
						reqCh <- proto.CloneOf(req)
						_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
							Id: "s-forked", NodeId: req.GetNodeId(), Agent: "claude", ConversationId: "conv-new",
						})
					default:
						_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected"})
					}
				}
			}(c)
		}
	}()

	m, _ := rewindModel(t)
	signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionProviderParity}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "self", Revision: protocol.RevisionProviderParity},
		{Id: "peer-old", Revision: protocol.RevisionProviderParity - 1},
	})
	m.link = newDaemonLink(sock, "")
	m.link.setLinked(true)
	m.toaster = newToaster()

	p := ggui.ProbeBuilder(func() ggui.Widget { return rewindDialog(m) }, ggui.Sz(640, 480))
	defer p.Close()
	m.post = p.Post

	msg := &protocol.ChatMessage{Role: "user", Id: "m-partial", Text: "two"}

	// 1. Rev < 77 node: partial-history Claude rewind must send non-negative UserTurnIndex (2).
	oldClaude := &protocol.SessionInfo{
		Id: "s-old", NodeId: "peer-old", Agent: "claude", ConversationId: "conv-old",
		Caps: protocol.CapChat,
	}
	m.openRewindDialogAt("s-old", oldClaude, msg, turnRewind{UserTurnIndex: 2, FullHistory: false}, true)
	p.Frame()
	btnOld, ok := p.Semantics().Find(ggui.RoleButton, T("Conversation only"))
	if !ok {
		t.Fatalf("Conversation only button not found for rev < 77:\n%s", p.Semantics().String())
	}
	p.Click(btnOld.Rect.Center())
	p.Frame()
	select {
	case req := <-reqCh:
		if req.GetUserTurnIndex() != 2 || req.GetMessageId() != "m-partial" || req.GetExpectedConversationId() != "" {
			t.Fatalf("rev < 77 partial rewind req = %+v, want UserTurnIndex=2 MessageId=m-partial ExpectedConversationId=''", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for rev < 77 RewindSession request")
	}

	// 2. Rev >= 77 node: partial-history Claude rewind sends UserTurnIndex = -1 + ExpectedConversationId.
	newClaude := &protocol.SessionInfo{
		Id: "s-new", NodeId: "self", Agent: "claude", ConversationId: "conv-new-src",
		Caps: protocol.CapChat | protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh,
	}
	m.openRewindDialogAt("s-new", newClaude, msg, turnRewind{UserTurnIndex: 2, FullHistory: false}, true)
	p.Frame()
	btnNew, ok := p.Semantics().Find(ggui.RoleButton, T("Conversation only"))
	if !ok {
		t.Fatalf("Conversation only button not found for rev >= 77:\n%s", p.Semantics().String())
	}
	p.Click(btnNew.Rect.Center())
	p.Frame()
	select {
	case req := <-reqCh:
		if req.GetUserTurnIndex() != -1 || req.GetMessageId() != "m-partial" || req.GetExpectedConversationId() != "conv-new-src" {
			t.Fatalf("rev >= 77 partial rewind req = %+v, want UserTurnIndex=-1 MessageId=m-partial ExpectedConversationId=conv-new-src", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for rev >= 77 RewindSession request")
	}
}

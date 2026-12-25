package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCanBranchTurnAtRevisionAndCapGating(t *testing.T) {
	conn78 := connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionBranchSession}}
	conn77 := connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionBranchSession - 1}}
	nodes := []*protocol.Node{
		{Id: "self", Revision: protocol.RevisionBranchSession},
		{Id: "peer-78", Revision: protocol.RevisionBranchSession},
		{Id: "peer-77", Revision: protocol.RevisionBranchSession - 1},
		{
			Id:       "ssh:tunnel",
			Revision: protocol.RevisionBranchSession,
			Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
		},
		{
			Id:       "ssh:direct",
			Revision: protocol.RevisionBranchSession,
			Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDirect},
		},
	}
	userMsg := &protocol.ChatMessage{Role: "user", Text: "hello"}
	asstMsg := &protocol.ChatMessage{Role: "assistant", Text: "hi"}

	cases := []struct {
		name  string
		conn  connState
		info  *protocol.SessionInfo
		msg   *protocol.ChatMessage
		index int
		want  bool
	}{
		{
			name:  "local rev 78 with CapChat allowed",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "agy", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  true,
		},
		{
			name:  "remote peer rev 78 with CapChat allowed",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "peer-78", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 2,
			want:  true,
		},
		{
			name:  "remote peer rev 77 rejected even with CapChat",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "peer-77", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "local daemon rev 77 rejected even for rev 78 peer",
			conn:  conn77,
			info:  &protocol.SessionInfo{NodeId: "peer-78", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "missing CapChat rejected on rev 78",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "claude", Caps: 0},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "direct SSH cap rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "ssh:tunnel", Agent: "claude", Caps: protocol.CapChat | protocol.CapDirectSSH},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "direct SSH node without makod rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "ssh:direct", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "rev 78 SSH daemon tunnel allowed",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "ssh:tunnel", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  true,
		},
		{
			name:  "shell session rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "shell", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "assistant message rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "agy", Caps: protocol.CapChat},
			msg:   asstMsg,
			index: 0,
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canBranchTurnAt(tc.conn, nodes, tc.info, tc.msg, tc.index); got != tc.want {
				t.Fatalf("canBranchTurnAt() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestChatHistoryContiguousPaginationGap(t *testing.T) {
	// Live tail at start=0, no older pages.
	full, trunc := chatHistoryContiguous(&protocol.Chat{Start: 0, Truncated: false}, chatPages{})
	if !full || trunc {
		t.Fatalf("start=0: got (full=%v, trunc=%v), want (true, false)", full, trunc)
	}
	full, trunc = chatHistoryContiguous(&protocol.Chat{Start: 0, Truncated: true}, chatPages{})
	if !full || !trunc {
		t.Fatalf("start=0 truncated: got (full=%v, trunc=%v), want (true, true)", full, trunc)
	}

	// Older pages reach 0 and meet chat.Start exactly -> contiguous!
	full, trunc = chatHistoryContiguous(&protocol.Chat{Start: 1200}, chatPages{Start: 0, End: 1200})
	if !full || trunc {
		t.Fatalf("joined older+tail: got (full=%v, trunc=%v), want (true, false)", full, trunc)
	}

	// Unloaded gap between older.End (1200) and chat.Start (2400) -> NOT contiguous!
	full, _ = chatHistoryContiguous(&protocol.Chat{Start: 2400}, chatPages{Start: 0, End: 1200})
	if full {
		t.Fatal("expected fullHistory=false when unloaded gap exists between older.End and chat.Start")
	}

	// Older pages have not yet reached offset 0 -> NOT contiguous!
	full, _ = chatHistoryContiguous(&protocol.Chat{Start: 2400}, chatPages{Start: 600, End: 2400})
	if full {
		t.Fatal("expected fullHistory=false when older.Start > 0")
	}

	// Nil chat -> NOT contiguous!
	full, _ = chatHistoryContiguous(nil, chatPages{Start: 0, End: 1200})
	if full {
		t.Fatal("expected fullHistory=false for nil chat")
	}
}

func TestChatTurnsWithSegmentsAndArchivedBranchRequest(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	msgs := []*protocol.ChatMessage{
		{Role: "user", Id: "s0-u0", Text: "seg0 turn 0"},
		{Role: "assistant", Text: "seg0 reply 0"},
		{Role: "user", Id: "s0-u1", Text: "seg0 turn 1"},
		{Role: "handoff", Id: "h0", Result: `{"segment":0,"conversation_id":"conv-0","truncated":false,"turns":2,"tokens":500}`},
		{Role: "user", Id: "s1-u0", Text: "seg1 turn 0"},
		{Role: "handoff", Id: "h1", Result: `{"segment":1,"conversation_id":"conv-1","truncated":true,"turns":1,"tokens":300}`},
		{Role: "user", Id: "cur-u0", Text: "current turn 0"},
		{Role: "assistant", Text: "current reply 0"},
		{Role: "user", Id: "cur-u1", Text: "current turn 1"},
	}

	// Contiguous full history, not truncated.
	turns := chatTurnsWithSegments(msgs, nil, true, false, "conv-cur")
	byID := map[string]chatTurnItem{}
	for _, tr := range turns {
		if len(tr.Messages) == 1 && tr.Messages[0].GetId() != "" {
			byID[tr.Messages[0].GetId()] = tr
		}
	}

	// Archived segment 0: UserTurnIndex == -1 (no rewind), Branch has segment=0, conv-0, contiguous=true.
	s0u1 := byID["s0-u1"]
	if s0u1.UserTurnIndex != -1 {
		t.Fatalf("s0-u1 UserTurnIndex = %d, want -1", s0u1.UserTurnIndex)
	}
	if s0u1.Branch == nil || !s0u1.Branch.HasSegmentIndex || s0u1.Branch.SegmentIndex != 0 ||
		s0u1.Branch.SegmentConvID != "conv-0" || s0u1.Branch.SegmentUserTurn != 1 || !s0u1.Branch.SegmentContiguous {
		t.Fatalf("unexpected s0-u1 Branch = %+v", s0u1.Branch)
	}

	// Archived segment 1 (divider truncated=true): SegmentContiguous must be false.
	s1u0 := byID["s1-u0"]
	if s1u0.Branch == nil || !s1u0.Branch.HasSegmentIndex || s1u0.Branch.SegmentIndex != 1 ||
		s1u0.Branch.SegmentConvID != "conv-1" || s1u0.Branch.SegmentUserTurn != 0 || s1u0.Branch.SegmentContiguous {
		t.Fatalf("unexpected s1-u0 Branch = %+v", s1u0.Branch)
	}

	// Current segment: HasSegmentIndex == false, conv-cur, contiguous=true.
	curU1 := byID["cur-u1"]
	if curU1.UserTurnIndex != 1 {
		t.Fatalf("cur-u1 UserTurnIndex = %d, want 1", curU1.UserTurnIndex)
	}
	if curU1.Branch == nil || curU1.Branch.HasSegmentIndex || curU1.Branch.SegmentConvID != "conv-cur" ||
		curU1.Branch.SegmentUserTurn != 1 || !curU1.Branch.SegmentContiguous {
		t.Fatalf("unexpected cur-u1 Branch = %+v", curU1.Branch)
	}

	// Verify askBranchSession + buildBranchSessionRequest proto3 optional fields for archived vs current vs non-contiguous.
	m := newModel(config.Default(), "")
	self := &protocol.Node{Id: "self", Revision: protocol.RevisionBranchSession}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	info := &protocol.SessionInfo{Id: "s1", NodeId: "self", Agent: "claude", ConversationId: "conv-cur", Caps: protocol.CapChat}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{info})

	// 1. Archived contiguous turn -> both SegmentIndex and SegmentUserTurn set; ExpectedConversationId is conv-0.
	m.askBranchSession("s1", info, s0u1.Messages[0], turnRewind{UserTurnIndex: s0u1.UserTurnIndex, FullHistory: s0u1.FullHistory, Branch: s0u1.Branch})
	if !signal.Peek(m.overlays.Branch.Open) {
		t.Fatal("expected branch dialog to open for archived pre-handoff turn")
	}
	reqArchived := buildBranchSessionRequest("", "s1", m.overlays.Branch, "codex", "")
	if reqArchived.SegmentIndex == nil || *reqArchived.SegmentIndex != 0 {
		t.Fatalf("archived SegmentIndex = %v, want 0", reqArchived.SegmentIndex)
	}
	if reqArchived.SegmentUserTurn == nil || *reqArchived.SegmentUserTurn != 1 {
		t.Fatalf("archived SegmentUserTurn = %v, want 1", reqArchived.SegmentUserTurn)
	}
	if reqArchived.GetExpectedConversationId() != "conv-0" {
		t.Fatalf("archived ExpectedConversationId = %q, want conv-0", reqArchived.GetExpectedConversationId())
	}

	// 2. Archived truncated turn -> SegmentIndex set, SegmentUserTurn MUST be nil.
	m.askBranchSession("s1", info, s1u0.Messages[0], turnRewind{UserTurnIndex: s1u0.UserTurnIndex, FullHistory: s1u0.FullHistory, Branch: s1u0.Branch})
	reqTrunc := buildBranchSessionRequest("", "s1", m.overlays.Branch, "claude", "")
	if reqTrunc.SegmentIndex == nil || *reqTrunc.SegmentIndex != 1 {
		t.Fatalf("truncated archived SegmentIndex = %v, want 1", reqTrunc.SegmentIndex)
	}
	if reqTrunc.SegmentUserTurn != nil {
		t.Fatalf("truncated archived SegmentUserTurn = %v, want nil", *reqTrunc.SegmentUserTurn)
	}
	if reqTrunc.GetExpectedConversationId() != "conv-1" {
		t.Fatalf("truncated archived ExpectedConversationId = %q, want conv-1", reqTrunc.GetExpectedConversationId())
	}

	// 3. Current segment turn -> SegmentIndex MUST be nil, SegmentUserTurn set when contiguous.
	m.askBranchSession("s1", info, curU1.Messages[0], turnRewind{UserTurnIndex: curU1.UserTurnIndex, FullHistory: curU1.FullHistory, Branch: curU1.Branch})
	reqCur := buildBranchSessionRequest("", "s1", m.overlays.Branch, "claude", "")
	if reqCur.SegmentIndex != nil {
		t.Fatalf("current segment SegmentIndex = %v, want nil", *reqCur.SegmentIndex)
	}
	if reqCur.SegmentUserTurn == nil || *reqCur.SegmentUserTurn != 1 {
		t.Fatalf("current segment SegmentUserTurn = %v, want 1", reqCur.SegmentUserTurn)
	}
	if reqCur.GetExpectedConversationId() != "conv-cur" {
		t.Fatalf("current segment ExpectedConversationId = %q, want conv-cur", reqCur.GetExpectedConversationId())
	}

	// 4. Outer truncation makes the earliest visible segment non-contiguous, while non-truncated later archived segment stays contiguous.
	msgsLaterClean := []*protocol.ChatMessage{
		{Role: "user", Id: "s0-u0", Text: "seg0 turn 0"},
		{Role: "handoff", Id: "h0", Result: `{"segment":0,"conversation_id":"conv-0","truncated":false}`},
		{Role: "user", Id: "s1-u0", Text: "seg1 turn 0"},
		{Role: "handoff", Id: "h1", Result: `{"segment":1,"conversation_id":"conv-1","truncated":false}`},
		{Role: "user", Id: "cur-u0", Text: "cur turn 0"},
	}
	turnsOuterTrunc := chatTurnsWithSegments(msgsLaterClean, nil, true, true, "conv-cur")
	if turnsOuterTrunc[0].Branch.SegmentContiguous {
		t.Fatal("earliest visible segment must be non-contiguous when outerTruncated is true")
	}
	if !turnsOuterTrunc[2].Branch.SegmentContiguous {
		t.Fatal("later non-truncated archived segment should remain contiguous")
	}

	// 5. Pagination gap (fullHistory=false) makes current segment non-contiguous.
	turnsGap := chatTurnsWithSegments(msgs, nil, false, false, "conv-cur")
	lastCur := turnsGap[len(turnsGap)-1]
	if lastCur.Branch == nil || lastCur.Branch.SegmentContiguous {
		t.Fatalf("expected non-contiguous current turn during pagination gap, got %+v", lastCur.Branch)
	}
}

func TestOpenBranchedSessionDraftSyncRaceFree(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	self := &protocol.Node{Id: "self", Revision: protocol.RevisionBranchSession}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})

	// 1. Seeded draft recorded as host base so a subsequent remote edit or clear
	// from another front-end wins during mergeHost instead of being clobbered.
	branched := &protocol.SessionInfo{Id: "s-branch-1", NodeId: "self", Agent: "claude", Caps: protocol.CapChat}
	m.openBranchedSession(m.originOf(""), branched, "seeded prompt", "fallback prompt")
	st := m.chatState("s-branch-1")
	if got := signal.Peek(st.draft); got != "seeded prompt" {
		t.Fatalf("initial branched draft = %q, want %q", got, "seeded prompt")
	}
	if !st.host.known || st.host.base != "seeded prompt" {
		t.Fatalf("expected host base to match seeded draft, got known=%v base=%q", st.host.known, st.host.base)
	}
	// Remote client cleared the draft before Desktop subscribed: mergeHost must accept "".
	m.tookHost("s-branch-1", st, hostSeen{
		draft: &protocol.HostDraft{Text: "", ClientId: "android:phone"},
		seq:   2,
		whole: true,
	})
	if got := signal.Peek(st.draft); got != "" {
		t.Fatalf("after remote clear mergeHost draft = %q, want empty", got)
	}

	// 2. Existing host snapshot or user edit on an already-open tab is never clobbered by openBranchedSession.
	branched2 := &protocol.SessionInfo{Id: "s-branch-2", NodeId: "self", Agent: "claude", Caps: protocol.CapChat}
	signal.Set(m.sessions.Sessions, append(signal.Peek(m.sessions.Sessions), branched2))
	m.selectSession("s-branch-2")
	st2 := m.chatState("s-branch-2")
	signal.Set(st2.draft, "user already edited")
	m.openBranchedSession(m.originOf(""), branched2, "seeded prompt", "fallback prompt")
	if got := signal.Peek(st2.draft); got != "user already edited" {
		t.Fatalf("openBranchedSession clobbered existing draft: got %q", got)
	}

	// 3. When hostable and seededDraft is empty, rely on host subscription snapshot rather than fallbackDraft.
	branched3 := &protocol.SessionInfo{Id: "s-branch-3", NodeId: "self", Agent: "claude", Caps: protocol.CapChat}
	m.openBranchedSession(m.originOf(""), branched3, "", "fallback prompt")
	if got := signal.Peek(m.chatState("s-branch-3").draft); got != "" {
		t.Fatalf("hostable session without seededDraft should wait for host snapshot, got %q", got)
	}
}

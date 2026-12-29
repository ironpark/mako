package protocol_test

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSameGoalComparesCanPauseAndCanDrop(t *testing.T) {
	base := &protocol.GoalStatus{
		Source:          "omp",
		Status:          protocol.GoalActive,
		Text:            "Finish Step A",
		ProviderStatus:  "active",
		SourceSessionId: "s1",
		SourceRevision:  "g1",
		CanEdit:         false,
		CanClear:        false,
		CanPause:        true,
		CanDrop:         true,
	}
	clone := &protocol.GoalStatus{
		Source:          base.Source,
		Status:          base.Status,
		Text:            base.Text,
		ProviderStatus:  base.ProviderStatus,
		SourceSessionId: base.SourceSessionId,
		SourceRevision:  base.SourceRevision,
		CanPause:        true,
		CanDrop:         true,
	}
	if !protocol.SameGoal(base, clone) {
		t.Fatal("identical GoalStatus values should match")
	}

	diffPause := &protocol.GoalStatus{
		Source:          base.Source,
		Status:          base.Status,
		Text:            base.Text,
		ProviderStatus:  base.ProviderStatus,
		SourceSessionId: base.SourceSessionId,
		SourceRevision:  base.SourceRevision,
		CanPause:        false,
		CanDrop:         true,
	}
	if protocol.SameGoal(base, diffPause) {
		t.Fatal("SameGoal must detect CanPause difference")
	}

	diffDrop := &protocol.GoalStatus{
		Source:          base.Source,
		Status:          base.Status,
		Text:            base.Text,
		ProviderStatus:  base.ProviderStatus,
		SourceSessionId: base.SourceSessionId,
		SourceRevision:  base.SourceRevision,
		CanPause:        true,
		CanDrop:         false,
	}
	if protocol.SameGoal(base, diffDrop) {
		t.Fatal("SameGoal must detect CanDrop difference")
	}
}

func TestProviderParityCapabilityBitLayout(t *testing.T) {
	if protocol.Revision < protocol.RevisionProviderParity || protocol.RevisionProviderParity != 77 {
		t.Fatalf("Revision=%d RevisionProviderParity=%d, want >=77 and 77", protocol.Revision, protocol.RevisionProviderParity)
	}
	wantBits := map[string]struct {
		got  uint32
		want uint32
	}{
		"CapRewind":            {protocol.CapRewind, 1 << 8},
		"CapRewindByMessageID": {protocol.CapRewindByMessageID, 1 << 9},
		"CapRewindFresh":       {protocol.CapRewindFresh, 1 << 10},
		"CapForkTip":           {protocol.CapForkTip, 1 << 11},
		"CapLaunchFastFlag":    {protocol.CapLaunchFastFlag, 1 << 12},
		"CapCommitSignature":   {protocol.CapCommitSignature, 1 << 13},
		"CapAgentsMDFallback":  {protocol.CapAgentsMDFallback, 1 << 14},
		"CapAutoMemory":        {protocol.CapAutoMemory, 1 << 15},
		"CapNoToolsOneShot":    {protocol.CapNoToolsOneShot, 1 << 16},
		"CapGoal":              {protocol.CapGoal, 1 << 17},
		"CapQueueSteer":        {protocol.CapQueueSteer, 1 << 18},
	}
	for name, tc := range wantBits {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", name, tc.got, tc.want)
		}
	}
}

func TestQueueSteerRevisionAndRoundTrip(t *testing.T) {
	if protocol.Revision < protocol.RevisionQueueSteer || protocol.RevisionQueueSteer != 88 {
		t.Fatalf("Revision=%d RevisionQueueSteer=%d, want >=88 and 88", protocol.Revision, protocol.RevisionQueueSteer)
	}
	send := &protocol.Send{
		NodeId:     "n1",
		SessionId:  "s1",
		Text:       "follow up next turn",
		SubmitMode: protocol.SubmitMode_SUBMIT_MODE_QUEUE,
		TuiAction:  "toggle_transcript",
	}
	rawSend, err := proto.Marshal(send)
	if err != nil {
		t.Fatal(err)
	}
	var gotSend protocol.Send
	if err := proto.Unmarshal(rawSend, &gotSend); err != nil || !proto.Equal(send, &gotSend) {
		t.Fatalf("Send round-trip mismatch: %v, err=%v", &gotSend, err)
	}

	hsp := &protocol.HostSendPrompt{
		Text:       "steer immediately",
		ClearDraft: true,
		SubmitMode: protocol.SubmitMode_SUBMIT_MODE_STEER,
	}
	rawHSP, err := proto.Marshal(hsp)
	if err != nil {
		t.Fatal(err)
	}
	var gotHSP protocol.HostSendPrompt
	if err := proto.Unmarshal(rawHSP, &gotHSP); err != nil || !proto.Equal(hsp, &gotHSP) {
		t.Fatalf("HostSendPrompt round-trip mismatch: %v, err=%v", &gotHSP, err)
	}

	ctrl := &protocol.AgentControls{
		Modes:      []string{"default", "plan"},
		TuiActions: []string{"rewind", "toggle_transcript", "background_tasks", "artifact_review"},
	}
	rawCtrl, err := proto.Marshal(ctrl)
	if err != nil {
		t.Fatal(err)
	}
	var gotCtrl protocol.AgentControls
	if err := proto.Unmarshal(rawCtrl, &gotCtrl); err != nil || !proto.Equal(ctrl, &gotCtrl) {
		t.Fatalf("AgentControls round-trip mismatch: %v, err=%v", &gotCtrl, err)
	}
}

func TestGitForgeHostOpsRevisionAndRoundTrip(t *testing.T) {
	if protocol.Revision < protocol.RevisionGitForgeHostOps || protocol.RevisionGitForgeHostOps != 82 {
		t.Fatalf("Revision=%d RevisionGitForgeHostOps=%d, want >=82 and 82", protocol.Revision, protocol.RevisionGitForgeHostOps)
	}
	ch := &protocol.GitChanges{
		Root:   "/repo",
		Branch: "main",
		Worktrees: []*protocol.GitWorktreeListEntry{
			{Path: "/repo", Branch: "main", Head: "abc1234", Main: true, Dirty: true},
			{Path: "/repo-wt", Branch: "feat", Head: "def5678", Locked: true, Prunable: false},
		},
	}
	raw, err := proto.Marshal(ch)
	if err != nil {
		t.Fatal(err)
	}
	var gotCh protocol.GitChanges
	if err := proto.Unmarshal(raw, &gotCh); err != nil || !proto.Equal(ch, &gotCh) {
		t.Fatalf("GitChanges round-trip mismatch: %v, err=%v", &gotCh, err)
	}

	run := &protocol.GitRun{
		Op:           protocol.GitOpResolveConflict,
		Paths:        []string{"a.txt"},
		ResetMode:    protocol.GitResetSoft,
		ConflictSide: protocol.GitConflictOurs,
	}
	rawRun, err := proto.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var gotRun protocol.GitRun
	if err := proto.Unmarshal(rawRun, &gotRun); err != nil || !proto.Equal(run, &gotRun) {
		t.Fatalf("GitRun round-trip mismatch: %v, err=%v", &gotRun, err)
	}

	item := &protocol.ForgeItem{
		Kind:          protocol.ForgePR,
		Number:        42,
		Review:        "APPROVED",
		CommentsCount: 5,
		Assignees:     []string{"alice", "bob"},
		Labels:        []string{"bug"},
		LabelColors:   map[string]string{"bug": "d73a4a"},
	}
	rawItem, err := proto.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var gotItem protocol.ForgeItem
	if err := proto.Unmarshal(rawItem, &gotItem); err != nil || !proto.Equal(item, &gotItem) {
		t.Fatalf("ForgeItem round-trip mismatch: %v, err=%v", &gotItem, err)
	}

	fr := &protocol.ForgeRun{
		Op:           protocol.ForgeOpPREdit,
		Number:       42,
		Title:        "Title",
		Body:         "Body",
		Labels:       []string{"bug"},
		Assignees:    []string{"alice"},
		UpdateLabels: true,
	}
	rawFR, err := proto.Marshal(fr)
	if err != nil {
		t.Fatal(err)
	}
	var gotFR protocol.ForgeRun
	if err := proto.Unmarshal(rawFR, &gotFR); err != nil || !proto.Equal(fr, &gotFR) {
		t.Fatalf("ForgeRun round-trip mismatch: %v, err=%v", &gotFR, err)
	}
}

func TestAutoNameRevisionAndOpenSessionRoundTrip(t *testing.T) {
	if protocol.Revision < protocol.RevisionAutoName || protocol.RevisionAutoName != 85 {
		t.Fatalf("Revision=%d RevisionAutoName=%d, want >=85 and 85", protocol.Revision, protocol.RevisionAutoName)
	}
	req := &protocol.OpenSession{
		Agent:    "claude",
		Project:  "/repo",
		Prompt:   "Audit OAuth token refresh",
		AutoName: true,
	}
	raw, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var got protocol.OpenSession
	if err := proto.Unmarshal(raw, &got); err != nil || !proto.Equal(req, &got) {
		t.Fatalf("OpenSession.auto_name round-trip mismatch: %v, err=%v", &got, err)
	}
}

func TestForwardRevisionOrdering(t *testing.T) {
	if protocol.RevisionAutoName != 85 || protocol.RevisionIdleShutdown != 86 || protocol.RevisionDoctor != 87 || protocol.RevisionQueueSteer != 88 || protocol.RevisionForward != 89 {
		t.Fatalf("unexpected sequential revisions: auto=%d idle=%d doctor=%d queueSteer=%d forward=%d",
			protocol.RevisionAutoName, protocol.RevisionIdleShutdown, protocol.RevisionDoctor, protocol.RevisionQueueSteer, protocol.RevisionForward)
	}
	if protocol.Revision < protocol.RevisionForward {
		t.Fatalf("protocol.Revision = %d, want >= RevisionForward (%d)", protocol.Revision, protocol.RevisionForward)
	}
}

func TestInstructionsRevisionAndRoundTrip(t *testing.T) {
	if protocol.Revision < protocol.RevisionInstructions || protocol.RevisionInstructions != 111 {
		t.Fatalf("Revision=%d RevisionInstructions=%d, want >=111 and 111", protocol.Revision, protocol.RevisionInstructions)
	}
	st := &protocol.AgentSyncState{
		Instructions: map[string]*protocol.BytesReg{
			"chat-tex.md": {Value: []byte("---\nenabled: false\n---\n"), Clock: &protocol.HLC{WallTime: 1000, Logical: 1, NodeId: "n1"}},
			"_common.md":  {Value: []byte("Be concise."), Clock: &protocol.HLC{WallTime: 1001, Logical: 0, NodeId: "n1"}},
		},
	}
	rawSt, err := proto.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var gotSt protocol.AgentSyncState
	if err := proto.Unmarshal(rawSt, &gotSt); err != nil || !proto.Equal(st, &gotSt) {
		t.Fatalf("AgentSyncState.Instructions round-trip mismatch: %v, err=%v", &gotSt, err)
	}

	mcpOn := true
	prevReq := &protocol.PreviewInstructions{
		NodeId:     "n1",
		Agent:      "claude",
		Profile:    "review",
		Project:    "/repo",
		Space:      "work",
		Mode:       "main",
		McpEnabled: &mcpOn,
		DraftFile:  "korean.md",
		DraftBody:  []byte("Hello {{agent}}"),
	}
	rawPrev, err := proto.Marshal(prevReq)
	if err != nil {
		t.Fatal(err)
	}
	var gotPrev protocol.PreviewInstructions
	if err := proto.Unmarshal(rawPrev, &gotPrev); err != nil || !proto.Equal(prevReq, &gotPrev) {
		t.Fatalf("PreviewInstructions round-trip mismatch: %v, err=%v", &gotPrev, err)
	}

	prevResp := &protocol.InstructionPreview{
		Text:            "combined",
		Delivery:        "system",
		DeliveryDetail:  "--append-system-prompt-file",
		EstimatedTokens: 42,
		Truncated:       false,
		Sections: []*protocol.InstructionPreviewSection{
			{Id: "chat-tex.md", Name: "TeX math in Chat", Layer: "builtin", Text: "Use TeX", EstimatedTokens: 12},
		},
		Errors: []*protocol.InstructionFileError{
			{File: "broken.md", Message: "bad frontmatter"},
		},
	}
	rawResp, err := proto.Marshal(prevResp)
	if err != nil {
		t.Fatal(err)
	}
	var gotResp protocol.InstructionPreview
	if err := proto.Unmarshal(rawResp, &gotResp); err != nil || !proto.Equal(prevResp, &gotResp) {
		t.Fatalf("InstructionPreview round-trip mismatch: %v, err=%v", &gotResp, err)
	}
}

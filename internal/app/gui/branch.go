package gui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// branchDialogState holds the UI state for branching a new session strictly
// before a verified user turn without stopping or mutating the source session.
type branchDialogState struct {
	Open              *ggui.StateValue[bool]
	WindowID          *ggui.StateValue[string]
	SessionID         *ggui.StateValue[string]
	Target            *ggui.StateValue[string]
	Branching         *ggui.StateValue[bool]
	Err               *ggui.StateValue[string]
	PromptText        string
	MessageID         string
	HasSegmentIndex   bool
	SegmentIndex      int
	SegmentUserTurn   int
	SegmentContiguous bool
	ConvID            string
}

func newBranchDialogState() *branchDialogState {
	return &branchDialogState{
		Open:      ggui.State(false),
		WindowID:  ggui.State(""),
		SessionID: ggui.State(""),
		Target:    ggui.State(""),
		Branching: ggui.State(false),
		Err:       ggui.State(""),
	}
}

// canBranchTurnAt reports whether a user turn supports verified-anchor
// BranchSessionFromTurn. Strictly requires RevisionBranchSession (>= 78) on
// both the local and owning daemons AND CapChat, and rejects direct-SSH and
// plain shell sessions while allowing rev-78 SSH-tunneled makod nodes.
func canBranchTurnAt(conn connState, nodes []*protocol.Node, info *protocol.SessionInfo, msg *protocol.ChatMessage, userTurnIndex int) bool {
	if info == nil || msg == nil || msg.GetRole() != "user" || userTurnIndex < 0 {
		return false
	}
	if info.GetAgent() == "" || info.GetAgent() == agentspec.ShellName {
		return false
	}
	if info.GetCaps()&protocol.CapDirectSSH != 0 || directSSHIn(nodes, info.GetNodeId()) {
		return false
	}
	return nodeSupportsRevision(conn, nodes, info.GetNodeId(), protocol.RevisionBranchSession) &&
		info.GetCaps()&protocol.CapChat != 0
}

func branchButton(m *model, id string, msg *protocol.ChatMessage, at turnRewind) ggui.Widget {
	glyph := icon("git-branch").Size(13).Color(skin.Muted)
	return ui.Tooltip(ui.ButtonWith(glyph, func() {
		info, ok := m.session(id)
		if !ok {
			return
		}
		m.askBranchSession(id, info, msg, at)
	}).Ghost().Pad(3).Radius(5).Name(T("Branch from here")), T("Branch from here"))
}

func (m *model) askBranchSession(id string, info *protocol.SessionInfo, msg *protocol.ChatMessage, at turnRewind) {
	if info == nil || msg == nil {
		return
	}
	if !canBranchTurnAt(ggui.Peek(m.Conn), ggui.Peek(m.Nodes), info, msg, at.branchUserTurnIndex()) {
		return
	}
	windowID := m.dialogOwnerForSpace(m.windowOwnerForSession(id))
	targets := m.switchTargets(id)
	curTarget := agentspec.Target(info.GetAgent(), info.GetProfile())
	chosen := curTarget
	if chosen == "" || (len(targets) > 0 && !slices.Contains(targets, chosen)) {
		if len(targets) > 0 {
			chosen = targets[0]
		}
	}
	st := m.Branch
	st.PromptText = msg.GetText()
	st.MessageID = msg.GetId()
	if at.Branch != nil {
		st.HasSegmentIndex = at.Branch.HasSegmentIndex
		st.SegmentIndex = at.Branch.SegmentIndex
		st.SegmentUserTurn = at.Branch.SegmentUserTurn
		st.SegmentContiguous = at.Branch.SegmentContiguous
		st.ConvID = at.Branch.SegmentConvID
		if !st.HasSegmentIndex && st.ConvID == "" {
			st.ConvID = info.GetConversationId()
		}
	} else {
		st.HasSegmentIndex = false
		st.SegmentIndex = 0
		st.SegmentUserTurn = at.UserTurnIndex
		st.SegmentContiguous = at.FullHistory
		st.ConvID = info.GetConversationId()
	}
	st.WindowID.Set(windowID)
	st.SessionID.Set(id)
	st.Target.Set(chosen)
	st.Err.Set("")
	st.Branching.Set(false)
	st.Open.Set(true)
}

func buildBranchSessionRequest(nodeID, sourceSessionID string, st *branchDialogState, targetAgent, targetProfile string) *protocol.BranchSessionFromTurn {
	req := &protocol.BranchSessionFromTurn{
		NodeId:                 nodeID,
		SourceSessionId:        sourceSessionID,
		ExpectedConversationId: st.ConvID,
		MessageId:              st.MessageID,
		PromptSha256:           protocol.PromptSHA256(st.PromptText),
		TargetAgent:            targetAgent,
		TargetProfile:          targetProfile,
	}
	if st.HasSegmentIndex && st.SegmentIndex >= 0 {
		seg := uint32(st.SegmentIndex)
		req.SegmentIndex = &seg
	}
	if st.SegmentContiguous && st.SegmentUserTurn >= 0 {
		turn := uint32(st.SegmentUserTurn)
		req.SegmentUserTurn = &turn
	}
	return req
}

// openBranchedSession opens a newly branched session and coordinates its
// initial composer draft with sessionhost so local fallback seeding never
// clobbers a host-seeded draft, remote edits, or local typing.
func (m *model) openBranchedSession(newInfo *protocol.SessionInfo, seededDraft, fallbackDraft string) {
	newID := newInfo.GetId()
	if newID == "" {
		return
	}
	m.noteRepoHooks(newInfo)
	m.noteOpenedSession(newInfo)
	if _, exists := m.session(newID); !exists {
		sessions := slices.Clone(ggui.Peek(m.Sessions))
		m.Sessions.Set(append(sessions, newInfo))
	}
	// Select the session first so showContext/showLayout inserts newID into the
	// active layout before we populate ChatModes and chatState (otherwise
	// forgetClosedTabs during a project-context switch would discard them).
	m.selectSession(newID)
	m.setChatMode(newID, true)
	state := m.chatState(newID)
	h := &state.host
	if !h.known && h.host == nil && h.edited.IsZero() && ggui.Peek(state.draft) == "" {
		switch {
		case strings.TrimSpace(seededDraft) != "":
			h.base, h.known, h.hostText = seededDraft, true, seededDraft
			if h.views > 0 {
				h.applied, h.applying = seededDraft, true
			}
			state.draft.Set(seededDraft)
		case !m.hostable(newID) && strings.TrimSpace(fallbackDraft) != "":
			state.draft.Set(fallbackDraft)
		}
	}
}

func (m *model) submitBranchSession() {
	st := m.Branch
	if ggui.Peek(st.Branching) {
		return
	}
	id := ggui.Peek(st.SessionID)
	info, ok := m.session(id)
	if !ok {
		st.Open.Set(false)
		return
	}
	target := strings.TrimSpace(ggui.Peek(st.Target))
	targetAgent, targetProfile := agentspec.SplitTarget(target)
	req := buildBranchSessionRequest(m.remoteID(info.GetNodeId()), id, st, targetAgent, targetProfile)
	promptFallback := st.PromptText
	st.Err.Set("")
	st.Branching.Set(true)

	ggui.Async(func() (*protocol.BranchSessionResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.BranchSessionFromTurn(ctx, req)
	}, func(res *protocol.BranchSessionResult, err error) {
		st.Branching.Set(false)
		if err != nil {
			st.Err.Set(nodeErr(err))
			return
		}
		st.Open.Set(false)
		if res.GetSession() != nil {
			m.openBranchedSession(res.GetSession(), res.GetDraftPrompt(), promptFallback)
		}
	})
}

func branchDialog(m *model) ggui.Widget { return branchDialogIn(m, "") }

func branchDialogIn(m *model, windowID string) ggui.Widget {
	st := m.Branch
	open := ggui.Bind(func() bool { return st.Open.Get() && st.WindowID.Get() == windowID }, func(v bool) {
		switch {
		case v:
			st.WindowID.Set(windowID)
			st.Open.Set(true)
		case ggui.Peek(st.WindowID) == windowID:
			st.Open.Set(false)
		}
	})
	body := ggui.Reactive(func() ggui.Widget {
		if !open.Get() {
			return widget.Box()
		}
		id := st.SessionID.Get()
		s, ok := m.session(id)
		if !ok {
			return widget.Box()
		}
		targets := m.switchTargets(id)
		curTarget := agentspec.Target(s.GetAgent(), s.GetProfile())
		if curTarget != "" && !slices.Contains(targets, curTarget) {
			targets = append([]string{curTarget}, targets...)
		}
		branching := st.Branching.Get()
		errText := st.Err.Get()

		rows := []ggui.Widget{
			muted(widget.Text(T("Start a new session from right before this turn. Earlier turns are handed off, this prompt is placed in the new composer draft so you can edit it before sending, and the current session stays untouched.")).Size(12.5)),
		}
		if preview := strings.TrimSpace(st.PromptText); preview != "" {
			rows = append(rows, widget.Box(widget.Text(firstLine(preview)).Size(12.5).NoWrap().Ellipsis()).
				Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(8, 10))
		}
		if len(targets) > 0 {
			rows = append(rows, widget.Column(
				widget.Text(T("Target agent")).Size(12.5).Weight(ggui.WeightMedium),
				ui.Select(st.Target).Options(targets).Format(targetLabel).Name(T("Target agent")),
			).Gap(5).Stretch())
		}
		if errText != "" {
			rows = append(rows, widget.Row(
				icon("info").Size(14).Color(skin.DotDown),
				widget.Expanded(widget.Text(errText).Size(12).Color(skin.DotDown).Selectable()),
			).Gap(8))
		}
		var submitBtn ggui.Widget
		if branching {
			submitBtn = ui.ButtonWith(
				widget.Row(ui.Spinner().Size(13), widget.Text(T("Branching…")).NoWrap()).Gap(6).Align(widget.AlignCenter),
				func() {},
			).Disabled(true)
		} else {
			submitBtn = ui.Button(T("Branch session"), m.submitBranchSession)
		}
		rows = append(rows, widget.Row(
			widget.Spacer(),
			ui.Button(T("Cancel"), func() { st.Open.Set(false) }).Ghost(),
			submitBtn,
		).Gap(8).Align(widget.AlignCenter))
		return widget.Column(rows...).Gap(12).Stretch()
	})

	return ui.Dialog(open, widget.Column(
		widget.Text(T("Branch from here")).Size(16).Weight(ggui.WeightSemibold),
		body,
	).Gap(12).Stretch()).Width(460).Name(T("Branch from here"))
}

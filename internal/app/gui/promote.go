package gui

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/skin"
	gitops "github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Mid-session worktree promotion: moves an existing session from a repository's
// main checkout into an isolated git worktree in place, keeping the same
// session ID and preserving conversation continuity.

type promoteWorktreeState struct {
	Open           *ggui.StateValue[bool]
	WindowID       *ggui.StateValue[string]
	SessionID      *ggui.StateValue[string]
	Branch         *ggui.StateValue[string]
	KeepMain       *ggui.StateValue[bool]
	KeepMainLocked *ggui.StateValue[bool]
	Promoting      *ggui.StateValue[bool]
	Err            *ggui.StateValue[string]
}

func newPromoteWorktreeState() *promoteWorktreeState {
	return &promoteWorktreeState{
		Open:           ggui.State(false),
		WindowID:       ggui.State(""),
		SessionID:      ggui.State(""),
		Branch:         ggui.State(""),
		KeepMain:       ggui.State(false),
		KeepMainLocked: ggui.State(false),
		Promoting:      ggui.State(false),
		Err:            ggui.State(""),
	}
}

// canPromoteToWorktree reports whether session id is eligible for mid-session
// promotion from a git main checkout into a new worktree.
func (m *model) canPromoteToWorktree(id string) (ok bool, reason string) {
	s, found := m.session(id)
	if !found {
		return false, ""
	}
	if s.GetWorktree().GetPath() != "" {
		return false, ""
	}
	if s.GetRepo() == "" {
		return false, ""
	}
	// A session opened directly inside a linked worktree by path has Repo set
	// to the main checkout while Project lies outside Repo.
	if s.GetProject() != "" && !pathscope.Within(s.GetProject(), s.GetRepo()) {
		return false, ""
	}
	if config.IsSSHNodeID(s.GetNodeId()) {
		return false, T("Moving to a worktree is not supported for direct SSH sessions.")
	}
	if m.sessionConfiguredSandboxed(s) {
		return false, T("Moving to a worktree is not supported for sandboxed sessions.")
	}
	conn := ggui.Peek(m.Conn)
	nodes := ggui.Peek(m.Nodes)
	if s.GetNodeId() != "" && (conn.Self != nil || len(nodes) > 0) &&
		!nodeSupportsRevision(conn, nodes, s.GetNodeId(), protocol.RevisionWorktreeLifecycle) {
		return false, T("Update this node's daemon to move sessions to a worktree.")
	}
	return true, ""
}

// sessionConfiguredSandboxed checks the local config for whether s's
// agent/profile is configured to run in a workspace sandbox. The daemon also
// enforces this authoritatively regardless of config edits.
func (m *model) sessionConfiguredSandboxed(s *protocol.SessionInfo) bool {
	if s == nil || m.cfg == nil || !m.onThisMachine(s.GetNodeId()) {
		return false
	}
	ag, ok := m.cfg.Agents[s.GetAgent()]
	if !ok {
		return false
	}
	sb := strings.TrimSpace(ag.Sandbox)
	if prof := s.GetProfile(); prof != "" {
		for _, p := range ag.Profiles {
			if p.Name == prof {
				if ps := strings.TrimSpace(p.Sandbox); ps != "" {
					sb = ps
				}
				break
			}
		}
	}
	return sb != "" && sb != agentspec.SandboxOff
}

// otherLiveSessionInMain reports whether another live running session on the
// same node shares the same main git checkout as session id.
func (m *model) otherLiveSessionInMain(id string) bool {
	s, ok := m.session(id)
	if !ok || s.GetRepo() == "" {
		return false
	}
	repo := s.GetRepo()
	for _, o := range ggui.Peek(m.Sessions) {
		if o.GetId() == id || o.GetNodeId() != s.GetNodeId() {
			continue
		}
		if o.GetState() != protocol.StateRunning {
			continue
		}
		if o.GetWorktree().GetPath() != "" {
			continue
		}
		if (o.GetProject() == "" && o.GetRepo() == repo) || pathscope.Within(o.GetProject(), repo) {
			return true
		}
	}
	return false
}

func (m *model) askPromoteWorktree(id string) {
	m.askPromoteWorktreeIn(m.windowOwnerForSession(id), id)
}

func (m *model) askPromoteWorktreeIn(windowID, id string) {
	if id == "" || !isSessionTab(id) {
		return
	}
	windowID = m.dialogOwnerForSpace(windowID)
	ok, reason := m.canPromoteToWorktree(id)
	if !ok {
		if reason != "" {
			m.toastIn(windowID, ui.Toast(T("Move to worktree unavailable"), reason))
		}
		return
	}
	shared := m.otherLiveSessionInMain(id)
	st := m.PromoteWorktree
	st.WindowID.Set(windowID)
	st.SessionID.Set(id)
	st.Branch.Set("")
	st.KeepMain.Set(shared)
	st.KeepMainLocked.Set(shared)
	st.Err.Set("")
	st.Promoting.Set(false)
	st.Open.Set(true)
}

func (m *model) submitPromoteWorktree() {
	st := m.PromoteWorktree
	if ggui.Peek(st.Promoting) {
		return
	}
	id := ggui.Peek(st.SessionID)
	s, ok := m.session(id)
	if !ok {
		st.Open.Set(false)
		return
	}
	branch := strings.TrimSpace(ggui.Peek(st.Branch))
	keepMain := ggui.Peek(st.KeepMain) || ggui.Peek(st.KeepMainLocked)
	windowID := ggui.Peek(st.WindowID)

	st.Err.Set("")
	st.Promoting.Set(true)

	req := &protocol.PromoteToWorktree{
		NodeId:          m.remoteID(s.GetNodeId()),
		SessionId:       id,
		Branch:          branch,
		KeepMainChanges: keepMain,
	}
	ggui.Async(func() (*protocol.PromoteToWorktreeResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), gitops.WorktreeTimeout+30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.PromoteToWorktree(ctx, req)
	}, func(res *protocol.PromoteToWorktreeResult, err error) {
		st.Promoting.Set(false)
		if err != nil {
			st.Err.Set(nodeErr(err))
			return
		}
		st.Open.Set(false)
		m.applyPromoteWorktreeResult(id, windowID, res)
	})
}

func (m *model) applyPromoteWorktreeResult(id, windowID string, res *protocol.PromoteToWorktreeResult) {
	nextInfo := res.GetSession()
	if nextInfo != nil {
		m.editSession(id, func(dst *protocol.SessionInfo) {
			dst.Project = nextInfo.GetProject()
			dst.Worktree = nextInfo.GetWorktree()
			dst.Branch = nextInfo.GetBranch()
			dst.Repo = nextInfo.GetRepo()
			dst.State = nextInfo.GetState()
			dst.Status = nextInfo.GetStatus()
			dst.ConversationId = nextInfo.GetConversationId()
			dst.WorktreeSetup = nextInfo.GetWorktreeSetup()
			dst.Approval = nil
			dst.Dialog = nil
			dst.AuthError = nil
			dst.Tasks = nil
		})
		m.noteSkippedHooks(nextInfo)
	}
	if nextInfo == nil || nextInfo.GetState() == protocol.StateRunning {
		m.reattachSession(id)
	}
	if state := m.chats[id]; state != nil {
		state.whole = true
		state.older.Set(chatPages{})
		state.pending.Set(nil)
		state.live.Set(nil)
		if state.loading {
			state.reread = true
		} else {
			m.loadChat(id, state)
		}
	}
	branch := cmp.Or(nextInfo.GetWorktree().GetBranch(), nextInfo.GetBranch())
	detail := T("Session moved into its own git worktree.")
	if n := res.GetMovedFiles(); n > 0 {
		detail = Tf("Transferred %d uncommitted file(s) to branch %s.", n, branch)
	} else if branch != "" {
		detail = Tf("Now running on branch %s.", branch)
	}
	if warns := res.GetWarnings(); len(warns) > 0 {
		detail += " " + strings.Join(warns, " ")
	}
	m.toastIn(windowID, ui.Toast(T("Moved to worktree"), detail))
}

func promoteWorktreeDialog(m *model) ggui.Widget { return promoteWorktreeDialogIn(m, "") }

func promoteWorktreeDialogIn(m *model, windowID string) ggui.Widget {
	st := m.PromoteWorktree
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
		promoting := st.Promoting.Get()
		locked := st.KeepMainLocked.Get()
		errText := st.Err.Get()

		rows := []ggui.Widget{
			muted(widget.Text(Tf("Move %s out of the main checkout into a new isolated git worktree while keeping this session.", sessionLabel(s))).Size(12.5)),
			widget.Column(
				widget.Text(T("Branch name (optional)")).Size(12.5).Weight(ggui.WeightMedium),
				ui.TextField(st.Branch).
					Placeholder(T("Leave empty for an auto-generated branch")).
					Name(T("Branch name")),
			).Gap(5).Stretch(),
			ui.Checkbox(st.KeepMain, T("Keep uncommitted changes in main")).
				Disabled(locked || promoting).
				Name(T("Keep uncommitted changes in main")),
		}
		if locked {
			rows = append(rows, muted(widget.Text(T("Another live session is active in the main checkout, so uncommitted changes will be copied instead of cleared from main.")).Size(11.5)))
		}
		if errText != "" {
			rows = append(rows, widget.Row(
				icon("info").Size(14).Color(skin.DotDown),
				widget.Expanded(widget.Text(errText).Size(12).Color(skin.DotDown).Selectable()),
			).Gap(8))
		}

		var moveBtn ggui.Widget
		if promoting {
			moveBtn = ui.ButtonWith(
				widget.Row(ui.Spinner().Size(13), widget.Text(T("Moving…")).NoWrap()).Gap(6).Align(widget.AlignCenter),
				func() {},
			).Disabled(true)
		} else {
			moveBtn = ui.Button(T("Move to worktree"), m.submitPromoteWorktree)
		}
		rows = append(rows, widget.Row(
			widget.Spacer(),
			ui.Button(T("Cancel"), func() { st.Open.Set(false) }).Ghost().Disabled(promoting),
			moveBtn,
		).Gap(8).Align(widget.AlignCenter))

		return widget.Column(rows...).Gap(12).Stretch()
	})

	return ui.Dialog(open, widget.Column(
		widget.Text(T("Move to worktree")).Size(16).Weight(ggui.WeightSemibold),
		body,
	).Gap(12).Stretch()).Width(440).Name(T("Move to worktree"))
}

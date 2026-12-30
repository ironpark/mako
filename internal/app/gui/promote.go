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
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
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

	Leftovers     *ggui.StateValue[[]*protocol.WorktreeLeftover]
	LeftoversBusy *ggui.StateValue[string]
	LeftoversErr  *ggui.StateValue[string]
	RetireConfirm *ggui.StateValue[*protocol.ResolveWorktreeLeftoverResult]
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

		Leftovers:     ggui.State(([]*protocol.WorktreeLeftover)(nil)),
		LeftoversBusy: ggui.State(""),
		LeftoversErr:  ggui.State(""),
		RetireConfirm: ggui.State((*protocol.ResolveWorktreeLeftoverResult)(nil)),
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
	conn := m.sessions.peekConn()
	nodes := m.sessions.peekNodes()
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
	return m.sessionConfiguredSandbox(s) != ""
}

// sessionConfiguredSandbox is the sandbox mode the local config gives s's
// agent/profile, "" for none.
func (m *model) sessionConfiguredSandbox(s *protocol.SessionInfo) string {
	if s == nil || m.cfg == nil || !m.onThisMachine(s.GetNodeId()) {
		return ""
	}
	ag, ok := m.cfg.Agents[s.GetAgent()]
	if !ok {
		return ""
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
	if sb == agentspec.SandboxOff {
		return ""
	}
	return sb
}

// otherLiveSessionInMain reports whether another live running session on the
// same node shares the same main git checkout as session id.
func (m *model) otherLiveSessionInMain(id string) bool {
	s, ok := m.session(id)
	if !ok || s.GetRepo() == "" {
		return false
	}
	repo := s.GetRepo()
	for _, o := range m.sessions.peekList() {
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
	st := m.overlays.PromoteWorktree
	signal.Set(st.WindowID, windowID)
	signal.Set(st.SessionID, id)
	signal.Set(st.Branch, "")
	signal.Set(st.KeepMain, shared)
	signal.Set(st.KeepMainLocked, shared)
	signal.Set(st.Err, "")
	signal.Set(st.Promoting, false)
	signal.Set(st.Open, true)
}

func (m *model) submitPromoteWorktree() {
	st := m.overlays.PromoteWorktree
	if signal.Peek(st.Promoting) {
		return
	}
	id := signal.Peek(st.SessionID)
	s, ok := m.session(id)
	if !ok {
		signal.Set(st.Open, false)
		return
	}
	branch := strings.TrimSpace(signal.Peek(st.Branch))
	keepMain := signal.Peek(st.KeepMain) || signal.Peek(st.KeepMainLocked)
	windowID := signal.Peek(st.WindowID)

	signal.Set(st.Err, "")
	signal.Set(st.Promoting, true)

	req := &protocol.PromoteToWorktree{
		NodeId:          m.remoteID(s.GetNodeId()),
		SessionId:       id,
		Branch:          branch,
		KeepMainChanges: keepMain,
	}
	signal.Async(func() (*protocol.PromoteToWorktreeResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), gitops.WorktreeTimeout+30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.PromoteToWorktree(ctx, req)
	}, func(res *protocol.PromoteToWorktreeResult, err error) {
		signal.Set(st.Promoting, false)
		if err != nil {
			signal.Set(st.Err, nodeErr(err))
			m.refreshWorktreeLeftovers(s.GetNodeId(), cmp.Or(s.GetRepo(), s.GetProject()))
			return
		}
		signal.Set(st.Open, false)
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
	if state := m.sessions.chatOf(id); state != nil {
		state.whole = true
		clearOlderPages(state)
		signal.Set(state.pending, nil)
		signal.Set(state.live, nil)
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
	st := m.overlays.PromoteWorktree
	open := ggui.Bind(func(read ggui.Read) bool { return read.Get(st.Open) && read.Get(st.WindowID) == windowID }, func(turn ggui.UI, v bool) {
		switch {
		case v:
			turn.Set(st.WindowID, windowID)
			turn.Set(st.Open, true)
		case turn.Peek(st.WindowID) == windowID:
			turn.Set(st.Open, false)
		}
	})
	body := ggui.Reactive(func() ggui.Widget {
		if !signal.Get(open) {
			return widget.EmptyBox()
		}
		id := signal.Get(st.SessionID)
		s, ok := m.session(id)
		if !ok {
			return widget.EmptyBox()
		}
		promoting := signal.Get(st.Promoting)
		locked := signal.Get(st.KeepMainLocked)
		errText := signal.Get(st.Err)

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
				func(ggui.UI) {},
			).Disabled(true).Name(T("Moving…"))
		} else {
			moveBtn = ui.Button(T("Move to worktree"), signal.Action(m.submitPromoteWorktree))
		}
		rows = append(rows, widget.Row(
			widget.Spacer(),
			ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(st.Open, false) }).Ghost().Disabled(promoting),
			moveBtn,
		).Gap(8).Align(widget.AlignCenter))

		return widget.Column(rows...).Gap(12).Stretch()
	})

	return surface.Present(open, ui.Dialog("", widget.Column(
		widget.Text(T("Move to worktree")).Size(16).Weight(ggui.WeightSemibold),
		body,
	).Gap(12).Stretch()).Width(440).Name(T("Move to worktree")))
}

// refreshWorktreeLeftovers fetches orphaned worktree promotion leftovers for
// root's node/repository when the node supports RevisionWorktreeLeftovers.
func (m *model) refreshWorktreeLeftovers(nodeID, repo string) {
	if repo == "" || m.link == nil {
		return
	}
	conn := m.sessions.peekConn()
	nodes := m.sessions.peekNodes()
	if !nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionWorktreeLeftovers) {
		signal.Set(m.overlays.PromoteWorktree.Leftovers, nil)
		return
	}
	req := &protocol.ListWorktreeLeftovers{
		NodeId: m.remoteID(nodeID),
		Repo:   repo,
	}
	signal.Async(func() (*protocol.WorktreeLeftovers, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.ListWorktreeLeftovers(ctx, req)
	}, func(res *protocol.WorktreeLeftovers, err error) {
		if err != nil {
			return
		}
		signal.Set(m.overlays.PromoteWorktree.Leftovers, res.GetLeftovers())
	})
}

func (m *model) resolveWorktreeLeftover(item *protocol.WorktreeLeftover, action string, allowMod, allowUntracked, allowIgnored, delBranch bool) {
	if item == nil || item.GetToken() == "" || m.link == nil {
		return
	}
	st := m.overlays.PromoteWorktree
	if signal.Peek(st.LeftoversBusy) != "" {
		return
	}
	token := item.GetToken()
	signal.Set(st.LeftoversBusy, token)
	signal.Set(st.LeftoversErr, "")
	req := &protocol.ResolveWorktreeLeftover{
		NodeId:         m.remoteID(item.GetNodeId()),
		Token:          token,
		Action:         action,
		AllowModified:  allowMod,
		AllowUntracked: allowUntracked,
		AllowIgnored:   allowIgnored,
		DeleteBranch:   delBranch,
	}
	signal.Async(func() (*protocol.ResolveWorktreeLeftoverResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), gitops.RemoveWorktreeTimeout+15*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.ResolveWorktreeLeftover(ctx, req)
	}, func(res *protocol.ResolveWorktreeLeftoverResult, err error) {
		signal.Set(st.LeftoversBusy, "")
		if err != nil {
			signal.Set(st.LeftoversErr, nodeErr(err))
			return
		}
		if !res.GetResolved() {
			signal.Set(st.RetireConfirm, res)
			return
		}
		signal.Set(st.RetireConfirm, nil)
		cur := signal.Peek(st.Leftovers)
		next := make([]*protocol.WorktreeLeftover, 0, len(cur))
		for _, it := range cur {
			if it.GetToken() != token {
				next = append(next, it)
			}
		}
		signal.Set(st.Leftovers, next)
		if sess := res.GetSession(); sess != nil {
			m.applyPromoteWorktreeResult(sess.GetId(), "", &protocol.PromoteToWorktreeResult{
				Session:  sess,
				Warnings: res.GetWarnings(),
			})
		} else if msg := strings.TrimSpace(res.GetMessage()); msg != "" {
			m.toast(ui.Toast(T("Worktree leftover resolved"), protocol.Printable(msg)))
		}
	})
}

func leftoverFilesSummary(mod, untracked, ignored []string) string {
	var parts []string
	if n := len(mod); n > 0 {
		parts = append(parts, Tf("%d modified", n))
	}
	if n := len(untracked); n > 0 {
		parts = append(parts, Tf("%d untracked", n))
	}
	if n := len(ignored); n > 0 {
		parts = append(parts, Tf("%d ignored", n))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ")
}

// worktreeLeftoversBanner renders a compact non-intrusive banner at the top of
// the Source Control panel when interrupted/orphaned promotion worktrees exist
// for the active repository.
func worktreeLeftoversBanner(m *model) ggui.Widget {
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			root := m.repoFolder()
			if root.Path == "" {
				signal.Set(m.overlays.PromoteWorktree.Leftovers, nil)
				return nil
			}
			m.refreshWorktreeLeftovers(root.Node, root.Path)
			return nil
		})
		return ggui.Reactive(func() ggui.Widget {
			st := m.overlays.PromoteWorktree
			items := signal.Get(st.Leftovers)
			if len(items) == 0 {
				return widget.EmptyBox()
			}
			busyTok := signal.Get(st.LeftoversBusy)
			errText := signal.Get(st.LeftoversErr)
			confirm := signal.Get(st.RetireConfirm)

			cards := make([]ggui.Widget, 0, len(items)+1)
			for _, it := range items {
				item := it
				tok := item.GetToken()
				busy := busyTok != ""
				title := Tf("Preserved worktree on %s", cmp.Or(item.GetBranch(), tok))
				sub := protocol.Printable(cmp.Or(item.GetOrphanReason(), item.GetWorktreePath()))
				summary := leftoverFilesSummary(item.GetModifiedFiles(), item.GetUntrackedFiles(), item.GetIgnoredFiles())

				col := []ggui.Widget{
					widget.Row(
						icon("git-fork").Size(13).Color(skin.DotWaiting),
						widget.Expanded(widget.Text(title).Size(12).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
					).Gap(6).Align(widget.AlignCenter),
					muted(widget.Text(sub).Size(11.5).NoWrap().Ellipsis()),
				}
				if summary != "" {
					col = append(col, muted(widget.Text(summary).Size(11)))
				}
				if confirm != nil && confirm.GetToken() == tok {
					files := append(append([]string{}, confirm.GetModifiedFiles()...), confirm.GetUntrackedFiles()...)
					files = append(files, confirm.GetIgnoredFiles()...)
					shown := files[:min(len(files), 5)]
					col = append(col, widget.Text(Tf("Contains unapproved files: %s", strings.Join(shown, ", "))).Size(11.5).Color(skin.DotDown))
					col = append(col, widget.Row(
						ui.Button(T("Retire anyway"), func(ggui.UI) {
							m.resolveWorktreeLeftover(
								item,
								protocol.LeftoverActionRetire,
								len(confirm.GetModifiedFiles()) > 0,
								len(confirm.GetUntrackedFiles()) > 0,
								len(confirm.GetIgnoredFiles()) > 0,
								false,
							)
						}).Destructive().Disabled(busy),
						ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(st.RetireConfirm, nil) }).Ghost().Disabled(busy),
					).Gap(6))
				} else {
					actions := []ggui.Widget{
						ui.Button(T("Resume move"), func(ggui.UI) {
							m.resolveWorktreeLeftover(item, protocol.LeftoverActionResumeMove, false, false, false, false)
						}).Ghost().Disabled(busy),
						ui.Button(T("Keep"), func(ggui.UI) {
							m.resolveWorktreeLeftover(item, protocol.LeftoverActionKeep, false, false, false, false)
						}).Ghost().Disabled(busy),
						ui.Button(T("Retire…"), func(ggui.UI) {
							m.resolveWorktreeLeftover(item, protocol.LeftoverActionRetire, false, false, false, false)
						}).Ghost().Disabled(busy),
					}
					col = append(col, widget.Row(actions...).Gap(6))
				}
				cards = append(cards, widget.Box(widget.Column(col...).Gap(4).Stretch()).
					Pad(8, 10).Radius(6).Fill(skin.Surface2))
			}
			if errText != "" {
				cards = append(cards, widget.Text(errText).Size(11.5).Color(skin.DotDown))
			}
			return widget.Box(widget.Column(cards...).Gap(6).Stretch()).Pad(6, 8)
		})
	})
}

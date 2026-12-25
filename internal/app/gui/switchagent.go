package gui

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Mid-session agent switching: hands an existing session's thread over to
// another agent/profile/model with a budgeted transcript context slice and
// MCP pointers for on-demand lookup of older turns.

type switchAgentState struct {
	Open      *ggui.StateValue[bool]
	WindowID  *ggui.StateValue[string] // "" for main window, sw.spaceID for a Space window
	SessionID *ggui.StateValue[string]
	Target    *ggui.StateValue[string] // agent or agent:profile
	Model     *ggui.StateValue[string] // optional model override ("" = default)
	Budget    *ggui.StateValue[string] // token budget string ("8000", "16000", ...)
	Note      *ggui.StateValue[string] // optional handoff note
	Switching *ggui.StateValue[bool]
	Err       *ggui.StateValue[string]
}

func newSwitchAgentState() *switchAgentState {
	return &switchAgentState{
		Open:      ggui.State(false),
		WindowID:  ggui.State(""),
		SessionID: ggui.State(""),
		Target:    ggui.State(""),
		Model:     ggui.State(""),
		Budget:    ggui.State(strconv.Itoa(transcript.DefaultHandoffBudgetTokens)),
		Note:      ggui.State(""),
		Switching: ggui.State(false),
		Err:       ggui.State(""),
	}
}

var handoffBudgetOptions = []string{"8000", "16000", "32000", "64000"}

func handoffBudgetLabel(v string) string {
	switch v {
	case "8000":
		return T("8,000 tokens (compact)")
	case "16000", "":
		return T("16,000 tokens (default)")
	case "32000":
		return T("32,000 tokens (extended)")
	case "64000":
		return T("64,000 tokens (large)")
	default:
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return Tf("%d tokens", n)
		}
		return T("16,000 tokens (default)")
	}
}

// canSwitchAgent reports whether session id can switch agents mid-session.
func (m *model) canSwitchAgent(id string) (ok bool, reason string) {
	s, found := m.session(id)
	if !found {
		return false, ""
	}
	if s.GetAgent() == "" || s.GetAgent() == agentspec.ShellName {
		return false, ""
	}
	if config.IsSSHNodeID(s.GetNodeId()) {
		return false, T("Agent switching is not supported for direct SSH sessions.")
	}
	if s.GetNodeId() != "" && len(m.sessions.peekNodes()) > 0 && !m.nodeHas(id, protocol.RevisionAgentHandoff) {
		return false, T("Update this node's daemon to switch agents mid-session.")
	}
	return true, ""
}

// switchTargets returns the agent/profile targets available on session id's
// node, excluding the plain shell.
func (m *model) switchTargets(id string) []string {
	s, ok := m.session(id)
	if !ok {
		return nil
	}
	raw := nodeTargets(m.sessions.nodes(), s.GetNodeId(), m.sessions.agents())
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		ag, _ := agentspec.SplitTarget(t)
		if ag == "" || ag == agentspec.ShellName {
			continue
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// parseSwitchCommand checks whether draft starts with `/switch`.
// Syntax: `/switch`, `/switch <target>`, or `/switch <target> <note...>`.
func parseSwitchCommand(draft string) (target, note string, matched bool) {
	trimmed := strings.TrimSpace(draft)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	cmd, rest, hasRest := strings.Cut(trimmed[1:], " ")
	if nl := strings.IndexByte(cmd, '\n'); nl >= 0 {
		rest = cmd[nl+1:] + " " + rest
		cmd = cmd[:nl]
		hasRest = true
	}
	if strings.ToLower(strings.TrimSpace(cmd)) != "switch" {
		return "", "", false
	}
	if !hasRest {
		return "", "", true
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", "", true
	}
	t, n, _ := strings.Cut(rest, " ")
	return strings.TrimSpace(t), strings.TrimSpace(n), true
}

// askSwitchAgent opens the mid-session agent switcher dialog for session id.
// preselectTarget optionally pre-populates the target agent/profile.
func (m *model) askSwitchAgent(id, preselectTarget string) {
	m.askSwitchAgentWithNote(id, preselectTarget, "")
}

func (m *model) askSwitchAgentWithNote(id, preselectTarget, note string) {
	m.askSwitchAgentIn(m.windowOwnerForSession(id), id, preselectTarget, note)
}

// askSwitchAgentIn opens the mid-session agent switcher dialog in windowID
// ("" for the main window, or a Space window's spaceID).
func (m *model) askSwitchAgentIn(windowID, id, preselectTarget, note string) {
	if id == "" || !isSessionTab(id) {
		return
	}
	windowID = m.dialogOwnerForSpace(windowID)
	ok, reason := m.canSwitchAgent(id)
	if !ok {
		if reason != "" {
			m.toastIn(windowID, ui.Toast(T("Agent switch unavailable"), reason))
		}
		return
	}
	s, found := m.session(id)
	if !found {
		return
	}
	targets := m.switchTargets(id)
	curTarget := agentspec.Target(s.GetAgent(), s.GetProfile())
	chosen := strings.TrimSpace(preselectTarget)
	if chosen != "" && !slices.Contains(targets, chosen) {
		// Allow matching by case-insensitive prefix or bare agent name.
		low := strings.ToLower(chosen)
		matched := ""
		for _, t := range targets {
			if strings.ToLower(t) == low {
				matched = t
				break
			}
		}
		chosen = matched
	}
	if chosen == "" {
		for _, t := range targets {
			if t != curTarget {
				chosen = t
				break
			}
		}
		if chosen == "" && len(targets) > 0 {
			chosen = targets[0]
		}
	}
	if ag, _ := agentspec.SplitTarget(chosen); ag != "" && m.post != nil {
		m.ensureAgentCatalog(ag)
	}
	budget := transcript.NormalizeHandoffBudget(signal.Peek(m.settings.HandoffBudget))
	st := m.overlays.SwitchAgent
	signal.Set(st.WindowID, windowID)
	signal.Set(st.SessionID, id)
	signal.Set(st.Target, chosen)
	signal.Set(st.Model, "")
	signal.Set(st.Budget, strconv.Itoa(budget))
	signal.Set(st.Note, strings.TrimSpace(note))
	signal.Set(st.Err, "")
	signal.Set(st.Switching, false)
	signal.Set(st.Open, true)
}

func (m *model) submitSwitchAgent() {
	st := m.overlays.SwitchAgent
	if signal.Peek(st.Switching) {
		return
	}
	id := signal.Peek(st.SessionID)
	s, ok := m.session(id)
	if !ok {
		signal.Set(st.Open, false)
		return
	}
	target := strings.TrimSpace(signal.Peek(st.Target))
	if target == "" {
		signal.Set(st.Err, T("Choose an agent to hand off to."))
		return
	}
	toAgent, toProfile := agentspec.SplitTarget(target)
	toModel := strings.TrimSpace(signal.Peek(st.Model))
	budget, _ := strconv.Atoi(strings.TrimSpace(signal.Peek(st.Budget)))
	if budget <= 0 {
		budget = transcript.NormalizeHandoffBudget(signal.Peek(m.settings.HandoffBudget))
	}
	note := strings.TrimSpace(signal.Peek(st.Note))
	windowID := signal.Peek(st.WindowID)

	signal.Set(st.Err, "")
	signal.Set(st.Switching, true)

	req := &protocol.SwitchSessionAgent{
		NodeId:       m.remoteID(s.GetNodeId()),
		SessionId:    id,
		Agent:        toAgent,
		Profile:      toProfile,
		Model:        toModel,
		BudgetTokens: int32(budget),
		Note:         note,
	}
	signal.Async(func() (*protocol.SwitchSessionAgentResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.SwitchSessionAgent(ctx, req)
	}, func(res *protocol.SwitchSessionAgentResult, err error) {
		signal.Set(st.Switching, false)
		if err != nil {
			signal.Set(st.Err, nodeErr(err))
			return
		}
		signal.Set(st.Open, false)
		m.applySwitchAgentResult(id, windowID, toAgent, toProfile, res)
	})
}

// applySwitchAgentResult shows session id as switched, and says so.
func (m *model) applySwitchAgentResult(id, windowID, toAgent, toProfile string, res *protocol.SwitchSessionAgentResult) {
	m.showSwitchedSession(id, res)
	h := res.GetHandoff()
	toLbl := targetLabel(agentspec.Target(cmp.Or(h.GetToAgent(), toAgent), cmp.Or(h.GetToProfile(), toProfile)))
	m.toastIn(windowID, ui.Toast(Tf("Switched to %s", toLbl), handoffDetail(h)))
}

// handoffDetail says how much of the conversation was handed off.
func handoffDetail(h *protocol.HandoffSummary) string {
	switch {
	case h.GetTotalTurns() == 0:
		return T("Session handed off with budgeted context.")
	case h.GetOmittedTurns() > 0 && h.GetMcpPointers():
		return Tf("Handed off %d of %d turns (~%d tokens); older turns available via Mako MCP.",
			h.GetIncludedTurns(), h.GetTotalTurns(), h.GetEstimatedTokens())
	}
	return Tf("Handed off %d turns (~%d tokens).", h.GetIncludedTurns(), h.GetEstimatedTokens())
}

// showSwitchedSession updates local session, terminal attachment, and chat
// UI state after a SwitchSessionAgent RPC succeeds.
func (m *model) showSwitchedSession(id string, res *protocol.SwitchSessionAgentResult) {
	if nextInfo := res.GetSession(); nextInfo != nil {
		m.editSession(id, func(dst *protocol.SessionInfo) {
			dst.Agent = nextInfo.GetAgent()
			dst.Profile = nextInfo.GetProfile()
			dst.Project = nextInfo.GetProject()
			dst.Worktree = nextInfo.GetWorktree()
			dst.Branch = nextInfo.GetBranch()
			dst.Repo = nextInfo.GetRepo()
			dst.Owner = nextInfo.GetOwner()
			dst.Remote = nextInfo.GetRemote()
			dst.ConversationId = nextInfo.GetConversationId()
			dst.State = nextInfo.GetState()
			dst.Status = nextInfo.GetStatus()
			dst.Caps = nextInfo.GetCaps()
			dst.Controls = nextInfo.GetControls()
			dst.Approval = nil
			dst.Dialog = nil
			dst.AuthError = nil
			dst.Tasks = nil
		})
	}
	// Reattach the terminal stream so it connects to the newly launched
	// agent PTY without reordering m.Attached, and force a fresh chat load
	// so the handoff divider appears cleanly.
	m.reattachSession(id)
	if state := m.sessions.chatOf(id); state != nil {
		state.whole = true
		signal.Set(state.agent, "")
		signal.Set(state.older, chatPages{})
		signal.Set(state.pending, nil)
		signal.Set(state.live, nil)
		if state.menu != nil {
			signal.Set(state.menu.commands, nil)
			state.menu.read = time.Time{}
		}
		if state.loading {
			state.reread = true
		} else {
			m.loadChat(id, state)
		}
	}
}

// reattachSession drops session id's current terminal connection and dials the
// replacement PTY while preserving id's index in Attached.
func (m *model) reattachSession(id string) {
	if !isSessionTab(id) {
		return
	}
	prevIdx := slices.Index(m.sessions.peekAttached(), id)
	m.dropConn(id)
	if m.post == nil || m.sessions.isDialing(id) {
		return
	}
	if prevIdx >= 0 {
		m.sessions.unmarkAttached(id)
	}
	info, ok := m.session(id)
	if !ok {
		return
	}
	m.sessions.setDialing(id, true)
	post, wake := m.post, m.wake
	n, _ := m.nodeInfo(info.GetNodeId())
	goos := n.GetOs()
	tap := m.recorder.tap(id, info.GetAgent(), goos)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		var conn *termConn
		if err == nil {
			conn, err = dialTerm(context.Background(), c, info, goos, tap, wake, func() { post(m.syncTitles) })
		}
		post(func() {
			m.sessions.setDialing(id, false)
			if err != nil {
				m.connErr(err)
				return
			}
			if !slices.Contains(m.allTabs(), id) {
				conn.Close()
				return
			}
			m.sessions.setConn(id, conn)
			m.syncTitles()
			m.sessions.restoreAttachedAt(id, prevIdx)
		})
	}()
}

// agentSwitchMenu is the composer bar chip showing the active agent/profile
// with a dropdown to switch agents mid-session with a budgeted context handoff.
func agentSwitchMenu(m *model, id, agentName, profile string) ggui.Widget {
	if agentName == "" || agentName == agentspec.ShellName {
		return nil
	}
	ok, reason := m.canSwitchAgent(id)
	curTarget := agentspec.Target(agentName, profile)
	label := targetLabel(curTarget)
	if !ok {
		if reason == "" {
			return nil
		}
		return ui.Tooltip(
			widget.Box(widget.Row(
				agentGlyph(agentName, skin.ExtraMuted).Size(14),
				widget.Text(label).Size(12.5).Color(skin.ExtraMuted).NoWrap(),
			).Gap(5).Align(widget.AlignCenter)).Pad(4, 6),
			reason,
		)
	}
	targets := m.switchTargets(id)
	var items []ui.MenuEntry
	for _, t := range targets {
		tgt := t
		items = append(items, ui.MenuItem(targetLabel(tgt), func(ggui.UI) { m.askSwitchAgent(id, tgt) }).Checked(tgt == curTarget))
	}
	if len(items) > 0 {
		items = append(items, ui.MenuSeparator())
	}
	items = append(items, ui.MenuItem(T("Switch agent with options…"), func(ggui.UI) { m.askSwitchAgent(id, "") }))

	chip := widget.Box(widget.Row(
		agentGlyph(agentName, skin.Muted).Size(14),
		widget.Text(label).Size(12.5).Color(skin.Muted).NoWrap(),
		icon("chevron-down").Size(12).Color(skin.Muted),
	).Gap(5).Align(widget.AlignCenter)).Pad(4, 6)
	return ui.Tooltip(
		composerMenuTrigger(ui.MenuWith(chip, items...).Name(T("Switch agent"))),
		T("Switch active agent mid-session with context handoff (/switch)"),
	)
}

func switchAgentDialog(m *model) ggui.Widget { return switchAgentDialogIn(m, "") }

// switchAgentDialogIn renders the agent-switch dialog scoped to windowID
// ("" for the main window, or a Space window's spaceID) so it only ever
// appears in the window that opened it.
func switchAgentDialogIn(m *model, windowID string) ggui.Widget {
	st := m.overlays.SwitchAgent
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
		targets := m.switchTargets(id)
		selectedTarget := signal.Get(st.Target)
		switching := signal.Get(st.Switching)
		errText := signal.Get(st.Err)
		curLabel := sessionLabel(s)

		targetAgent, _ := agentspec.SplitTarget(selectedTarget)
		catalog := signal.Get(m.settings.AgentCatalogs)[targetAgent]
		modelOpts := []string{""}
		modelLabels := map[string]string{"": T("Agent default")}
		for _, cm := range catalog {
			if mid := cm.GetId(); mid != "" && !slices.Contains(modelOpts, mid) {
				modelOpts = append(modelOpts, mid)
				modelLabels[mid] = cmp.Or(cm.GetName(), modelName(mid))
			}
		}

		targetBinding := signal.Bind(signal.Getter(st.Target), func(next string) {
			signal.Set(st.Target, next)
			signal.Set(st.Model, "")
			if ag, _ := agentspec.SplitTarget(next); ag != "" && m.post != nil {
				m.ensureAgentCatalog(ag)
			}
		})

		budgetOpts := slices.Clone(handoffBudgetOptions)
		if curBudget := signal.Get(st.Budget); curBudget != "" && !slices.Contains(budgetOpts, curBudget) {
			budgetOpts = append(budgetOpts, curBudget)
		}

		rows := []ggui.Widget{
			muted(widget.Text(Tf("Hand off this session from %s to another agent. Mako builds a budgeted context slice (original request, recent turns, and key command outputs) directly from the transcript, with Mako MCP pointers so the new agent can fetch older turns on demand.", curLabel)).Size(12.5)),
			widget.Column(
				widget.Text(T("Target agent")).Size(12.5).Weight(ggui.WeightMedium),
				ui.Select(targetBinding).Options(targets).Format(targetLabel).Name(T("Target agent")),
			).Gap(5).Stretch(),
		}

		if len(modelOpts) > 1 {
			rows = append(rows, widget.Column(
				widget.Text(T("Model override")).Size(12.5).Weight(ggui.WeightMedium),
				ui.Select(st.Model).Options(modelOpts).Format(func(v string) string {
					if lbl, ok := modelLabels[v]; ok {
						return lbl
					}
					return modelName(v)
				}).Name(T("Model override")),
			).Gap(5).Stretch())
		}

		rows = append(rows,
			widget.Column(
				widget.Text(T("Handoff context budget")).Size(12.5).Weight(ggui.WeightMedium),
				ui.Select(st.Budget).Options(budgetOpts).Format(handoffBudgetLabel).Name(T("Handoff context budget")),
			).Gap(5).Stretch(),
			widget.Column(
				widget.Text(T("Handoff note (optional)")).Size(12.5).Weight(ggui.WeightMedium),
				ui.TextField(st.Note).Lines(2).
					Placeholder(T("e.g. Implement the plan above and run the test suite")).
					Name(T("Handoff note")),
			).Gap(5).Stretch(),
		)

		if errText != "" {
			rows = append(rows, widget.Row(
				icon("info").Size(14).Color(skin.DotDown),
				widget.Expanded(widget.Text(errText).Size(12).Color(skin.DotDown).Selectable()),
			).Gap(8))
		}

		var switchBtn ggui.Widget
		if switching {
			switchBtn = ui.ButtonWith(
				widget.Row(ui.Spinner().Size(13), widget.Text(T("Switching…")).NoWrap()).Gap(6).Align(widget.AlignCenter),
				func(ggui.UI) {},
			).Disabled(true)
		} else {
			switchBtn = ui.Button(T("Switch agent"), signal.Action(m.submitSwitchAgent)).
				BindDisabled(ggui.Map(st.Target, func(v string) bool { return strings.TrimSpace(v) == "" }))
		}
		actions := widget.Row(
			widget.Spacer(),
			ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(st.Open, false) }).Ghost(),
			switchBtn,
		).Gap(8).Align(widget.AlignCenter)
		rows = append(rows, actions)

		return widget.Column(rows...).Gap(12).Stretch()
	})

	return surface.Present(open, ui.Dialog("", widget.Column(
		widget.Text(T("Switch agent mid-session")).Size(16).Weight(ggui.WeightSemibold),
		body,
	).Gap(12).Stretch()).Width(460).Name(T("Switch agent mid-session")))
}

type handoffDividerMeta struct {
	Turns  int `json:"turns"`
	Tokens int `json:"tokens"`
	// Project is the folder the session moved to, if it did.
	Project string `json:"project"`
}

// handoffDividerText formats the localized label for a handoff divider message,
// reading structured Tool/Detail targets and optional Result JSON metadata
// ({"turns":N,"tokens":M}) and falling back to msg.GetText().
func handoffDividerText(msg *protocol.ChatMessage) string {
	from := strings.TrimSpace(msg.GetTool())
	to := strings.TrimSpace(msg.GetDetail())
	if from == "" && to == "" {
		return cmp.Or(strings.TrimSpace(msg.GetText()), T("Agent switched"))
	}
	fromLabel := cmp.Or(targetLabel(from), T("agent"))
	toLabel := cmp.Or(targetLabel(to), T("agent"))
	parts := []string{Tf("Switched from %s to %s", fromLabel, toLabel)}
	if raw := strings.TrimSpace(msg.GetResult()); raw != "" {
		var meta handoffDividerMeta
		if json.Unmarshal([]byte(raw), &meta) == nil {
			if meta.Project != "" && from == to {
				parts[0] = Tf("Moved to %s", prettyPath(meta.Project))
			}
			if meta.Turns == 1 {
				parts = append(parts, T("1 turn"))
			} else if meta.Turns > 1 {
				parts = append(parts, Tf("%d turns", meta.Turns))
			}
			if meta.Tokens > 0 {
				parts = append(parts, Tf("~%d tokens handed off", meta.Tokens))
			}
		}
	}
	return strings.Join(parts, " · ")
}

// handoffDivider renders the inline session divider shown in Chat where an
// agent switch occurred.
func handoffDivider(msg *protocol.ChatMessage) ggui.Widget {
	fromAgent, _ := agentspec.SplitTarget(msg.GetTool())
	toAgent, _ := agentspec.SplitTarget(msg.GetDetail())
	items := []ggui.Widget{}
	if fromAgent != "" {
		items = append(items, agentGlyph(fromAgent, skin.Muted).Size(13))
	}
	if fromAgent != "" && toAgent != "" {
		items = append(items, icon("arrow-right").Size(12).Color(skin.ExtraMuted))
	}
	if toAgent != "" {
		items = append(items, agentGlyph(toAgent, skin.AccentBright).Size(13))
	}
	items = append(items, widget.Text(handoffDividerText(msg)).Size(12).Color(skin.Muted).NoWrap().Ellipsis())

	pill := widget.Box(widget.Row(items...).Gap(6).Align(widget.AlignCenter)).
		Fill(skin.Surface1).Border(1, skin.Border).Radius(999).Pad(4, 12)
	return widget.Row(
		widget.Expanded(hline()),
		pill,
		widget.Expanded(hline()),
	).Gap(10).Align(widget.AlignCenter)
}

// handoffBudgetCard is the Settings ▸ Agents card configuring the daemon's
// default token budget for mid-session agent handoffs.
func handoffBudgetCard(m *model) ggui.Widget {
	binding := ggui.Bind(func(read ggui.Read) string {
		return strconv.Itoa(transcript.NormalizeHandoffBudget(read.Get(m.settings.HandoffBudget)))
	}, func(turn ggui.UI, v string) {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return
		}
		m.setHandoffBudget(n)
	})
	return card(row(
		T("Agent handoff context budget"),
		T("Token budget for the transcript slice passed when switching agents mid-session. Older turns stay available on demand via the built-in Mako MCP server."),
		ui.Select(binding).Options(handoffBudgetOptions).Format(handoffBudgetLabel).Name(T("Agent handoff context budget")),
	))
}

func (m *model) setHandoffBudget(tokens int) {
	tokens = transcript.NormalizeHandoffBudget(tokens)
	res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.Handoff.BudgetTokens = tokens
		doc.MarkSection("handoff")
		return config.MergeReport{}, nil
	})
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not save settings"), fmt.Sprintf("%v", err)).Destructive())
		}
		return
	}
	m.applyImmediateSave(res)
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}
}

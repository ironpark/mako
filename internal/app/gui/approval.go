package gui

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An approval an agent asks for while the window is open waits for an
// answer here: a card at the foot of Chat, and a bar over the terminal.
// "In terminal" hands the question back to the agent's own prompt.

// approvalOfSession follows the approval a session's agent waits for.
func (m *model) approvalOfSession(id string) ggui.Readable[*protocol.Approval] {
	return ggui.Derived(func(read ggui.Read) *protocol.Approval {
		s, _ := sessionIn(m.sessions.list(), id)
		return s.GetApproval()
	}).WithEqual(func(a, b *protocol.Approval) bool { return a.GetId() == b.GetId() })
}

// answerApproval passes the user's answer to an approval of session id's
// agent: its decision, with why for a denial, the option allowed with, or
// the answers to its questions.
func (m *model) answerApproval(id string, req *protocol.AnswerApproval) {
	info, ok := m.session(id)
	if !ok {
		return
	}
	if a := info.GetApproval(); a.GetId() == req.GetApprovalId() && a.GetOmpForm() != nil {
		if req.GetDecision() != protocol.DecisionDeny && (req.GetDecision() != protocol.DecisionAllow || len(req.GetOmpFormData()) == 0) {
			return
		}
	}
	req.NodeId, req.SessionId = m.remoteID(info.GetNodeId()), id
	// Answered, the approval leaves at once rather than at the next poll.
	m.editSession(id, func(s *protocol.SessionInfo) {
		if s.GetApproval().GetId() == req.GetApprovalId() {
			s.Approval = nil
		}
	})
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.AnswerApproval(ctx, req)
	}, func(_ *protocol.SessionInfo, err error) {
		if err != nil {
			m.connErr(err)
		}
		m.link.pollNow()
	})
}

// decide answers approval a of session id with decision alone.
func (m *model) decide(id string, a *protocol.Approval, decision string) func() {
	return func() { m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: decision}) }
}

// connErr shows err, as the connection's last error.
func (m *model) connErr(err error) {
	m.recoverLocalDaemon(err, func() {
		s := signal.Peek(m.settings.DaemonState)
		if s.Starting || s.Mode == "" {
			return
		}
		m.sessions.noteConnError(err.Error())
	})
}

// approvalButtons are an approval's answers over a terminal.
func approvalButtons(m *model, id string, a *protocol.Approval) []ggui.Widget {
	return []ggui.Widget{
		inTerminalButton(m.decide(id, a, protocol.DecisionTerminal)),
		ui.Button(T("Deny"), signal.Action(m.decide(id, a, protocol.DecisionDeny))).Outline(),
		ui.Button(T("Allow"), signal.Action(m.decide(id, a, protocol.DecisionAllow))),
	}
}

// approvalCard is the approval at the foot of Chat: what the call would do,
// as its kind shows it, the answers, and room to tell the agent why not.
func approvalCard(m *model, id string) ggui.Widget {
	return ggui.View(m.approvalOfSession(id), func(a *protocol.Approval) ggui.Widget {
		if a == nil || a.GetKind() != protocol.ToolSecret {
			m.overlays.pruneSecretDrafts(id, "")
		}
		switch {
		case a == nil:
			return widget.EmptyBox()
		case a.GetKind() == protocol.ToolSecret:
			return secretApprovalCard(m, id, a)
		case a.GetOmpForm() != nil:
			return ompFormApprovalCard(m, id, a)
		case len(a.GetQuestions()) > 0:
			return questionCard(questionForm(a.GetQuestions(), func(answers []*protocol.QuestionAnswer) {
				m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Answers: answers})
			}),
				inTerminalButton(m.decide(id, a, protocol.DecisionTerminal)),
				ui.Button(T("Decline"), signal.Action(m.decide(id, a, protocol.DecisionDeny))).Outline().Name(T("Decline to answer")),
			)
		case a.GetKind() == protocol.ToolExitPlan:
			return planCard(m, id, a)
		case a.GetKind() == protocol.ToolMetaPrompt:
			return metaPromptApprovalCard(m, id, a)
		case a.GetKind() == protocol.ToolProjectMessage:
			return approvalFrame(widget.Column(projectMessageRows(m, id, a, m.inboxDenyState(id, approvalDraft(a)), "chat-deny:"+id+":"+approvalDraft(a))...).Gap(10).Stretch())
		case a.GetKind() == protocol.ToolLayout:
			head := widget.Row(
				icon("layout-grid").Size(16).Color(skin.DotWaiting),
				widget.Text(T("Allow this change of the window layout?")).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
			).Gap(8).Align(widget.AlignCenter)
			return approvalFrame(widget.Column(
				head,
				muted(widget.Text(a.GetDetail()).Size(12.5)),
				widget.Wrap(layoutApprovalButtons(m, id, a.GetId())...).Gap(8).RunGap(8).Align(widget.AlignCenter),
			).Gap(10).Stretch())
		}
		open, why := ggui.State(false), ggui.State("")
		body := approvalBody(m, id, a)
		head := widget.Row(
			icon("shield-alert").Size(16).Color(skin.DotWaiting),
			widget.Text(Tf("Allow %s?", a.GetTool())).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
			widget.Spacer(),
			ggui.If(ggui.Const(body == nil && a.GetInput() != ""), func() ggui.Widget {
				return ui.Button(T("Arguments"), func(turn ggui.UI) { turn.Set(open, !turn.Peek(open)) }).Ghost()
			}),
		).Gap(8).Align(widget.AlignCenter)
		rows := []ggui.Widget{head}
		if body != nil {
			rows = append(rows, body)
		} else if a.GetDetail() != "" {
			rows = append(rows, toolBlock(a.GetDetail(), false))
		}
		allow := func(option string) func() {
			return func() {
				m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Option: option})
			}
		}
		// They wrap in a narrow pane, the answer most give first.
		buttons := []ggui.Widget{ui.Tooltip(ui.Button(T("Allow"), signal.Action(allow(""))), chordLabel("cmd+enter"))}
		for _, o := range a.GetOptions() {
			buttons = append(buttons, ui.Button(optionLabel(o), signal.Action(allow(o.GetId()))).Outline())
		}
		buttons = append(buttons, inTerminalButton(m.decide(id, a, protocol.DecisionTerminal)))
		deny := func() { denyWith(m, id, a, signal.Peek(why)) }
		rows = append(rows,
			reveal(open, func() ggui.Widget { return widget.Box(toolBlock(a.GetInput(), false)).MaxHeight(260) }),
			widget.Wrap(buttons...).Gap(8).RunGap(8).Align(widget.AlignCenter),
			widget.Row(
				widget.Expanded(m.bindKeymapTextField(
					ui.TextField(why).Placeholder(T("Tell the agent what to do instead")).Name(T("Why not")).OnSubmit(func(string) { deny() }),
					nil, nil,
				)),
				ui.Tooltip(ui.Button(T("Deny"), signal.Action(deny)).Outline(), chordLabel("cmd+.")),
			).Gap(8).Align(widget.AlignCenter),
		)
		return approvalFrame(widget.Column(rows...).Gap(10).Stretch())
	})
}

// approvalFrame frames an approval's card at the foot of Chat.
func approvalFrame(content ggui.Widget) ggui.Widget {
	card := widget.Box(content).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(12).Pad(12, 14)
	return surface.Widget(&lane{child: arrive(widget.Box(card).Pad(0, 0, 8, 0))})
}

// approvalBody is what an approval's call would do as its kind shows it,
// as a call of that kind in Chat does: an edit as a diff, a command as
// it would run; nil for a call of no kind, or arguments cut short.
func approvalBody(m *model, id string, a *protocol.Approval) ggui.Widget {
	var in map[string]any
	if a.GetKind() == "" || json.Unmarshal([]byte(a.GetInput()), &in) != nil {
		return nil
	}
	rows := toolInputForHost(m, sessionPageHost(m, id, "plan.md"), a.GetTool(), a.GetKind(), a.GetInput(), in)
	if len(rows) == 0 {
		return nil
	}
	return widget.Column(rows...).Gap(6).Stretch()
}

// denyWith denies approval a, telling the agent why, if the user said.
func denyWith(m *model, id string, a *protocol.Approval, why string) {
	m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionDeny, Message: strings.TrimSpace(why)})
}

// optionLabel says what allowing with option o does besides.
func optionLabel(o *protocol.ApprovalOption) string {
	if rules := o.GetRules(); len(rules) > 0 {
		return Tf("Always allow %s", strings.Join(rules, ", "))
	}
	switch o.GetMode() {
	case "acceptEdits":
		return T("Allow, and accept edits from now on")
	case "auto":
		return T("Allow, and switch to auto mode")
	}
	return Tf("Allow, and switch to %s", modeLabel(o.GetMode()))
}

// planCard is a plan the agent puts to the user: the plan, the modes to go
// on in once it is approved, and what to change, to keep planning.
func planCard(m *model, id string, a *protocol.Approval) ggui.Widget {
	why := ggui.State("")
	keep := func() { denyWith(m, id, a, signal.Peek(why)) }
	head := widget.Row(
		icon("list").Size(16).Color(skin.DotWaiting),
		widget.Text(T("Ready to carry out the plan?")).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Spacer(),
		inTerminalButton(m.decide(id, a, protocol.DecisionTerminal)),
	).Gap(8).Align(widget.AlignCenter)
	plan := approvalBody(m, id, a)
	if plan == nil {
		plan = toolBlock(a.GetDetail(), false)
	}
	var approve []ggui.Widget
	for i, o := range a.GetOptions() {
		b := ui.Button(planOptionLabel(o.GetMode()), func(ggui.UI) {
			m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Option: o.GetId()})
		})
		if i > 0 {
			b = b.Outline()
		}
		approve = append(approve, b)
	}
	return approvalFrame(widget.Column(
		head,
		plan,
		widget.Wrap(approve...).Gap(8).RunGap(8),
		widget.Row(
			widget.Expanded(m.bindKeymapTextField(
				ui.TextField(why).Placeholder(T("Tell the agent what to change")).Name(T("What to change")).
					OnSubmit(func(string) { keep() }),
				nil, nil,
			)),
			ui.Button(T("Keep planning"), signal.Action(keep)).Outline(),
		).Gap(8).Align(widget.AlignCenter),
	).Gap(10).Stretch())
}

// planOptionLabel says how work goes on once a plan is approved into mode.
func planOptionLabel(mode string) string {
	switch mode {
	case "auto":
		return T("Yes, in auto mode")
	case "acceptEdits":
		return T("Yes, accepting edits")
	case "default":
		return T("Yes, asking before edits")
	}
	return Tf("Yes, then %s", modeLabel(mode))
}

// approvalBar is the approval over a terminal, in one line.
func approvalBar(m *model, id string) ggui.Widget {
	return ggui.View(m.approvalOfSession(id), func(a *protocol.Approval) ggui.Widget {
		if a == nil {
			return widget.EmptyBox()
		}
		what := a.GetTool()
		if a.GetDetail() != "" {
			what += "  " + a.GetDetail()
		}
		glyph, ask, buttons := "shield-alert", T("Approve?"), approvalButtons(m, id, a)
		if a.GetOmpForm() != nil {
			glyph, ask = "message-square", T("The agent asks")
			buttons = []ggui.Widget{
				ui.Button(T("Answer in Chat"), func(ggui.UI) { m.setChatMode(id, true) }).Outline(),
				ui.Button(T("Decline"), signal.Action(m.decide(id, a, protocol.DecisionDeny))).Outline(),
			}
		}
		if a.GetKind() == protocol.ToolLayout {
			glyph, ask, buttons = "layout-grid", T("Change the window layout?"), layoutApprovalButtons(m, id, a.GetId())
		}
		if a.GetKind() == protocol.ToolMetaPrompt {
			// The meta prompt is read in Chat before it is saved.
			glyph, ask = "file-text", T("Save a meta prompt?")
			buttons = []ggui.Widget{
				ui.Button(T("Review in Chat"), func(ggui.UI) { m.setChatMode(id, true) }).Outline(),
				ui.Button(T("Decline"), signal.Action(m.decide(id, a, protocol.DecisionDeny))).Outline(),
			}
		}
		if a.GetKind() == protocol.ToolProjectMessage {
			// The messages are read before they go.
			glyph, ask, what = "send-horizontal", T("Message another project?"), a.GetDetail()
			buttons = []ggui.Widget{
				ui.Button(T("Review"), func(ggui.UI) { m.reviewProjectMessage(id) }).Outline(),
				ui.Button(T("Decline"), signal.Action(m.decide(id, a, protocol.DecisionDeny))).Outline(),
			}
		}
		if a.GetKind() == protocol.ToolExitPlan {
			glyph, ask = "list", T("Approve the plan?")
			buttons = []ggui.Widget{
				ui.Button(T("Review in Chat"), func(ggui.UI) { m.setChatMode(id, true) }).Outline(),
				inTerminalButton(m.decide(id, a, protocol.DecisionTerminal)),
			}
		}
		if a.GetKind() == protocol.ToolSecret {
			// A secret is typed in Chat's card alone, never in the
			// terminal, and is not allowed without one.
			glyph, ask, what = "key-round", T("The agent asks for a secret"), readSecretRequest(a).Name
			buttons = []ggui.Widget{
				ui.Button(T("Answer in Chat"), func(ggui.UI) { m.setChatMode(id, true) }).Outline(),
				ui.Button(T("Decline"), func(ggui.UI) { m.declineSecret(id, a) }).Outline(),
			}
		}
		if qs := a.GetQuestions(); len(qs) > 0 && a.GetKind() != protocol.ToolSecret {
			// Its form is in Chat; the terminal shows no dialog until
			// it is handed back.
			glyph, ask, what = "message-square", T("The agent asks"), qs[0].GetQuestion()
			buttons = []ggui.Widget{
				ui.Button(T("Answer in Chat"), func(ggui.UI) { m.setChatMode(id, true) }).Outline(),
				inTerminalButton(m.decide(id, a, protocol.DecisionTerminal)),
			}
		}
		row := append([]ggui.Widget{
			icon(glyph).Size(15).Color(skin.DotWaiting),
			widget.Text(ask).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
			widget.Expanded(widget.Text(what).Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()),
		}, buttons...)
		return widget.Column(
			widget.Box(widget.Row(row...).Gap(10).Align(widget.AlignCenter)).Pad(6, 12).Fill(skin.Surface2),
			hline(),
		).Stretch()
	})
}

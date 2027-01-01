package gui

import (
	"encoding/json"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// linkAllowAlways is the option of a project message's card that lets every
// agent of the two projects write to each other.
const linkAllowAlways = "always"

// projectMessageRequest is what the card of a message to another project
// says: the two projects, and what the agent wrote there so far.
type projectMessageRequest struct {
	Project  string `json:"project"`
	From     string `json:"from_project"`
	Messages []struct {
		To   string `json:"to"`
		Name string `json:"name"`
		Node string `json:"node"`
		Text string `json:"text"`
	} `json:"messages"`
}

func readProjectMessage(a *protocol.Approval) projectMessageRequest {
	r := projectMessageRequest{Project: a.GetDetail()}
	_ = json.Unmarshal([]byte(a.GetInput()), &r)
	return r
}

// approvalDraft names a for what the user types of it: its ID, but for a
// message to another project, whose card has another with each message that
// joins it.
func approvalDraft(a *protocol.Approval) string {
	if a.GetKind() == protocol.ToolProjectMessage {
		return a.GetKind() + ":" + a.GetDetail()
	}
	return a.GetId()
}

// reviewProjectMessage shows the card of session id whole: in Chat, or in
// Needs You for an agent that has none.
func (m *model) reviewProjectMessage(id string) {
	if m.canSwitchSessionView(id) {
		m.setChatMode(id, true)
		return
	}
	m.openInbox()
}

// projectMessageRows are the card of an agent that writes to another project:
// what it wrote, and how far the user lets it. The message goes on by Mako and
// not the agent, so the terminal has no question to hand it to. key names the
// field for the reason, which keeps its text as the card takes in another
// message.
func projectMessageRows(m *model, id string, a *protocol.Approval, why *ggui.StateValue[string], key string) []ggui.Widget {
	r := readProjectMessage(a)
	allow := func(option string) func() {
		return func() {
			m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Option: option})
			m.clearInboxDeny(id, approvalDraft(a))
		}
	}
	deny := func() {
		denyWith(m, id, a, signal.Peek(why))
		m.clearInboxDeny(id, approvalDraft(a))
	}
	messages := make([]ggui.Widget, 0, len(r.Messages))
	for _, msg := range r.Messages {
		to := msg.To
		if msg.Name != "" {
			to = msg.Name + "  " + msg.To
		}
		if msg.Node != "" {
			to = Tf("%s on %s", to, msg.Node)
		}
		messages = append(messages, widget.Column(
			muted(widget.Text(Tf("To %s", to)).Size(12).NoWrap().Ellipsis()),
			toolBlock(msg.Text, false),
		).Gap(4).Stretch())
	}
	reason := ui.TextField(why).Placeholder(T("Tell the agent what to do instead")).Name(T("Why not")).OnSubmit(func(string) { deny() })
	reason = reason.Key(key)
	return []ggui.Widget{
		widget.Row(
			icon("send-horizontal").Size(16).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(Tf("Let this agent message project %s?", r.Project)).Size(13.5).Weight(ggui.WeightMedium)),
		).Gap(8).Align(widget.AlignCenter),
		widget.Box(widget.Scroll(widget.Column(messages...).Gap(8).Stretch())).MaxHeight(260),
		muted(widget.Text(T("The agents there can answer it. It cannot read, watch or stop them.")).Size(12.5)),
		widget.Wrap(
			ui.Tooltip(ui.Button(T("Allow for this session"), signal.Action(allow(""))), chordLabel("cmd+enter")),
			ui.Tooltip(ui.Button(T("Always allow"), signal.Action(allow(linkAllowAlways))).Outline(),
				Tf("Every agent of %s and %s can message the other, on all your computers", r.From, r.Project)),
		).Gap(8).RunGap(8).Align(widget.AlignCenter),
		widget.Row(
			widget.Expanded(m.bindKeymapTextField(reason, nil, nil)),
			ui.Tooltip(ui.Button(T("Deny"), signal.Action(deny)).Outline(), chordLabel("cmd+.")),
		).Gap(8).Align(widget.AlignCenter),
	}
}

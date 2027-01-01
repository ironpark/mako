package gui

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// linkAllowOnce is the option of a start's card that allows the one, and
// linkAllowSession the one that lets the session start more in that project.
const (
	linkAllowOnce    = "once"
	linkAllowSession = "session"
)

// projectStartRequest is what the card of a start in another project says: the
// two projects, and what would run where.
type projectStartRequest struct {
	Project  string `json:"project"`
	From     string `json:"from_project"`
	Node     string `json:"node"` // the one it runs on, when that is another
	Folder   string `json:"folder"`
	Agent    string `json:"agent"`
	Profile  string `json:"profile"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	Yolo     bool   `json:"yolo"`
	Sandbox  string `json:"sandbox"`
	Worktree bool   `json:"worktree"`
	Branch   string `json:"branch"`
	Base     string `json:"base"`
	Name     string `json:"name"`
	Task     string `json:"task"`
}

// readProjectStart reads the card of a, and reports whether it says what would
// run: one that does not can only be declined.
func readProjectStart(a *protocol.Approval) (r projectStartRequest, ok bool) {
	err := json.Unmarshal([]byte(a.GetInput()), &r)
	r.Project = cmp.Or(r.Project, a.GetDetail())
	return r, err == nil && strings.TrimSpace(r.Folder) != "" && strings.TrimSpace(r.Agent) != "" && strings.TrimSpace(r.Task) != ""
}

// facts are what the user goes by, each with its caption.
func (r projectStartRequest) facts() [][2]string {
	join := func(parts ...string) string {
		kept := parts[:0]
		for _, p := range parts {
			if p != "" {
				kept = append(kept, p)
			}
		}
		return strings.Join(kept, " · ")
	}
	var out [][2]string
	if r.Name != "" {
		out = append(out, [2]string{T("Name"), r.Name})
	}
	out = append(out, [][2]string{
		{T("Agent"), join(r.Agent, r.Profile, r.Model, r.Effort)},
		{T("Folder"), r.Folder},
	}...)
	if r.Node != "" {
		out = append(out, [2]string{T("Node"), r.Node})
	}
	if r.Worktree {
		from := ""
		if r.Base != "" {
			from = Tf("from %s", r.Base)
		}
		out = append(out, [2]string{T("Worktree"), join(T("A new one"), r.Branch, from)})
	}
	if r.Yolo {
		out = append(out, [2]string{T("YOLO"), T("Runs without asking you")})
	}
	if r.Sandbox != "" && r.Sandbox != agentspec.SandboxOff {
		out = append(out, [2]string{T("Sandboxed"), r.Sandbox})
	}
	return out
}

// reachesOutside reports whether a lets an agent into another project: its
// card is read before it is allowed, and the terminal knows nothing of it.
func reachesOutside(a *protocol.Approval) bool {
	return a.GetKind() == protocol.ToolProjectMessage || a.GetKind() == protocol.ToolProjectStart
}

// outsideRows are the card of an approval that reachesOutside. where tells the
// views that show one at the same time apart.
func outsideRows(m *model, id string, a *protocol.Approval, where string) []ggui.Widget {
	draft := approvalDraft(a)
	why, key := m.inboxDenyState(id, draft), where+":"+id+":"+draft
	if a.GetKind() == protocol.ToolProjectStart {
		return projectStartRows(m, id, a, why, key)
	}
	return projectMessageRows(m, id, a, why, key)
}

// projectStartRows are the card of an agent that would start one in another
// project: what runs there, on what, and how far the user lets it.
func projectStartRows(m *model, id string, a *protocol.Approval, why *ggui.StateValue[string], key string) []ggui.Widget {
	r, ok := readProjectStart(a)
	allow, deny := outsideAnswers(m, id, a, why)
	head := outsideHead("bot", Tf("Let this agent start another in project %s?", r.Project))
	if !ok {
		return []ggui.Widget{
			head, muted(widget.Text(T("Mako cannot read what it would start, so you can only deny it.")).Size(12.5)),
			outsideDeny(m, why, key, deny),
		}
	}
	facts := make([]ggui.Widget, 0, 6)
	for _, f := range r.facts() {
		facts = append(facts, widget.Row(
			widget.Box(muted(widget.Text(f[0]).Size(12).NoWrap())).Width(84),
			widget.Expanded(widget.Text(f[1]).Size(12.5).Selectable()),
		).Gap(8))
	}
	grantProject := r.Project
	if r.Node != "" {
		grantProject = strings.TrimSuffix(grantProject, " ("+r.Node+")")
	}
	return []ggui.Widget{
		head,
		widget.Column(facts...).Gap(4).Stretch(),
		widget.Box(widget.Scroll(toolBlock(r.Task, false))).MaxHeight(220),
		muted(widget.Text(T("It works there on this task, and the agent that starts it can read, message and stop it.")).Size(12.5)),
		widget.Wrap(
			ui.Tooltip(ui.Button(T("Allow once"), signal.Action(allow(linkAllowOnce))), chordLabel("cmd+enter")),
			ui.Button(T("Allow for this session"), signal.Action(allow(linkAllowSession))).Outline(),
			ui.Tooltip(ui.Button(T("Always allow"), signal.Action(allow(linkAllowAlways))).Outline(),
				Tf("Every agent of %s can start agents in %s, on all your computers", r.From, grantProject)),
		).Gap(8).RunGap(8).Align(widget.AlignCenter),
		outsideDeny(m, why, key, deny),
	}
}

func outsideHead(glyph, ask string) ggui.Widget {
	return widget.Row(
		icon(glyph).Size(16).Color(skin.DotWaiting),
		widget.Expanded(widget.Text(ask).Size(13.5).Weight(ggui.WeightMedium)),
	).Gap(8).Align(widget.AlignCenter)
}

// outsideAnswers are the answers to the card a: to allow it by an option, and
// to decline it with the reason in why.
func outsideAnswers(m *model, id string, a *protocol.Approval, why *ggui.StateValue[string]) (allow func(option string) func(), deny func()) {
	allow = func(option string) func() {
		return func() {
			m.answerApproval(id, &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, Option: option})
			m.clearInboxDeny(id, approvalDraft(a))
		}
	}
	deny = func() {
		denyWith(m, id, a, signal.Peek(why))
		m.clearInboxDeny(id, approvalDraft(a))
	}
	return allow, deny
}

// outsideDeny is the field for the reason, and the button to decline.
func outsideDeny(m *model, why *ggui.StateValue[string], key string, deny func()) ggui.Widget {
	reason := ui.TextField(why).Placeholder(T("Tell the agent what to do instead")).Name(T("Why not")).OnSubmit(func(string) { deny() }).Key(key)
	return widget.Row(
		widget.Expanded(m.bindKeymapTextField(reason, nil, nil)),
		ui.Tooltip(ui.Button(T("Deny"), signal.Action(deny)).Outline(), chordLabel("cmd+.")),
	).Gap(8).Align(widget.AlignCenter)
}

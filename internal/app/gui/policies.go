package gui

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// policiesState is what Settings ▸ Permissions shows of the permission
// policies of the daemon the window talks through: they live in its
// configuration directory, which need not be on this machine.
type policiesState struct {
	// Info is the policies of node's daemon; nil until they are read, and
	// while the window talks to no daemon or to one too old to keep any.
	Info    *ggui.StateValue[*protocol.Policies]
	Loading *ggui.StateValue[bool]
	// Busy says a save is in flight. Each change is made to the rules
	// Info holds, so none is made until the save before it is answered.
	Busy *ggui.StateValue[bool]
	Note *ggui.StateValue[string] // why the last request or rule failed; "" for none
	Old  *ggui.StateValue[bool]   // node's daemon is too old to keep policies
	// node is the node Info is of, or is asked of; "" for none. key is
	// node with its daemon's revision, which a daemon updated changes.
	// gen counts requests, so a reply to one that another outran, or that
	// was for another node, is dropped. UI goroutine only.
	node, key string
	gen       int
}

func newPoliciesState() *policiesState {
	return &policiesState{
		Info: ggui.State((*protocol.Policies)(nil)).WithEqual(func(a, b *protocol.Policies) bool {
			return proto.Equal(a, b)
		}),
		Loading: ggui.State(false),
		Busy:    ggui.State(false),
		Note:    ggui.State(""),
		Old:     ggui.State(false),
	}
}

// errPolicyNode refuses a request to a daemon other than the one the page
// shows the policies of.
var errPolicyNode = errors.New("the window now talks to another node")

// followPolicies keeps the page on the node the window talks to, as conn
// says: once it talks to another, to none, or to its daemon updated, what
// the page showed is dropped, along with any reply still to come, and the
// node's policies are asked for.
func (m *model) followPolicies(conn connState) {
	st := m.policies
	if st == nil {
		return
	}
	node, key := "", ""
	if conn.OK && conn.Self.GetId() != "" {
		node = conn.Self.GetId()
		key = node + "@" + strconv.FormatInt(conn.Self.GetRevision(), 10)
	}
	if key == st.key {
		return
	}
	st.node, st.key = node, key
	st.gen++
	signal.Set(st.Info, nil)
	signal.Set(st.Loading, false)
	signal.Set(st.Busy, false)
	signal.Set(st.Note, "")
	signal.Set(st.Old, node != "" && conn.Self.GetRevision() < protocol.RevisionPolicies)
	m.loadPolicies()
}

// loadPolicies asks the daemon for its policies, unless a save is in
// flight, whose reply holds them.
func (m *model) loadPolicies() {
	st := m.policies
	if st == nil || m.post == nil || st.node == "" || signal.Peek(st.Old) || signal.Peek(st.Busy) {
		return
	}
	st.gen++
	gen, node := st.gen, st.node
	signal.Set(st.Loading, true)
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Policies, error) {
		if c.Node().GetId() != node {
			return nil, errPolicyNode
		}
		return c.Policies(ctx)
	}, func(res *protocol.Policies, err error) {
		if gen != st.gen || node != st.node {
			return
		}
		signal.Set(st.Loading, false)
		if err != nil {
			signal.Set(st.Note, errorText(err))
			return
		}
		signal.Set(st.Note, "")
		signal.Set(st.Info, res)
	})
}

// savePolicyRules has the daemon take rules in place of its own; onOK runs
// once it did. It saves nothing while another save is in flight, nor
// before the node's rules were read, and only to the node they were read
// of.
func (m *model) savePolicyRules(rules []policy.Rule, onOK func()) {
	st := m.policies
	if st == nil || m.post == nil || st.node == "" || signal.Peek(st.Busy) || signal.Peek(st.Info) == nil {
		return
	}
	req := &protocol.SetPolicies{}
	for _, r := range rules {
		req.Rules = append(req.Rules, policy.RuleProto(r))
	}
	st.gen++
	gen, node := st.gen, st.node
	signal.Set(st.Busy, true)
	signal.Set(st.Loading, false)
	signal.Set(st.Note, "")
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Policies, error) {
		if c.Node().GetId() != node {
			return nil, errPolicyNode
		}
		return c.SetPolicies(ctx, req)
	}, func(res *protocol.Policies, err error) {
		if gen != st.gen || node != st.node {
			return
		}
		signal.Set(st.Busy, false)
		if err != nil {
			signal.Set(st.Note, errorText(err))
			return
		}
		signal.Set(st.Info, res)
		if onOK != nil {
			onOK()
		}
	})
}

// policyRuleError is why a rule cannot be saved, in the window's language.
func policyRuleError(err error) string {
	switch {
	case errors.Is(err, policy.ErrAction):
		return T("Choose whether the rule allows or denies.")
	case errors.Is(err, policy.ErrNoTool):
		return T("Name the rule's tool, or * for any tool.")
	case errors.Is(err, policy.ErrBlankAgent):
		return T("An agent's name cannot be blank.")
	case errors.Is(err, policy.ErrTooLong):
		return T("A field of this rule is too long.")
	case errors.Is(err, policy.ErrTooMany):
		return Tf("A node keeps at most %d rules.", policy.MaxRules)
	}
	return errorText(err)
}

// policyRules are the rules p carries.
func policyRules(p *protocol.Policies) []policy.Rule {
	rules := make([]policy.Rule, 0, len(p.GetRules()))
	for _, r := range p.GetRules() {
		rules = append(rules, policy.RuleFromProto(r))
	}
	return rules
}

// permissionSettings is what agents may do without asking: where they ask,
// the rules answered before they do, and what those decided.
func permissionSettings(m *model) ggui.Widget {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		m.followPolicies(m.sessions.conn())
		return nil
	})

	// Rule form state
	rName := ggui.State("")
	rAction := ggui.State(string(policy.ActionAllow))
	rTool := ggui.State("Bash")
	rPattern := ggui.State("")
	rAgents := ggui.State("")
	rMessage := ggui.State("")

	addRule := func() {
		var agents []string
		for a := range strings.SplitSeq(signal.Peek(rAgents), ",") {
			if a = strings.TrimSpace(a); a != "" {
				agents = append(agents, a)
			}
		}
		r := policy.Rule{
			Name:    signal.Peek(rName),
			Enabled: true,
			Action:  policy.Action(signal.Peek(rAction)),
			Agents:  agents,
			Tool:    signal.Peek(rTool),
			Pattern: signal.Peek(rPattern),
		}
		if r.Action == policy.ActionDeny {
			r.Message = signal.Peek(rMessage)
		}
		r = r.Normalized()
		if err := r.Validate(); err != nil {
			signal.Set(m.policies.Note, policyRuleError(err))
			return
		}
		next := append(policyRules(signal.Peek(m.policies.Info)), r)
		if len(next) > policy.MaxRules {
			signal.Set(m.policies.Note, policyRuleError(policy.ErrTooMany))
			return
		}
		m.savePolicyRules(next, func() {
			signal.Set(rName, "")
			signal.Set(rPattern, "")
			signal.Set(rMessage, "")
		})
	}

	rulesSection := ggui.Reactive(func() ggui.Widget {
		info := signal.Get(m.policies.Info)
		busy := signal.Get(m.policies.Busy)
		if signal.Get(m.policies.Old) {
			return card(widget.Box(warnLine("circle-slash", skin.DiffRemoved, T("The mako on this node is older and cannot do this. Update it there."))).Pad(14, 16))
		}
		if info == nil {
			connected := m.sessions.conn().OK
			loading := signal.Get(m.policies.Loading)
			msg := T("Loading policies…")
			if !connected {
				msg = T("Connect to this node's daemon to manage its policies.")
			} else if !loading {
				msg = T("Could not read this node's policies.")
			}
			rows := []ggui.Widget{widget.Box(widget.Row(
				widget.Expanded(muted(widget.Text(msg).Size(12.5))),
				ui.Button(T("Retry"), func(ggui.UI) { m.loadPolicies() }).Outline().Disabled(!connected || loading),
			).Gap(12).Align(widget.AlignCenter)).Pad(14, 16)}
			if note := signal.Get(m.policies.Note); note != "" {
				rows = append(rows, widget.Box(widget.Text(note).Size(12).Color(skin.DotDown)).Pad(0, 16, 12, 16))
			}
			return card(rows...)
		}
		list := policyRules(info)
		rows := []ggui.Widget{
			widget.Box(widget.Column(
				widget.Text(T("Permission rules")).Size(13.5).Weight(ggui.WeightSemibold),
				muted(widget.Text(T("Evaluated before approvals are shown across every agent. Deny rules always take precedence over allow rules.")).Size(12)),
			).Gap(2).Stretch()).Pad(12, 16),
		}
		if len(list) == 0 {
			rows = append(rows, widget.Box(muted(widget.Text(T("No permission rules configured yet.")).Size(12.5))).Pad(10, 16))
		}
		for i, item := range list {
			idx := i
			r := item
			col := pick(r.Action == policy.ActionAllow, skin.DotRunning, skin.DotDown)
			label := r.Name
			if label == "" {
				label = r.Tool
			}
			spec := r.Tool
			if r.Pattern != "" {
				spec += " · " + r.Pattern
			}
			if len(r.Agents) > 0 {
				spec += " · " + strings.Join(r.Agents, ", ")
			}
			lines := []ggui.Widget{
				widget.Text(label).Size(13).Weight(ggui.WeightMedium),
				muted(widget.Text(spec).Size(12).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()),
			}
			// What a deny rule tells the agent.
			if r.Action == policy.ActionDeny && r.Message != "" {
				lines = append(lines, muted(widget.Text(Tf("Tells the agent: %s", r.Message)).Size(12).NoWrap().Ellipsis()))
			}
			rows = append(rows, widget.Box(widget.Row(
				dot(pick(r.Enabled, col, skin.ExtraMuted)),
				widget.Box(widget.Text(pick(r.Action == policy.ActionAllow, T("Allow"), T("Deny"))).Size(11).Weight(ggui.WeightMedium).Color(col).NoWrap()).
					Fill(col.Alpha(0.14)).Radius(6).Pad(2, 7),
				widget.Expanded(widget.Column(lines...).Gap(2).Stretch()),
				ui.Button(pick(r.Enabled, T("Disable"), T("Enable")), func(turn ggui.UI) {
					cur := policyRules(turn.Peek(m.policies.Info))
					if idx < len(cur) {
						cur[idx].Enabled = !cur[idx].Enabled
						m.savePolicyRules(cur, nil)
					}
				}).Ghost().Pad(4, 8).Radius(6).Disabled(busy),
				ui.Tooltip(ui.ButtonWith(icon("x"), func(turn ggui.UI) {
					cur := policyRules(turn.Peek(m.policies.Info))
					if idx < len(cur) {
						m.savePolicyRules(slices.Delete(cur, idx, idx+1), nil)
					}
				}).Ghost().Pad(6).Radius(6).Name(T("Delete rule")).Disabled(busy), T("Delete rule")),
			).Gap(8).Align(widget.AlignCenter)).Pad(10, 16))
		}
		rows = append(rows, widget.Box(widget.Column(
			widget.Row(
				widget.Box(ui.Select(rAction).Options([]string{string(policy.ActionAllow), string(policy.ActionDeny)}).Format(func(v string) string {
					if v == string(policy.ActionDeny) {
						return T("Deny")
					}
					return T("Allow")
				}).Name(T("Action"))).Width(110),
				widget.Box(ui.TextField(rTool).Placeholder("Bash / Edit / *").Name(T("Tool"))).Width(140),
				widget.Expanded(ui.TextField(rPattern).Placeholder(T("Pattern glob (e.g. git status*, *--force*)")).Name(T("Pattern"))),
			).Gap(8).Align(widget.AlignCenter),
			ggui.Reactive(func() ggui.Widget {
				// What a deny tells the agent; an allow tells it nothing.
				if signal.Get(rAction) != string(policy.ActionDeny) {
					return widget.EmptyBox()
				}
				return ui.TextField(rMessage).Placeholder(T("What the agent is told when this rule denies a call (optional)")).Name(T("Deny message"))
			}),
			widget.Row(
				widget.Expanded(ui.TextField(rName).Placeholder(T("Rule name (optional)")).Name(T("Rule name"))),
				widget.Box(ui.TextField(rAgents).Placeholder(T("Agents (empty = all)")).Name(T("Agents"))).Width(180),
				ui.Button(pick(busy, T("Saving…"), T("Add rule")), signal.Action(addRule)).Disabled(busy),
			).Gap(8).Align(widget.AlignCenter),
			ggui.Reactive(func() ggui.Widget {
				if e := signal.Get(m.policies.Note); e != "" {
					return widget.Text(e).Size(12).Color(skin.DotDown)
				}
				return widget.EmptyBox()
			}),
		).Gap(8).Stretch()).Pad(12, 16))
		return card(rows...)
	})

	auditSection := ggui.Reactive(func() ggui.Widget {
		info := signal.Get(m.policies.Info)
		list, auditErr := info.GetDecisions(), info.GetDecisionsError()
		if len(list) == 0 && auditErr == "" {
			return widget.EmptyBox()
		}
		shown := list[:min(len(list), 12)]
		rows := make([]ggui.Widget, 0, len(shown)+2)
		rows = append(rows, widget.Box(widget.Row(
			widget.Expanded(widget.Text(T("Policy audit log")).Size(13).Weight(ggui.WeightSemibold)),
			ui.Button(T("Refresh"), func(ggui.UI) { m.loadPolicies() }).Ghost().Pad(4, 8).Radius(6).Disabled(signal.Get(m.policies.Busy) || signal.Get(m.policies.Loading)),
		).Align(widget.AlignCenter)).Pad(10, 16))
		if auditErr != "" {
			rows = append(rows, widget.Box(warnLine("circle-slash", skin.DiffRemoved, Tf("Could not read the audit log: %s", auditErr))).Pad(0, 16, 10, 16))
		}
		for _, e := range shown {
			col := pick(e.GetAction() == string(policy.ActionAllow), skin.DotRunning, skin.DotDown)
			ts := e.GetTime().AsTime().Local().Format("01-02 15:04:05")
			detail := strings.TrimSpace(e.GetAgent() + " · " + e.GetTool() + " " + firstLine(e.GetDetail()))
			rows = append(rows, widget.Box(widget.Row(
				dot(col),
				widget.Expanded(muted(widget.Text(detail).Size(12).NoWrap().Ellipsis())),
				muted(widget.Text(ts).Size(11.5).NoWrap()),
			).Gap(8).Align(widget.AlignCenter)).Pad(8, 16))
		}
		return section(T("History"), card(rows...))
	})

	return page(
		section(T("Asking you"), card(
			prefSwitch(m, T("Approve in the window"), T("While the window is open, agents that ask through mako ask for approvals here, in Chat and over the terminal, and for the secrets they need, typed in Chat and sealed for the agent's node. Otherwise they ask in their terminals, and cannot ask for secrets."),
				func(p *prefs) *bool { return &p.ApproveInApp }),
			row(T("Allow remote control"), T("Let CLI commands, agents, and paired mesh peers trigger window actions on this window while enabled, such as focusing a session, switching spaces, or zooming a pane."),
				ui.Switch(m.remoteControl, "").Name(T("Allow remote control"))),
		)),
		section(T("Rules"), rulesSection),
		auditSection,
		section(T("Set elsewhere"), ggui.View(signal.Derived(func() bool { return settingsHasPlugins(m) }), func(plugins bool) ggui.Widget {
			rows := []ggui.Widget{
				row(T("How an agent starts"), T("Its permission mode, its sandbox, and whether other agents and meta prompts may start it."), settingsLink(m, "agents")),
				row(T("What agents have in the browser"), T("Whether the tabs they open get your sign-ins and your extensions."), settingsLink(m, "browser")),
				row(T("Which devices may use this computer"), T("The computers and phones you have let in, and those asking to be."), settingsLink(m, "devices")),
			}
			if plugins {
				rows = append(rows, row(T("What a plugin may do"), T("Each asks for what it needs, and runs once you allow it."), settingsLink(m, pluginsSection)))
			}
			return card(rows...)
		})),
	)
}

// settingsLink opens the page that has section id, which it names.
func settingsLink(m *model, id string) ggui.Widget {
	page, _ := settingsPageOf(id)
	return ui.ButtonWith(widget.Row(widget.Text(T(page.label)).Size(13), icon("chevron-right").Size(14).Color(skin.Muted)).Gap(4).Align(widget.AlignCenter),
		func(ggui.UI) { m.settings.show(id, "") }).Outline().Name(Tf("Open %s", T(page.label)))
}

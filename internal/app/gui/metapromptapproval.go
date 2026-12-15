package gui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A meta prompt an agent proposes via save_meta_prompt arrives as an Approval
// with Kind == "meta_prompt", carrying the name, target scope ("user" or
// "project"), replace flag, and full content. Chat renders the approval card
// with scope/replace metadata and a diff against the existing file fetched
// from the session's daemon (supporting both local and remote nodes, as well
// as both user and project scopes). Clicking Allow sends DecisionAllow alone;
// the daemon performs the atomic write and (for project scope) records trust.

// metaPromptRequest is a parsed save_meta_prompt approval payload.
type metaPromptRequest struct {
	Name, Content string
	Scope         spec.Scope
	Replace       bool
	mp            *spec.MetaPrompt
	err           error
}

// readMetaPromptRequest parses and statically validates the approval payload.
func readMetaPromptRequest(a *protocol.Approval) metaPromptRequest {
	var in struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		Scope   string `json:"scope"`
		Replace bool   `json:"replace"`
	}
	r := metaPromptRequest{}
	if err := json.Unmarshal([]byte(a.GetInput()), &in); err != nil {
		r.err = fmt.Errorf("the request does not read: %w", err)
		return r
	}
	r.Name, r.Content, r.Replace = in.Name, in.Content, in.Replace
	scope := spec.Scope(strings.TrimSpace(in.Scope))
	if scope == "" {
		scope = spec.ScopeUser
	}
	if scope != spec.ScopeUser && scope != spec.ScopeProject {
		r.err = fmt.Errorf("unsupported scope %q (want %q or %q)", scope, spec.ScopeUser, spec.ScopeProject)
		return r
	}
	r.Scope = scope
	if !spec.ValidName(r.Name) || filepath.Base(r.Name) != r.Name {
		r.err = fmt.Errorf("%q is not a meta prompt's name", r.Name)
		return r
	}
	if r.mp, r.err = spec.ParseStatic(r.Name, []byte(r.Content)); r.err != nil {
		return r
	}
	return r
}

func (r metaPromptRequest) validate() error {
	return r.err
}

// saveMetaPromptApproval validates approval a and sends DecisionAllow (or
// DecisionDeny with the validation error). On DecisionAllow the daemon writes
// the file atomically, so session meta prompt caches are invalidated.
func (m *model) saveMetaPromptApproval(id string, a *protocol.Approval) {
	answer := m.answerMetaPrompt(a)
	m.answerApproval(id, answer)
	if answer.GetDecision() == protocol.DecisionAllow {
		m.invalidateSessionMetaPrompts()
	}
}

// answerMetaPrompt statically validates the approval payload and returns
// DecisionAllow (letting the daemon write atomically) or DecisionDeny.
func (m *model) answerMetaPrompt(a *protocol.Approval) *protocol.AnswerApproval {
	r := readMetaPromptRequest(a)
	if err := r.validate(); err != nil {
		return &protocol.AnswerApproval{
			ApprovalId: a.GetId(),
			Decision:   protocol.DecisionDeny,
			Message:    "the window could not save it: " + err.Error(),
		}
	}
	return &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow}
}

// readLocalUserMetaPrompt reads the local ~/.mako/meta-prompts/<name>.md as an
// offline-only fallback when no daemon link is available and the session is local.
func readLocalUserMetaPrompt(name string) *string {
	dir, err := config.MetaPromptsDir()
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, name+".md"))
	if err != nil {
		return nil
	}
	s := string(raw)
	return &s
}

// metaPromptApprovalCard renders the save_meta_prompt approval card at the
// foot of Chat, fetching existing content from the session's daemon so diffs
// are accurate for both local and remote nodes and for both user and project
// scopes.
func metaPromptApprovalCard(m *model, id string, a *protocol.Approval) ggui.Widget {
	r := readMetaPromptRequest(a)
	why := ggui.State("")
	deny := func() { denyWith(m, id, a, signal.Peek(why)) }

	oldContent := ggui.State[*string](nil)
	if r.err == nil && r.Replace {
		s, _ := m.session(id)
		if m != nil && m.link != nil && m.link.isLinked() {
			req := &protocol.ListMetaPrompts{
				NodeId:          m.remoteID(s.GetNodeId()),
				SessionId:       id,
				ProjectDir:      s.GetProject(),
				IncludeContent:  true,
				IncludeShadowed: true,
			}
			fetch(m, 8*time.Second, func(ctx context.Context, c *client.Client) (*protocol.MetaPrompts, error) {
				return c.ListMetaPrompts(ctx, req)
			}, func(res *protocol.MetaPrompts, err error) {
				if err != nil || res == nil {
					return
				}
				for _, it := range res.GetItems() {
					if it.GetName() == r.Name && it.GetScope() == string(r.Scope) && len(it.GetContent()) > 0 {
						prev := string(it.GetContent())
						signal.Set(oldContent, &prev)
						return
					}
				}
			})
		} else if r.Scope == spec.ScopeUser && (m == nil || m.remoteID(s.GetNodeId()) == "") {
			if prev := readLocalUserMetaPrompt(r.Name); prev != nil {
				signal.Set(oldContent, prev)
			}
		}
	}

	titleView := ggui.View(oldContent, func(old *string) ggui.Widget {
		title := Tf("Save the meta prompt //%s?", r.Name)
		switch {
		case r.Scope == spec.ScopeProject && r.Replace && spec.BuiltinMetaPrompt(r.Name) != nil && old == nil:
			title = Tf("Stand in for the built-in //%s in this project?", r.Name)
		case r.Scope == spec.ScopeProject && r.Replace:
			title = Tf("Replace the project meta prompt //%s?", r.Name)
		case r.Scope == spec.ScopeProject:
			title = Tf("Save the project meta prompt //%s?", r.Name)
		case r.Replace && old != nil:
			title = Tf("Replace your meta prompt //%s?", r.Name)
		case r.Replace && spec.BuiltinMetaPrompt(r.Name) != nil:
			title = Tf("Stand in for the built-in //%s?", r.Name)
		case r.Replace:
			title = Tf("Replace your meta prompt //%s?", r.Name)
		}
		return widget.Text(title).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()
	})

	head := []ggui.Widget{
		icon("file-text").Size(16).Color(skin.DotWaiting),
		widget.Expanded(titleView),
	}
	if r.Replace {
		head = append(head, pill(T("Replace"), skin.DotWaiting))
	}
	if r.mp != nil && r.mp.Mode == spec.ModeWorkflow {
		head = append(head, pill(T("Workflow"), skin.AccentBright))
	}
	switch r.Scope {
	case spec.ScopeProject:
		head = append(head, pill(T("Project"), skin.DotWaiting))
	case spec.ScopeUser:
		head = append(head, pill(T("User"), skin.DotDone))
	}
	rows := []ggui.Widget{widget.Row(head...).Gap(8).Align(widget.AlignCenter)}
	if r.mp != nil && r.mp.Description != "" {
		rows = append(rows, muted(widget.Text(r.mp.Description).Size(12.5)))
	}
	if r.mp != nil && len(r.mp.Tags) > 0 {
		chips := make([]ggui.Widget, len(r.mp.Tags))
		for i, tag := range r.mp.Tags {
			chips[i] = chip("#" + tag)
		}
		rows = append(rows, widget.Wrap(chips...).Gap(6).RunGap(6))
	}
	if a.GetDetail() != "" {
		rows = append(rows, widget.Text(a.GetDetail()).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted))
	}

	fileView := ggui.View(oldContent, func(old *string) ggui.Widget {
		if r.Replace && old != nil {
			return widget.Box(scrolled(editDiff(*old, r.Content))).MaxHeight(260)
		}
		return widget.Box(codeView(m, r.Name+".md", r.Content)).MaxHeight(260)
	})
	rows = append(rows, fileView)

	var buttons []ggui.Widget
	if r.err != nil {
		problem := Tf("It does not read: %s", r.err.Error())
		rows = append(rows, widget.Text(problem).Size(12.5).Color(uitheme.Destructive))
	} else {
		save := ui.Button(T("Save meta prompt"), func(ggui.UI) { m.saveMetaPromptApproval(id, a) })
		buttons = append(buttons, ui.Tooltip(save, chordLabel("cmd+enter")))
		footer := T("It is saved in your user meta prompts folder (~/.mako/meta-prompts), and called in Chat as // and its name.")
		if r.Scope == spec.ScopeProject {
			footer = T("It is saved in this project's .mako/meta-prompts folder and trusted automatically, and called in Chat as // and its name.")
		}
		rows = append(rows, muted(widget.Text(footer).Size(12)))
	}
	rows = append(rows,
		widget.Wrap(buttons...).Gap(8).RunGap(8).Align(widget.AlignCenter),
		widget.Row(
			widget.Expanded(m.bindKeymapTextField(
				ui.TextField(why).Placeholder(T("Tell the agent what to do instead")).Name(T("Why not")).OnSubmit(func(string) { deny() }),
				nil, nil,
			)),
			ui.Tooltip(ui.Button(T("Decline"), signal.Action(deny)).Outline(), chordLabel("cmd+.")),
		).Gap(8).Align(widget.AlignCenter),
	)
	return approvalFrame(widget.Column(rows...).Gap(10).Stretch())
}

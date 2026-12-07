package gui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A meta prompt an agent wrote (save_meta_prompt, as the built-in //meta asks)
// comes as an approval on its session, holding the file and its target scope
// (user or project). Chat's card shows the meta prompt (or, for a user-scope
// replace, what it changes in the user's local file), and the bar over the
// terminal sends the user there to read it first. The daemon checks conflicts,
// built-ins, and target scope before opening the approval and atomically writes
// the file upon DecisionAllow; this window statically validates the approval
// payload (JSON, scope, name, and v2 syntax) before allowing it.

// templateRequest is a meta prompt an agent asks to save, as this window reads
// it: the file, parsed statically; its target scope (user or project); why it
// does not read; and, for user scope, the window's existing file of the name
// (nil for none).
type templateRequest struct {
	Name, Content string
	Scope         spec.Scope
	Replace       bool
	mp            *spec.MetaPrompt
	err           error
	old           []byte
}

// readTemplateRequest reads the meta prompt approval a holds.
func readTemplateRequest(a *protocol.Approval) templateRequest {
	var in struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		Scope   string `json:"scope"`
		Replace bool   `json:"replace"`
	}
	r := templateRequest{}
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
	if r.Scope == spec.ScopeUser {
		if dir, err := config.MetaPromptsDir(); err == nil {
			r.old, _ = os.ReadFile(filepath.Join(dir, r.Name+".md"))
		}
	}
	return r
}

// validate reports whether r is valid and allowed to be saved by the daemon.
// The daemon enforces target-scope conflicts, built-in shadowing, and replace
// before opening the approval and atomically writes the file on allow.
func (r templateRequest) validate() error {
	return r.err
}

// saveTemplateApproval validates the meta prompt approval a of session id's
// agent asks for and answers it as answerTemplate says. Upon DecisionAllow the
// daemon writes the file atomically, so every composer invalidates its cached
// templates to pick up the saved file on the next read.
func (m *model) saveTemplateApproval(id string, a *protocol.Approval) {
	answer := m.answerTemplate(a)
	m.answerApproval(id, answer)
	if answer.GetDecision() == protocol.DecisionAllow {
		m.invalidateSessionTemplates()
	}
}

// answerTemplate validates the meta prompt approval a asks for, and returns the
// answer to it: allowed (so the daemon saves it atomically) when valid, or
// declined with why it could not be saved otherwise.
func (m *model) answerTemplate(a *protocol.Approval) *protocol.AnswerApproval {
	r := readTemplateRequest(a)
	if err := r.validate(); err != nil {
		return &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionDeny,
			Message: "the window could not save it: " + err.Error()}
	}
	return &protocol.AnswerApproval{ApprovalId: a.GetId(), Decision: protocol.DecisionAllow}
}

// templateApprovalCard is a meta prompt's approval at the foot of Chat: what
// it is called and takes, its scope (user or project), the file (or the change
// to the user's local copy), and the answers.
func templateApprovalCard(m *model, id string, a *protocol.Approval) ggui.Widget {
	r := readTemplateRequest(a)
	why := ggui.State("")
	deny := func() { denyWith(m, id, a, ggui.Peek(why)) }
	title := Tf("Save the template //%s?", r.Name)
	switch {
	case r.Scope == spec.ScopeProject && r.Replace && spec.BuiltinMetaPrompt(r.Name) != nil:
		title = Tf("Stand in for the built-in //%s in this project?", r.Name)
	case r.Scope == spec.ScopeProject && r.Replace:
		title = Tf("Replace the project template //%s?", r.Name)
	case r.Scope == spec.ScopeProject:
		title = Tf("Save the project template //%s?", r.Name)
	case r.Replace && r.old != nil:
		title = Tf("Replace your template //%s?", r.Name)
	case r.Replace && spec.BuiltinMetaPrompt(r.Name) != nil:
		title = Tf("Stand in for the built-in //%s?", r.Name)
	}
	head := []ggui.Widget{
		icon("file-text").Size(16).Color(skin.DotWaiting),
		widget.Expanded(widget.Text(title).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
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
	if a.GetDetail() != "" {
		rows = append(rows, widget.Text(a.GetDetail()).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted))
	}
	// The file is capped lower than a tool call's, as the generic card's
	// arguments are, so that the composer keeps its room under it.
	file := codeView(m, r.Name+".md", r.Content)
	if r.Scope == spec.ScopeUser && r.old != nil && r.Replace {
		file = scrolled(editDiff(string(r.old), r.Content))
	}
	rows = append(rows, widget.Box(file).MaxHeight(260))
	var buttons []ggui.Widget
	if r.err != nil {
		problem := Tf("It does not read: %s", r.err.Error())
		rows = append(rows, widget.Text(problem).Size(12.5).Color(uitheme.Destructive))
	} else {
		save := ui.Button(T("Save template"), func() { m.saveTemplateApproval(id, a) })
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
			widget.Expanded(ui.TextField(why).Placeholder(T("Tell the agent what to do instead")).Name(T("Why not")).OnSubmit(func(string) { deny() })),
			ui.Tooltip(ui.Button(T("Decline"), deny).Outline(), chordLabel("cmd+.")),
		).Gap(8).Align(widget.AlignCenter),
	)
	return approvalFrame(widget.Column(rows...).Gap(10).Stretch())
}

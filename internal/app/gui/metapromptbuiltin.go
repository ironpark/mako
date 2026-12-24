package gui

import (
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// A built-in meta prompt on Settings ▸ Automation ▸ Meta prompts is read-only: its line
// marks it built in, and its view shows its description, usage, tags, and
// source file, with Copy to edit creating a user-scoped override of the same
// name that stands in for it until deleted (metapromptsettings.go).

// builtinItem is a built-in meta prompt's line in the Settings list.
func builtinItem(m *model, pg *metaPromptPage, shown ggui.Readable[int], l builtinLine, inline bool) ggui.Widget {
	id, mp := l.ID, l.MP
	var marks []ggui.Widget
	if mp.Mode == spec.ModeWorkflow {
		marks = append(marks, badge(T("Workflow"), skin.Muted))
	}
	content := entry(widget.Text("//"+mp.Name).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis(), marks, func() string { return mp.Description })
	return pg.item(shown, id, content, mp.Name, inline, func() ggui.Widget {
		return widget.Column(builtinView(m, mp), widget.Row(copyBuiltinButton(pg, mp))).Gap(10).Stretch()
	})
}

// builtinTag marks a meta prompt as built in.
func builtinTag() ggui.Widget {
	return badge(T("Built in"), skin.Muted)
}

// scopeTag marks a user or project meta prompt scope in Settings.
func scopeTag(scope spec.Scope) ggui.Widget {
	switch scope {
	case spec.ScopeProject:
		return badge(T("Project"), skin.Muted)
	case spec.ScopeUser:
		return badge(T("Yours"), skin.Muted)
	default:
		return builtinTag()
	}
}

// builtinDetail is the built-in meta prompt shown beside the list.
func builtinDetail(m *model, pg *metaPromptPage, mp *spec.MetaPrompt) ggui.Widget {
	head := []ggui.Widget{
		widget.Text("//" + mp.Name).Size(16).Weight(ggui.WeightSemibold).NoWrap(),
		builtinTag(),
	}
	if mp.Mode == spec.ModeWorkflow {
		head = append(head, badge(T("Workflow"), skin.Muted))
	}
	head = append(head, widget.Spacer(), copyBuiltinButton(pg, mp))
	return detail(widget.Row(head...).Gap(10).Align(widget.AlignCenter), builtinView(m, mp))
}

func copyBuiltinButton(pg *metaPromptPage, mp *spec.MetaPrompt) ggui.Widget {
	return ui.Button(T("Copy to edit"), func(ggui.UI) { pg.copyBuiltin(mp) }).Outline()
}

// builtinView shows a built-in meta prompt's metadata and source.
func builtinView(m *model, mp *spec.MetaPrompt) ggui.Widget {
	var rows []ggui.Widget
	if mp.Description != "" {
		rows = append(rows, widget.Text(mp.Description).Size(13))
	}
	if len(mp.Tags) > 0 {
		chips := make([]ggui.Widget, len(mp.Tags))
		for i, tag := range mp.Tags {
			chips[i] = chip("#" + tag)
		}
		rows = append(rows, widget.Wrap(chips...).Gap(6).RunGap(6))
	}
	rows = append(rows,
		widget.Text(strings.TrimSpace("//"+mp.Name+" "+mp.Usage())).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted),
		muted(widget.Text(T("Your copy stands in for it until you delete it.")).Size(12)),
		codeView(m, mp.Name+".md", string(spec.BuiltinSource(mp.Name))),
	)
	return widget.Column(rows...).Gap(10).Stretch()
}

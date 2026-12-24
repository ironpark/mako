package gui

import (
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// A built-in meta prompt on Settings ▸ Automation ▸ Meta prompts is read-only: its line
// marks it built in, and its view shows its description, usage, tags, and
// source file, with Copy to edit creating a user-scoped override of the same
// name that stands in for it until deleted (metapromptsettings.go).

// builtinItem is a built-in meta prompt's line in the Settings list.
func builtinItem(m *model, pg *metaPromptPage, shown ggui.Readable[int], l builtinLine, inline bool) ggui.Widget {
	id, mp := l.ID, l.MP
	summary := strings.TrimSpace(mp.Description + "  " + mp.Usage())
	label := []ggui.Widget{
		icon("package").Size(15).Color(skin.Muted),
		widget.Text("//" + mp.Name).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
		builtinTag(),
		widget.Expanded(widget.Text(summary).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()),
	}
	if !inline {
		chosen := ggui.Map(shown, func(s int) bool { return s == id })
		return widget.Box(listItem(widget.Row(label...).Gap(10).Align(widget.AlignCenter), chosen,
			func() { signal.Set(pg.open, id) }, Tf("%s meta prompt", mp.Name))).Pad(4, 8)
	}
	isOpen := ggui.Map(pg.open, func(o int) bool { return o == id })
	head := ui.ButtonWith(widget.Row(append(label, chevron(isOpen, 13, skin.ExtraMuted))...).Gap(10).Align(widget.AlignCenter),
		func(turn ggui.UI) { turn.Set(pg.open, pick(turn.Peek(pg.open) == id, 0, id)) }).
		Ghost().Pad(8, 10).Radius(7).Name(Tf("%s meta prompt", mp.Name))
	return widget.Box(widget.Column(
		head,
		reveal(isOpen, func() ggui.Widget { return widget.Padding(builtinView(m, pg, mp), 6, 10, 10, 35) }),
	).Stretch()).Pad(4, 8)
}

// builtinTag marks a meta prompt as built in.
func builtinTag() ggui.Widget {
	return widget.Box(widget.Text(T("Built in")).Size(10.5).Color(skin.Muted).NoWrap()).
		Pad(1, 6).Border(1, skin.Border).Radius(4)
}

// scopeTag marks a user or project meta prompt scope in Settings.
func scopeTag(scope spec.Scope) ggui.Widget {
	switch scope {
	case spec.ScopeProject:
		return pill(T("Project"), skin.DotWaiting)
	case spec.ScopeUser:
		return pill(T("User"), skin.DotDone)
	default:
		return builtinTag()
	}
}

// builtinDetail is the built-in meta prompt shown beside the list.
func builtinDetail(m *model, pg *metaPromptPage, mp *spec.MetaPrompt) ggui.Widget {
	head := []ggui.Widget{
		icon("package").Size(18).Color(skin.Muted),
		widget.Text("//" + mp.Name).Size(16).Weight(ggui.WeightSemibold).NoWrap(),
		builtinTag(),
	}
	if mp.Mode == spec.ModeWorkflow {
		head = append(head, pill(T("Workflow"), skin.AccentBright))
	}
	return detailCard(widget.Row(head...).Gap(10).Align(widget.AlignCenter), builtinView(m, pg, mp))
}

// builtinView shows a built-in meta prompt's metadata, source, and Copy to edit.
func builtinView(m *model, pg *metaPromptPage, mp *spec.MetaPrompt) ggui.Widget {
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
		muted(widget.Text(T("Built in to mako. Copy it to edit it: your copy, a meta prompt file of the same name, stands in for it until you delete it.")).Size(12)),
		codeView(m, mp.Name+".md", string(spec.BuiltinSource(mp.Name))),
		widget.Row(ui.Button(T("Copy to edit"), func(ggui.UI) { pg.copyBuiltin(mp) })).Gap(8),
	)
	return widget.Column(rows...).Gap(10).Stretch()
}

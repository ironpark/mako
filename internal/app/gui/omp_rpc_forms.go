package gui

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type ompFormDraft struct {
	field *protocol.OMPFormField
	read  func() (any, error)
	issue ggui.Binding[string]
}

func ompFormApprovalCard(m *model, id string, a *protocol.Approval) ggui.Widget {
	form := a.GetOmpForm()
	var rows []ggui.Widget
	var drafts []ompFormDraft
	for _, block := range form.GetBlocks() {
		switch content := block.GetContent().(type) {
		case *protocol.OMPFormBlock_Text:
			rows = append(rows, muted(widget.Text(content.Text).Size(12.5).Selectable()))
		case *protocol.OMPFormBlock_Field:
			row, draft := ompFormInput(m, content.Field, a.GetId()+":"+content.Field.GetName())
			rows = append(rows, row)
			drafts = append(drafts, draft)
		}
	}
	issue := ggui.State("")
	submit := func() {
		data := make(map[string]json.RawMessage, len(drafts))
		ok := true
		signal.Set(issue, "")
		for _, draft := range drafts {
			value, err := draft.read()
			var raw json.RawMessage
			if err == nil && value != nil {
				raw, err = json.Marshal(value)
			}
			if err == nil {
				err = ompview.ValidateFormValue(draft.field, raw)
			}
			if err != nil {
				signal.Set(draft.issue, T(err.Error()))
				ok = false
				continue
			}
			signal.Set(draft.issue, "")
			if raw != nil {
				data[draft.field.GetName()] = raw
			}
		}
		if !ok {
			signal.Set(issue, T("Check the highlighted answers."))
			return
		}
		payload, err := json.Marshal(data)
		if err == nil {
			_, err = ompview.DecodeFormAnswer(form, payload)
		}
		if err != nil {
			signal.Set(issue, T(err.Error()))
			return
		}
		m.answerApproval(id, &protocol.AnswerApproval{
			ApprovalId: a.GetId(), Decision: protocol.DecisionAllow, OmpFormData: payload,
		})
	}
	return approvalFrame(widget.Column(
		widget.Row(icon("message-square").Size(16).Color(skin.DotWaiting),
			widget.Text(T("The agent asks")).Size(13.5).Weight(ggui.WeightMedium)).Gap(8).Align(widget.AlignCenter),
		widget.Box(widget.HugY(skin.Scroll(widget.Column(rows...).Gap(12).Stretch()))).MaxHeight(360),
		ompFormIssue(issue),
		widget.Wrap(ui.Button(T("Submit answers"), signal.Action(submit)), ui.Button(T("Decline"), signal.Action(m.decide(id, a, protocol.DecisionDeny))).Outline()).Gap(8).RunGap(8),
	).Gap(10).Stretch())
}

func ompFormIssue(issue ggui.Readable[string]) ggui.Widget {
	return ggui.View(issue, func(text string) ggui.Widget {
		if text == "" {
			return widget.EmptyBox()
		}
		return widget.Text(text).Size(12).Color(skin.DotDown)
	})
}

func ompFormInput(m *model, field *protocol.OMPFormField, key string) (ggui.Widget, ompFormDraft) {
	label := field.GetLabel()
	if field.GetRequired() {
		label = Tf("%s (required)", label)
	}
	issue := ggui.State("")
	var ctrl ggui.Widget
	var read func() (any, error)
	switch field.GetKind() {
	case protocol.OMPFormField_KIND_RADIO, protocol.OMPFormField_KIND_CHECKBOX, protocol.OMPFormField_KIND_SELECT:
		ctrl, read = ompFormChoice(m, field, label, key)
	default:
		input := ggui.State(field.GetInitial())
		text := m.bindKeymapTextField(ui.TextField(input).Key(key).Name(label).Placeholder(field.GetPlaceholder()), nil, nil)
		if field.GetKind() == protocol.OMPFormField_KIND_TEXTAREA {
			text.Lines(int(field.GetRows()))
		}
		ctrl = text
		read = func() (any, error) { return ompview.FormTextValue(field, signal.Peek(input)) }
	}
	return ui.Field(label, ctrl).BindError(issue),
		ompFormDraft{field: field, read: read, issue: issue}
}

func ompFormChoice(m *model, field *protocol.OMPFormField, label, key string) (ggui.Widget, func() (any, error)) {
	options := field.GetOptions()
	if field.GetMultiple() || field.GetKind() == protocol.OMPFormField_KIND_CHECKBOX {
		return ompFormChecks(m, field, label, key)
	}
	const noChoice, otherChoice = -1, -2
	initial := noChoice
	indices := make([]int, 0, len(options)+1)
	if !field.GetRequired() {
		indices = append(indices, noChoice)
	}
	for i, option := range options {
		indices = append(indices, i)
		if option.GetSelected() {
			initial = i
		}
	}
	if field.GetOther() {
		indices = append(indices, otherChoice)
	}
	pick := ggui.State(initial)
	format := func(i int) string {
		switch i {
		case noChoice:
			return T("No selection")
		case otherChoice:
			return T("Other")
		default:
			if text := options[i].GetLabel(); text != "" {
				return text
			}
			return T("Empty option")
		}
	}
	disabled := func(i int) bool { return i >= 0 && options[i].GetDisabled() }
	var control ggui.Widget
	if field.GetKind() == protocol.OMPFormField_KIND_SELECT {
		control = ui.Select(pick).Options(indices).Format(format).Name(label).DisabledOption(disabled).Placeholder(T("Choose an option")).Key(key)
	} else {
		var radios []ggui.Widget
		if !slices.ContainsFunc(indices, disabled) {
			control = ui.Radios(pick).Options(indices).Format(format).Name(label).Key(key)
		} else {
			radios = make([]ggui.Widget, 0, len(indices))
			for _, i := range indices {
				radios = append(radios, ui.Radio(pick, i, format(i)).Name(label+": "+format(i)).Disabled(disabled(i)).Key(fmt.Sprintf("%s:%d", key, i)))
			}
			control = widget.Column(radios...).Gap(5).Stretch()
		}
	}
	other := ggui.State("")
	if field.GetOther() {
		control = widget.Column(control, ggui.If(ggui.Map(pick, func(i int) bool { return i == otherChoice }), func() ggui.Widget {
			return ompFormOtherInput(m, other, label, key)
		})).Gap(5).Stretch()
	}
	return control, func() (any, error) {
		switch i := signal.Peek(pick); i {
		case noChoice:
			return nil, nil
		case otherChoice:
			return ompFormOtherValue(options, signal.Peek(other))
		default:
			return options[i].GetValue(), nil
		}
	}
}

func ompFormChecks(m *model, field *protocol.OMPFormField, label, key string) (ggui.Widget, func() (any, error)) {
	options := field.GetOptions()
	checks := make([]ggui.Binding[bool], len(options))
	rows := make([]ggui.Widget, 0, len(options)+2)
	for i, option := range options {
		check := ggui.State(option.GetSelected())
		checks[i] = check
		rows = append(rows, ui.Checkbox(check, option.GetLabel()).Name(label+": "+option.GetLabel()).Disabled(option.GetDisabled()).Key(fmt.Sprintf("%s:%d", key, i)))
	}
	otherOn, other := ggui.State(false), ggui.State("")
	if field.GetOther() {
		rows = append(rows, ui.Checkbox(otherOn, T("Other")).Name(label+": "+T("Other")).Key(key+":other"),
			ggui.If(otherOn, func() ggui.Widget { return ompFormOtherInput(m, other, label, key) }))
	}
	return widget.Column(rows...).Gap(5).Stretch(), func() (any, error) {
		var values []string
		for i, option := range options {
			if !option.GetDisabled() && signal.Peek(checks[i]) {
				values = append(values, option.GetValue())
			}
		}
		if field.GetOther() && signal.Peek(otherOn) {
			value, err := ompFormOtherValue(options, signal.Peek(other))
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		if len(values) == 0 {
			return nil, nil
		}
		if !field.GetMultiple() {
			return values[0], nil
		}
		return values, nil
	}
}

func ompFormOtherInput(m *model, other ggui.Binding[string], label, key string) ggui.Widget {
	return m.bindKeymapTextField(ui.TextField(other).Name(label+": "+T("Other")).Placeholder(T("Answer in your own words")).Key(key+":other-text"), nil, nil)
}

func ompFormOtherValue(options []*protocol.OMPFormOption, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("enter an answer for Other")
	}
	if slices.ContainsFunc(options, func(option *protocol.OMPFormOption) bool { return option.GetValue() == text }) {
		return "", errors.New("choose the matching option instead")
	}
	return text, nil
}

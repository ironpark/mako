package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	"github.com/ironpark/ggrep/regexp"
	"golang.org/x/net/html"

	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	maxOMPFormHTML    = 128 << 10
	maxOMPFormFields  = 64
	maxOMPFormBlocks  = 256
	maxOMPFormOptions = 256
)

func validateOMPFormReply(form *protocol.OMPForm, payload []byte) error {
	_, err := ompview.DecodeFormAnswer(form, payload)
	return err
}

func (b *ompRPCBridge) handleOMPForm(ev omprpc.FormUiRequest) {
	form, err := parseOMPForm(ev.HTML)
	if err != nil {
		b.session.PostNotice("OMP", "Cannot show this form: "+truncateUTF8(err.Error(), 300))
		b.rejectDialog(ev.ID)
		return
	}
	b.runDialog(ev.ID, ev.Timeout, &protocol.Approval{Tool: "OMP form", OmpForm: form}, func(reply *protocol.AnswerApproval) omprpc.RpcInboundVariant {
		if reply.GetDecision() != protocol.DecisionAllow {
			return nil
		}
		data, err := ompview.DecodeFormAnswer(form, reply.GetOmpFormData())
		if err != nil {
			return nil
		}
		return omprpc.DataUiResponse{ID: ev.ID, Data: data}
	})
}

func (b *ompRPCBridge) handleOMPTextDialog(id string, timeout *int64, field *protocol.OMPFormField) {
	if len(field.GetInitial())+len(field.GetLabel())+len(field.GetPlaceholder()) > maxOMPFormHTML {
		b.rejectDialog(id)
		return
	}
	field.Name = "value"
	form := &protocol.OMPForm{Blocks: []*protocol.OMPFormBlock{ompFieldBlock(field)}}
	b.runDialog(id, timeout, &protocol.Approval{Tool: field.GetLabel(), OmpForm: form}, func(reply *protocol.AnswerApproval) omprpc.RpcInboundVariant {
		if reply.GetDecision() != protocol.DecisionAllow {
			return nil
		}
		data, err := ompview.DecodeFormAnswer(form, reply.GetOmpFormData())
		if err != nil {
			return nil
		}
		var text string
		if value, ok := data[field.GetName()]; ok {
			if err := json.Unmarshal(value, &text); err != nil {
				return nil
			}
		}
		return omprpc.ValueUiResponse{ID: id, Value: text}
	})
}

func ompFieldBlock(field *protocol.OMPFormField) *protocol.OMPFormBlock {
	return &protocol.OMPFormBlock{Content: &protocol.OMPFormBlock_Field{Field: field}}
}

type ompFormBuilder struct {
	form    protocol.OMPForm
	fields  map[string]*protocol.OMPFormField
	hidden  map[string]string
	labels  map[string]*html.Node
	ids     map[string]*html.Node
	plain   map[*html.Node]string
	text    strings.Builder
	caption string
	options int
	budget  int
}

func parseOMPForm(source string) (*protocol.OMPForm, error) {
	if len(source) > maxOMPFormHTML {
		return nil, errors.New("the form is too large")
	}
	if !utf8.ValidString(source) {
		return nil, errors.New("the form is not valid UTF-8")
	}
	doc, err := html.Parse(strings.NewReader(source))
	if err != nil {
		return nil, errors.New("the HTML could not be parsed")
	}
	var form *html.Node
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode || n.Namespace != "" || n.Data != "form" {
			continue
		}
		if form != nil {
			return nil, errors.New("expected one HTML form")
		}
		form = n
	}
	if form == nil {
		return nil, errors.New("expected one HTML form")
	}
	b := ompFormBuilder{
		fields: make(map[string]*protocol.OMPFormField), hidden: make(map[string]string),
		labels: make(map[string]*html.Node), ids: make(map[string]*html.Node),
		plain: make(map[*html.Node]string), budget: maxOMPFormHTML,
	}
	for n := range form.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		if ompHasAttr(n, "style") {
			return nil, errors.New("custom form styling is not supported")
		}
		if id := ompAttr(n, "id"); id != "" && b.ids[id] == nil {
			b.ids[id] = n
		}
		if target := ompAttr(n, "for"); n.Data == "label" && target != "" && b.labels[target] == nil {
			b.labels[target] = n
		}
	}
	for child := form.FirstChild; child != nil; child = child.NextSibling {
		if err := b.walk(child, ""); err != nil {
			return nil, err
		}
	}
	if err := b.flush(); err != nil {
		return nil, err
	}
	if len(b.form.Blocks) > maxOMPFormBlocks {
		return nil, errors.New("the form has too much content")
	}
	if len(b.fields) == 0 && len(b.hidden) == 0 {
		return nil, errors.New("the form has no named controls")
	}
	for _, block := range b.form.Blocks {
		if field := block.GetField(); field != nil {
			if err := b.finishChoices(field); err != nil {
				return nil, err
			}
		}
	}
	return &b.form, nil
}

func (b *ompFormBuilder) walk(n *html.Node, legend string) error {
	switch n.Type {
	case html.TextNode:
		b.text.WriteString(n.Data)
		return nil
	case html.ElementNode:
	default:
		return nil
	}
	if n.Namespace != "" || ompHasAttr(n, "hidden") {
		return errors.New("unsupported embedded or hidden content")
	}
	block := false
	switch n.Data {
	case "input", "textarea", "select":
		return b.control(n, legend)
	case "label":
		if ompContainsControl(n) {
			for child := range n.Descendants() {
				if ompControl(child) {
					if err := b.walk(child, legend); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if target := b.ids[ompAttr(n, "for")]; target != nil && ompControl(target) {
			return nil
		}
	case "fieldset":
		if ompHasAttr(n, "disabled") {
			return errors.New("disabled fieldsets are not supported")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == "legend" {
				legend = b.plainText(c)
				break
			}
		}
		block = true
	case "br":
		b.text.WriteByte('\n')
		return nil
	case "hr":
		return b.flush()
	case "pre":
		if ompContainsControl(n) {
			return errors.New("preformatted content contains a form control")
		}
		if err := b.flush(); err != nil {
			return err
		}
		return b.prose(strings.TrimSpace(ompStaticText(n)))
	case "img":
		if alt := strings.TrimSpace(ompAttr(n, "alt")); alt != "" {
			b.text.WriteString(alt)
			return nil
		}
		return errors.New("images without a text alternative are not supported")
	case "button":
		return nil // native form supplies its own submit and decline buttons
	case "p", "div", "section", "article", "header", "footer", "address", "aside", "details", "summary", "main", "nav", "legend",
		"blockquote", "figure", "figcaption", "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "li", "dl", "dt", "dd",
		"table", "caption", "thead", "tbody", "tfoot", "tr", "th", "td":
		block = true
	case "span", "a", "b", "strong", "em", "i", "code", "kbd", "samp", "tt", "small", "big", "sup", "sub", "s", "u", "mark", "del", "ins", "abbr", "cite", "q", "time", "var", "wbr":
	default:
		return fmt.Errorf("unsupported form element <%s>", n.Data)
	}
	if block {
		if err := b.flush(); err != nil {
			return err
		}
	}
	start := len(b.form.Blocks)
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if err := b.walk(child, legend); err != nil {
			return err
		}
	}
	if block {
		if err := b.flush(); err != nil {
			return err
		}
	}
	if n.Data == "fieldset" && len(b.form.Blocks) != start {
		b.caption = ""
	}
	return nil
}

func (b *ompFormBuilder) charge(parts ...string) error {
	for _, part := range parts {
		if len(part) > b.budget {
			b.budget = 0
			return errors.New("the form has too much content")
		}
		b.budget -= len(part)
	}
	return nil
}

func (b *ompFormBuilder) plainText(n *html.Node) string {
	if text, ok := b.plain[n]; ok {
		return text
	}
	text := ompPlain(n)
	b.plain[n] = text
	return text
}

func (b *ompFormBuilder) flush() error {
	if b.text.Len() == 0 {
		return nil
	}
	text := ompFormPlain(b.text.String())
	b.text.Reset()
	return b.prose(text)
}

func (b *ompFormBuilder) prose(text string) error {
	if text == "" {
		return nil
	}
	if len(b.form.Blocks) >= maxOMPFormBlocks {
		return errors.New("the form has too much content")
	}
	if err := b.charge(text); err != nil {
		return err
	}
	b.form.Blocks = append(b.form.Blocks, &protocol.OMPFormBlock{Content: &protocol.OMPFormBlock_Text{Text: text}})
	b.caption = text
	return nil
}

func (b *ompFormBuilder) control(n *html.Node, legend string) error {
	name := ompAttr(n, "name")
	kind := protocol.OMPFormField_KIND_TEXT
	if n.Data == "input" {
		switch strings.ToLower(ompAttr(n, "type")) {
		case "hidden":
			if name != "" {
				b.hidden[name] = ompAttr(n, "value")
			}
			return nil
		case "button", "submit", "reset":
			return nil
		case "", "text", "search", "tel", "date", "month", "week", "time", "datetime-local":
		case "number", "range":
			kind = protocol.OMPFormField_KIND_NUMBER
		case "email":
			kind = protocol.OMPFormField_KIND_EMAIL
		case "url":
			kind = protocol.OMPFormField_KIND_URL
		case "radio":
			kind = protocol.OMPFormField_KIND_RADIO
		case "checkbox":
			kind = protocol.OMPFormField_KIND_CHECKBOX
		default:
			return errors.New("unsupported form input type")
		}
	} else if n.Data == "textarea" {
		kind = protocol.OMPFormField_KIND_TEXTAREA
	} else {
		kind = protocol.OMPFormField_KIND_SELECT
	}
	if name == "" {
		return errors.New("form controls must have names")
	}
	if strings.TrimSpace(name) == "" || ompHasAttr(n, "form") || ompHasAttr(n, "readonly") || ompHasAttr(n, "list") {
		return errors.New("unsupported form control attributes")
	}
	if err := b.flush(); err != nil {
		return err
	}
	label, err := b.controlLabel(n)
	if err != nil {
		return err
	}
	field := &protocol.OMPFormField{Name: name, Kind: kind, Required: ompHasAttr(n, "required")}
	switch kind {
	case protocol.OMPFormField_KIND_RADIO, protocol.OMPFormField_KIND_CHECKBOX:
		value, ok := ompAttribute(n, "value")
		if !ok {
			value = "on"
		}
		option := &protocol.OMPFormOption{Value: value, Label: label, Selected: ompHasAttr(n, "checked"), Disabled: ompHasAttr(n, "disabled")}
		if option.Label == "" {
			option.Label = firstOMPFormText(ompFormPlain(value), ompFormPlain(name))
		}
		if old := b.fields[name]; old != nil {
			if old.GetKind() != kind {
				return errors.New("different controls share the same name")
			}
			old.Required = old.Required || field.Required
			return b.addOption(old, option)
		}
		field.Label = firstOMPFormText(b.caption, legend, strings.NewReplacer("_", " ", "-", " ").Replace(name))
		if err := b.addOption(field, option); err != nil {
			return err
		}
	case protocol.OMPFormField_KIND_SELECT:
		if ompHasAttr(n, "disabled") {
			return errors.New("a disabled select is not supported")
		}
		field.Label = label
		field.Multiple = ompHasAttr(n, "multiple")
		if err := b.selectOptions(field, n); err != nil {
			return err
		}
	default:
		if ompHasAttr(n, "disabled") {
			return errors.New("a disabled text control is not supported")
		}
		field.Label = label
		field.Initial = ompAttr(n, "value")
		field.Placeholder = ompFormPlain(ompAttr(n, "placeholder"))
		field.Rows = 1
		if kind == protocol.OMPFormField_KIND_TEXTAREA {
			field.Initial = ompStaticText(n)
			rows := ompUintAttr(n, "rows")
			field.Rows = 4
			if rows != nil && *rows != 0 {
				field.Rows = min(*rows, 12)
			}
		} else {
			field.Pattern = ompAttr(n, "pattern")
			if field.Pattern != "" {
				if _, err := ompview.CompileFormPattern(field.Pattern); err != nil {
					return errors.New("unsupported form pattern")
				}
			}
		}
		if kind == protocol.OMPFormField_KIND_NUMBER {
			field.Min, field.Max = ompFloatAttr(n, "min"), ompFloatAttr(n, "max")
			if field.Min != nil && field.Max != nil && *field.Min > *field.Max {
				return errors.New("the form's numeric bounds conflict")
			}
		}
		field.MinLength, field.MaxLength = ompUintAttr(n, "minlength"), ompUintAttr(n, "maxlength")
		if field.MinLength != nil && field.MaxLength != nil && *field.MinLength > *field.MaxLength {
			return errors.New("the form's text length bounds conflict")
		}
	}
	if b.fields[name] != nil {
		return errors.New("different controls share the same name")
	}
	if len(b.fields) >= maxOMPFormFields {
		return errors.New("the form has too many fields")
	}
	if len(b.form.Blocks) >= maxOMPFormBlocks {
		return errors.New("the form has too much content")
	}
	field.Label = firstOMPFormText(field.Label, b.caption, legend, strings.NewReplacer("_", " ", "-", " ").Replace(name))
	if err := b.charge(field.Name, field.Label, field.Initial, field.Placeholder, field.Pattern); err != nil {
		return err
	}
	b.fields[name] = field
	b.form.Blocks = append(b.form.Blocks, ompFieldBlock(field))
	b.caption = ""
	return nil
}

func (b *ompFormBuilder) addOption(field *protocol.OMPFormField, option *protocol.OMPFormOption) error {
	if b.options >= maxOMPFormOptions {
		return errors.New("the form has too many options")
	}
	for _, old := range field.Options {
		if old.GetValue() == option.GetValue() {
			return errors.New("a choice repeats an option value")
		}
	}
	if err := b.charge(option.Value, option.Label); err != nil {
		return err
	}
	field.Options = append(field.Options, option)
	b.options++
	return nil
}

func (b *ompFormBuilder) selectOptions(field *protocol.OMPFormField, n *html.Node) error {
	for child := range n.Descendants() {
		if child.Type != html.ElementNode {
			continue
		}
		if ompHasAttr(child, "hidden") || child.Namespace != "" {
			return errors.New("unsupported select option")
		}
		switch child.Data {
		case "optgroup":
			if ompHasAttr(child, "disabled") {
				return errors.New("disabled option groups are not supported")
			}
		case "option":
			text := b.plainText(child)
			value, ok := ompAttribute(child, "value")
			if !ok {
				value = text
			}
			option := &protocol.OMPFormOption{Value: value, Label: firstOMPFormText(text, ompFormPlain(value)), Selected: ompHasAttr(child, "selected"), Disabled: ompHasAttr(child, "disabled")}
			if err := b.addOption(field, option); err != nil {
				return err
			}
		default:
			return errors.New("unsupported select content")
		}
	}
	if len(field.Options) == 0 {
		return errors.New("a select has no options")
	}
	return nil
}

var ompOtherLabel = regexp.MustCompile(`(?i)^other\b`)

func (b *ompFormBuilder) finishChoices(field *protocol.OMPFormField) error {
	if len(field.Options) == 0 {
		return nil
	}
	multiple := field.Multiple || field.Kind == protocol.OMPFormField_KIND_CHECKBOX
	field.Multiple = len(field.Options) > 1 && multiple
	field.Other = len(field.Options) > 1 && field.Kind != protocol.OMPFormField_KIND_SELECT
	marked, selected := false, false
	var first *protocol.OMPFormOption
	for _, option := range field.Options {
		marked = marked || option.Selected
		if option.Disabled || !field.Multiple && selected {
			option.Selected = false
		}
		if !option.Disabled && first == nil {
			first = option
		}
		selected = selected || option.Selected
		if ompOtherLabel.MatchString(option.GetLabel()) {
			field.Other = false
		}
	}
	if field.Kind == protocol.OMPFormField_KIND_SELECT && !multiple && !marked && first != nil {
		first.Selected = true
	}
	if field.Other && field.Multiple && strings.TrimSpace(b.hidden[field.Name]) != "" {
		// OMP treats an unmatched same-name hidden value inside the array as
		// an HTML form echo, so some free-text answers would silently vanish.
		value := b.hidden[field.Name]
		for _, option := range field.Options {
			if option.Value == value {
				return nil
			}
		}
		return errors.New("a choice with Other shares a hidden control's name")
	}
	return nil
}

func (b *ompFormBuilder) controlLabel(n *html.Node) (string, error) {
	var refs []string
	var seen map[string]struct{}
	var labelBytes int
	for id := range strings.FieldsSeq(ompAttr(n, "aria-labelledby")) {
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		node := b.ids[id]
		if node == nil {
			continue
		}
		text := b.plainText(node)
		if text == "" {
			continue
		}
		if len(refs) > 0 {
			labelBytes++
		}
		labelBytes += len(text)
		if labelBytes > b.budget {
			return "", errors.New("the form has too much content")
		}
		refs = append(refs, text)
	}
	if len(refs) > 0 {
		return strings.Join(refs, " "), nil
	}
	if text := ompFormPlain(ompAttr(n, "aria-label")); text != "" {
		return text, nil
	}
	if label := b.labels[ompAttr(n, "id")]; label != nil {
		if text := b.plainText(label); text != "" {
			return text, nil
		}
	}
	for node := n.Parent; node != nil && node.Data != "form"; node = node.Parent {
		if node.Data == "label" {
			if text := b.plainText(node); text != "" {
				return text, nil
			}
			break
		}
	}
	return ompFormPlain(ompAttr(n, "title")), nil
}

func firstOMPFormText(parts ...string) string {
	for _, part := range parts {
		if part != "" {
			return part
		}
	}
	return ""
}

func ompFormPlain(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

func ompPlain(n *html.Node) string { return ompFormPlain(ompStaticText(n)) }

func ompStaticText(n *html.Node) string {
	var out strings.Builder
	var walk func(*html.Node)
	walk = func(child *html.Node) {
		if child.Type == html.TextNode {
			out.WriteString(child.Data)
			return
		}
		if child.Type != html.ElementNode || child.Namespace != "" || ompHasAttr(child, "hidden") || ompControl(child) {
			return
		}
		switch child.Data {
		case "script", "style", "template", "iframe", "button":
			return
		case "img":
			out.WriteString(ompAttr(child, "alt"))
			return
		case "br":
			out.WriteByte('\n')
			return
		}
		for next := child.FirstChild; next != nil; next = next.NextSibling {
			walk(next)
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c)
	}
	return out.String()
}

func ompControl(n *html.Node) bool {
	return n.Type == html.ElementNode && (n.Data == "input" || n.Data == "select" || n.Data == "textarea")
}

func ompContainsControl(n *html.Node) bool {
	for child := range n.Descendants() {
		if ompControl(child) {
			return true
		}
	}
	return false
}

func ompAttribute(n *html.Node, key string) (string, bool) {
	for _, attr := range n.Attr {
		if attr.Namespace == "" && attr.Key == key {
			return attr.Val, true
		}
	}
	return "", false
}

func ompAttr(n *html.Node, key string) string {
	value, _ := ompAttribute(n, key)
	return value
}

func ompHasAttr(n *html.Node, key string) bool {
	_, ok := ompAttribute(n, key)
	return ok
}

func ompUintAttr(n *html.Node, key string) *uint32 {
	value, err := strconv.ParseUint(strings.TrimSpace(ompAttr(n, key)), 10, 32)
	if err != nil {
		return nil
	}
	result := uint32(value)
	return &result
}

func ompFloatAttr(n *html.Node, key string) *float64 {
	raw := ompAttr(n, key)
	value, err := ompview.FormTextValue(&protocol.OMPFormField{Kind: protocol.OMPFormField_KIND_NUMBER}, raw)
	if number, ok := value.(float64); err == nil && ok {
		return &number
	}
	return nil
}

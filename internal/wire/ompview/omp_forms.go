package ompview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const maxFormAnswerBytes = 128 << 10

func DecodeFormAnswer(form *protocol.OMPForm, payload []byte) (map[string]json.RawMessage, error) {
	if len(payload) > maxFormAnswerBytes {
		return nil, errors.New("the form answer is too large")
	}
	if !utf8.Valid(payload) {
		return nil, errors.New("the form answer is not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(payload))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("the form answer must be a JSON object")
	}
	data := make(map[string]json.RawMessage)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, ok := key.(string)
		if !ok || data[name] != nil {
			return nil, errors.New("the form answer contains a duplicate field")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		data[name] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the form answer")
	}

	matched := 0
	for _, block := range form.GetBlocks() {
		field := block.GetField()
		if field == nil {
			continue
		}
		value := data[field.GetName()]
		if value != nil {
			matched++
		}
		if err := ValidateFormValue(field, value); err != nil {
			return nil, fmt.Errorf("%s: %w", field.GetLabel(), err)
		}
	}
	if matched != len(data) {
		return nil, errors.New("the form answer contains an unknown field")
	}
	return data, nil
}

var formNumber = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// FormTextValue converts text entered with a native widget into its wire type.
func FormTextValue(field *protocol.OMPFormField, text string) (any, error) {
	if field.GetKind() != protocol.OMPFormField_KIND_NUMBER {
		return text, nil
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || !formNumber.MatchString(text) {
		return nil, errors.New("enter a number")
	}
	return number, nil
}

func ValidateFormValue(field *protocol.OMPFormField, raw json.RawMessage) error {
	switch field.GetKind() {
	case protocol.OMPFormField_KIND_SELECT, protocol.OMPFormField_KIND_RADIO, protocol.OMPFormField_KIND_CHECKBOX:
		return validateFormChoice(field, raw)
	case protocol.OMPFormField_KIND_NUMBER:
		if raw == nil {
			if field.GetRequired() {
				return errors.New("required")
			}
			return nil
		}
		if !formNumber.Match(raw) {
			return errors.New("enter a number")
		}
		number, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
			return errors.New("enter a number")
		}
		if field.Min != nil && number < field.GetMin() {
			return fmt.Errorf("must be at least %g", field.GetMin())
		}
		if field.Max != nil && number > field.GetMax() {
			return fmt.Errorf("must be at most %g", field.GetMax())
		}
		return validateFormText(field, string(raw))
	case protocol.OMPFormField_KIND_TEXT, protocol.OMPFormField_KIND_TEXTAREA, protocol.OMPFormField_KIND_EMAIL, protocol.OMPFormField_KIND_URL:
		var text string
		if raw != nil && !readFormString(raw, &text) {
			return errors.New("enter text")
		}
		return validateFormText(field, text)
	default:
		return errors.New("unsupported input")
	}
}

func readFormString(raw json.RawMessage, dst *string) bool {
	return len(raw) != 0 && raw[0] == '"' && json.Unmarshal(raw, dst) == nil
}

func validateFormText(field *protocol.OMPFormField, text string) error {
	if strings.TrimSpace(text) == "" {
		if field.GetRequired() {
			return errors.New("required")
		}
		return nil
	}
	if field.MinLength != nil || field.MaxLength != nil {
		var length uint32
		for _, r := range text {
			length++
			if r > 0xffff {
				length++
			}
		}
		if field.MinLength != nil && length < field.GetMinLength() {
			return fmt.Errorf("needs at least %d characters", field.GetMinLength())
		}
		if field.MaxLength != nil && length > field.GetMaxLength() {
			return fmt.Errorf("at most %d characters", field.GetMaxLength())
		}
	}
	switch field.GetKind() {
	case protocol.OMPFormField_KIND_EMAIL:
		left, right, ok := strings.Cut(text, "@")
		if !ok || left == "" || right == "" || strings.Contains(right, "@") || strings.ContainsFunc(text, unicode.IsSpace) {
			return errors.New("enter an email address")
		}
	case protocol.OMPFormField_KIND_URL:
		u, err := url.Parse(strings.TrimSpace(text))
		if err != nil || !u.IsAbs() {
			return errors.New("enter a full URL")
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "ftp", "ws", "wss":
			if u.Hostname() == "" {
				return errors.New("enter a full URL")
			}
		}
	}
	if pattern := field.GetPattern(); pattern != "" {
		compiled, err := CompileFormPattern(pattern)
		if err != nil || !compiled.MatchString(text) {
			return errors.New("does not match the requested format")
		}
	}
	return nil
}

// CompileFormPattern accepts portable, whole-value patterns. JavaScript's
// Unicode set syntax has no equivalent in the native Go matcher.
func CompileFormPattern(pattern string) (*regexp.Regexp, error) {
	if strings.Contains(pattern, "&&") || strings.Contains(pattern, "--") || strings.Contains(pattern, "[[") {
		return nil, errors.New("unsupported form pattern")
	}
	return regexp.Compile(`^(?:` + pattern + `)$`)
}

func validateFormChoice(field *protocol.OMPFormField, raw json.RawMessage) error {
	var entries []json.RawMessage
	if raw != nil {
		if field.GetMultiple() {
			if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &entries) != nil {
				return errors.New("select valid options")
			}
		} else {
			entries = []json.RawMessage{raw}
		}
	}
	if len(entries) == 0 && field.GetRequired() {
		return errors.New("select an option")
	}
	other := field.GetOther()
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		var value string
		if !readFormString(entry, &value) || seen[value] {
			return errors.New("select valid options")
		}
		seen[value] = true
		index := slices.IndexFunc(field.GetOptions(), func(option *protocol.OMPFormOption) bool {
			return option.GetValue() == value
		})
		if index >= 0 {
			if field.GetOptions()[index].GetDisabled() {
				return errors.New("select an enabled option")
			}
			continue
		}
		if !other || value == "" || value != strings.TrimSpace(value) {
			return errors.New("select an option or enter another value")
		}
		other = false
	}
	return nil
}

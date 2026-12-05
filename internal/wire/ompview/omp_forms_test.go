package ompview

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func testRichForm(withRequired bool) *protocol.OMPForm {
	minNum, maxNum := -10.5, 100.0
	minLen, maxLen := uint32(2), uint32(24)
	return &protocol.OMPForm{
		Blocks: []*protocol.OMPFormBlock{
			{Content: &protocol.OMPFormBlock_Text{Text: "Fill out details"}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:      "title",
				Label:     "Title",
				Kind:      protocol.OMPFormField_KIND_TEXT,
				Required:  withRequired,
				MinLength: &minLen,
				MaxLength: &maxLen,
				Pattern:   `[a-zA-Z0-9 _-]+`,
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:  "notes",
				Label: "Notes",
				Kind:  protocol.OMPFormField_KIND_TEXTAREA,
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:  "count",
				Label: "Count",
				Kind:  protocol.OMPFormField_KIND_NUMBER,
				Min:   &minNum,
				Max:   &maxNum,
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:  "email",
				Label: "Email",
				Kind:  protocol.OMPFormField_KIND_EMAIL,
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:  "site",
				Label: "Site",
				Kind:  protocol.OMPFormField_KIND_URL,
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:     "store",
				Label:    "Store",
				Kind:     protocol.OMPFormField_KIND_RADIO,
				Required: withRequired,
				Other:    true,
				Options: []*protocol.OMPFormOption{
					{Value: "sql", Label: "SQLite", Selected: true},
					{Value: "remote", Label: "Remote", Disabled: true},
				},
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:     "extras",
				Label:    "Extras",
				Kind:     protocol.OMPFormField_KIND_CHECKBOX,
				Multiple: true,
				Other:    true,
				Options: []*protocol.OMPFormOption{
					{Value: "a", Label: "A"},
					{Value: "b", Label: "B"},
					{Value: "c", Label: "C", Disabled: true},
				},
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:  "single",
				Label: "Single",
				Kind:  protocol.OMPFormField_KIND_SELECT,
				Options: []*protocol.OMPFormOption{
					{Value: "x", Label: "X"},
					{Value: "y", Label: "Y"},
				},
			}}},
			{Content: &protocol.OMPFormBlock_Field{Field: &protocol.OMPFormField{
				Name:     "multi",
				Label:    "Multi",
				Kind:     protocol.OMPFormField_KIND_SELECT,
				Multiple: true,
				Options: []*protocol.OMPFormOption{
					{Value: "m1", Label: "M1"},
					{Value: "m2", Label: "M2"},
					{Value: "m3", Label: "M3", Disabled: true},
				},
			}}},
		},
	}
}

func TestDecodeFormAnswerRejectsInvalidPayloads(t *testing.T) {
	form := testRichForm(true)
	oversized := append([]byte(`{"title":"ok","store":"sql","notes":"`), append(make([]byte, maxFormAnswerBytes), []byte(`"}`)...)...)
	for i := range oversized {
		if oversized[i] == 0 {
			oversized[i] = 'a'
		}
	}
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{name: "oversized", payload: oversized},
		{name: "invalid UTF-8", payload: []byte("{\"title\":\"ok\",\"store\":\"sql\",\"notes\":\"\xff\"}")},
		{name: "array root", payload: []byte(`[]`)},
		{name: "trailing data", payload: []byte(`{"title":"ok","store":"sql"}{}`)},
		{name: "duplicate key", payload: []byte(`{"title":"ok","store":"sql","store":"sql"}`)},
		{name: "unknown key", payload: []byte(`{"title":"ok","store":"sql","ghost":1}`)},
		{name: "disabled option", payload: []byte(`{"title":"ok","store":"remote"}`)},
		{name: "number overflow", payload: []byte(`{"title":"ok","store":"sql","count":1e999}`)},
		{name: "invalid email", payload: []byte(`{"title":"ok","store":"sql","email":"a@b@c"}`)},
		{name: "relative url", payload: []byte(`{"title":"ok","store":"sql","site":"/local/path"}`)},
		{name: "http without host", payload: []byte(`{"title":"ok","store":"sql","site":"https:///path"}`)},
		{name: "other with leading space", payload: []byte(`{"title":"ok","store":" custom"}`)},
	} {
		if data, err := DecodeFormAnswer(form, tc.payload); err == nil || data != nil {
			t.Errorf("%s: accepted invalid payload, got data=%v err=%v", tc.name, data, err)
		}
	}
}

func FuzzDecodeFormAnswer(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{}`),
		[]byte(`{"title":"hello world","notes":"line 1\nline 2","count":42.5,"email":"user@example.com","site":"https://example.com/a","store":"sql","extras":["a","custom"],"single":"x","multi":["m1","m2"]}`),
		[]byte(`{"title":"ok","store":"custom value","extras":[]}`),
		[]byte(`{"count":-10.5}`),
		[]byte(`{"count":100}`),
		[]byte(`{"count":1e999}`),
		[]byte(`{"count":"42"}`),
		[]byte(`{"email":"a@b","site":"mailto:user@example.com"}`),
		[]byte(`{"title":"💡"}`),
		[]byte(`{"title":"   "}`),
		[]byte(`{"store":"remote"}`),
		[]byte(`{"extras":["a","a"]}`),
		[]byte(`{"extras":["other1","other2"]}`),
		[]byte(`{"multi":["m1","custom"]}`),
		[]byte(`{"title":"ok","title":"dup"}`),
		[]byte(`{"title":"ok"} trailing`),
		[]byte(`null`),
		[]byte(`[]`),
		[]byte(``),
		[]byte("{\"notes\":\"\xff\"}"),
		[]byte(`{"notes":"` + strings.Repeat("a", maxFormAnswerBytes) + `"}`),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	forms := []*protocol.OMPForm{
		testRichForm(false),
		testRichForm(true),
		{},
	}

	f.Fuzz(func(t *testing.T, payload []byte) {
		for _, form := range forms {
			data, err := DecodeFormAnswer(form, payload)
			if len(payload) > maxFormAnswerBytes || !utf8.Valid(payload) {
				if err == nil || data != nil {
					t.Fatalf("accepted invalid/oversized payload (len=%d, validUTF8=%v)", len(payload), utf8.Valid(payload))
				}
				continue
			}
			if err != nil {
				if data != nil {
					t.Fatalf("returned non-nil data alongside error %v", err)
				}
				continue
			}
			if data == nil {
				t.Fatal("returned nil data with nil error")
			}

			fields := make(map[string]*protocol.OMPFormField)
			for _, block := range form.GetBlocks() {
				if field := block.GetField(); field != nil {
					fields[field.GetName()] = field
				}
			}

			// Every returned key must belong to the form and carry valid UTF-8 JSON.
			for name, raw := range data {
				field, ok := fields[name]
				if !ok {
					t.Fatalf("returned unknown field %q", name)
				}
				if !utf8.Valid(raw) || !json.Valid(raw) {
					t.Fatalf("field %q returned invalid JSON/UTF-8 raw value: %q", name, raw)
				}
				if field.GetKind() == protocol.OMPFormField_KIND_NUMBER {
					n, parseErr := strconv.ParseFloat(string(raw), 64)
					if parseErr != nil || math.IsNaN(n) || math.IsInf(n, 0) {
						t.Fatalf("accepted non-finite number for %q: %q", name, raw)
					}
					if field.Min != nil && n < field.GetMin() {
						t.Fatalf("number %v < min %v", n, field.GetMin())
					}
					if field.Max != nil && n > field.GetMax() {
						t.Fatalf("number %v > max %v", n, field.GetMax())
					}
				}
			}

			// Every required field must be present and every field must re-validate cleanly.
			for name, field := range fields {
				raw, present := data[name]
				if field.GetRequired() && !present {
					t.Fatalf("accepted answer missing required field %q", name)
				}
				if err := ValidateFormValue(field, raw); err != nil {
					t.Fatalf("accepted answer failed ValidateFormValue on %q: %v", name, err)
				}
			}

			// Round-trip consistency: re-marshaled answer must decode identically when within size budget.
			remarshaled, marshalErr := json.Marshal(data)
			if marshalErr != nil {
				t.Fatalf("json.Marshal(data) failed: %v", marshalErr)
			}
			if len(remarshaled) <= maxFormAnswerBytes {
				again, againErr := DecodeFormAnswer(form, remarshaled)
				if againErr != nil {
					t.Fatalf("round-trip DecodeFormAnswer failed: %v (payload=%q)", againErr, remarshaled)
				}
				if len(again) != len(data) {
					t.Fatalf("round-trip key count = %d, want %d", len(again), len(data))
				}
				for k := range data {
					if _, ok := again[k]; !ok {
						t.Fatalf("round-trip lost key %q", k)
					}
				}
			}
		}
	})
}

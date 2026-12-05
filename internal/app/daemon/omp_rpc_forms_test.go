package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOMPFormPreservesLabelsDefaultsAndAnswerTypes(t *testing.T) {
	form, err := parseOMPForm(`<form action="https://example.invalid/ignored">
		<p>Pick a store. <img src="https://example.invalid/not-fetched" alt="Store diagram"></p>
		<fieldset><legend>Store</legend>
			<label><input type="radio" name="store" value="sql" required checked>SQLite &amp; files</label>
			<input id="remote" type="radio" name="store" value="remote" disabled>
			<label for="remote">Remote</label>
		</fieldset>
		<label>Days<input type="number" min="1" max="5" name="days" value="3"></label>
		<label>Notes<textarea name="notes" rows="6">
	First line
	Second line</textarea></label>
		<label>Single-option multiselect<select name="single" multiple><option value="x">X</option></select></label>
		<label><input type="checkbox" name="extras" value="a">A</label>
		<label><input type="checkbox" name="extras" value="b" checked>B</label>
		<input type="hidden" name="private_marker" value="must-not-cross-wire">
	</form>`)
	if err != nil {
		t.Fatal(err)
	}
	if first := form.GetBlocks()[0].GetText(); first != "Pick a store. Store diagram" {
		t.Fatalf("static context = %q", first)
	}
	fields := make(map[string]*protocol.OMPFormField)
	for _, block := range form.GetBlocks() {
		if field := block.GetField(); field != nil {
			fields[field.GetName()] = field
		}
	}
	store := fields["store"]
	if store.GetLabel() != "Store" || !store.GetRequired() || !store.GetOther() || len(store.GetOptions()) != 2 {
		t.Fatalf("radio field = %v", store)
	}
	if sql, remote := store.GetOptions()[0], store.GetOptions()[1]; sql.GetLabel() != "SQLite & files" || !sql.GetSelected() || remote.GetLabel() != "Remote" || !remote.GetDisabled() {
		t.Fatalf("radio options = %v", store.GetOptions())
	}
	if notes := fields["notes"]; notes.GetInitial() != "\tFirst line\n\tSecond line" || notes.GetRows() != 6 {
		t.Fatalf("textarea = %v", notes)
	}
	if selection := fields["single"]; selection.GetMultiple() || len(selection.GetOptions()) != 1 || selection.GetOptions()[0].GetSelected() {
		t.Fatalf("one-option multiselect = %v", selection)
	}
	if _, err := ompview.DecodeFormAnswer(form, []byte(`{"store":"another","days":3,"notes":"hi","single":"x","extras":["b","custom"]}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"days":3}`, `{"store":"remote"}`, `{"store":"sql","days":"3"}`, `{"store":"sql","days":10}`,
		`{"store":"sql","notes":null}`, `{"store":"sql","extras":["a",null]}`,
		`{"store":"sql","extras":["a","a"]}`, `{"store":"sql","extras":["other 1","other 2"]}`,
		`{"store":"sql","private_marker":"changed"}`, `{"store":"sql","store":"another"}`,
	} {
		if _, err := ompview.DecodeFormAnswer(form, []byte(bad)); err == nil {
			t.Errorf("accepted invalid answer %s", bad)
		}
	}
}

func TestOMPFormRejectsUnsupportedControls(t *testing.T) {
	for _, content := range []string{
		`<script>alert(1)</script><input name="answer">`,
		`<input name="upload" type="file">`,
		`<input name="password" type="password">`,
		`<input name="answer"><select name="answer"><option>A</option></select>`,
		`<select name="answer"><optgroup disabled><option>A</option></optgroup></select>`,
		`<booldeck><card name="answer">Yes?</card></booldeck>`,
	} {
		if _, err := parseOMPForm("<form>" + content + "</form>"); err == nil {
			t.Errorf("accepted unsupported content %s", content)
		}
	}
}

func TestOMPFormDistinguishesEmptyAnswerFromMissingPayload(t *testing.T) {
	form, err := parseOMPForm(`<form><input type="hidden" name="private_marker" value="unchanged"></form>`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ompview.DecodeFormAnswer(form, nil); err == nil {
		t.Fatal("accepted missing approval payload")
	}
	if data, err := ompview.DecodeFormAnswer(form, []byte(`{}`)); err != nil || data == nil || len(data) != 0 {
		t.Fatalf("empty submitted object = %v, %v", data, err)
	}
}

func ompFormContentBytes(form *protocol.OMPForm) int {
	total := 0
	for _, block := range form.GetBlocks() {
		total += len(block.GetText())
		if field := block.GetField(); field != nil {
			total += len(field.GetName()) + len(field.GetLabel()) +
				len(field.GetInitial()) + len(field.GetPlaceholder()) +
				len(field.GetPattern())
			for _, opt := range field.GetOptions() {
				total += len(opt.GetValue()) + len(opt.GetLabel())
			}
		}
	}
	return total
}

func TestParseOMPFormRejectsInvalidUTF8(t *testing.T) {
	for _, source := range []string{
		"<form><p>\xff</p><input name=\"a\"></form>",
		"<form><input name=\"a\" value=\"ok\xfe\"></form>",
		"<form><input name=\"\x80\"></form>",
		"<form><p id=\"x\">label</p><input name=\"a\" aria-labelledby=\"x \xc3\x28\"></form>",
	} {
		if form, err := parseOMPForm(source); err == nil || form != nil {
			t.Errorf("accepted invalid UTF-8 form %q: form=%v err=%v", source, form, err)
		}
	}
}

func TestParseOMPFormDefendsAriaLabelledByAmplification(t *testing.T) {
	t.Run("deduplicates repeated IDs in 66KB payload", func(t *testing.T) {
		payloadText := strings.Repeat("a", 32<<10)
		// ~34 KiB of repeated "lbl " tokens yields a ~66 KiB form under maxOMPFormHTML.
		repeatedRefs := strings.Repeat("lbl ", (34<<10)/len("lbl "))
		source := `<form><p id="lbl">` + payloadText + `</p><input name="answer" aria-labelledby="` + repeatedRefs + `"></form>`
		if len(source) < 66<<10 || len(source) > maxOMPFormHTML {
			t.Fatalf("unexpected payload size = %d", len(source))
		}

		start := time.Now()
		form, err := parseOMPForm(source)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("parseOMPForm took too long: %v", elapsed)
		}
		var field *protocol.OMPFormField
		for _, block := range form.GetBlocks() {
			if f := block.GetField(); f != nil {
				field = f
			}
		}
		if field == nil {
			t.Fatal("expected parsed field")
		}
		if len(field.GetLabel()) != len(payloadText) {
			t.Fatalf("label len = %d, want deduplicated %d", len(field.GetLabel()), len(payloadText))
		}
		if got := ompFormContentBytes(form); got > maxOMPFormHTML {
			t.Fatalf("emitted content bytes = %d > budget %d", got, maxOMPFormHTML)
		}
	})

	t.Run("enforces cumulative budget across repeated control references in 66KB payload", func(t *testing.T) {
		payloadText := strings.Repeat("b", 32<<10)
		var b strings.Builder
		b.WriteString(`<form><p id="lbl">`)
		b.WriteString(payloadText)
		b.WriteString(`</p>`)
		// 64 controls each referencing "lbl" would emit >2 MiB without the budget.
		padRefs := strings.Repeat("lbl ", 128)
		for i := range maxOMPFormFields {
			fmt.Fprintf(&b, `<input name="f%d" aria-labelledby="%s">`, i, padRefs)
		}
		b.WriteString(`</form>`)
		source := b.String()
		if len(source) < 66<<10 || len(source) > maxOMPFormHTML {
			t.Fatalf("unexpected payload size = %d", len(source))
		}

		start := time.Now()
		form, err := parseOMPForm(source)
		elapsed := time.Since(start)
		if err == nil || form != nil {
			t.Fatalf("expected budget rejection, got form=%v err=%v", form, err)
		}
		if err.Error() != "the form has too much content" {
			t.Fatalf("err = %q, want %q", err.Error(), "the form has too much content")
		}
		if elapsed > time.Second {
			t.Fatalf("parseOMPForm took too long: %v", elapsed)
		}
	})

	t.Run("enforces budget on distinct nested aria-labelledby targets", func(t *testing.T) {
		var open, closeTags, refs strings.Builder
		for i := range 32 {
			fmt.Fprintf(&open, `<div id="d%d">`, i)
			closeTags.WriteString(`</div>`)
			fmt.Fprintf(&refs, "d%d ", i)
		}
		source := `<form>` + open.String() + strings.Repeat("c", 8<<10) + closeTags.String() +
			`<input name="x" aria-labelledby="` + refs.String() + `"></form>`

		start := time.Now()
		form, err := parseOMPForm(source)
		elapsed := time.Since(start)
		if err == nil || form != nil {
			t.Fatalf("expected budget rejection, got form=%v err=%v", form, err)
		}
		if err.Error() != "the form has too much content" {
			t.Fatalf("err = %q, want %q", err.Error(), "the form has too much content")
		}
		if elapsed > time.Second {
			t.Fatalf("parseOMPForm took too long: %v", elapsed)
		}
	})
}

func FuzzParseOMPForm(f *testing.F) {
	seeds := []string{
		`<form><input name="a"></form>`,
		`<form><input type="hidden" name="token" value="secret"></form>`,
		`<form>
			<p id="desc">Pick options <img alt="icon"> and explain.<br>Line two</p>
			<hr>
			<pre>code block</pre>
			<fieldset><legend>Section</legend>
				<label><input type="radio" name="r" value="1" checked>One</label>
				<input id="r2" type="radio" name="r" value="2" disabled>
				<label for="r2">Two</label>
			</fieldset>
			<input name="n" type="number" min="-5" max="10.5" value="2" aria-labelledby="desc desc">
			<input name="e" type="email" placeholder="a@b.com" pattern="[a-z]+@[a-z]+" minlength="3" maxlength="20">
			<input name="u" type="url" aria-label="Homepage" title="URL">
			<textarea name="t" rows="99">hello</textarea>
			<select name="s" multiple><optgroup label="G"><option value="x" selected>X</option><option>Y</option></optgroup></select>
			<input type="checkbox" name="c" value="v1" required>
			<input type="checkbox" name="c" value="v2">
			<button type="submit">Go</button>
		</form>`,
		``,
		`<form></form>`,
		`<form><input name="a"></form><form><input name="b"></form>`,
		`<form><input name="a" style="color:red"></form>`,
		`<form><script>alert(1)</script><input name="a"></form>`,
		`<form><svg></svg><input name="a"></form>`,
		`<form><input name="a" hidden></form>`,
		`<form><input name="a" pattern="a&&b"></form>`,
		`<form><input name="a" type="number" min="10" max="5"></form>`,
		`<form><input name="a" minlength="10" maxlength="5"></form>`,
		"<form><input name=\"a\" value=\"\xff\"></form>",
		`<form><p id="x">` + strings.Repeat("A", 16<<10) + `</p><input name="a" aria-labelledby="` + strings.Repeat("x ", 512) + `"></form>`,
		`<form><p id="x">` + strings.Repeat("B", 32<<10) + `</p><input name="a" aria-labelledby="x"><input name="b" aria-labelledby="x"><input name="c" aria-labelledby="x"><input name="d" aria-labelledby="x"></form>`,
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, source string) {
		form, err := parseOMPForm(source)
		if !utf8.ValidString(source) || len(source) > maxOMPFormHTML {
			if err == nil || form != nil {
				t.Fatalf("accepted invalid/oversized source (len=%d, validUTF8=%v)", len(source), utf8.ValidString(source))
			}
			return
		}
		if err != nil {
			if form != nil {
				t.Fatalf("returned non-nil form alongside error %v", err)
			}
			return
		}
		if form == nil {
			t.Fatal("returned nil form with nil error")
		}
		if len(form.GetBlocks()) > maxOMPFormBlocks {
			t.Fatalf("blocks = %d > %d", len(form.GetBlocks()), maxOMPFormBlocks)
		}
		if got := ompFormContentBytes(form); got > maxOMPFormHTML {
			t.Fatalf("content bytes = %d > %d", got, maxOMPFormHTML)
		}

		seenFields := make(map[string]struct{})
		totalOptions := 0
		anyRequired := false
		for _, block := range form.GetBlocks() {
			if !utf8.ValidString(block.GetText()) {
				t.Fatalf("invalid UTF-8 in text block: %q", block.GetText())
			}
			field := block.GetField()
			if field == nil {
				continue
			}
			if field.GetRequired() {
				anyRequired = true
			}
			for _, s := range []string{field.GetName(), field.GetLabel(), field.GetInitial(), field.GetPlaceholder(), field.GetPattern()} {
				if !utf8.ValidString(s) {
					t.Fatalf("invalid UTF-8 in field %q: %q", field.GetName(), s)
				}
			}
			if strings.TrimSpace(field.GetName()) == "" {
				t.Fatalf("blank field name: %q", field.GetName())
			}
			if field.GetLabel() == "" {
				t.Fatalf("empty label for field %q", field.GetName())
			}
			if _, dup := seenFields[field.GetName()]; dup {
				t.Fatalf("duplicate field name %q", field.GetName())
			}
			seenFields[field.GetName()] = struct{}{}

			if field.Min != nil && field.Max != nil && *field.Min > *field.Max {
				t.Fatalf("conflicting numeric bounds on %q: %v > %v", field.GetName(), *field.Min, *field.Max)
			}
			if field.MinLength != nil && field.MaxLength != nil && *field.MinLength > *field.MaxLength {
				t.Fatalf("conflicting length bounds on %q: %d > %d", field.GetName(), *field.MinLength, *field.MaxLength)
			}
			if pat := field.GetPattern(); pat != "" {
				if _, err := ompview.CompileFormPattern(pat); err != nil {
					t.Fatalf("uncompilable pattern %q on field %q: %v", pat, field.GetName(), err)
				}
			}
			if field.GetKind() == protocol.OMPFormField_KIND_TEXTAREA && (field.GetRows() < 1 || field.GetRows() > 12) {
				t.Fatalf("textarea rows out of bounds: %d", field.GetRows())
			}

			seenOpts := make(map[string]struct{}, len(field.GetOptions()))
			for _, opt := range field.GetOptions() {
				if !utf8.ValidString(opt.GetValue()) || !utf8.ValidString(opt.GetLabel()) {
					t.Fatalf("invalid UTF-8 in option: %+v", opt)
				}
				if _, dup := seenOpts[opt.GetValue()]; dup {
					t.Fatalf("duplicate option value %q on field %q", opt.GetValue(), field.GetName())
				}
				seenOpts[opt.GetValue()] = struct{}{}
				totalOptions++
			}
		}
		if len(seenFields) > maxOMPFormFields {
			t.Fatalf("fields = %d > %d", len(seenFields), maxOMPFormFields)
		}
		if totalOptions > maxOMPFormOptions {
			t.Fatalf("options = %d > %d", totalOptions, maxOMPFormOptions)
		}

		// Cross-package invariant: submitting "{}" succeeds iff no field is required.
		data, decodeErr := ompview.DecodeFormAnswer(form, []byte(`{}`))
		if anyRequired {
			if decodeErr == nil {
				t.Fatal(`DecodeFormAnswer accepted "{}" despite required field`)
			}
		} else {
			if decodeErr != nil || data == nil || len(data) != 0 {
				t.Fatalf(`DecodeFormAnswer rejected "{}" with no required fields: data=%v err=%v`, data, decodeErr)
			}
		}
	})
}

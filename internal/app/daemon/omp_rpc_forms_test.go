package daemon

import (
	"testing"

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

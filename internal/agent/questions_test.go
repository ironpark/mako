package agent

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A question call's arguments read as their questions, kept whole in the
// question kind's form and read back from it.
func TestQuestionsReadBackFromTheirForm(t *testing.T) {
	in := map[string]any{"questions": []any{
		map[string]any{"question": "Which fruits?", "header": "Fruit", "multiSelect": true, "options": []any{
			map[string]any{"label": "Apple", "description": "red"}, "Pear"}},
		map[string]any{"question": "", "options": []any{"skipped"}},
		map[string]any{"question": "Which color?", "multi_select": false, "options": []any{map[string]any{"label": "Red"}}},
	}}
	want := []*protocol.Question{
		{Question: "Which fruits?", Header: "Fruit", MultiSelect: true, Options: []*protocol.QuestionOption{{Label: "Apple", Description: "red"}, {Label: "Pear"}}},
		{Question: "Which color?", Options: []*protocol.QuestionOption{{Label: "Red"}}},
	}
	canon := Question(in, "question")
	if canon["question"] != "Which fruits?" || len(List(canon, "options")) != 2 {
		t.Fatalf("form %v", canon)
	}
	for _, got := range [][]*protocol.Question{Questions(in), Questions(canon)} {
		if len(got) != len(want) {
			t.Fatalf("%d questions", len(got))
		}
		for i := range want {
			if !proto.Equal(got[i], want[i]) {
				t.Fatalf("question %d: %v, want %v", i, got[i], want[i])
			}
		}
	}
}

func TestAnswers(t *testing.T) {
	q := &protocol.Question{Question: "Which?", Options: []*protocol.QuestionOption{{Label: "A"}, {Label: "B"}}}
	for _, c := range []struct {
		a    *protocol.QuestionAnswer
		want string
	}{
		{&protocol.QuestionAnswer{Picked: []int32{1}}, "B"},
		{&protocol.QuestionAnswer{Picked: []int32{0, 1}, Text: " and C "}, "A, B, and C"},
		{&protocol.QuestionAnswer{Picked: []int32{5, -1}}, ""},
		{&protocol.QuestionAnswer{Text: "mine"}, "mine"},
	} {
		if got := AnswerText(q, c.a); got != c.want {
			t.Errorf("%v: %q, want %q", c.a, got, c.want)
		}
	}
	qs := []*protocol.Question{q, q}
	if !Answered(qs, []*protocol.QuestionAnswer{{Picked: []int32{0}}, {Text: "x"}}) {
		t.Error("answered questions not taken")
	}
	if Answered(qs, []*protocol.QuestionAnswer{{Picked: []int32{0}}}) || Answered(qs, []*protocol.QuestionAnswer{{Picked: []int32{0}}, {}}) || Answered(nil, nil) {
		t.Error("unanswered questions taken")
	}
}

// A question call's row carries its questions.
func TestARowCarriesItsQuestions(t *testing.T) {
	in := map[string]any{"questions": []any{map[string]any{"question": "Which?", "options": []any{"A"}}}}
	row := Row("call", "AskUserQuestion", protocol.ToolQuestion, Question(in, "question"))
	if len(row.GetQuestions()) != 1 || row.GetQuestions()[0].GetOptions()[0].GetLabel() != "A" {
		t.Fatalf("questions %v", row.GetQuestions())
	}
	if other := Row("call", "Bash", protocol.ToolShell, map[string]any{"command": "ls"}); other.GetQuestions() != nil {
		t.Fatal("a call that asks nothing carries questions")
	}
}

func TestQuestionsReadsAgyIsMultiSelectAndEncodedList(t *testing.T) {
	in := map[string]any{"questions": []any{
		map[string]any{"question": "Pick color", "is_multi_select": false, "options": []any{"Red", "Blue"}},
		map[string]any{"question": "Pick fruits", "is_multi_select": true, "options": []any{"Apple", "Banana"}},
	}}
	got := Questions(in)
	if len(got) != 2 || got[0].GetMultiSelect() || !got[1].GetMultiSelect() {
		t.Fatalf("questions = %v", got)
	}
	// Compact transcripts may encode questions as a JSON string.
	encoded := map[string]any{"questions": `[{"question":"Q1","is_multi_select":false,"options":["A"]},{"question":"Q2","is_multi_select":true,"options":["B","C"]}]`}
	gotEncoded := Questions(encoded)
	if len(gotEncoded) != 2 || gotEncoded[0].GetQuestion() != "Q1" || gotEncoded[1].GetQuestion() != "Q2" || !gotEncoded[1].GetMultiSelect() {
		t.Fatalf("encoded questions = %v", gotEncoded)
	}
}

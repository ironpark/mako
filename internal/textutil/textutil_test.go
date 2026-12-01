package textutil

import "testing"

func TestExtractJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: `{"a":1}`, want: `{"a":1}`},
		{name: "fenced", in: "```json\n{\"a\": 1}\n```", want: `{"a": 1}`},
		{name: "prose", in: "Result:\n{\"ok\":true}\ndone", want: `{"ok":true}`},
		{name: "array", in: "items: [1, 2]", want: `[1, 2]`},
	}
	for _, tc := range cases {
		got, err := ExtractJSON(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("%s: got (%q, %v), want (%q, nil)", tc.name, got, err, tc.want)
		}
	}
	if _, err := ExtractJSON("not json at all"); err == nil {
		t.Fatal("expected error for non-JSON input")
	}
}

func TestClipAndOneLine(t *testing.T) {
	if got := Clip("  hello world  ", 5); got != "hello…" {
		t.Fatalf("Clip = %q, want hello…", got)
	}
	if got := OneLine("  first   line\nsecond line", 20); got != "first line" {
		t.Fatalf("OneLine = %q, want first line", got)
	}
}

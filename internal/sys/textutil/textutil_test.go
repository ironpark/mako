package textutil

import (
	"encoding/json"
	"reflect"
	"testing"
)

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
	if got := Clip("  안녕하세요  ", 3); got != "안녕하…" {
		t.Fatalf("Clip unicode = %q, want 안녕하…", got)
	}
	if got := Clip("short", 10); got != "short" {
		t.Fatalf("Clip short = %q, want short", got)
	}
	if got := OneLine("  first   line\nsecond line", 20); got != "first line" {
		t.Fatalf("OneLine = %q, want first line", got)
	}
	if got := OneLine("  alpha   beta   gamma\nnext", 10); got != "alpha beta…" {
		t.Fatalf("OneLine clipped = %q, want alpha beta…", got)
	}
}

func TestFields(t *testing.T) {
	got := Fields(json.RawMessage(`{"a":"b","n":42}`))
	want := map[string]any{"a": "b", "n": float64(42)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Fields(object) = %#v, want %#v", got, want)
	}
	for _, raw := range []json.RawMessage{nil, {}, json.RawMessage(`null`), json.RawMessage(`[1,2]`), json.RawMessage(`"str"`), json.RawMessage(`{bad`)} {
		if got := Fields(raw); got != nil {
			t.Fatalf("Fields(%q) = %#v, want nil", string(raw), got)
		}
	}
}

func TestStr(t *testing.T) {
	m := map[string]any{
		"empty": "",
		"num":   123,
		"nil":   nil,
		"path":  "/tmp/a.go",
		"alt":   "/tmp/b.go",
	}
	cases := []struct {
		name string
		in   map[string]any
		keys []string
		want string
	}{
		{name: "nil map", in: nil, keys: []string{"path"}, want: ""},
		{name: "no keys", in: m, keys: nil, want: ""},
		{name: "direct match", in: m, keys: []string{"path"}, want: "/tmp/a.go"},
		{name: "fallback skips missing empty non-string", in: m, keys: []string{"missing", "empty", "num", "nil", "alt"}, want: "/tmp/b.go"},
		{name: "first non-empty wins", in: m, keys: []string{"path", "alt"}, want: "/tmp/a.go"},
		{name: "none match", in: m, keys: []string{"missing", "empty", "num"}, want: ""},
	}
	for _, tc := range cases {
		if got := Str(tc.in, tc.keys...); got != tc.want {
			t.Fatalf("%s: Str = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestList(t *testing.T) {
	m := map[string]any{
		"items": []any{"a", float64(2)},
		"empty": []any{},
		"str":   "not-a-list",
	}
	if got := List(nil, "items"); got != nil {
		t.Fatalf("List(nil) = %#v, want nil", got)
	}
	if got := List(m, "missing"); got != nil {
		t.Fatalf("List(missing) = %#v, want nil", got)
	}
	if got := List(m, "str"); got != nil {
		t.Fatalf("List(str) = %#v, want nil", got)
	}
	if got := List(m, "empty"); got == nil || len(got) != 0 {
		t.Fatalf("List(empty) = %#v, want non-nil empty slice", got)
	}
	want := []any{"a", float64(2)}
	if got := List(m, "items"); !reflect.DeepEqual(got, want) {
		t.Fatalf("List(items) = %#v, want %#v", got, want)
	}
}

func TestStripANSI(t *testing.T) {
	in := "\x1b[38;5;2mok\x1b[0m\x1b]8;;http://x\x1b\\link\x1b]0;title\x07\x1b(B\x1b[>1u\x1bP+q\x1b\\\r\n"
	if got := StripANSI(in); got != "oklink\n" {
		t.Fatalf("StripANSI = %q, want %q", got, "oklink\n")
	}
	if got := StripANSI("plain text\n"); got != "plain text\n" {
		t.Fatalf("StripANSI plain = %q, want %q", got, "plain text\n")
	}
}

func TestDropTags(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		names []string
		want  string
	}{
		{name: "single tag", in: "hi <sys>secret</sys> there", names: []string{"sys"}, want: "hi  there"},
		{name: "repeated tags", in: "<a>1</a>x<a>2</a>y", names: []string{"a"}, want: "xy"},
		{name: "multiple names", in: "<a>1</a><b>2</b>ok", names: []string{"a", "b"}, want: "ok"},
		{name: "unclosed tag truncates", in: "keep<sys>dangling", names: []string{"sys"}, want: "keep"},
		{name: "no match", in: "hello <other>world</other>", names: []string{"sys"}, want: "hello <other>world</other>"},
	}
	for _, tc := range cases {
		if got := DropTags(tc.in, tc.names...); got != tc.want {
			t.Fatalf("%s: DropTags = %q, want %q", tc.name, got, tc.want)
		}
	}
}

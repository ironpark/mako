package mcp

import (
	"path/filepath"
	"testing"
)

func TestServerOn(t *testing.T) {
	on, off := true, false
	if !(Server{}).On() {
		t.Error("zero Server should be on")
	}
	if !(Server{Enabled: &on}).On() {
		t.Error("explicitly enabled Server should be on")
	}
	if (Server{Enabled: &off}).On() {
		t.Error("explicitly disabled Server should be off")
	}
}

func TestParseSettings(t *testing.T) {
	for in, want := range map[string]string{
		"":         "",
		`{"a": 1}`: `{"a":1}`,
		"{\n  /// key\n  \"k\": \"v//x\", // note\n}": `{"k":"v//x"}`,
		"{ /* c */ \"l\": [1, 2,], }":                 `{"l":[1,2]}`,
		"{\"a\": 1, // last\n}":                       `{"a":1}`,
	} {
		got, err := ParseSettings(in)
		if err != nil || string(got) != want {
			t.Errorf("ParseSettings(%q) = %s, %v; want %s", in, got, err, want)
		}
	}
	if _, err := ParseSettings("{oops"); err == nil {
		t.Error("ParseSettings took {oops")
	}
}

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct{ in, want string }{
		{"~", home},
		{"~/", home},
		{`~\`, home},
		{"~/projects/app", filepath.Join(home, "projects", "app")},
		{`~\projects\app`, filepath.Join(home, "projects", "app")},
		{"relative", "relative"},
		{"/abs/path", "/abs/path"},
	} {
		if got := ExpandHome(tc.in); got != tc.want {
			t.Errorf("ExpandHome(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

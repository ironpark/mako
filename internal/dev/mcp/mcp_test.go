package mcp

import (
	"encoding/json"
	"path/filepath"
	"strings"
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

func TestServerAllowExtensionExecDefaultAndJSON(t *testing.T) {
	var zero Server
	if zero.AllowExtensionExec {
		t.Fatal("zero Server must default AllowExtensionExec to false")
	}
	raw, err := json.Marshal(zero)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "allow_extension_exec") {
		t.Fatalf("false AllowExtensionExec should be omitted from JSON: %s", raw)
	}

	enabled := Server{AllowExtensionExec: true}
	raw, err = json.Marshal(enabled)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"allow_extension_exec":true`) {
		t.Fatalf("true AllowExtensionExec missing from JSON: %s", raw)
	}
	var decoded Server
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.AllowExtensionExec {
		t.Fatal("decoded AllowExtensionExec should be true")
	}
}

func TestParseSettings(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		"null":                            "",
		"/* c */ null":                    "",
		`{"a": 1}`:                        `{"a":1}`,
		`{"snowflake": 9007199254740993}`: `{"snowflake":9007199254740993}`,
		"{\n  /// key\n  \"k\": \"v//x\", // note\n}": `{"k":"v//x"}`,
		"{ /* c */ \"l\": [1, 2,], }":                 `{"l":[1,2]}`,
		"{\"a\": 1, // last\n}":                       `{"a":1}`,
	} {
		got, err := ParseSettings(in)
		if err != nil || string(got) != want {
			t.Errorf("ParseSettings(%q) = %s, %v; want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{"{oops", `{"a":1}{"b":2}`} {
		if _, err := ParseSettings(bad); err == nil {
			t.Errorf("ParseSettings took %q", bad)
		}
	}
}

func TestSameAndMergeSettings(t *testing.T) {
	if !SameSettings(nil, []byte("null")) || !SameSettings([]byte(`{"b":2,"a":1,"x":null}`), []byte(`{"a": 1, "b": 2}`)) {
		t.Fatal("SameSettings failed on null/key-order equivalence")
	}
	if SameSettings([]byte(`{"id":9007199254740992}`), []byte(`{"id":9007199254740993}`)) {
		t.Fatal("SameSettings lost 64-bit integer precision")
	}
	merged, overrode := MergeSettings(
		[]byte(`{"a":1,"shared":"v0"}`),
		[]byte(`{"a":2,"shared":"v0"}`),
		[]byte(`{"a":1,"shared":"v1","disk_only":9007199254740993}`),
	)
	if len(overrode) != 0 {
		t.Fatalf("unexpected override: %v", overrode)
	}
	want := []byte(`{"a":2,"disk_only":9007199254740993,"shared":"v1"}`)
	if !SameSettings(merged, want) {
		t.Fatalf("merged = %s, want %s", merged, want)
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

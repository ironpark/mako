package spec

import (
	"strings"
	"testing"
)

func TestParseStaticAndExpandPlain(t *testing.T) {
	src := "---\ndescription: Review\nargs:\n  - name: file\n    required: true\n  - name: depth\n    type: integer\n    default: 2\n---\nReview {{file}} ({{depth}}) as {{agent}}.\n"
	tm, err := ParseStatic("review", []byte(src))
	if err != nil {
		t.Fatalf("ParseStatic: %v", err)
	}
	if tm.HasScripts() {
		t.Fatal("plain template reported HasScripts() == true")
	}
	got, err := tm.ExpandPlain("main.go", map[string]string{"agent": "claude"})
	if err != nil {
		t.Fatalf("ExpandPlain: %v", err)
	}
	if want := "Review main.go (2) as claude."; got != want {
		t.Fatalf("ExpandPlain = %q, want %q", got, want)
	}

	if _, err := ParseStatic("bad", []byte("Hello {{nope}}\n")); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("ParseStatic accepted unknown variable: %v", err)
	}
}

func TestHasScriptsDetectsDynamicTemplates(t *testing.T) {
	tm, err := ParseMetadata("calc", []byte("---\nargs: [{name: n, type: integer}]\n---\n```js\nargs.n * 2\n```\n"))
	if err != nil {
		t.Fatalf("ParseMetadata: %v", err)
	}
	if !tm.HasScripts() {
		t.Fatal("scripted template reported HasScripts() == false")
	}
	if _, err := tm.ExpandPlain("3", nil); err == nil {
		t.Fatal("ExpandPlain succeeded on scripted template")
	}
}

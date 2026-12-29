package spec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpecStaticLoadAndBuiltin(t *testing.T) {
	b := Builtin(BuiltinChatTex)
	if b == nil || !b.Builtin || !b.Enabled || !b.IsPlain() {
		t.Fatalf("unexpected builtin: %+v", b)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "custom.md"), []byte("---\nname: Custom\norder: 5\nagents: [claude]\n---\nHello {{agent}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.md"), []byte("---\nunknown: true\n---\nhi\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	files, broken := LoadAllStatic(dir)
	if len(broken) != 1 || broken[0].Filename != "broken.md" {
		t.Fatalf("broken = %+v, want [broken.md]", broken)
	}
	if len(files) != 2 || files[0].Filename != BuiltinChatTex || files[1].Filename != "custom.md" {
		t.Fatalf("files = %+v", files)
	}
	if EstimateTokens(files[1].Body) <= 0 {
		t.Fatalf("EstimateTokens(%q) <= 0", files[1].Body)
	}
	formatted := Format(files[1])
	reparsed, err := ParseStatic("custom.md", formatted)
	if err != nil || reparsed.Name != "Custom" || !reparsed.Matches("claude", "") || reparsed.Matches("codex", "") {
		t.Fatalf("round-trip failed: %+v, %v", reparsed, err)
	}

	subDir := filepath.Join(dir, "subdir.md")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBoundedFile(subDir, MaxFileBytes); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("ReadBoundedFile(dir) err = %v, want not a regular file", err)
	}
}

func TestSwitchFileKeepsBuiltinText(t *testing.T) {
	shipped := Builtin(BuiltinChatTex)
	for _, enabled := range []bool{false, true} {
		got, err := ParseStatic(BuiltinChatTex, FormatSwitch(enabled))
		if err != nil {
			t.Fatal(err)
		}
		if got.Enabled != enabled || got.Body != shipped.Body || got.Name != shipped.Name {
			t.Errorf("enabled=%v: got %+v, want the shipped built-in switched", enabled, got)
		}
	}
	// A file that says anything more is the user's own.
	for _, src := range []string{"", "---\nenabled: false\n---\nMine.\n", "---\nname: Mine\nenabled: false\n---\n"} {
		if got, err := ParseStatic(BuiltinChatTex, []byte(src)); err != nil || got.Body == shipped.Body {
			t.Errorf("ParseStatic(%q) = %+v, %v; want the file's own text", src, got, err)
		}
	}
	// Only a built-in has text to fall back on.
	if got, err := ParseStatic("mine.md", FormatSwitch(true)); err != nil || got.Body != "" {
		t.Errorf("ParseStatic(mine.md) = %+v, %v; want an empty body", got, err)
	}
}

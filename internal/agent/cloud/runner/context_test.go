package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestContextHasWhatALocalSessionReads(t *testing.T) {
	home := t.TempDir()
	config, project := filepath.Join(home, ".claude"), filepath.Join(home, "code", "app")
	write(t, filepath.Join(config, "CLAUDE.md"), "Be brief.\n@~/.claude/shared/MEMORY.md\nWrite `@not/this` and\n```\n@nor/this\n```\n")
	write(t, filepath.Join(config, "shared", "MEMORY.md"), "- [Notes](notes.md)")
	write(t, filepath.Join(config, "shared", "notes.md"), "shared note")
	write(t, filepath.Join(project, "CLAUDE.local.md"), "local rule")
	write(t, filepath.Join(project, "CLAUDE.md"), "in the clone already")
	memory := filepath.Join(config, "projects", projectSlug(project), "memory")
	write(t, filepath.Join(memory, "MEMORY.md"), "- [Fact](fact.md)")
	write(t, filepath.Join(memory, "fact.md"), "project fact")
	write(t, filepath.Join(config, "projects", "another", "memory", "MEMORY.md"), "another project's")

	c := collectContext(config, home, project)
	at := -1
	for _, want := range []string{"Be brief.", "[Notes]", "local rule", "[Fact]", "project fact", "shared note"} {
		i := strings.Index(c.text, want)
		if i <= at {
			t.Fatalf("%q at %d, want after %d in:\n%s", want, i, at, c.text)
		}
		at = i
	}
	for _, not := range []string{"in the clone already", "another project's"} {
		if strings.Contains(c.text, not) {
			t.Errorf("has %q", not)
		}
	}
	if c.files != 6 || len(c.omitted) != 0 {
		t.Errorf("files %d, omitted %q", c.files, c.omitted)
	}
	if msg := c.message("Fix it"); !strings.HasSuffix(msg, "</user_context>\n\nFix it") {
		t.Errorf("the task does not end the message: %q", msg)
	}
	if got := (userContext{}).message("Fix it"); got != "Fix it" {
		t.Errorf("without context: %q", got)
	}
}

func TestContextIsBounded(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".claude")
	memory := filepath.Join(config, "projects", projectSlug(home), "memory")
	write(t, filepath.Join(memory, "MEMORY.md"), "index")
	write(t, filepath.Join(memory, "a-big.md"), strings.Repeat("x", maxContext))
	write(t, filepath.Join(memory, "b-small.md"), "small")
	c := collectContext(config, home, home)
	if len(c.text) > maxContext || !strings.Contains(c.text, "small") {
		t.Errorf("%d bytes, want at most %d with the small file", len(c.text), maxContext)
	}
	if want := "~/.claude/projects/" + projectSlug(home) + "/memory/a-big.md"; !slices.Equal(c.omitted, []string{want}) {
		t.Errorf("omitted %q, want %q", c.omitted, want)
	}
	if !strings.Contains(c.message("task"), "a-big.md") {
		t.Error("the message does not say what was left out")
	}
}

func TestImportsEndWhenTheyLoop(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".claude")
	write(t, filepath.Join(config, "CLAUDE.md"), "a @b.md")
	write(t, filepath.Join(config, "b.md"), "b @CLAUDE.md")
	if c := collectContext(config, home, home); c.files != 2 {
		t.Errorf("%d files, want 2", c.files)
	}
}

func TestProjectSlug(t *testing.T) {
	if got, want := projectSlug("/Users/ann./my_app-2"), "-Users-ann--my-app-2"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

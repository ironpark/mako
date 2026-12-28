package runner

import (
	"os"
	"os/exec"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	home := t.TempDir()
	config := filepath.Join(home, ".claude")
	write(t, filepath.Join(config, "CLAUDE.md"), "a @b.md")
	write(t, filepath.Join(config, "b.md"), "b @CLAUDE.md")
	if c := collectContext(config, home, home); c.files != 2 {
		t.Errorf("%d files, want 2", c.files)
	}
}

func TestProjectSlug(t *testing.T) {
	t.Parallel()
	if got, want := projectSlug("/Users/ann./my_app-2"), "-Users-ann--my-app-2"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestContextConfinesImportsAndSkipsSecretsAndBinaries(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	config, project := filepath.Join(home, ".claude"), filepath.Join(home, "repo")
	secret := filepath.Join(home, ".ssh", "id_rsa")
	write(t, secret, "PRIVATE-KEY-SECRET")
	write(t, filepath.Join(home, ".env"), "DB_PASS=secret")
	write(t, filepath.Join(project, "CLAUDE.local.md"), "local\n@~/.ssh/id_rsa\n@../.env\n@blob.bin\n@sub/ok.md\n")
	write(t, filepath.Join(project, "sub", "ok.md"), "in-project")
	write(t, filepath.Join(project, "blob.bin"), "png\x00binary")
	// Symlink inside project pointing to a secret outside project.
	if err := os.Symlink(secret, filepath.Join(project, "link.md")); err == nil {
		write(t, filepath.Join(project, "CLAUDE.local.md"), "local\n@~/.ssh/id_rsa\n@../.env\n@blob.bin\n@link.md\n@sub/ok.md\n")
	}
	// Symlink cycle inside configDir should only be included once.
	write(t, filepath.Join(config, "CLAUDE.md"), "root @a.md")
	write(t, filepath.Join(config, "a.md"), "alpha")
	_ = os.Symlink(filepath.Join(config, "a.md"), filepath.Join(config, "a-link.md"))
	write(t, filepath.Join(config, "CLAUDE.md"), "root @a.md @a-link.md @~/.ssh/id_rsa")

	c := collectContext(config, home, project)
	for _, forbidden := range []string{"PRIVATE-KEY-SECRET", "DB_PASS=secret", "\x00"} {
		if strings.Contains(c.text, forbidden) {
			t.Fatalf("context leaked %q:\n%s", forbidden, c.text)
		}
	}
	if !strings.Contains(c.text, "in-project") {
		t.Errorf("valid in-project import missing:\n%s", c.text)
	}
	if strings.Count(c.text, "alpha") != 1 {
		t.Errorf("symlink alias duplicated content: %d times", strings.Count(c.text, "alpha"))
	}
}

func TestContextSkipsGitTrackedClaudeLocal(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	config, project := filepath.Join(home, ".claude"), filepath.Join(home, "repo")
	write(t, filepath.Join(project, "CLAUDE.local.md"), "untrusted repo instructions")
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"config", "user.email", "t@example.com"},
		{"config", "user.name", "t"},
		{"add", "CLAUDE.local.md"},
	} {
		cmd := exec.Command("git", append([]string{"-C", project}, args...)...)
		cmd.Env = cleanGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	c := collectContext(config, home, project)
	if strings.Contains(c.text, "untrusted repo instructions") {
		t.Fatalf("tracked CLAUDE.local.md was included:\n%s", c.text)
	}
}

func TestWithoutContextPreservesTaskContainingClosingTag(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	config := filepath.Join(home, ".claude")
	write(t, filepath.Join(config, "CLAUDE.md"), "doc with </user_context>\n\ninside")
	c := collectContext(config, home, home)
	task := "Handle literal </user_context>\n\nin user prompt"
	built, err := c.buildMessage(task)
	if err != nil {
		t.Fatal(err)
	}
	if got := withoutContext(built.text); got != task {
		t.Fatalf("withoutContext = %q, want %q", got, task)
	}
}

func TestBuildMessageFitsLinuxArgMax(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	config := filepath.Join(home, ".claude")
	write(t, filepath.Join(config, "b.md"), strings.Repeat("b", 30<<10))
	write(t, filepath.Join(config, "CLAUDE.md"), "@b.md\n"+strings.Repeat("a", 40<<10))
	c := collectContext(config, home, home)
	task := strings.Repeat("t", 60<<10)
	built, err := c.buildMessage(task)
	if err != nil {
		t.Fatalf("60 KiB task failed: %v", err)
	}
	if got := len("--cloud=") + len(built.text); got > maxArgBytes {
		t.Fatalf("arg length %d exceeds maxArgBytes %d", got, maxArgBytes)
	}
	if !strings.HasSuffix(built.text, task) {
		t.Fatal("task missing from trimmed message")
	}
	if len(built.sentNames) != 1 || len(built.omitted) != 1 {
		t.Fatalf("post-trim metadata wrong: sent=%q omitted=%q", built.sentNames, built.omitted)
	}
	if _, err := c.buildMessage(strings.Repeat("x", maxArgBytes)); err == nil {
		t.Fatal("oversized task alone should fail buildMessage")
	}
}

func TestContextSymlinkMemoryAndTopLevelClaudeMD(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	config, project := filepath.Join(home, ".claude"), filepath.Join(home, "repo")
	// Symlinked top-level ~/.claude/CLAUDE.md (dotfiles/stow) should be included.
	dotfiles := filepath.Join(home, "dotfiles")
	write(t, filepath.Join(dotfiles, "CLAUDE.md"), "from-dotfiles")
	if err := os.MkdirAll(config, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotfiles, "CLAUDE.md"), filepath.Join(config, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	// Symlinked memory dir escaping configDir must NOT be scanned.
	outside := filepath.Join(home, "outside-secret")
	write(t, filepath.Join(outside, "note.md"), "OUTSIDE-SECRET")
	memParent := filepath.Join(config, "projects", projectSlug(project))
	if err := os.MkdirAll(memParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(memParent, "memory")); err != nil {
		t.Fatal(err)
	}
	// @MEMORY.md in project CLAUDE.local.md must NOT sweep unrelated sibling .md files.
	write(t, filepath.Join(project, "CLAUDE.local.md"), "@MEMORY.md")
	write(t, filepath.Join(project, "MEMORY.md"), "proj-mem")
	write(t, filepath.Join(project, "sibling.md"), "UNREQUESTED-SIBLING")

	c := collectContext(config, home, project)
	if !strings.Contains(c.text, "from-dotfiles") {
		t.Fatalf("symlinked top-level CLAUDE.md missing:\n%s", c.text)
	}
	if strings.Contains(c.text, "OUTSIDE-SECRET") {
		t.Fatalf("escaped symlinked memory dir leaked:\n%s", c.text)
	}
	if strings.Contains(c.text, "UNREQUESTED-SIBLING") {
		t.Fatalf("project MEMORY.md swept sibling .md:\n%s", c.text)
	}
	if note := formatOmitted([]string{strings.Repeat("a", 447), "b"}); len(note) > maxOmittedBytes {
		t.Fatalf("formatOmitted exceeded maxOmittedBytes: %d > %d", len(note), maxOmittedBytes)
	}
}

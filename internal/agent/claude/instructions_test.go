package claude

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestClaudeInstructionDelivery(t *testing.T) {
	a := New()
	if got := a.InstructionDelivery(); got != agent.DeliverySystemAppend {
		t.Fatalf("InstructionDelivery() = %v, want %v", got, agent.DeliverySystemAppend)
	}
	if got := agent.InstructionDeliveryOf(a); got != agent.DeliverySystemAppend {
		t.Fatalf("InstructionDeliveryOf(claude) = %v, want %v", got, agent.DeliverySystemAppend)
	}
	if got := agent.InstructionDeliveryDetailOf(a); got != "--append-system-prompt-file" {
		t.Fatalf("InstructionDeliveryDetailOf(claude) = %q, want %q", got, "--append-system-prompt-file")
	}
	wg := agent.WaitGuidanceOf(a, agent.WaitGuidanceTools{Watch: "watch_agent", ReadMessage: "read_messages", ReadHistory: "read_messages(include_history=true)"})
	if !strings.Contains(wg, "Claude Code session by the Mako mod") || !strings.Contains(wg, "watch_agent") {
		t.Fatalf("WaitGuidanceOf(claude) = %q", wg)
	}
}

func TestClaudeWithInstructionsBasicAndEmptyNoOp(t *testing.T) {
	a := New()
	dir := t.TempDir()

	// Empty / whitespace text is a no-op.
	for _, text := range []string{"", "   \n\t "} {
		l := agent.Launch{Command: []string{"claude", "--model", "opus"}}
		if a.WithInstructions(&l, text, dir) {
			t.Fatalf("WithInstructions(%q) = true, want false", text)
		}
		if !slices.Equal(l.Command, []string{"claude", "--model", "opus"}) {
			t.Fatalf("empty text mutated command: %q", l.Command)
		}
	}

	// Empty dir or nil launch / empty command is a no-op.
	lNoDir := agent.Launch{Command: []string{"claude"}}
	if a.WithInstructions(&lNoDir, "Use TeX.", "") {
		t.Fatal("WithInstructions with empty dir = true, want false")
	}
	if a.WithInstructions(nil, "Use TeX.", dir) {
		t.Fatal("WithInstructions(nil) = true, want false")
	}
	if a.WithInstructions(&agent.Launch{}, "Use TeX.", dir) {
		t.Fatal("WithInstructions(empty command) = true, want false")
	}

	// Basic launch writes 0600 instructions.md and attaches --append-system-prompt-file.
	l := agent.Launch{Command: []string{"claude", "--verbose", "hello"}}
	if !a.WithInstructions(&l, "Write math in TeX: $x^2$.", dir) {
		t.Fatal("WithInstructions returned false")
	}
	path := filepath.Join(dir, instructionsFileName)
	wantCmd := []string{"claude", "--append-system-prompt-file", path, "--verbose", "hello"}
	if !slices.Equal(l.Command, wantCmd) {
		t.Fatalf("command = %q, want %q", l.Command, wantCmd)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "Write math in TeX: $x^2$." {
		t.Fatalf("file content = %q", string(body))
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %o, want 0600", fi.Mode().Perm())
		}
	}
}

func TestClaudeWithInstructionsMergesUserFlags(t *testing.T) {
	a := New()
	workDir := t.TempDir()
	homeDir := t.TempDir()

	oldFile := filepath.Join(workDir, "old.md")
	newFile := filepath.Join(workDir, "rel.md")
	homeFile := filepath.Join(homeDir, "home-rules.md")
	if err := os.WriteFile(oldFile, []byte("older file rule"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("\xef\xbb\xbfproject file rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeFile, []byte("home rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Repeated inline + repeated file: last file wins, last inline wins,
	// file precedes inline regardless of CLI order, and both precede Mako text.
	dir := t.TempDir()
	l := agent.Launch{
		Dir: workDir,
		Command: []string{
			"claude",
			"--append-system-prompt", "first inline",
			"--append-system-prompt-file=" + oldFile,
			"--model", "sonnet",
			"--append-system-prompt=second inline\n",
			"--append-system-prompt-file", "rel.md",
			"--", "--append-system-prompt", "positional-after-double-dash",
		},
	}
	if !a.WithInstructions(&l, "mako rule", dir) {
		t.Fatal("WithInstructions returned false")
	}
	path := filepath.Join(dir, instructionsFileName)
	wantCmd := []string{
		"claude", "--append-system-prompt-file", path,
		"--model", "sonnet",
		"--", "--append-system-prompt", "positional-after-double-dash",
	}
	if !slices.Equal(l.Command, wantCmd) {
		t.Fatalf("command = %q, want %q", l.Command, wantCmd)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wantBody := "project file rule\n\nsecond inline\n\nmako rule"
	if string(body) != wantBody {
		t.Fatalf("merged content = %q, want %q", string(body), wantBody)
	}

	// ~/ expansion honors l.Env["HOME"].
	dir2 := t.TempDir()
	l2 := agent.Launch{
		Env:     map[string]string{"HOME": homeDir},
		Command: []string{"claude", "--append-system-prompt-file=~/home-rules.md"},
	}
	if !a.WithInstructions(&l2, "mako rule", dir2) {
		t.Fatal("WithInstructions(~/) returned false")
	}
	body2, err := os.ReadFile(filepath.Join(dir2, instructionsFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(body2) != "home rule\n\nmako rule" {
		t.Fatalf("home-expanded merged content = %q", string(body2))
	}
}

func TestClaudeWithInstructionsRespectsOtherValueFlagsAndFailsClosed(t *testing.T) {
	a := New()
	dir := t.TempDir()

	// --append-system-prompt appearing as the operand of --system-prompt is NOT a flag.
	l := agent.Launch{
		Command: []string{"claude", "--system-prompt", "--append-system-prompt", "--model", "opus"},
	}
	if !a.WithInstructions(&l, "mako rule", dir) {
		t.Fatal("WithInstructions returned false")
	}
	path := filepath.Join(dir, instructionsFileName)
	wantCmd := []string{"claude", "--append-system-prompt-file", path, "--system-prompt", "--append-system-prompt", "--model", "opus"}
	if !slices.Equal(l.Command, wantCmd) {
		t.Fatalf("command = %q, want %q", l.Command, wantCmd)
	}
	body, _ := os.ReadFile(path)
	if string(body) != "mako rule" {
		t.Fatalf("content = %q, want %q", string(body), "mako rule")
	}

	// Unreadable user file fails closed without mutating l.Command.
	orig := []string{"claude", "--append-system-prompt-file", filepath.Join(dir, "missing.md")}
	lMissing := agent.Launch{Command: slices.Clone(orig)}
	if a.WithInstructions(&lMissing, "mako rule", dir) {
		t.Fatal("expected unreadable file to return false")
	}
	if !slices.Equal(lMissing.Command, orig) {
		t.Fatalf("unreadable file mutated command: %q", lMissing.Command)
	}

	// Relative file without l.Dir fails closed without reading process CWD.
	origRel := []string{"claude", "--append-system-prompt-file", "relative.md"}
	lRel := agent.Launch{Command: slices.Clone(origRel)}
	if a.WithInstructions(&lRel, "mako rule", dir) {
		t.Fatal("expected relative file without l.Dir to return false")
	}
	if !slices.Equal(lRel.Command, origRel) {
		t.Fatalf("relative path mutated command: %q", lRel.Command)
	}

	// Dangling flag fails closed without mutating l.Command.
	origDangling := []string{"claude", "--append-system-prompt"}
	lDangling := agent.Launch{Command: slices.Clone(origDangling)}
	if a.WithInstructions(&lDangling, "mako rule", dir) {
		t.Fatal("expected dangling flag to return false")
	}
	if !slices.Equal(lDangling.Command, origDangling) {
		t.Fatalf("dangling flag mutated command: %q", lDangling.Command)
	}
}

func TestClaudeWithInstructionsBoundedRegularFileGuard(t *testing.T) {
	a := New()
	workDir := t.TempDir()

	// Directory (non-regular file) fails closed without mutating l.Command.
	subDir := filepath.Join(workDir, "rules-dir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	origDir := []string{"claude", "--append-system-prompt-file", subDir}
	lDir := agent.Launch{Dir: workDir, Command: slices.Clone(origDir)}
	outDir := t.TempDir()
	if a.WithInstructions(&lDir, "mako rule", outDir) {
		t.Fatal("expected directory to fail closed")
	}
	if !slices.Equal(lDir.Command, origDir) {
		t.Fatalf("directory mutated command: %q", lDir.Command)
	}
	if _, err := os.Stat(filepath.Join(outDir, instructionsFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no session file on failure, stat err=%v", err)
	}

	// Oversized regular file (> maxUserInstructionFileBytes) fails closed.
	overFile := filepath.Join(workDir, "oversized.md")
	if err := os.WriteFile(overFile, []byte(strings.Repeat("a", maxUserInstructionFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	origOver := []string{"claude", "--append-system-prompt-file", overFile}
	lOver := agent.Launch{Dir: workDir, Command: slices.Clone(origOver)}
	if a.WithInstructions(&lOver, "mako rule", t.TempDir()) {
		t.Fatal("expected oversized file to fail closed")
	}
	if !slices.Equal(lOver.Command, origOver) {
		t.Fatalf("oversized file mutated command: %q", lOver.Command)
	}

	// Regular file exactly at maxUserInstructionFileBytes succeeds.
	exactContent := strings.Repeat("b", maxUserInstructionFileBytes)
	exactFile := filepath.Join(workDir, "exact.md")
	if err := os.WriteFile(exactFile, []byte(exactContent), 0o600); err != nil {
		t.Fatal(err)
	}
	exactOutDir := t.TempDir()
	lExact := agent.Launch{Dir: workDir, Command: []string{"claude", "--append-system-prompt-file", exactFile}}
	if !a.WithInstructions(&lExact, "mako rule", exactOutDir) {
		t.Fatal("expected file at exact byte cap to succeed")
	}
	gotBody, err := os.ReadFile(filepath.Join(exactOutDir, instructionsFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBody) != exactContent+"\n\nmako rule" {
		t.Fatalf("exact file merged len = %d, want %d", len(gotBody), len(exactContent)+len("\n\nmako rule"))
	}
}

func TestClaudeRecordedInstructions(t *testing.T) {
	a := New()
	const id = "0f0e6c5e-6f0a-4a53-9d0b-0f4a5d1c2b3a"
	fresh := []string{systemPromptSnapshotFlag, "off"}

	for _, tc := range []struct {
		name         string
		cmd          []string
		wantRecorded bool
		wantFresh    []string
	}{
		{"empty", nil, false, nil},
		{"new session", []string{"claude", "--session-id", id}, false, nil},
		{"double-dash literal resume", []string{"claude", "--", "--resume", id}, false, nil},
		{"valued flag operand continue", []string{"claude", "--name", "--continue"}, false, nil},
		{"append prompt operand resume", []string{"claude", "--append-system-prompt", "--resume"}, false, nil},
		{"resume injects snapshot off", []string{"claude", "--resume", id}, true, fresh},
		{"continue injects snapshot off", []string{"claude", "--continue"}, true, fresh},
		{"fork injects snapshot off", []string{"claude", "--resume", id, "--fork-session"}, true, fresh},
		{"append prompt operand matching snapshot=off", []string{"claude", "--resume", id, "--append-system-prompt", "--system-prompt-snapshot=off"}, true, fresh},
		{"name operand matching snapshot flag", []string{"claude", "--resume", id, "--name", "--system-prompt-snapshot", "off"}, true, fresh},
		{"snapshot flag after double-dash ignored", []string{"claude", "--resume", id, "--", "--system-prompt-snapshot=off"}, true, fresh},
		{"user snapshot on stays recorded", []string{"claude", "--resume", id, "--system-prompt-snapshot", "on"}, true, nil},
		{"user snapshot off clears recorded", []string{"claude", "--resume", id, "--system-prompt-snapshot=off"}, false, nil},
		{"repeated snapshot last-wins on", []string{"claude", "--resume", id, "--system-prompt-snapshot", "off", "--system-prompt-snapshot", "on"}, true, nil},
		{"repeated snapshot last-wins off", []string{"claude", "--resume", id, "--system-prompt-snapshot=on", "--system-prompt-snapshot", "off"}, false, nil},
		{"dangling snapshot flag fails safe", []string{"claude", "--resume", id, "--system-prompt-snapshot"}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotRecorded, gotFresh := a.RecordedInstructions(tc.cmd)
			if gotRecorded != tc.wantRecorded || !slices.Equal(gotFresh, tc.wantFresh) {
				t.Errorf("RecordedInstructions(%q) = (%v, %q), want (%v, %q)",
					tc.cmd, gotRecorded, gotFresh, tc.wantRecorded, tc.wantFresh)
			}
		})
	}
}

func FuzzClaudeWithInstructions(f *testing.F) {
	f.Add("--append-system-prompt\x00hello\x00--model\x00opus", "mako text")
	f.Add("--system-prompt\x00--append-system-prompt\x00--\x00--append-system-prompt\x00pos", "mako text")
	f.Add("--append-system-prompt=a\x00--append-system-prompt=b", "mako")

	a := New()
	f.Fuzz(func(t *testing.T, rawArgs, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		var args []string
		if rawArgs != "" {
			args = strings.Split(rawArgs, "\x00")
		}
		cmd := append([]string{"claude"}, args...)
		orig := slices.Clone(cmd)
		dir := t.TempDir()
		l := agent.Launch{Command: slices.Clone(cmd)}
		ok := a.WithInstructions(&l, text, dir)
		if !ok {
			if !slices.Equal(l.Command, orig) {
				t.Fatalf("failed WithInstructions mutated command: %q vs %q", l.Command, orig)
			}
			return
		}
		if len(l.Command) < 3 || l.Command[0] != "claude" || l.Command[1] != appendSystemPromptFileFlag {
			t.Fatalf("unexpected command layout: %q", l.Command)
		}
		body, err := os.ReadFile(l.Command[2])
		if err != nil {
			t.Fatalf("written instructions file unreadable: %v", err)
		}
		if !strings.HasSuffix(string(body), text) {
			t.Fatalf("written instructions %q missing trailing text %q", string(body), text)
		}
	})
}

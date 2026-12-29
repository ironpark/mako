package pi

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestPiAndOMPInstructionDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		drv  agent.Driver
	}{
		{"pi", New()},
		{"omo", NewOMO()},
		{"omp", NewOMP()},
	} {
		if got := agent.InstructionDeliveryOf(tc.drv); got != agent.DeliverySystemAppend {
			t.Errorf("%s InstructionDeliveryOf = %v, want %v", tc.name, got, agent.DeliverySystemAppend)
		}
		if got := agent.InstructionDeliveryDetailOf(tc.drv); got != "--append-system-prompt" {
			t.Errorf("%s InstructionDeliveryDetailOf = %q, want %q", tc.name, got, "--append-system-prompt")
		}
	}
}

func TestPiAndOMPWithInstructions(t *testing.T) {
	for _, tc := range []struct {
		name string
		drv  agent.InstructionDeliverer
		bin  string
	}{
		{"pi", New(), "pi"},
		{"omo", NewOMO(), "omo"},
		{"omp", NewOMP(), "omp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Empty text no-op.
			lEmpty := agent.Launch{Command: []string{tc.bin, "--model", "m"}}
			if tc.drv.WithInstructions(&lEmpty, "  \n ", "") {
				t.Fatal("empty text returned true")
			}
			if !slices.Equal(lEmpty.Command, []string{tc.bin, "--model", "m"}) {
				t.Fatalf("empty text mutated command: %q", lEmpty.Command)
			}

			// Fresh launch inserts --append-system-prompt right after binary.
			lFresh := agent.Launch{Command: []string{tc.bin, "--model", "m", "hello"}}
			if !tc.drv.WithInstructions(&lFresh, "mako rule", "") {
				t.Fatal("fresh WithInstructions returned false")
			}
			wantFresh := []string{tc.bin, "--append-system-prompt", "mako rule", "--model", "m", "hello"}
			if !slices.Equal(lFresh.Command, wantFresh) {
				t.Fatalf("fresh command = %q, want %q", lFresh.Command, wantFresh)
			}

			// Existing user flags (both separate and = forms): last user value wins
			// and merges ahead of Mako text, collapsing duplicates and preserving "--".
			lMerge := agent.Launch{Command: []string{
				tc.bin,
				"--model", "m",
				"--append-system-prompt", "older user rule",
				"--system-prompt", "--append-system-prompt",
				"--append-system-prompt=latest user rule\n",
				"--", "--append-system-prompt", "positional",
			}}
			if !tc.drv.WithInstructions(&lMerge, "mako rule", "") {
				t.Fatal("merge WithInstructions returned false")
			}
			wantMerge := []string{
				tc.bin,
				"--model", "m",
				"--append-system-prompt", "latest user rule\n\nmako rule",
				"--system-prompt", "--append-system-prompt",
				"--", "--append-system-prompt", "positional",
			}
			if !slices.Equal(lMerge.Command, wantMerge) {
				t.Fatalf("merged command = %q, want %q", lMerge.Command, wantMerge)
			}

			// Dangling flag fails closed without mutating l.Command.
			origDangling := []string{tc.bin, "--model", "m", "--append-system-prompt"}
			lDangling := agent.Launch{Command: slices.Clone(origDangling)}
			if tc.drv.WithInstructions(&lDangling, "mako rule", "") {
				t.Fatal("dangling flag returned true")
			}
			if !slices.Equal(lDangling.Command, origDangling) {
				t.Fatalf("dangling flag mutated command: %q", lDangling.Command)
			}
		})
	}
}

func TestPiWithInstructionsFilePathOperand(t *testing.T) {
	a := New()
	workDir := t.TempDir()
	homeDir := t.TempDir()

	relFile := filepath.Join(workDir, "rules.md")
	absFile := filepath.Join(workDir, "abs-rules.md")
	homeFile := filepath.Join(homeDir, "home-rules.md")
	emptyFile := filepath.Join(workDir, "empty.md")
	overFile := filepath.Join(workDir, "oversized.md")
	subDir := filepath.Join(workDir, "rules-dir")

	if err := os.WriteFile(relFile, []byte("\xef\xbb\xbfproject file rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absFile, []byte("absolute file rule\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeFile, []byte("home file rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overFile, []byte(strings.Repeat("z", maxUserInstructionFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Relative path resolved via l.Dir merges file contents rather than literal path.
	lRel := agent.Launch{
		Dir:     workDir,
		Command: []string{"pi", "--append-system-prompt", "rules.md"},
	}
	if !a.WithInstructions(&lRel, "mako rule", "") {
		t.Fatal("relative file operand returned false")
	}
	wantRel := []string{"pi", "--append-system-prompt", "project file rule\n\nmako rule"}
	if !slices.Equal(lRel.Command, wantRel) {
		t.Fatalf("rel command = %q, want %q", lRel.Command, wantRel)
	}

	// Absolute path merges file contents.
	lAbs := agent.Launch{
		Command: []string{"pi", "--append-system-prompt=" + absFile},
	}
	if !a.WithInstructions(&lAbs, "mako rule", "") {
		t.Fatal("absolute file operand returned false")
	}
	wantAbs := []string{"pi", "--append-system-prompt", "absolute file rule\n\nmako rule"}
	if !slices.Equal(lAbs.Command, wantAbs) {
		t.Fatalf("abs command = %q, want %q", lAbs.Command, wantAbs)
	}

	// ~/ path resolves via l.Env["HOME"].
	lHome := agent.Launch{
		Env:     map[string]string{"HOME": homeDir},
		Command: []string{"pi", "--append-system-prompt", "~/home-rules.md"},
	}
	if !a.WithInstructions(&lHome, "mako rule", "") {
		t.Fatal("~/ file operand returned false")
	}
	wantHome := []string{"pi", "--append-system-prompt", "home file rule\n\nmako rule"}
	if !slices.Equal(lHome.Command, wantHome) {
		t.Fatalf("home command = %q, want %q", lHome.Command, wantHome)
	}

	// Whitespace-only regular file yields only Mako text (not the filename).
	lEmpty := agent.Launch{
		Dir:     workDir,
		Command: []string{"pi", "--append-system-prompt", "empty.md"},
	}
	if !a.WithInstructions(&lEmpty, "mako rule", "") {
		t.Fatal("empty file operand returned false")
	}
	wantEmpty := []string{"pi", "--append-system-prompt", "mako rule"}
	if !slices.Equal(lEmpty.Command, wantEmpty) {
		t.Fatalf("empty file command = %q, want %q", lEmpty.Command, wantEmpty)
	}

	// Non-existent path is treated as literal inline text (including punctuation/colons).
	lInline := agent.Launch{
		Dir:     workDir,
		Command: []string{"pi", "--append-system-prompt", "Use TeX: $x^2$"},
	}
	if !a.WithInstructions(&lInline, "mako rule", "") {
		t.Fatal("inline operand returned false")
	}
	wantInline := []string{"pi", "--append-system-prompt", "Use TeX: $x^2$\n\nmako rule"}
	if !slices.Equal(lInline.Command, wantInline) {
		t.Fatalf("inline command = %q, want %q", lInline.Command, wantInline)
	}

	// Oversized file fails closed without mutating l.Command.
	origOver := []string{"pi", "--append-system-prompt", overFile}
	lOver := agent.Launch{Dir: workDir, Command: slices.Clone(origOver)}
	if a.WithInstructions(&lOver, "mako rule", "") {
		t.Fatal("oversized file operand returned true")
	}
	if !slices.Equal(lOver.Command, origOver) {
		t.Fatalf("oversized file mutated command: %q", lOver.Command)
	}

	// Directory (non-regular file) fails closed without mutating l.Command.
	origDir := []string{"pi", "--append-system-prompt", subDir}
	lDir := agent.Launch{Dir: workDir, Command: slices.Clone(origDir)}
	if a.WithInstructions(&lDir, "mako rule", "") {
		t.Fatal("directory operand returned true")
	}
	if !slices.Equal(lDir.Command, origDir) {
		t.Fatalf("directory mutated command: %q", lDir.Command)
	}
}

func TestPiWithInstructionsUnixArgvSizeLimit(t *testing.T) {
	prevGOOS := targetGOOS
	targetGOOS = "linux"
	t.Cleanup(func() { targetGOOS = prevGOOS })

	for _, tc := range []struct {
		name string
		drv  agent.InstructionDeliverer
		bin  string
	}{
		{"pi", New(), "pi"},
		{"omo", NewOMO(), "omo"},
		{"omp", NewOMP(), "omp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fitText := strings.Repeat("x", maxUnixArgBytes)
			lFit := agent.Launch{Command: []string{tc.bin, "--model", "m"}}
			if !tc.drv.WithInstructions(&lFit, fitText, "") {
				t.Fatal("expected exact maxUnixArgBytes arg to succeed")
			}
			if lFit.Command[2] != fitText {
				t.Fatalf("fit text len = %d, want %d", len(lFit.Command[2]), len(fitText))
			}

			orig := []string{tc.bin, "--model", "m"}
			lOver := agent.Launch{Command: slices.Clone(orig)}
			if tc.drv.WithInstructions(&lOver, strings.Repeat("x", maxUnixArgBytes+1), "") {
				t.Fatal("expected oversized Unix arg to return false")
			}
			if !slices.Equal(lOver.Command, orig) {
				t.Fatalf("oversized Unix arg mutated command: %q", lOver.Command)
			}
		})
	}
}

func TestPiWithInstructionsWindowsBatchShimAndCmdLineLimit(t *testing.T) {
	prevGOOS := targetGOOS
	t.Cleanup(func() { targetGOOS = prevGOOS })

	a := NewOMP()

	targetGOOS = "windows"
	for _, shim := range []string{
		`pi.cmd`,
		`pi.CMD`,
		`omp.bat`,
		`omo.BAT`,
		`C:\Users\dev\AppData\Roaming\npm\omp.cmd`,
		`C:\tools\bin\pi.Bat`,
	} {
		orig := []string{shim, "--model", "m"}
		l := agent.Launch{Command: slices.Clone(orig)}
		if a.WithInstructions(&l, "mako rule", "") {
			t.Fatalf("Windows shim %q returned true, want false", shim)
		}
		if !slices.Equal(l.Command, orig) {
			t.Fatalf("Windows shim %q mutated command: %q", shim, l.Command)
		}
	}

	// Native .exe on Windows succeeds when within 24 KiB command-line cap.
	lExe := agent.Launch{Command: []string{`C:\Program Files\omp\omp.exe`, "--model", "m"}}
	if !a.WithInstructions(&lExe, "mako rule", "") {
		t.Fatal("Windows .exe within limit returned false")
	}
	wantExe := []string{`C:\Program Files\omp\omp.exe`, "--append-system-prompt", "mako rule", "--model", "m"}
	if !slices.Equal(lExe.Command, wantExe) {
		t.Fatalf("Windows .exe command = %q, want %q", lExe.Command, wantExe)
	}

	// Exceeding 24 KiB Windows command-line cap fails closed without mutating l.Command.
	origWin := []string{`C:\Program Files\omp\omp.exe`, "--model", "m"}
	lWinOver := agent.Launch{Command: slices.Clone(origWin)}
	if a.WithInstructions(&lWinOver, strings.Repeat("a", maxWindowsCmdLineUnits), "") {
		t.Fatal("expected oversized Windows command line to return false")
	}
	if !slices.Equal(lWinOver.Command, origWin) {
		t.Fatalf("oversized Windows command line mutated command: %q", lWinOver.Command)
	}

	// Non-BMP runes count as 2 UTF-16 code units on Windows.
	lSurrogate := agent.Launch{Command: slices.Clone(origWin)}
	if a.WithInstructions(&lSurrogate, strings.Repeat("😀", maxWindowsCmdLineUnits/2), "") {
		t.Fatal("expected surrogate-pair Windows command line over limit to return false")
	}
	if !slices.Equal(lSurrogate.Command, origWin) {
		t.Fatalf("surrogate-pair overflow mutated command: %q", lSurrogate.Command)
	}

	// On Unix, a binary named omp.cmd is not a Windows cmd.exe shim.
	targetGOOS = "linux"
	lUnixCmd := agent.Launch{Command: []string{"/usr/local/bin/omp.cmd"}}
	if !a.WithInstructions(&lUnixCmd, "mako rule", "") {
		t.Fatal("Unix binary ending in .cmd should not be rejected")
	}
}

func FuzzPiWithInstructions(f *testing.F) {
	f.Add("--append-system-prompt\x00user\x00--model\x00m", "mako")
	f.Add("--system-prompt\x00--append-system-prompt\x00--\x00--append-system-prompt\x00pos", "mako")
	f.Add("--append-system-prompt=a\x00--append-system-prompt=b", "mako")

	a := NewOMP()
	f.Fuzz(func(t *testing.T, rawArgs, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		var args []string
		if rawArgs != "" {
			args = strings.Split(rawArgs, "\x00")
		}
		orig := append([]string{"omp"}, args...)
		l := agent.Launch{Command: slices.Clone(orig)}
		ok := a.WithInstructions(&l, text, "")
		if !ok {
			if !slices.Equal(l.Command, orig) {
				t.Fatalf("failed WithInstructions mutated command: %q vs %q", l.Command, orig)
			}
			return
		}
		// Exactly one --append-system-prompt before "--", ending with text.
		found := 0
		for i := 1; i < len(l.Command); i++ {
			if l.Command[i] == "--" {
				break
			}
			if l.Command[i] == appendSystemPromptFlag && i+1 < len(l.Command) {
				found++
				if !strings.HasSuffix(l.Command[i+1], text) {
					t.Fatalf("flag value %q does not end with %q", l.Command[i+1], text)
				}
				i++
				continue
			}
			if strings.HasPrefix(l.Command[i], "-") && !strings.Contains(l.Command[i], "=") && a.takesNextValue(l.Command[i]) {
				i++
			}
		}
		if found != 1 {
			t.Fatalf("expected 1 %s before --, got %d in %q", appendSystemPromptFlag, found, l.Command)
		}
	})
}

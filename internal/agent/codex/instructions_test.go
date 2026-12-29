package codex

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

func TestCodexInstructionDelivery(t *testing.T) {
	a := New()
	if got := a.InstructionDelivery(); got != agent.DeliverySystemAppend {
		t.Fatalf("InstructionDelivery() = %v, want %v", got, agent.DeliverySystemAppend)
	}
	if got := agent.InstructionDeliveryOf(a); got != agent.DeliverySystemAppend {
		t.Fatalf("InstructionDeliveryOf(codex) = %v, want %v", got, agent.DeliverySystemAppend)
	}
	if got := agent.InstructionDeliveryDetailOf(a); got != "developer_instructions" {
		t.Fatalf("InstructionDeliveryDetailOf(codex) = %q, want %q", got, "developer_instructions")
	}
}

func TestCodexWithInstructionsEmptyNoOp(t *testing.T) {
	a := New()
	for _, text := range []string{"", " \n\t "} {
		l := agent.Launch{Command: []string{"codex", "--model", "gpt-5"}}
		if a.WithInstructions(&l, text, "") {
			t.Fatalf("WithInstructions(%q) = true, want false", text)
		}
		if !slices.Equal(l.Command, []string{"codex", "--model", "gpt-5"}) {
			t.Fatalf("empty text mutated command: %q", l.Command)
		}
	}
	if a.WithInstructions(nil, "hi", "") {
		t.Fatal("WithInstructions(nil) = true, want false")
	}
	if a.WithInstructions(&agent.Launch{}, "hi", "") {
		t.Fatal("WithInstructions(empty command) = true, want false")
	}
}

func extractSingleDevInstructions(t *testing.T, cmd []string) string {
	t.Helper()
	var found []string
	// Mirror Codex's value-taking flags so a flag operand like `-m -c` is not
	// misread as a `-c` config override.
	valueFlags := map[string]bool{
		"-c": true, "--config": true,
		"--enable": true, "--disable": true,
		"--add-dir": true,
		"-m":        true, "--model": true,
		"-a": true, "--ask-for-approval": true,
		"-s": true, "--sandbox": true,
		"-C": true, "--cd": true,
		"-p": true, "--profile": true,
		"--local-provider": true,
		"-i":               true, "--image": true,
		"--remote": true, "--remote-auth-token-env": true,
	}
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if arg == "--" {
			break
		}
		name, val, hasEq := strings.Cut(arg, "=")
		checkKV := func(kv string) {
			if k, v, ok := strings.Cut(kv, "="); ok && strings.TrimSpace(k) == "developer_instructions" {
				var doc struct {
					V string `toml:"v"`
				}
				if _, err := toml.Decode("v = "+v, &doc); err != nil {
					t.Fatalf("invalid TOML encoding in %q: %v", kv, err)
				}
				found = append(found, doc.V)
			}
		}
		switch {
		case (name == "-c" || name == "--config") && hasEq:
			checkKV(val)
		case (name == "-c" || name == "--config") && i+1 < len(cmd) && cmd[i+1] != "--":
			checkKV(cmd[i+1])
			i++
		case !strings.HasPrefix(arg, "--") && len(arg) > 2 && strings.HasPrefix(arg, "-c"):
			checkKV(arg[2:])
		case !hasEq && valueFlags[name] && i+1 < len(cmd) && cmd[i+1] != "--":
			i++
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 developer_instructions override in %q, got %d (%q)", cmd, len(found), found)
	}
	return found[0]
}

func TestCodexWithInstructionsConfigProfileAndCLIPrecedence(t *testing.T) {
	a := New()
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	cfgPath := filepath.Join(codexHome, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
model = "gpt-5"
developer_instructions = "base config rule"

[profiles.legacy]
developer_instructions = "legacy profile table rule"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Layered <profile>.config.toml with developer_instructions replaces config.toml.
	if err := os.WriteFile(filepath.Join(codexHome, "work.config.toml"), []byte(`
developer_instructions = "work profile rule"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Layered <profile>.config.toml WITHOUT developer_instructions inherits config.toml.
	if err := os.WriteFile(filepath.Join(codexHome, "plain.config.toml"), []byte(`
model = "gpt-5-mini"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Layered <profile>.config.toml explicitly clearing developer_instructions to "".
	if err := os.WriteFile(filepath.Join(codexHome, "clear.config.toml"), []byte(`
developer_instructions = ""
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Base config.toml merges ahead of Mako instructions.
	lBase := agent.Launch{
		Env:     env,
		Command: []string{"codex", "resume", "11111111-1111-4111-8111-111111111111"},
	}
	if !a.WithInstructions(&lBase, "mako rule", "") {
		t.Fatal("WithInstructions(base) returned false")
	}
	// Must be placed before the `resume` subcommand.
	if lBase.Command[1] != "-c" || lBase.Command[3] != "resume" {
		t.Fatalf("expected -c before subcommand, got %q", lBase.Command)
	}
	if got := extractSingleDevInstructions(t, lBase.Command); got != "base config rule\n\nmako rule" {
		t.Fatalf("base merged = %q", got)
	}

	// 2. -p work uses work.config.toml over config.toml.
	lWork := agent.Launch{
		Env:     env,
		Command: []string{"codex", "-p", "work"},
	}
	if !a.WithInstructions(&lWork, "mako rule", "") {
		t.Fatal("WithInstructions(work) returned false")
	}
	if got := extractSingleDevInstructions(t, lWork.Command); got != "work profile rule\n\nmako rule" {
		t.Fatalf("work profile merged = %q", got)
	}

	// 3. --profile=plain omits developer_instructions -> inherits config.toml.
	lPlain := agent.Launch{
		Env:     env,
		Command: []string{"codex", "--profile=plain"},
	}
	if !a.WithInstructions(&lPlain, "mako rule", "") {
		t.Fatal("WithInstructions(plain) returned false")
	}
	if got := extractSingleDevInstructions(t, lPlain.Command); got != "base config rule\n\nmako rule" {
		t.Fatalf("plain profile merged = %q", got)
	}

	// 4. -pclear explicitly clears developer_instructions -> only mako rule.
	lClear := agent.Launch{
		Env:     env,
		Command: []string{"codex", "-pclear"},
	}
	if !a.WithInstructions(&lClear, "mako rule", "") {
		t.Fatal("WithInstructions(clear) returned false")
	}
	if got := extractSingleDevInstructions(t, lClear.Command); got != "mako rule" {
		t.Fatalf("clear profile merged = %q, want %q", got, "mako rule")
	}

	// 5. Legacy [profiles.legacy] table fallback.
	lLegacy := agent.Launch{
		Env:     env,
		Command: []string{"codex", "--profile", "legacy"},
	}
	if !a.WithInstructions(&lLegacy, "mako rule", "") {
		t.Fatal("WithInstructions(legacy) returned false")
	}
	if got := extractSingleDevInstructions(t, lLegacy.Command); got != "legacy profile table rule\n\nmako rule" {
		t.Fatalf("legacy profile merged = %q", got)
	}

	// 6. Explicit CLI -c overrides win (last wins) and prior overrides are stripped.
	lCLI := agent.Launch{
		Env: env,
		Command: []string{
			"codex",
			"-p", "work",
			"-c", `developer_instructions="first cli"`,
			`--config=developer_instructions="second\nline"`,
			"-cdeveloper_instructions=third unquoted",
			"-c", `model_reasoning_effort="high"`,
			"--", "-c", `developer_instructions="positional"`,
		},
	}
	if !a.WithInstructions(&lCLI, "mako rule", "") {
		t.Fatal("WithInstructions(cli) returned false")
	}
	if got := extractSingleDevInstructions(t, lCLI.Command); got != "third unquoted\n\nmako rule" {
		t.Fatalf("cli merged = %q", got)
	}
	if !slices.Contains(lCLI.Command, `model_reasoning_effort="high"`) {
		t.Fatalf("lost unrelated -c flag: %q", lCLI.Command)
	}
	// Positional after "--" must remain untouched.
	dd := slices.Index(lCLI.Command, "--")
	if dd < 0 || !slices.Equal(lCLI.Command[dd:], []string{"--", "-c", `developer_instructions="positional"`}) {
		t.Fatalf("positional args after -- altered: %q", lCLI.Command)
	}

	// 7. TOML escaped string on CLI decodes properly before merging.
	lEsc := agent.Launch{
		Env:     env,
		Command: []string{"codex", "-c", `developer_instructions="line1\nline2 \"q\""`},
	}
	if !a.WithInstructions(&lEsc, "TeX: $x^2$, $$\\frac{a}{b}$$, 한글, #tag=1\t!", "") {
		t.Fatal("WithInstructions(escaped) returned false")
	}
	wantEsc := "line1\nline2 \"q\"\n\nTeX: $x^2$, $$\\frac{a}{b}$$, 한글, #tag=1\t!"
	if got := extractSingleDevInstructions(t, lEsc.Command); got != wantEsc {
		t.Fatalf("TOML round-trip = %q, want %q", got, wantEsc)
	}
}

func TestCodexWithInstructionsFlowsThroughSplitRemoteLaunch(t *testing.T) {
	a := New()
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("developer_instructions = \"user rule\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := agent.Launch{
		Env:     map[string]string{"CODEX_HOME": codexHome},
		Command: []string{"codex", "--model", "gpt-5", "hello"},
	}
	if !a.WithInstructions(&l, "mako rule", "") {
		t.Fatal("WithInstructions returned false")
	}
	split := appserver.SplitRemoteLaunch(l.Command)
	if split.SkipRemote {
		t.Fatalf("unexpected SkipRemote for %q", l.Command)
	}
	// developer_instructions must land in ServerArgs and stay out of TUIArgs.
	if got := extractSingleDevInstructions(t, append([]string{"codex"}, split.ServerArgs...)); got != "user rule\n\nmako rule" {
		t.Fatalf("ServerArgs developer_instructions = %q", got)
	}
	for _, arg := range split.TUIArgs {
		if strings.Contains(arg, "developer_instructions") {
			t.Fatalf("developer_instructions leaked into TUIArgs: %q", split.TUIArgs)
		}
	}
}

func TestCodexAppServerMergeDeveloperInstructions(t *testing.T) {
	if got := appserver.MergeDeveloperInstructions("", "mako"); got != "mako" {
		t.Fatalf("MergeDeveloperInstructions(empty, mako) = %q", got)
	}
	if got := appserver.MergeDeveloperInstructions("user", ""); got != "user" {
		t.Fatalf("MergeDeveloperInstructions(user, empty) = %q", got)
	}
	if got := appserver.MergeDeveloperInstructions("user\n", "mako"); got != "user\n\nmako" {
		t.Fatalf("MergeDeveloperInstructions(user, mako) = %q", got)
	}
}

func TestCodexTOMLStringCompactEscapes(t *testing.T) {
	in := "line1\nline2\r\n\tindented \"q\" \\slash \x00\x1b\x7f"
	got := tomlString(in)
	want := `"line1\nline2\r\n\tindented \"q\" \\slash \u0000\u001B\u007F"`
	if got != want {
		t.Fatalf("tomlString() = %s, want %s", got, want)
	}
	for _, legacy := range []string{`\u000A`, `\u000D`, `\u0009`} {
		if strings.Contains(got, legacy) {
			t.Fatalf("tomlString() used verbose escape %s in %s", legacy, got)
		}
	}
	var doc struct {
		V string `toml:"v"`
	}
	if _, err := toml.Decode("v = "+got, &doc); err != nil {
		t.Fatalf("toml.Decode failed: %v", err)
	}
	if doc.V != in {
		t.Fatalf("round-trip = %q, want %q", doc.V, in)
	}
}

func TestCodexWithInstructionsUnixArgvSizeLimit(t *testing.T) {
	prevGOOS := targetGOOS
	targetGOOS = "linux"
	t.Cleanup(func() { targetGOOS = prevGOOS })

	a := New()
	emptyHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": emptyHome}

	// Single encoded arg ("developer_instructions=" + quoted text) exactly at maxUnixArgBytes succeeds.
	overhead := len(`developer_instructions=""`)
	fitText := strings.Repeat("x", maxUnixArgBytes-overhead)
	lFit := agent.Launch{Env: env, Command: []string{"codex", "--model", "gpt-5"}}
	if !a.WithInstructions(&lFit, fitText, "") {
		t.Fatal("expected exact maxUnixArgBytes arg to succeed")
	}
	if got := extractSingleDevInstructions(t, lFit.Command); got != fitText {
		t.Fatalf("fit text len = %d, want %d", len(got), len(fitText))
	}

	// Exceeding maxUnixArgBytes by 1 byte fails closed without mutating l.Command.
	overText := strings.Repeat("x", maxUnixArgBytes-overhead+1)
	orig := []string{"codex", "--model", "gpt-5"}
	lOver := agent.Launch{Env: env, Command: slices.Clone(orig)}
	if a.WithInstructions(&lOver, overText, "") {
		t.Fatal("expected oversized Unix arg to return false")
	}
	if !slices.Equal(lOver.Command, orig) {
		t.Fatalf("oversized Unix arg mutated command: %q", lOver.Command)
	}
}

func TestCodexWithInstructionsWindowsBatchShimAndCmdLineLimit(t *testing.T) {
	prevGOOS := targetGOOS
	t.Cleanup(func() { targetGOOS = prevGOOS })

	a := New()
	emptyHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": emptyHome}

	// On Windows, .cmd/.bat argv[0] shims fall back to MCP without mutating l.Command.
	targetGOOS = "windows"
	for _, shim := range []string{
		`codex.cmd`,
		`codex.CMD`,
		`codex.bat`,
		`codex.BAT`,
		`C:\Users\dev\AppData\Roaming\npm\codex.cmd`,
		`C:\tools\bin\codex.Bat`,
	} {
		orig := []string{shim, "--model", "gpt-5"}
		l := agent.Launch{Env: env, Command: slices.Clone(orig)}
		if a.WithInstructions(&l, "mako rule", "") {
			t.Fatalf("Windows shim %q returned true, want false", shim)
		}
		if !slices.Equal(l.Command, orig) {
			t.Fatalf("Windows shim %q mutated command: %q", shim, l.Command)
		}
	}

	// Native .exe on Windows succeeds when within the 24 KiB command-line cap.
	lExe := agent.Launch{Env: env, Command: []string{`C:\Program Files\codex\codex.exe`, "--model", "gpt-5"}}
	if !a.WithInstructions(&lExe, "mako rule", "") {
		t.Fatal("Windows .exe within limit returned false")
	}
	if got := extractSingleDevInstructions(t, lExe.Command); got != "mako rule" {
		t.Fatalf("Windows .exe merged = %q", got)
	}

	// Exceeding the 24 KiB Windows command-line cap fails closed without mutating l.Command.
	origWin := []string{`C:\Program Files\codex\codex.exe`, "--model", "gpt-5"}
	lWinOver := agent.Launch{Env: env, Command: slices.Clone(origWin)}
	if a.WithInstructions(&lWinOver, strings.Repeat("a", maxWindowsCmdLineUnits), "") {
		t.Fatal("expected oversized Windows command line to return false")
	}
	if !slices.Equal(lWinOver.Command, origWin) {
		t.Fatalf("oversized Windows command line mutated command: %q", lWinOver.Command)
	}

	// Non-BMP runes count as 2 UTF-16 code units on Windows.
	lSurrogate := agent.Launch{Env: env, Command: slices.Clone(origWin)}
	if a.WithInstructions(&lSurrogate, strings.Repeat("😀", maxWindowsCmdLineUnits/2), "") {
		t.Fatal("expected surrogate-pair Windows command line over limit to return false")
	}
	if !slices.Equal(lSurrogate.Command, origWin) {
		t.Fatalf("surrogate-pair overflow mutated command: %q", lSurrogate.Command)
	}

	// On Unix, a binary named codex.cmd is not a Windows cmd.exe shim.
	targetGOOS = "linux"
	lUnixCmd := agent.Launch{Env: env, Command: []string{"/usr/local/bin/codex.cmd"}}
	if !a.WithInstructions(&lUnixCmd, "mako rule", "") {
		t.Fatal("Unix binary ending in .cmd should not be rejected")
	}
}

func TestCodexRecordedInstructions(t *testing.T) {
	a := New()
	const id = "11111111-1111-4111-8111-111111111111"

	for _, tc := range []struct {
		name         string
		cmd          []string
		wantRecorded bool
	}{
		{"empty", nil, false},
		{"new session", []string{"codex"}, false},
		{"profile named resume", []string{"codex", "-p", "resume"}, false},
		{"profile named fork", []string{"codex", "--profile", "fork"}, false},
		{"model named resume", []string{"codex", "-m", "resume"}, false},
		{"image named resume", []string{"codex", "-i", "resume"}, false},
		{"double-dash resume", []string{"codex", "--", "resume", id}, false},
		{"double-dash fork", []string{"codex", "--", "fork", id}, false},
		{"positional prompt before resume", []string{"codex", "explain", "resume"}, false},
		{"positional prompt before fork", []string{"codex", "explain", "fork"}, false},
		{"resume subcommand", []string{"codex", "resume", id}, true},
		{"resume after valued flags", []string{"codex", "-p", "work", "resume", id}, true},
		{"fork subcommand", []string{"codex", "fork", id}, true},
		{"fork after valued flags", []string{"codex", "-c", "model=\"o3\"", "fork", id}, true},
		{"last picker flag", []string{"codex", "--last"}, true},
		{"all picker flag", []string{"codex", "--all"}, true},
		{"fork flag", []string{"codex", "--fork"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotRecorded, gotFresh := a.RecordedInstructions(tc.cmd)
			if gotRecorded != tc.wantRecorded || len(gotFresh) != 0 {
				t.Errorf("RecordedInstructions(%q) = (%v, %q), want (%v, nil)",
					tc.cmd, gotRecorded, gotFresh, tc.wantRecorded)
			}
		})
	}
}

func FuzzCodexWithInstructions(f *testing.F) {
	f.Add("-c\x00developer_instructions=\"a\"\x00--model\x00gpt-5", "TeX $x^2$")
	f.Add("--config=developer_instructions=raw\x00--\x00-c\x00developer_instructions=pos", "line1\nline2")
	f.Add("-cdeveloper_instructions=\"x\"\x00resume\x0011111111-1111-4111-8111-111111111111", "rule \"quoted\" \\path")

	a := New()
	emptyHome := f.TempDir()
	f.Fuzz(func(t *testing.T, rawArgs, text string) {
		if strings.TrimSpace(text) == "" || !utf8.ValidString(text) {
			return
		}
		var args []string
		if rawArgs != "" {
			args = strings.Split(rawArgs, "\x00")
		}
		orig := append([]string{"codex"}, args...)
		l := agent.Launch{
			Env:     map[string]string{"CODEX_HOME": emptyHome},
			Command: slices.Clone(orig),
		}
		ok := a.WithInstructions(&l, text, "")
		if !ok {
			if !slices.Equal(l.Command, orig) {
				t.Fatalf("failed WithInstructions mutated command: %q vs %q", l.Command, orig)
			}
			return
		}
		got := extractSingleDevInstructions(t, l.Command)
		if !strings.HasSuffix(got, text) {
			t.Fatalf("merged %q does not end with %q", got, text)
		}
	})
}

// An override would replace a project's own developer_instructions, so where
// Codex reads some from the project, delivery is left to MCP.
func TestCodexWithInstructionsKeepsProjectInstructions(t *testing.T) {
	root := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const own = "developer_instructions = \"project rule\"\n"
	write("home/.codex/config.toml", "developer_instructions = \"user rule\"\n")
	write("home/plain/.git/HEAD", "")
	write("home/plain/.codex/config.toml", "model = \"gpt-5\"\n")
	write("repo/.git/HEAD", "")
	write("repo/.codex/config.toml", own)
	write("repo/sub/file", "")
	write("loose/.codex/config.toml", own)
	write("loose/sub/file", "")

	for _, tc := range []struct {
		name, dir string
		args      []string
		native    bool
	}{
		{"project without instructions", "home/plain", nil, true},
		{"the user's config is not a project's", "home", nil, true},
		{"project root", "repo", nil, false},
		{"below the project root", "repo/sub", nil, false},
		{"profile", "repo", []string{"-p", "work"}, false},
		{"command line outranks the project", "repo", []string{"-c", `developer_instructions="cli rule"`}, true},
		{"--cd into the project", "home/plain", []string{"--cd", filepath.Join(root, "repo")}, false},
		{"relative -C into the project", "home/plain", []string{"-C", "../../repo"}, false},
		{"outside a repository, own config", "loose", nil, false},
		{"outside a repository, parent's config", "loose/sub", nil, true},
		{"no directory", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.dir
			if dir != "" {
				dir = filepath.Join(root, dir)
			}
			command := append([]string{"codex"}, tc.args...)
			l := agent.Launch{
				Env:     map[string]string{"CODEX_HOME": filepath.Join(root, "home/.codex")},
				Dir:     dir,
				Command: slices.Clone(command),
			}
			if got := New().WithInstructions(&l, "mako rule", ""); got != tc.native {
				t.Fatalf("WithInstructions = %v, want %v", got, tc.native)
			}
			if !tc.native && !slices.Equal(l.Command, command) {
				t.Fatalf("command changed: %q", l.Command)
			}
		})
	}

	t.Run("symlinked CODEX_HOME is not treated as a project config", func(t *testing.T) {
		alias := filepath.Join(root, "codex-home-link")
		if err := os.Symlink(filepath.Join(root, "home/.codex"), alias); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		l := agent.Launch{
			Env:     map[string]string{"CODEX_HOME": alias},
			Dir:     filepath.Join(root, "home"),
			Command: []string{"codex"},
		}
		if got := New().WithInstructions(&l, "mako rule", ""); !got {
			t.Fatalf("WithInstructions = false, want true when CODEX_HOME aliases home/.codex")
		}
	})

	t.Run("relative dir still walks up to project root", func(t *testing.T) {
		t.Chdir(filepath.Join(root, "repo"))
		l := agent.Launch{
			Env:     map[string]string{"CODEX_HOME": filepath.Join(root, "home/.codex")},
			Dir:     "sub",
			Command: []string{"codex"},
		}
		if got := New().WithInstructions(&l, "mako rule", ""); got {
			t.Fatalf("WithInstructions = true, want false for relative dir below repo root")
		}
	})
}

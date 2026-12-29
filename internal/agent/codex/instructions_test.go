package codex

import (
	"encoding/json"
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

func TestCodexAppServerDeveloperInstructionsParamsAndHelpers(t *testing.T) {
	if got := appserver.MergeDeveloperInstructions("", "mako"); got != "mako" {
		t.Fatalf("MergeDeveloperInstructions(empty, mako) = %q", got)
	}
	if got := appserver.MergeDeveloperInstructions("user", ""); got != "user" {
		t.Fatalf("MergeDeveloperInstructions(user, empty) = %q", got)
	}
	if got := appserver.MergeDeveloperInstructions("user\n", "mako"); got != "user\n\nmako" {
		t.Fatalf("MergeDeveloperInstructions(user, mako) = %q", got)
	}

	rawStart, err := json.Marshal(appserver.ThreadStartParams{
		Cwd:                   "/work",
		DeveloperInstructions: "merged instructions",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawStart), `"developerInstructions":"merged instructions"`) {
		t.Fatalf("ThreadStartParams JSON = %s", rawStart)
	}

	rawResume, err := json.Marshal(appserver.ThreadResumeParams{
		ThreadID:              "t1",
		DeveloperInstructions: "merged resume",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawResume), `"developerInstructions":"merged resume"`) {
		t.Fatalf("ThreadResumeParams JSON = %s", rawResume)
	}

	var cfg appserver.ConfigReadResult
	if err := json.Unmarshal([]byte(`{"config":{"developer_instructions":"from server"}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Config.DeveloperInstructions != "from server" {
		t.Fatalf("ConfigReadResult.Config.DeveloperInstructions = %q", cfg.Config.DeveloperInstructions)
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
		l := agent.Launch{
			Env:     map[string]string{"CODEX_HOME": emptyHome},
			Command: append([]string{"codex"}, args...),
		}
		if !a.WithInstructions(&l, text, "") {
			t.Fatal("WithInstructions returned false for non-empty text")
		}
		got := extractSingleDevInstructions(t, l.Command)
		if !strings.HasSuffix(got, text) {
			t.Fatalf("merged %q does not end with %q", got, text)
		}
	})
}

package spec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAnAgentWrittenAsItsCommandStillReads(t *testing.T) {
	var agents map[string]Agent
	if err := json.Unmarshal([]byte(`{"claude": ["claude", "--fast"], "codex": {"command": ["codex"], "args": ["-q"]}}`), &agents); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(agents["claude"].Command, []string{"claude", "--fast"}) || !slices.Equal(agents["codex"].Args, []string{"-q"}) {
		t.Fatalf("agents = %+v", agents)
	}
}

func TestABuiltinNeedsNoCommandOfItsOwn(t *testing.T) {
	a, ok := Lookup("shell", map[string]Agent{"shell": {Args: []string{"-l"}}})
	if !ok || !slices.Equal(a.Command, Builtin["shell"]) || !slices.Equal(a.Args, []string{"-l"}) {
		t.Fatalf("shell = %+v", a)
	}
	c, ok := Lookup("claude", map[string]Agent{"claude": {Args: []string{"--verbose"}}})
	if !ok || !slices.Equal(c.Command, Builtin["claude"]) || !slices.Equal(c.Args, []string{"--verbose"}) {
		t.Fatalf("claude = %+v", c)
	}
}

// onPath puts programs that do nothing on a PATH of their own, with none of
// the ones mako installs.
func onPath(t testing.TB, programs ...string) {
	dir := t.TempDir()
	for _, p := range programs {
		if err := os.WriteFile(filepath.Join(dir, p), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("MAKO_HOME", dir)
	t.Setenv("SHELL", filepath.Join(dir, "sh"))
}

func TestTargets(t *testing.T) {
	onPath(t, "claude", "codex", "sh")
	agents := map[string]Agent{"claude": {Profiles: []Profile{{Name: "opus"}, {Name: "work"}}}}
	got := Targets(agents)
	want := []string{"claude", "claude:opus", "claude:work", "codex"}
	if !slices.Equal(got, want) {
		t.Fatalf("targets = %q, want %q: the shell is not an agent", got, want)
	}
	// A node's daemon starts the shell as it does an agent.
	if got := Targets(WithShell(agents, Shell{})); !slices.Contains(got, ShellName) {
		t.Fatalf("targets with the shell = %q", got)
	}
	if a, p := SplitTarget("claude:opus"); a != "claude" || p != "opus" || Target(a, p) != "claude:opus" {
		t.Fatal("a target does not split into its agent and profile")
	}
}

func TestSplitArgsReadsWhatJoinArgsWrites(t *testing.T) {
	for _, args := range [][]string{
		{"--model", "opus"},
		{"--append-system-prompt", "be brief, it's late"},
		{"", `a"b`, `c\d`, "$HOME", "x y"},
	} {
		got, err := SplitArgs(JoinArgs(args))
		if err != nil || !slices.Equal(got, args) {
			t.Fatalf("%q became %q (%v) through %s", args, got, err, JoinArgs(args))
		}
	}
	got, err := SplitArgs(`--a "two words" three\ four 'it''s'`)
	if err != nil || !slices.Equal(got, []string{"--a", "two words", "three four", "its"}) {
		t.Fatalf("split = %q, %v", got, err)
	}
	// A Windows path keeps its backslashes.
	got, err = SplitArgs(`C:\tools\claude.exe --add-dir \\server\share C:\with\ space\`)
	if err != nil || !slices.Equal(got, []string{`C:\tools\claude.exe`, "--add-dir", `\\server\share`, `C:\with space\`}) {
		t.Fatalf("split = %q, %v", got, err)
	}
	if _, err := SplitArgs(`"open`); err == nil {
		t.Fatal("an unterminated quote was accepted")
	}
}

func TestAnAgentNotInstalledIsNotOffered(t *testing.T) {
	onPath(t, "claude", "codex", "sh")
	yes, no := true, false
	agents := map[string]Agent{
		"agy":   {Enabled: &yes}, // turned on, though not found
		"codex": {Enabled: &no},  // turned off, though found
	}
	got := Offered(agents)
	if want := []string{"agy", "claude"}; !slices.Equal(got, want) {
		t.Fatalf("offered %q, want %q", got, want)
	}
	if !slices.Contains(Names(agents), "codex") || !slices.Contains(Names(agents), "opencode") {
		t.Fatal("an agent not offered left the names a node can start")
	}
	if !(Agent{Command: []string{"claude", "--x"}}).Installed() || (Agent{Command: []string{"nowhere-to-be-found"}}).Installed() {
		t.Fatal("installed misread the PATH")
	}
}

// A program found is taken to be there for a while, without allocating,
// on the PATH it was found on: another PATH looks it up again.
func TestInstalledLooksUpOnlyOnceAWhile(t *testing.T) {
	onPath(t, "claude")
	found := os.Getenv("PATH")
	if !installed("claude") {
		t.Fatal("claude not found on the PATH")
	}
	if n := testing.AllocsPerRun(100, func() { installed("claude") }); n != 0 {
		t.Fatalf("%v allocations for a program looked up already", n)
	}
	t.Setenv("PATH", t.TempDir())
	if installed("claude") {
		t.Fatal("claude found on a PATH it is not on: the lookup on another PATH was taken")
	}
	t.Setenv("PATH", found)
	if !installed("claude") {
		t.Fatal("claude not found on its PATH again")
	}
}

func BenchmarkInstalled(b *testing.B) {
	onPath(b, "claude")
	// A PATH as long as a user's.
	b.Setenv("PATH", os.Getenv("PATH")+strings.Repeat(":/opt/homebrew/bin", 20))
	b.ReportAllocs()
	for b.Loop() {
		installed("claude")
	}
}

func TestACPProtocolValidation(t *testing.T) {
	a := Agent{
		Command:  []string{"my-acp", "--acp"},
		Protocol: ProtocolACP,
		ACP:      &ACPSettings{Version: "v2", AllowFS: true, AuthMethod: "oauth"},
	}
	if !a.IsACP() {
		t.Fatal("expected IsACP() == true")
	}
	if err := a.ValidateProtocol(); err != nil {
		t.Fatalf("ValidateProtocol: %v", err)
	}
	if got, err := a.ACP.EffectiveVersion(); err != nil || got != ACPVersion2 {
		t.Fatalf("EffectiveVersion = %q, %v", got, err)
	}
	badProto := Agent{Command: []string{"x"}, Protocol: "bogus"}
	if err := badProto.ValidateProtocol(); err == nil {
		t.Fatal("expected error for unknown protocol")
	}
	badVer := Agent{Command: []string{"x"}, Protocol: ProtocolACP, ACP: &ACPSettings{Version: "v99"}}
	if err := badVer.ValidateProtocol(); err == nil {
		t.Fatal("expected error for unknown acp.version")
	}
}

func TestLiftYoloArgsAndEffectivePermission(t *testing.T) {
	cleaned, lifted := LiftYoloArgs("claude", []string{"--verbose", "--dangerously-skip-permissions", "--model", "opus"})
	if !lifted || !slices.Equal(cleaned, []string{"--verbose", "--model", "opus"}) {
		t.Fatalf("claude lifted=%v cleaned=%q", lifted, cleaned)
	}
	cleaned, lifted = LiftYoloArgs("codex", []string{"--yolo", "-m", "o3"})
	if !lifted || !slices.Equal(cleaned, []string{"-m", "o3"}) {
		t.Fatalf("codex lifted=%v cleaned=%q", lifted, cleaned)
	}
	no := false
	a := Agent{
		Args: []string{"--verbose", "--dangerously-skip-permissions"},
		Profiles: []Profile{
			{Name: "inherit"},
			{Name: "safe", Yolo: &no},
			{Name: "normal", Permission: PermissionDefault},
		},
	}
	if !a.EffectiveYolo("claude") || !a.Profiles[0].EffectiveYolo("claude", a) || a.Profiles[1].EffectiveYolo("claude", a) || a.Profiles[2].EffectiveYolo("claude", a) {
		t.Fatal("unexpected EffectiveYolo")
	}
}

func TestAllowMetaPromptLegacyAbsorptionAndMarshal(t *testing.T) {
	t.Run("agent absorbs legacy allow_template when allow_meta_prompt absent", func(t *testing.T) {
		var a Agent
		if err := json.Unmarshal([]byte(`{"command":["claude"],"allow_template":false}`), &a); err != nil {
			t.Fatal(err)
		}
		if a.AllowMetaPrompt == nil || *a.AllowMetaPrompt || a.MetaPromptAllowed() {
			t.Fatalf("got AllowMetaPrompt=%v allowed=%v, want &false", a.AllowMetaPrompt, a.MetaPromptAllowed())
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		if !strings.Contains(s, `"allow_meta_prompt":false`) || strings.Contains(s, `"allow_template"`) {
			t.Fatalf("unexpected marshaled JSON: %s", s)
		}
	})

	t.Run("agent explicit allow_meta_prompt takes precedence over legacy allow_template", func(t *testing.T) {
		var a1, a2 Agent
		if err := json.Unmarshal([]byte(`{"command":["claude"],"allow_meta_prompt":true,"allow_template":false}`), &a1); err != nil {
			t.Fatal(err)
		}
		if a1.AllowMetaPrompt == nil || !*a1.AllowMetaPrompt || !a1.MetaPromptAllowed() {
			t.Fatalf("a1: got %v, want &true", a1.AllowMetaPrompt)
		}
		if err := json.Unmarshal([]byte(`{"command":["claude"],"allow_meta_prompt":false,"allow_template":true}`), &a2); err != nil {
			t.Fatal(err)
		}
		if a2.AllowMetaPrompt == nil || *a2.AllowMetaPrompt || a2.MetaPromptAllowed() {
			t.Fatalf("a2: got %v, want &false", a2.AllowMetaPrompt)
		}
	})

	t.Run("agent null allow_meta_prompt falls back to legacy allow_template", func(t *testing.T) {
		var a Agent
		if err := json.Unmarshal([]byte(`{"command":["claude"],"allow_meta_prompt":null,"allow_template":false}`), &a); err != nil {
			t.Fatal(err)
		}
		if a.AllowMetaPrompt == nil || *a.AllowMetaPrompt {
			t.Fatalf("got %v, want &false", a.AllowMetaPrompt)
		}
	})

	t.Run("agent defaults to allowed when unset", func(t *testing.T) {
		var a Agent
		if err := json.Unmarshal([]byte(`{"command":["claude"]}`), &a); err != nil {
			t.Fatal(err)
		}
		if a.AllowMetaPrompt != nil || !a.MetaPromptAllowed() {
			t.Fatalf("got AllowMetaPrompt=%v allowed=%v, want nil / true", a.AllowMetaPrompt, a.MetaPromptAllowed())
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "allow_meta_prompt") || strings.Contains(string(raw), "allow_template") {
			t.Fatalf("unset AllowMetaPrompt should be omitted: %s", raw)
		}
	})

	t.Run("profile absorbs legacy allow_template and respects explicit allow_meta_prompt", func(t *testing.T) {
		var a Agent
		rawIn := `{
			"command": ["claude"],
			"profiles": [
				{"name": "legacy-off", "allow_template": false},
				{"name": "legacy-on", "allow_template": true},
				{"name": "both-meta-true", "allow_meta_prompt": true, "allow_template": false},
				{"name": "both-meta-false", "allow_meta_prompt": false, "allow_template": true},
				{"name": "unset"}
			]
		}`
		if err := json.Unmarshal([]byte(rawIn), &a); err != nil {
			t.Fatal(err)
		}
		if len(a.Profiles) != 5 {
			t.Fatalf("got %d profiles, want 5", len(a.Profiles))
		}
		if p := a.Profiles[0]; p.AllowMetaPrompt == nil || *p.AllowMetaPrompt || p.EffectiveMetaPromptAllowed(a) {
			t.Fatalf("legacy-off: %+v", p)
		}
		if p := a.Profiles[1]; p.AllowMetaPrompt == nil || !*p.AllowMetaPrompt || !p.EffectiveMetaPromptAllowed(a) {
			t.Fatalf("legacy-on: %+v", p)
		}
		if p := a.Profiles[2]; p.AllowMetaPrompt == nil || !*p.AllowMetaPrompt || !p.EffectiveMetaPromptAllowed(a) {
			t.Fatalf("both-meta-true: %+v", p)
		}
		if p := a.Profiles[3]; p.AllowMetaPrompt == nil || *p.AllowMetaPrompt || p.EffectiveMetaPromptAllowed(a) {
			t.Fatalf("both-meta-false: %+v", p)
		}
		if p := a.Profiles[4]; p.AllowMetaPrompt != nil || !p.EffectiveMetaPromptAllowed(a) {
			t.Fatalf("unset: %+v", p)
		}
		out, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), `"allow_template"`) {
			t.Fatalf("marshaled profiles leaked allow_template: %s", out)
		}
		if !strings.Contains(string(out), `"allow_meta_prompt":false`) || !strings.Contains(string(out), `"allow_meta_prompt":true`) {
			t.Fatalf("marshaled profiles missing allow_meta_prompt: %s", out)
		}
	})
}

// A profile takes its agent's value for each switch it leaves unset, and keeps
// its own, on or off, through JSON.
func TestProfileInheritsAgentSwitches(t *testing.T) {
	switches := []struct {
		name      string
		def       bool
		set       func(*Agent, *Profile, *bool, *bool)
		effective func(Profile, Agent) bool
	}{
		{"allow_agent", true, func(a *Agent, p *Profile, av, pv *bool) { a.AllowAgent, p.AllowAgent = av, pv }, Profile.EffectiveAgentAllowed},
		{"allow_meta_prompt", true, func(a *Agent, p *Profile, av, pv *bool) { a.AllowMetaPrompt, p.AllowMetaPrompt = av, pv }, Profile.EffectiveMetaPromptAllowed},
		{"commit_signature", false, func(a *Agent, p *Profile, av, pv *bool) { a.Claude.CommitSignature, p.Claude.CommitSignature = av, pv }, Profile.EffectiveCommitSignature},
	}
	states := map[string]*bool{"unset": nil, "on": new(true), "off": new(false)}
	for _, sw := range switches {
		for agentState, av := range states {
			for profileState, pv := range states {
				t.Run(sw.name+"/agent "+agentState+"/profile "+profileState, func(t *testing.T) {
					want := sw.def
					if av != nil {
						want = *av
					}
					if pv != nil {
						want = *pv
					}
					a, p := Agent{Command: []string{"claude"}}, Profile{Name: "p"}
					sw.set(&a, &p, av, pv)
					a.Profiles = []Profile{p}

					raw, err := json.Marshal(a)
					if err != nil {
						t.Fatal(err)
					}
					var read Agent
					if err := json.Unmarshal(raw, &read); err != nil {
						t.Fatal(err)
					}
					if got := sw.effective(read.Profiles[0], read); got != want {
						t.Fatalf("got %v, want %v from %s", got, want, raw)
					}
				})
			}
		}
	}
}

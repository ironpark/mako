package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestClaudeHooksAreSettings(t *testing.T) {
	claude := New()
	l := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	ok := claude.WithHooks(&l, "'/bin/makod' hook '/run/h.sock'", "'/bin/makod' statusline '/run/h.sock'", "")
	got := l.Command
	if !ok || len(got) != 5 || got[3] != "--settings" {
		t.Fatalf("hook=%q %v", got, ok)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct{ Type, Command string }
		}
		StatusLine struct{ Type, Command string }
	}
	if err := json.Unmarshal([]byte(got[4]), &settings); err != nil {
		t.Fatal(err)
	}
	if h := settings.Hooks["SessionStart"]; len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Type != "command" || h[0].Hooks[0].Command != "'/bin/makod' hook '/run/h.sock'" {
		t.Fatalf("settings=%s", got[4])
	}
	if sl := settings.StatusLine; sl.Type != "command" || sl.Command != "'/bin/makod' statusline '/run/h.sock'" {
		t.Fatalf("no status line: %s", got[4])
	}
	// Claude's handling of a second --settings is undocumented.
	if claude.WithHooks(&agent.Launch{Command: []string{"claude", "--settings=/mine.json"}}, "h", "s", "") {
		t.Fatal("hook replaced the user's own settings")
	}
	if h := settings.Hooks["PermissionRequest"]; len(h) != 1 || h[0].Hooks[0].Command != "'/bin/makod' hook '/run/h.sock'" {
		t.Fatalf("no approval hook: %s", got[4])
	}
	if ev, ok := claude.Event([]byte(`{"hook_event_name":"SessionStart","session_id":"s","transcript_path":"/p"}`)); !ok || ev.Kind != agent.Started || ev.SessionID != "s" || ev.Transcript != "/p" {
		t.Fatalf("parse=%+v %v", ev, ok)
	}
	if ev, ok := claude.Event([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`)); !ok || ev.Kind != agent.Approval || ev.Tool != "Bash" || string(ev.Input) != `{"command":"ls"}` {
		t.Fatalf("parse=%+v %v", ev, ok)
	}
	if kind, _ := claude.Tool("AskUserQuestion", nil); kind != protocol.ToolQuestion {
		t.Fatalf("AskUserQuestion is a %q", kind)
	}
	if ev, ok := claude.Event([]byte(`{"hook_event_name":"Notification","notification_type":"elicitation_dialog"}`)); !ok || ev.Kind != agent.Waiting {
		t.Fatalf("notification=%+v %v", ev, ok)
	}
	for _, step := range []struct {
		input string
		kind  agent.EventKind
	}{
		{`{"hook_event_name":"SubagentStart","session_id":"s","agent_id":"sub"}`, agent.ChildStarted},
		{`{"hook_event_name":"SubagentStop","session_id":"s","agent_id":"sub"}`, agent.ChildStopped},
		{`{"hook_event_name":"StopFailure","session_id":"s"}`, agent.Idle},
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt","session_id":"s"}`, agent.Idle},
	} {
		ev, ok := claude.Event([]byte(step.input))
		if !ok || ev.Kind != step.kind || ev.SessionID != "s" {
			t.Fatalf("%s: %+v, %v", step.input, ev, ok)
		}
		if (step.kind == agent.ChildStarted || step.kind == agent.ChildStopped) && ev.AgentID != "sub" {
			t.Fatal("child identity lost")
		}
	}
	for _, event := range []string{"SubagentStart", "SubagentStop", "StopFailure"} {
		if len(settings.Hooks[event]) == 0 {
			t.Fatalf("%s is not installed", event)
		}
	}
	for _, other := range []string{`{"hook_event_name":"SessionStart","session_id":"s","agent_id":"sub"}`, `not json`, `{}`} {
		if _, ok := claude.Event([]byte(other)); ok {
			t.Errorf("%s taken", other)
		}
	}
}

func TestClaudeWithHooksMergesExistingSettings(t *testing.T) {
	c := New()
	// Inline JSON --settings merges Mako hooks alongside user hooks and sets statusLine.
	l1 := agent.Launch{Command: []string{"claude", "--settings", `{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user"}]}]}}`}}
	if !c.WithHooks(&l1, "/bin/makod hook /s", "/bin/makod statusline /s", "") {
		t.Fatal("WithHooks returned false for valid inline --settings")
	}
	var merged map[string]any
	if err := json.Unmarshal([]byte(l1.Command[2]), &merged); err != nil {
		t.Fatalf("invalid merged JSON: %v", err)
	}
	if merged["model"] != "opus" {
		t.Fatalf("lost user setting: %+v", merged)
	}
	hooksMap, _ := merged["hooks"].(map[string]any)
	stopList, _ := hooksMap["Stop"].([]any)
	if len(stopList) != 2 {
		t.Fatalf("expected user Stop hook preserved alongside Mako's, got %+v", stopList)
	}
	if merged["statusLine"] == nil {
		t.Fatalf("expected statusLine added: %+v", merged)
	}

	// File path --settings with explicit user statusLine preserves user statusLine.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "custom.json")
	if err := os.WriteFile(cfgPath, []byte(`{"statusLine":{"type":"command","command":"my-status"},"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l2 := agent.Launch{Command: []string{"claude", "--settings=" + cfgPath}}
	if !c.WithHooks(&l2, "/bin/makod hook /s", "/bin/makod statusline /s", "") {
		t.Fatal("WithHooks returned false for readable --settings file")
	}
	raw := strings.TrimPrefix(l2.Command[1], "--settings=")
	var merged2 map[string]any
	if err := json.Unmarshal([]byte(raw), &merged2); err != nil {
		t.Fatalf("invalid merged file JSON: %v", err)
	}
	sl, _ := merged2["statusLine"].(map[string]any)
	if sl["command"] != "my-status" || merged2["theme"] != "dark" || merged2["hooks"] == nil {
		t.Fatalf("unexpected merged2: %+v", merged2)
	}
}

func TestClaudeWithCommitSignature(t *testing.T) {
	c := New()

	// Enabled leaves command untouched.
	lOn := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	c.WithCommitSignature(&lOn, true)
	if len(lOn.Command) != 3 {
		t.Fatalf("enabled modified command: %q", lOn.Command)
	}

	// Disabled adds --settings with attribution.commit = "" and attribution.pr = "".
	lOff := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	c.WithCommitSignature(&lOff, false)
	if len(lOff.Command) != 5 || lOff.Command[3] != "--settings" || lOff.Command[4] != `{"attribution":{"commit":"","pr":""}}` {
		t.Fatalf("disabled command = %q", lOff.Command)
	}

	// WithHooks merges cleanly into the --settings added by WithCommitSignature.
	if !c.WithHooks(&lOff, "/bin/makod hook /s", "/bin/makod statusline /s", "") {
		t.Fatal("WithHooks failed after WithCommitSignature")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(lOff.Command[4]), &doc); err != nil {
		t.Fatalf("invalid merged JSON: %v", err)
	}
	attr, _ := doc["attribution"].(map[string]any)
	if v, ok := attr["commit"].(string); !ok || v != "" {
		t.Fatalf("attribution.commit lost after WithHooks: %+v", doc)
	}
	if v, ok := attr["pr"].(string); !ok || v != "" {
		t.Fatalf("attribution.pr lost after WithHooks: %+v", doc)
	}
	if doc["hooks"] == nil || doc["statusLine"] == nil {
		t.Fatalf("hooks/statusLine missing: %+v", doc)
	}

	// Disabling clears both commit and pr attribution while preserving unrelated settings.
	lExisting := agent.Launch{Command: []string{"claude", "--settings", `{"theme":"dark","attribution":{"pr":"custom"}}`}}
	c.WithCommitSignature(&lExisting, false)
	var doc2 map[string]any
	if err := json.Unmarshal([]byte(lExisting.Command[2]), &doc2); err != nil {
		t.Fatal(err)
	}
	attr2, _ := doc2["attribution"].(map[string]any)
	if doc2["theme"] != "dark" || attr2["pr"] != "" || attr2["commit"] != "" {
		t.Fatalf("unexpected merged attribution: %+v", doc2)
	}

	// Preserves attribution: false without overwriting it.
	lFalse := agent.Launch{Command: []string{"claude", "--settings", `{"attribution":false}`}}
	c.WithCommitSignature(&lFalse, false)
	var doc3 map[string]any
	if err := json.Unmarshal([]byte(lFalse.Command[2]), &doc3); err != nil {
		t.Fatal(err)
	}
	if b, ok := doc3["attribution"].(bool); !ok || b {
		t.Fatalf("expected attribution=false preserved, got %+v", doc3)
	}
}

func TestClaudeWithAgentsMDFallback(t *testing.T) {
	c := New()

	// Enabled sets pluginConfigs["agents-md@builtin"].options.instructionFiles = "claude-md-or-agents-md".
	lOn := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	c.WithAgentsMDFallback(&lOn, true)
	wantOn := `{"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
	if len(lOn.Command) != 5 || lOn.Command[3] != "--settings" || lOn.Command[4] != wantOn {
		t.Fatalf("enabled command = %q, want settings %s", lOn.Command, wantOn)
	}

	// Respects an explicit instructionFiles mode already in --settings when enabled.
	lBoth := agent.Launch{Command: []string{"claude", "--settings", `{"pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":{"instructionFiles":"claude-md-and-agents-md"}}}}`}}
	c.WithAgentsMDFallback(&lBoth, true)
	if !strings.Contains(lBoth.Command[2], `"claude-md-and-agents-md"`) {
		t.Fatalf("explicit instructionFiles was overwritten: %q", lBoth.Command[2])
	}

	// Disabled forces "claude-md" (including canonical plugin ID if present).
	c.WithAgentsMDFallback(&lBoth, false)
	var doc map[string]any
	if err := json.Unmarshal([]byte(lBoth.Command[2]), &doc); err != nil {
		t.Fatal(err)
	}
	plugins, _ := doc["pluginConfigs"].(map[string]any)
	for _, pid := range []string{agentsMDCanonicalPluginID, agentsMDCompatPluginID} {
		cfg, _ := plugins[pid].(map[string]any)
		opts, _ := cfg["options"].(map[string]any)
		if opts["instructionFiles"] != "claude-md" {
			t.Fatalf("%s instructionFiles = %v, want claude-md", pid, opts["instructionFiles"])
		}
	}

	// Disabled must NOT broaden stricter policies (like "managed-only") on either plugin ID.
	for _, pid := range []string{agentsMDCanonicalPluginID, agentsMDCompatPluginID} {
		lStrict := agent.Launch{Command: []string{"claude", "--settings", `{"pluginConfigs":{"` + pid + `":{"options":{"instructionFiles":"managed-only"}}}}`}}
		c.WithAgentsMDFallback(&lStrict, false)
		var strictDoc map[string]any
		if err := json.Unmarshal([]byte(lStrict.Command[2]), &strictDoc); err != nil {
			t.Fatal(err)
		}
		pMap, _ := strictDoc["pluginConfigs"].(map[string]any)
		if len(pMap) != 1 {
			t.Fatalf("%s managed-only added extra plugin entry: %+v", pid, pMap)
		}
		cfg, _ := pMap[pid].(map[string]any)
		opts, _ := cfg["options"].(map[string]any)
		if opts["instructionFiles"] != "managed-only" {
			t.Fatalf("%s managed-only was broadened to %v", pid, opts["instructionFiles"])
		}
	}

	// Disabled translates "agents-md" to "claude-md" and preserves "claude-md".
	lAgentsOnly := agent.Launch{Command: []string{"claude", "--settings", `{"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"agents-md"}}}}`}}
	c.WithAgentsMDFallback(&lAgentsOnly, false)
	if !strings.Contains(lAgentsOnly.Command[2], `"instructionFiles":"claude-md"`) {
		t.Fatalf("agents-md mode was not translated to claude-md: %q", lAgentsOnly.Command[2])
	}

	// Project-relative --settings resolves via Launch.Dir instead of daemon CWD.
	projDir := t.TempDir()
	relPath := filepath.Join(projDir, ".claude", "team.json")
	if err := os.MkdirAll(filepath.Dir(relPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relPath, []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lRel := agent.Launch{Command: []string{"claude", "--settings", ".claude/team.json"}, Dir: projDir}
	c.WithAutoMemory(&lRel, false)
	var relDoc map[string]any
	if err := json.Unmarshal([]byte(lRel.Command[2]), &relDoc); err != nil {
		t.Fatalf("relative --settings not merged with Launch.Dir: %q (%v)", lRel.Command, err)
	}
	if relDoc["theme"] != "dark" || relDoc["autoMemoryEnabled"] != false {
		t.Fatalf("unexpected merged relative --settings: %+v", relDoc)
	}
}

func TestClaudeWithAutoMemory(t *testing.T) {
	c := New()

	// Enabled leaves command untouched so Claude's own default/user settings apply.
	lOn := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	c.WithAutoMemory(&lOn, true)
	if len(lOn.Command) != 3 {
		t.Fatalf("enabled modified command: %q", lOn.Command)
	}

	// Disabled sets autoMemoryEnabled=false in --settings and merges cleanly with
	// WithCommitSignature, WithAgentsMDFallback, and WithHooks.
	lOff := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	c.WithCommitSignature(&lOff, false)
	c.WithAgentsMDFallback(&lOff, true)
	c.WithAutoMemory(&lOff, false)
	if !c.WithHooks(&lOff, "/bin/makod hook /s", "/bin/makod statusline /s", "") {
		t.Fatal("WithHooks failed after WithAutoMemory")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(lOff.Command[4]), &doc); err != nil {
		t.Fatal(err)
	}
	if v, ok := doc["autoMemoryEnabled"].(bool); !ok || v {
		t.Fatalf("autoMemoryEnabled = %v (ok=%v), want false", doc["autoMemoryEnabled"], ok)
	}
	if _, ok := doc["hooks"]; !ok {
		t.Fatalf("hooks missing after merging WithAutoMemory: %+v", doc)
	}
}

func TestClaudeWithFastInitialFastModeAndStatus(t *testing.T) {
	c := New()

	// WithFast merges with WithCommitSignature and WithHooks cleanly.
	l := agent.Launch{Command: []string{"claude", "--model", "opus"}}
	c.WithCommitSignature(&l, false)
	c.WithFast(&l, true)
	if !c.WithHooks(&l, "/bin/makod hook /s", "/bin/makod statusline /s", "") {
		t.Fatal("WithHooks failed after WithFast")
	}
	if fast, ok := c.InitialFastMode(l); !ok || !fast {
		t.Fatalf("InitialFastMode(--settings fastMode=true) = %v, %v; want true, true", fast, ok)
	}

	// Explicit false overrides user settings.json fastMode: true.
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, "settings.json"), []byte(`{"fastMode":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lUserOnly := agent.Launch{Command: []string{"claude"}, Env: map[string]string{"CLAUDE_CONFIG_DIR": cfgDir}}
	if fast, ok := c.InitialFastMode(lUserOnly); !ok || !fast {
		t.Fatalf("InitialFastMode(user settings) = %v, %v; want true, true", fast, ok)
	}
	c.WithFast(&lUserOnly, false)
	if fast, ok := c.InitialFastMode(lUserOnly); !ok || fast {
		t.Fatalf("InitialFastMode(explicit false over user true) = %v, %v; want false, true", fast, ok)
	}

	// Status parses fast_mode boolean when present.
	uOn := c.Status([]byte(`{"fast_mode":true,"context_window":{"context_window_size":200000}}`))
	if uOn.FastMode == nil || !uOn.GetFastMode() {
		t.Fatalf("Status(fast_mode=true) = %+v", uOn)
	}
	uOff := c.Status([]byte(`{"fast_mode":false}`))
	if uOff.FastMode == nil || uOff.GetFastMode() {
		t.Fatalf("Status(fast_mode=false) = %+v", uOff)
	}
	uUnset := c.Status([]byte(`{"context_window":{"context_window_size":200000}}`))
	if uUnset.FastMode != nil {
		t.Fatalf("Status(omitted fast_mode) = %+v", uUnset)
	}

	if got := c.FastModeCommand(true); got != "/fast on" {
		t.Fatalf("FastModeCommand(true) = %q", got)
	}
	if got := c.FastModeCommand(false); got != "/fast off" {
		t.Fatalf("FastModeCommand(false) = %q", got)
	}
}

func TestClaudeStatusModelEffortAndDefaultModelEffort(t *testing.T) {
	c := New()
	u := c.Status([]byte(`{
		"model":{"id":"claude-opus-4-6","display_name":"Opus 4.6"},
		"effort_level":"high",
		"permission_mode":"plan",
		"cost":{"total_cost_usd":0.42},
		"context_window":{"context_window_size":200000}
	}`))
	if u.GetModel() != "claude-opus-4-6" || u.GetEffort() != "high" || u.GetPermissionMode() != "plan" || u.GetCostUsd() != 0.42 || u.GetWindow() != 200000 {
		t.Fatalf("Status(object model) = %+v", u)
	}
	uStr := c.Status([]byte(`{"model":"claude-sonnet-4-6","effort":{"level":"xhigh"}}`))
	if uStr.GetModel() != "claude-sonnet-4-6" || uStr.GetEffort() != "xhigh" {
		t.Fatalf("Status(string model + effort obj) = %+v", uStr)
	}

	cfgDir := t.TempDir()
	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, "settings.json"), []byte(`{"model":"opus","effortLevel":"medium"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m, e := c.DefaultModelEffort(agent.Launch{Command: []string{"claude"}, Env: map[string]string{"CLAUDE_CONFIG_DIR": cfgDir}, Dir: projDir})
	if m != "opus" || e != "medium" {
		t.Fatalf("DefaultModelEffort(user settings) = (%q, %q), want (opus, medium)", m, e)
	}
	// Project local settings override user settings.
	if err := os.MkdirAll(filepath.Join(projDir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".claude", "settings.local.json"), []byte(`{"model":"sonnet"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m, e = c.DefaultModelEffort(agent.Launch{Command: []string{"claude"}, Env: map[string]string{"CLAUDE_CONFIG_DIR": cfgDir}, Dir: projDir})
	if m != "sonnet" || e != "medium" {
		t.Fatalf("DefaultModelEffort(project override) = (%q, %q), want (sonnet, medium)", m, e)
	}
	// CLI flags override everything.
	m, e = c.DefaultModelEffort(agent.Launch{
		Command: []string{"claude", "--model", "haiku", "--effort=max"},
		Env:     map[string]string{"CLAUDE_CONFIG_DIR": cfgDir},
		Dir:     projDir,
	})
	if m != "haiku" || e != "max" {
		t.Fatalf("DefaultModelEffort(cli flags) = (%q, %q), want (haiku, max)", m, e)
	}
}

func TestConfigureLaunchSkipDangerousModePermissionPrompt(t *testing.T) {
	c := New()
	parseSettings := func(t *testing.T, cmd []string) map[string]any {
		t.Helper()
		idx := slices.Index(cmd, "--settings")
		if idx < 0 || idx+1 >= len(cmd) {
			t.Fatalf("missing --settings in %q", cmd)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(cmd[idx+1]), &doc); err != nil {
			t.Fatalf("unmarshal --settings %q: %v", cmd[idx+1], err)
		}
		return doc
	}

	cases := []struct {
		name    string
		cmd     []string
		opts    agent.LaunchOptions
		wantSet bool
		wantVal bool
	}{
		{
			name:    "yolo option sets skip prompt",
			cmd:     []string{"claude"},
			opts:    agent.LaunchOptions{Yolo: true, AgentsMDFallback: true, AutoMemory: true},
			wantSet: true,
			wantVal: true,
		},
		{
			name:    "non-yolo leaves skip prompt unset",
			cmd:     []string{"claude"},
			opts:    agent.LaunchOptions{Permission: "acceptEdits", AgentsMDFallback: true, AutoMemory: true},
			wantSet: false,
		},
		{
			name:    "explicit request bypass flag sets skip prompt",
			cmd:     []string{"claude"},
			opts:    agent.LaunchOptions{RequestArgs: []string{"--permission-mode", "bypassPermissions"}, AgentsMDFallback: true, AutoMemory: true},
			wantSet: true,
			wantVal: true,
		},
		{
			name:    "explicit equals bypass flag sets skip prompt",
			cmd:     []string{"claude", "--permission-mode=bypassPermissions"},
			opts:    agent.LaunchOptions{AgentsMDFallback: true, AutoMemory: true},
			wantSet: true,
			wantVal: true,
		},
		{
			name: "caller explicit false is respected",
			cmd:  []string{"claude"},
			opts: agent.LaunchOptions{
				Yolo:             true,
				RequestArgs:      []string{"--settings", `{"skipDangerousModePermissionPrompt":false}`},
				AgentsMDFallback: true,
				AutoMemory:       true,
			},
			wantSet: true,
			wantVal: false,
		},
		{
			name:    "valued flag operand or post-separator arg does not trigger skip prompt",
			cmd:     []string{"claude", "--append-system-prompt", "--dangerously-skip-permissions"},
			opts:    agent.LaunchOptions{RequestArgs: []string{"--", "--dangerously-skip-permissions"}, AgentsMDFallback: true, AutoMemory: true},
			wantSet: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &agent.Launch{Command: slices.Clone(tc.cmd)}
			rest := c.ConfigureLaunch(l, tc.opts)
			l.Command = append(l.Command, rest...)
			doc := parseSettings(t, l.Command)
			raw, exists := doc["skipDangerousModePermissionPrompt"]
			if exists != tc.wantSet {
				t.Fatalf("skipDangerousModePermissionPrompt present=%v (val=%v), want present=%v; cmd=%q", exists, raw, tc.wantSet, l.Command)
			}
			if tc.wantSet && raw != tc.wantVal {
				t.Fatalf("skipDangerousModePermissionPrompt = %v, want %v", raw, tc.wantVal)
			}
		})
	}
}

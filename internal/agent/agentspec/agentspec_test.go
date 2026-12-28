package agentspec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	claudeagent "github.com/ironpark/mako/internal/agent/claude"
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

func TestResolveLayersAgentProfileAndRequest(t *testing.T) {
	agents := map[string]Agent{
		"sh": {Command: []string{"sh", "-c"}, Args: []string{"a"}, Env: map[string]string{"X": "agent", "Y": "agent"},
			Profiles: []Profile{{Name: "p", Args: []string{"b"}, Env: map[string]string{"Y": "profile", "Z": "profile"}}}},
	}
	l, err := Resolve("sh", "p", []string{"c"}, map[string]string{"Z": "request"}, agents)
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Command[1:]; !slices.Equal(got, []string{"-c", "a", "b", "c"}) {
		t.Fatalf("command = %q", l.Command)
	}
	if l.Env["X"] != "agent" || l.Env["Y"] != "profile" || l.Env["Z"] != "request" {
		t.Fatalf("env = %v", l.Env)
	}
	if agents["sh"].Env["Y"] != "agent" {
		t.Fatal("resolving changed the agent's own environment")
	}
	if _, err := Resolve("sh", "missing", nil, nil, agents); err == nil {
		t.Fatal("an unknown profile resolved")
	}
}

// A configured built-in without a command keeps the built-in's.
func TestABuiltinNeedsNoCommandOfItsOwn(t *testing.T) {
	a, ok := Lookup("shell", map[string]Agent{"shell": {Args: []string{"-l"}}})
	if !ok || !slices.Equal(a.Command, Builtin["shell"]) || !slices.Equal(a.Args, []string{"-l"}) {
		t.Fatalf("shell = %+v", a)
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

func TestResolveExpandsLikeAShell(t *testing.T) {
	t.Setenv("MAKO_TEST_BASE", "/opt")
	home, _ := os.UserHomeDir()
	agents := map[string]Agent{"sh": {Command: []string{"sh"},
		Args:     []string{"--config", "~/.sh", "--cost", "$$5"},
		Env:      map[string]string{"DIR": "$MAKO_TEST_BASE/sh", "SAME": "${DIR}"},
		Profiles: []Profile{{Name: "work", Env: map[string]string{"CLAUDE_CONFIG_DIR": "~/.claude-work", "BIN": "${DIR}/bin"}}}}}
	l, err := Resolve("sh", "work", []string{"$HOME"}, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--config", home + "/.sh", "--cost", "$5", "$HOME"}; !slices.Equal(l.Command[1:], want) {
		t.Fatalf("command = %q, want %q", l.Command[1:], want)
	}
	// A value sees the layers before it, not its own: SAME's DIR is the
	// daemon's, unset, while the profile's BIN sees the agent's.
	if l.Env["DIR"] != "/opt/sh" || l.Env["SAME"] != "" || l.Env["BIN"] != "/opt/sh/bin" || l.Env["CLAUDE_CONFIG_DIR"] != home+"/.claude-work" {
		t.Fatalf("env = %v", l.Env)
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

// The shell starts as the user's login shell, unless it names another
// program, with its own flags and environment.
func TestTheShellIsConfiguredApart(t *testing.T) {
	onPath(t, "sh", "zsh")
	l, err := Resolve("", "", nil, nil, WithShell(nil, Shell{}))
	if err != nil || filepath.Base(l.Command[0]) != "sh" {
		t.Fatalf("the default shell is %q, %v; want the login shell", l.Command, err)
	}
	l, err = Resolve(ShellName, "", nil, nil, WithShell(nil, Shell{Command: []string{"zsh"}, Args: []string{"-l"}, Env: map[string]string{"A": "b"}}))
	if err != nil || filepath.Base(l.Command[0]) != "zsh" || !slices.Equal(l.Command[1:], []string{"-l"}) || l.Env["A"] != "b" {
		t.Fatalf("the configured shell is %q %v, %v", l.Command, l.Env, err)
	}
}

// A profile's model starts its agent on it by the agent's own flag, after
// the agent's and the profile's flags and before the request's; an agent
// run through a wrapper gets no flag mako does not know the place of.
func TestResolveGivesAProfilesModel(t *testing.T) {
	claude := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	profiles := []Profile{{Name: "p", Args: []string{"--b"}, Model: "opus", Effort: "high"}}
	l, err := Resolve("claude", "p", []string{"req"}, nil, map[string]Agent{"claude": {Command: []string{claude}, Args: []string{"--a"}, Profiles: profiles}})
	if err != nil {
		t.Fatal(err)
	}
	const claudeDefaultSettings = `{"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
	if got := strings.Join(l.Command[1:], " "); got != `--a --b --model opus --effort high --settings `+claudeDefaultSettings+` req` {
		t.Fatalf("command %q", got)
	}
	l, err = Resolve("claude", "p", nil, nil, map[string]Agent{"claude": {Command: []string{"/bin/sh", "-c", "claude"}, Profiles: profiles}})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(l.Command, "--model") || slices.Contains(l.Command, "--effort") {
		t.Fatalf("a wrapper given %q", l.Command)
	}

	codex := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	lc, err := Resolve("codex", "p", nil, nil, map[string]Agent{"codex": {Command: []string{codex}, Profiles: []Profile{{Name: "p", Model: "gpt-6.2-sol", Effort: "xhigh"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(lc.Command[1:], " "); got != `--model gpt-6.2-sol -c model_reasoning_effort="xhigh"` {
		t.Fatalf("codex command %q", got)
	}
}

func TestResolveYoloAndOverrides(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"claude", "codex", "agy", "omp", "opencode"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	no := false
	yes := true
	agentsMap := map[string]Agent{
		"claude": {
			Yolo: true,
			Profiles: []Profile{
				{Name: "safe", Yolo: &no},
				{Name: "inherit"},
			},
		},
		"codex": {
			Profiles: []Profile{{Name: "fast", Yolo: &yes}},
		},
		"agy":      {Yolo: true},
		"omp":      {Yolo: true},
		"opencode": {Yolo: true},
	}

	// Agent YOLO applies and stays before request args.
	l, err := Resolve("claude", "inherit", []string{"do work"}, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	const claudeDefaultSettings = `{"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
	const claudeYoloSettings = `{"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}},"skipDangerousModePermissionPrompt":true}`
	if got := strings.Join(l.Command[1:], " "); got != `--dangerously-skip-permissions --settings `+claudeYoloSettings+` do work` {
		t.Fatalf("claude inherit = %q", got)
	}

	// Profile YOLO false overrides agent YOLO true.
	l, err = Resolve("claude", "safe", []string{"do work"}, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(l.Command, "--dangerously-skip-permissions") {
		t.Fatalf("claude safe kept skip-permissions: %q", l.Command)
	}

	// Launch options override profile settings.
	l, err = ResolveWith("claude", "safe", []string{"hi"}, nil, ResolveOptions{Model: "sonnet", Effort: "low", Yolo: &yes}, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != `--model sonnet --effort low --dangerously-skip-permissions --settings `+claudeYoloSettings+` hi` {
		t.Fatalf("claude override = %q", got)
	}

	// Codex, agy, omp, opencode YOLO behavior.
	l, err = Resolve("codex", "fast", nil, nil, agentsMap)
	if err != nil || !slices.Contains(l.Command, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("codex = %q, %v", l.Command, err)
	}
	l, err = Resolve("agy", "", nil, nil, agentsMap)
	if err != nil || !slices.Contains(l.Command, "--dangerously-skip-permissions") {
		t.Fatalf("agy = %q, %v", l.Command, err)
	}
	// agy normalizes legacy variant model IDs so --model and --effort never conflict.
	l, err = ResolveWith("agy", "", nil, nil, ResolveOptions{Model: "gemini-4-neon-high", Effort: "low"}, agentsMap)
	if err != nil || !strings.Contains(strings.Join(l.Command[1:], " "), "--model gemini-4-neon --effort low") {
		t.Fatalf("agy normalized conflicting variant = %q, %v", l.Command, err)
	}
	l, err = ResolveWith("agy", "", nil, nil, ResolveOptions{Model: "gemini-4-neon-high", Effort: "high"}, agentsMap)
	if err != nil || !strings.Contains(strings.Join(l.Command[1:], " "), "--model gemini-4-neon-high") || slices.Contains(l.Command, "--effort") {
		t.Fatalf("agy normalized matching variant = %q, %v", l.Command, err)
	}
	l, err = Resolve("omp", "", nil, nil, agentsMap)
	if err != nil || !slices.Contains(l.Command, "--yolo") {
		t.Fatalf("omp = %q, %v", l.Command, err)
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"theme":"dark"}`)
	l, err = Resolve("opencode", "", nil, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Theme      string            `json:"theme"`
		Permission map[string]string `json:"permission"`
	}
	if err := json.Unmarshal([]byte(l.Env["OPENCODE_CONFIG_CONTENT"]), &doc); err != nil {
		t.Fatalf("opencode env %q: %v", l.Env["OPENCODE_CONFIG_CONTENT"], err)
	}
	if doc.Theme != "dark" || doc.Permission["*"] != "allow" {
		t.Fatalf("opencode config = %+v", doc)
	}

	// LiftYoloArgs removes standalone YOLO flags cleanly.
	cleaned, lifted := LiftYoloArgs("claude", []string{"--verbose", "--dangerously-skip-permissions", "--model", "opus"})
	if !lifted || !slices.Equal(cleaned, []string{"--verbose", "--model", "opus"}) {
		t.Fatalf("lifted=%v cleaned=%q", lifted, cleaned)
	}
	cleaned, lifted = LiftYoloArgs("codex", []string{"--yolo", "-m", "o3"})
	if !lifted || !slices.Equal(cleaned, []string{"-m", "o3"}) {
		t.Fatalf("codex lifted=%v cleaned=%q", lifted, cleaned)
	}

	// Legacy standalone YOLO flags in config Args are honored by EffectiveYolo
	// and cleanly overridden when a profile or launch turns YOLO off.
	legacy := map[string]Agent{
		"claude": {
			Args: []string{"--verbose", "--dangerously-skip-permissions"},
			Profiles: []Profile{
				{Name: "inherit"},
				{Name: "safe", Yolo: &no},
			},
		},
		"opencode": {
			Args: []string{"--yolo"},
		},
	}
	if !legacy["claude"].EffectiveYolo("claude") || !legacy["claude"].Profiles[0].EffectiveYolo("claude", legacy["claude"]) || legacy["claude"].Profiles[1].EffectiveYolo("claude", legacy["claude"]) {
		t.Fatalf("unexpected EffectiveYolo for legacy claude config")
	}
	l, err = Resolve("claude", "inherit", nil, nil, legacy)
	if err != nil || !slices.Equal(l.Command[1:], []string{"--verbose", "--dangerously-skip-permissions", "--settings", claudeYoloSettings}) {
		t.Fatalf("legacy claude inherit = %q, %v", l.Command, err)
	}
	l, err = Resolve("claude", "safe", nil, nil, legacy)
	if err != nil || !slices.Equal(l.Command[1:], []string{"--verbose", "--settings", claudeDefaultSettings}) {
		t.Fatalf("legacy claude safe should strip flag: %q, %v", l.Command, err)
	}
	l, err = ResolveWith("claude", "", nil, nil, ResolveOptions{Yolo: &no}, legacy)
	if err != nil || !slices.Equal(l.Command[1:], []string{"--verbose", "--settings", claudeDefaultSettings}) {
		t.Fatalf("legacy claude opts.Yolo=false should strip flag: %q, %v", l.Command, err)
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	l, err = Resolve("opencode", "", nil, nil, legacy)
	if err != nil || slices.Contains(l.Command, "--yolo") || !strings.Contains(l.Env["OPENCODE_CONFIG_CONTENT"], `"*":"allow"`) {
		t.Fatalf("legacy opencode --yolo should lift to env config: cmd=%q env=%v err=%v", l.Command, l.Env, err)
	}
	l, err = ResolveWith("opencode", "", nil, nil, ResolveOptions{Yolo: &no}, legacy)
	if err != nil || slices.Contains(l.Command, "--yolo") || l.Env["OPENCODE_CONFIG_CONTENT"] != "" {
		t.Fatalf("legacy opencode opts.Yolo=false should strip --yolo and env: cmd=%q env=%v err=%v", l.Command, l.Env, err)
	}
}

// A cloud session has modes but no YOLO, which counts as nothing chosen and
// never becomes another mode.
func TestCloudPermissionModes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mako-cloud"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	yes := true
	for _, c := range []struct {
		agent   Agent
		profile string
		opts    ResolveOptions
		want    []string
	}{
		{agent: Agent{}},
		{agent: Agent{Permission: "auto"}, want: []string{"--permission-mode", "auto"}},
		{agent: Agent{Permission: "acceptEdits"}, want: []string{"--permission-mode", "acceptEdits"}},
		{agent: Agent{Permission: "auto", Profiles: []Profile{{Name: "p", Permission: "plan"}}}, profile: "p", want: []string{"--permission-mode", "plan"}},
		{agent: Agent{Permission: "auto", Profiles: []Profile{{Name: "p", Permission: PermissionYOLO}}}, profile: "p"},
		{agent: Agent{Permission: PermissionYOLO}},
		{agent: Agent{Yolo: true}},
		{agent: Agent{Permission: "bypassPermissions"}},
		{agent: Agent{}, opts: ResolveOptions{Yolo: &yes}},
		{agent: Agent{Permission: "auto"}, opts: ResolveOptions{Yolo: &yes}, want: []string{"--permission-mode", "auto"}},
	} {
		l, err := ResolveWith("claude-cloud", c.profile, nil, nil, c.opts, map[string]Agent{"claude-cloud": c.agent})
		if err != nil {
			t.Fatal(err)
		}
		if got := l.Command[1:]; !slices.Equal(got, c.want) {
			t.Errorf("%+v started with %q, want %q", c.agent, got, c.want)
		}
		if c.agent.EffectiveYolo("claude-cloud") {
			t.Errorf("%+v said to be YOLO", c.agent)
		}
	}
}

func TestResolveAgentDefaultsAndPermissionModes(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"claude", "codex", "agy"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	agentsMap := map[string]Agent{
		"claude": {
			Model:      "claude-sonnet-4-6",
			Effort:     "medium",
			Permission: "acceptEdits",
			Profiles: []Profile{
				{Name: "inherit"},
				{Name: "planner", Model: "claude-opus-4-6", Effort: "high", Permission: "plan"},
				{Name: "manual", Permission: "manual"},
				{Name: "auto", Permission: "auto"},
				{Name: "dontask", Permission: "dontAsk"},
				{Name: "yolo", Permission: PermissionYOLO},
				{Name: "normal", Permission: PermissionDefault},
			},
		},
		"codex": {
			Model:      "gpt-5.4",
			Effort:     "high",
			Permission: "readOnly",
			Profiles: []Profile{
				{Name: "edit", Permission: "acceptEdits"},
				{Name: "auto", Permission: "auto"},
				{Name: "yolo", Permission: PermissionYOLO},
				{Name: "normal", Permission: PermissionDefault},
			},
		},
		"agy": {
			Model:      "gemini-4-neon",
			Effort:     "low",
			Permission: "auto",
			Profiles: []Profile{
				{Name: "edit", Permission: "acceptEdits"},
				{Name: "plan", Permission: "plan"},
				{Name: "yolo", Permission: PermissionYOLO},
			},
		},
	}

	const noCommitSig = ` --settings {"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
	const yoloSettings = ` --settings {"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}},"skipDangerousModePermissionPrompt":true}`
	cases := []struct {
		agent, profile string
		wantArgs       string
	}{
		{"claude", "", "--model claude-sonnet-4-6 --effort medium --permission-mode acceptEdits" + noCommitSig},
		{"claude", "inherit", "--model claude-sonnet-4-6 --effort medium --permission-mode acceptEdits" + noCommitSig},
		{"claude", "planner", "--model claude-opus-4-6 --effort high --permission-mode plan" + noCommitSig},
		{"claude", "manual", "--model claude-sonnet-4-6 --effort medium --permission-mode default" + noCommitSig},
		{"claude", "auto", "--model claude-sonnet-4-6 --effort medium --permission-mode auto" + noCommitSig},
		{"claude", "dontask", "--model claude-sonnet-4-6 --effort medium --permission-mode dontAsk" + noCommitSig},
		{"claude", "yolo", "--model claude-sonnet-4-6 --effort medium --dangerously-skip-permissions" + yoloSettings},
		{"claude", "normal", "--model claude-sonnet-4-6 --effort medium" + noCommitSig},
		{"codex", "", `--model gpt-5.4 -c model_reasoning_effort="high" -a on-request -s read-only`},
		{"codex", "edit", `--model gpt-5.4 -c model_reasoning_effort="high" -a on-request -s workspace-write`},
		{"codex", "auto", `--model gpt-5.4 -c model_reasoning_effort="high" --approve-for-me`},
		{"codex", "yolo", `--model gpt-5.4 -c model_reasoning_effort="high" --dangerously-bypass-approvals-and-sandbox`},
		{"codex", "normal", `--model gpt-5.4 -c model_reasoning_effort="high"`},
		{"agy", "", "--model gemini-4-neon --effort low --mode auto"},
		{"agy", "edit", "--model gemini-4-neon --effort low --mode accept-edits"},
		{"agy", "plan", "--model gemini-4-neon --effort low --mode plan"},
		{"agy", "yolo", "--model gemini-4-neon --effort low --dangerously-skip-permissions"},
	}
	for _, tc := range cases {
		l, err := Resolve(tc.agent, tc.profile, nil, nil, agentsMap)
		if err != nil {
			t.Fatalf("%s:%s: %v", tc.agent, tc.profile, err)
		}
		if got := strings.Join(l.Command[1:], " "); got != tc.wantArgs {
			t.Fatalf("%s:%s = %q, want %q", tc.agent, tc.profile, got, tc.wantArgs)
		}
	}

	// EffectiveYolo reflects Permission == "yolo".
	if !agentsMap["claude"].Profiles[5].EffectiveYolo("claude", agentsMap["claude"]) {
		t.Fatal("claude:yolo EffectiveYolo should be true")
	}
	if agentsMap["claude"].EffectiveYolo("claude") {
		t.Fatal("claude acceptEdits EffectiveYolo should be false")
	}

	// Launch option Yolo=false does not drop non-YOLO permission modes, only YOLO.
	no := false
	l, err := ResolveWith("claude", "planner", nil, nil, ResolveOptions{Yolo: &no}, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != `--model claude-opus-4-6 --effort high --permission-mode plan`+noCommitSig {
		t.Fatalf("claude:planner with opts.Yolo=false = %q", got)
	}
	l, err = ResolveWith("claude", "yolo", nil, nil, ResolveOptions{Yolo: &no}, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(l.Command, "--dangerously-skip-permissions") {
		t.Fatalf("claude:yolo with opts.Yolo=false kept skip-permissions: %q", l.Command)
	}
}

func TestResolveProfileReplaceArgs(t *testing.T) {
	onPath(t, "claude")
	agentsMap := map[string]Agent{
		"claude": {
			Args:       []string{"--verbose", "--debug"},
			Permission: "acceptEdits",
			Profiles: []Profile{
				{Name: "append", Args: []string{"--extra"}},
				{Name: "overwrite", Args: []string{"--only-this"}, ReplaceArgs: true},
				{Name: "clear", ReplaceArgs: true},
			},
		},
	}

	l, err := Resolve("claude", "append", []string{"req"}, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	const claudeDefaultSettings = `{"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
	if got := strings.Join(l.Command[1:], " "); got != `--verbose --debug --extra --permission-mode acceptEdits --settings `+claudeDefaultSettings+` req` {
		t.Fatalf("append = %q", got)
	}

	l, err = Resolve("claude", "overwrite", []string{"req"}, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != `--only-this --permission-mode acceptEdits --settings `+claudeDefaultSettings+` req` {
		t.Fatalf("overwrite = %q", got)
	}

	l, err = Resolve("claude", "clear", []string{"req"}, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != `--permission-mode acceptEdits --settings `+claudeDefaultSettings+` req` {
		t.Fatalf("clear = %q", got)
	}

	// ReplaceArgs also replaces a legacy YOLO flag sitting in Agent.Args unless
	// Agent.Permission or Agent.Yolo explicitly enabled it.
	legacyReplace := map[string]Agent{
		"claude": {
			Args: []string{"--dangerously-skip-permissions", "--verbose"},
			Profiles: []Profile{
				{Name: "clean", Args: []string{"--quiet"}, ReplaceArgs: true},
			},
		},
	}
	l, err = Resolve("claude", "clean", nil, nil, legacyReplace)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != `--quiet --settings `+claudeDefaultSettings {
		t.Fatalf("legacy replace = %q", got)
	}
}

func TestResolveClaudeCommitSignature(t *testing.T) {
	onPath(t, "claude")
	agentsMap := map[string]Agent{
		"claude": {
			Profiles: []Profile{
				{Name: "default-off"},
				{Name: "sig-on", Claude: ClaudeSettings{CommitSignature: new(true)}},
			},
		},
	}

	// Agent defaults to commit signature off.
	l, err := Resolve("claude", "", nil, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	const (
		defaultClaudeSettings = `--settings {"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
		sigOnClaudeSettings   = `--settings {"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`
	)
	if got := strings.Join(l.Command[1:], " "); got != defaultClaudeSettings {
		t.Fatalf("claude default = %q", got)
	}

	// Profile defaults to commit signature off and AGENTS.md fallback on.
	l, err = Resolve("claude", "default-off", nil, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != defaultClaudeSettings {
		t.Fatalf("claude:default-off = %q", got)
	}

	// Profile with CommitSignature=true omits attribution override while keeping AGENTS.md fallback enabled.
	l, err = Resolve("claude", "sig-on", nil, nil, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != sigOnClaudeSettings {
		t.Fatalf("claude:sig-on = %q, want %q", got, sigOnClaudeSettings)
	}

	// Agent with CommitSignature=true omits attribution override on base launch
	// and on a profile that leaves it unset, while a profile that turns it off
	// still disables commit & PR signature.
	off := false
	agentsOn := map[string]Agent{
		"claude": {
			Claude: ClaudeSettings{CommitSignature: new(true)},
			Profiles: []Profile{
				{Name: "inherit"},
				{Name: "off", Claude: ClaudeSettings{CommitSignature: new(false)}},
				{Name: "no-agents-md", Claude: ClaudeSettings{CommitSignature: new(true), AgentsMDFallback: &off}},
				{Name: "no-memory", Claude: ClaudeSettings{CommitSignature: new(true), AutoMemory: &off}},
			},
		},
	}
	l, err = Resolve("claude", "", nil, nil, agentsOn)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != sigOnClaudeSettings {
		t.Fatalf("claude with CommitSignature=true = %q, want %q", got, sigOnClaudeSettings)
	}
	l, err = Resolve("claude", "inherit", nil, nil, agentsOn)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != sigOnClaudeSettings {
		t.Fatalf("claude:inherit = %q, want %q", got, sigOnClaudeSettings)
	}
	l, err = Resolve("claude", "off", nil, nil, agentsOn)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.Command[1:], " "); got != defaultClaudeSettings {
		t.Fatalf("claude:off = %q", got)
	}
	l, err = Resolve("claude", "no-agents-md", nil, nil, agentsOn)
	if err != nil {
		t.Fatal(err)
	}
	if want := `--settings {"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md"}}}}`; strings.Join(l.Command[1:], " ") != want {
		t.Fatalf("claude:no-agents-md = %q, want %q", strings.Join(l.Command[1:], " "), want)
	}
	l, err = Resolve("claude", "no-memory", nil, nil, agentsOn)
	if err != nil {
		t.Fatal(err)
	}
	if want := `--settings {"autoMemoryEnabled":false,"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`; strings.Join(l.Command[1:], " ") != want {
		t.Fatalf("claude:no-memory = %q, want %q", strings.Join(l.Command[1:], " "), want)
	}

	// Agent-level AutoMemory=false and AgentsMDFallback=false inherit into
	// profiles whose own fields are nil, while explicit true on a profile
	// overrides the agent and survives JSON round-trip.
	on := true
	agentsNoMem := map[string]Agent{
		"claude": {
			Claude: ClaudeSettings{AgentsMDFallback: &off, AutoMemory: &off},
			Profiles: []Profile{
				{Name: "model-only", Model: "sonnet"},
				{Name: "force-on", Claude: ClaudeSettings{AgentsMDFallback: &on, AutoMemory: &on}},
			},
		},
	}
	l, err = Resolve("claude", "", nil, nil, agentsNoMem)
	if err != nil {
		t.Fatal(err)
	}
	if want := `--settings {"attribution":{"commit":"","pr":""},"autoMemoryEnabled":false,"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md"}}}}`; strings.Join(l.Command[1:], " ") != want {
		t.Fatalf("claude with disabled options = %q, want %q", strings.Join(l.Command[1:], " "), want)
	}
	l, err = Resolve("claude", "model-only", nil, nil, agentsNoMem)
	if err != nil {
		t.Fatal(err)
	}
	if want := `--model sonnet --settings {"attribution":{"commit":"","pr":""},"autoMemoryEnabled":false,"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md"}}}}`; strings.Join(l.Command[1:], " ") != want {
		t.Fatalf("claude:model-only failed to inherit disabled agent options: %q, want %q", strings.Join(l.Command[1:], " "), want)
	}
	l, err = Resolve("claude", "force-on", nil, nil, agentsNoMem)
	if err != nil {
		t.Fatal(err)
	}
	if want := `--settings {"attribution":{"commit":"","pr":""},"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`; strings.Join(l.Command[1:], " ") != want {
		t.Fatalf("claude:force-on failed to override agent disabled options: %q, want %q", strings.Join(l.Command[1:], " "), want)
	}

	// JSON omits zero-value ClaudeSettings, but preserves explicit true pointers on profiles.
	data, err := json.Marshal(Agent{Command: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "commit_signature") || strings.Contains(string(data), "agents_md_fallback") || strings.Contains(string(data), "auto_memory") {
		t.Fatalf("zero ClaudeSettings should be omitted: %s", data)
	}
	profData, err := json.Marshal(agentsNoMem["claude"])
	if err != nil {
		t.Fatal(err)
	}
	var roundTripped Agent
	if err := json.Unmarshal(profData, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if p := roundTripped.Profiles[1]; p.Claude.AgentsMDFallback == nil || !*p.Claude.AgentsMDFallback || p.Claude.AutoMemory == nil || !*p.Claude.AutoMemory {
		t.Fatalf("explicit true profile overrides dropped by json round-trip: %s (%+v)", profData, p.Claude)
	}
}

func TestResolveClaudeMultipleSettingsProjectRelativeAndNoTools(t *testing.T) {
	onPath(t, "claude")
	project := t.TempDir()
	relDir := filepath.Join(project, ".claude")
	if err := os.MkdirAll(relDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relDir, "agent.json"), []byte(`{"theme":"dark","model":"sonnet","language":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relDir, "profile.json"), []byte(`{"model":"opus","outputStyle":"concise"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	off, on := false, true
	agentsMap := map[string]Agent{
		"claude": {
			Args:   []string{"--settings", ".claude/agent.json"},
			Claude: ClaudeSettings{AutoMemory: &off},
			Fast:   &on,
			Profiles: []Profile{
				{
					Name: "team",
					Args: []string{"--settings=.claude/profile.json"},
				},
			},
		},
	}

	// Agent + profile (= form) + per-launch request args (= form) compose in
	// final precedence order with project-relative resolution, keeping positional
	// args and args after "--" untouched.
	l, err := ResolveWith("claude", "team",
		[]string{`--settings={"language":"ko","extra":"req"}`, "--verbose", "prompt-text", "--", "--settings", "literal"},
		nil,
		ResolveOptions{WorkDir: project},
		agentsMap,
	)
	if err != nil {
		t.Fatal(err)
	}
	var settingsDocs []map[string]any
	for i := 1; i < len(l.Command); i++ {
		if l.Command[i] == "--" {
			break
		}
		var raw string
		switch {
		case l.Command[i] == "--settings" && i+1 < len(l.Command):
			raw = l.Command[i+1]
			i++
		case strings.HasPrefix(l.Command[i], "--settings="):
			raw = strings.TrimPrefix(l.Command[i], "--settings=")
		default:
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("settings operand %q invalid JSON: %v", raw, err)
		}
		settingsDocs = append(settingsDocs, doc)
	}
	if len(settingsDocs) != 1 {
		t.Fatalf("expected 1 merged --settings flag before '--', got %d in %q", len(settingsDocs), l.Command)
	}
	doc := settingsDocs[0]
	if doc["theme"] != "dark" || doc["model"] != "opus" || doc["outputStyle"] != "concise" || doc["language"] != "ko" || doc["extra"] != "req" {
		t.Fatalf("precedence merge mismatch: %+v", doc)
	}
	if v, ok := doc["autoMemoryEnabled"].(bool); !ok || v {
		t.Fatalf("expected autoMemoryEnabled=false preserved, got %+v", doc)
	}
	if v, ok := doc["fastMode"].(bool); !ok || !v {
		t.Fatalf("expected fastMode=true preserved, got %+v", doc)
	}
	// Remaining request args stay at the end including "-- --settings literal".
	tail := l.Command[len(l.Command)-5:]
	if !slices.Equal(tail, []string{"--verbose", "prompt-text", "--", "--settings", "literal"}) {
		t.Fatalf("unexpected command tail: %q (full=%q)", tail, l.Command)
	}

	// ResolveWith -> PrepareOneShot(NoTools) preserves autoMemoryEnabled=false
	// and allowlisted inference keys while stripping pluginConfigs/attribution.
	lOneShot, err := ResolveWith("claude", "team", nil, nil, ResolveOptions{WorkDir: project}, agentsMap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claudeagent.New().PrepareOneShot(&lOneShot.Launch, agent.OneShotRequest{Prompt: "side question", NoTools: true}, project, ""); err != nil {
		t.Fatalf("PrepareOneShot(NoTools): %v", err)
	}
	idx := slices.Index(lOneShot.Command, "--settings")
	if idx < 0 || idx+1 >= len(lOneShot.Command) {
		t.Fatalf("missing --settings in NoTools argv: %q", lOneShot.Command)
	}
	var noToolsDoc map[string]any
	if err := json.Unmarshal([]byte(lOneShot.Command[idx+1]), &noToolsDoc); err != nil {
		t.Fatalf("NoTools --settings invalid JSON: %v", err)
	}
	if noToolsDoc["disableAllHooks"] != true || noToolsDoc["autoMemoryEnabled"] != false || noToolsDoc["fastMode"] != true || noToolsDoc["model"] != "opus" {
		t.Fatalf("NoTools --settings lost expected keys: %+v", noToolsDoc)
	}
	for _, stripped := range []string{"pluginConfigs", "attribution", "theme"} {
		if _, has := noToolsDoc[stripped]; has {
			t.Fatalf("NoTools --settings should not admit %q: %+v", stripped, noToolsDoc)
		}
	}
}

func TestResolveDoesNotExpandAmbientSessionScopedEnv(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "leaked-thread")
	t.Setenv("MAKO_SESSION", "leaked-session")
	t.Setenv("MAKO_TEST_SAFE_VAR", "safe-val")

	agents := map[string]Agent{
		"sh": {
			Command: []string{"sh"},
			Args:    []string{"--thread", "$CODEX_THREAD_ID", "--safe", "$MAKO_TEST_SAFE_VAR"},
			Env: map[string]string{
				"FROM_LEAK": "$MAKO_SESSION",
				"FROM_SAFE": "$MAKO_TEST_SAFE_VAR",
			},
			Profiles: []Profile{
				{
					Name: "explicit",
					Env: map[string]string{
						"CODEX_THREAD_ID": "from-profile",
					},
				},
			},
		},
	}

	l, err := Resolve("sh", "", nil, map[string]string{"MAKO_SESSION": "explicit-req"}, agents)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--thread", "", "--safe", "safe-val"}; !slices.Equal(l.Command[1:], want) {
		t.Fatalf("command args = %q, want %q", l.Command[1:], want)
	}
	if l.Env["FROM_LEAK"] != "" {
		t.Fatalf("FROM_LEAK expanded ambient session var: %q", l.Env["FROM_LEAK"])
	}
	if l.Env["FROM_SAFE"] != "safe-val" {
		t.Fatalf("FROM_SAFE = %q, want safe-val", l.Env["FROM_SAFE"])
	}
	if l.Env["MAKO_SESSION"] != "explicit-req" {
		t.Fatalf("explicit request env lost: %v", l.Env)
	}

	// Explicit value in profile env is still preserved and available to profile args expansion.
	l2, err := Resolve("sh", "explicit", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Env["CODEX_THREAD_ID"] != "from-profile" {
		t.Fatalf("profile explicit CODEX_THREAD_ID = %q, want from-profile", l2.Env["CODEX_THREAD_ID"])
	}
}

func TestResolveFastMode(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	on, off := true, false
	agents := map[string]Agent{
		"claude": {
			Fast: &on,
			Profiles: []Profile{
				{Name: "inherit"},
				{Name: "slow", Fast: &off},
			},
		},
		"codex": {
			Profiles: []Profile{
				{Name: "fast", Fast: &on},
				{Name: "slow", Fast: &off},
			},
		},
	}

	// Claude inherits agent Fast=true and merges with CommitSignature=false and default AGENTS.md fallback.
	l, err := Resolve("claude", "inherit", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Command[1:], []string{"--settings", `{"attribution":{"commit":"","pr":""},"fastMode":true,"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`}) {
		t.Fatalf("claude inherit fast = %q", l.Command[1:])
	}

	// Claude profile Fast=false overrides agent Fast=true.
	l, err = Resolve("claude", "slow", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Command[1:], []string{"--settings", `{"attribution":{"commit":"","pr":""},"fastMode":false,"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md-or-agents-md"}}}}`}) {
		t.Fatalf("claude slow = %q", l.Command[1:])
	}

	// Codex agent with Fast=nil adds no service_tier override.
	l, err = Resolve("codex", "", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Command) != 1 {
		t.Fatalf("codex default fast should add no flags, got %q", l.Command[1:])
	}

	// Codex profile Fast=true and Fast=false add -c service_tier="fast"/"default".
	l, err = Resolve("codex", "fast", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Command[1:], []string{"-c", `service_tier="fast"`}) {
		t.Fatalf("codex fast = %q", l.Command[1:])
	}
	l, err = Resolve("codex", "slow", nil, nil, agents)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Command[1:], []string{"-c", `service_tier="default"`}) {
		t.Fatalf("codex slow = %q", l.Command[1:])
	}
}

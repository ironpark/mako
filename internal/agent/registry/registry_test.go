package registry

import (
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// launcher is the agent called name's Launcher.
func launcher(t *testing.T, name string) agent.Launcher {
	l, ok := As[agent.Launcher](name)
	if !ok {
		t.Fatalf("%s has no launcher", name)
	}
	return l
}

func TestArgumentID(t *testing.T) {
	cases := []struct {
		agent string
		args  []string
		want  string
	}{
		{"claude", []string{"claude", "--session-id=one"}, "one"},
		{"claude", []string{"claude", "--session-id", "one"}, "one"},
		{"claude", []string{"claude", "--resume", "two"}, "two"},
		{"claude", []string{"claude", "-r=three"}, "three"},
		{"claude", []string{"claude", "--fork-session", "--resume", "two"}, ""},
		{"claude", []string{"claude", "--session-id=one", "--fork-session"}, "one"},
		{"codex", []string{"codex", "resume", "four"}, "four"},
		{"codex", []string{"codex", "--model", "x"}, ""},
	}
	for _, c := range cases {
		a := launcher(t, c.agent)
		if got := a.ArgumentID(c.args); got != c.want {
			t.Errorf("%s %q: got %q, want %q", c.agent, c.args, got, c.want)
		}
	}
}

func TestResumeKeepsSettingsNotPromptOrFork(t *testing.T) {
	for _, tc := range []struct {
		agent      string
		args, want []string
	}{
		{"claude", []string{"claude", "--model", "opus", "--settings", "settings.json", "--session-id", "old", "--fork-session", "prompt"}, []string{"claude", "--resume", "new", "--model", "opus", "--settings", "settings.json"}},
		{"codex", []string{"codex", "-c", "mcp_servers.test.command=tool", "--model", "test", "resume", "--last", "old", "prompt", "--image", "image.png"}, []string{"codex", "resume", "new", "-c", "mcp_servers.test.command=tool", "--model", "test"}},
	} {
		a := launcher(t, tc.agent)
		if got := a.Resume(tc.args, "new"); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: %q want %q", tc.agent, got, tc.want)
		}
	}
}

func TestPinOnlyWhenNothingPicksAConversation(t *testing.T) {
	claude := launcher(t, "claude")
	if !claude.Picks([]string{"claude", "--continue"}) || !claude.Picks([]string{"claude", "--resume=x"}) || claude.Picks([]string{"claude", "--model", "opus"}) {
		t.Fatal("claude pickers")
	}
	if got, ok := claude.Pin([]string{"claude"}, "id"); !ok || !slices.Equal(got, []string{"claude", "--session-id", "id"}) {
		t.Fatalf("pin=%q %v", got, ok)
	}
	codex := launcher(t, "codex")
	if _, ok := codex.Pin([]string{"codex"}, "id"); ok {
		t.Fatal("codex picks its own ID")
	}
}

func TestProgramsAreTheirAgents(t *testing.T) {
	for program, want := range map[string]string{"/usr/local/bin/claude": "claude", "/opt/codex.exe": "codex", "claude-wrapper": ""} {
		got := ""
		if e, ok := ByProgram(program); ok {
			got = e.Info.Name
		}
		if got != want {
			t.Errorf("%s: %q, want %q", program, got, want)
		}
	}
	if Caps("claude") == 0 || Caps("shell") != 0 || Caps("agy")&protocol.CapSubAgents == 0 || Caps("agy")&protocol.CapAnswerKeys == 0 || Caps("claude")&protocol.CapAnswerKeys != 0 {
		t.Error("caps")
	}
}

func TestForkDoesNotBindSourceConversation(t *testing.T) {
	claude := launcher(t, "claude")
	if got := claude.ArgumentID([]string{"claude", "--resume", "source", "--fork-session"}); got != "" {
		t.Fatalf("fork bound source %q", got)
	}
	if got := claude.ArgumentID([]string{"claude", "--resume", "source", "--fork-session", "--session-id", "destination"}); got != "destination" {
		t.Fatalf("fork ID=%q", got)
	}
}

func TestACPLogLookupDoesNotPolluteLauncherRegistry(t *testing.T) {
	if _, ok := Lookup("acp"); ok {
		t.Fatal("acp must not be registered in fixed launcher Lookup")
	}
	for _, d := range All() {
		if d.Info().Name == "acp" {
			t.Fatal("acp must not appear in All() fixed launchers")
		}
	}
	if _, ok := LogsFor("custom-acp", "/tmp/acp-logs/sess.acp.jsonl"); !ok {
		t.Fatal("LogsFor failed to resolve .acp.jsonl transcript")
	}
	if !HasLogEnvKey("MAKO_ACP_LOGS_DIR") {
		t.Fatal("HasLogEnvKey(MAKO_ACP_LOGS_DIR) = false")
	}
}

func TestBuiltinSpecMatchesDrivers(t *testing.T) {
	drivers := All()
	if len(spec.Builtin) != len(drivers) {
		t.Fatalf("spec.Builtin has %d entries, want %d matching registry.All()", len(spec.Builtin), len(drivers))
	}
	yoloCount := 0
	for _, d := range drivers {
		info := d.Info()
		got, ok := spec.Builtin[info.Name]
		if !ok {
			t.Errorf("spec.Builtin missing driver %q", info.Name)
			continue
		}
		if !slices.Equal(got, info.Command) {
			t.Errorf("spec.Builtin[%q] = %q, want %q", info.Name, got, info.Command)
		}
		if lc, ok := d.(agent.LaunchConfigurer); ok && lc.LaunchCapabilities().Yolo {
			yoloCount++
			want := lc.LaunchCapabilities().YoloFlags
			if !slices.Equal(spec.BuiltinYoloFlags[info.Name], want) {
				t.Errorf("spec.BuiltinYoloFlags[%q] = %q, want %q", info.Name, spec.BuiltinYoloFlags[info.Name], want)
			}
		} else if flags := spec.BuiltinYoloFlags[info.Name]; len(flags) > 0 {
			t.Errorf("spec.BuiltinYoloFlags[%q] = %q, but driver does not support YOLO in LaunchCapabilities", info.Name, flags)
		}
	}
	if len(spec.BuiltinYoloFlags) != yoloCount {
		t.Fatalf("spec.BuiltinYoloFlags has %d entries, want %d", len(spec.BuiltinYoloFlags), yoloCount)
	}
}

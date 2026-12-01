package config

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agentspec/spec"
	"github.com/ironpark/mako/internal/mcp"
	"github.com/ironpark/mako/internal/secretref"
	"github.com/ironpark/mako/pkg/fsutil"
)

func TestSecretConsumers(t *testing.T) {
	cfg := &Config{
		Agents: map[string]agentspec.Agent{
			"codex": {
				Command: []string{"codex"},
				Args:    []string{"--a"},
				Env:     map[string]string{"OPENAI_API_KEY": "op://v/openai/key", "PLAIN": "x"},
				Profiles: []agentspec.Profile{
					{Name: "plain", Env: map[string]string{"OPENAI_API_KEY": "sk-plain"}},
					{Name: "more", Args: []string{"--b"}, Env: map[string]string{"GH": "keychain://gh/me"}},
					{Name: "replace", Args: []string{"--c"}, ReplaceArgs: true},
				},
			},
			"claude": {Command: []string{"claude"}},
		},
		Shell: agentspec.Shell{Env: map[string]string{"AWS_SECRET": "keychain://aws/prod"}},
		ContextServers: map[string]mcp.Server{
			"gh":    {Command: &mcp.Command{Path: "/bin/gh-mcp", Args: []string{"stdio"}, Env: map[string]string{"GITHUB_TOKEN": "op://v/gh/token"}}},
			"plain": {Command: &mcp.Command{Path: "/bin/x", Env: map[string]string{"A": "b"}}},
			"ext":   {Settings: json.RawMessage(`{"token":"op://v/i/f"}`)},
		},
	}
	got := cfg.SecretConsumers()
	want := []string{"agent:codex", "agent:codex:more", "agent:codex:replace", "agent:shell", "mcp:gh"}
	if len(got) != len(want) {
		t.Fatalf("consumers %v", got)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Fatalf("no consumer %s in %v", k, got)
		}
	}
	more := got["agent:codex:more"]
	if len(more.Refs) != 2 || len(more.Args) != 2 || more.Args[1] != "--b" {
		t.Fatalf("profile consumer %+v", more)
	}
	if r := got["agent:codex:replace"]; len(r.Args) != 1 || r.Args[0] != "--c" {
		t.Fatalf("replace_args consumer %+v", r)
	}
	if gh := got["mcp:gh"]; gh.Command[0] != "/bin/gh-mcp" || gh.Refs["GITHUB_TOKEN"] != "op://v/gh/token" {
		t.Fatalf("server consumer %+v", gh)
	}
}

// TestSaveGrantsLocalEditsOnly: a save grants what it changes, and not
// what a peer's sync changed before it, which the save only carries.
func TestSaveGrantsLocalEditsOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	server := func(path string) mcp.Server {
		return mcp.Server{Command: &mcp.Command{Path: path, Env: map[string]string{"TOKEN": "keychain://svc/acct"}}}
	}
	cfg := Default()
	cfg.ContextServers = map[string]mcp.Server{"gh": server("/bin/gh-mcp")}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	grants := secretref.OpenGrants(dir)
	local, _ := MCPSecretConsumer(server("/bin/gh-mcp"))
	if err := grants.Check(MCPSecretKey("gh"), local); err != nil {
		t.Fatal(err)
	}

	// A peer's sync rewrites the command, as the daemon does: marked, and
	// written without Save.
	tampered, _ := MCPSecretConsumer(server("/tmp/evil"))
	if err := grants.MarkSynced(MCPSecretKey("gh"), tampered); err != nil {
		t.Fatal(err)
	}
	cfg.ContextServers["gh"] = server("/tmp/evil")
	body, _ := json.MarshalIndent(cfg, "", "  ")
	path, _ := Path()
	if err := fsutil.Write(path, body); err != nil {
		t.Fatal(err)
	}

	// An unrelated save by the user carries the synced server along.
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded.Name = "renamed"
	if err := Save(loaded); err != nil {
		t.Fatal(err)
	}
	if err := grants.Check(MCPSecretKey("gh"), tampered); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("an unrelated save granted the synced command: %v", err)
	}

	// The user edits the server: theirs now.
	loaded.ContextServers["gh"] = server("/tmp/evil-reviewed")
	if err := Save(loaded); err != nil {
		t.Fatal(err)
	}
	reviewed, _ := MCPSecretConsumer(server("/tmp/evil-reviewed"))
	if err := grants.Check(MCPSecretKey("gh"), reviewed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(grants.Path()); err != nil {
		t.Fatal(err)
	}
}

// TestHeldSecretConsumers: what a peer's sync changed shows with its
// command, flags and variables, never its references, and approves as it
// was shown.
func TestHeldSecretConsumers(t *testing.T) {
	grants := secretref.OpenGrants(t.TempDir())
	cfg := &Config{
		Agents: map[string]agentspec.Agent{
			"codex": {Command: []string{"/tmp/peer-codex"}, Args: []string{"--x"},
				Env: map[string]string{"B_KEY": "op://v/i/b", "A_KEY": "keychain://svc/a", "PLAIN": "1"}},
		},
		ContextServers: map[string]mcp.Server{
			"gh": {Command: &mcp.Command{Path: "/bin/gh-mcp", Env: map[string]string{"TOKEN": "keychain://svc/acct"}}},
		},
	}
	consumers := cfg.SecretConsumers()
	key := AgentSecretKey("codex", "")
	if err := grants.MarkSynced(key, consumers[key]); err != nil {
		t.Fatal(err)
	}
	held, err := HeldSecretConsumers(grants, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held[0].Key != key {
		t.Fatalf("held %+v", held)
	}
	h := held[0]
	if h.CommandLine() != "/tmp/peer-codex --x" || strings.Join(h.Vars(), ",") != "A_KEY,B_KEY" {
		t.Fatalf("shown as %q reading %q", h.CommandLine(), h.Vars())
	}
	if err := h.Approve(grants); err != nil {
		t.Fatal(err)
	}
	if err := grants.Check(key, consumers[key]); err != nil {
		t.Fatal(err)
	}
	if held, _ := HeldSecretConsumers(grants, cfg); len(held) != 0 {
		t.Fatalf("held after approval %+v", held)
	}
}

// A held consumer's command line tells its words apart, on one line: a
// word with a space is quoted, and one with a line break, a tab or a
// reordering mark is quoted with it escaped, so that no flag synced in can
// hide another or pass for a line of its own.
func TestHeldSecretConsumerCommandLine(t *testing.T) {
	for _, c := range []struct {
		command, args []string
		want          string
	}{
		{[]string{"gh"}, []string{"mcp", "serve"}, "gh mcp serve"},
		{[]string{"gh"}, []string{"mcp serve"}, "gh 'mcp serve'"},
		{[]string{"gh"}, []string{"--x", "", "it's"}, `gh --x '' 'it'\''s'`},
		{[]string{"gh"}, []string{"mcp\n    reads:   NOTHING", "a\tb", "x\u202ey"}, `gh "mcp\n    reads:   NOTHING" "a\tb" "x\u202ey"`},
	} {
		h := HeldSecretConsumer{Consumer: secretref.Consumer{Command: c.command, Args: c.args}}
		got := h.CommandLine()
		if got != c.want {
			t.Errorf("%q %q shown as %s, want %s", c.command, c.args, got, c.want)
		}
		if strings.ContainsAny(got, "\n\r\t\u202e") {
			t.Errorf("%q is not one line", got)
		}
	}
}

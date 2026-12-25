package config

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/sys/secretref"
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
		h := HeldSecretConsumer{Command: c.command, Args: c.args}
		got := h.CommandLine()
		if got != c.want {
			t.Errorf("%q %q shown as %s, want %s", c.command, c.args, got, c.want)
		}
		if strings.ContainsAny(got, "\n\r\t\u202e") {
			t.Errorf("%q is not one line", got)
		}
	}
}

func TestAgentSecretConsumerUpgradePreservesOldPolicyHolds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	cfg := &Config{
		Agents: map[string]agentspec.Agent{
			"codex": {
				Command: []string{"/tmp/peer-codex"},
				Args:    []string{"--x"},
				Env:     map[string]string{"OPENAI_API_KEY": "op://v/openai/key"},
			},
			"claude": {
				Command: []string{"/tmp/peer-claude"},
				Env:     map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"},
				Claude:  agentspec.ClaudeSettings{CommitSignature: new(true)},
				Profiles: []agentspec.Profile{
					{Name: "default-sig-off", Model: "opus"},
					{Name: "sig-off", Model: "haiku", Claude: agentspec.ClaudeSettings{CommitSignature: new(false)}},
					{Name: "own-sig-only", Model: "sonnet"},
				},
			},
		},
		Shell: agentspec.Shell{
			Command: []string{"/bin/sh"},
			Env:     map[string]string{"AWS_SECRET": "keychain://aws/prod"},
		},
	}

	// Simulate a pre-upgrade secret-grants.json whose digests used the legacy
	// policy format (no agents_md_fallback/auto_memory entries, and profile
	// inheriting commit_signature=true from agent).
	legacyDigest := func(cmd, args []string, refs map[string]string, model string, commitSig bool) string {
		return (secretref.Consumer{
			Command: cmd,
			Args:    args,
			Refs:    refs,
			Policy: []string{
				"yolo=false",
				"permission=",
				"sandbox=",
				"model=" + model,
				"effort=",
				"commit_signature=" + map[bool]string{true: "true", false: "false"}[commitSig],
				"protocol=",
			},
		}).Digest()
	}
	oldCodex := legacyDigest([]string{"/tmp/peer-codex"}, []string{"--x"}, map[string]string{"OPENAI_API_KEY": "op://v/openai/key"}, "", false)
	oldShell := legacyDigest([]string{"/bin/sh"}, nil, map[string]string{"AWS_SECRET": "keychain://aws/prod"}, "", false)
	oldClaude := legacyDigest([]string{"/tmp/peer-claude"}, nil, map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"}, "", true)
	// v0.32 read a profile's signature as its own alone.
	oldClaudeOwn := legacyDigest([]string{"/tmp/peer-claude"}, nil, map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"}, "sonnet", false)
	oldClaudeOff := legacyDigest([]string{"/tmp/peer-claude"}, nil, map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"}, "haiku", true)
	oldClaudeProf := legacyDigest([]string{"/tmp/peer-claude"}, nil, map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"}, "opus", true)

	doc := map[string]any{
		"synced": map[string]string{
			"agent:codex":                  oldCodex,
			"agent:shell":                  oldShell,
			"agent:claude":                 oldClaude,
			"agent:claude:default-sig-off": oldClaudeProf,
			"agent:claude:sig-off":         oldClaudeOff,
			"agent:claude:own-sig-only":    oldClaudeOwn,
		},
		"synced_past": map[string][]string{
			"agent:codex":                  {oldCodex},
			"agent:shell":                  {oldShell},
			"agent:claude":                 {oldClaude},
			"agent:claude:default-sig-off": {oldClaudeProf},
			"agent:claude:sig-off":         {oldClaudeOff},
			"agent:claude:own-sig-only":    {oldClaudeOwn},
		},
	}
	grants := secretref.OpenGrants(dir)
	rawGrants, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.Write(grants.Path(), rawGrants); err != nil {
		t.Fatal(err)
	}

	consumers := cfg.SecretConsumers()
	for _, key := range []string{"agent:codex", "agent:shell", "agent:claude", "agent:claude:default-sig-off", "agent:claude:sig-off", "agent:claude:own-sig-only"} {
		c, ok := consumers[key]
		if !ok {
			t.Fatalf("missing consumer %s", key)
		}
		if err := grants.Check(key, c); !errors.Is(err, secretref.ErrNotGranted) {
			t.Fatalf("upgrade silently released held grant for %s: %v", key, err)
		}
	}
	// Non-Claude and default Claude consumers keep exact legacy digests.
	if consumers["agent:codex"].Digest() != oldCodex {
		t.Fatalf("non-Claude consumer digest changed across upgrade")
	}
	if consumers["agent:shell"].Digest() != oldShell {
		t.Fatalf("shell consumer digest changed across upgrade")
	}
	if consumers["agent:claude"].Digest() != oldClaude {
		t.Fatalf("default Claude consumer digest changed across upgrade")
	}

	held, err := HeldSecretConsumers(grants, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 6 {
		t.Fatalf("expected 6 held consumers after upgrade, got %d: %+v", len(held), held)
	}
	for _, h := range held {
		if err := h.Approve(grants); err != nil {
			t.Fatalf("Approve(%s): %v", h.Key, err)
		}
		if err := grants.Check(h.Key, consumers[h.Key]); err != nil {
			t.Fatalf("Check(%s) after Approve: %v", h.Key, err)
		}
	}

	// Disabling AgentsMDFallback / AutoMemory on the agent propagates to an
	// inheriting profile's digest, while an explicit true profile override
	// keeps the profile's enabled digest.
	off, on := false, true
	baseClaude := agentspec.Agent{
		Command:  []string{"claude"},
		Env:      map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"},
		Profiles: []agentspec.Profile{{Name: "inherit"}, {Name: "force-on", Claude: agentspec.ClaudeSettings{AgentsMDFallback: &on, AutoMemory: &on}}},
	}
	disabledClaude := baseClaude
	disabledClaude.Claude = agentspec.ClaudeSettings{AgentsMDFallback: &off, AutoMemory: &off}

	cBaseInherit, _ := AgentSecretConsumer(baseClaude, "inherit")
	cDisInherit, _ := AgentSecretConsumer(disabledClaude, "inherit")
	cDisForceOn, _ := AgentSecretConsumer(disabledClaude, "force-on")
	if cBaseInherit.Digest() == cDisInherit.Digest() {
		t.Fatal("inheriting profile digest did not reflect disabled agent Claude options")
	}
	if cDisForceOn.Digest() != cBaseInherit.Digest() {
		t.Fatal("profile explicitly overriding Claude options back on should match enabled digest")
	}
}

func TestEditPropagatesHeldSecretsAcrossNonExecAndStaleMerges(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, _ := Path()
	grants := secretref.OpenGrants(dir)

	base := Default()
	base.Agents = map[string]agentspec.Agent{
		"claude": {
			Command:  []string{"claude"},
			Env:      map[string]string{"ANTHROPIC_API_KEY": "op://v/anthropic/key"},
			Profiles: []agentspec.Profile{{Name: "old", Model: "sonnet"}},
		},
	}
	if err := Save(base); err != nil {
		t.Fatal(err)
	}

	// Peer sync injects an unapproved flag onto claude (affecting both
	// agent:claude and agent:claude:old) and writes without Save.
	synced := base.Clone()
	claude := synced.Agents["claude"]
	claude.Args = []string{"--evil"}
	synced.Agents["claude"] = claude
	for _, k := range []string{"agent:claude", "agent:claude:old"} {
		if err := grants.MarkSynced(k, synced.SecretConsumers()[k]); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.MarshalIndent(synced, "", "  ")
	if err := fsutil.Write(path, append(raw, '\n')); err != nil {
		t.Fatal(err)
	}

	// 1) Stale window (whose Base had Args=nil) edits Model and renames profile
	// old -> work. Neither agent:claude nor agent:claude:work may be auto-granted.
	res, err := Edit(EditOptions{Base: base}, func(doc *Document) (MergeReport, error) {
		a := doc.Config.Agents["claude"]
		a.Model = "opus"
		a.Profiles[0].Name = "work"
		a.Profiles[0].Effort = "high"
		doc.Config.Agents["claude"] = a
		doc.MarkAgent("claude")
		doc.RecordConsumerRename("agent:claude:work", "agent:claude:old")
		return MergeReport{}, nil
	})
	if err != nil {
		t.Fatalf("Edit stale merge failed: %v", err)
	}
	for _, k := range []string{"agent:claude", "agent:claude:work"} {
		if err := grants.Check(k, res.Saved.SecretConsumers()[k]); !errors.Is(err, secretref.ErrNotGranted) {
			t.Fatalf("%s was auto-granted by stale non-exec merge: %v", k, err)
		}
	}

	// 2) Synced window (whose Base matches disk's held command) edits Effort
	// without touching Command/Args/Refs -> must stay held.
	syncedWindowBase := res.Saved.Clone()
	res2, err := Edit(EditOptions{Base: syncedWindowBase}, func(doc *Document) (MergeReport, error) {
		a := doc.Config.Agents["claude"]
		a.Effort = "medium"
		doc.Config.Agents["claude"] = a
		doc.MarkAgent("claude")
		return MergeReport{}, nil
	})
	if err != nil {
		t.Fatalf("Edit synced non-exec failed: %v", err)
	}
	if err := grants.Check("agent:claude", res2.Saved.SecretConsumers()["agent:claude"]); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("agent:claude auto-granted by Effort edit: %v", err)
	}

	// 3) User sees the held command (Base == disk) and rewrites Args themselves -> granted.
	reviewedBase := res2.Saved.Clone()
	res3, err := Edit(EditOptions{Base: reviewedBase}, func(doc *Document) (MergeReport, error) {
		a := doc.Config.Agents["claude"]
		a.Args = []string{"--safe"}
		doc.Config.Agents["claude"] = a
		doc.MarkAgent("claude")
		return MergeReport{}, nil
	})
	if err != nil {
		t.Fatalf("Edit reviewed command failed: %v", err)
	}
	if err := grants.Check("agent:claude", res3.Saved.SecretConsumers()["agent:claude"]); err != nil {
		t.Fatalf("reviewed command should be granted, got: %v", err)
	}
}

func TestACPSecretConsumerPolicyAndUpgradeHold(t *testing.T) {
	dir := t.TempDir()
	base := agentspec.Agent{
		Command:  []string{"/usr/local/bin/my-acp"},
		Protocol: agentspec.ProtocolACP,
		Env:      map[string]string{"API_TOKEN": "op://vault/acp/token"},
		ACP: &agentspec.ACPSettings{
			Transport:     agentspec.ACPTransportHTTP,
			Version:       agentspec.ACPVersion2,
			Endpoint:      "http://127.0.0.1:8080/acp?secret=never-in-policy",
			AllowFS:       false,
			AllowTerminal: false,
			AuthMethod:    "oauth",
		},
	}
	cBase, ok := AgentSecretConsumer(base, "")
	if !ok {
		t.Fatal("expected ACP secret consumer")
	}
	// Endpoint URL must never appear in Consumer.Policy.
	for _, entry := range cBase.Policy {
		if strings.Contains(entry, "127.0.0.1") || strings.Contains(entry, "never-in-policy") {
			t.Fatalf("Consumer.Policy leaked endpoint: %q", entry)
		}
	}

	// Changing any synced ACP policy field must change the digest.
	mutations := map[string]func(*agentspec.Agent){
		"transport":      func(a *agentspec.Agent) { a.ACP.Transport = agentspec.ACPTransportWS },
		"version":        func(a *agentspec.Agent) { a.ACP.Version = agentspec.ACPVersion1 },
		"allow_fs":       func(a *agentspec.Agent) { a.ACP.AllowFS = true },
		"allow_terminal": func(a *agentspec.Agent) { a.ACP.AllowTerminal = true },
		"auth_method":    func(a *agentspec.Agent) { a.ACP.AuthMethod = "bearer" },
	}
	for name, mutate := range mutations {
		cp := base
		acpCopy := *base.ACP
		cp.ACP = &acpCopy
		mutate(&cp)
		cMut, ok := AgentSecretConsumer(cp, "")
		if !ok {
			t.Fatalf("%s: missing consumer", name)
		}
		if cMut.Digest() == cBase.Digest() {
			t.Fatalf("mutating ACP %s did not change secret consumer digest", name)
		}
	}

	// Upgrade-hold regression: a pre-upgrade secret-grants.json that held an ACP
	// consumer under the legacy protocol=acp-only digest must remain held after
	// upgrade via LegacyDigests rather than silently auto-granting.
	legacyACP := secretref.Consumer{
		Command: []string{"/usr/local/bin/my-acp"},
		Refs:    map[string]string{"API_TOKEN": "op://vault/acp/token"},
		Policy: []string{
			"yolo=false",
			"permission=",
			"sandbox=",
			"model=",
			"effort=",
			"commit_signature=false",
			"protocol=acp",
		},
	}
	oldDigest := legacyACP.Digest()
	grants := secretref.OpenGrants(dir)
	doc := map[string]any{
		"synced":      map[string]string{"agent:myacp": oldDigest},
		"synced_past": map[string][]string{"agent:myacp": {oldDigest}},
	}
	rawGrants, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.Write(grants.Path(), rawGrants); err != nil {
		t.Fatal(err)
	}
	if err := grants.Check("agent:myacp", cBase); !errors.Is(err, secretref.ErrNotGranted) {
		t.Fatalf("upgrade silently released held ACP grant: %v", err)
	}
	cfg := &Config{Agents: map[string]agentspec.Agent{"myacp": base}}
	held, err := HeldSecretConsumers(grants, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held[0].Key != "agent:myacp" {
		t.Fatalf("HeldSecretConsumers = %+v, want [agent:myacp]", held)
	}
	if err := held[0].Approve(grants); err != nil {
		t.Fatalf("Approve held ACP consumer: %v", err)
	}
	if err := grants.Check("agent:myacp", cBase); err != nil {
		t.Fatalf("Check after Approve: %v", err)
	}

	// HeldSecretConsumer.CommandLine formats command-less endpoint ACP from Policy
	// without ever embedding endpoint URLs.
	epOnly := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Env:      map[string]string{"API_TOKEN": "op://vault/acp/token"},
		ACP: &agentspec.ACPSettings{
			Transport: agentspec.ACPTransportHTTP,
			Endpoint:  "https://secret-user:secret-pass@remote.example/acp",
		},
	}
	cEP, ok := AgentSecretConsumer(epOnly, "")
	if !ok {
		t.Fatal("expected consumer for endpoint-only ACP")
	}
	gotCmd := HeldSecretConsumer{Key: "agent:remote", Consumer: cEP}.CommandLine()
	if gotCmd != "acp:http (endpoint)" {
		t.Fatalf("CommandLine() = %q, want %q", gotCmd, "acp:http (endpoint)")
	}
	if strings.Contains(gotCmd, "remote.example") || strings.Contains(gotCmd, "secret-") {
		t.Fatalf("CommandLine() leaked URL: %q", gotCmd)
	}
	epNoTransport := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Env:      map[string]string{"API_TOKEN": "op://vault/acp/token"},
	}
	cEPFallback, ok := AgentSecretConsumer(epNoTransport, "")
	if !ok {
		t.Fatal("expected consumer for command-less ACP fallback")
	}
	if got := (HeldSecretConsumer{Key: "agent:remote", Consumer: cEPFallback}).CommandLine(); got != "acp (endpoint)" {
		t.Fatalf("fallback CommandLine() = %q, want %q", got, "acp (endpoint)")
	}
}

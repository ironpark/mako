package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
)

func TestDocumentPreservesBrokenSectionsUnknownKeysAndLegacyForms(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path := filepath.Join(dir, "config.json")

	raw := `{
  "node_id": "n-keep",
  "name": 5,
  "ssh_hosts": "not-an-array",
  "agents": {
    "omp": ["custom-omp", "--fast"],
    "broken_agent": 123,
    "claude": {
      "command": ["claude"],
      "model": "sonnet"
    }
  },
  "context_servers": {
    "bad_srv": "oops",
    "good_srv": {
      "settings": {"id": 9007199254740993}
    }
  },
  "future_unknown": {"nested": [1, true, "verbatim"]}
}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// Saving an unrelated section (shell + handoff) succeeds while keeping
	// "name": 5, "ssh_hosts": "not-an-array", "broken_agent": 123,
	// "omp": ["custom-omp", "--fast"], "bad_srv": "oops", and "future_unknown".
	res, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		if doc.SectionError("name") == nil || doc.SectionError("ssh_hosts") == nil {
			t.Fatalf("expected section errors on name and ssh_hosts: %+v", doc.SectionErrors())
		}
		if doc.AgentError("broken_agent") == nil || doc.ServerError("bad_srv") == nil {
			t.Fatal("expected entry errors on broken_agent and bad_srv")
		}
		doc.Config.Shell = agentspec.Shell{Args: []string{"-l"}}
		doc.MarkSection("shell")
		doc.Config.Handoff = Handoff{BudgetTokens: 8000}
		doc.MarkSection("handoff")
		// Edit claude without touching omp or broken_agent.
		claude := doc.Config.Agents["claude"]
		claude.Effort = "high"
		doc.Config.Agents["claude"] = claude
		doc.MarkAgent("claude")
		return MergeReport{}, nil
	})
	if err != nil {
		t.Fatalf("Edit unrelated sections failed: %v", err)
	}
	if !res.Changed {
		t.Fatal("expected Changed=true")
	}

	afterBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	afterText := string(afterBytes)
	for _, snippet := range []string{
		`"name": 5`,
		`"ssh_hosts": "not-an-array"`,
		`"omp": [` + "\n" + `      "custom-omp",` + "\n" + `      "--fast"` + "\n" + `    ]`,
		`"broken_agent": 123`,
		`"bad_srv": "oops"`,
		`9007199254740993`,
		`"future_unknown": {`,
		`"effort": "high"`,
		`"budget_tokens": 8000`,
	} {
		if !strings.Contains(afterText, snippet) {
			t.Errorf("saved JSON missing %q:\n%s", snippet, afterText)
		}
	}

	// Attempting to edit a broken section ("name" or "ssh_hosts") or broken
	// entry ("broken_agent") must fail without altering the file on disk.
	for _, badEdit := range []func(*Document){
		func(doc *Document) {
			doc.Config.Name = "fixed"
			doc.MarkSection("name")
		},
		func(doc *Document) {
			doc.Config.SSHHosts = []SSHHost{{ID: "h1", Host: "box"}}
			doc.MarkSection("ssh_hosts")
		},
		func(doc *Document) {
			doc.Config.Agents["broken_agent"] = agentspec.Agent{Command: []string{"x"}}
			doc.MarkAgent("broken_agent")
		},
	} {
		if _, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
			badEdit(doc)
			return MergeReport{}, nil
		}); err == nil {
			t.Fatal("expected edit of broken section/entry to be refused")
		}
		nowBytes, _ := os.ReadFile(path)
		if !bytes.Equal(nowBytes, afterBytes) {
			t.Fatal("failed edit modified config.json on disk")
		}
	}
}

func TestDocumentNullEqualsMissingAndSyntaxErrorsFail(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", dir)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	doc, err := ParseDocument([]byte(`{
		"node_id": "n1",
		"ssh_key": null,
		"discovery": null,
		"peers": null,
		"agents": null,
		"context_servers": {"gh": {"settings": null}},
		"project_dirs": ["~/work", null],
		"ssh_hosts": null
	}`))
	if err != nil {
		t.Fatalf("ParseDocument failed: %v", err)
	}
	if len(doc.SectionErrors()) != 0 {
		t.Fatalf("unexpected section errors: %+v", doc.SectionErrors())
	}
	if doc.Config.SSHKey != "~/.ssh/id_ed25519.pub" {
		t.Fatalf("ssh_key: null got %q, want default key", doc.Config.SSHKey)
	}
	if !doc.Config.Discovery.MDNS || !doc.Config.Discovery.Tailscale {
		t.Fatalf("discovery: null got %+v, want defaults true", doc.Config.Discovery)
	}
	if len(doc.Config.ContextServers["gh"].Settings) != 0 {
		t.Fatalf("settings: null got %s, want empty", doc.Config.ContextServers["gh"].Settings)
	}
	if len(doc.Config.ProjectDirs) != 1 || doc.Config.ProjectDirs[0] != "~/work" {
		t.Fatalf("project_dirs got %v, want [~/work]", doc.Config.ProjectDirs)
	}

	// Syntax errors and non-object roots must fail ParseDocument.
	for _, invalid := range []string{"", "{corrupt", "[]", "null", "42", `"str"`, `{"a":1} trailing`} {
		if _, err := ParseDocument([]byte(invalid)); err == nil {
			t.Errorf("ParseDocument(%q) succeeded; want error", invalid)
		}
	}
}

func TestDocumentDuplicateSectionIsolationAndLegacyShellMigration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path := filepath.Join(dir, "config.json")

	// Duplicate non-p2p section is isolated and preserved when saving shell;
	// legacy agents.shell moves cleanly to top-level shell.
	raw := `{"node_id":"n1","ssh_hosts":[{"id":"a","host":"h1"}],"ssh_hosts":[{"id":"b","host":"h2"}],"agents":{"shell":{"command":["fish"],"env":{"K":"V"}}}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		if doc.SectionError("ssh_hosts") == nil {
			t.Fatal("expected duplicate ssh_hosts section error")
		}
		doc.Config.Shell.Args = []string{"-l"}
		doc.MarkSection("shell")
		return MergeReport{}, nil
	}); err != nil {
		t.Fatalf("Edit shell failed: %v", err)
	}
	savedBytes, _ := os.ReadFile(path)
	savedText := string(savedBytes)
	if strings.Count(savedText, `"ssh_hosts":`) != 2 {
		t.Fatalf("duplicate ssh_hosts blocks were lost:\n%s", savedText)
	}
	if strings.Contains(savedText, `"agents":`) {
		t.Fatalf("legacy agents.shell was not cleaned up:\n%s", savedText)
	}
	if !strings.Contains(savedText, `"fish"`) || !strings.Contains(savedText, `"-l"`) {
		t.Fatalf("migrated shell missing command or args:\n%s", savedText)
	}

	// Missing file uses Fallback (preserving NodeID and existing settings).
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fallback := Default()
	fallback.NodeID = "preserved-node-id"
	fallback.Name = "mbp"
	on := true
	if _, err := Edit(EditOptions{Fallback: fallback}, func(doc *Document) (MergeReport, error) {
		doc.Config.ContextServers = map[string]mcp.Server{"team": {Enabled: &on}}
		doc.MarkServer("team")
		return MergeReport{}, nil
	}); err != nil {
		t.Fatalf("Edit with missing file failed: %v", err)
	}
	reloaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.NodeID != "preserved-node-id" || !reloaded.ContextServers["team"].On() {
		t.Fatalf("fallback not preserved: node_id=%q servers=%+v", reloaded.NodeID, reloaded.ContextServers)
	}
	_ = json.Valid(savedBytes)
}

func TestDocumentNormalizesLegacyAllowTemplateOnLoadAndSave(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path := filepath.Join(dir, "config.json")

	raw := `{
  "node_id": "n-meta",
  "agents": {
    "claude": {
      "command": ["claude"],
      "allow_template": false,
      "future_agent_field": "keep",
      "profiles": [
        {"name": "legacy-off", "allow_template": false, "future_prof_field": 7},
        {"name": "both-explicit", "allow_meta_prompt": true, "allow_template": false},
        {"name": "null-meta", "allow_meta_prompt": null, "allow_template": false}
      ]
    },
    "codex": {
      "command": ["codex"],
      "allow_meta_prompt": true,
      "allow_template": false
    },
    "omp": ["omp", "--fast"],
    "broken": 42
  }
}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// Load promotes legacy allow_template into AllowMetaPrompt on both agents and profiles.
	doc, err := ReadDocument(path)
	if err != nil {
		t.Fatalf("ReadDocument: %v", err)
	}
	claude := doc.Config.Agents["claude"]
	if claude.MetaPromptAllowed() {
		t.Fatalf("expected claude.MetaPromptAllowed() == false, got true")
	}
	if p, ok := claude.Profile("legacy-off"); !ok || p.MetaPromptAllowed() {
		t.Fatalf("expected legacy-off profile MetaPromptAllowed()==false: %+v", p)
	}
	if p, ok := claude.Profile("both-explicit"); !ok || !p.MetaPromptAllowed() {
		t.Fatalf("expected both-explicit profile MetaPromptAllowed()==true: %+v", p)
	}
	if p, ok := claude.Profile("null-meta"); !ok || p.MetaPromptAllowed() {
		t.Fatalf("expected null-meta profile MetaPromptAllowed()==false: %+v", p)
	}
	if codex := doc.Config.Agents["codex"]; !codex.MetaPromptAllowed() {
		t.Fatalf("expected codex explicit allow_meta_prompt=true to win over allow_template=false")
	}

	// Editing an unrelated section still strips legacy allow_template keys from
	// saved JSON while keeping unknown keys, legacy command arrays, and broken entries.
	res, err := Edit(EditOptions{}, func(doc *Document) (MergeReport, error) {
		doc.Config.Handoff = Handoff{BudgetTokens: 12000}
		doc.MarkSection("handoff")
		return MergeReport{}, nil
	})
	if err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if !res.Changed {
		t.Fatal("expected Changed=true")
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	savedText := string(saved)
	if strings.Contains(savedText, `"allow_template"`) {
		t.Fatalf("saved config.json still contains legacy allow_template:\n%s", savedText)
	}
	for _, want := range []string{
		`"allow_meta_prompt": false`,
		`"allow_meta_prompt": true`,
		`"future_agent_field": "keep"`,
		`"future_prof_field": 7`,
		`"broken": 42`,
		`"omp": [`,
	} {
		if !strings.Contains(savedText, want) {
			t.Errorf("saved config.json missing %q:\n%s", want, savedText)
		}
	}

	// Re-parsing saved JSON yields identical decoded AllowMetaPrompt values with no duplicates.
	reloaded, err := ReadDocument(path)
	if err != nil {
		t.Fatalf("reload ReadDocument: %v", err)
	}
	if reloaded.Config.Agents["claude"].MetaPromptAllowed() {
		t.Fatal("reloaded claude should have MetaPromptAllowed() == false")
	}
	if !reloaded.Config.Agents["codex"].MetaPromptAllowed() {
		t.Fatal("reloaded codex should have MetaPromptAllowed() == true")
	}
	if p, _ := reloaded.Config.Agents["claude"].Profile("both-explicit"); !p.MetaPromptAllowed() {
		t.Fatal("reloaded both-explicit should keep MetaPromptAllowed() == true")
	}
	if p, _ := reloaded.Config.Agents["claude"].Profile("null-meta"); p.MetaPromptAllowed() {
		t.Fatal("reloaded null-meta should have MetaPromptAllowed() == false")
	}
}

func TestMetaPromptsDirAndTemplatesLegacyDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	mpDir, err := MetaPromptsDir()
	if err != nil {
		t.Fatal(err)
	}
	if mpDir != filepath.Join(dir, "meta-prompts") {
		t.Fatalf("MetaPromptsDir() = %q, want %q", mpDir, filepath.Join(dir, "meta-prompts"))
	}
	legacyDir, err := TemplatesLegacyDir()
	if err != nil {
		t.Fatal(err)
	}
	if legacyDir != filepath.Join(dir, "templates") {
		t.Fatalf("TemplatesLegacyDir() = %q, want %q", legacyDir, filepath.Join(dir, "templates"))
	}
}

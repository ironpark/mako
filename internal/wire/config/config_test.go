package config

import (
	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDefaultsSSHKey(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", dir)
	path := filepath.Join(dir, "config.json")
	load := func(body string) string {
		t.Helper()
		if body == "" {
			os.Remove(path)
		} else if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.SSHKey
	}

	if got := load(`{"node_id": "n1"}`); got != "" {
		t.Fatalf("without a key in ~/.ssh: %q, want none", got)
	}
	ssh := filepath.Join(home, ".ssh")
	os.MkdirAll(ssh, 0o700)
	for _, name := range []string{"id_rsa.pub", "id_ed25519.pub"} {
		if err := os.WriteFile(filepath.Join(ssh, name), []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := load(`{"node_id": "n1"}`); got != "~/.ssh/id_ed25519.pub" {
		t.Fatalf("left out: %q, want ~/.ssh/id_ed25519.pub", got)
	}
	if got := load(""); got != "~/.ssh/id_ed25519.pub" {
		t.Fatalf("fresh install: %q, want ~/.ssh/id_ed25519.pub", got)
	}
	if got := load(`{"node_id": "n1", "ssh_key": ""}`); got != "" {
		t.Fatalf("set empty: %q, want none", got)
	}
	if got := load(`{"node_id": "n1", "ssh_key": "~/keys/work.pub"}`); got != "~/keys/work.pub" {
		t.Fatalf("set: %q, want ~/keys/work.pub", got)
	}
}

// A shell an older configuration kept among its agents moves to its own
// place, the login shell it named by default left to follow the user's.
func TestTheShellLeavesTheAgents(t *testing.T) {
	cfg := &Config{Agents: map[string]agentspec.Agent{
		"shell":  {Command: []string{agentspec.DefaultShell()}, Env: map[string]string{"A": "b"}},
		"claude": {},
	}}
	cfg.TakeShell()
	if _, ok := cfg.Agents["shell"]; ok || len(cfg.Agents) != 1 {
		t.Fatalf("agents %v", cfg.Agents)
	}
	if cfg.Shell.Command != nil || cfg.Shell.Env["A"] != "b" {
		t.Fatalf("shell %+v", cfg.Shell)
	}
	cfg = &Config{Agents: map[string]agentspec.Agent{"shell": {Command: []string{"fish"}}}}
	cfg.TakeShell()
	if len(cfg.Shell.Command) != 1 || cfg.Shell.Command[0] != "fish" {
		t.Fatalf("a shell of its own became %+v", cfg.Shell)
	}
}

// A node shares its workspace unless its config says not to, or, saying
// nothing, the window's own setting it took the place of was turned off.
func TestWorkspaceSyncs(t *testing.T) {
	on, off := true, false
	tests := []struct {
		name string
		sync *bool
		gui  string // gui.json; "" for none
		want bool
	}{
		{"nothing said", nil, "", true},
		{"the window followed", nil, `{"sync_workspace":true}`, true},
		{"the window did not follow", nil, `{"sync_workspace":false}`, false},
		{"the window said nothing", nil, `{"theme":"dark"}`, true},
		{"gui.json unreadable", nil, `{`, true},
		{"on, whatever the window", &on, `{"sync_workspace":false}`, true},
		{"off", &off, "", false},
	}
	for _, tt := range tests {
		dir := t.TempDir()
		if tt.gui != "" {
			if err := os.WriteFile(filepath.Join(dir, "gui.json"), []byte(tt.gui), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := (Workspace{Sync: tt.sync}).Syncs(dir); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestNormalizeProjectDirsAndRoundtrip(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", dir)

	got := NormalizeProjectDirs([]string{
		"  ",
		"~/Projects/",
		filepath.Join(home, "Projects"),
		"/opt/work//repos/",
		"~",
		home,
	})
	want := []string{"~/Projects", "/opt/work/repos", "~"}
	if len(got) != len(want) {
		t.Fatalf("NormalizeProjectDirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("NormalizeProjectDirs[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	cfg := Default()
	cfg.ProjectDirs = []string{"~/Projects/", "/tmp/work"}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.ProjectDirs) != 2 || loaded.ProjectDirs[0] != "~/Projects" || loaded.ProjectDirs[1] != "/tmp/work" {
		t.Fatalf("loaded.ProjectDirs = %v", loaded.ProjectDirs)
	}
}

func TestP2PDefaultsAndParticipationPrecedence(t *testing.T) {
	var def P2P
	if !def.LANEnabled() || !def.I2PFallbackEnabled() {
		t.Fatalf("nil LAN/I2PFallback must default to true: %+v", def)
	}
	if got := def.EffectiveParticipation(); got != ParticipationLight {
		t.Fatalf("default EffectiveParticipation = %q, want %q", got, ParticipationLight)
	}
	// Legacy Relay: true promotes empty Participation to contributor.
	if got := (P2P{Relay: true}).EffectiveParticipation(); got != ParticipationContributor {
		t.Fatalf("legacy Relay=true EffectiveParticipation = %q, want %q", got, ParticipationContributor)
	}
	// Explicit Participation: "off" beats legacy Relay: true.
	if got := (P2P{Relay: true, Participation: ParticipationOff}).EffectiveParticipation(); got != ParticipationOff {
		t.Fatalf("explicit off with Relay=true = %q, want %q", got, ParticipationOff)
	}
	// Unknown non-empty value normalizes to light with ok=false.
	if norm, ok := NormalizeParticipation("bogus"); ok || norm != ParticipationLight {
		t.Fatalf("NormalizeParticipation(bogus) = (%q, %v), want (%q, false)", norm, ok, ParticipationLight)
	}
	off := false
	custom := P2P{LAN: &off, I2PFallback: &off}
	if custom.LANEnabled() || custom.I2PFallbackEnabled() {
		t.Fatalf("explicit false toggles ignored: %+v", custom)
	}
}

func TestP2PHostPortValidation(t *testing.T) {
	tests := []struct {
		listen   string
		wantHost string
		wantPort int
		wantErr  bool
	}{
		{"", "", DefaultP2PPort, false},
		{":4243", "", 4243, false},
		{"localhost:4243", "127.0.0.1", 4243, false},
		{"127.0.0.1:0", "127.0.0.1", 0, false},
		{"[::]:4243", "::", 4243, false},
		{"example.com:4243", "", 0, true},
		{"127.0.0.1:99999", "", 0, true},
	}
	for _, tc := range tests {
		host, port, err := (P2P{Listen: tc.listen}).HostPort()
		if tc.wantErr {
			if err == nil {
				t.Errorf("HostPort(%q) = (%q, %d, nil), want error", tc.listen, host, port)
			}
			continue
		}
		if err != nil || host != tc.wantHost || port != tc.wantPort {
			t.Errorf("HostPort(%q) = (%q, %d, %v), want (%q, %d, nil)", tc.listen, host, port, err, tc.wantHost, tc.wantPort)
		}
	}
}

func TestSavePreservesDaemonOwnedSections(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	off := false
	initial := Default()
	initial.Name = "node-a"
	initial.Decision = Decision{
		Provider: "openai",
		Model:    "gpt-6-luna",
		Models:   map[string]string{"openai": "gpt-6-luna"},
	}
	initial.TextModel = TextModel{
		Provider:  "ollama",
		BaseURL:   "http://127.0.0.1:11434",
		Model:     "qwen2.5:3b",
		APIKeyEnv: "CUSTOM_KEY",
		Tasks: TextModelTasks{
			SessionTitle:  nil,
			BranchName:    &off,
			CommitMessage: nil,
			PRDescription: &off,
		},
	}
	// First write creates the file with Decision and TextModel intact.
	if err := SaveWithDaemonOwned(initial); err != nil {
		t.Fatalf("SaveWithDaemonOwned: %v", err)
	}

	// Simulate a stale GUI copy (with empty/old Decision and TextModel) editing Name and calling Save.
	staleGUI := Default()
	staleGUI.NodeID = initial.NodeID
	staleGUI.Name = "node-b"
	staleGUI.Decision = Decision{}
	staleGUI.TextModel = TextModel{}
	if err := Save(staleGUI); err != nil {
		t.Fatalf("Save(staleGUI): %v", err)
	}
	// Caller's struct must not have been mutated in place.
	if staleGUI.Decision.Provider != "" || staleGUI.TextModel.Provider != "" {
		t.Fatalf("Save mutated caller struct: decision=%+v textModel=%+v", staleGUI.Decision, staleGUI.TextModel)
	}

	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Name != "node-b" {
		t.Fatalf("Name = %q, want node-b", loaded.Name)
	}
	if loaded.Decision.Provider != "openai" || loaded.Decision.Model != "gpt-6-luna" || loaded.Decision.Models["openai"] != "gpt-6-luna" {
		t.Fatalf("Decision was clobbered: %+v", loaded.Decision)
	}
	if loaded.TextModel.Provider != "ollama" || loaded.TextModel.BaseURL != "http://127.0.0.1:11434" || loaded.TextModel.Model != "qwen2.5:3b" || loaded.TextModel.APIKeyEnv != "CUSTOM_KEY" {
		t.Fatalf("TextModel was clobbered: %+v", loaded.TextModel)
	}
	if !loaded.TextModel.Tasks.SessionTitleEnabled() || loaded.TextModel.Tasks.BranchNameEnabled() || !loaded.TextModel.Tasks.CommitMessageEnabled() || loaded.TextModel.Tasks.PRDescriptionEnabled() {
		t.Fatalf("TextModel.Tasks clobbered: %+v", loaded.TextModel.Tasks)
	}

	// Daemon clearing Decision and TextModel via SaveWithDaemonOwned must stick,
	// and a subsequent stale GUI Save holding the old non-empty values must NOT resurrect them.
	cleared := *loaded
	cleared.Decision = Decision{}
	cleared.TextModel = TextModel{}
	if err := SaveWithDaemonOwned(&cleared); err != nil {
		t.Fatalf("SaveWithDaemonOwned(cleared): %v", err)
	}
	staleResurrect := *loaded // still holds old Decision and TextModel
	staleResurrect.Name = "node-c"
	if err := Save(&staleResurrect); err != nil {
		t.Fatalf("Save(staleResurrect): %v", err)
	}
	final, err := Load()
	if err != nil {
		t.Fatalf("Load(final): %v", err)
	}
	if final.Name != "node-c" {
		t.Fatalf("final.Name = %q, want node-c", final.Name)
	}
	if final.Decision.Provider != "" || final.TextModel.Provider != "" {
		t.Fatalf("stale Save resurrected cleared daemon sections: decision=%+v textModel=%+v", final.Decision, final.TextModel)
	}
}

func TestTextModelCloneDeepCopiesTaskPointers(t *testing.T) {
	on, off := true, false
	orig := TextModel{
		Provider: "openai",
		Model:    "gpt-5-nano",
		Tasks: TextModelTasks{
			SessionTitle:  &on,
			BranchName:    &off,
			CommitMessage: &on,
			PRDescription: &off,
		},
	}
	cp := orig.Clone()
	*cp.Tasks.SessionTitle = false
	*cp.Tasks.BranchName = true
	if !orig.Tasks.SessionTitleEnabled() || orig.Tasks.BranchNameEnabled() {
		t.Fatalf("mutating clone affected original: %+v", orig.Tasks)
	}
}

func TestSavePropagatesCorruptExistingConfigAndSerializesConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}

	// Corrupt existing config.json must NOT be silently overwritten by Save.
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(Default()); err == nil {
		t.Fatal("expected Save to fail when existing config.json is malformed")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "{corrupt" {
		t.Fatalf("corrupt config was overwritten: %q, %v", string(raw), err)
	}

	// Valid config: concurrent Save + SaveWithDaemonOwned must serialize cleanly
	// without losing daemon-owned TextModel or failing with torn JSON.
	base := Default()
	base.Name = "init"
	base.TextModel = TextModel{Provider: "ollama", Model: "qwen2.5:3b"}
	if err := SaveWithDaemonOwned(base); err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 2)
	go func() {
		for range 10 {
			c := Default()
			c.NodeID = base.NodeID
			c.Name = "gui-edit"
			if err := Save(c); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()
	go func() {
		for range 10 {
			c := Default()
			c.NodeID = base.NodeID
			c.Name = "daemon-edit"
			c.TextModel = TextModel{Provider: "ollama", Model: "qwen2.5:3b"}
			if err := SaveWithDaemonOwned(c); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent save failed: %v", err)
		}
	}
	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load after concurrent writes: %v", err)
	}
	if loaded.TextModel.Provider != "ollama" || loaded.TextModel.Model != "qwen2.5:3b" {
		t.Fatalf("TextModel lost under concurrent Save: %+v", loaded.TextModel)
	}
}

func TestMalformedTextModelDoesNotBreakLoadOrReload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		body string
	}{
		{"scalar", `{"node_id":"n1","name":"keep-me","text_model":"bad"}`},
		{"wrong_tasks_type", `{"node_id":"n1","name":"keep-me","text_model":{"provider":"openai","model":"gpt-5-nano","tasks":"yes"}}`},
		{"wrong_model_type", `{"node_id":"n1","name":"keep-me","text_model":{"provider":"openai","model":123}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load failed on malformed text_model: %v", err)
			}
			if cfg.Name != "keep-me" {
				t.Fatalf("ordinary setting Name = %q, want keep-me", cfg.Name)
			}
			if cfg.TextModel.DecodeError() == "" {
				t.Fatal("expected non-empty DecodeError")
			}
			if cfg.TextModel.Provider != "" || cfg.TextModel.Model != "" {
				t.Fatalf("malformed text_model must disable text_model fields: %+v", cfg.TextModel)
			}
			// Unrelated GUI Save must succeed and preserve the malformed block until fixed.
			unrelated := *cfg
			unrelated.Name = "updated-name"
			unrelated.TextModel = TextModel{}
			if err := Save(&unrelated); err != nil {
				t.Fatalf("Save with malformed text_model on disk: %v", err)
			}
			reloaded, err := Load()
			if err != nil {
				t.Fatalf("reload after Save: %v", err)
			}
			if reloaded.Name != "updated-name" || reloaded.TextModel.DecodeError() == "" {
				t.Fatalf("after Save: name=%q decodeErr=%q", reloaded.Name, reloaded.TextModel.DecodeError())
			}
		})
	}
}

func TestReadIdentityNoSideEffects(t *testing.T) {
	missingHome := filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv("MAKO_HOME", missingHome)

	id, name, ok, err := ReadIdentity()
	if err != nil {
		t.Fatalf("ReadIdentity missing: %v", err)
	}
	if ok || id != "" || name != "" {
		t.Fatalf("ReadIdentity missing = (%q, %q, %v), want empty/false", id, name, ok)
	}
	if _, statErr := os.Stat(missingHome); !os.IsNotExist(statErr) {
		t.Fatalf("ReadIdentity created MAKO_HOME %q (err=%v)", missingHome, statErr)
	}

	emptyHome := t.TempDir()
	t.Setenv("MAKO_HOME", emptyHome)
	id, name, ok, err = ReadIdentity()
	if err != nil || ok || id != "" || name != "" {
		t.Fatalf("ReadIdentity empty dir = (%q, %q, %v, %v)", id, name, ok, err)
	}
	entries, err := os.ReadDir(emptyHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("ReadIdentity created files in empty MAKO_HOME: %v", entries)
	}

	cfgPath := filepath.Join(emptyHome, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"node_id":"nid-42","name":"box-42"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	id, name, ok, err = ReadIdentity()
	if err != nil || !ok || id != "nid-42" || name != "box-42" {
		t.Fatalf("ReadIdentity valid = (%q, %q, %v, %v), want (nid-42, box-42, true, nil)", id, name, ok, err)
	}
	if _, statErr := os.Stat(cfgPath + ".lock"); !os.IsNotExist(statErr) {
		t.Fatalf("ReadIdentity created lock file")
	}

	if err := os.WriteFile(cfgPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, name, ok, err := ReadIdentity(); err != nil || ok || id != "" || name != "" {
		t.Fatalf("ReadIdentity empty JSON = (%q, %q, %v, %v), want empty/false/nil", id, name, ok, err)
	}

	if err := os.WriteFile(cfgPath, []byte(`{bad json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := ReadIdentity(); err == nil || ok {
		t.Fatalf("ReadIdentity malformed = (ok=%v, err=%v), want false + error", ok, err)
	}
}

func TestWorkspaceSyncsCacheInvalidation(t *testing.T) {
	dir := t.TempDir()
	guiPath := filepath.Join(dir, "gui.json")
	var w Workspace

	if !w.Syncs(dir) {
		t.Fatal("missing gui.json should default to true")
	}
	if err := os.WriteFile(guiPath, []byte(`{"sync_workspace":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if w.Syncs(dir) {
		t.Fatal("gui.json sync_workspace=false should return false")
	}
	// Second read hits cache.
	if w.Syncs(dir) {
		t.Fatal("cached gui.json sync_workspace=false should stay false")
	}
	// Update gui.json -> cache invalidates via size/mtime change.
	if err := os.WriteFile(guiPath, []byte(`{"sync_workspace":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !w.Syncs(dir) {
		t.Fatal("updated gui.json sync_workspace=true should invalidate cache")
	}
	// Removing gui.json reverts to default true and evicts stale entry.
	if err := os.Remove(guiPath); err != nil {
		t.Fatal(err)
	}
	if !w.Syncs(dir) {
		t.Fatal("deleted gui.json should default to true")
	}
}

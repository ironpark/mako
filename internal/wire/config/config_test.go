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

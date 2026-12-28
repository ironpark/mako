package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
)

// An agent edited in the config file is launched as edited, and the node
// says so, without a restart.
func TestAgentsFollowTheConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Switched on, as an agent not installed here, as on CI, is not offered.
	on := true
	write(`{"agents": {"claude": {"command": ["claude"], "enabled": true}}}`)
	d := New(&config.Config{NodeID: "n1", Agents: map[string]agentspec.Agent{"claude": {Command: []string{"claude"}, Enabled: &on}}}, nil)
	d.FollowAgents(path)

	later := time.Now().Add(time.Second)
	write(`{"agents": {"claude": {"command": ["claude"], "enabled": true, "profiles": [{"name": "opus", "args": ["--model", "opus"]}]}}}`)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if p, ok := d.agents()["claude"].Profile("opus"); !ok || len(p.Args) != 2 {
		t.Fatalf("claude after the edit = %+v", d.agents()["claude"])
	}
	var profiles []string
	for _, a := range d.Self().GetAgents() {
		if a.GetName() == "claude" {
			profiles = a.GetProfiles()
		}
	}
	if len(profiles) != 1 || profiles[0] != "opus" {
		t.Fatalf("the node advertises claude's profiles as %q", profiles)
	}

	write(`{"agents": `) // half written
	if err := os.Chtimes(path, later.Add(time.Second), later.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.agents()["claude"].Profile("opus"); !ok {
		t.Fatal("a config file that does not parse replaced the agents")
	}
}

func TestSyncBuiltinSkillsSupportsOmpAndOmo(t *testing.T) {
	home := t.TempDir()
	ompDir := filepath.Join(home, ".omp", "agent")
	omoDir := filepath.Join(home, ".omo", "agent")
	if err := os.MkdirAll(ompDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(omoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("OMO_CODING_AGENT_DIR", "")

	d := New(&config.Config{NodeID: "n1"}, nil)
	d.syncBuiltinSkills(t.Context())

	for _, root := range []string{ompDir, omoDir} {
		if _, err := os.Stat(filepath.Join(root, "skills", "mako", "SKILL.md")); err != nil {
			t.Fatalf("expected synced skill under %s: %v", root, err)
		}
		if _, err := os.Stat(filepath.Join(root, "skills", "mako", "cli", "projects-and-agents.md")); err != nil {
			t.Fatalf("expected synced subfolder skill under %s: %v", root, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills")); !os.IsNotExist(err) {
		t.Fatalf("uninitialized ~/.claude should be skipped, stat err=%v", err)
	}
}

func TestConfigConcurrentDecisionUpdateAndReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"node_id":"n1","name":"node"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{
		NodeID: "n1",
		Name:   "node",
		Decision: config.Decision{
			Provider: "anthropic",
			Model:    "claude-sonnet-4-6",
			Models:   map[string]string{"anthropic": "claude-sonnet-4-6"},
		},
	}, nil)
	d.FollowAgents(path)

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			for i := range 25 {
				switch g % 3 {
				case 0:
					next := d.decisionConfig()
					if next.Models == nil {
						next.Models = map[string]string{}
					}
					next.Provider = "openai"
					next.Model = fmt.Sprintf("gpt-test-%d", i)
					next.Models["openai"] = next.Model
					if err := d.setDecisionConfig(next); err != nil {
						t.Error(err)
					}
				case 1:
					_ = d.Self()
					_ = d.localDevices(t.Context())
				case 2:
					_ = d.followed()
					dc := d.decisionConfig()
					if dc.Models != nil {
						dc.Models["mutated-caller-copy"] = "safe"
					}
				}
			}
		})
	}
	wg.Wait()
	// Confirm caller-side mutation never leaked into daemon's decision config.
	if _, leaked := d.decisionConfig().Models["mutated-caller-copy"]; leaked {
		t.Fatal("caller mutation of decisionConfig().Models leaked into daemon state")
	}
}

func TestFollowedConfigStatFastPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"node_id":"n1","agents":{"claude":{"command":["claude"],"enabled":true}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "n1"}, nil)
	d.FollowAgents(path)

	reads := func() int {
		d.agentFile.mu.Lock()
		defer d.agentFile.mu.Unlock()
		return d.agentFile.reads
	}
	if got := reads(); got != 1 {
		t.Fatalf("reads after FollowAgents = %d, want 1", got)
	}
	for range 10 {
		_ = d.followed()
	}
	if got := reads(); got != 1 {
		t.Fatalf("reads after repeated unchanged followed() calls = %d, want 1", got)
	}

	// setDecisionConfig updates stat cache so subsequent followed() does not re-read.
	if err := d.setDecisionConfig(config.Decision{Provider: "anthropic", Model: "sonnet"}); err != nil {
		t.Fatal(err)
	}
	_ = d.followed()
	if got := reads(); got != 1 {
		t.Fatalf("reads after setDecisionConfig + followed() = %d, want 1", got)
	}
}

func TestFollowedConfigMissingRecreatedAndMalformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	orig := `{"node_id":"n1","agents":{"claude":{"command":["claude"],"enabled":true}}}`
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "n1"}, nil)
	d.FollowAgents(path)

	reads := func() int {
		d.agentFile.mu.Lock()
		defer d.agentFile.mu.Unlock()
		return d.agentFile.reads
	}
	fiOrig, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Delete file -> followed() invalidates stat cache without failing;
	// recreating with identical ModTime and Size triggers re-read once.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_ = d.followed()
	recreated := `{"node_id":"n1","agents":{"claude":{"command":["c-new2"],"enabled":true}}}`
	if len(recreated) != len(orig) {
		t.Fatalf("test setup error: length mismatch %d vs %d", len(recreated), len(orig))
	}
	if err := os.WriteFile(path, []byte(recreated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fiOrig.ModTime(), fiOrig.ModTime()); err != nil {
		t.Fatal(err)
	}
	_ = d.followed()
	if got := reads(); got != 2 {
		t.Fatalf("reads after delete+recreate with same mtime/size = %d, want 2", got)
	}
	if cmd := d.agents()["claude"].Command; len(cmd) != 1 || cmd[0] != "c-new2" {
		t.Fatalf("recreated config not reloaded: %v", cmd)
	}

	// 2. 0-byte / malformed JSON is read once (cached by stat) and keeps prior agents.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	later := fiOrig.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		_ = d.followed()
	}
	if got := reads(); got != 3 {
		t.Fatalf("reads on unchanged 0-byte file = %d, want 3", got)
	}
	if cmd := d.agents()["claude"].Command; len(cmd) != 1 || cmd[0] != "c-new2" {
		t.Fatalf("0-byte file clobbered prior agents: %v", cmd)
	}
}

func TestSetDecisionConfigMalformedJSONAndWriteErrorDoNotMutateState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"node_id":"n1","decision":{"provider":"anthropic","model":"claude-sonnet-4-6"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{
		NodeID: "n1",
		Decision: config.Decision{
			Provider: "anthropic",
			Model:    "claude-sonnet-4-6",
		},
	}, nil)
	d.FollowAgents(path)

	// 1. Malformed JSON on disk: setDecisionConfig must fail without mutating in-memory state.
	if err := os.WriteFile(path, []byte(`{"node_id": `), 0o600); err != nil {
		t.Fatal(err)
	}
	err := d.setDecisionConfig(config.Decision{
		Provider: "google",
		Model:    "gemini-probe-broken",
	})
	if err == nil {
		t.Fatal("expected setDecisionConfig to fail on malformed config.json")
	}
	if got := d.decisionConfig(); got.Provider != "anthropic" || got.Model != "claude-sonnet-4-6" {
		t.Fatalf("d.decisionConfig() mutated on error: %+v", got)
	}
	if got := d.config().Decision; got.Provider != "anthropic" || got.Model != "claude-sonnet-4-6" {
		t.Fatalf("d.config().Decision mutated on error: %+v", got)
	}

	// 2. fsutil.Write failure (target path is a directory): must fail without mutating in-memory state.
	badPath := filepath.Join(dir, "as-dir")
	if err := os.Mkdir(badPath, 0o700); err != nil {
		t.Fatal(err)
	}
	d.agentFile.mu.Lock()
	d.agentFile.path = badPath
	d.agentFile.mu.Unlock()
	if err := d.setDecisionConfig(config.Decision{
		Provider: "openai",
		Model:    "gpt-broken",
	}); err == nil {
		t.Fatal("expected setDecisionConfig to fail when target path is a directory")
	}
	if got := d.decisionConfig(); got.Provider != "anthropic" || got.Model != "claude-sonnet-4-6" {
		t.Fatalf("d.decisionConfig() mutated on write error: %+v", got)
	}
	if got := d.config().Decision; got.Provider != "anthropic" || got.Model != "claude-sonnet-4-6" {
		t.Fatalf("d.config().Decision mutated on write error: %+v", got)
	}
}

func TestSetDecisionConfigSyncsExternalDiskEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"node_id":"n1","agents":{"claude":{"command":["claude-v1"],"enabled":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "n1"}, nil)
	d.FollowAgents(path)

	// External edit to agents on disk before setDecisionConfig (without calling followed() first).
	edited := `{"node_id":"n1","agents":{"codex":{"command":["codex-v2"],"enabled":true}}}`
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}

	if err := d.setDecisionConfig(config.Decision{Provider: "openai", Model: "gpt-5"}); err != nil {
		t.Fatalf("setDecisionConfig: %v", err)
	}

	agentsMap := d.agents()
	if _, hasClaude := agentsMap["claude"]; hasClaude {
		t.Fatalf("stale claude agent remained after external disk removal: %+v", agentsMap)
	}
	if cmd := agentsMap["codex"].Command; len(cmd) != 1 || cmd[0] != "codex-v2" {
		t.Fatalf("d.agents() did not reflect disk edit: %+v", agentsMap)
	}
	if cfgAgents := d.config().Agents; len(cfgAgents["codex"].Command) != 1 || cfgAgents["codex"].Command[0] != "codex-v2" {
		t.Fatalf("d.config().Agents did not reflect disk edit: %+v", cfgAgents)
	}
	if dec := d.decisionConfig(); dec.Provider != "openai" || dec.Model != "gpt-5" {
		t.Fatalf("d.decisionConfig() = %+v", dec)
	}
}

func TestAgentInfoAndSpawnPresetsReportLegacyYoloArgs(t *testing.T) {
	on, off := true, false
	d := New(&config.Config{
		NodeID: "n1",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Command: []string{"claude"},
				Args:    []string{"--dangerously-skip-permissions"},
				Enabled: &on,
				Profiles: []agentspec.Profile{
					{Name: "inherit"},
					{Name: "safe", Yolo: &off},
				},
			},
		},
	}, nil)

	var claudeInfoYolo, inheritInfoYolo, safeInfoYolo bool
	for _, ai := range d.agentInfo() {
		if ai.GetName() != "claude" {
			continue
		}
		claudeInfoYolo = ai.GetYolo()
		for _, p := range ai.GetProfileDetails() {
			switch p.GetName() {
			case "inherit":
				inheritInfoYolo = p.GetYolo()
			case "safe":
				safeInfoYolo = p.GetYolo()
			}
		}
	}
	if !claudeInfoYolo || !inheritInfoYolo || safeInfoYolo {
		t.Fatalf("agentInfo YOLO = (agent:%v, inherit:%v, safe:%v), want (true, true, false)", claudeInfoYolo, inheritInfoYolo, safeInfoYolo)
	}

	gotPreset := map[string]bool{}
	for _, p := range d.spawnablePresets() {
		if p.Agent == "claude" {
			gotPreset[p.Target] = p.Yolo
		}
	}
	if !gotPreset["claude"] || !gotPreset["claude:inherit"] || gotPreset["claude:safe"] {
		t.Fatalf("spawnablePresets YOLO = %+v, want claude=true inherit=true safe=false", gotPreset)
	}
}

// The welcome of a request has the agents as last read, but as the config
// is now, and anew once that read is old; a node listing always reads them.
func TestWelcomeHasTheAgentsAsLastRead(t *testing.T) {
	cfg, on := config.Default(), true
	cfg.Agents = map[string]agentspec.Agent{"mock": {Command: []string{"mock"}, Enabled: &on, Model: "one"}}
	d := New(cfg, nil)
	mock := func(infos []*protocol.AgentInfo) *protocol.AgentInfo {
		i := slices.IndexFunc(infos, func(a *protocol.AgentInfo) bool { return a.GetName() == "mock" })
		if i < 0 {
			t.Fatal("no mock agent")
		}
		return infos[i]
	}
	seen := func(at time.Time) {
		d.agentInfoSeen.mu.Lock()
		defer d.agentInfoSeen.mu.Unlock()
		d.agentInfoSeen.at = at
	}

	listed := mock(d.Self().GetAgents())
	seen(time.Now().Add(time.Hour))
	if got := mock(d.recentAgentInfo(false)); got != listed {
		t.Fatal("a welcome read the agents again")
	}
	if err := d.updateConfigFile(func(c *config.Config) {
		a := c.Agents["mock"]
		a.Model = "two"
		c.Agents["mock"] = a
	}); err != nil {
		t.Fatal(err)
	}
	if got := mock(d.recentAgentInfo(false)); got.GetModel() != "two" {
		t.Fatalf("a welcome after a change of the config has model %q", got.GetModel())
	}
	seen(time.Now().Add(-agentInfoFresh))
	last := mock(d.recentAgentInfo(true))
	if seen(time.Now().Add(time.Hour)); mock(d.recentAgentInfo(true)) != last {
		t.Fatal("what a welcome read is not kept")
	}
	seen(time.Now().Add(-agentInfoFresh))
	if mock(d.recentAgentInfo(true)) == last {
		t.Fatal("a welcome has agents read too long ago")
	}
}

func BenchmarkWelcome(b *testing.B) {
	d := New(config.Default(), nil)
	b.ReportAllocs()
	for b.Loop() {
		d.selfWithAgents(false, d.recentAgentInfo(false))
	}
}

func TestAgentInfoCacheHitsAndInvalidations(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	claudeDir := filepath.Join(home, ".claude")
	agyCfgDir := filepath.Join(home, ".gemini", "antigravity-cli")
	for _, dir := range []string{codexHome, claudeDir, agyCfgDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", filepath.Join(home, ".mako"))
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	codexCfg := filepath.Join(codexHome, "config.toml")
	claudeCfg := filepath.Join(claudeDir, "settings.json")
	agyCfg := filepath.Join(agyCfgDir, "settings.json")
	if err := os.WriteFile(codexCfg, []byte("model = \"gpt-5.4\"\nmodel_reasoning_effort = \"high\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeCfg, []byte(`{"model":"claude-sonnet-4-6","effortLevel":"medium"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyCfg, []byte(`{"model":"gemini-3-pro","effort":"high"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	on := true
	cfg := config.Default()
	cfg.NodeID = "n-cache"
	cfg.IsolateHome = false
	cfg.Agents = map[string]agentspec.Agent{
		"codex":  {Command: []string{"codex"}, Enabled: &on},
		"claude": {Command: []string{"claude"}, Enabled: &on},
		"agy":    {Command: []string{"agy"}, Enabled: &on},
	}
	d := New(cfg, nil)

	reads := func() int {
		d.agentInfoSeen.mu.Lock()
		defer d.agentInfoSeen.mu.Unlock()
		return d.agentInfoSeen.reads
	}
	find := func(infos []*protocol.AgentInfo, name string) *protocol.AgentInfo {
		t.Helper()
		i := slices.IndexFunc(infos, func(a *protocol.AgentInfo) bool { return a.GetName() == name })
		if i < 0 {
			t.Fatalf("agent %q missing from %+v", name, infos)
		}
		return infos[i]
	}

	// First call populates cache; repeated Self, listNodes, and state calls reuse snapshot.
	first := d.Self().GetAgents()
	if got := find(first, "codex"); got.GetModel() != "gpt-5.4" || got.GetEffort() != "high" {
		t.Fatalf("initial codex = (%q, %q), want (gpt-5.4, high)", got.GetModel(), got.GetEffort())
	}
	if got := find(first, "claude"); got.GetModel() != "claude-sonnet-4-6" || got.GetEffort() != "medium" {
		t.Fatalf("initial claude = (%q, %q), want (claude-sonnet-4-6, medium)", got.GetModel(), got.GetEffort())
	}
	if got := find(first, "agy"); got.GetModel() != "gemini-3-pro" || got.GetEffort() != "high" {
		t.Fatalf("initial agy = (%q, %q), want (gemini-3-pro, high)", got.GetModel(), got.GetEffort())
	}
	if got := reads(); got != 1 {
		t.Fatalf("reads after initial Self() = %d, want 1", got)
	}

	for range 10 {
		if find(d.Self().GetAgents(), "codex") != find(first, "codex") {
			t.Fatal("Self() unexpectedly recomputed cached AgentInfo")
		}
		if find(d.listNodes(false)[0].GetAgents(), "codex") != find(first, "codex") {
			t.Fatal("listNodes() unexpectedly recomputed cached AgentInfo")
		}
		if find(d.state().GetNode().GetAgents(), "codex") != find(first, "codex") {
			t.Fatal("watchState state() unexpectedly recomputed cached AgentInfo")
		}
	}
	if got := reads(); got != 1 {
		t.Fatalf("reads after repeated Self/listNodes/state = %d, want 1", got)
	}

	// Editing codex config.toml immediately invalidates the daemon cache without waiting for TTL.
	later := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(codexCfg, []byte("model = \"gpt-6.2\"\nmodel_reasoning_effort = \"xhigh\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(codexCfg, later, later); err != nil {
		t.Fatal(err)
	}
	if got := find(d.Self().GetAgents(), "codex"); got.GetModel() != "gpt-6.2" || got.GetEffort() != "xhigh" {
		t.Fatalf("codex after config.toml edit = (%q, %q), want (gpt-6.2, xhigh)", got.GetModel(), got.GetEffort())
	}
	if got := reads(); got != 2 {
		t.Fatalf("reads after codex config.toml edit = %d, want 2", got)
	}

	// Editing claude settings.json immediately invalidates cache.
	later = later.Add(2 * time.Second)
	if err := os.WriteFile(claudeCfg, []byte(`{"model":"claude-opus-4-6","effortLevel":"max"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(claudeCfg, later, later); err != nil {
		t.Fatal(err)
	}
	if got := find(d.Self().GetAgents(), "claude"); got.GetModel() != "claude-opus-4-6" || got.GetEffort() != "max" {
		t.Fatalf("claude after settings.json edit = (%q, %q), want (claude-opus-4-6, max)", got.GetModel(), got.GetEffort())
	}
	if got := reads(); got != 3 {
		t.Fatalf("reads after claude settings.json edit = %d, want 3", got)
	}

	// Editing agy settings.json immediately invalidates cache.
	later = later.Add(2 * time.Second)
	if err := os.WriteFile(agyCfg, []byte(`{"model":"gemini-4-neon","effort":"low"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(agyCfg, later, later); err != nil {
		t.Fatal(err)
	}
	if got := find(d.Self().GetAgents(), "agy"); got.GetModel() != "gemini-4-neon" || got.GetEffort() != "low" {
		t.Fatalf("agy after settings.json edit = (%q, %q), want (gemini-4-neon, low)", got.GetModel(), got.GetEffort())
	}
	if got := reads(); got != 4 {
		t.Fatalf("reads after agy settings.json edit = %d, want 4", got)
	}

	// Config mutation via updateConfigFile immediately invalidates cache.
	if err := d.updateConfigFile(func(c *config.Config) {
		a := c.Agents["codex"]
		a.Model = "override-model"
		c.Agents["codex"] = a
	}); err != nil {
		t.Fatal(err)
	}
	if got := find(d.Self().GetAgents(), "codex"); got.GetModel() != "override-model" {
		t.Fatalf("codex after updateConfigFile = %q, want override-model", got.GetModel())
	}
	if got := reads(); got != 5 {
		t.Fatalf("reads after updateConfigFile = %d, want 5", got)
	}

	// Agent sync conflicts apply dynamically without mutating cached protos or re-reading.
	d.agentSync.mu.Lock()
	d.agentSync.conflicts = map[string]syncstate.AgentSyncConflict{
		"codex": {Kind: syncstate.ConflictProtocol, Summary: "protocol mismatch"},
	}
	d.agentSync.mu.Unlock()
	if got := find(d.Self().GetAgents(), "codex").GetSyncConflict(); got != "protocol mismatch" {
		t.Fatalf("local Self() SyncConflict = %q, want protocol mismatch", got)
	}
	if got := find(d.selfForCaller(true).GetAgents(), "codex").GetSyncConflict(); got != "" {
		t.Fatalf("peer selfForCaller(true) leaked SyncConflict = %q", got)
	}
	d.agentSync.mu.Lock()
	d.agentSync.conflicts = nil
	d.agentSync.mu.Unlock()
	if got := find(d.Self().GetAgents(), "codex").GetSyncConflict(); got != "" {
		t.Fatalf("cleared SyncConflict leaked into cached proto: %q", got)
	}
	if got := reads(); got != 5 {
		t.Fatalf("reads changed during sync conflict checks: %d, want 5", got)
	}

	// Changing PATH invalidates the cache immediately.
	t.Setenv("PATH", t.TempDir()+string(os.PathListSeparator)+os.Getenv("PATH"))
	_ = d.Self()
	if got := reads(); got != 6 {
		t.Fatalf("reads after PATH change = %d, want 6", got)
	}

	// TTL expiry refreshes snapshot.
	d.agentInfoSeen.mu.Lock()
	d.agentInfoSeen.at = time.Now().Add(-agentInfoFresh)
	d.agentInfoSeen.mu.Unlock()
	_ = d.Self()
	if got := reads(); got != 7 {
		t.Fatalf("reads after TTL expiry = %d, want 7", got)
	}

	// Concurrent Self / listNodes / state / recentAgentInfo / config updates stay race-free.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			for i := range 30 {
				switch g % 3 {
				case 0:
					_ = d.Self()
					_ = d.listNodes(false)
				case 1:
					_ = d.state()
					_ = d.recentAgentInfo(true)
				case 2:
					if i%5 == 0 {
						_ = d.updateConfigFile(func(c *config.Config) {
							a := c.Agents["codex"]
							a.Model = fmt.Sprintf("gpt-race-%d", i)
							c.Agents["codex"] = a
						})
					}
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkSelfForCaller(b *testing.B) {
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("MAKO_HOME", filepath.Join(home, ".mako"))
	d := New(config.Default(), nil)
	// Warm the cache.
	_ = d.selfForCaller(false)
	b.ReportAllocs()
	for b.Loop() {
		_ = d.selfForCaller(false)
	}
}

package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
)

func agyLeasedDriver(t *testing.T) agent.LeasedMCPConfig {
	t.Helper()
	entry, ok := agentreg.Lookup("agy")
	if !ok {
		t.Fatal("agy driver not registered")
	}
	leased, ok := entry.Driver.(agent.LeasedMCPConfig)
	if !ok {
		t.Fatal("agy driver does not implement agent.LeasedMCPConfig")
	}
	return leased
}

func readMCPServersMap(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v\n%s", path, err, raw)
	}
	return doc.MCPServers
}

func TestAgyMCPLeaseLifecycleRefreshConflictAndReattachGC(t *testing.T) {
	leased := agyLeasedDriver(t)
	runDir := t.TempDir()
	home1 := t.TempDir()
	home2 := t.TempDir()
	cfg1 := filepath.Join(home1, ".gemini", "config", "mcp_config.json")

	// Seed a user-authored entry and verify it is always preserved.
	if err := os.MkdirAll(filepath.Dir(cfg1), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg1, []byte(`{"mcpServers":{"user-own":{"command":"/usr/local/bin/user-mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	makoSrv := agent.Server{ID: "mako", Command: "/bin/mako", Args: []string{"agent-mcp", "/run/agents.sock"}, Env: map[string]string{"MAKO_SESSION": "s1"}}
	srvA := agent.Server{ID: "srv-a", URL: "https://a.example/mcp", BearerToken: "tok-a"}
	srvAConflict := agent.Server{ID: "srv-a", URL: "https://other.example/mcp", BearerToken: "tok-other"}
	srvB := agent.Server{ID: "srv-b", Command: "/bin/srv-b"}

	var lm sharedMCPLeaseManager

	// 1. Acquire lease for s1 with {mako, srv-a}.
	l1 := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	clean1, err := lm.acquire(leased, runDir, "s1", "agy", l1, []agent.Server{makoSrv, srvA})
	if err != nil {
		t.Fatalf("acquire s1: %v", err)
	}
	servers := readMCPServersMap(t, cfg1)
	if servers["user-own"] == nil || servers["mako"] == nil || servers["srv-a"] == nil {
		t.Fatalf("after s1 acquire: %+v", servers)
	}

	// 2. Repeated refresh for s1 is idempotent (no lease leak).
	for i := 0; i < 3; i++ {
		if err := lm.replaceOnRefresh(leased, runDir, "s1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}, []agent.Server{makoSrv, srvA}); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}

	// 3. Conflicting server spec on same HOME is rejected BEFORE spawn!
	lConflict := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	if _, err := lm.acquire(leased, runDir, "s-conflict", "agy", lConflict, []agent.Server{makoSrv, srvAConflict}); err == nil || !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("conflicting server spec error = %v, want explicit HOME isolation error", err)
	}

	// 4. Inseparable server set (extra or missing server) on same HOME is rejected BEFORE spawn!
	lDiffSet := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	if _, err := lm.acquire(leased, runDir, "s-diffset", "agy", lDiffSet, []agent.Server{makoSrv, srvA, srvB}); err == nil || !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("inseparable server set error = %v, want explicit HOME isolation error", err)
	}
	if _, err := lm.acquire(leased, runDir, "s-subset", "agy", lDiffSet, []agent.Server{makoSrv}); err == nil || !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("subset server set error = %v, want explicit HOME isolation error", err)
	}

	// 5. Distinct HOME with a different server set succeeds independently!
	lOtherHome := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home2}}
	cleanOther, err := lm.acquire(leased, runDir, "s-home2", "agy", lOtherHome, []agent.Server{srvB})
	if err != nil {
		t.Fatalf("distinct HOME acquire: %v", err)
	}
	defer cleanOther()

	// 6. Compatible second session s2 sharing home1 succeeds; closing s1 keeps entries alive until s2 closes.
	l2 := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	clean2, err := lm.acquire(leased, runDir, "s2", "agy", l2, []agent.Server{makoSrv, srvA})
	if err != nil {
		t.Fatalf("compatible s2 acquire: %v", err)
	}
	clean1()
	servers = readMCPServersMap(t, cfg1)
	if servers["mako"] == nil || servers["srv-a"] == nil {
		t.Fatalf("closing s1 dropped entries still leased by s2: %+v", servers)
	}
	clean2()
	servers = readMCPServersMap(t, cfg1)
	if servers["mako"] != nil || servers["srv-a"] != nil {
		t.Fatalf("closing last lease left Mako entries behind: %+v", servers)
	}
	if servers["user-own"] == nil {
		t.Fatalf("user-own entry was deleted: %+v", servers)
	}
}

func TestAgyMCPLeaseSurvivesDaemonRestartAndPreservesUserEdits(t *testing.T) {
	leased := agyLeasedDriver(t)
	runDir := t.TempDir()
	homeLive := t.TempDir()
	homeDead := t.TempDir()
	cfgLive := filepath.Join(homeLive, ".gemini", "config", "mcp_config.json")
	cfgDead := filepath.Join(homeDead, ".gemini", "config", "mcp_config.json")

	// Start two sessions in daemon generation 1.
	var gen1 sharedMCPLeaseManager
	srvLive := agent.Server{ID: "mako", Command: "/bin/mako", Args: []string{"agent-mcp", "/run/agents.sock"}}
	srvDead := agent.Server{ID: "dead-srv", URL: "https://dead.example/mcp", BearerToken: "tok-dead"}
	srvEdited := agent.Server{ID: "edited-srv", URL: "https://orig.example/mcp"}

	if _, err := gen1.acquire(leased, runDir, "live-1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": homeLive}}, []agent.Server{srvLive}); err != nil {
		t.Fatal(err)
	}
	if _, err := gen1.acquire(leased, runDir, "dead-1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": homeDead}}, []agent.Server{srvDead, srvEdited}); err != nil {
		t.Fatal(err)
	}

	// Simulate user manually editing "edited-srv" in cfgDead before daemon restart.
	serversDead := readMCPServersMap(t, cfgDead)
	serversDead["edited-srv"] = map[string]any{"serverUrl": "https://user-edited.example/mcp", "disabled": false}
	serversDead["user-added"] = map[string]any{"command": "/bin/user-added"}
	updated, _ := json.MarshalIndent(map[string]any{"mcpServers": serversDead}, "", "  ")
	if err := os.WriteFile(cfgDead, updated, 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate daemon restart (generation 2):
	// Stage 3: load persisted leases + restoreSession for surviving "live-1" (NOT "dead-1").
	// Stage 4: gc keeping only {"live-1": true}.
	var gen2 sharedMCPLeaseManager
	gen2.load(runDir)
	releaseLive := gen2.restoreSession(runDir, "live-1", []string{"agy"})
	gen2.gc(runDir, map[string]bool{"live-1": true})

	// Surviving live-1's entry MUST remain intact!
	if s := readMCPServersMap(t, cfgLive); s["mako"] == nil {
		t.Fatalf("Stage 4 GC removed surviving live-1's MCP entry: %+v", s)
	}
	// Dead session's untouched "dead-srv" MUST be removed, while user-edited
	// "edited-srv" and user-authored "user-added" MUST be preserved!
	afterDead := readMCPServersMap(t, cfgDead)
	if afterDead["dead-srv"] != nil {
		t.Fatalf("Stage 4 GC failed to remove dead-1's untouched entry: %+v", afterDead)
	}
	if afterDead["edited-srv"] == nil || afterDead["edited-srv"]["serverUrl"] != "https://user-edited.example/mcp" {
		t.Fatalf("Stage 4 GC clobbered user-edited entry: %+v", afterDead)
	}
	if afterDead["user-added"] == nil {
		t.Fatalf("Stage 4 GC removed user-authored entry: %+v", afterDead)
	}

	// Finally, when reattached live-1 exits, its MCP entry is cleaned up!
	releaseLive()
	if s := readMCPServersMap(t, cfgLive); s["mako"] != nil {
		t.Fatalf("reattached live-1 exit did not clean up mako entry: %+v", s)
	}
}

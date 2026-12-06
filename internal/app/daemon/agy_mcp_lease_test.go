package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/config"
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
	gen1, clean1, err := lm.acquire(leased, runDir, "s1", "agy", l1, []agent.Server{makoSrv, srvA})
	if err != nil {
		t.Fatalf("acquire s1: %v", err)
	}
	servers := readMCPServersMap(t, cfg1)
	if servers["user-own"] == nil || servers["mako"] == nil || servers["srv-a"] == nil {
		t.Fatalf("after s1 acquire: %+v", servers)
	}

	// 2. Repeated refresh for s1 is idempotent (no lease leak).
	for i := 0; i < 3; i++ {
		if err := lm.replaceOnRefresh(leased, runDir, "s1", "agy", gen1, &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}, []agent.Server{makoSrv, srvA}); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}

	// 3. Conflicting server spec on same HOME is rejected BEFORE spawn!
	lConflict := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	if _, _, err := lm.acquire(leased, runDir, "s-conflict", "agy", lConflict, []agent.Server{makoSrv, srvAConflict}); err == nil || !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("conflicting server spec error = %v, want explicit HOME isolation error", err)
	}

	// 4. Inseparable server set (extra or missing server) on same HOME is rejected BEFORE spawn!
	lDiffSet := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	if _, _, err := lm.acquire(leased, runDir, "s-diffset", "agy", lDiffSet, []agent.Server{makoSrv, srvA, srvB}); err == nil || !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("inseparable server set error = %v, want explicit HOME isolation error", err)
	}
	if _, _, err := lm.acquire(leased, runDir, "s-subset", "agy", lDiffSet, []agent.Server{makoSrv}); err == nil || !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("subset server set error = %v, want explicit HOME isolation error", err)
	}

	// 5. Distinct HOME with a different server set succeeds independently!
	lOtherHome := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home2}}
	_, cleanOther, err := lm.acquire(leased, runDir, "s-home2", "agy", lOtherHome, []agent.Server{srvB})
	if err != nil {
		t.Fatalf("distinct HOME acquire: %v", err)
	}
	defer cleanOther()

	// 6. Compatible second session s2 sharing home1 succeeds; closing s1 keeps entries alive until s2 closes.
	l2 := &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home1}}
	_, clean2, err := lm.acquire(leased, runDir, "s2", "agy", l2, []agent.Server{makoSrv, srvA})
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

	if _, _, err := gen1.acquire(leased, runDir, "live-1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": homeLive}}, []agent.Server{srvLive}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gen1.acquire(leased, runDir, "dead-1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": homeDead}}, []agent.Server{srvDead, srvEdited}); err != nil {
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
	_, releaseLive := gen2.restoreSession(runDir, "live-1")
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

func TestAgyMCPLeaseEmptySetCanonicalPathAtomicRefreshAndHardening(t *testing.T) {
	leased := agyLeasedDriver(t)
	srvA := agent.Server{ID: "srv-a", URL: "https://a.example/mcp", BearerToken: "super-secret-bearer-token-1"}
	srvARotated := agent.Server{ID: "srv-a", URL: "https://a.example/mcp", BearerToken: "super-secret-bearer-token-2"}

	t.Run("empty_set_lease_blocks_second_session_from_injecting_servers", func(t *testing.T) {
		runDir := t.TempDir()
		home := t.TempDir()
		var lm sharedMCPLeaseManager

		_, cleanEmpty, err := lm.acquire(leased, runDir, "s-empty", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, nil)
		if err != nil {
			t.Fatalf("acquire 0-server lease: %v", err)
		}
		defer cleanEmpty()

		// Compatible second 0-server session succeeds.
		_, cleanEmpty2, err := lm.acquire(leased, runDir, "s-empty-2", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, nil)
		if err != nil {
			t.Fatalf("second 0-server lease should be compatible: %v", err)
		}
		cleanEmpty2()

		// Non-empty session on same HOME MUST be rejected while s-empty holds its 0-server lease!
		if _, _, err := lm.acquire(leased, runDir, "s-inject", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA}); err == nil {
			t.Fatal("expected conflict error when injecting servers onto a HOME with an active 0-server lease")
		}
	})

	t.Run("canonical_path_matches_symlink_before_config_dir_exists", func(t *testing.T) {
		runDir := t.TempDir()
		realHome := t.TempDir()
		linkParent := t.TempDir()
		symHome := filepath.Join(linkParent, "home-link")
		if err := os.Symlink(realHome, symHome); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
		// Neither realHome/.gemini/config nor symHome/.gemini/config exists yet!
		p1 := canonicalConfigPath(filepath.Join(realHome, ".gemini", "config", "mcp_config.json"))
		p2 := canonicalConfigPath(filepath.Join(symHome, ".gemini", "config", "mcp_config.json"))
		if p1 != p2 {
			t.Fatalf("canonicalConfigPath mismatch before mkdir: %q != %q", p1, p2)
		}

		var lm sharedMCPLeaseManager
		_, clean1, err := lm.acquire(leased, runDir, "s-real", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": realHome}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer clean1()
		// Symlinked HOME MUST collide with realHome's 0-server lease even before .gemini/config exists!
		if _, _, err := lm.acquire(leased, runDir, "s-sym", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": symHome}}, []agent.Server{srvA}); err == nil {
			t.Fatal("expected conflict between symlinked HOME and real HOME before .gemini/config exists")
		}
	})

	t.Run("atomic_group_refresh_and_generation_guard", func(t *testing.T) {
		runDir := t.TempDir()
		home := t.TempDir()
		cfgPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		canonPath := canonicalConfigPath(cfgPath)
		var lm sharedMCPLeaseManager

		gen1, clean1, err := lm.acquire(leased, runDir, "s1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA})
		if err != nil {
			t.Fatal(err)
		}
		gen2, clean2, err := lm.acquire(leased, runDir, "s2", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA})
		if err != nil {
			t.Fatal(err)
		}

		// Rotate srv-a BearerToken across BOTH active sessions sharing canonPath atomically!
		rotEntries, _, err := leased.FormatMCPServers(nil, []agent.Server{srvARotated})
		if err != nil {
			t.Fatal(err)
		}
		if err := lm.refreshGroup(leased, runDir, canonPath, []mcpLeaseRefreshUpdate{
			{SessionID: "s1", Agent: "agy", Gen: gen1, ConfigPath: cfgPath, Entries: rotEntries},
			{SessionID: "s2", Agent: "agy", Gen: gen2, ConfigPath: cfgPath, Entries: rotEntries},
		}); err != nil {
			t.Fatalf("atomic group refresh failed: %v", err)
		}
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "super-secret-bearer-token-2") {
			t.Fatalf("mcp_config.json did not rotate token: %s", raw)
		}

		// Close s1; a late async refresh with s1's old generation MUST NOT resurrect s1's lease!
		clean1()
		if err := lm.refreshGroup(leased, runDir, canonPath, []mcpLeaseRefreshUpdate{
			{SessionID: "s1", Agent: "agy", Gen: gen1, ConfigPath: cfgPath, Entries: rotEntries},
		}); err != nil {
			t.Fatalf("late refresh for closed s1 returned error: %v", err)
		}
		lm.mu.Lock()
		_, resurrected := lm.leases["s1"]
		lm.mu.Unlock()
		if resurrected {
			t.Fatal("late async refresh resurrected closed session s1's lease!")
		}
		clean2()
	})

	t.Run("hashes_only_disk_store_and_pending_cleanup_retained_on_error", func(t *testing.T) {
		runDir := t.TempDir()
		home := t.TempDir()
		cfgPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		var lm sharedMCPLeaseManager

		_, clean1, err := lm.acquire(leased, runDir, "s-secret", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA})
		if err != nil {
			t.Fatal(err)
		}

		// Lease store on disk MUST be 0600 and MUST NOT contain raw Bearer tokens or headers!
		storePath := leaseStorePath(runDir)
		fi, err := os.Stat(storePath)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("agy-mcp-leases.json mode = %o, want 0600", fi.Mode().Perm())
		}
		storeBytes, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(storeBytes), "super-secret-bearer-token-1") || strings.Contains(string(storeBytes), "Authorization") {
			t.Fatalf("agy-mcp-leases.json leaked raw secret/header: %s", storeBytes)
		}

		// Make config dir read-only so removal errors during release -> cleanup intent MUST be retained!
		cfgDir := filepath.Dir(cfgPath)
		if err := os.Chmod(cfgDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o700) })

		clean1()

		lm.mu.Lock()
		rec, kept := lm.leases["s-secret"]
		lm.mu.Unlock()
		if !kept || !rec.PendingCleanup || len(rec.OwnedHashes) == 0 {
			t.Fatalf("expected PendingCleanup intent retained after removal error, got kept=%v rec=%+v", kept, rec)
		}

		// Restore permissions and run Stage 4 GC -> pending cleanup completes and removes entry!
		if err := os.Chmod(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var gen2 sharedMCPLeaseManager
		gen2.load(runDir)
		gen2.gc(runDir, nil)

		servers := readMCPServersMap(t, cfgPath)
		if servers["srv-a"] != nil {
			t.Fatalf("GC did not complete retained PendingCleanup removal: %+v", servers)
		}
		if _, err := os.Stat(storePath); !os.IsNotExist(err) {
			t.Fatalf("expected empty lease store removed after GC, stat err = %v", err)
		}
	})

	t.Run("pending_cleanup_reconciled_on_subsequent_upsert_and_refresh_and_fails_closed_when_unwritable", func(t *testing.T) {
		srvB := agent.Server{ID: "srv-b", Command: "/bin/srv-b"}
		srvC := agent.Server{ID: "srv-c", Command: "/bin/srv-c"}

		// (a) s1 release fails (read-only dir) -> still unwritable -> s2 0-server launch MUST fail closed!
		runDir := t.TempDir()
		home := t.TempDir()
		cfgPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		cfgDir := filepath.Dir(cfgPath)
		var lm sharedMCPLeaseManager

		_, clean1, err := lm.acquire(leased, runDir, "s1", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cfgDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o700) })
		clean1()

		if _, _, err := lm.acquire(leased, runDir, "s2-blocked", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, nil); err == nil {
			t.Fatal("expected 0-server acquire to fail closed while PendingCleanup cannot remove srv-a")
		}
		lm.mu.Lock()
		_, hasBlocked := lm.leases["s2-blocked"]
		s1Rec, hasS1 := lm.leases["s1"]
		lm.mu.Unlock()
		if hasBlocked {
			t.Fatal("failed 0-server acquire was not rolled back")
		}
		if !hasS1 || !s1Rec.PendingCleanup {
			t.Fatalf("expected s1 PendingCleanup retained after failed s2 acquire, got has=%v rec=%+v", hasS1, s1Rec)
		}

		// (b) Permissions recovered -> s2 launch with {srv-b} cleans up srv-a and prunes PendingCleanup!
		if err := os.Chmod(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_, clean2, err := lm.acquire(leased, runDir, "s2-srvb", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvB})
		if err != nil {
			t.Fatalf("s2 acquire with srv-b after recovery: %v", err)
		}
		servers := readMCPServersMap(t, cfgPath)
		if servers["srv-a"] != nil {
			t.Fatalf("srv-a was left exposed after s2 acquire with srv-b: %+v", servers)
		}
		if servers["srv-b"] == nil {
			t.Fatalf("srv-b missing after s2 acquire: %+v", servers)
		}
		lm.mu.Lock()
		_, s1Still := lm.leases["s1"]
		lm.mu.Unlock()
		if s1Still {
			t.Fatal("s1 PendingCleanup was not pruned after s2 acquire with srv-b")
		}
		clean2()

		// (c) s3 release fails -> permissions recovered -> s4 launch with nil (0 servers) cleans up srv-a and prunes PendingCleanup!
		_, clean3, err := lm.acquire(leased, runDir, "s3", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cfgDir, 0o500); err != nil {
			t.Fatal(err)
		}
		clean3()
		if err := os.Chmod(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_, clean4, err := lm.acquire(leased, runDir, "s4-empty", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, nil)
		if err != nil {
			t.Fatalf("s4 0-server acquire after recovery: %v", err)
		}
		servers = readMCPServersMap(t, cfgPath)
		if servers["srv-a"] != nil {
			t.Fatalf("srv-a was left exposed after s4 0-server acquire: %+v", servers)
		}
		lm.mu.Lock()
		_, s3Still := lm.leases["s3"]
		lm.mu.Unlock()
		if s3Still {
			t.Fatal("s3 PendingCleanup was not pruned after s4 0-server acquire")
		}
		// Verify persisted disk store also pruned s3.
		var reloaded sharedMCPLeaseManager
		reloaded.load(runDir)
		reloaded.mu.Lock()
		_, s3OnDisk := reloaded.leases["s3"]
		reloaded.mu.Unlock()
		if s3OnDisk {
			t.Fatal("s3 PendingCleanup remained in persisted lease store after s4 0-server acquire")
		}

		// (d) refreshGroup also reconciles a PendingCleanup record sharing canonPath.
		canonPath := canonicalConfigPath(cfgPath)
		entriesA, _, err := leased.FormatMCPServers(nil, []agent.Server{srvA})
		if err != nil {
			t.Fatal(err)
		}
		ownedA, err := leased.ApplyMCPConfigDiff(cfgPath, entriesA, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		lm.mu.Lock()
		lm.leases["s-stale-pending"] = mcpLeaseRecord{
			SessionID:      "s-stale-pending",
			Agent:          "agy",
			ConfigPath:     cfgPath,
			CanonPath:      canonPath,
			OwnedHashes:    ownedA,
			PendingCleanup: true,
		}
		lm.mu.Unlock()
		entriesC, _, err := leased.FormatMCPServers(nil, []agent.Server{srvC})
		if err != nil {
			t.Fatal(err)
		}
		if err := lm.refreshGroup(leased, runDir, canonPath, []mcpLeaseRefreshUpdate{
			{SessionID: "s4-empty", Agent: "agy", ConfigPath: cfgPath, Entries: entriesC},
		}); err != nil {
			t.Fatalf("refreshGroup reconciling pending cleanup: %v", err)
		}
		servers = readMCPServersMap(t, cfgPath)
		if servers["srv-a"] != nil || servers["srv-c"] == nil {
			t.Fatalf("after refreshGroup, servers = %+v, want srv-a removed and srv-c present", servers)
		}
		lm.mu.Lock()
		_, pendingStill := lm.leases["s-stale-pending"]
		lm.mu.Unlock()
		if pendingStill {
			t.Fatal("s-stale-pending was not pruned by refreshGroup")
		}
		clean4()
	})
}

func TestReleaseMCPLeasePrefersRunDirOverHookRun(t *testing.T) {
	leased := agyLeasedDriver(t)
	d := New(&config.Config{NodeID: "node"}, nil)
	d.dir = t.TempDir()
	d.hookRun = t.TempDir() // distinct from d.runDir() (d.dir/run)

	runDir, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	srvA := agent.Server{ID: "srv-a", Command: "/bin/srv-a"}

	// Acquire lease stored under d.runDir() (matching mcp.go / daemon.go / reattach.go).
	var writer sharedMCPLeaseManager
	if _, _, err := writer.acquire(leased, runDir, "s-rundir", "agy", &agent.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, []agent.Server{srvA}); err != nil {
		t.Fatal(err)
	}

	// Daemon.releaseMCPLease must consult d.runDir() first (not d.hookRun) and release s-rundir!
	d.releaseMCPLease("s-rundir")
	if servers := readMCPServersMap(t, cfgPath); servers["srv-a"] != nil {
		t.Fatalf("releaseMCPLease did not release lease from d.runDir(): %+v", servers)
	}
}
